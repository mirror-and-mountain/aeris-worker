package runtimerelease

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/mirror-and-mountain/aeris-worker/internal/stack"
)

const maxArchiveSize = 32 << 20
const maxBundleSize = 8 << 20

// File is one retained regular template file from a release image.
type File = stack.File

// Bundle contains a validated release manifest and its source-layout templates
// (shared/ and apps/<id>/, as in the worker repository's deploy directory).
type Bundle struct {
	Manifest  Manifest
	Templates map[string]File
}

// ReadArchive validates a single scratch release image exported by the container engine.
func ReadArchive(input io.Reader, expectedVersion string) (Bundle, error) {
	var result Bundle
	data, err := io.ReadAll(io.LimitReader(input, maxArchiveSize+1))
	if err != nil {
		return result, fmt.Errorf("read runtime archive: %w", err)
	}
	if len(data) > maxArchiveSize {
		return result, errors.New("runtime archive exceeds size limit")
	}
	archive := tar.NewReader(bytes.NewReader(data))
	files := make(map[string][]byte)
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return result, fmt.Errorf("read runtime archive entry: %w", err)
		}
		if header.Typeflag == tar.TypeDir {
			if !safeArchivePath(strings.TrimSuffix(header.Name, "/")) {
				return result, errors.New("runtime archive contains an invalid directory")
			}
			continue
		}
		_, exists := files[header.Name]
		if header.Typeflag != tar.TypeReg && header.Typeflag != tar.TypeRegA {
			return result, errors.New("runtime archive contains a non-regular entry")
		}
		if !safeArchivePath(header.Name) || header.Size < 0 || header.Size > maxBundleSize || exists {
			return result, errors.New("runtime archive contains an invalid entry")
		}
		file, err := io.ReadAll(archive)
		if err != nil {
			return result, fmt.Errorf("read runtime archive file: %w", err)
		}
		files[header.Name] = file
	}
	var entries []struct {
		Layers []string `json:"Layers"`
	}
	if err := json.Unmarshal(files["manifest.json"], &entries); err != nil || len(entries) != 1 ||
		len(entries[0].Layers) == 0 || len(entries[0].Layers) > 16 {
		return result, errors.New("runtime archive must describe exactly one image")
	}
	result.Templates = make(map[string]File)
	seenLayers := make(map[string]bool)
	var manifestData []byte
	var total int64
	var layerBytes int
	for _, layerName := range entries[0].Layers {
		layerData, ok := files[layerName]
		if !ok || !safeArchivePath(layerName) || seenLayers[layerName] {
			return Bundle{}, errors.New("runtime archive has an invalid layer reference")
		}
		seenLayers[layerName] = true
		if strings.HasPrefix(layerName, "blobs/sha256/") {
			digest := strings.TrimPrefix(layerName, "blobs/sha256/")
			sum := sha256.Sum256(layerData)
			if digest != hex.EncodeToString(sum[:]) {
				return Bundle{}, errors.New("runtime layer digest does not match its content")
			}
		}
		if bytes.HasPrefix(layerData, []byte{0x1f, 0x8b}) {
			compressed, err := gzip.NewReader(bytes.NewReader(layerData))
			if err != nil {
				return Bundle{}, fmt.Errorf("open compressed runtime layer: %w", err)
			}
			layerData, err = io.ReadAll(io.LimitReader(compressed, maxArchiveSize+1))
			closeErr := compressed.Close()
			if err != nil {
				return Bundle{}, fmt.Errorf("decompress runtime layer: %w", err)
			}
			if closeErr != nil {
				return Bundle{}, fmt.Errorf("close compressed runtime layer: %w", closeErr)
			}
		}
		layerBytes += len(layerData)
		if layerBytes > maxArchiveSize {
			return Bundle{}, errors.New("runtime layers exceed size limit")
		}
		layer := tar.NewReader(bytes.NewReader(layerData))
		for {
			header, err := layer.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return Bundle{}, fmt.Errorf("read runtime layer: %w", err)
			}
			name := strings.TrimPrefix(header.Name, "./")
			if header.Typeflag == tar.TypeDir {
				name = strings.TrimSuffix(name, "/")
			}
			if !safeArchivePath(name) || hasWhiteoutComponent(name) {
				return Bundle{}, errors.New("runtime layer contains an invalid path")
			}
			if header.Typeflag == tar.TypeDir {
				if name != "templates" && !strings.HasPrefix(name, "templates/") {
					return Bundle{}, errors.New("runtime layer contains an unexpected directory")
				}
				continue
			}
			if (header.Typeflag != tar.TypeReg && header.Typeflag != tar.TypeRegA) ||
				header.Size < 0 || header.Size > 1<<20 || header.Mode&^0777 != 0 {
				return Bundle{}, errors.New("runtime layer contains an unsafe file")
			}
			total += header.Size
			if total > maxBundleSize {
				return Bundle{}, errors.New("runtime bundle exceeds size limit")
			}
			content, err := io.ReadAll(layer)
			if err != nil {
				return Bundle{}, fmt.Errorf("read runtime layer file: %w", err)
			}
			if name == "runtime-release.json" {
				if manifestData != nil {
					return Bundle{}, errors.New("runtime manifest is duplicated")
				}
				manifestData = content
				continue
			}
			if !strings.HasPrefix(name, "templates/") || len(result.Templates) >= 1000 {
				return Bundle{}, errors.New("runtime layer contains an unexpected file")
			}
			name = strings.TrimPrefix(name, "templates/")
			if _, exists := result.Templates[name]; exists {
				return Bundle{}, errors.New("runtime template is duplicated")
			}
			result.Templates[name] = File{Data: content, Mode: header.Mode}
		}
	}
	result.Manifest, err = Parse(bytes.NewReader(manifestData), expectedVersion)
	if err != nil {
		return Bundle{}, err
	}
	if err := validateBundle(result); err != nil {
		return Bundle{}, err
	}
	return result, nil
}

func validateBundle(bundle Bundle) error {
	data, err := json.Marshal(bundle.Manifest)
	if err != nil {
		return err
	}
	if _, err := Parse(bytes.NewReader(data), bundle.Manifest.Version); err != nil {
		return err
	}
	if len(bundle.Templates) > 1000 {
		return errors.New("runtime bundle contains too many templates")
	}
	var size int64
	for name, file := range bundle.Templates {
		if !safeArchivePath(name) || hasWhiteoutComponent(name) || file.Mode < 0 ||
			file.Mode&^0777 != 0 || len(file.Data) > 1<<20 {
			return errors.New("runtime bundle contains an unsafe template")
		}
		size += int64(len(file.Data))
		if size > maxBundleSize {
			return errors.New("runtime bundle exceeds size limit")
		}
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if _, exists := bundle.Templates[parent]; exists {
				return errors.New("runtime template file conflicts with a directory")
			}
		}
	}
	if err := stack.Validate(bundle.Templates); err != nil {
		return fmt.Errorf("runtime bundle templates are invalid: %w", err)
	}
	present := stack.Apps(bundle.Templates)
	if len(present) != len(bundle.Manifest.Applications) {
		return errors.New("runtime bundle templates do not match its applications")
	}
	for _, id := range present {
		if _, ok := bundle.Manifest.Applications[id]; !ok {
			return fmt.Errorf("runtime bundle has templates for undeclared application %s", id)
		}
	}
	return nil
}

func hasWhiteoutComponent(name string) bool {
	for _, component := range strings.Split(name, "/") {
		if strings.HasPrefix(component, ".wh.") {
			return true
		}
	}
	return false
}

func safeArchivePath(name string) bool {
	return name != "" && name != "." && !strings.ContainsAny(name, "\\\x00") &&
		!strings.HasPrefix(name, "/") && path.Clean(name) == name &&
		name != ".." && !strings.HasPrefix(name, "../")
}
