package sites

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"time"

	"golang.org/x/sys/unix"

	"github.com/mirror-and-mountain/aeris-worker/internal/backup"
)

const distributedSelectionFile = ".aeris-sync-selection.json"

func normalizeDistributedSelection(selection EnvironmentSyncSelection) EnvironmentSyncSelection {
	if len(selection.Tables) == 0 {
		selection.Tables = nil
	}
	return selection
}

func (m *Manager) writeDistributedSyncBundle(ctx context.Context, source record, selection EnvironmentSyncSelection, id string, themeSeed bool) (size int64, digest string, result error) {
	selection = normalizeDistributedSelection(selection)
	work := m.syncOperationPath(id, ".export-work")
	if err := os.Mkdir(work, 0700); err != nil {
		return 0, "", err
	}
	defer func() { result = errors.Join(result, os.RemoveAll(work)) }()
	files := filepath.Join(work, "files")
	if err := os.Mkdir(files, 0700); err != nil {
		return 0, "", err
	}
	encoded, err := json.Marshal(selection)
	if err != nil {
		return 0, "", err
	}
	if err := os.WriteFile(filepath.Join(files, distributedSelectionFile), encoded, 0600); err != nil {
		return 0, "", err
	}
	theme := source.ThemeSlug
	if theme == "" {
		theme = source.Slug
	}
	if !slugPattern.MatchString(theme) {
		return 0, "", ErrInvalid
	}
	content := filepath.Join(source.Slug, "files", "public", "wp-content")
	directories := []struct {
		selected bool
		name     string
		theme    bool
	}{
		{selection.Theme, filepath.Join("themes", theme), true},
		{selection.Plugins, "plugins", false},
		{selection.Uploads, "uploads", false},
	}
	rootFD, err := unix.Open(m.root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, "", err
	}
	root := os.NewFile(uintptr(rootFD), m.root)
	defer root.Close()
	budget := &syncCopyBudget{}
	for _, directory := range directories {
		if !directory.selected {
			continue
		}
		if err := ctx.Err(); err != nil {
			return 0, "", err
		}
		target := filepath.Join(files, "public", "wp-content", directory.name)
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return 0, "", err
		}
		if themeSeed && directory.theme {
			if err := m.copyCode(ctx, source.Application, source.Slug, theme, target); err != nil {
				return 0, "", fmt.Errorf("copy source theme: %w", err)
			}
			continue
		}
		input, err := openSyncDirectoryAt(rootFD, filepath.Join(content, directory.name))
		if err != nil {
			return 0, "", fmt.Errorf("open selected source directory: %w", err)
		}
		copyErr := copySyncTree(input, nil, target, budget, directory.theme)
		if err := errors.Join(copyErr, input.Close()); err != nil {
			return 0, "", err
		}
	}
	database := filepath.Join(work, "database.sql")
	prefix := "wp_"
	if selection.Database || len(selection.Tables) > 0 {
		prefix, err = m.siteTablePrefix(ctx, source)
		if err != nil {
			return 0, "", err
		}
		for _, table := range selection.Tables {
			if len(table) < len(prefix) || table[:len(prefix)] != prefix {
				return 0, "", fmt.Errorf("%w: selected table must use the WordPress table prefix", ErrInvalid)
			}
		}
		if len(selection.Tables) > 0 {
			available, err := m.environmentTables(source)
			if err != nil {
				return 0, "", err
			}
			tables := make(map[string]bool, len(available))
			for _, table := range available {
				tables[table] = true
			}
			for _, table := range selection.Tables {
				if !tables[table] {
					return 0, "", fmt.Errorf("%w: selected table is not in the source environment", ErrInvalid)
				}
			}
		}
		if err := m.exportSyncDatabase(ctx, source, selection, database); err != nil {
			return 0, "", err
		}
	} else if err := os.WriteFile(database, []byte("-- no database selected\n"), 0600); err != nil {
		return 0, "", err
	}
	if err := ctx.Err(); err != nil {
		return 0, "", err
	}
	outputPath := m.syncOperationPath(id, ".bundle")
	output, err := os.OpenFile(outputPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return 0, "", err
	}
	hash := sha256.New()
	writer := &limitedWriter{writer: io.MultiWriter(output, hash), limit: MaxRestoreBundleSize}
	environment := source.Environment
	if environment == "" {
		environment = "development"
	}
	manifest := backup.Manifest{Version: backup.FormatVersion, SiteSlug: source.Slug, Application: source.Application, ThemeSlug: theme,
		Environment: environment, URL: source.URL, TablePrefix: prefix, CreatedAt: time.Now().UTC()}
	writeErr := backup.Write(&contextWriter{ctx: ctx, writer: writer}, files, database, manifest)
	closeErr := errors.Join(output.Sync(), output.Close())
	if err := errors.Join(writeErr, closeErr); err != nil {
		return 0, "", errors.Join(err, os.Remove(outputPath))
	}
	return writer.wrote, hex.EncodeToString(hash.Sum(nil)), nil
}

func extractDistributedSyncBundle(ctx context.Context, input io.Reader, stage string, source RestoreExternalSource, application, theme string, selection EnvironmentSyncSelection) (backup.Manifest, error) {
	return extractDistributedBundle(ctx, input, stage, source, application, theme, selection, false)
}

func extractDistributedBundle(ctx context.Context, input io.Reader, stage string, source RestoreExternalSource, application, theme string, selection EnvironmentSyncSelection, themeSeed bool) (backup.Manifest, error) {
	var manifest backup.Manifest
	var err error
	if themeSeed {
		manifest, err = backup.ExtractLimited(&contextReader{ctx: ctx, reader: input}, stage, maxCodeBytes+(1<<20), maxCodeEntries+16)
	} else {
		manifest, err = backup.Extract(&contextReader{ctx: ctx, reader: input}, stage)
	}
	if err != nil {
		return manifest, err
	}
	if manifest.SiteSlug != source.SiteSlug || manifest.Environment != source.Environment || manifest.Application != application || manifest.ThemeSlug != theme {
		return manifest, errors.New("selective sync bundle does not match the approved source")
	}
	sourceURL, err := url.Parse(manifest.URL)
	if err != nil || (sourceURL.Scheme != "http" && sourceURL.Scheme != "https") || sourceURL.Host == "" ||
		sourceURL.User != nil || sourceURL.RawQuery != "" || sourceURL.Fragment != "" || sourceURL.Path != "" {
		return manifest, errors.New("selective sync bundle has an invalid source URL")
	}
	selectionPath := filepath.Join(stage, "files", distributedSelectionFile)
	info, err := os.Lstat(selectionPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 64<<10 {
		return manifest, errors.New("selective sync selection metadata is missing or invalid")
	}
	data, err := os.ReadFile(selectionPath)
	var saved EnvironmentSyncSelection
	if err != nil || json.Unmarshal(data, &saved) != nil || validateSyncSelection(saved) != nil ||
		!reflect.DeepEqual(normalizeDistributedSelection(saved), normalizeDistributedSelection(selection)) {
		return manifest, errors.New("selective sync bundle does not match the approved selection")
	}
	return manifest, nil
}
