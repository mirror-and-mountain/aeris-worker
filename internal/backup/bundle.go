// Package backup provides the portable, private site backup bundle format.
package backup

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/mirror-and-mountain/aeris-worker/internal/runtimerelease"
)

// FormatVersion is the version supported by this implementation.
const FormatVersion = 1

const maxExtractedBytes int64 = 100 << 30
const maxExtractedEntries = 1000000

// Manifest describes the site from which a bundle was created.
type Manifest struct {
	Version         int       `json:"version"`
	SiteSlug        string    `json:"site_slug"`
	Application     string    `json:"application"`
	ThemeSlug       string    `json:"theme_slug"`
	Environment     string    `json:"environment"`
	URL             string    `json:"url"`
	TablePrefix     string    `json:"table_prefix,omitempty"` // WordPress apps only
	CreatedAt       time.Time `json:"created_at"`
	RuntimeRecorded bool      `json:"runtime_recorded,omitempty"`
	Runtime         *Runtime  `json:"runtime_release,omitempty"`
}

// Runtime identifies the immutable runtime used when the backup was taken.
type Runtime struct {
	Release runtimerelease.Snapshot `json:"release"`
	SiteUID string                  `json:"site_uid"`
	SiteGID string                  `json:"site_gid"`
}

func (m Manifest) valid() bool {
	if m.Version != FormatVersion || m.SiteSlug == "" || m.Application == "" || m.ThemeSlug == "" || m.URL == "" || m.CreatedAt.IsZero() {
		return false
	}
	if m.Environment != "development" && m.Environment != "staging" && m.Environment != "production" {
		return false
	}
	return strings.Trim(m.TablePrefix, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_") == ""
}

// Write writes a compressed bundle from a quiesced site directory and SQL dump.
// The caller must stop all site writers before invoking it.
func Write(output io.Writer, files, database string, manifest Manifest) error {
	if !manifest.valid() {
		return errors.New("invalid backup manifest")
	}
	root, err := filepath.Abs(files)
	if err != nil {
		return err
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("site files must be a real directory")
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("resolve site files: %w", err)
	}
	db, err := os.Open(database)
	if err != nil {
		return fmt.Errorf("open database dump: %w", err)
	}
	defer db.Close()
	dbInfo, err := db.Stat()
	if err != nil || !dbInfo.Mode().IsRegular() || dbInfo.Size() == 0 {
		return errors.New("database dump must be a non-empty regular file")
	}
	encoded, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	gz := gzip.NewWriter(output)
	tw := tar.NewWriter(gz)
	writeErr := writeBundle(tw, root, db, dbInfo.Size(), encoded)
	tarErr := tw.Close()
	gzipErr := gz.Close()
	return errors.Join(writeErr, tarErr, gzipErr)
}

func writeBundle(tw *tar.Writer, root string, db io.Reader, dbSize int64, manifest []byte) error {
	for _, file := range []struct {
		name string
		size int64
		data io.Reader
	}{
		{"manifest.json", int64(len(manifest)), strings.NewReader(string(manifest))},
		{"database.sql", dbSize, db},
	} {
		if err := tw.WriteHeader(&tar.Header{Name: file.name, Mode: 0600, Size: file.size, Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		if _, err := io.CopyN(tw, file.data, file.size); err != nil {
			return err
		}
	}
	return filepath.Walk(root, func(file string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, file)
		if err != nil {
			return err
		}
		name := "files"
		if rel != "." {
			name += "/" + filepath.ToSlash(rel)
		}
		if !info.Mode().IsRegular() && !info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("unsupported site file type: %s", rel)
		}
		link := ""
		if info.Mode()&os.ModeSymlink != 0 {
			link, err = os.Readlink(file)
			if err != nil {
				return err
			}
			if filepath.IsAbs(link) {
				return fmt.Errorf("absolute symlink is not portable: %s", rel)
			}
			target, err := filepath.EvalSymlinks(file)
			if err != nil || !within(root, target) {
				return fmt.Errorf("symlink must resolve within site files: %s", rel)
			}
		}
		header, err := tar.FileInfoHeader(info, filepath.ToSlash(link))
		if err != nil {
			return err
		}
		header.Name = name
		header.Mode &= 0777
		if err := tw.WriteHeader(header); err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			input, err := os.Open(file)
			if err != nil {
				return err
			}
			_, copyErr := io.CopyN(tw, input, info.Size())
			return errors.Join(copyErr, input.Close())
		}
		return nil
	})
}

// Extract validates and stages a bundle in a new private directory.
// No destination site is modified. The caller owns cleanup of the staging directory.
func Extract(input io.Reader, directory string) (Manifest, error) {
	return ExtractLimited(input, directory, maxExtractedBytes, maxExtractedEntries)
}

// ExtractLimited applies tighter uncompressed size and entry limits while staging.
func ExtractLimited(input io.Reader, directory string, maxBytes int64, maxEntries int) (Manifest, error) {
	var manifest Manifest
	if maxBytes <= 0 || maxEntries <= 0 || maxBytes > maxExtractedBytes || maxEntries > maxExtractedEntries {
		return manifest, errors.New("invalid backup extraction limits")
	}
	if err := os.Mkdir(directory, 0700); err != nil {
		return manifest, fmt.Errorf("create backup staging directory: %w", err)
	}
	gz, err := gzip.NewReader(input)
	if err != nil {
		return manifest, fmt.Errorf("open compressed bundle: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	seen := map[string]bool{}
	type link struct{ name, target string }
	var links []link
	index := 0
	var extracted int64
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return manifest, fmt.Errorf("read backup archive: %w", err)
		}
		if index >= maxEntries || header.Size < 0 || header.Size > maxBytes-extracted {
			return manifest, errors.New("backup exceeds extraction limits")
		}
		extracted += header.Size
		name := strings.TrimSuffix(header.Name, "/")
		if name == "" || path.Clean(name) != name || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") || seen[name] {
			return manifest, errors.New("invalid or duplicate archive path")
		}
		seen[name] = true
		if index == 0 {
			if name != "manifest.json" || header.Typeflag != tar.TypeReg || header.Size <= 0 || header.Size > 65536 {
				return manifest, errors.New("invalid backup manifest entry")
			}
			data, err := io.ReadAll(tr)
			if err != nil || json.Unmarshal(data, &manifest) != nil || !manifest.valid() {
				return manifest, errors.New("invalid backup manifest")
			}
		} else if index == 1 {
			if name != "database.sql" || header.Typeflag != tar.TypeReg || header.Size <= 0 {
				return manifest, errors.New("invalid database entry")
			}
			if err := extractFile(tr, filepath.Join(directory, name), 0600); err != nil {
				return manifest, err
			}
		} else {
			if name != "files" && !strings.HasPrefix(name, "files/") {
				return manifest, errors.New("unexpected archive entry")
			}
			destination := filepath.Join(directory, filepath.FromSlash(name))
			if !within(directory, destination) {
				return manifest, errors.New("archive path escapes staging directory")
			}
			switch header.Typeflag {
			case tar.TypeDir:
				if err := os.Mkdir(destination, os.FileMode(header.Mode)&0777); err != nil {
					return manifest, fmt.Errorf("stage directory: %w", err)
				}
			case tar.TypeReg:
				if name == "files" {
					return manifest, errors.New("site files root must be a directory")
				}
				if err := extractFile(tr, destination, os.FileMode(header.Mode)&0777); err != nil {
					return manifest, err
				}
			case tar.TypeSymlink:
				if name == "files" || header.Linkname == "" || path.IsAbs(header.Linkname) || strings.Contains(header.Linkname, "\\") {
					return manifest, errors.New("invalid archive symlink")
				}
				links = append(links, link{destination, header.Linkname})
			default:
				return manifest, errors.New("unsupported archive entry type")
			}
		}
		index++
	}
	if !seen["manifest.json"] || !seen["database.sql"] || !seen["files"] {
		return manifest, errors.New("incomplete backup bundle")
	}
	if _, err := io.Copy(io.Discard, gz); err != nil {
		return manifest, fmt.Errorf("verify compressed bundle: %w", err)
	}
	for _, item := range links {
		if err := os.Symlink(item.target, item.name); err != nil {
			return manifest, fmt.Errorf("stage symlink: %w", err)
		}
	}
	root, err := filepath.EvalSymlinks(filepath.Join(directory, "files"))
	if err != nil {
		return manifest, fmt.Errorf("resolve staged site files: %w", err)
	}
	for _, item := range links {
		target, err := filepath.EvalSymlinks(item.name)
		if err != nil || !within(root, target) {
			return manifest, errors.New("archive symlink must resolve within site files")
		}
	}
	return manifest, nil
}

func extractFile(input io.Reader, destination string, mode os.FileMode) error {
	file, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return fmt.Errorf("stage archive file: %w", err)
	}
	_, copyErr := io.Copy(file, input)
	return errors.Join(copyErr, file.Close())
}

func within(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}
