package runtimerelease

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/mirror-and-mountain/aeris-worker/internal/stack"
)

// runtimeDockerfile is the per-app build definition generated from a release's images.
const runtimeDockerfile = "Dockerfile.aeris-runtime"

// Snapshot identifies an immutable set of release templates retained by a worker.
type Snapshot struct {
	Reference   string   `json:"reference"`
	Manifest    Manifest `json:"manifest"`
	Fingerprint string   `json:"fingerprint"`
}

func snapshotDirectory(root string, snapshot Snapshot) string {
	digest := strings.TrimPrefix(snapshot.Reference, releaseImagePrefix+"sha256:")
	return filepath.Join(root, ".runtime-releases", digest)
}

// TemplatesPath returns an app's assembled template path in a previously verified snapshot.
func TemplatesPath(root string, snapshot Snapshot, app string) string {
	return filepath.Join(snapshotDirectory(root, snapshot), "templates", app)
}

// snapshotFiles returns every file a retained snapshot holds: the manifest, the
// published source templates and, for each app, its assembled templates plus a
// Dockerfile.aeris-runtime derived from the app's digest-pinned images.
func snapshotFiles(bundle Bundle) (map[string]File, error) {
	if err := validateBundle(bundle); err != nil {
		return nil, err
	}
	files := make(map[string]File)
	for name, file := range bundle.Templates {
		files[filepath.Join("source", filepath.FromSlash(name))] = File{Data: file.Data, Mode: 0600 | (file.Mode & 0100)}
	}
	for app := range bundle.Manifest.Applications {
		assembled, err := stack.Assemble(bundle.Templates, app)
		if err != nil {
			return nil, err
		}
		if _, exists := assembled[runtimeDockerfile]; exists {
			return nil, errors.New("runtime bundle conflicts with the generated Dockerfile")
		}
		dockerfile, err := DerivedDockerfile(bundle, app)
		if err != nil {
			return nil, err
		}
		// Published templates are retained intact; the generated Dockerfile is an
		// additional build definition based solely on their digest-pinned images.
		assembled[runtimeDockerfile] = File{Data: []byte(dockerfile), Mode: 0600}
		for name, file := range assembled {
			files[filepath.Join("templates", app, filepath.FromSlash(name))] = File{Data: file.Data, Mode: 0600 | (file.Mode & 0100)}
		}
	}
	manifest, err := json.Marshal(bundle.Manifest)
	if err != nil {
		return nil, err
	}
	files["manifest.json"] = File{Data: manifest, Mode: 0600}
	return files, nil
}

// Retain atomically stores a validated bundle in a private worker data directory.
// The caller must hold the worker data lock while retaining or using a snapshot.
func Retain(root, reference string, bundle Bundle) (Snapshot, error) {
	var snapshot Snapshot
	if !validReference(reference, bundle.Manifest.Version) {
		return snapshot, ErrInvalidRelease
	}
	files, err := snapshotFiles(bundle)
	if err != nil {
		return snapshot, err
	}
	snapshot = Snapshot{Reference: reference, Manifest: bundle.Manifest, Fingerprint: fingerprint(files)}

	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return Snapshot{}, errors.New("runtime release root must be a private real directory")
	}
	cache := filepath.Join(root, ".runtime-releases")
	if err := os.Mkdir(cache, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return Snapshot{}, fmt.Errorf("create runtime release directory: %w", err)
	}
	info, err = os.Lstat(cache)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return Snapshot{}, errors.New("runtime release directory must be private")
	}
	destination := snapshotDirectory(root, snapshot)
	if _, err := os.Lstat(destination); err == nil {
		if err := verifyFiles(destination, files); err != nil {
			return Snapshot{}, fmt.Errorf("retained runtime release does not match: %w", err)
		}
		return snapshot, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return Snapshot{}, err
	}
	stage, err := os.MkdirTemp(cache, ".stage-")
	if err != nil {
		return Snapshot{}, fmt.Errorf("stage runtime release: %w", err)
	}
	defer os.RemoveAll(stage)
	for name, file := range files {
		filename := filepath.Join(stage, name)
		if err := os.MkdirAll(filepath.Dir(filename), 0700); err != nil {
			return Snapshot{}, err
		}
		f, err := os.OpenFile(filename, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fs.FileMode(file.Mode))
		if err != nil {
			return Snapshot{}, err
		}
		writeErr := f.Chmod(fs.FileMode(file.Mode))
		if writeErr == nil {
			_, writeErr = f.Write(file.Data)
		}
		if writeErr == nil {
			writeErr = f.Sync()
		}
		if err := errors.Join(writeErr, f.Close()); err != nil {
			return Snapshot{}, fmt.Errorf("write retained runtime file: %w", err)
		}
	}
	var directories []string
	err = filepath.WalkDir(stage, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			directories = append(directories, name)
		}
		return nil
	})
	if err != nil {
		return Snapshot{}, err
	}
	for i := len(directories) - 1; i >= 0; i-- {
		if err := syncDirectory(directories[i]); err != nil {
			return Snapshot{}, err
		}
	}
	if err := os.Rename(stage, destination); err != nil {
		return Snapshot{}, fmt.Errorf("publish retained runtime release: %w", err)
	}
	if err := syncDirectory(cache); err != nil {
		return Snapshot{}, err
	}
	if err := syncDirectory(root); err != nil {
		return Snapshot{}, err
	}
	return snapshot, nil
}

// Verify checks that a retained snapshot still matches its recorded fingerprint
// and that its assembled templates derive exactly from its source templates.
// It returns the snapshot's templates directory.
func Verify(root string, snapshot Snapshot) (string, error) {
	if !validReference(snapshot.Reference, snapshot.Manifest.Version) ||
		len(snapshot.Fingerprint) != 64 || strings.Trim(snapshot.Fingerprint, "0123456789abcdef") != "" ||
		len(snapshot.Manifest.Applications) > maxApplications {
		return "", ErrInvalidRelease
	}
	cache := filepath.Join(root, ".runtime-releases")
	destination := snapshotDirectory(root, snapshot)
	for _, directory := range []string{root, cache, destination} {
		info, err := os.Lstat(directory)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
			return "", errors.New("retained runtime release directory is missing or unsafe")
		}
	}
	copies := int64(len(snapshot.Manifest.Applications)) + 1
	maxCount, maxSize := int(copies)*(stack.MaxFiles+1)+1, copies*(maxBundleSize+(1<<20))
	files := make(map[string]File)
	var total int64
	err := filepath.WalkDir(destination, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if info.Mode().Perm()&0077 != 0 {
				return errors.New("runtime directory is not private")
			}
			return nil
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 1<<20 || info.Size() < 0 || len(files) >= maxCount {
			return errors.New("retained runtime file is unsafe")
		}
		total += info.Size()
		if total > maxSize {
			return errors.New("retained runtime files exceed size limit")
		}
		relative, err := filepath.Rel(destination, name)
		if err != nil {
			return err
		}
		content, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		files[relative] = File{Data: content, Mode: int64(info.Mode().Perm())}
		return nil
	})
	if err != nil {
		return "", err
	}
	if fingerprint(files) != snapshot.Fingerprint {
		return "", errors.New("retained runtime fingerprint differs")
	}
	manifest, err := json.Marshal(snapshot.Manifest)
	if err != nil || !bytes.Equal(files["manifest.json"].Data, manifest) {
		return "", errors.New("retained runtime manifest differs")
	}
	bundle := Bundle{Manifest: snapshot.Manifest, Templates: make(map[string]File)}
	for name, file := range files {
		relative, err := filepath.Rel("source", name)
		if err != nil || relative == "." || strings.HasPrefix(relative, "..") {
			continue
		}
		bundle.Templates[filepath.ToSlash(relative)] = file
	}
	expected, err := snapshotFiles(bundle)
	if err != nil {
		return "", fmt.Errorf("retained runtime templates are invalid: %w", err)
	}
	if len(expected) != len(files) {
		return "", errors.New("retained runtime contains unexpected files")
	}
	for name, file := range expected {
		actual, ok := files[name]
		if !ok || actual.Mode != file.Mode || !bytes.Equal(actual.Data, file.Data) {
			return "", errors.New("retained runtime build definition differs")
		}
	}
	return filepath.Join(destination, "templates"), nil
}

// VerifyForUse also requires every app's Compose templates to support
// immutable image selection.
func VerifyForUse(root string, snapshot Snapshot) (string, error) {
	dir, err := Verify(root, snapshot)
	if err != nil {
		return "", err
	}
	required := map[string][]string{
		"compose.yaml":            {"${AERIS_APP_IMAGE", "${AERIS_DATABASE_IMAGE", "${AERIS_RUNTIME_DOCKERFILE"},
		"compose.dev.yaml":        {"test-db:", "${AERIS_DATABASE_IMAGE"},
		"compose.setup.yaml":      {"${AERIS_SETUP_IMAGE", "${AERIS_RUNTIME_DOCKERFILE"},
		"compose.ssh.yaml":        {"${AERIS_SSH_IMAGE", "${AERIS_RUNTIME_DOCKERFILE"},
		"compose.editor.yaml":     {"${AERIS_EDITOR_IMAGE", "${AERIS_RUNTIME_DOCKERFILE"},
		"compose.dns.yaml":        {"${AERIS_APP_IMAGE", "${AERIS_DNS_PROXY_IP", "dns-proxy"},
		"compose.dns.base.yaml":   {"app:", "database:", "${AERIS_DNS_RESOLV_CONF", "dns-proxy"},
		"compose.dns.dev.yaml":    {"test-db:", "${AERIS_DNS_RESOLV_CONF", "dns-proxy"},
		"compose.dns.setup.yaml":  {"setup:", "${AERIS_DNS_RESOLV_CONF", "dns-proxy"},
		"compose.dns.ssh.yaml":    {"ssh:", "${AERIS_DNS_RESOLV_CONF", "dns-proxy"},
		"compose.dns.editor.yaml": {"editor:", "${AERIS_DNS_RESOLV_CONF", "dns-proxy"},
	}
	for app := range snapshot.Manifest.Applications {
		for name, markers := range required {
			content, err := os.ReadFile(filepath.Join(dir, app, name))
			if err != nil {
				return "", err
			}
			for _, marker := range markers {
				if !bytes.Contains(content, []byte(marker)) {
					return "", fmt.Errorf("runtime template %s/%s does not support immutable image selection", app, name)
				}
			}
		}
	}
	return dir, nil
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func fingerprint(files map[string]File) string {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	var buffer bytes.Buffer
	for _, name := range names {
		file := files[name]
		sum := sha256.Sum256(file.Data)
		fmt.Fprintf(&buffer, "%d:%s:%o:%x\n", len(name), name, file.Mode, sum)
	}
	sum := sha256.Sum256(buffer.Bytes())
	return hex.EncodeToString(sum[:])
}

func verifyFiles(root string, expected map[string]File) error {
	remaining := make(map[string]File, len(expected))
	for name, file := range expected {
		remaining[name] = file
	}
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if info.Mode().Perm()&0077 != 0 {
				return errors.New("runtime directory is not private")
			}
			return nil
		}
		relative, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		file, ok := remaining[relative]
		if !ok || !info.Mode().IsRegular() || info.Mode().Perm() != fs.FileMode(file.Mode) || info.Size() != int64(len(file.Data)) {
			return errors.New("runtime file is missing, unexpected or unsafe")
		}
		data, err := os.ReadFile(name)
		if err != nil || !bytes.Equal(data, file.Data) {
			return errors.New("runtime file content differs")
		}
		delete(remaining, relative)
		return nil
	})
	if err != nil {
		return err
	}
	if len(remaining) != 0 {
		return errors.New("runtime files are missing")
	}
	return nil
}
