package sites

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

type editorDockerRunner struct {
	commandRunner
	editorImage string
	sshImage    string
}

func (r editorDockerRunner) environment(env []string) []string {
	result := append([]string(nil), env...)
	for i, value := range result {
		if strings.HasPrefix(value, "AERIS_EDITOR_IMAGE=") {
			result[i] = "AERIS_EDITOR_IMAGE=" + r.editorImage
		} else if strings.HasPrefix(value, "AERIS_SSH_IMAGE=") {
			result[i] = "AERIS_SSH_IMAGE=" + r.sshImage
		}
	}
	return result
}

func (r editorDockerRunner) Run(ctx context.Context, engine string, args, env []string, out io.Writer) error {
	// This disposable transport test does not provision WordPress or a database.
	// Only the surrounding site's runtime observation is simulated.
	if contains(args, "--all") && contains(args, "--format") {
		_, err := io.WriteString(out, healthyRuntimeJSON)
		return err
	}
	return r.commandRunner.Run(ctx, engine, args, r.environment(env), out)
}

func (r editorDockerRunner) RunSplit(ctx context.Context, engine string, args, env []string, out, stderr io.Writer) error {
	if contains(args, "--all") && contains(args, "--format") {
		_, err := io.WriteString(out, healthyRuntimeJSON)
		return err
	}
	return r.commandRunner.RunSplit(ctx, engine, args, r.environment(env), out, stderr)
}

// Run with AERIS_TEST_EDITOR_DOCKER=1. It creates only uniquely named containers,
// network, home volume and project-local fixture files, then removes those exact
// resources. No existing site, worker process or image is stopped or removed.
func TestEditorDockerTransport(t *testing.T) {
	if os.Getenv("AERIS_TEST_EDITOR_DOCKER") != "1" {
		t.Skip("set AERIS_TEST_EDITOR_DOCKER=1 for disposable Docker transport test")
	}
	t.Setenv("AERIS_SITE_UID", "200003")
	t.Setenv("AERIS_SITE_GID", "200003")
	dir, err := os.MkdirTemp(".", ".editor-integration-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	root, _ := filepath.Abs(filepath.Join(dir, "worker"))
	templates, _ := filepath.Abs("../../deploy")
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	suffix, err := randomHex(6)
	if err != nil {
		t.Fatal(err)
	}
	runner := editorDockerRunner{
		editorImage: "aeris-editor-integration-" + suffix + "-editor:test",
		sshImage:    "aeris-editor-integration-" + suffix + "-ssh:test",
	}
	m, err := newManager(ctx, root, templates, "docker", runner)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	rec := record{Site: Site{Application: "meros", Slug: "editor-check", ThemeSlug: "fixture-theme", Environment: "development", Status: "ready", Resources: DefaultAllocation("development")},
		Project: "aeris-editor-check-" + suffix}
	m.hostBudget, _ = rec.Resources.total(rec.Environment)
	rec.DBPassword, rec.RootPassword = "disposable-database-password", "disposable-root-password"
	theme := filepath.Join(root, rec.Slug, "files", "public", "wp-content", "themes", rec.ThemeSlug)
	if err := os.MkdirAll(theme, 0777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(theme, 0777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(theme, "fixture.txt"), []byte("live-theme-fixture\n"), 0666); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(theme, "fixture.txt"), 0666); err != nil {
		t.Fatal(err)
	}
	siteFile := filepath.Join(root, rec.Slug, "files", "site-fixture.txt")
	if err := os.WriteFile(siteFile, []byte("site-fixture\n"), 0666); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(siteFile, 0666); err != nil {
		t.Fatal(err)
	}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	var cleanupEditor record
	defer func() {
		latest, _ := m.readRecord(rec.Slug)
		cleanupCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if latest.SSH.Port != 0 {
			if err := m.runSSHContext(cleanupCtx, latest, []string{"down", "--volumes", "--remove-orphans"}, io.Discard); err != nil {
				t.Errorf("cleanup SSH project: %v", err)
			}
		}
		if latest.Editor.Port != 0 {
			cleanupEditor = latest
		}
		if cleanupEditor.Editor.Port != 0 {
			if err := m.runEditor(cleanupCtx, cleanupEditor, []string{"down", "--volumes", "--remove-orphans"}, io.Discard); err != nil {
				t.Errorf("cleanup editor project: %v", err)
			}
		}
		for _, image := range []string{runner.editorImage, runner.sshImage} {
			if err := exec.Command("docker", "image", "inspect", image).Run(); err == nil {
				if output, err := exec.Command("docker", "image", "rm", image).CombinedOutput(); err != nil {
					t.Errorf("remove disposable editor image: %v: %s", err, output)
				}
			}
		}
	}()
	t.Setenv("AERIS_EDITOR_LISTEN", "127.0.0.1:0")
	t.Setenv("AERIS_EDITOR_PUBLIC_URL", "")
	if _, err := m.StartEditorGateway(); err != nil {
		t.Fatal(err)
	}
	status, err := m.StartThemeEditor(rec.Slug)
	if err != nil || status.State != "starting" {
		t.Fatalf("start: %#v %v", status, err)
	}
	m.jobs.Wait()
	status, err = m.ThemeEditorStatus(rec.Slug)
	if err != nil || status.State != "ready" || !status.BrowserAvailable {
		t.Fatalf("prepared: %#v %v", status, err)
	}
	if status.IdleTimeoutSeconds != 1800 || status.IdleWarningSeconds != 300 || status.IdleExpiresAt == nil {
		t.Fatalf("prepared editor has no automatic idle shutdown: %#v", status)
	}
	latest, _ := m.readRecord(rec.Slug)
	cleanupEditor = latest
	terminalScript := `const {spawnSync} = require("node:child_process");
const shell = require("node:os").userInfo().shell;
const result = spawnSync(shell, ["-c", 'test "$(id -u)" -ne 0 && test "$HOME" = /home/www-data && test -w "$HOME" && printf terminal-ready'], {encoding: "utf8"});
if (result.status !== 0 || result.stdout !== "terminal-ready") {
  throw new Error("Editor terminal failed using " + shell + ": " + result.stdout + result.stderr);
}`
	if err := m.runEditor(ctx, latest, []string{"exec", "-T", "editor", "runuser", "-u", "www-data", "--", "node", "-e", terminalScript}, io.Discard); err != nil {
		t.Fatalf("launch terminal with the editor account's default shell and persistent home: %v", err)
	}
	var editorPrivileges strings.Builder
	if err := m.runEditor(ctx, latest, []string{"exec", "-T", "--user", "www-data", "editor", "sh", "-c",
		`grep -E '^(NoNewPrivs|CapBnd):' /proc/self/status`}, &editorPrivileges); err != nil {
		t.Fatalf("editor privilege restrictions not applied: %v", err)
	}
	fields := strings.Fields(editorPrivileges.String())
	if len(fields) != 4 || fields[0] != "CapBnd:" || fields[2] != "NoNewPrivs:" || fields[3] != "1" {
		t.Fatalf("invalid editor privilege status: %s", editorPrivileges.String())
	}
	bounding, err := strconv.ParseUint(fields[1], 16, 64)
	if err != nil || bounding & ^uint64(0xc2) != 0 {
		t.Fatalf("editor has an unsafe capability bounding set: %s %v", editorPrivileges.String(), err)
	}
	var extensions strings.Builder
	if err := m.runEditor(ctx, latest, []string{"exec", "-T", "--user", "www-data", "editor", "/opt/code-server/bin/code-server",
		"--extensions-dir", "/home/www-data/.local/share/code-server/extensions", "--list-extensions"}, &extensions); err != nil {
		t.Fatalf("discover browser idle warning extension: %v", err)
	}
	if !strings.Contains(extensions.String(), "mirror-and-mountain.aeris-editor-idle") {
		t.Fatalf("browser editor did not discover idle warning extension: %s", extensions.String())
	}
	writeScript := `printf 'edited-through-editor\n' > "$EDITOR_WORKSPACE_PATH/fixture.txt"; printf 'site-edited-through-editor\n' > /var/www/html/site-fixture.txt; printf 'persisted-browser-home\n' > "$HOME/editor-home-fixture"`
	if err := m.runEditor(ctx, latest, []string{"exec", "-T", "--user", "www-data", "editor", "sh", "-c", writeScript}, io.Discard); err != nil {
		t.Fatalf("edit live theme as nonroot editor user: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(theme, "fixture.txt")); err != nil || string(data) != "edited-through-editor\n" {
		t.Fatalf("editor was not editing the actual theme tree: %q %v", data, err)
	}
	if data, err := os.ReadFile(siteFile); err != nil || string(data) != "site-edited-through-editor\n" {
		t.Fatalf("editor could not edit the site outside the theme: %q %v", data, err)
	}
	backendURL := fmt.Sprintf("http://127.0.0.1:%d", latest.Editor.Port)
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Get(backendURL + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != 302 {
		t.Fatalf("backend was reachable unauthenticated: %d", res.StatusCode)
	}
	session, err := m.ThemeEditorBrowser(rec.Slug)
	if err != nil {
		t.Fatal(err)
	}
	res, err = client.PostForm(session.URL, url.Values{"ticket": {session.Ticket}})
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != 303 {
		t.Fatalf("bootstrap: %d", res.StatusCode)
	}
	cookies := res.Cookies()
	location := res.Header.Get("Location")
	pageURL := m.EditorGatewayURL() + location
	get := func(rawURL string) (*http.Response, []byte) {
		t.Helper()
		req, _ := http.NewRequest("GET", rawURL, nil)
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		return response, body
	}
	res, html := get(pageURL)
	if res.StatusCode != 200 || !strings.Contains(string(html), "workbench") {
		t.Fatalf("code-server page failed through prefix: %d %.500s", res.StatusCode, html)
	}
	if res.Header.Get("Set-Cookie") != "" {
		t.Fatal("backend auth cookie leaked")
	}
	t.Run("browser-load", func(t *testing.T) {
		// Browser assets must not starve the three-second health check.
		results := make(chan error, 20)
		for range 20 {
			go func() {
				req, err := http.NewRequest("GET", pageURL, nil)
				if err != nil {
					results <- err
					return
				}
				for _, cookie := range cookies {
					req.AddCookie(cookie)
				}
				response, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
				if err == nil {
					_ = response.Body.Close()
					if response.StatusCode != http.StatusOK {
						err = fmt.Errorf("editor returned HTTP %d", response.StatusCode)
					}
				}
				results <- err
			}()
		}
		status, err := m.ThemeEditorStatus(rec.Slug)
		if err != nil || status.State != "ready" {
			t.Errorf("editor health during concurrent loading: %#v %v", status, err)
		}
		for range 20 {
			if err := <-results; err != nil {
				t.Errorf("concurrent authenticated editor request: %v", err)
			}
		}
	})
	assets := regexp.MustCompile(`(?:src|href)="([^"]+\.(?:js|css)(?:\?[^"]*)?)"`).FindAllSubmatch(html, -1)
	if len(assets) == 0 {
		t.Fatalf("no code-server assets found: %.1000s", html)
	}
	base, _ := url.Parse(pageURL)
	for _, asset := range assets {
		ref, _ := url.Parse(string(asset[1]))
		target := base.ResolveReference(ref)
		if target.Host != base.Host {
			continue
		}
		res, body := get(target.String())
		if res.StatusCode != 200 || len(body) == 0 || !strings.HasPrefix(target.Path, "/editor/"+rec.Slug+"/") {
			t.Fatalf("prefixed asset failed %s: %d", target.Path, res.StatusCode)
		}
	}
	if os.Getenv("AERIS_TEST_EDITOR_BROWSER") == "1" {
		browserSession, err := m.ThemeEditorBrowser(rec.Slug)
		if err != nil {
			t.Fatal(err)
		}
		form := fmt.Sprintf(`<form method="post" action="%s"><input type="hidden" name="ticket" value="%s"></form><script>document.forms[0].submit()</script>`, browserSession.URL, browserSession.Ticket)
		formPath, _ := filepath.Abs(filepath.Join(dir, "browser-bootstrap.html"))
		if err := os.WriteFile(formPath, []byte(form), 0600); err != nil {
			t.Fatal(err)
		}
		t.Logf("BROWSER_CHECK_FORM=%s", (&url.URL{Scheme: "file", Path: formPath}).String())
		t.Logf("BROWSER_CHECK_DONE=%s", filepath.Join(dir, "browser-check-done"))
		deadline := time.Now().Add(2 * time.Minute)
		for {
			if _, err := os.Stat(filepath.Join(dir, "browser-check-done")); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("manual browser check did not finish within two minutes")
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	// VS Code's socket must upgrade through the same authenticated path.
	gateway, _ := url.Parse(m.EditorGatewayURL())
	conn, err := net.DialTimeout("tcp", gateway.Host, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	prefix := "/editor/" + rec.Slug + "/"
	fmt.Fprintf(conn, "GET %s?reconnectionToken=test&reconnection=false&skipWebSocketFrames=false HTTP/1.1\r\nHost: %s\r\nOrigin: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nCookie: %s=%s\r\n\r\n",
		prefix, gateway.Host, gateway.String(), cookies[0].Name, cookies[0].Value)
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil || response.StatusCode != 101 {
		t.Fatalf("real code-server WebSocket: %#v %v", response, err)
	}
	t.Run("desktop", func(t *testing.T) {
		// Desktop VS Code uses a client-owned private key and the worker's pinned
		// server host key, never an insecure host-key callback or agent forwarding.
		_, privateKey, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		signer, err := ssh.NewSignerFromKey(privateKey)
		if err != nil {
			t.Fatal(err)
		}
		publicKey := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
		status, err = m.ThemeEditorDesktop(rec.Slug, ThemeEditorDesktopRequest{PublicKey: publicKey})
		if err != nil || status.SSH == nil || !status.SSH.Enabled {
			t.Fatalf("desktop startup: %#v %v", status, err)
		}
		hostKey, _, _, _, err := ssh.ParseAuthorizedKey([]byte(status.SSH.HostKey))
		if err != nil {
			t.Fatal(err)
		}
		dialSSH := func(status ThemeEditorStatus) *ssh.Client {
			t.Helper()
			deadline := time.Now().Add(20 * time.Second)
			for {
				client, err := ssh.Dial("tcp", net.JoinHostPort("127.0.0.1", fmt.Sprint(status.SSH.Port)), &ssh.ClientConfig{
					User: status.SSH.Username, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: ssh.FixedHostKey(hostKey), Timeout: 3 * time.Second,
				})
				if err == nil {
					return client
				}
				if time.Now().After(deadline) {
					t.Fatalf("SSH did not become ready: %v", err)
				}
				time.Sleep(100 * time.Millisecond)
			}
		}
		sshClient := dialSSH(status)
		defer sshClient.Close()
		shell, err := sshClient.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		output, err := shell.CombinedOutput(`test "$(id -u)" = 200003 && test "$(stat -c '%u:%g %a' /run /run/sshd)" = "$(printf '0:0 755\n0:0 755')"`)
		_ = shell.Close()
		if err != nil {
			t.Fatalf("SSH identity or privilege-separation directory: %s %v", output, err)
		}
		shell, err = sshClient.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		output, err = shell.CombinedOutput("set -e; node --version; npm --version; php --version | head -1; composer --version; git --version; printf 'persisted-desktop-home' > \"$HOME/editor-home-fixture\"; node -e 'const fs=require(\"node:fs\"),path=require(\"node:path\");const root=path.join(process.env.HOME,\".vscode-server/extensions\");if(!fs.readdirSync(root).some(entry=>entry.startsWith(\"mirror-and-mountain.aeris-editor-idle-\")&&fs.existsSync(path.join(root,entry,\"extension.js\"))))throw new Error(\"Desktop idle warning extension missing\");'")
		_ = shell.Close()
		if err != nil || !strings.Contains(string(output), "v22.") || !strings.Contains(string(output), "Composer version") {
			t.Fatalf("SSH editor toolchain: %s %v", output, err)
		}
		shell, err = sshClient.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		output, err = shell.CombinedOutput("grep -E '^(NoNewPrivs|CapBnd):' /proc/self/status")
		_ = shell.Close()
		if err != nil || !strings.Contains(string(output), "NoNewPrivs:\t1") {
			t.Fatalf("SSH session lacks no-new-privileges: %s %v", output, err)
		}
		var bounding uint64
		for _, line := range strings.Split(string(output), "\n") {
			if strings.HasPrefix(line, "CapBnd:") {
				bounding, err = strconv.ParseUint(strings.TrimSpace(strings.TrimPrefix(line, "CapBnd:")), 16, 64)
				break
			}
		}
		const sshCapabilities = 1<<0 | 1<<1 | 1<<3 | 1<<5 | 1<<6 | 1<<7 | 1<<10 | 1<<18
		if err != nil || bounding == 0 || bounding & ^uint64(sshCapabilities) != 0 {
			t.Fatalf("SSH session has an unsafe capability bounding set: %s %v", output, err)
		}
		forward, err := sshClient.Dial("tcp", "127.0.0.1:22")
		if err != nil {
			t.Fatalf("development loopback forwarding required by VS Code was denied: %v", err)
		}
		_ = forward.Close()
		if other, err := sshClient.Dial("tcp", "mariadb:3306"); err == nil {
			_ = other.Close()
			t.Fatal("development forwarding escaped loopback")
		}
		if remote, err := sshClient.Listen("tcp", "127.0.0.1:0"); err == nil {
			_ = remote.Close()
			t.Fatal("remote forwarding was enabled")
		}
		if _, err := m.StopThemeEditor(rec.Slug); err != nil {
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		data := make([]byte, 4096)
		for {
			_, err := conn.Read(data)
			if err != nil {
				if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
					t.Fatal("stop left upgraded editor session connected")
				}
				break
			}
		}
		res, _ = get(pageURL)
		if res.StatusCode != 401 {
			t.Fatalf("stopped session still accepted: %d", res.StatusCode)
		}
		// Reopening desktop must reuse the editor home but not resume browser grants.
		originalSigner := signer
		_, replacementPrivate, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		signer, err = ssh.NewSignerFromKey(replacementPrivate)
		if err != nil {
			t.Fatal(err)
		}
		publicKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
		status, err = m.ThemeEditorDesktop(rec.Slug, ThemeEditorDesktopRequest{PublicKey: publicKey})
		if err != nil {
			t.Fatal(err)
		}
		reopened := dialSSH(status)
		if stale, err := ssh.Dial("tcp", net.JoinHostPort("127.0.0.1", fmt.Sprint(status.SSH.Port)), &ssh.ClientConfig{
			User: status.SSH.Username, Auth: []ssh.AuthMethod{ssh.PublicKeys(originalSigner)}, HostKeyCallback: ssh.FixedHostKey(hostKey), Timeout: 3 * time.Second,
		}); err == nil {
			_ = stale.Close()
			t.Fatal("previous workspace's SSH key regained access after another administrator reopened editing")
		}
		shell, err = reopened.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		output, err = shell.CombinedOutput("cat \"$HOME/editor-home-fixture\"")
		_ = shell.Close()
		_ = reopened.Close()
		if err != nil || string(output) != "persisted-desktop-home" {
			t.Fatalf("desktop home was not persisted: %q %v", output, err)
		}
		if _, err := m.StopThemeEditor(rec.Slug); err != nil {
			t.Fatal(err)
		}
		// Staging and production retain the original forwarding prohibition.
		for _, environment := range []string{"staging", "production"} {
			current, _ := m.readRecord(rec.Slug)
			current.Environment = environment
			current.Resources = DefaultAllocation(environment)
			if err := m.writeRecord(current); err != nil {
				t.Fatal(err)
			}
			statusSSH, err := m.ConfigureSSH(rec.Slug, SSHRequest{PublicKeys: []string{publicKey}})
			if err != nil {
				t.Fatal(err)
			}
			status.SSH = &statusSSH
			restricted := dialSSH(status)
			if local, err := restricted.Dial("tcp", "127.0.0.1:22"); err == nil {
				_ = local.Close()
				t.Fatalf("%s forwarding was enabled", environment)
			}
			session, err := restricted.NewSession()
			if err != nil {
				t.Fatal(err)
			}
			output, err := session.CombinedOutput("composer --version")
			_ = session.Close()
			if err != nil || !strings.Contains(string(output), "Composer version") {
				t.Fatalf("%s SSH managed environment: %s %v", environment, output, err)
			}
			_ = restricted.Close()
		}
		current, err := m.readRecord(rec.Slug)
		if err != nil {
			t.Fatal(err)
		}
		started := time.Now().UTC().Truncate(time.Second)
		expires := started.Add(time.Hour)
		current.Demo = &demoRecord{ProvisionDeadline: expires, LifetimeSeconds: 3600, StartedAt: &started, ExpiresAt: &expires}
		if err := m.writeRecord(current); err != nil {
			t.Fatal(err)
		}
		statusSSH, err := m.ConfigureSSH(rec.Slug, SSHRequest{PublicKeys: []string{publicKey}})
		if err != nil {
			t.Fatal(err)
		}
		status.SSH = &statusSSH
		demo := dialSSH(status)
		session, err := demo.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		output, err = session.CombinedOutput("composer --version; printf '%s %s %s\\n' \"$AERIS_DEMO_LIFETIME_SECONDS\" \"$AERIS_DEMO_STARTED_AT\" \"$AERIS_DEMO_EXPIRES_AT\"")
		_ = session.Close()
		_ = demo.Close()
		wantTiming := fmt.Sprintf("3600 %d %d", started.Unix(), expires.Unix())
		if err != nil || !strings.Contains(string(output), "Composer version") || !strings.Contains(string(output), wantTiming) {
			t.Fatalf("demo SSH managed environment: %s %v", output, err)
		}
		t.Log("verified live theme writes, password-protected browser backend, POST ticket bootstrap, prefixed HTML/assets, real VS Code WebSocket, host-pinned desktop SSH, Node/npm/PHP/Composer/Git, persistent desktop home, development-only loopback forwarding, remote-forwarding denial, staging/production forwarding denial and stop revocation")
	})
}
