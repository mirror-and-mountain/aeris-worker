package apps

import "testing"

func TestValidIDRejectsMalformedAndReservedIDs(t *testing.T) {
	for _, id := range []string{"meros", "laravel", "my-app2"} {
		if !ValidID(id) {
			t.Errorf("ValidID(%q) = false", id)
		}
	}
	for _, id := range []string{"", "Meros", "2app", "-app", "my_app", "ssh", "runtime", "shared", "apps", "database"} {
		if ValidID(id) {
			t.Errorf("ValidID(%q) = true", id)
		}
	}
}

func TestRegisteredAppsAreValid(t *testing.T) {
	if len(IDs()) == 0 {
		t.Fatal("no apps registered")
	}
	for _, id := range IDs() {
		definition, ok := Lookup(id)
		if !ok || definition.ID != id || !ValidID(id) || definition.Label == "" || definition.Database == "" {
			t.Errorf("invalid registration for %q: %+v", id, definition)
		}
	}
}

func TestSupportsChecksRegisteredCapabilities(t *testing.T) {
	RegisterForTesting(t, Definition{ID: "plain", Label: "Plain", Database: "app"})
	if !Supports(Meros, PortalSync) || Supports("plain", PortalSync) || Supports("missing", PortalSync) {
		t.Fatal("capabilities were not resolved from the registry")
	}
}

func TestRegisteredAppsDescribeTheirLayout(t *testing.T) {
	for _, id := range IDs() {
		definition, _ := Lookup(id)
		if definition.DefaultSource() == "" || definition.CodeDir == nil || definition.AcceptsSource("unknown") {
			t.Errorf("%s has an incomplete layout: %+v", id, definition)
		}
	}
}

func TestLaravelDefinition(t *testing.T) {
	definition, _ := Lookup(Laravel)
	if definition.AcceptsSource("seed") || definition.DefaultSource() != "composer" || definition.CodePath("ignored") != "" || definition.Supports(WordPressCLI) {
		t.Fatalf("unexpected Laravel definition: %+v", definition)
	}
	for environment, want := range map[string][2]string{
		"development": {"local", "true"}, "staging": {"staging", "false"}, "production": {"production", "false"},
	} {
		got := definition.Environment(environment)
		if got["LARAVEL_APP_ENV"] != want[0] || got["LARAVEL_APP_DEBUG"] != want[1] {
			t.Errorf("%s variables = %v", environment, got)
		}
	}
	merosDefinition, _ := Lookup(Meros)
	if merosDefinition.CodePath("acme") != "public/wp-content/themes/acme" || merosDefinition.Environment("production") != nil {
		t.Fatalf("unexpected Meros layout: %+v", merosDefinition)
	}
}
