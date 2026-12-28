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
	"reflect"

	"github.com/mirror-and-mountain/aeris-worker/internal/backup"
)

func (m *Manager) verifyRuntimeUpgradeBackup(ctx context.Context, rec record, op BackupStatus) (string, error) {
	if !operationIDPattern.MatchString(op.OperationID) || op.SiteSlug != rec.Slug || op.State != "succeeded" ||
		op.Size <= 0 || op.Size > MaxRestoreBundleSize || len(op.SHA256) != 64 {
		return "", errors.New("runtime safety backup metadata is invalid")
	}
	filename := m.backupPath(rec.Slug, op.OperationID, ".tar.gz")
	info, err := os.Lstat(filename)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() != op.Size {
		return "", errors.New("runtime safety backup is missing or unsafe")
	}
	file, err := os.Open(filename)
	if err != nil {
		return "", fmt.Errorf("open runtime safety backup: %w", err)
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, &contextReader{ctx: ctx, reader: file}); err != nil {
		return "", fmt.Errorf("read runtime safety backup: %w", err)
	}
	if hex.EncodeToString(hash.Sum(nil)) != op.SHA256 {
		return "", errors.New("runtime safety backup digest differs")
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", fmt.Errorf("rewind runtime safety backup: %w", err)
	}
	if err := m.ensureRestoreDir(); err != nil {
		return "", err
	}
	work, err := os.MkdirTemp(m.restoreDir(), ".stage-runtime-")
	if err != nil {
		return "", fmt.Errorf("create runtime backup staging directory: %w", err)
	}
	stage := filepath.Join(work, "contents")
	manifest, err := backup.Extract(&contextReader{ctx: ctx, reader: file}, stage)
	if err != nil {
		return "", errors.Join(fmt.Errorf("verify runtime safety backup: %w", err), os.RemoveAll(work))
	}
	theme := rec.ThemeSlug
	if theme == "" {
		theme = rec.Slug
	}
	environment := rec.Environment
	if environment == "" {
		environment = "development"
	}
	var runtime *backup.Runtime
	if rec.Runtime != nil {
		runtime = &backup.Runtime{Release: rec.Runtime.Release, SiteUID: rec.Runtime.SiteUID, SiteGID: rec.Runtime.SiteGID}
	}
	if manifest.SiteSlug != rec.Slug || manifest.Application != rec.Application || manifest.ThemeSlug != theme || manifest.Environment != environment ||
		manifest.URL != rec.URL || !manifest.RuntimeRecorded || !reflect.DeepEqual(manifest.Runtime, runtime) {
		return "", errors.Join(errors.New("runtime safety backup does not match the source environment"), os.RemoveAll(work))
	}
	return stage, nil
}
