package runtimerelease

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"

	"github.com/mirror-and-mountain/aeris-worker/internal/apps"
)

var versionPattern = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-((?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*))?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)
var commitPattern = regexp.MustCompile(`^[a-f0-9]{40}$`)
var digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
var databaseSeriesPattern = regexp.MustCompile(`^[1-9][0-9]*\.(0|[1-9][0-9]*)$`)
var componentVersionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:[.-][0-9A-Za-z.-]+)?$`)

const imagePrefix = "ghcr.io/mirror-and-mountain/aeris-worker-"

// SchemaVersion is the runtime release manifest schema this worker reads.
const SchemaVersion = 2

// SharedImages are the published image roles every app shares.
var SharedImages = []string{"development-tools", "ssh", "editor"}

// ApplicationImageRoles are the published image roles built separately for each app.
var ApplicationImageRoles = []string{"runtime", "setup"}

const maxApplications = 32

// Manifest is the immutable runtime release metadata produced by the worker publisher.
type Manifest struct {
	SchemaVersion int                          `json:"schema_version"`
	Version       string                       `json:"version"`
	SourceCommit  string                       `json:"source_commit"`
	SiteUID       int                          `json:"site_uid"`
	SiteGID       int                          `json:"site_gid"`
	MariaDBSeries string                       `json:"mariadb_series"`
	Versions      map[string]ComponentVersions `json:"versions,omitempty"`
	// Images holds the shared image roles and the pinned MariaDB image.
	Images map[string]string `json:"images"`
	// Applications holds each app's own image roles, keyed by app ID.
	Applications map[string]ApplicationImages `json:"applications"`
}

// ApplicationImages are the images published for one app.
type ApplicationImages struct {
	Runtime string `json:"runtime"`
	Setup   string `json:"setup"`
}

// Image returns the published image for one of an app's roles.
func (a ApplicationImages) Image(role string) string {
	switch role {
	case "runtime":
		return a.Runtime
	case "setup":
		return a.Setup
	}
	return ""
}

// ImageName returns the published repository of a shared role or, when app is
// set, of an app-specific role.
func ImageName(app, role string) string {
	if app == "" {
		return imagePrefix + role
	}
	return imagePrefix + app + "-" + role
}

// ComponentVersions are the versions observed in a release's built images.
type ComponentVersions struct {
	PHP      string `json:"php"`
	WPCLI    string `json:"wp_cli"`
	Composer string `json:"composer"`
	Node     string `json:"node"`
	NPM      string `json:"npm"`
}

// Parse validates a bounded release manifest against the requested tag and fixed image origins.
func Parse(input io.Reader, expectedVersion string) (Manifest, error) {
	var manifest Manifest
	data, err := io.ReadAll(io.LimitReader(input, 65537))
	if err != nil {
		return manifest, fmt.Errorf("read runtime manifest: %w", err)
	}
	if len(data) > 65536 {
		return manifest, errors.New("runtime manifest exceeds size limit")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := uniqueValue(decoder, 0); err != nil {
		return manifest, fmt.Errorf("invalid runtime manifest: %w", err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return manifest, errors.New("runtime manifest contains trailing data")
	}
	decoder = json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		return Manifest{}, fmt.Errorf("decode runtime manifest: %w", err)
	}
	if len(expectedVersion) > 128 || !versionPattern.MatchString(expectedVersion) ||
		manifest.Version != expectedVersion || manifest.SchemaVersion != SchemaVersion ||
		!commitPattern.MatchString(manifest.SourceCommit) || manifest.SiteUID != 33 || manifest.SiteGID != 33 ||
		!databaseSeriesPattern.MatchString(manifest.MariaDBSeries) || len(manifest.Images) != len(SharedImages)+1 {
		return Manifest{}, errors.New("runtime manifest has invalid release metadata")
	}
	if manifest.Versions != nil {
		if len(manifest.Versions) != 2 {
			return Manifest{}, errors.New("runtime manifest has invalid component architectures")
		}
		for _, arch := range []string{"amd64", "arm64"} {
			versions, ok := manifest.Versions[arch]
			if !ok {
				return Manifest{}, errors.New("runtime manifest has invalid component architectures")
			}
			for _, value := range []string{versions.PHP, versions.WPCLI, versions.Composer, versions.Node, versions.NPM} {
				if len(value) > 64 || !componentVersionPattern.MatchString(value) {
					return Manifest{}, errors.New("runtime manifest has invalid component versions")
				}
			}
		}
	}
	for _, role := range SharedImages {
		if !validImage(manifest.Images[role], ImageName("", role)) {
			return Manifest{}, fmt.Errorf("runtime manifest has invalid %s image", role)
		}
	}
	if len(manifest.Applications) == 0 || len(manifest.Applications) > maxApplications {
		return Manifest{}, errors.New("runtime manifest has invalid applications")
	}
	for id, images := range manifest.Applications {
		if !apps.ValidID(id) {
			return Manifest{}, errors.New("runtime manifest has an invalid application ID")
		}
		for _, role := range ApplicationImageRoles {
			if !validImage(images.Image(role), ImageName(id, role)) {
				return Manifest{}, fmt.Errorf("runtime manifest has invalid %s %s image", id, role)
			}
		}
	}
	for _, id := range apps.IDs() {
		if _, ok := manifest.Applications[id]; !ok {
			return Manifest{}, fmt.Errorf("runtime manifest is missing application %s", id)
		}
	}
	const databasePrefix = "docker.io/library/mariadb@"
	database := manifest.Images["mariadb"]
	if len(database) <= len(databasePrefix) || database[:len(databasePrefix)] != databasePrefix ||
		!digestPattern.MatchString(database[len(databasePrefix):]) {
		return Manifest{}, errors.New("runtime manifest has invalid MariaDB image")
	}
	return manifest, nil
}

// validImage reports whether image is repository pinned to a sha256 digest.
func validImage(image, repository string) bool {
	prefix := repository + "@"
	return len(image) > len(prefix) && image[:len(prefix)] == prefix && digestPattern.MatchString(image[len(prefix):])
}

func uniqueValue(decoder *json.Decoder, depth int) error {
	if depth > 32 {
		return errors.New("JSON nesting exceeds limit")
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delimiter, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delimiter {
	case '{':
		seen := make(map[string]bool)
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			name, ok := key.(string)
			if !ok || seen[name] {
				return errors.New("duplicate or invalid object key")
			}
			seen[name] = true
			if err := uniqueValue(decoder, depth+1); err != nil {
				return err
			}
		}
	case '[':
		for decoder.More() {
			if err := uniqueValue(decoder, depth+1); err != nil {
				return err
			}
		}
	default:
		return errors.New("unexpected JSON delimiter")
	}
	_, err = decoder.Token()
	return err
}
