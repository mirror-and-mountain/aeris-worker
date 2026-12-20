package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

func TestDockerImagesReadPrivateBundleTemplates(t *testing.T) {
	if os.Getenv("AERIS_DOCKER_PRIVATE_TEMPLATE_SMOKE") != "1" {
		t.Skip("set AERIS_DOCKER_PRIVATE_TEMPLATE_SMOKE=1 to build disposable images")
	}
	root := localTestDir(t)
	contextDir := filepath.Join(root, "wordpress")
	if err := copyTree(filepath.Join("..", "..", "deploy", "wordpress"), contextDir); err != nil {
		t.Fatal(err)
	}
	if err := filepath.WalkDir(contextDir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			return os.Chmod(path, 0600)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	tag := fmt.Sprintf("aeris-private-template-test:%d", time.Now().UnixNano())
	built := false
	t.Cleanup(func() {
		if built {
			output, err := exec.Command("docker", "image", "rm", tag).CombinedOutput()
			if err != nil {
				t.Errorf("remove disposable image %s: %v: %s", tag, err, output)
			}
		}
	})
	for _, test := range []struct {
		target string
		check  string
	}{
		{"setup", `set -eu; test -r /etc/entrypoint.d/20-aeris-wordpress.sh; sh /etc/entrypoint.d/20-aeris-wordpress.sh; test -r /opt/aeris/managed-environment.php; php -r 'if (ini_get("auto_prepend_file") !== "/opt/aeris/managed-environment.php") exit(1);'`},
		{"ssh", `set -eu; test -r /usr/local/etc/php/conf.d/zz-aeris-ssh.ini; node -e 'const fs = require("fs"); JSON.parse(fs.readFileSync("/opt/aeris-editor-idle/package.json")); require("/opt/aeris-editor-idle/install.js"); fs.accessSync("/opt/aeris-editor-idle/extension.js", fs.constants.R_OK);'`},
		{"editor", `set -eu; test -r /home/www-data/.local/share/code-server/User/settings.json; node -e 'require("/opt/aeris-editor-idle/install.js");'`},
	} {
		build := exec.Command("docker", "build", "--quiet", "--target", test.target, "-t", tag, contextDir)
		if output, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build %s image: %v: %s", test.target, err, output)
		}
		built = true
		run := exec.Command("docker", "run", "--rm", "--user", "www-data", "--entrypoint", "sh", tag, "-c", test.check)
		if output, err := run.CombinedOutput(); err != nil {
			t.Fatalf("read %s image files as www-data: %v: %s", test.target, err, output)
		}
	}
}

func TestPortalBundleInstallAndMutualTLSWorker(t *testing.T) {
	root := localTestDir(t)
	repository, err := filepath.Abs(filepath.Join(".", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	bundleRoot := filepath.Join(root, "bundle")
	if err := os.MkdirAll(filepath.Join(bundleRoot, "credentials"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(bundleRoot, "deploy"), 0700); err != nil {
		t.Fatal(err)
	}
	binaryPath := filepath.Join(bundleRoot, "aeris")
	build := exec.Command("go", "build", "-trimpath", "-ldflags", "-X github.com/mirror-and-mountain/aeris-worker/internal/cli.version=v1.2.3", "-o", binaryPath, "./cmd/aeris")
	build.Dir = repository
	build.Env = setEnvironment(os.Environ(), "CGO_ENABLED", "0")
	build.Env = setEnvironment(build.Env, "GOOS", runtime.GOOS)
	build.Env = setEnvironment(build.Env, "GOARCH", runtime.GOARCH)
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build portal bundle worker: %v: %s", err, output)
	}
	versionOutput, err := exec.Command(binaryPath, "version").Output()
	if err != nil || string(versionOutput) != "aeris v1.2.3\n" {
		t.Fatalf("built bundle version = %q, %v", versionOutput, err)
	}
	if err := copyRegularFile(filepath.Join(repository, "deploy", "bundle", "install.sh"), filepath.Join(bundleRoot, "install.sh"), 0755); err != nil {
		t.Fatal(err)
	}

	portListener, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	port := portListener.Addr().(*net.TCPAddr).Port
	if err := portListener.Close(); err != nil {
		t.Fatal(err)
	}
	defaults := &installationResources{ServiceLimit: sites.ServiceLimit{CPUMillis: 1800, MemoryMB: 3687}}
	bundleJSON, err := json.Marshal(bundleConfig{
		Listen: net.JoinHostPort("0.0.0.0", fmt.Sprint(port)), Version: "v1.2.3",
		Resources: defaults,
	})
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(bundleRoot, "bundle.json"), string(bundleJSON), 0644)
	if err := copyTree(filepath.Join(repository, "deploy", "wordpress"), filepath.Join(bundleRoot, "deploy", "wordpress")); err != nil {
		t.Fatal(err)
	}
	caPEM, workerPEM, workerKeyPEM, portalPEM, portalKeyPEM := createSyntheticMutualTLS(t)
	token := strings.Repeat("bundle-token-", 4)
	for name, contents := range map[string][]byte{
		"worker.crt": workerPEM, "worker.key": workerKeyPEM,
		"ca.crt": caPEM, "token": []byte(token + "\n"),
	} {
		if err := os.WriteFile(filepath.Join(bundleRoot, "credentials", name), contents, 0600); err != nil {
			t.Fatal(err)
		}
	}
	installConfig, err := validateBundle(bundleRoot)
	if err != nil {
		t.Fatalf("validate exact portal bundle: %v", err)
	}
	if installConfig.Resources == nil || !reflect.DeepEqual(*installConfig.Resources, *defaults) {
		t.Fatalf("bundle resources were not read: %#v", installConfig)
	}
	if runtime.GOOS == "darwin" && os.Getenv("AERIS_TEST_MACOS_AGENT") == "1" {
		testMacOSUserAgent(t, bundleRoot, binaryPath, port, token, caPEM, portalPEM, portalKeyPEM)
	}

	paths := installPaths{
		root:          filepath.Join(root, "installed", "aeris-worker"),
		data:          filepath.Join(root, "state", "aeris-worker"),
		credentials:   filepath.Join(root, "etc", "aeris-worker", "credentials"),
		service:       filepath.Join(root, "services", "aeris-worker.service"),
		updateService: filepath.Join(root, "services", "aeris-worker-update.service"),
		binLink:       filepath.Join(root, "bin", "aeris"),
		serviceOS:     runtime.GOOS,
	}
	installConfig.InstallDir, installConfig.DataDir = paths.root, paths.data
	installConfig.CredentialsDir, installConfig.Engine = paths.credentials, "docker"
	installConfig.Path = os.Getenv("PATH")
	if err := installBundle(bundleRoot, paths, installConfig); err != nil {
		t.Fatalf("install contract bundle into isolated paths: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(paths.root, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var persisted installationConfig
	if err := json.Unmarshal(data, &persisted); err != nil || persisted.Resources == nil || !reflect.DeepEqual(*persisted.Resources, *defaults) {
		t.Fatalf("bundle resources were not persisted: %#v %v", persisted, err)
	}

	fakeEngineDir := filepath.Join(root, "fake-bin")
	if err := os.MkdirAll(fakeEngineDir, 0700); err != nil {
		t.Fatal(err)
	}
	engineMarker := filepath.Join(root, "engine-was-invoked")
	writeTestFile(t, filepath.Join(fakeEngineDir, "docker"), "#!/bin/sh\nif [ \"$1\" = info ]; then printf '%s\\n' '{\"NCPU\":16,\"MemTotal\":34359738368,\"MemoryLimit\":true,\"CpuCfsQuota\":true}'; else printf invoked > "+engineMarker+"; fi\n", 0755)
	unit := sites.ServiceLimit{CPUMillis: 10, MemoryMB: 16}
	production := sites.ResourceAllocation{WordPress: unit, Database: unit, Setup: unit, SSH: unit}
	development := sites.ResourceAllocation{WordPress: unit, Database: unit, Setup: unit, SSH: unit,
		DevTools: unit, Editor: unit, TestDB: unit}
	policy, err := json.Marshal(sites.HostingSizePolicy{
		"production": {
			"basic": {MaxEnvironments: 1, Resources: production},
			"equal": {MaxEnvironments: 0, Resources: production},
		},
		"development": {"basic": {MaxEnvironments: 1, Resources: development}},
		"staging":     {"basic": {MaxEnvironments: 0, Resources: production}},
	})
	if err != nil {
		t.Fatal(err)
	}
	env := []string{
		"PATH=" + fakeEngineDir + ":/usr/bin:/bin",
		"HOME=" + root,
		"AERIS_DATA_DIR=" + paths.data,
		"AERIS_COMPOSE_DIR=" + filepath.Join(paths.root, "deploy", "wordpress"),
		"AERIS_CONTAINER_ENGINE=docker",
		"AERIS_EDITOR_LISTEN=off",
		"AERIS_API_TOKEN_FILE=" + filepath.Join(paths.credentials, "token"),
		"AERIS_TLS_CERT=" + filepath.Join(paths.credentials, "worker.crt"),
		"AERIS_TLS_KEY=" + filepath.Join(paths.credentials, "worker.key"),
		"AERIS_TLS_CLIENT_CA=" + filepath.Join(paths.credentials, "ca.crt"),
		"AERIS_HOST_CPU_MILLIS=200",
		"AERIS_HOST_MEMORY_MB=320",
		"AERIS_MAX_ENVIRONMENTS=3",
		"AERIS_MAX_PRODUCTION_ENVIRONMENTS=2",
		"AERIS_MAX_DEVELOPMENT_ENVIRONMENTS=1",
		"AERIS_HOSTING_SIZE_POLICY=" + string(policy),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := exec.CommandContext(ctx, filepath.Join(paths.root, "aeris"), "serve", "--listen", installConfig.Listen)
	server.Env, server.Dir = env, root
	var stdout, stderr synchronizedOutput
	server.Stdout, server.Stderr = &stdout, &stderr
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		waited <- server.Wait()
		close(done)
	}()
	defer func() {
		select {
		case <-done:
			return
		default:
		}
		if server.Process != nil {
			_ = server.Process.Signal(os.Interrupt)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				_ = server.Process.Kill()
				<-done
			}
		}
	}()

	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		t.Fatal("could not load synthetic test CA")
	}
	clientCertificate, err := tls.X509KeyPair(portalPEM, portalKeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	client := newBundleTestClient(roots, clientCertificate)
	defer client.CloseIdleConnections()
	if err := waitForWorkerWith(ctx, paths, installConfig, 10*time.Second, func(context.Context, installPaths) (bool, error) {
		return true, nil
	}); err != nil {
		t.Fatalf("readiness probe did not identify this worker's TLS certificate: %v; stdout=%s stderr=%s", err, stdout.String(), stderr.String())
	}
	endpoint := "https://127.0.0.1:" + fmt.Sprint(port)
	var response *http.Response
	ready := false
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		request, _ := http.NewRequest(http.MethodGet, endpoint+"/v1/worker", nil)
		request.Header.Set("Authorization", "Bearer "+token)
		response, err = client.Do(request)
		if err == nil && response.StatusCode == http.StatusOK {
			ready = true
			break
		}
		if response != nil {
			response.Body.Close()
		}
		select {
		case processErr := <-waited:
			t.Fatalf("worker exited before becoming ready: %v; stdout=%s stderr=%s", processErr, stdout.String(), stderr.String())
		case <-time.After(100 * time.Millisecond):
		}
	}
	if !ready || response == nil {
		t.Fatalf("worker did not accept mTLS connection: %v; stdout=%s stderr=%s", err, stdout.String(), stderr.String())
	}
	body, readErr := io.ReadAll(response.Body)
	response.Body.Close()
	var identity map[string]any
	if readErr != nil || response.StatusCode != http.StatusOK || json.Unmarshal(body, &identity) != nil ||
		identity["service"] != "aeris-worker" || identity["api_version"] != "1" ||
		identity["version"] != "v1.2.3" || identity["updates_supported"] != false {
		t.Fatalf("authenticated worker response = %d %s, %v", response.StatusCode, body, readErr)
	}
	sendHold := func(id, slug, environment, sizeID string, allocation sites.ResourceAllocation, expected int, reason string) {
		t.Helper()
		data, err := json.Marshal(sites.ResourceHoldRequest{ID: id, RootSlug: slug,
			Environments: map[string]sites.HeldEnvironment{
				environment: {Slug: slug, SizeID: sizeID, Resources: allocation},
			}})
		if err != nil {
			t.Fatal(err)
		}
		request, err := http.NewRequest(http.MethodPost, endpoint+"/v1/resource-holds", bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("Content-Type", "application/json")
		result, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(result.Body)
		result.Body.Close()
		if err != nil || result.StatusCode != expected || (reason != "" && !strings.Contains(string(content), reason)) {
			t.Fatalf("hold %s: got %d %s, read error %v; want %d", id, result.StatusCode, content, err, expected)
		}
	}
	sendHold("11111111111111111111111111111111", "first", "production", "basic", production, http.StatusCreated, "")
	sendHold("22222222222222222222222222222222", "second", "production", "basic", production, http.StatusConflict, "production/basic hosting size limit reached")
	sendHold("22222222222222222222222222222222", "second", "production", "equal", production, http.StatusCreated, "")
	sendHold("33333333333333333333333333333333", "third", "production", "equal", production, http.StatusConflict, "production environment limit reached")
	sendHold("33333333333333333333333333333333", "third", "development", "basic", development, http.StatusCreated, "")
	sendHold("44444444444444444444444444444444", "fourth", "staging", "basic", production, http.StatusConflict, "maximum number of environments reached")
	noClientCertificate := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{
			RootCAs: roots, ServerName: "worker.example.test", MinVersion: tls.VersionTLS12,
		}},
	}
	if unauthenticated, err := noClientCertificate.Get(endpoint + "/healthz"); err == nil {
		unauthenticated.Body.Close()
		t.Fatal("worker accepted a TLS connection without the portal client certificate")
	}
	if _, err := os.Stat(engineMarker); !os.IsNotExist(err) {
		t.Fatalf("worker startup invoked container engine: %v", err)
	}
}

func TestWaitForWorkerRejectsUnrelatedTLSListenerWhileServiceIsActive(t *testing.T) {
	root := localTestDir(t)
	expectedCA, expectedCert, _, _, _ := createSyntheticMutualTLS(t)
	_, otherCert, otherKey, _, _ := createSyntheticMutualTLS(t)
	otherIdentity, err := tls.X509KeyPair(otherCert, otherKey)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	server.TLS = &tls.Config{
		Certificates: []tls.Certificate{otherIdentity},
		ClientAuth:   tls.RequireAnyClientCert,
	}
	server.StartTLS()
	defer server.Close()
	hostPort := strings.TrimPrefix(server.URL, "https://")
	certPath, caPath := filepath.Join(root, "worker.crt"), filepath.Join(root, "ca.crt")
	if err := os.WriteFile(certPath, expectedCert, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(caPath, expectedCA, 0600); err != nil {
		t.Fatal(err)
	}
	paths := installPaths{credentials: root}
	config := installationConfig{Listen: hostPort}
	err = waitForWorkerWith(context.Background(), paths, config, time.Second, func(context.Context, installPaths) (bool, error) {
		return true, nil
	})
	if !errors.Is(err, errWorkerTLSIdentityMismatch) {
		t.Fatalf("readiness check error = %v; want worker identity mismatch", err)
	}
}

func createSyntheticMutualTLS(t *testing.T) ([]byte, []byte, []byte, []byte, []byte) {
	t.Helper()
	now := time.Now()
	caKey, err := rsa.GenerateKey(rand.Reader, 3072)
	if err != nil {
		t.Fatal(err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(41), Subject: pkix.Name{CommonName: "Synthetic Aeris CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	workerKey, workerDER := createSyntheticLeaf(t, caTemplate, caKey, 42, "worker.example.test", x509.ExtKeyUsageServerAuth)
	portalKey, portalDER := createSyntheticLeaf(t, caTemplate, caKey, 43, "portal.example.test", x509.ExtKeyUsageClientAuth)
	workerKeyDER, err := x509.MarshalPKCS8PrivateKey(workerKey)
	if err != nil {
		t.Fatal(err)
	}
	portalKeyDER, err := x509.MarshalPKCS8PrivateKey(portalKey)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: workerDER}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: workerKeyDER}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: portalDER}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: portalKeyDER})
}

func createSyntheticLeaf(t *testing.T, ca *x509.Certificate, caKey *rsa.PrivateKey, serial int64, name string, usage x509.ExtKeyUsage) (*rsa.PrivateKey, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 3072)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		DNSNames: []string{name}, ExtKeyUsage: []x509.ExtKeyUsage{usage},
		KeyUsage: x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	return key, der
}

func testMacOSUserAgent(t *testing.T, bundle, binary string, port int, token string, caPEM, portalPEM, portalKeyPEM []byte) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Fatal("macOS launch agent test must run as the signed-in user")
	}
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	for _, label := range []string{workerLaunchLabel, workerUpdateLaunchLabel} {
		err := exec.Command("launchctl", "print", domain+"/"+label).Run()
		var exitErr *exec.ExitError
		if err == nil || !errors.As(err, &exitErr) || exitErr.ExitCode() != 113 {
			t.Fatalf("cannot safely test while launch agent %s exists or cannot be inspected: %v", label, err)
		}
	}
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(os.Getenv("HOME"), ".docker"), filepath.Join(home, ".docker")); err != nil {
		t.Fatal(err)
	}
	environment := setEnvironment(os.Environ(), "HOME", home)
	environment = setEnvironment(environment, "AERIS_INSTALL_PATH", os.Getenv("PATH"))
	defer func() {
		for _, label := range []string{workerLaunchLabel, workerUpdateLaunchLabel} {
			if err := exec.Command("launchctl", "print", domain+"/"+label).Run(); err == nil {
				if output, err := exec.Command("launchctl", "bootout", domain+"/"+label).CombinedOutput(); err != nil {
					t.Errorf("stop isolated launch agent %s: %v: %s", label, err, output)
				}
			}
		}
	}()
	run := func(input string, args ...string) error {
		command := exec.Command(binary, args...)
		command.Env = environment
		command.Stdin = strings.NewReader(input)
		output, err := command.CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s: %w: %s", strings.Join(args, " "), err, output)
		}
		return nil
	}
	installer := exec.Command(filepath.Join(bundle, "install.sh"))
	installer.Dir, installer.Env, installer.Stdin = bundle, environment, strings.NewReader("\n\n\n\ninstall\n")
	if output, err := installer.CombinedOutput(); err != nil {
		t.Fatalf("run bundle installer: %v: %s", err, output)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		t.Fatal("invalid test CA")
	}
	clientCert, err := tls.X509KeyPair(portalPEM, portalKeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	client := newBundleTestClient(roots, clientCert)
	defer client.CloseIdleConnections()
	request, err := http.NewRequest(http.MethodGet, fmt.Sprintf("https://127.0.0.1:%d/v1/worker", port), nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("installed launch agent returned HTTP %d", response.StatusCode)
	}
	if image := os.Getenv("AERIS_TEST_MOUNT_IMAGE"); image != "" {
		files := filepath.Join(home, ".aeris", "data", "mount-check", "files")
		if err := os.MkdirAll(files, 0700); err != nil {
			t.Fatal(err)
		}
		command := exec.Command("docker", "run", "--rm", "--pull=never", "--user", "33:33",
			"--mount", "type=bind,src="+files+",dst=/probe", "--entrypoint", "/bin/sh", image,
			"-c", "printf test > /probe/check && test \"$(cat /probe/check)\" = test")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("Docker Desktop cannot mount private user site data: %v: %s", err, output)
		}
		if err := os.RemoveAll(filepath.Dir(files)); err != nil {
			t.Fatal(err)
		}
	}
	workerRoot := filepath.Join(home, ".aeris", "worker")
	if err := run("uninstall "+workerRoot+"\n", "uninstall"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, ".aeris", "data")); err != nil {
		t.Fatalf("uninstall did not preserve site data: %v", err)
	}
}

func newBundleTestClient(roots *x509.CertPool, certificate tls.Certificate) *http.Client {
	return &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{
			RootCAs: roots, Certificates: []tls.Certificate{certificate},
			ServerName: "worker.example.test", MinVersion: tls.VersionTLS12,
		}},
	}
}

type synchronizedOutput struct {
	mu sync.Mutex
	b  strings.Builder
}

func (output *synchronizedOutput) Write(value []byte) (int, error) {
	output.mu.Lock()
	defer output.mu.Unlock()
	return output.b.Write(value)
}

func (output *synchronizedOutput) String() string {
	output.mu.Lock()
	defer output.mu.Unlock()
	return output.b.String()
}
