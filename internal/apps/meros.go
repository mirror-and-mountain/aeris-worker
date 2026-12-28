package apps

import "path"

// Meros is the Meros WordPress theme app.
const Meros = "meros"

func init() {
	register(Definition{
		ID: Meros, Label: "Meros (WP)", Database: "wordpress",
		Capabilities: []Capability{WordPressCLI, WordPressAdmin, PortalSync, ThemeSeed, SearchReplace},
		Sources:      []string{"composer", "git", "site", "seed"},
		WorkspaceDir: "public",
		CodeDir: func(theme string) string {
			return path.Join("public", "wp-content", "themes", theme)
		},
		CodeExcludes: []string{".meros-sync"},
		SiteLocal: func(theme string) []string {
			return []string{
				".meros-git", ".meros-setup-lock", ".meros-sync",
				"wp-cli.yml", "wp-cli.local.yml", "public/wp-cli.yml", "public/wp-cli.local.yml", "public/wp-config.php",
				path.Join("public", "wp-content", "themes", theme, "bootstrap", "cache", "config.php"),
			}
		},
	})
}
