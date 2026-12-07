package runtimerelease

import (
	"fmt"
	"strings"
)

// DerivedDockerfile adapts published images to a worker's configured site UID and GID.
func DerivedDockerfile(bundle Bundle) (string, error) {
	return derivedDockerfile(bundle, true)
}

func derivedDockerfile(bundle Bundle, includeHome bool) (string, error) {
	if err := validateBundle(bundle); err != nil {
		return "", err
	}
	var result strings.Builder
	for _, target := range []struct {
		name string
		user string
	}{
		{"runtime", "www-data"},
		{"development-tools", "www-data"},
		{"setup", "www-data"},
		{"ssh", "root"},
		{"editor", "root"},
	} {
		fmt.Fprintf(&result, "FROM %s AS %s\n", bundle.Manifest.Images[target.name], target.name)
		result.WriteString("ARG WWW_UID=33\nARG WWW_GID=33\nUSER root\n")
		result.WriteString("RUN docker-php-serversideup-set-id www-data ${WWW_UID}:${WWW_GID} \\\n")
		result.WriteString("    && docker-php-serversideup-set-file-permissions --owner ${WWW_UID}:${WWW_GID}")
		if includeHome && target.name != "runtime" {
			result.WriteString(" --dir /home/www-data")
		}
		result.WriteByte('\n')
		fmt.Fprintf(&result, "USER %s\n", target.user)
	}
	return result.String(), nil
}
