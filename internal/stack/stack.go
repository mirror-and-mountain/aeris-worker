// Package stack assembles the per-app environment templates a worker runs.
//
// Templates are published in a source layout shared by the repository, worker
// bundles and runtime releases:
//
//	shared/          stages, scripts and Compose layers common to every app
//	apps/<id>/       an app's Dockerfile stages, scripts and Compose overlays
//
// Shared files use generic names. Every app file carries its app ID so the
// assembled context shows which files are app-specific:
//
//	Dockerfile.<id>          app stages (`runtime` and `setup`)
//	compose[.X].<id>.yaml    overlay for the shared layer compose[.X].yaml
//	<id>-*                   scripts, configuration and directories
//	README.md                documentation only; never assembled
//
// Assemble merges shared/ with one app into a flat build context: files are
// combined (a name collision is an error) and the app's Dockerfile stages are
// appended to the shared stages in a single Dockerfile.
package stack

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/mirror-and-mountain/aeris-worker/internal/apps"
)

const (
	// SharedDir holds templates common to every app.
	SharedDir = "shared"
	// AppsDir holds one template directory per app.
	AppsDir = "apps"
	// AssembledDir is the worker data directory entry holding assembled templates.
	AssembledDir = ".templates"

	// MaxFiles bounds the number of files in a source template set.
	MaxFiles    = 1000
	maxFileSize = 1 << 20
	maxTotal    = 8 << 20
)

// RequiredTemplates must be present in every assembled app.
var RequiredTemplates = []string{"Dockerfile", "compose.yaml", "compose.dev.yaml", "compose.setup.yaml",
	"compose.ssh.yaml", "compose.native-ssh.yaml", "compose.editor.yaml", "compose.sync.yaml", "compose.ssh.sync.yaml",
	"compose.dns.yaml", "compose.dns.base.yaml", "compose.dns.dev.yaml", "compose.dns.setup.yaml",
	"compose.dns.ssh.yaml", "compose.dns.editor.yaml", "compose.source.yaml", "deny-git.conf"}

// SetupScript returns the name of the setup script every app must provide.
func SetupScript(app string) string {
	return app + "-setup.sh"
}

// AppDockerfile returns the name of an app's Dockerfile stages.
func AppDockerfile(app string) string {
	return "Dockerfile." + app
}

// File is one template file.
type File struct {
	Data []byte
	Mode int64
}

// Load reads the shared/ and apps/ template trees below dir. Other entries are
// ignored so the directory may also hold bundle or release tooling.
func Load(dir string) (map[string]File, error) {
	files := make(map[string]File)
	var total int64
	for _, top := range []string{SharedDir, AppsDir} {
		root := filepath.Join(dir, top)
		info, err := os.Lstat(root)
		if err != nil || !info.IsDir() {
			return nil, fmt.Errorf("template directory %s is missing", top)
		}
		err = filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("template %s is not a regular file", name)
			}
			if entry.Name() == ".DS_Store" {
				return nil
			}
			total += info.Size()
			if info.Size() > maxFileSize || total > maxTotal || len(files) >= MaxFiles {
				return errors.New("templates exceed size limits")
			}
			relative, err := filepath.Rel(dir, name)
			if err != nil {
				return err
			}
			data, err := os.ReadFile(name)
			if err != nil {
				return err
			}
			files[filepath.ToSlash(relative)] = File{Data: data, Mode: int64(info.Mode().Perm())}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("read templates: %w", err)
		}
	}
	return files, nil
}

// Apps returns the IDs of the apps present in a source template set.
func Apps(files map[string]File) []string {
	seen := make(map[string]bool)
	for name := range files {
		if rest, ok := strings.CutPrefix(name, AppsDir+"/"); ok {
			if id, _, found := strings.Cut(rest, "/"); found {
				seen[id] = true
			}
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// Validate checks that a source template set holds only shared/ and app
// directories and that every app assembles cleanly.
func Validate(files map[string]File) error {
	if len(files) > MaxFiles {
		return errors.New("templates exceed size limits")
	}
	for name := range files {
		inShared := strings.HasPrefix(name, SharedDir+"/")
		inApp := strings.HasPrefix(name, AppsDir+"/") && strings.Count(name, "/") >= 2
		if !inShared && !inApp {
			return fmt.Errorf("unexpected template %s", name)
		}
	}
	ids := Apps(files)
	if len(ids) == 0 {
		return errors.New("templates contain no apps")
	}
	for _, id := range ids {
		if _, err := Assemble(files, id); err != nil {
			return err
		}
	}
	return nil
}

// ValidateRegistered validates a source template set and requires it to hold
// exactly the apps registered in this worker.
func ValidateRegistered(files map[string]File) error {
	if err := Validate(files); err != nil {
		return err
	}
	present := make(map[string]bool)
	for _, id := range Apps(files) {
		if _, ok := apps.Lookup(id); !ok {
			return fmt.Errorf("templates contain unknown app %s", id)
		}
		present[id] = true
	}
	for _, id := range apps.IDs() {
		if !present[id] {
			return fmt.Errorf("templates are missing app %s", id)
		}
	}
	return nil
}

// Assemble returns the flat build context for one app.
func Assemble(files map[string]File, app string) (map[string]File, error) {
	if !apps.ValidID(app) {
		return nil, fmt.Errorf("invalid app ID %q", app)
	}
	sharedPrefix := SharedDir + "/"
	appPrefix := AppsDir + "/" + app + "/"
	result := make(map[string]File)
	var sharedDockerfile, appDockerfile []byte
	for name, file := range files {
		var relative string
		switch {
		case strings.HasPrefix(name, sharedPrefix):
			relative = strings.TrimPrefix(name, sharedPrefix)
			if relative == "Dockerfile" {
				sharedDockerfile = file.Data
				continue
			}
		case strings.HasPrefix(name, appPrefix):
			relative = strings.TrimPrefix(name, appPrefix)
			if relative == "README.md" {
				continue
			}
			if relative == AppDockerfile(app) {
				appDockerfile = file.Data
				continue
			}
			if !appFileName(app, relative) {
				return nil, fmt.Errorf("app %s template %s must be named %s, compose[.X].%s.yaml or %s-*", app, relative, AppDockerfile(app), app, app)
			}
		default:
			continue
		}
		if _, exists := result[relative]; exists {
			return nil, fmt.Errorf("app %s template %s conflicts with a shared template", app, relative)
		}
		result[relative] = file
	}
	if sharedDockerfile == nil {
		return nil, errors.New("shared templates are missing Dockerfile")
	}
	if appDockerfile == nil {
		return nil, fmt.Errorf("app %s templates are missing %s", app, AppDockerfile(app))
	}
	var dockerfile bytes.Buffer
	dockerfile.Write(sharedDockerfile)
	if !bytes.HasSuffix(sharedDockerfile, []byte("\n")) {
		dockerfile.WriteByte('\n')
	}
	dockerfile.WriteByte('\n')
	dockerfile.Write(appDockerfile)
	result["Dockerfile"] = File{Data: dockerfile.Bytes(), Mode: 0644}
	for name := range result {
		if layer, ok := overlayLayer(name, app); ok {
			if _, exists := result[layer]; !exists {
				return nil, fmt.Errorf("app %s overlay %s has no shared layer %s", app, name, layer)
			}
		}
	}
	for _, name := range append(append([]string{}, RequiredTemplates...), SetupScript(app)) {
		if _, ok := result[name]; !ok {
			return nil, fmt.Errorf("app %s templates are missing %s", app, name)
		}
	}
	return result, nil
}

// Overlay returns an app's overlay file name for a shared Compose layer.
func Overlay(layer, app string) string {
	return strings.TrimSuffix(layer, ".yaml") + "." + app + ".yaml"
}

// overlayLayer returns the shared layer an app overlay customises.
func overlayLayer(name, app string) (string, bool) {
	suffix := "." + app + ".yaml"
	if !strings.HasPrefix(name, "compose") || !strings.HasSuffix(name, suffix) || path.Dir(name) != "." {
		return "", false
	}
	return strings.TrimSuffix(name, suffix) + ".yaml", true
}

// appFileName reports whether an app template path carries the app ID in its
// first path element.
func appFileName(app, relative string) bool {
	first, _, _ := strings.Cut(relative, "/")
	if _, ok := overlayLayer(relative, app); ok {
		return true
	}
	return strings.HasPrefix(first, app+"-")
}

// ComposeFiles returns `-f` arguments for the given layers in an assembled
// app directory, each followed by the app's overlay when it provides one.
func ComposeFiles(dir, app string, layers ...string) []string {
	args := make([]string, 0, len(layers)*4)
	for _, layer := range layers {
		args = append(args, "-f", filepath.Join(dir, layer))
		overlay := filepath.Join(dir, Overlay(layer, app))
		if info, err := os.Lstat(overlay); err == nil && info.Mode().IsRegular() {
			args = append(args, "-f", overlay)
		}
	}
	return args
}

// Write stores templates in a new private directory.
func Write(dir string, files map[string]File) error {
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	for name, file := range files {
		filename := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(filename), 0700); err != nil {
			return err
		}
		mode := fs.FileMode(0600 | (file.Mode & 0100))
		if err := os.WriteFile(filename, file.Data, mode); err != nil {
			return err
		}
		if err := os.Chmod(filename, mode); err != nil {
			return err
		}
	}
	return nil
}

// Dir returns the assembled template directory for an app in a worker data directory.
func Dir(root, app string) string {
	return filepath.Join(root, AssembledDir, app)
}

// Prepare assembles every registered app from source into root/.templates/<id>,
// replacing earlier assemblies. The caller must hold the worker data lock.
func Prepare(source, root string) error {
	files, err := Load(source)
	if err != nil {
		return err
	}
	if err := ValidateRegistered(files); err != nil {
		return err
	}
	target := filepath.Join(root, AssembledDir)
	if err := os.Mkdir(target, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("create template directory: %w", err)
	}
	info, err := os.Lstat(target)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("template directory must be a private real directory")
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if _, registered := apps.Lookup(entry.Name()); !registered {
			if err := os.RemoveAll(filepath.Join(target, entry.Name())); err != nil {
				return err
			}
		}
	}
	for _, id := range apps.IDs() {
		assembled, err := Assemble(files, id)
		if err != nil {
			return err
		}
		stage, err := os.MkdirTemp(target, ".stage-")
		if err != nil {
			return err
		}
		staged := filepath.Join(stage, id)
		previous := filepath.Join(stage, ".previous")
		destination := filepath.Join(target, id)
		err = Write(staged, assembled)
		if err == nil {
			if err = os.Rename(destination, previous); errors.Is(err, os.ErrNotExist) {
				err = nil
			}
		}
		if err == nil {
			err = os.Rename(staged, destination)
		}
		if removeErr := os.RemoveAll(stage); err == nil {
			err = removeErr
		}
		if err != nil {
			return fmt.Errorf("write %s templates: %w", id, err)
		}
	}
	return nil
}
