package runtimerelease

import (
	"fmt"
	"strings"
)

// DerivedDockerfile adapts an app's published images to a worker's configured
// site UID and GID.
func DerivedDockerfile(bundle Bundle, app string) (string, error) {
	if err := validateBundle(bundle); err != nil {
		return "", err
	}
	images, ok := bundle.Manifest.Applications[app]
	if !ok {
		return "", fmt.Errorf("runtime release does not include application %s", app)
	}
	var result strings.Builder
	for _, target := range []struct {
		name  string
		image string
		user  string
	}{
		{"runtime", images.Runtime, "www-data"},
		{"development-tools", bundle.Manifest.Images["development-tools"], "www-data"},
		{"setup", images.Setup, "www-data"},
		{"ssh", bundle.Manifest.Images["ssh"], "root"},
		{"editor", bundle.Manifest.Images["editor"], "root"},
	} {
		fmt.Fprintf(&result, "FROM %s AS %s\n", target.image, target.name)
		result.WriteString("ARG WWW_UID=33\nARG WWW_GID=33\nUSER root\n")
		result.WriteString("RUN docker-php-serversideup-set-id www-data ${WWW_UID}:${WWW_GID} \\\n")
		result.WriteString("    && docker-php-serversideup-set-file-permissions --owner ${WWW_UID}:${WWW_GID}")
		if target.name != "runtime" {
			result.WriteString(" --dir /home/www-data")
		}
		result.WriteByte('\n')
		fmt.Fprintf(&result, "USER %s\n", target.user)
	}
	return result.String(), nil
}
