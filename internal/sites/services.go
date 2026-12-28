package sites

import (
	"fmt"
	"path"

	"github.com/mirror-and-mountain/aeris-worker/internal/apps"
)

// Compose service names shared by every application stack.
const (
	appService          = "app"
	databaseService     = "database"
	testDatabaseService = "test-db"
)

// databaseName returns the database and user name the record's application uses.
func databaseName(rec record) string {
	definition, _ := apps.Lookup(rec.Application)
	return definition.Database
}

// siteFilesTarget is where the app container mounts the site files.
const siteFilesTarget = "/var/www/html"

// workspacePath returns the container path SSH sessions open for the record's app.
func workspacePath(rec record) string {
	definition, _ := apps.Lookup(rec.Application)
	return path.Join(siteFilesTarget, definition.WorkspaceDir)
}

// codePath returns the container path of the customer's code, which the
// browser editor opens.
func codePath(rec record) string {
	definition, _ := apps.Lookup(rec.Application)
	return path.Join(siteFilesTarget, definition.CodePath(recordTheme(rec)))
}

// recordTheme returns the record's theme slug, defaulting to the site slug.
func recordTheme(rec record) string {
	if rec.ThemeSlug != "" {
		return rec.ThemeSlug
	}
	return rec.Slug
}

// requireCapability rejects operations the site's application does not offer.
func requireCapability(application string, capability apps.Capability) error {
	if !apps.Supports(application, capability) {
		return fmt.Errorf("%w: %s sites do not support %s", ErrInvalid, application, capability)
	}
	return nil
}

// editorVersion is the code-server release built into the editor image; it is
// part of the local editor tag so upgrades rebuild the image.
const editorVersion = "4.146.0"
