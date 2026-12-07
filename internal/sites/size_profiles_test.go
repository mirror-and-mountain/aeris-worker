package sites

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func testProfilePlan() ResourcePlan {
	return ResourcePlan{
		"development": DefaultAllocation("development"),
		"staging":     DefaultAllocation("staging"),
		"production":  DefaultAllocation("production"),
	}
}

func profileFile(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "profiles.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSizeProfilesLoadedOnceAndReported(t *testing.T) {
	want := SizeProfiles{"standard": testProfilePlan(), "expanded": testProfilePlan()}
	data, _ := json.Marshal(want)
	path := profileFile(t, data)
	t.Setenv("AERIS_SIZE_PROFILES_FILE", path)
	m := newTestManager(t, &fakeRunner{})
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	status, err := m.ResourceStatus()
	if err != nil || !reflect.DeepEqual(status.SizeProfiles, want) {
		t.Fatalf("status profiles = %#v, error %v", status.SizeProfiles, err)
	}
	delete(status.SizeProfiles["standard"], "development")
	status, err = m.ResourceStatus()
	if err != nil || !reflect.DeepEqual(status.SizeProfiles, want) {
		t.Fatalf("status profiles changed through returned map: %#v, %v", status.SizeProfiles, err)
	}
	m.hostBudget = ServiceLimit{CPUMillis: 10, MemoryMB: 16}
	m.siteLimit = 1
	_, err = m.admitSiteResources("development", want["standard"]["development"], "", want["standard"])
	if !errors.Is(err, ErrInsufficientResources) {
		t.Fatalf("advertised profile bypassed capacity admission: %v", err)
	}
}

func TestSizeProfilesAbsent(t *testing.T) {
	t.Setenv("AERIS_SIZE_PROFILES_FILE", "")
	t.Setenv("AERIS_SIZE_PRESETS", "")
	m := newTestManager(t, &fakeRunner{})
	status, err := m.ResourceStatus()
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(status)
	if err != nil || strings.Contains(string(data), `"size_profiles"`) {
		t.Fatalf("unexpected status JSON: %s (%v)", data, err)
	}
}

func TestRecommendedSizePresetsRequireExplicitOptIn(t *testing.T) {
	t.Setenv("AERIS_SIZE_PRESETS", "recommended")
	m := newTestManager(t, &fakeRunner{})
	status, err := m.ResourceStatus()
	if err != nil || status.SizePresets != "recommended" {
		t.Fatalf("preset status = %q, error %v", status.SizePresets, err)
	}
	t.Setenv("AERIS_SIZE_PRESETS", "invalid")
	if _, err := newManager(context.Background(), "unused", "unused", "docker", &fakeRunner{}); err == nil || !strings.Contains(err.Error(), "AERIS_SIZE_PRESETS") {
		t.Fatalf("invalid preset error = %v", err)
	}
}

func TestSizeProfilesAcceptIncreasingPartialSizes(t *testing.T) {
	larger := testProfilePlan()
	for name, allocation := range larger {
		allocation.WordPress.CPUMillis++
		allocation.Database.MemoryMB++
		larger[name] = allocation
	}
	want := SizeProfiles{"lightweight": testProfilePlan(), "expanded": larger}
	data, _ := json.Marshal(want)
	got, err := loadSizeProfiles(profileFile(t, data))
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("profiles = %#v, error %v", got, err)
	}
}

func TestInvalidSizeProfilesFailStartup(t *testing.T) {
	valid, _ := json.Marshal(SizeProfiles{"standard": testProfilePlan()})
	tests := []struct {
		name, data, message string
	}{
		{"empty file", "", "expected a JSON object"},
		{"empty object", "{}", "at least one"},
		{"null", "null", "expected a JSON object"},
		{"malformed", `{"standard":`, "invalid JSON"},
		{"trailing data", string(valid) + " {}", "unexpected data"},
		{"unknown profile", `{"secret-profile":{}}`, "unknown field"},
		{"duplicate profile", `{"standard":{},"standard":{}}`, "duplicate field"},
		{"missing environment", strings.Replace(string(valid), `"staging":`, `"unknown":`, 1), "unknown field"},
		{"unknown allocation field", strings.Replace(string(valid), `"wordpress":`, `"extra":`, 1), "unknown field"},
		{"unknown limit field", strings.Replace(string(valid), `"cpu_millis":`, `"cores":`, 1), "unknown field"},
		{"duplicate limit field", strings.Replace(string(valid), `"cpu_millis":500`, `"cpu_millis":500,"cpu_millis":500`, 1), "duplicate field"},
		{"missing limit field", strings.Replace(string(valid), `"cpu_millis":500,`, "", 1), "missing field cpu_millis"},
		{"missing disk", strings.Replace(string(valid), `"disk_mb":0`, `"disk_unknown":0`, 1), "unknown field"},
		{"disk quota", strings.Replace(string(valid), `"disk_mb":0`, `"disk_mb":1`, 1), "disk_mb must be zero"},
		{"negative disk quota", strings.Replace(string(valid), `"disk_mb":0`, `"disk_mb":-1`, 1), "disk_mb must be zero"},
		{"null cpu", strings.Replace(string(valid), `"cpu_millis":500`, `"cpu_millis":null`, 1), "must be an integer"},
		{"invalid cpu", strings.Replace(string(valid), `"cpu_millis":500`, `"cpu_millis":1`, 1), "positive bounded"},
		{"invalid ram", strings.Replace(string(valid), `"memory_mb":512`, `"memory_mb":1`, 1), "positive bounded"},
	}
	// Generate the non-development case without relying on JSON field ordering.
	invalidPlan := testProfilePlan()
	production := invalidPlan["production"]
	production.Editor = ServiceLimit{500, 512}
	invalidPlan["production"] = production
	badEnvironment, _ := json.Marshal(SizeProfiles{"standard": invalidPlan})
	tests = append(tests, struct{ name, data, message string }{"nondevelopment service", string(badEnvironment), "development-only"})
	incomplete := testProfilePlan()
	delete(incomplete, "staging")
	missingEnvironment, _ := json.Marshal(SizeProfiles{"standard": incomplete})
	tests = append(tests, struct{ name, data, message string }{"missing environment entry", string(missingEnvironment), "missing field staging"})
	lower := testProfilePlan()
	dev := lower["development"]
	dev.Editor.MemoryMB--
	lower["development"] = dev
	nonmonotonic, _ := json.Marshal(SizeProfiles{"lightweight": testProfilePlan(), "expanded": lower})
	tests = append(tests, struct{ name, data, message string }{"nonmonotonic skipped size", string(nonmonotonic), "must not be smaller"})
	lower = testProfilePlan()
	stage := lower["staging"]
	stage.SSH.CPUMillis--
	lower["staging"] = stage
	nonmonotonic, _ = json.Marshal(SizeProfiles{"standard": testProfilePlan(), "expanded": lower})
	tests = append(tests, struct{ name, data, message string }{"nonmonotonic cpu", string(nonmonotonic), "must not be smaller"})

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := profileFile(t, []byte(tc.data))
			t.Setenv("AERIS_SIZE_PROFILES_FILE", path)
			_, err := newManager(context.Background(), "unused", "unused", "podman", &fakeRunner{})
			if err == nil || !strings.Contains(err.Error(), "AERIS_SIZE_PROFILES_FILE") || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("error = %v, want %q", err, tc.message)
			}
			if strings.Contains(err.Error(), path) || strings.Contains(err.Error(), "secret-profile") {
				t.Fatalf("error exposes file or data: %v", err)
			}
		})
	}
	t.Run("unreadable file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "secret-filename")
		_, err := loadSizeProfiles(path)
		if err == nil || !strings.Contains(err.Error(), "cannot read file") || strings.Contains(err.Error(), path) {
			t.Fatalf("error = %v", err)
		}
	})
}
