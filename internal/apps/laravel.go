package apps

// Laravel is a standard Laravel application.
const Laravel = "laravel"

func init() {
	register(Definition{
		ID: Laravel, Label: "Laravel", Database: "laravel",
		Sources:      []string{"composer", "git", "site"},
		CodeDir:      func(string) string { return "" },
		CodeExcludes: []string{"/vendor", "/node_modules", "/storage", "/bootstrap/cache", "/public/storage", "/public/hot"},
		SiteLocal: func(string) []string {
			return []string{".laravel-setup-lock", "bootstrap/cache/config.php", "public/hot"}
		},
		Variables: laravelVariables,
	})
}

// laravelVariables maps a site environment to Laravel's APP_ENV and APP_DEBUG.
func laravelVariables(environment string) map[string]string {
	appEnvironment, debug := "production", "false"
	switch environment {
	case "development", "":
		appEnvironment, debug = "local", "true"
	case "staging":
		appEnvironment = "staging"
	}
	return map[string]string{"LARAVEL_APP_ENV": appEnvironment, "LARAVEL_APP_DEBUG": debug}
}
