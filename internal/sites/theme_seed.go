package sites

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/mirror-and-mountain/aeris-worker/internal/apps"
	"golang.org/x/sys/unix"
)

type ThemeSeedRequest struct {
	OperationID string                `json:"operation_id"`
	Size        int64                 `json:"size"`
	SHA256      string                `json:"sha256"`
	Source      RestoreExternalSource `json:"source"`
}

func (m *Manager) ThemeSeedGroupSupported() bool {
	return true
}

type themeSeedBinding struct {
	Destination string                `json:"destination"`
	Theme       string                `json:"theme"`
	Environment string                `json:"environment"`
	Source      RestoreExternalSource `json:"source"`
	Root        string                `json:"root,omitempty"`
}

func (b themeSeedBinding) valid() bool {
	return slugPattern.MatchString(b.Destination) && slugPattern.MatchString(b.Theme) &&
		validEnvironment(b.Environment) && slugPattern.MatchString(b.Source.SiteSlug) &&
		validEnvironment(b.Source.Environment) && b.Environment != b.Source.Environment &&
		(b.Root == "" || (slugPattern.MatchString(b.Root) && b.Root != b.Destination))
}

// prepareThemeSeed is called under the manager lock and binds a verified upload
// to one destination and worker-local group before any worker site is created.
func (m *Manager) prepareThemeSeed(ctx context.Context, req Request) (directory string, result error) {
	seed := req.ThemeSeed
	journal, err := m.readRestore(seed.OperationID)
	if err != nil {
		return "", err
	}
	binding := themeSeedBinding{Destination: req.Slug, Theme: req.ThemeSlug, Environment: req.Environment, Source: seed.Source, Root: req.SourceSiteSlug}
	if journal.Deleted || journal.Request != nil || journal.Size != seed.Size || journal.SHA256 != seed.SHA256 ||
		(journal.Seed != nil && *journal.Seed != binding) {
		return "", fmt.Errorf("%w: theme seed upload is unavailable or already bound", ErrConflict)
	}
	fd, err := unix.Open(m.restorePath(seed.OperationID, ".tar.gz"), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", fmt.Errorf("open theme seed upload: %w", err)
	}
	file := os.NewFile(uintptr(fd), "theme-seed")
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() != seed.Size {
		return "", errors.New("theme seed upload is missing or invalid")
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, &contextReader{ctx: ctx, reader: file}); err != nil {
		return "", err
	}
	if hex.EncodeToString(hash.Sum(nil)) != seed.SHA256 {
		return "", errors.New("theme seed upload checksum changed")
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	work, err := os.MkdirTemp(m.restoreDir(), ".theme-seed-")
	if err != nil {
		return "", err
	}
	defer func() {
		if result != nil {
			result = errors.Join(result, os.RemoveAll(work))
		}
	}()
	stage := filepath.Join(work, "archive")
	if _, err := extractDistributedBundle(ctx, file, stage, seed.Source, req.Application, req.ThemeSlug, EnvironmentSyncSelection{Theme: true}, true); err != nil {
		return "", fmt.Errorf("validate theme seed: %w", err)
	}
	root, err := unix.Open(filepath.Join(stage, "files"), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", err
	}
	definition, _ := apps.Lookup(req.Application)
	source, openErr := openSyncDirectoryAt(root, filepath.FromSlash(definition.CodePath(req.ThemeSlug)))
	closeErr := unix.Close(root)
	if err := errors.Join(openErr, closeErr); err != nil {
		return "", err
	}
	target := filepath.Join(work, "theme")
	if err := os.Mkdir(target, 0755); err != nil {
		return "", errors.Join(err, source.Close())
	}
	copier := codeCopy{excludes: definition.CodeExcludes}
	if err := errors.Join(copier.directory(ctx, source, target, ""), source.Close(), ctx.Err()); err != nil {
		return "", err
	}
	journal.Seed = &binding
	if err := m.writeRestore(journal); err != nil {
		return "", err
	}
	return work, nil
}
