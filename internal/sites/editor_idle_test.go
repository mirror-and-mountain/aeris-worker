package sites

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type idleEditorRunner struct {
	sshRunner
	idleMu         sync.Mutex
	sshIO          string
	editorIO       string
	sshActivity    string
	editorActivity string
	statusWrites   []string
	warnings       int
	failStop       bool
}

func (r *idleEditorRunner) Run(ctx context.Context, engine string, args, env []string, out io.Writer) error {
	r.idleMu.Lock()
	defer r.idleMu.Unlock()
	if contains(args, "exec") {
		script := args[len(args)-1]
		if strings.Contains(script, "idle-status.json.next") {
			r.statusWrites = append(r.statusWrites, script)
		}
		if strings.Contains(script, "[Aeris]") {
			r.warnings++
			if contains(args, "ssh") {
				r.sshIO += "\nnotice timestamp"
			} else {
				r.editorIO += "\nnotice timestamp"
			}
		}
		if contains(args, "ssh") {
			if strings.Contains(script, editorActivityMarker) {
				_, err := io.WriteString(out, r.sshIO+editorActivityMarker+"\n"+r.sshActivity)
				return err
			}
			_, err := io.WriteString(out, r.sshIO)
			return err
		}
		if strings.Contains(script, editorActivityMarker) {
			_, err := io.WriteString(out, r.editorIO+editorActivityMarker+"\n"+r.editorActivity)
			return err
		}
		_, err := io.WriteString(out, r.editorIO)
		return err
	}
	if r.failStop && contains(args, "rm") {
		return errors.New("stop unavailable")
	}
	return r.sshRunner.Run(ctx, engine, args, env, out)
}

func idleEditorFixture(t *testing.T) (*Manager, *idleEditorRunner, record, time.Time) {
	t.Helper()
	runner := &idleEditorRunner{sshIO: "shell 10 20\n", editorIO: "shell 30 40\n"}
	m := newTestManager(t, runner)
	// Tests drive the monitor with a fake clock, never wall-clock sleeps.
	m.editorIdleCancel()
	<-m.editorIdleDone
	rec := editorFixture(t, m)
	if _, err := m.ThemeEditorDesktop(rec.Slug, ThemeEditorDesktopRequest{PublicKey: testPublicKey(t)}); err != nil {
		t.Fatal(err)
	}
	rec, _ = m.readRecord(rec.Slug)
	now := time.Now().UTC()
	m.mu.Lock()
	m.editorIdle[rec.Slug].expires = now.Add(editorIdleTimeout)
	m.mu.Unlock()
	m.checkEditorIdle(context.Background(), func() time.Time { return now })
	return m, runner, rec, now
}

func TestEditorIdleExpiryAndStatusPolling(t *testing.T) {
	m, _, rec, now := idleEditorFixture(t)
	want := now.Add(editorIdleTimeout)
	for i := 0; i < 3; i++ {
		status, err := m.ThemeEditorStatus(rec.Slug)
		if err != nil || status.IdleExpiresAt == nil || !status.IdleExpiresAt.Equal(want) {
			t.Fatalf("status polling changed expiry: %#v %v", status, err)
		}
		// Idempotent open/enrollment is not evidence of browser or SSH activity.
		if _, err := m.StartThemeEditor(rec.Slug); err != nil {
			t.Fatal(err)
		}
	}
	m.checkEditorIdle(context.Background(), func() time.Time { return want })
	status, err := m.ThemeEditorStatus(rec.Slug)
	if err != nil || status.State != "stopped" || status.IdleExpiresAt != nil || status.SSH.Enabled {
		t.Fatalf("idle workspace not securely stopped: %#v %v", status, err)
	}
	rec, _ = m.readRecord(rec.Slug)
	if len(rec.Editor.PublicKeys) != 0 {
		t.Fatal("idle close retained workspace SSH keys")
	}
}

func TestEditorIdleSSHAndBrowserTerminalActivity(t *testing.T) {
	for _, channel := range []string{"ssh", "editor", "ssh-extension", "editor-extension"} {
		t.Run(channel, func(t *testing.T) {
			m, runner, rec, now := idleEditorFixture(t)
			if strings.HasPrefix(channel, "editor") {
				rec.Editor.Port = 12345
				if err := m.writeRecord(rec); err != nil {
					t.Fatal(err)
				}
				m.checkEditorIdle(context.Background(), func() time.Time { return now })
			}
			active := now.Add(editorIdleTimeout - time.Second)
			runner.idleMu.Lock()
			switch channel {
			case "ssh":
				runner.sshIO = "shell 11 20\n"
			case "editor":
				runner.editorIO = "shell 30 41\n"
			case "ssh-extension":
				runner.sshActivity = "new document/selection input"
			case "editor-extension":
				runner.editorActivity = "new unsaved input"
			}
			runner.idleMu.Unlock()
			m.checkEditorIdle(context.Background(), func() time.Time { return active })
			m.mu.Lock()
			expires := m.editorIdle[rec.Slug].expires
			m.mu.Unlock()
			if !expires.Equal(active.Add(editorIdleTimeout)) {
				t.Fatalf("%s activity did not reset deadline: %v", channel, expires)
			}
			m.checkEditorIdle(context.Background(), func() time.Time { return now.Add(editorIdleTimeout) })
			current, _ := m.readRecord(rec.Slug)
			if current.Editor.State != "ready" {
				t.Fatalf("%s expired after activity: %s", channel, current.Editor.State)
			}
		})
	}
}

func TestEditorIdleStatusBridgeDoesNotExtendLease(t *testing.T) {
	m, runner, rec, now := idleEditorFixture(t)
	m.checkEditorIdle(context.Background(), func() time.Time { return now.Add(time.Minute) })
	m.checkEditorIdle(context.Background(), func() time.Time { return now.Add(2 * time.Minute) })
	if len(runner.statusWrites) != 3 {
		t.Fatalf("status was not published each cycle: %d", len(runner.statusWrites))
	}
	script := runner.statusWrites[len(runner.statusWrites)-1]
	if !strings.Contains(script, `"generation":"`+rec.Editor.Generation+`"`) ||
		!strings.Contains(script, `"idle_expires_at":"`+now.Add(editorIdleTimeout).Format(time.RFC3339Nano)+`"`) ||
		!strings.Contains(script, "umask 077") {
		t.Fatalf("status bridge missing private deadline metadata: %s", script)
	}
	m.mu.Lock()
	expires := m.editorIdle[rec.Slug].expires
	m.mu.Unlock()
	if !expires.Equal(now.Add(editorIdleTimeout)) {
		t.Fatal("worker status publication extended idle lease")
	}
}

func TestEditorIdleWarningAndManualClose(t *testing.T) {
	m, runner, rec, now := idleEditorFixture(t)
	warningAt := now.Add(editorIdleTimeout - editorIdleWarning)
	m.checkEditorIdle(context.Background(), func() time.Time { return warningAt })
	m.checkEditorIdle(context.Background(), func() time.Time { return warningAt.Add(time.Second) })
	if runner.warnings != 1 {
		t.Fatalf("warning repeated or absent: %d", runner.warnings)
	}
	m.mu.Lock()
	var status ThemeEditorStatus
	m.editorIdleStatusLocked(rec.Slug, &status, warningAt)
	expires := m.editorIdle[rec.Slug].expires
	m.mu.Unlock()
	if !expires.Equal(now.Add(editorIdleTimeout)) {
		t.Fatal("terminal warning extended its own idle deadline")
	}
	if !status.IdleWarning || status.IdleWarningSeconds != 300 {
		t.Fatalf("warning metadata: %#v", status)
	}
	m.mu.Lock()
	accepted := m.editorActivityLocked(rec.Slug, rec.Editor.Generation, warningAt.Add(time.Second))
	m.editorIdleStatusLocked(rec.Slug, &status, warningAt.Add(time.Second))
	m.mu.Unlock()
	if !accepted {
		t.Fatal("live activity was refused")
	}
	if status.IdleWarning {
		t.Fatal("activity failed to clear warning")
	}
	m.checkEditorIdle(context.Background(), func() time.Time {
		return warningAt.Add(time.Second).Add(editorIdleTimeout - editorIdleWarning)
	})
	if runner.warnings != 2 {
		t.Fatal("a new idle period did not warn again")
	}
	status, err := m.StopThemeEditor(rec.Slug)
	if err != nil || status.State != "stopped" || status.IdleExpiresAt != nil {
		t.Fatalf("manual close delayed by timer: %#v %v", status, err)
	}
	m.checkEditorIdle(context.Background(), func() time.Time { return now.Add(time.Hour) })
}

func TestEditorIdleStaleExpiryCannotCloseActiveOrNewWorkspace(t *testing.T) {
	m, _, rec, now := idleEditorFixture(t)
	expired := now.Add(editorIdleTimeout)
	m.mu.Lock()
	m.editorActivityLocked(rec.Slug, rec.Editor.Generation, expired.Add(-time.Second))
	m.mu.Unlock()
	if _, err := m.stopThemeEditor(rec.Slug, rec.Editor.Generation, expired); err != nil {
		t.Fatal(err)
	}
	current, _ := m.readRecord(rec.Slug)
	if current.Editor.State != "ready" {
		t.Fatal("a stale expiry closed an active workspace")
	}
	if _, err := m.StopThemeEditor(rec.Slug); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ThemeEditorDesktop(rec.Slug, ThemeEditorDesktopRequest{PublicKey: testPublicKey(t)}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.stopThemeEditor(rec.Slug, rec.Editor.Generation, expired.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	current, _ = m.readRecord(rec.Slug)
	if current.Editor.State != "ready" || current.Editor.Generation == rec.Editor.Generation {
		t.Fatal("a stale generation closed a reopened workspace")
	}
}

func TestEditorIdleCleanupFailureRetries(t *testing.T) {
	m, runner, rec, now := idleEditorFixture(t)
	runner.failStop = true
	expired := now.Add(editorIdleTimeout)
	m.checkEditorIdle(context.Background(), func() time.Time { return expired })
	current, _ := m.readRecord(rec.Slug)
	if current.Editor.State != "failed" || m.editorIdle[rec.Slug] == nil {
		t.Fatal("cleanup failure was not fenced and retained for retry")
	}
	runner.failStop = false
	m.checkEditorIdle(context.Background(), func() time.Time { return expired.Add(time.Second) })
	current, _ = m.readRecord(rec.Slug)
	if current.Editor.State != "stopped" {
		t.Fatalf("cleanup retry failed: %s", current.Editor.State)
	}
}

func TestEditorIdleRecoveryClosesUnmonitoredSSH(t *testing.T) {
	m, _, rec, _ := idleEditorFixture(t)
	m.mu.Lock()
	delete(m.editorIdle, rec.Slug)
	if err := m.recoverEditors(); err != nil {
		m.mu.Unlock()
		t.Fatal(err)
	}
	current, _ := m.readRecord(rec.Slug)
	scheduled := m.editorIdle[rec.Slug] != nil
	m.mu.Unlock()
	if current.Editor.State != "failed" || !scheduled {
		t.Fatal("restart did not fence and schedule orphaned workspace cleanup")
	}
	m.checkEditorIdle(context.Background(), time.Now)
	current, _ = m.readRecord(rec.Slug)
	if current.Editor.State != "stopped" || current.SSH.State != "disabled" || len(current.Editor.PublicKeys) != 0 {
		t.Fatal("restart left an SSH workspace outside the idle monitor")
	}
}

func TestEditorTransientHealthFailureDoesNotRevokeBrowserSession(t *testing.T) {
	m, _, rec, _ := idleEditorFixture(t)
	rec.Editor.Port = 12345
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	var unavailable atomic.Bool
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 || unavailable.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()
	target, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	m.editorBackends[rec.Slug] = editorBackend{url: target, generation: rec.Editor.Generation}
	t.Setenv("AERIS_EDITOR_LISTEN", "127.0.0.1:0")
	t.Setenv("AERIS_EDITOR_PUBLIC_URL", "")
	if _, err := m.StartEditorGateway(); err != nil {
		t.Fatal(err)
	}
	g := m.editor
	g.sessions[sha256.Sum256([]byte("browser-session"))] = editorGrant{
		slug: rec.Slug, generation: rec.Editor.Generation, expires: time.Now().Add(time.Hour),
	}
	idleStatus := func() int {
		req := httptest.NewRequest(http.MethodGet, g.publicURL.String()+"/editor/"+rec.Slug+"/_aeris/idle", nil)
		req.AddCookie(&http.Cookie{Name: "aeris_editor", Value: "browser-session"})
		res := httptest.NewRecorder()
		g.ServeHTTP(res, req)
		return res.Code
	}

	status, err := m.ThemeEditorStatus(rec.Slug)
	if err != nil || status.State != "ready" || idleStatus() != http.StatusOK {
		t.Fatalf("transient backend failure revoked a healthy session: %#v %v", status, err)
	}
	unavailable.Store(true)
	status, err = m.ThemeEditorStatus(rec.Slug)
	if err != nil || status.State != "failed" || idleStatus() != http.StatusUnauthorized {
		t.Fatalf("persistent backend failure did not revoke the session: %#v %v", status, err)
	}
}

func TestEditorGatewayIdleActivityAndInjection(t *testing.T) {
	m, _, rec, _ := idleEditorFixture(t)
	rec.Editor.Port = 12345
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<html><head></head><body>editor</body></html>")
	}))
	defer backend.Close()
	target, _ := url.Parse(backend.URL)
	m.editorBackends[rec.Slug] = editorBackend{url: target, generation: rec.Editor.Generation}
	t.Setenv("AERIS_EDITOR_LISTEN", "127.0.0.1:0")
	if _, err := m.StartEditorGateway(); err != nil {
		t.Fatal(err)
	}
	g := m.editor
	sessionKey := sha256.Sum256([]byte("browser-session"))
	g.sessions[sessionKey] = editorGrant{slug: rec.Slug, generation: rec.Editor.Generation, expires: time.Now().Add(time.Hour)}
	prefix := "/editor/" + rec.Slug + "/"
	call := func(method, path, origin string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, g.publicURL.String()+prefix+path, nil)
		req.AddCookie(&http.Cookie{Name: "aeris_editor", Value: "browser-session"})
		req.Header.Set("Origin", origin)
		res := httptest.NewRecorder()
		g.ServeHTTP(res, req)
		return res
	}
	res := call("GET", "", "")
	if res.Code != 200 || !strings.Contains(res.Body.String(), prefix+"_aeris/idle.js") {
		t.Fatalf("missing in-editor warning client: %d %s", res.Code, res.Body.String())
	}
	m.mu.Lock()
	before := time.Now().Add(4 * time.Minute)
	m.editorIdle[rec.Slug].expires = before
	m.mu.Unlock()
	for i := 0; i < 2; i++ {
		res = call("GET", "_aeris/idle", "")
		if res.Code != 200 {
			t.Fatal(res.Code)
		}
		var metadata ThemeEditorStatus
		if err := json.Unmarshal(res.Body.Bytes(), &metadata); err != nil || !metadata.IdleExpiresAt.Equal(before) {
			t.Fatalf("gateway polling extended deadline: %s %v", res.Body.String(), err)
		}
	}
	if res = call("POST", "_aeris/idle", "https://evil.example"); res.Code != 403 {
		t.Fatal("cross-origin activity accepted")
	}
	if res = call("POST", "_aeris/idle", g.publicURL.String()); res.Code != 200 {
		t.Fatalf("browser input rejected: %d", res.Code)
	}
	m.mu.Lock()
	idle := m.editorIdle[rec.Slug]
	if !idle.expires.After(before) || idle.warned {
		t.Fatal("browser input failed to reset deadline and warning")
	}
	idle.expires = time.Now().Add(-time.Second)
	m.mu.Unlock()
	if res = call("POST", "_aeris/idle", g.publicURL.String()); res.Code != 410 {
		t.Fatalf("expired session revived: %d", res.Code)
	}
}
