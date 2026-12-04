package api

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/mirror-and-mountain/aeris-worker/internal/sites"
)

type themeEditorService interface {
	ThemeEditorSupported() bool
	ThemeEditorStatus(string) (sites.ThemeEditorStatus, error)
	StartThemeEditor(string) (sites.ThemeEditorStatus, error)
	StopThemeEditor(string) (sites.ThemeEditorStatus, error)
	ThemeEditorBrowser(string) (sites.ThemeEditorBrowserSession, error)
	ThemeEditorDesktop(string, sites.ThemeEditorDesktopRequest) (sites.ThemeEditorStatus, error)
}

func registerThemeEditorRoutes(mux *http.ServeMux, authorize func(http.HandlerFunc) http.HandlerFunc, service SiteService) {
	for _, method := range []string{"GET", "POST", "DELETE"} {
		method := method
		mux.HandleFunc(method+" /v1/sites/{slug}/theme-editor", authorize(func(w http.ResponseWriter, r *http.Request) {
			editor, ok := service.(themeEditorService)
			if !ok || !editor.ThemeEditorSupported() {
				http.Error(w, "Theme editing is unavailable", http.StatusServiceUnavailable)
				return
			}
			var status sites.ThemeEditorStatus
			var err error
			switch method {
			case "GET":
				status, err = editor.ThemeEditorStatus(r.PathValue("slug"))
			case "POST":
				status, err = editor.StartThemeEditor(r.PathValue("slug"))
			case "DELETE":
				status, err = editor.StopThemeEditor(r.PathValue("slug"))
			}
			if err != nil {
				siteError(w, err)
				return
			}
			code := http.StatusOK
			if method == "POST" && status.State == "starting" {
				code = http.StatusAccepted
			}
			writeJSON(w, code, status)
		}))
	}
	mux.HandleFunc("POST /v1/sites/{slug}/theme-editor/browser", authorize(func(w http.ResponseWriter, r *http.Request) {
		editor, ok := service.(themeEditorService)
		if !ok || !editor.ThemeEditorSupported() {
			http.Error(w, "Theme editing is unavailable", http.StatusServiceUnavailable)
			return
		}
		session, err := editor.ThemeEditorBrowser(r.PathValue("slug"))
		if err != nil {
			siteError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, session)
	}))
	mux.HandleFunc("POST /v1/sites/{slug}/theme-editor/desktop", authorize(func(w http.ResponseWriter, r *http.Request) {
		editor, ok := service.(themeEditorService)
		if !ok || !editor.ThemeEditorSupported() {
			http.Error(w, "Theme editing is unavailable", http.StatusServiceUnavailable)
			return
		}
		var request sites.ThemeEditorDesktopRequest
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 10<<10))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		if err := decoder.Decode(&struct{}{}); err != io.EOF {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		status, err := editor.ThemeEditorDesktop(r.PathValue("slug"), request)
		if err != nil {
			siteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, status)
	}))
}
