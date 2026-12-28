// Package apps defines the applications a worker can host. Each app has a
// stable ID used throughout Aeris (portal, API, templates and image names).
//
// Adding an app means adding deploy/apps/<id>/ templates and registering a
// Definition here; shared code asks the definition instead of branching on IDs.
package apps

import (
	"regexp"
	"slices"
	"sort"
)

// Capability names an app-specific operation. The IDs match the portal's
// HostedApplication capabilities so both sides gate the same features.
type Capability string

const (
	// WordPressCLI means the app container runs WordPress and WP-CLI. Backups
	// record the table prefix and restores and address changes rewrite
	// WordPress configuration and URLs through it; other apps skip those steps.
	WordPressCLI Capability = "wordpress-cli"
	// WordPressAdmin allows creating WordPress administrators, including demo resets.
	WordPressAdmin Capability = "wordpress-admin"
	// PortalSync allows environment and cross-worker content syncs.
	PortalSync Capability = "portal-sync"
	// ThemeSeed allows seeding a new site from another site's theme bundle.
	ThemeSeed Capability = "theme-seed"
	// SearchReplace allows rewriting stored URLs in the database.
	SearchReplace Capability = "search-replace"
)

// Definition describes a hosted application.
type Definition struct {
	// ID is the immutable app identifier, e.g. "meros".
	ID string
	// Label is the operator-facing name.
	Label string
	// Database is the MariaDB database and user name created for each site.
	Database string
	// Capabilities lists the app-specific operations the app supports.
	Capabilities []Capability
	// Sources lists the setup sources the app's setup script accepts
	// (composer, git, site and seed). The first is the default.
	Sources []string
	// WorkspaceDir is the site-files directory SSH sessions mount and open,
	// relative to the site files ("" for the whole project).
	WorkspaceDir string
	// CodeDir returns the site-files directory holding the customer's code
	// for a theme slug. The browser editor opens it and new environments copy
	// it from their root ("" for the whole project).
	CodeDir func(theme string) string
	// CodeExcludes lists entries environment copies skip besides .git and
	// .env* files. A leading "/" anchors an entry to CodeDir; otherwise it
	// matches a name at any depth.
	CodeExcludes []string
	// SiteLocal returns site-file paths, relative to the site files, that
	// belong to one site's infrastructure (setup locks, generated config,
	// caches holding credentials). Restores never import them from a backup.
	SiteLocal func(theme string) []string
	// Variables returns app-specific Compose variables for a site environment
	// (development, staging or production).
	Variables func(environment string) map[string]string
}

// SiteLocalPaths returns the site-local paths for theme.
func (d Definition) SiteLocalPaths(theme string) []string {
	if d.SiteLocal == nil {
		return nil
	}
	return d.SiteLocal(theme)
}

// AcceptsSource reports whether the app's setup accepts source.
func (d Definition) AcceptsSource(source string) bool {
	return slices.Contains(d.Sources, source)
}

// DefaultSource returns the setup source used when a request names none.
func (d Definition) DefaultSource() string {
	if len(d.Sources) == 0 {
		return ""
	}
	return d.Sources[0]
}

// CodePath returns the customer's code directory for theme, relative to the
// site files.
func (d Definition) CodePath(theme string) string {
	if d.CodeDir == nil {
		return ""
	}
	return d.CodeDir(theme)
}

// Environment returns the app's Compose variables for environment.
func (d Definition) Environment(environment string) map[string]string {
	if d.Variables == nil {
		return nil
	}
	return d.Variables(environment)
}

// Supports reports whether the app offers capability.
func (d Definition) Supports(capability Capability) bool {
	return slices.Contains(d.Capabilities, capability)
}

// Supports reports whether the registered app id offers capability.
func Supports(id string, capability Capability) bool {
	definition, ok := registry[id]
	return ok && definition.Supports(capability)
}

var idPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// reserved names are shared template and image roles that app IDs must not shadow.
var reserved = map[string]bool{
	"app": true, "apps": true, "base": true, "database": true, "development-tools": true,
	"dns-proxy": true, "editor": true, "mariadb": true, "release": true, "runtime": true,
	"setup": true, "shared": true, "ssh": true, "test-db": true,
}

var registry = map[string]Definition{}

func register(definition Definition) {
	if !ValidID(definition.ID) {
		panic("apps: invalid app ID " + definition.ID)
	}
	if _, exists := registry[definition.ID]; exists {
		panic("apps: duplicate app ID " + definition.ID)
	}
	registry[definition.ID] = definition
}

// ValidID reports whether id is well-formed and does not shadow a shared role.
func ValidID(id string) bool {
	return idPattern.MatchString(id) && !reserved[id]
}

// Lookup returns the registered app with the given ID.
func Lookup(id string) (Definition, bool) {
	definition, ok := registry[id]
	return definition, ok
}

// IDs returns every registered app ID in a stable order.
func IDs() []string {
	ids := make([]string, 0, len(registry))
	for id := range registry {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// RegisterForTesting registers or replaces definition until the test finishes
// so other packages can exercise apps with different capabilities.
func RegisterForTesting(t interface{ Cleanup(func()) }, definition Definition) {
	previous, existed := registry[definition.ID]
	delete(registry, definition.ID)
	register(definition)
	t.Cleanup(func() {
		delete(registry, definition.ID)
		if existed {
			registry[definition.ID] = previous
		}
	})
}
