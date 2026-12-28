package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

func TestConfigureInstalledWorkerPreservesSettingsAndRequiresStoppedWorker(t *testing.T) {
	if runtime.GOOS != "darwin" || os.Geteuid() == 0 {
		t.Skip("requires a non-root macOS user with an isolated home")
	}
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	paths, err := currentInstallPaths()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{paths.root, paths.data} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(home, "bin")
	writeTestFile(t, filepath.Join(bin, "docker"), "#!/bin/sh\nprintf '%s\\n' '{\"NCPU\":4,\"MemTotal\":8589934592,\"MemoryLimit\":true,\"CpuCfsQuota\":true}'\n", 0700)
	config := installationConfig{
		Listen: "0.0.0.0:18084", Version: "v1.0.0-beta.1", InstallDir: paths.root,
		DataDir: paths.data, CredentialsDir: paths.credentials, Engine: "docker", Path: bin, Home: home,
		Resources: &installationResources{ServiceLimit: sites.ServiceLimit{CPUMillis: 2000, MemoryMB: 4096}},
	}
	previousVersion := version
	version = config.Version
	t.Cleanup(func() { version = previousVersion })
	if err := writeInstallationConfig(paths.root, config); err != nil {
		t.Fatal(err)
	}
	var output, errors bytes.Buffer
	if code := runConfigure(context.Background(), []string{"--cpu-millis", "2500"}, &output, &errors); code != 0 {
		t.Fatalf("configure returned %d: %s", code, errors.String())
	}
	data, err := os.ReadFile(filepath.Join(paths.root, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved installationConfig
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Resources == nil || saved.Resources.CPUMillis != 2500 || saved.Resources.MemoryMB != 4096 {
		t.Fatalf("saved unexpected settings: %#v", saved)
	}
	errors.Reset()
	if code := runConfigure(context.Background(), []string{"--max-environments", "2"}, &output, &errors); code != 0 {
		t.Fatalf("configure environment limit returned %d: %s", code, errors.String())
	}
	_, saved, err = loadInstallation()
	if err != nil || saved.Resources == nil || saved.Resources.MaxEnvironments != 2 {
		t.Fatalf("environment limit not persisted: %#v %v", saved.Resources, err)
	}
	errors.Reset()
	if code := runConfigure(context.Background(), []string{"--max-development-environments", "1", "--max-production-environments", "2"}, &output, &errors); code != 0 {
		t.Fatalf("configure type limits returned %d: %s", code, errors.String())
	}
	_, saved, err = loadInstallation()
	if err != nil || saved.Resources == nil || saved.Resources.EnvironmentTypeLimits["development"] != 1 ||
		saved.Resources.EnvironmentTypeLimits["production"] != 2 || saved.Resources.MaxEnvironments != 2 {
		t.Fatalf("environment type limits not persisted: %#v %v", saved.Resources, err)
	}
	policy := sites.HostingSizePolicy{"development": {"basic": {MaxEnvironments: 1, Resources: sites.DefaultAllocation("development")}}}
	encoded, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	errors.Reset()
	if code := runConfigure(context.Background(), []string{"--hosting-size-policy", string(encoded)}, &output, &errors); code != 0 {
		t.Fatalf("configure hosting size policy returned %d: %s", code, errors.String())
	}
	_, saved, err = loadInstallation()
	if err != nil || saved.Resources.HostingSizePolicy["development"]["basic"] != policy["development"]["basic"] {
		t.Fatalf("hosting size policy not persisted: %#v %v", saved.Resources, err)
	}
	errors.Reset()
	if code := runConfigure(context.Background(), []string{"--hosting-size-policy", "{}"}, &output, &errors); code != 0 {
		t.Fatalf("disable hosting size policy returned %d: %s", code, errors.String())
	}
	errors.Reset()
	if code := runConfigure(context.Background(), []string{"--max-environments", "-1"}, &output, &errors); code == 0 {
		t.Fatal("negative environment limit was accepted")
	}
	errors.Reset()
	if code := runConfigure(context.Background(), []string{"--ssh-bind-address", "0.0.0.0", "--ssh-public-host", "worker.example",
		"--ssh-firewall-mode", "manual", "--ssh-port-start", "52000", "--ssh-port-end", "52100"}, &output, &errors); code != 0 {
		t.Fatalf("configure SSH returned %d: %s", code, errors.String())
	}
	_, saved, err = loadInstallation()
	if err != nil || saved.SSHBindAddress != "0.0.0.0" || saved.SSHPublicHost != "worker.example" ||
		saved.SSHFirewallMode != "manual" || saved.SSHPortStart != 52000 || saved.SSHPortEnd != 52100 {
		t.Fatalf("SSH configuration not persisted: %#v %v", saved, err)
	}
	data, err = os.ReadFile(filepath.Join(paths.root, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	errors.Reset()
	if code := runConfigure(context.Background(), []string{"--ssh-bind-address", "not-an-ip"}, &output, &errors); code == 0 {
		t.Fatal("invalid bind address accepted")
	}
	if after, err := os.ReadFile(filepath.Join(paths.root, "config.json")); err != nil || !bytes.Equal(data, after) {
		t.Fatal("invalid SSH configuration was saved")
	}
	errors.Reset()
	if code := runConfigure(context.Background(), []string{"--ssh-firewall-mode", "managed"}, &output, &errors); code == 0 {
		t.Fatal("unsupported managed firewall was accepted on macOS")
	}
	if after, err := os.ReadFile(filepath.Join(paths.root, "config.json")); err != nil || !bytes.Equal(data, after) {
		t.Fatal("unsupported firewall configuration was saved")
	}
	lock, err := sites.AcquireWorkerDataLock(paths.data)
	if err != nil {
		t.Fatal(err)
	}
	errors.Reset()
	if code := runConfigure(context.Background(), []string{"--memory-mb", "4000"}, &output, &errors); code == 0 || !strings.Contains(errors.String(), "stop the worker") {
		t.Fatalf("active worker was not protected: %d %s", code, errors.String())
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	errors.Reset()
	if code := runConfigure(context.Background(), []string{"--cpu-millis", "4000"}, &output, &errors); code == 0 {
		t.Fatal("accepted a budget above detected host capacity")
	}
	after, err := os.ReadFile(filepath.Join(paths.root, "config.json"))
	if err != nil || !bytes.Equal(data, after) {
		t.Fatalf("failed change modified config: %v", err)
	}
	errors.Reset()
	if code := runConfigure(context.Background(), []string{"--memory-mb", "4000"}, &output, &errors); code != 0 {
		t.Fatalf("configure memory returned %d: %s", code, errors.String())
	}
	_, saved, err = loadInstallation()
	if err != nil || saved.Resources == nil || saved.Resources.CPUMillis != 2500 {
		t.Fatalf("CPU budget lost: %#v %v", saved, err)
	}
	configPath := filepath.Join(paths.root, "config.json")
	data, err = os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	fields["future_setting"] = json.RawMessage(`"keep me"`)
	unknown, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, unknown, 0644); err != nil {
		t.Fatal(err)
	}
	errors.Reset()
	if code := runConfigure(context.Background(), []string{"--memory-mb", "4000"}, &output, &errors); code == 0 || !strings.Contains(errors.String(), "unsupported fields") {
		t.Fatalf("unknown config fields were not protected: %d %s", code, errors.String())
	}

	after, err = os.ReadFile(configPath)
	if err != nil || !bytes.Equal(unknown, after) {
		t.Fatalf("unsupported config was modified: %v", err)
	}

}

func TestConfigureInstalledWorkerValidatesIdentityReservations(t *testing.T) {
	if runtime.GOOS != "darwin" || os.Geteuid() == 0 {
		t.Skip("requires a non-root macOS user with an isolated home")
	}
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	paths, err := currentInstallPaths()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{paths.root, filepath.Join(paths.data, "example")} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(home, "bin")
	writeTestFile(t, filepath.Join(bin, "docker"), "#!/bin/sh\nprintf '%s\\n' '{\"NCPU\":4,\"MemTotal\":8589934592,\"MemoryLimit\":true,\"CpuCfsQuota\":true}'\n", 0700)
	writeTestFile(t, filepath.Join(bin, "getent"), "#!/bin/sh\nexit 2\n", 0700)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	config := installationConfig{
		Listen: "0.0.0.0:18084", Version: "v1.0.0-beta.1", InstallDir: paths.root,
		DataDir: paths.data, CredentialsDir: paths.credentials, Engine: "docker", Path: bin, Home: home,
		SiteIDStart: 540000, SiteIDEnd: 540002,
		Resources: &installationResources{ServiceLimit: sites.ServiceLimit{CPUMillis: 3000, MemoryMB: 4096}},
	}
	previousVersion := version
	version = config.Version
	t.Cleanup(func() { version = previousVersion })
	if err := writeInstallationConfig(paths.root, config); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(paths.data, ".site-identities-initialized"), "true", 0600)
	writeTestFile(t, filepath.Join(paths.data, ".site-identities.json"), `{"start":540000,"end":540002,"next":540001,"reservations":{"540000":"example"}}`, 0600)
	journalPath := filepath.Join(paths.data, ".site-identities-journal")
	writeTestFile(t, journalPath, "\"identity-journal-v1\"\n540000 example", 0600)
	rec := struct {
		sites.Site
		Project  string `json:"project"`
		Identity struct {
			ID uint32 `json:"id"`
		} `json:"site_identity"`
	}{Site: sites.Site{Application: "meros", Slug: "example", Environment: "development", Resources: sites.DefaultAllocation("development")}, Project: "example"}
	rec.Identity.ID = 540000
	data, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(paths.data, "example", "site.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	var output, stderr bytes.Buffer
	if code := runConfigure(context.Background(), []string{"--memory-mb", "6144"}, &output, &stderr); code != 0 {
		t.Fatalf("configure with an isolated site returned %d: %s", code, stderr.String())
	}
	_, saved, err := loadInstallation()
	if err != nil || saved.Resources == nil || saved.Resources.MemoryMB != 6144 {
		t.Fatalf("expanded budget not saved: %#v %v", saved.Resources, err)
	}
	if err := os.WriteFile(journalPath, []byte(`"identity-journal-v1"`), 0600); err != nil {
		t.Fatal(err)
	}
	stderr.Reset()
	if code := runConfigure(context.Background(), []string{"--memory-mb", "5000"}, &output, &stderr); code == 0 || !strings.Contains(stderr.String(), "identity") {
		t.Fatalf("configure accepted a damaged identity journal: %d %s", code, stderr.String())
	}
	_, saved, err = loadInstallation()
	if err != nil || saved.Resources == nil || saved.Resources.MemoryMB != 6144 {
		t.Fatalf("failed configuration changed the budget: %#v %v", saved.Resources, err)
	}
}

func TestRemovedSizeFlagsAreRejected(t *testing.T) {
	for _, args := range [][]string{{"--size-presets", "recommended"}, {"--size-profiles-file", "/profiles.json"}, {"--max-sites", "1"}} {
		var output, stderr bytes.Buffer
		if code := runConfigure(context.Background(), args, &output, &stderr); code != 2 {
			t.Fatalf("configure accepted %v: %d %s", args, code, stderr.String())
		}
	}
	for _, args := range [][]string{{"--size-presets", "recommended"}, {"--max-sites", "1"}} {
		var output, stderr bytes.Buffer
		if code := runInstall(context.Background(), args, strings.NewReader(""), &output, &stderr); code != 2 {
			t.Fatalf("install accepted %v: %d %s", args, code, stderr.String())
		}
	}
}
