package cli

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mirror-and-mountain/aeris-worker/internal/networkguard"
	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

func TestValidateListenAddress(t *testing.T) {
	for _, address := range []string{"0.0.0.0:8081", "127.0.0.1:1024", "[::1]:65535", "localhost:8081"} {
		if err := validateListenAddress(address); err != nil {
			t.Errorf("validateListenAddress(%q): %v", address, err)
		}
	}
	for _, address := range []string{"example.com:8081", "0.0.0.0:0", "127.0.0.1:65536", "127.0.0.1:http"} {
		if err := validateListenAddress(address); err == nil {
			t.Errorf("validateListenAddress(%q) unexpectedly succeeded", address)
		}
	}
}

func TestMacOSServiceRequiresUnprivilegedPort(t *testing.T) {
	if err := validateServiceListenAddress("darwin", "0.0.0.0:443"); err == nil {
		t.Fatal("accepted a privileged macOS user-service port")
	}
	for _, platform := range []string{"darwin", "linux"} {
		if err := validateServiceListenAddress(platform, "0.0.0.0:18081"); err != nil {
			t.Fatalf("%s rejected an unprivileged port: %v", platform, err)
		}
	}
	if err := validateServiceListenAddress("linux", "0.0.0.0:443"); err != nil {
		t.Fatalf("Linux root service rejected port 443: %v", err)
	}
}

func TestMacOSUserInstallationPaths(t *testing.T) {
	if runtime.GOOS != "darwin" || os.Geteuid() == 0 {
		t.Skip("requires a non-root macOS user")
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
	for name, got := range map[string]string{
		"worker": paths.root, "data": paths.data, "credentials": paths.credentials,
		"command": paths.binLink, "service": paths.service, "update service": paths.updateService,
	} {
		if !strings.HasPrefix(got, home+string(os.PathSeparator)) {
			t.Errorf("%s path %q is outside the user home", name, got)
		}
	}
	if paths.sudo {
		t.Fatal("macOS service commands must not use sudo")
	}
	domain, err := launchDomain()
	if err != nil || domain != "gui/"+strconv.Itoa(os.Getuid()) {
		t.Fatalf("launch domain = %q, %v", domain, err)
	}
}

func TestReleaseTagMustBeVersionTag(t *testing.T) {
	for _, tag := range []string{"v1.2.3", "v2.0.0-rc.1", "v1.2.3+build.4"} {
		if !releaseTagPattern.MatchString(tag) {
			t.Errorf("%q should be accepted", tag)
		}
	}
	for _, tag := range []string{
		"main", "latest", "v1", "v1.2", "../v1.2.3",
		"v01.2.3", "v1.2.3-01", "v1.2.3-", "v1.2.3-alpha..one", "v1.2.3+",
	} {
		if releaseTagPattern.MatchString(tag) {
			t.Errorf("%q should be rejected", tag)
		}
	}
}

func TestInstallationResourceRecommendationsPreserveHeadroomAndConfirmationInput(t *testing.T) {
	for _, name := range []string{"AERIS_HOST_CPU_MILLIS", "AERIS_HOST_MEMORY_MB"} {
		t.Setenv(name, "")
	}
	host := sites.HostCapacity{
		Capacity: sites.ServiceLimit{CPUMillis: 8000, MemoryMB: 16384},
		Overhead: sites.ServiceLimit{CPUMillis: 800, MemoryMB: 1638},
	}
	input := strings.NewReader("\n\ninstall\n")
	var output bytes.Buffer
	selected, err := selectInstallationResources(input, &output, host, installationResources{}, nil)
	if err != nil || selected.ServiceLimit != host.Usable() {
		t.Fatalf("recommended resources = %#v, %v", selected, err)
	}
	if !confirm(input, &output, "Confirm: ", "install") {
		t.Fatal("resource prompts consumed the installation confirmation")
	}
	if !strings.Contains(output.String(), "remaining CPU, RAM and disk capacity") {
		t.Fatal("installation omitted the capacity message")
	}
}

func TestBundleResourceDefaultsAreEditableAndCheckedAgainstRealHost(t *testing.T) {
	for _, name := range []string{"AERIS_HOST_CPU_MILLIS", "AERIS_HOST_MEMORY_MB"} {
		t.Setenv(name, "")
	}
	host := sites.HostCapacity{Capacity: sites.ServiceLimit{CPUMillis: 4000, MemoryMB: 8192}, Overhead: sites.ServiceLimit{CPUMillis: 400, MemoryMB: 819}}
	defaults := installationResources{ServiceLimit: sites.ServiceLimit{CPUMillis: 3000, MemoryMB: 6000}}
	selected, err := selectInstallationResources(strings.NewReader("\n\n"), io.Discard, host, defaults, nil)
	if err != nil || !reflect.DeepEqual(*selected, defaults) {
		t.Fatalf("bundle defaults not applied: %#v %v", selected, err)
	}
	selected, err = selectInstallationResources(strings.NewReader("2000\n4096\n"), io.Discard, host, defaults, nil)
	if err != nil || selected.CPUMillis != 2000 || selected.MemoryMB != 4096 {
		t.Fatalf("bundle defaults not editable: %#v %v", selected, err)
	}
	defaults.CPUMillis = 4000
	if _, err := selectInstallationResources(strings.NewReader("\n\n"), io.Discard, host, defaults, nil); err == nil {
		t.Fatal("bundle estimate bypassed actual host capacity")
	}
}

func TestBundleInstallerForwardsResourceArgumentsAcrossPrivilegeModes(t *testing.T) {
	script, err := filepath.Abs("../../deploy/bundle/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []struct{ system, uid string }{{"Darwin", "1000"}, {"Linux", "0"}, {"Linux", "1000"}} {
		t.Run(mode.system+"-"+mode.uid, func(t *testing.T) {
			root := localTestDir(t)
			bin := filepath.Join(root, "bin")
			writeTestFile(t, filepath.Join(bin, "uname"), "#!/bin/sh\nprintf '%s\\n' \"$FAKE_SYSTEM\"\n", 0700)
			writeTestFile(t, filepath.Join(bin, "id"), "#!/bin/sh\nprintf '%s\\n' \"$FAKE_UID\"\n", 0700)
			writeTestFile(t, filepath.Join(bin, "sudo"), "#!/bin/sh\nexec \"$@\"\n", 0700)
			writeTestFile(t, filepath.Join(root, "aeris"), "#!/bin/sh\nprintf '%s\\n' \"$AERIS_HOST_CPU_MILLIS\" \"$AERIS_HOST_MEMORY_MB\" \"$@\"\n", 0700)
			writeTestFile(t, filepath.Join(root, "install-cloudflared.sh"), "#!/bin/sh\nprintf '%s\\n' cloudflared-helper\n", 0700)
			command := exec.Command("sh", script, "--unattended", "--cpu-millis", "1200", "--memory-mb", "1600")
			command.Dir = root
			command.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "FAKE_SYSTEM="+mode.system, "FAKE_UID="+mode.uid,
				"AERIS_HOST_CPU_MILLIS=1000", "AERIS_HOST_MEMORY_MB=1536")
			output, err := command.CombinedOutput()
			want := "cloudflared-helper\n1000\n1536\ninstall\n--bundle\n.\n--unattended\n--cpu-millis\n1200\n--memory-mb\n1600\n"
			if err != nil || string(output) != want {
				t.Fatalf("installer did not forward choices: %q, %v", output, err)
			}
		})
	}
}

func TestPrepareUnattendedInstallRequiresCompleteSafeDefaults(t *testing.T) {
	resources := &installationResources{ServiceLimit: sites.ServiceLimit{CPUMillis: 1800, MemoryMB: 3687}}
	if err := prepareUnattendedInstall(installationConfig{}, "linux", map[string]bool{}, "", ""); err == nil {
		t.Fatal("accepted unattended installation without bundled resource defaults")
	}
	if err := prepareUnattendedInstall(installationConfig{Resources: resources}, "linux", map[string]bool{}, "", ""); err == nil {
		t.Fatal("guessed Linux isolation settings for unattended installation")
	}
	provided := map[string]bool{"network-uplinks": true, "network-protected-subnets": true, "site-id-start": true, "site-id-end": true}
	if err := prepareUnattendedInstall(installationConfig{Resources: resources}, "linux", provided, "eth0", "10.0.0.0/8"); err != nil {
		t.Fatalf("rejected explicit Linux isolation settings: %v", err)
	}
	if !provided["cpu-millis"] || !provided["memory-mb"] {
		t.Fatal("did not select the bundled CPU and memory defaults")
	}
	if err := prepareUnattendedInstall(installationConfig{Resources: resources}, "darwin", map[string]bool{}, "", ""); err != nil {
		t.Fatalf("rejected unattended macOS installation: %v", err)
	}
}

func TestInstallationResourcePromptsPreserveDevelopmentPresets(t *testing.T) {
	t.Setenv("AERIS_HOST_CPU_MILLIS", "1000")
	t.Setenv("AERIS_HOST_MEMORY_MB", "1536")
	host := sites.HostCapacity{
		Capacity: sites.ServiceLimit{CPUMillis: 2000, MemoryMB: 2048},
		Overhead: sites.ServiceLimit{CPUMillis: 250, MemoryMB: 256},
	}
	selected, err := selectInstallationResources(strings.NewReader("\n\n"), io.Discard, host, installationResources{}, nil)
	if err != nil || selected.CPUMillis != 1000 || selected.MemoryMB != 1536 {
		t.Fatalf("development presets were not preserved: %#v, %v", selected, err)
	}
	t.Setenv("AERIS_HOST_MEMORY_MB", "invalid")
	if _, err := selectInstallationResources(strings.NewReader("\n"), io.Discard, host, installationResources{}, nil); err == nil {
		t.Fatal("invalid preset silently replaced with detected capacity")
	}
}

func TestInstallationResourceOverridesValidateBeforeInstallation(t *testing.T) {
	host := sites.HostCapacity{
		Capacity: sites.ServiceLimit{CPUMillis: 4000, MemoryMB: 6144},
		Overhead: sites.ServiceLimit{CPUMillis: 400, MemoryMB: 614},
	}
	provided := map[string]bool{"cpu-millis": true, "memory-mb": true}
	custom := installationResources{ServiceLimit: sites.ServiceLimit{CPUMillis: 3000, MemoryMB: 5120}}
	selected, err := selectInstallationResources(strings.NewReader(""), io.Discard, host, custom, provided)
	if err != nil || !reflect.DeepEqual(*selected, custom) {
		t.Fatalf("explicit overrides = %#v, %v", selected, err)
	}
	for _, invalid := range []installationResources{
		{ServiceLimit: sites.ServiceLimit{CPUMillis: 3601, MemoryMB: 5120}},
		{ServiceLimit: sites.ServiceLimit{CPUMillis: 3000, MemoryMB: 5531}},
		{ServiceLimit: sites.ServiceLimit{CPUMillis: 0, MemoryMB: 5120}},
	} {
		if _, err := selectInstallationResources(strings.NewReader(""), io.Discard, host, invalid, provided); err == nil {
			t.Fatalf("invalid resource override accepted: %#v", invalid)
		}
	}
	for _, name := range []string{"AERIS_HOST_CPU_MILLIS", "AERIS_HOST_MEMORY_MB"} {
		t.Setenv(name, "")
	}
	if _, err := selectInstallationResources(strings.NewReader(""), io.Discard, host, installationResources{}, nil); err == nil {
		t.Fatal("closed input silently accepted recommendation")
	}
}

func TestInstalledResourcesSurviveServiceStartupWithoutBreakingLegacyEnvironment(t *testing.T) {
	for _, name := range []string{
		"PATH", "HOME", "DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH",
		"CONTAINER_HOST", "CONTAINER_CONNECTION", "AERIS_HOST_CPU_MILLIS", "AERIS_HOST_MEMORY_MB", "AERIS_MAX_ENVIRONMENTS",
		"AERIS_MAX_DEVELOPMENT_ENVIRONMENTS", "AERIS_MAX_STAGING_ENVIRONMENTS", "AERIS_MAX_PRODUCTION_ENVIRONMENTS",
		"AERIS_HOSTING_SIZE_POLICY", "AERIS_DEFAULT_RUNTIME_VERSION", "AERIS_DEFAULT_RUNTIME_REFERENCE",
	} {
		t.Setenv(name, os.Getenv(name))
	}
	config := installationConfig{Path: "/usr/bin:/bin", Home: t.TempDir(),
		RuntimeVersion:   "v1.2.3",
		RuntimeReference: "ghcr.io/mirror-and-mountain/aeris-worker-release@sha256:" + strings.Repeat("a", 64),
		Resources: &installationResources{ServiceLimit: sites.ServiceLimit{CPUMillis: 3000, MemoryMB: 5120}, MaxEnvironments: 3,
			EnvironmentTypeLimits: sites.EnvironmentTypeLimits{"development": 1},
			HostingSizePolicy: sites.HostingSizePolicy{"development": {"basic": {
				MaxEnvironments: 1, Resources: sites.DefaultAllocation("development"),
			}}}},
	}
	if err := configureServiceEnvironment(config); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("AERIS_HOST_CPU_MILLIS") != "3000" || os.Getenv("AERIS_HOST_MEMORY_MB") != "5120" || os.Getenv("AERIS_MAX_ENVIRONMENTS") != "3" {
		t.Fatal("saved resources lost at service startup")
	}
	if os.Getenv("AERIS_MAX_DEVELOPMENT_ENVIRONMENTS") != "1" || os.Getenv("AERIS_MAX_STAGING_ENVIRONMENTS") != "0" {
		t.Fatal("saved type limits lost at service startup")
	}
	if os.Getenv("AERIS_DEFAULT_RUNTIME_VERSION") != config.RuntimeVersion ||
		os.Getenv("AERIS_DEFAULT_RUNTIME_REFERENCE") != config.RuntimeReference {
		t.Fatal("selected runtime release lost at service startup")
	}
	policy, err := sites.ParseHostingSizePolicy(os.Getenv("AERIS_HOSTING_SIZE_POLICY"))
	if err != nil || policy["development"]["basic"] != config.Resources.HostingSizePolicy["development"]["basic"] {
		t.Fatalf("saved hosting size policy lost at service startup: %#v %v", policy, err)
	}
	config.Resources = nil
	config.RuntimeVersion, config.RuntimeReference = "", ""
	t.Setenv("AERIS_HOST_CPU_MILLIS", "1000")
	t.Setenv("AERIS_HOST_MEMORY_MB", "1536")
	t.Setenv("AERIS_MAX_ENVIRONMENTS", "7")
	if err := configureServiceEnvironment(config); err != nil || os.Getenv("AERIS_HOST_CPU_MILLIS") != "1000" || os.Getenv("AERIS_HOST_MEMORY_MB") != "1536" || os.Getenv("AERIS_MAX_ENVIRONMENTS") != "7" {
		t.Fatalf("legacy installation environment changed: %v", err)
	}
	if os.Getenv("AERIS_DEFAULT_RUNTIME_VERSION") != "" || os.Getenv("AERIS_DEFAULT_RUNTIME_REFERENCE") != "" {
		t.Fatal("legacy installation inherited an unrelated runtime selection")
	}
}

func TestBundleBinaryMustMatchHostTarget(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := validateBundleBinary(binary); err != nil {
		t.Fatalf("current Go test executable did not validate: %v", err)
	}
}

func TestBundleResourceMetadataWithoutSizeAdvertising(t *testing.T) {
	root := localTestDir(t)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := copyRegularFile(executable, filepath.Join(root, "aeris"), 0755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root, "install.sh"), "#!/bin/sh\n", 0755)
	for _, name := range []string{"compose.yaml", "compose.setup.yaml", "compose.dev.yaml", "Dockerfile", "setup.sh", "deny-git.conf"} {
		writeTestFile(t, filepath.Join(root, "deploy", "wordpress", name), "fixture", 0644)
	}
	ca, cert, key, _, _ := createSyntheticMutualTLS(t)
	for name, contents := range map[string]string{
		"ca.crt": string(ca), "worker.crt": string(cert), "worker.key": string(key), "token": strings.Repeat("x", 32),
	} {
		writeTestFile(t, filepath.Join(root, "credentials", name), contents, 0600)
	}
	cloudflaredPath := filepath.Join(root, "fake-bin")
	if err := os.Mkdir(cloudflaredPath, 0700); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, metadata   string
		resources        bool
		cloudflared      bool
		cloudflaredWorks bool
	}{
		{name: "no defaults", metadata: `{"listen":"0.0.0.0:18084","version":"v1.2.3"}`},
		{name: "resource defaults", metadata: `{"listen":"0.0.0.0:18084","version":"v1.2.3","resources":{"cpu_millis":1800,"memory_mb":3687}}`, resources: true},
		{name: "required executable missing", metadata: `{"listen":"0.0.0.0:18084","version":"v1.2.3","cloudflared_required":true}`, cloudflared: true},
		{name: "required executable available", metadata: `{"listen":"0.0.0.0:18084","version":"v1.2.3","cloudflared_required":true}`, cloudflared: true, cloudflaredWorks: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("PATH", cloudflaredPath)
			if test.cloudflaredWorks {
				writeTestFile(t, filepath.Join(cloudflaredPath, "cloudflared"), "#!/bin/sh\n[ \"$1\" = \"--version\" ]\n", 0700)
			} else if err := os.Remove(filepath.Join(cloudflaredPath, "cloudflared")); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(root, "bundle.json"), test.metadata, 0644)
			config, err := validateBundle(root)
			if test.cloudflared && !test.cloudflaredWorks {
				if err == nil || !strings.Contains(err.Error(), "requires a working cloudflared executable") {
					t.Fatalf("required cloudflared check error = %v", err)
				}
				return
			}
			if err != nil || (config.Resources != nil) != test.resources {
				t.Fatalf("bundle resources = %#v, error %v", config.Resources, err)
			}
			if test.resources && (config.Resources.CPUMillis != 1800 || config.Resources.MemoryMB != 3687) {
				t.Fatalf("unexpected defaults: %#v", config.Resources)
			}
		})
	}
	expected := &installationResources{
		ServiceLimit:          sites.ServiceLimit{CPUMillis: 1800, MemoryMB: 3687},
		MaxEnvironments:       4,
		EnvironmentTypeLimits: sites.EnvironmentTypeLimits{"development": 2, "staging": 0, "production": 0},
		HostingSizePolicy: sites.HostingSizePolicy{"development": {"0": {
			MaxEnvironments: 1, Resources: sites.DefaultAllocation("development"),
		}}},
	}
	metadata, err := json.Marshal(bundleConfig{Listen: "0.0.0.0:18084", Version: "v1.2.3", Resources: expected})
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root, "bundle.json"), string(metadata), 0644)
	config, err := validateBundle(root)
	if err != nil || !reflect.DeepEqual(config.Resources, expected) {
		t.Fatalf("capacity policy bundle = %#v, error %v", config.Resources, err)
	}
	host := sites.HostCapacity{Capacity: sites.ServiceLimit{CPUMillis: 2000, MemoryMB: 4096},
		Overhead: sites.ServiceLimit{CPUMillis: 200, MemoryMB: 409}}
	selected, err := selectInstallationResources(strings.NewReader(""), io.Discard, host, *config.Resources,
		map[string]bool{"cpu-millis": true, "memory-mb": true})
	if err != nil || !reflect.DeepEqual(selected, expected) {
		t.Fatalf("selected capacity policy = %#v, error %v", selected, err)
	}
	runtimeReference := "ghcr.io/mirror-and-mountain/aeris-worker-release@sha256:" + strings.Repeat("a", 64)
	metadata, err = json.Marshal(bundleConfig{Listen: "0.0.0.0:18084", Version: "v1.2.3",
		RuntimeVersion: "v2.3.4", RuntimeReference: runtimeReference})
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root, "bundle.json"), string(metadata), 0644)
	config, err = validateBundle(root)
	if err != nil || config.RuntimeVersion != "v2.3.4" || config.RuntimeReference != runtimeReference {
		t.Fatalf("runtime release bundle = %#v, error %v", config, err)
	}
	for _, invalid := range []string{
		`{"listen":"0.0.0.0:18084","version":"v1.2.3","runtime_version":"v2.3.4"}`,
		`{"listen":"0.0.0.0:18084","version":"v1.2.3","runtime_reference":"` + runtimeReference + `"}`,
		`{"listen":"0.0.0.0:18084","version":"v1.2.3","runtime_version":"latest","runtime_reference":"` + runtimeReference + `"}`,
	} {
		writeTestFile(t, filepath.Join(root, "bundle.json"), invalid, 0644)
		if _, err := validateBundle(root); err == nil {
			t.Fatalf("accepted invalid runtime bundle metadata: %s", invalid)
		}
	}
	writeTestFile(t, filepath.Join(root, "bundle.json"), `{"listen":"0.0.0.0:18084","version":"v1.2.3","resources":{"cpu_millis":1800,"memory_mb":3687,"max_sites":1}}`, 0644)
	if _, err := validateBundle(root); err == nil {
		t.Fatal("accepted removed bundle site limit")
	}
}

func TestBundleCertificatesRequireTrustedServerCertificateWithSAN(t *testing.T) {
	root := localTestDir(t)
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	caTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Aeris test CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	workerKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	workerTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "worker.example.test"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		DNSNames:    []string{"worker.example.test"},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		KeyUsage:    x509.KeyUsageDigitalSignature,
	}
	workerDER, err := x509.CreateCertificate(rand.Reader, workerTemplate, caTemplate, &workerKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	certPath, caPath := filepath.Join(root, "worker.crt"), filepath.Join(root, "ca.crt")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: workerDER}), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0600); err != nil {
		t.Fatal(err)
	}
	if err := validateBundleCertificates(certPath, caPath); err != nil {
		t.Fatalf("valid worker certificate rejected: %v", err)
	}
}

func TestConfirmRequiresExactLine(t *testing.T) {
	for _, test := range []struct {
		input string
		want  bool
	}{
		{"uninstall /home/example/aeris-worker\n", true},
		{"uninstall /home/example/aeris-worker-extra\n", false},
		{"yes\n", false},
		{"uninstall /home/example/aeris-worker", false},
	} {
		var output bytes.Buffer
		got := confirm(strings.NewReader(test.input), &output, "confirm: ", "uninstall /home/example/aeris-worker")
		if got != test.want {
			t.Errorf("confirm(%q) = %t, want %t", test.input, got, test.want)
		}
	}
}

func TestRenderServiceEscapesPlatformPaths(t *testing.T) {
	paths := installPaths{
		root:      `/Users/example/Worker "one"`,
		data:      "/Users/example/data&logs",
		serviceOS: "linux",
	}
	unit, err := renderService(paths, installationConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(unit, `ExecStart="/Users/example/Worker \"one\"/aeris" serve-installed`) ||
		!strings.Contains(unit, "After=network-online.target docker.service") {
		t.Fatalf("systemd unit did not quote executable path: %s", unit)
	}
	paths.serviceOS = "darwin"
	plist, err := renderService(paths, installationConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plist, "Worker &#34;one&#34;") || !strings.Contains(plist, "/Users/example/logs/worker.log") {
		t.Fatalf("launchd plist did not XML-escape paths: %s", plist)
	}
}

func TestNetworkGuardInstallationConfiguration(t *testing.T) {
	config, err := parseNetworkGuardConfig("eth0,eth1", "10.20.0.0/16,2001:4860::/32")
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	var decoded networkguard.Config
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if _, err := networkguard.Transaction(decoded); err != nil {
		t.Fatalf("serialized policy no longer validates: %v", err)
	}
	for _, test := range []struct {
		uplinks   string
		protected string
	}{
		{"", ""},
		{"eth0;flush", ""},
		{"eth0,eth0", ""},
		{"eth0", "10.20.0.1/16"},
	} {
		if _, err := parseNetworkGuardConfig(test.uplinks, test.protected); err == nil {
			t.Errorf("accepted network config %#v", test)
		}
	}
	for _, test := range [][2]uint32{{0, 0}, {540000, 539999}, {540000, 610000}} {
		if err := validateSiteIDRange(test[0], test[1]); err == nil {
			t.Errorf("accepted site ID range %v", test)
		}
	}
	if err := validateSiteIDRange(540000, 540255); err != nil {
		t.Fatalf("valid site ID range rejected: %v", err)
	}
	if err := validateDockerRuntimeList([]byte(`{"runc":{},"runsc":{}}`), "runsc"); err != nil {
		t.Fatal(err)
	}
	if err := validateDockerRuntimeList([]byte(`{"runc":{}}`), "runsc"); err == nil {
		t.Fatal("accepted Docker without runsc")
	}

	paths := installPaths{root: "/opt/aeris-worker", serviceOS: "linux"}
	if _, err := renderDockerNetworkGuardDropIn(paths, installationConfig{}); err == nil {
		t.Fatal("rendered a drop-in without network isolation settings")
	}
	installConfig := installationConfig{NetworkGuard: config}
	dropIn, err := renderDockerNetworkGuardDropIn(paths, installConfig)
	if err != nil || !strings.Contains(dropIn, `ExecStartPre="/opt/aeris-worker/aeris" network-guard apply`) {
		t.Fatalf("invalid Docker network guard drop-in %q: %v", dropIn, err)
	}
}

func TestRenderUpdateServiceRunsIndependentlyAndRecoversAtBoot(t *testing.T) {
	paths := installPaths{
		root:      `/opt/Aeris "worker"`,
		serviceOS: "linux",
	}
	config := installationConfig{Path: "/usr/bin:/bin", Home: "/root"}
	unit, err := renderUpdateService(paths, config)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{
		"Type=oneshot", `ExecStart="/opt/Aeris \"worker\"/aeris" update-executor`,
		"TimeoutStartSec=0", "WantedBy=multi-user.target",
	} {
		if !strings.Contains(unit, expected) {
			t.Errorf("systemd update service missing %q: %s", expected, unit)
		}
	}
	if strings.Contains(unit, "PartOf=aeris-worker.service") || strings.Contains(unit, "BindsTo=aeris-worker.service") {
		t.Fatalf("update service is coupled to worker service: %s", unit)
	}
	paths.serviceOS = "darwin"
	plist, err := renderUpdateService(paths, config)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plist, workerUpdateLaunchLabel) || !strings.Contains(plist, "<key>RunAtLoad</key><true/>") ||
		!strings.Contains(plist, "<key>KeepAlive</key><false/>") {
		t.Fatalf("launchd update service does not provide boot recovery: %s", plist)
	}
}

func TestInstallationUpdateRestoresBinaryTemplatesAndConfig(t *testing.T) {
	root := localTestDir(t)
	wordpress := filepath.Join(root, "deploy", "wordpress")
	if err := os.MkdirAll(wordpress, 0700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root, "aeris"), "old binary", 0755)
	writeTestFile(t, filepath.Join(wordpress, "compose.yaml"), "old template", 0644)
	oldConfig := `{"version":"v1.0.0","resources":{"cpu_millis":3500,"memory_mb":5120}}` + "\n"
	writeTestFile(t, filepath.Join(root, "config.json"), oldConfig, 0644)

	workspace := filepath.Join(root, ".update")
	stagedTemplates := filepath.Join(workspace, "wordpress")
	if err := os.MkdirAll(stagedTemplates, 0700); err != nil {
		t.Fatal(err)
	}
	stagedBinary := filepath.Join(workspace, "aeris")
	writeTestFile(t, stagedBinary, "new binary", 0755)
	writeTestFile(t, filepath.Join(stagedTemplates, "compose.yaml"), "new template", 0644)
	update, err := replaceInstallationArtifacts(root, workspace, stagedBinary, stagedTemplates, installationConfig{
		Version: "v2.0.0", InstallDir: root,
		Resources: &installationResources{ServiceLimit: sites.ServiceLimit{CPUMillis: 3500, MemoryMB: 5120}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(root, "aeris")); err != nil || string(got) != "new binary" {
		t.Fatalf("updated binary = %q, %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(wordpress, "compose.yaml")); err != nil || string(got) != "new template" {
		t.Fatalf("updated template = %q, %v", got, err)
	}
	updatedConfigData, err := os.ReadFile(filepath.Join(root, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var updatedConfig installationConfig
	if err := json.Unmarshal(updatedConfigData, &updatedConfig); err != nil || updatedConfig.Version != "v2.0.0" {
		t.Fatalf("updated config = %q, %v", updatedConfigData, err)
	}
	if updatedConfig.Resources == nil || updatedConfig.Resources.CPUMillis != 3500 || updatedConfig.Resources.MemoryMB != 5120 {
		t.Fatalf("update lost configured resources: %#v", updatedConfig.Resources)
	}
	configInfo, err := os.Stat(filepath.Join(root, "config.json"))
	if err != nil || configInfo.Mode().Perm() != 0644 {
		t.Fatalf("updated config mode = %v, %v; want readable 0644", configInfo, err)
	}
	if err := update.Rollback(); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(root, "aeris")); err != nil || string(got) != "old binary" {
		t.Fatalf("restored binary = %q, %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(wordpress, "compose.yaml")); err != nil || string(got) != "old template" {
		t.Fatalf("restored template = %q, %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(root, "config.json")); err != nil || string(got) != oldConfig {
		t.Fatalf("restored config = %q, %v", got, err)
	}
}

func TestReplaceInstallationConfigMakesPrivateConfigReadableWithoutMakingItWritable(t *testing.T) {
	root := localTestDir(t)
	configPath := filepath.Join(root, "config.json")
	writeTestFile(t, configPath, `{"version":"v1.0.0"}`, 0600)
	if err := replaceInstallationConfig(root, installationConfig{Version: "v2.0.0"}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := info.Mode().Perm(), os.FileMode(0644); got != want {
		t.Fatalf("config mode = %04o, want %04o", got, want)
	}
}

func TestInstallExplicitlyReattachesAndPreservesPrivateAerisData(t *testing.T) {
	root := localTestDir(t)
	bundle := filepath.Join(root, "bundle")
	if err := os.MkdirAll(filepath.Join(bundle, "credentials"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(bundle, "deploy", "wordpress"), 0700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(bundle, "aeris"), "#!/bin/sh\nexit 0\n", 0755)
	for _, name := range []string{"worker.crt", "worker.key", "ca.crt", "token"} {
		writeTestFile(t, filepath.Join(bundle, "credentials", name), strings.Repeat("x", 40), 0600)
	}
	for _, name := range []string{"compose.yaml", "compose.setup.yaml", "compose.dev.yaml", "Dockerfile", "setup.sh", "deny-git.conf"} {
		writeTestFile(t, filepath.Join(bundle, "deploy", "wordpress", name), "template", 0644)
	}
	paths := installPaths{
		root:          filepath.Join(root, "install", "aeris-worker"),
		data:          filepath.Join(root, "preserved", "aeris-worker"),
		credentials:   filepath.Join(root, "etc", "aeris-worker", "credentials"),
		service:       filepath.Join(root, "service", "aeris-worker.service"),
		updateService: filepath.Join(root, "service", "aeris-worker-update.service"),
		binLink:       filepath.Join(root, "bin", "aeris"),
		serviceOS:     "linux",
	}
	if err := os.MkdirAll(paths.data, 0700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(paths.data, ".worker.lock"), "", 0600)
	siteDir := filepath.Join(paths.data, "example")
	writeTestFile(t, filepath.Join(siteDir, "site.json"), `{"slug":"example","project":"aeris-example-012345abcdef"}`, 0600)
	writeTestFile(t, filepath.Join(siteDir, "site-data", "database.sql"), "preserve this database", 0600)
	config := installationConfig{
		Listen: "0.0.0.0:8081", Version: "v1.2.3",
		InstallDir: paths.root, DataDir: paths.data,
		CredentialsDir: paths.credentials, Engine: "docker", ReuseData: true,
	}
	if err := ensureNewInstallWithData(paths, false); err == nil {
		t.Fatal("reattachment was allowed without explicit opt-in")
	}
	lock, err := sites.AcquireWorkerDataLock(paths.data)
	if err != nil {
		t.Fatal(err)
	}
	if err := installBundle(bundle, paths, config); err == nil {
		t.Fatal("reattached data while another worker held its lock")
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := installBundle(bundle, paths, config); err != nil {
		t.Fatalf("reattach valid Aeris data: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(siteDir, "site-data", "database.sql")); err != nil || string(got) != "preserve this database" {
		t.Fatalf("reattached site data = %q, %v", got, err)
	}
	lock, err = sites.AcquireWorkerDataLock(paths.data)
	if err != nil {
		t.Fatalf("reattachment did not release its data lock: %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestInstallBundleCopiesPrivateFilesWithoutHostCommands(t *testing.T) {
	root := localTestDir(t)
	bundle := filepath.Join(root, "bundle")
	if err := os.MkdirAll(filepath.Join(bundle, "credentials"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(bundle, "deploy", "wordpress"), 0700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(bundle, "aeris"), "#!/bin/sh\nexit 0\n", 0755)
	for _, name := range []string{"worker.crt", "worker.key", "ca.crt", "token"} {
		writeTestFile(t, filepath.Join(bundle, "credentials", name), strings.Repeat("x", 40), 0644)
	}
	for _, name := range []string{"compose.yaml", "compose.setup.yaml", "compose.dev.yaml", "Dockerfile", "setup.sh", "deny-git.conf"} {
		writeTestFile(t, filepath.Join(bundle, "deploy", "wordpress", name), "template", 0644)
	}
	paths := installPaths{
		root:          filepath.Join(root, "install", "aeris-worker"),
		data:          filepath.Join(root, "data", "aeris-worker"),
		credentials:   filepath.Join(root, "etc", "aeris-worker", "credentials"),
		service:       filepath.Join(root, "service", "aeris-worker.service"),
		updateService: filepath.Join(root, "service", "aeris-worker-update.service"),
		binLink:       filepath.Join(root, "bin", "aeris"),
		serviceOS:     "linux",
	}
	config := installationConfig{
		Listen: "0.0.0.0:8081", Version: "v1.2.3", InstallDir: paths.root,
		DataDir: paths.data, CredentialsDir: paths.credentials, Engine: "docker",
		Resources: &installationResources{ServiceLimit: sites.ServiceLimit{CPUMillis: 3000, MemoryMB: 5120}},
	}
	if err := installBundle(bundle, paths, config); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(paths.root, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved installationConfig
	if err := json.Unmarshal(data, &saved); err != nil || saved.Resources == nil || !reflect.DeepEqual(*saved.Resources, *config.Resources) {
		t.Fatalf("installation did not persist resource choices: %#v, %v", saved.Resources, err)
	}
	for _, path := range []string{
		filepath.Join(paths.root, "aeris"),
		filepath.Join(paths.credentials, "worker.key"),
		filepath.Join(paths.root, "config.json"),
		filepath.Join(paths.root, "deploy", "wordpress", "compose.yaml"),
		paths.service,
		paths.updateService,
		paths.binLink,
	} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("expected installed path %s: %v", path, err)
		}
	}
	for _, path := range []string{paths.data, paths.credentials} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0077 != 0 {
			t.Errorf("%s is not private: %o", path, info.Mode().Perm())
		}
	}
	info, err := os.Stat(filepath.Join(paths.credentials, "worker.key"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Errorf("private key mode = %o, want 0600", info.Mode().Perm())
	}
}

func TestInstallRefusesExistingDirectory(t *testing.T) {
	root := localTestDir(t)
	paths := installPaths{root: filepath.Join(root, "install"), service: filepath.Join(root, "service")}
	if err := os.MkdirAll(paths.root, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(paths.root, "keep")
	writeTestFile(t, marker, "unchanged", 0600)
	if err := ensureNewInstall(paths); err == nil {
		t.Fatal("expected duplicate install to be refused")
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "unchanged" {
		t.Fatalf("existing install was modified: %q, %v", data, err)
	}
}

func TestInstallRefusesExistingAerisCommandWithoutOverwritingIt(t *testing.T) {
	root := localTestDir(t)
	paths := installPaths{
		root:        filepath.Join(root, "install"),
		data:        filepath.Join(root, "data"),
		credentials: filepath.Join(root, "credentials"),
		service:     filepath.Join(root, "service", "aeris-worker.service"),
		binLink:     filepath.Join(root, "bin", "aeris"),
	}
	writeTestFile(t, paths.binLink, "existing command", 0755)
	if err := ensureNewInstall(paths); err == nil {
		t.Fatal("expected an existing aeris command to block installation")
	}
	if data, err := os.ReadFile(paths.binLink); err != nil || string(data) != "existing command" {
		t.Fatalf("existing command was modified: %q, %v", data, err)
	}
}

func TestCopyTreeRespectsRequiredModesWithRestrictiveUmask(t *testing.T) {
	if os.Getenv("AERIS_TEST_COPY_UMASK") == "1" {
		root := os.Getenv("AERIS_TEST_COPY_ROOT")
		if err := copyTree(filepath.Join(root, "source"), filepath.Join(root, "destination")); err != nil {
			t.Fatal(err)
		}
		if err := copyRegularFile(filepath.Join(root, "source", "template"), filepath.Join(root, "credential"), 0600); err != nil {
			t.Fatal(err)
		}
		return
	}
	root := localTestDir(t)
	source := filepath.Join(root, "source")
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(source, "template"), "content", 0600)
	writeTestFile(t, filepath.Join(source, "script"), "content", 0700)
	command := exec.Command("sh", "-c", `umask 077; exec "$1" -test.run '^TestCopyTreeRespectsRequiredModesWithRestrictiveUmask$'`, "sh", os.Args[0])
	command.Env = append(os.Environ(), "AERIS_TEST_COPY_UMASK=1", "AERIS_TEST_COPY_ROOT="+root)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("copy under restrictive umask: %v: %s", err, output)
	}
	for path, mode := range map[string]os.FileMode{
		"destination/template": 0644, "destination/script": 0755, "credential": 0600,
	} {
		info, err := os.Stat(filepath.Join(root, path))
		if err != nil || info.Mode().Perm() != mode {
			t.Fatalf("%s mode = %v, %v; want %o", path, info, err, mode)
		}
	}
}

func TestCopyTreeRejectsSymlinks(t *testing.T) {
	root := localTestDir(t)
	source, destination := filepath.Join(root, "source"), filepath.Join(root, "destination")
	if err := os.MkdirAll(source, 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "outside")
	writeTestFile(t, target, "outside", 0600)
	if err := os.Symlink(target, filepath.Join(source, "link")); err != nil {
		t.Fatal(err)
	}
	if err := copyTree(source, destination); err == nil {
		t.Fatal("copyTree accepted a symlink")
	}
	if _, err := os.Lstat(filepath.Join(destination, "link")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("symlink was copied: %v", err)
	}
}

func TestServiceStartCallsOnlyUserSystemd(t *testing.T) {
	paths := installPaths{serviceOS: "linux"}
	var calls [][]string
	fake := func(_ context.Context, name string, args ...string) error {
		calls = append(calls, append([]string{name}, args...))
		return nil
	}
	if err := serviceStart(context.Background(), paths, fake); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"systemctl", "daemon-reload"},
		{"systemctl", "enable", "aeris-worker-update.service"},
		{"systemctl", "enable", "--now", "aeris-worker.service"},
	}
	if len(calls) != len(want) {
		t.Fatalf("calls = %#v, want %#v", calls, want)
	}
	for i := range want {
		if strings.Join(calls[i], " ") != strings.Join(want[i], " ") {
			t.Errorf("call %d = %#v, want %#v", i, calls[i], want[i])
		}
	}
}

func TestLaunchctlPrintKeepsRoutineStatusQuiet(t *testing.T) {
	dir := localTestDir(t)
	writeTestFile(t, filepath.Join(dir, "launchctl"), `#!/bin/sh
case "$2" in
  loaded) echo "verbose service status"; exit 0 ;;
  missing) echo "service not found" >&2; exit 113 ;;
  *) echo "unexpected launchd error" >&2; exit 42 ;;
esac
`, 0755)
	t.Setenv("PATH", dir)
	for _, test := range []struct {
		target string
		code   int
	}{
		{"loaded", 0}, {"missing", 113}, {"broken", 42},
	} {
		var stdout, stderr bytes.Buffer
		err := runServiceProcess(context.Background(), "launchctl", []string{"print", test.target}, &stdout, &stderr)
		if stdout.Len() != 0 || stderr.Len() != 0 {
			t.Errorf("%s printed status: stdout=%q stderr=%q", test.target, stdout.String(), stderr.String())
		}
		if test.code == 0 {
			if err != nil {
				t.Fatalf("loaded service: %v", err)
			}
			continue
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != test.code {
			t.Fatalf("%s error = %v, want exit %d", test.target, err, test.code)
		}
		if test.code == 42 && !strings.Contains(err.Error(), "unexpected launchd error") {
			t.Fatalf("unexpected failure omitted diagnostics: %v", err)
		}
	}
}

func TestServiceStopDoesNotStopUnrelatedUnits(t *testing.T) {
	paths := installPaths{serviceOS: "linux"}
	var calls [][]string
	fake := func(_ context.Context, name string, args ...string) error {
		calls = append(calls, append([]string{name}, args...))
		return nil
	}
	if err := serviceStop(context.Background(), paths, fake); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"systemctl", "is-active", "aeris-worker.service"},
		{"systemctl", "stop", "aeris-worker.service"},
	}
	if len(calls) != len(want) {
		t.Fatalf("calls = %#v, want %#v", calls, want)
	}
	for i := range want {
		if strings.Join(calls[i], " ") != strings.Join(want[i], " ") {
			t.Errorf("call %d = %#v, want %#v", i, calls[i], want[i])
		}
	}
}

func TestServiceDisableStopsAndDisablesOnlyAerisUnit(t *testing.T) {
	paths := installPaths{serviceOS: "linux"}
	var calls [][]string
	fake := func(_ context.Context, name string, args ...string) error {
		calls = append(calls, append([]string{name}, args...))
		return nil
	}
	if err := serviceDisable(context.Background(), paths, fake); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"systemctl", "stop", "aeris-worker-update.service"},
		{"systemctl", "disable", "aeris-worker-update.service"},
		{"systemctl", "is-active", "aeris-worker.service"},
		{"systemctl", "stop", "aeris-worker.service"},
		{"systemctl", "disable", "aeris-worker.service"},
	}
	if len(calls) != len(want) {
		t.Fatalf("calls = %#v, want %#v", calls, want)
	}
	for i := range want {
		if strings.Join(calls[i], " ") != strings.Join(want[i], " ") {
			t.Errorf("call %d = %#v, want %#v", i, calls[i], want[i])
		}
	}
}

func TestContainerEngineCheckUsesRootServiceEnvironmentAndCompose(t *testing.T) {
	config := installationConfig{
		Engine: "docker", Path: "/usr/bin:/usr/local/bin", Home: "/root",
	}
	var calls [][]string
	err := checkContainerEngineWith(context.Background(), config, func(_ context.Context, engine string, args, environment []string) ([]byte, error) {
		calls = append(calls, append([]string{engine}, args...))
		if strings.Join(environment, "\n") != "PATH=/usr/bin:/usr/local/bin\nHOME=/root" {
			t.Errorf("engine environment = %#v", environment)
		}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"docker", "info"}, {"docker", "compose", "version"}}
	if strings.Join(flattenCalls(calls), "|") != strings.Join(flattenCalls(want), "|") {
		t.Fatalf("engine checks = %#v, want %#v", calls, want)
	}
}

func TestContainerEngineCheckReportsUnavailableRootDaemon(t *testing.T) {
	config := installationConfig{Engine: "docker", Path: "/usr/bin", Home: "/root"}
	err := checkContainerEngineWith(context.Background(), config, func(_ context.Context, _ string, args, _ []string) ([]byte, error) {
		if strings.Join(args, " ") != "info" {
			t.Fatalf("unexpected check after daemon failure: %v", args)
		}
		return []byte("daemon socket unavailable"), errors.New("exit status 1")
	})
	if err == nil || !strings.Contains(err.Error(), "worker service") || !strings.Contains(err.Error(), "daemon socket unavailable") {
		t.Fatalf("daemon error = %v; want actionable service-context failure", err)
	}
}

func TestServicePATHExcludesUserWritableCallerDirectories(t *testing.T) {
	untrusted := localTestDir(t)
	extra := untrusted + string(os.PathListSeparator) + "/usr/bin"
	macPath := serviceSearchPathForOS(extra, "darwin")
	if !strings.Contains(macPath, untrusted) {
		t.Fatalf("macOS user service PATH does not include the user's directory: %s", macPath)
	}
	path := serviceSearchPathForOS(extra, "linux")
	for _, directory := range filepath.SplitList(path) {
		if directory == untrusted || !rootOwnedPath(directory) {
			t.Fatalf("unsafe directory included in root service PATH: %s (%s)", directory, path)
		}
	}
	if _, err := findServiceExecutable("sh", path); err != nil {
		t.Fatalf("safe system executable not found: %v", err)
	}
}

func flattenCalls(calls [][]string) []string {
	var flattened []string
	for _, call := range calls {
		flattened = append(flattened, strings.Join(call, " "))
	}
	return flattened
}

func localTestDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp(".", ".install-test-")
	if err != nil {
		t.Fatal(err)
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func writeTestFile(t *testing.T, path, value string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(value), mode); err != nil {
		t.Fatal(err)
	}
}
