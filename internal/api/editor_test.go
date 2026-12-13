package api

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

type fakeEditorSites struct{ fakeSites }

func (*fakeEditorSites) SetThemeEditorOrigin(_ string, origin string) (sites.ThemeEditorOrigin, error) {
	return sites.ThemeEditorOrigin{Origin: origin, Port: 8091}, nil
}
func (*fakeEditorSites) DevelopmentSSHStatus(string) (sites.DevelopmentSSHStatus, error) {
	return sites.DevelopmentSSHStatus{Hostname: "worker.example", Available: true}, nil
}
func (*fakeEditorSites) ConfigureDevelopmentSSH(_ string, req sites.SSHRequest) (sites.DevelopmentSSHStatus, error) {
	if len(req.PublicKeys) == 0 {
		return sites.DevelopmentSSHStatus{}, sites.ErrInvalid
	}
	return sites.DevelopmentSSHStatus{SSHStatus: sites.SSHStatus{Enabled: true}}, nil
}
func (*fakeEditorSites) DisableDevelopmentSSH(string) (sites.DevelopmentSSHStatus, error) {
	return sites.DevelopmentSSHStatus{}, nil
}

func (*fakeEditorSites) ThemeEditorSupported() bool { return true }
func (*fakeEditorSites) ThemeEditorStatus(string) (sites.ThemeEditorStatus, error) {
	expires := time.Date(2026, 12, 3, 12, 45, 0, 0, time.UTC)
	return sites.ThemeEditorStatus{
		State: "ready", ThemePath: "/var/www/html/public/wp-content/themes/theme", SSHHost: "localhost",
		IdleTimeoutSeconds: 1800, IdleWarningSeconds: 300, IdleExpiresAt: &expires, IdleWarning: true,
	}, nil
}

func TestDevelopmentEditingAPIAuthenticationAndSchema(t *testing.T) {
	handler := NewHandler("test-token", &fakeEditorSites{})
	workerRequest := httptest.NewRequest("GET", "/v1/worker", nil)
	workerRequest.Header.Set("Authorization", "Bearer test-token")
	workerResponse := httptest.NewRecorder()
	handler.ServeHTTP(workerResponse, workerRequest)
	if !strings.Contains(workerResponse.Body.String(), `"development_ssh_supported":true`) {
		t.Fatalf("development SSH capability missing: %s", workerResponse.Body.String())
	}
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{"GET", "/development-ssh", "", 200},
		{"PUT", "/development-ssh", `{"public_keys":["key"],"port":2222}`, 200},
		{"PUT", "/development-ssh", `{"public_keys":[]}`, 400},
		{"PUT", "/development-ssh", `{"public_keys":["key"],"proxy":"bad"}`, 400},
		{"PUT", "/development-ssh", `{"public_keys":["key"]} {}`, 400},
		{"DELETE", "/development-ssh", "", 200},
		{"PUT", "/theme-editor/origin", `{"origin":"https://editor.example"}`, 200},
		{"PUT", "/theme-editor/origin", `{"origin":"https://editor.example","extra":true}`, 400},
	} {
		for _, authorized := range []bool{false, true} {
			req := httptest.NewRequest(tc.method, "/v1/sites/example"+tc.path, strings.NewReader(tc.body))
			if authorized {
				req.Header.Set("Authorization", "Bearer test-token")
			}
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, req)
			want := tc.want
			if !authorized {
				want = 401
			}
			if res.Code != want {
				t.Fatalf("%s %s authenticated=%v: %d %s", tc.method, tc.path, authorized, res.Code, res.Body.String())
			}
		}
	}
}
func (*fakeEditorSites) StartThemeEditor(string) (sites.ThemeEditorStatus, error) {
	return sites.ThemeEditorStatus{State: "starting"}, nil
}
func (*fakeEditorSites) StopThemeEditor(string) (sites.ThemeEditorStatus, error) {
	return sites.ThemeEditorStatus{State: "stopped"}, nil
}
func (*fakeEditorSites) ThemeEditorDesktop(_ string, req sites.ThemeEditorDesktopRequest) (sites.ThemeEditorStatus, error) {
	if req.PublicKey == "" {
		return sites.ThemeEditorStatus{}, sites.ErrInvalid
	}
	return sites.ThemeEditorStatus{State: "ready", SSH: &sites.SSHStatus{Enabled: true}}, nil
}
func (*fakeEditorSites) ThemeEditorBrowser(string) (sites.ThemeEditorBrowserSession, error) {
	return sites.ThemeEditorBrowserSession{URL: "https://editor.example/editor/theme/bootstrap", Ticket: strings.Repeat("a", 64)}, nil
}

func TestThemeEditorAPIAuthenticationAndSchema(t *testing.T) {
	handler := NewHandler("test-token", &fakeEditorSites{})
	base := "/v1/sites/example/theme-editor"
	for _, tc := range []struct {
		method, suffix, body string
		want                 int
	}{
		{"GET", "", "", 200},
		{"POST", "", "", 202},
		{"DELETE", "", "", 200},
		{"POST", "/browser", "", 200},
		{"POST", "/desktop", `{"public_key":"human-public-key"}`, 200},
		{"POST", "/desktop", `{"public_key":"key","private_key":"forbidden"}`, 400},
		{"POST", "/desktop", `{"public_key":"key"} {}`, 400},
		{"POST", "/desktop", `{}`, 400},
	} {
		for _, authorized := range []bool{false, true} {
			req := httptest.NewRequest(tc.method, base+tc.suffix, strings.NewReader(tc.body))
			if authorized {
				req.Header.Set("Authorization", "Bearer test-token")
			}
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, req)
			want := tc.want
			if !authorized {
				want = 401
			}
			if res.Code != want {
				t.Fatalf("%s %s auth=%v: %d want %d", tc.method, tc.suffix, authorized, res.Code, want)
			}
			if authorized && tc.method == "GET" && tc.suffix == "" {
				var metadata map[string]any
				if err := json.Unmarshal(res.Body.Bytes(), &metadata); err != nil {
					t.Fatal(err)
				}
				if metadata["idle_expires_at"] != "2026-12-03T12:45:00Z" ||
					metadata["idle_timeout_seconds"] != float64(1800) ||
					metadata["idle_warning_seconds"] != float64(300) || metadata["idle_warning"] != true {
					t.Fatalf("missing idle metadata: %s", res.Body.String())
				}
			}
		}
	}
	for _, service := range []SiteService{&fakeSites{}, &fakeEditorSites{}} {
		handler := NewHandler("test-token", service)
		req := httptest.NewRequest("GET", "/v1/worker", nil)
		req.Header.Set("Authorization", "Bearer test-token")
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		var capabilities map[string]any
		if err := json.Unmarshal(res.Body.Bytes(), &capabilities); err != nil {
			t.Fatal(err)
		}
		_, supported := service.(*fakeEditorSites)
		if capabilities["theme_editor_supported"] != supported {
			t.Fatalf("optional capability: %s", res.Body.String())
		}
	}
	req := httptest.NewRequest("GET", base, nil)
	req.Header.Set("Authorization", "Bearer test-token")
	res := httptest.NewRecorder()
	NewHandler("test-token", &fakeSites{}).ServeHTTP(res, req)
	if res.Code != 503 {
		t.Fatalf("unavailable editor: %d", res.Code)
	}
}
