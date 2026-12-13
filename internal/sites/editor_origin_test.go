package sites

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEditorOriginsPersistenceTicketsAndHostIsolation(t *testing.T) {
	m := newTestManager(t, &sshRunner{})
	rec := editorFixture(t, m)
	t.Setenv("AERIS_EDITOR_LISTEN", "127.0.0.1:0")
	t.Setenv("AERIS_EDITOR_PUBLIC_URL", "")
	addr, err := m.StartEditorGateway()
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"http://editor.example", "https://editor.example/", "https://user@editor.example", "https://editor.example?", "https://editor.example#", "https://editor.example/path", "https://bad_host"} {
		if _, err := m.SetThemeEditorOrigin(rec.Slug, invalid); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted %q: %v", invalid, err)
		}
	}
	first, err := m.SetThemeEditorOrigin(rec.Slug, "https://one.example")
	if err != nil || first.Port != addr.(*net.TCPAddr).Port || first.Origin != "https://one.example" {
		t.Fatalf("set origin: %#v %v", first, err)
	}
	second := rec
	second.Slug, second.Project = "second-site", "aeris-second-site-012345abcdef"
	if err := os.MkdirAll(filepath.Join(m.root, second.Slug), 0700); err != nil {
		t.Fatal(err)
	}
	if err := m.writeRecord(second); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetThemeEditorOrigin(second.Slug, "https://two.example"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetThemeEditorOrigin(second.Slug, first.Origin); !errors.Is(err, ErrConflict) {
		t.Fatalf("shared origin accepted: %v", err)
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer backend.Close()
	target, _ := url.Parse(backend.URL)
	rec, _ = m.readRecord(rec.Slug)
	if rec.EditorOrigin != first.Origin {
		t.Fatal("origin was not persisted")
	}
	rec.Editor = editorRecord{State: "ready", Generation: "origin-test", Port: 12345}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	m.editorBackends[rec.Slug] = editorBackend{url: target, cookie: "code-server-session=private", generation: rec.Editor.Generation}
	if _, err := m.SetThemeEditorOrigin(rec.Slug, "https://new.example"); !errors.Is(err, ErrConflict) {
		t.Fatalf("active origin changed: %v", err)
	}
	if _, err := m.SetThemeEditorOrigin(rec.Slug, first.Origin); err != nil {
		t.Fatalf("identical origin rejected: %v", err)
	}
	session, err := m.ThemeEditorBrowser(rec.Slug)
	if err != nil || !strings.HasPrefix(session.URL, first.Origin+"/editor/") {
		t.Fatalf("ticket origin: %#v %v", session, err)
	}
	path := "/editor/" + rec.Slug + "/bootstrap"
	call := func(host string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, host+path, strings.NewReader("ticket="+session.Ticket))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		res := httptest.NewRecorder()
		m.editor.ServeHTTP(res, req)
		return res
	}
	if res := call("https://two.example"); res.Code != http.StatusForbidden {
		t.Fatalf("wrong host accepted: %d", res.Code)
	}
	res := call(first.Origin)
	if res.Code != http.StatusSeeOther || len(res.Result().Cookies()) != 1 || !res.Result().Cookies()[0].Secure {
		t.Fatalf("bootstrap: %d %#v", res.Code, res.Header())
	}
	req := httptest.NewRequest(http.MethodPost, first.Origin+"/editor/"+rec.Slug+"/write", nil)
	req.AddCookie(res.Result().Cookies()[0])
	req.Header.Set("Origin", "https://two.example")
	res = httptest.NewRecorder()
	m.editor.ServeHTTP(res, req)
	if res.Code != http.StatusForbidden {
		t.Fatalf("wrong origin accepted: %d", res.Code)
	}
}
