package sites

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type editorGrant struct {
	slug       string
	generation string
	expires    time.Time
}

type editorGateway struct {
	manager   *Manager
	publicURL *url.URL
	server    *http.Server
	mu        sync.Mutex
	tickets   map[[32]byte]editorGrant
	sessions  map[[32]byte]editorGrant
	streams   map[*editorStream]string
	port      int
}

// StartEditorGateway starts a separate browser-only listener. The management API
// keeps its existing client-certificate and token requirements.
func (m *Manager) StartEditorGateway() (net.Addr, error) {
	listen := os.Getenv("AERIS_EDITOR_LISTEN")
	if listen == "" {
		listen = "127.0.0.1:8091"
	}
	if listen == "off" {
		return nil, nil
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		return nil, errors.New("AERIS_EDITOR_LISTEN must be a literal loopback address:port, or off")
	}
	public := os.Getenv("AERIS_EDITOR_PUBLIC_URL")
	if public == "" {
		public = "http://" + net.JoinHostPort("localhost", port)
	}
	target, err := url.Parse(public)
	if err != nil || target.Host == "" || target.User != nil || target.RawQuery != "" || target.ForceQuery ||
		target.Fragment != "" || strings.Contains(public, "#") || !validEditorSSHHost(target.Hostname()) ||
		strings.HasSuffix(target.Host, ":") || (target.Path != "" && target.Path != "/") ||
		(target.Scheme != "https" && !(target.Scheme == "http" && loopbackHostname(target.Hostname()))) {
		return nil, errors.New("AERIS_EDITOR_PUBLIC_URL must be an HTTPS origin, or an HTTP loopback origin")
	}
	target.Path = ""
	target.Host = strings.ToLower(target.Host)
	if publicPort := target.Port(); publicPort != "" {
		number, parseErr := strconv.Atoi(publicPort)
		if parseErr != nil || number < 0 || number > 65535 || (number == 0 && !(port == "0" && os.Getenv("AERIS_EDITOR_PUBLIC_URL") == "")) {
			return nil, errors.New("AERIS_EDITOR_PUBLIC_URL has an invalid port")
		}
		if (target.Scheme == "https" && publicPort == "443") || (target.Scheme == "http" && publicPort == "80") {
			target.Host = target.Hostname()
			if strings.Contains(target.Host, ":") {
				target.Host = "[" + target.Host + "]"
			}
		}
	}
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return nil, fmt.Errorf("listen for browser editors: %w", err)
	}
	if port == "0" && os.Getenv("AERIS_EDITOR_PUBLIC_URL") == "" {
		_, actualPort, _ := net.SplitHostPort(listener.Addr().String())
		target.Host = net.JoinHostPort("localhost", actualPort)
	}
	g := &editorGateway{
		manager: m, publicURL: target,
		tickets: make(map[[32]byte]editorGrant), sessions: make(map[[32]byte]editorGrant),
		streams: make(map[*editorStream]string),
		port:    listener.Addr().(*net.TCPAddr).Port,
	}
	g.server = &http.Server{Handler: g, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 16 << 10}
	m.mu.Lock()
	if m.editor != nil {
		m.mu.Unlock()
		_ = listener.Close()
		return nil, errors.New("browser editor gateway already started")
	}
	m.editor = g
	m.mu.Unlock()
	go func() {
		if err := g.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("browser editor gateway stopped", "error", err)
			m.mu.Lock()
			if m.editor == g {
				m.editor = nil
			}
			m.mu.Unlock()
			g.close()
		}
	}()
	return listener.Addr(), nil
}

func loopbackHostname(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (g *editorGateway) close() {
	_ = g.server.Close()
	g.mu.Lock()
	defer g.mu.Unlock()
	g.tickets = make(map[[32]byte]editorGrant)
	g.sessions = make(map[[32]byte]editorGrant)
	for stream := range g.streams {
		_ = stream.ReadWriteCloser.Close()
	}
}

func (g *editorGateway) mint(rec record) (ThemeEditorBrowserSession, error) {
	origin := g.origin(rec)
	if origin.Host == "" {
		return ThemeEditorBrowserSession{}, fmt.Errorf("%w: invalid configured browser origin", ErrConflict)
	}
	ticket, err := randomHex(32)
	if err != nil {
		return ThemeEditorBrowserSession{}, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	for key, grant := range g.tickets {
		if !now.Before(grant.expires) {
			delete(g.tickets, key)
		}
	}
	for key, grant := range g.sessions {
		if !now.Before(grant.expires) {
			delete(g.sessions, key)
		}
	}
	if len(g.tickets) >= 1024 || len(g.sessions) >= 1024 {
		return ThemeEditorBrowserSession{}, fmt.Errorf("%w: too many editor sessions", ErrConflict)
	}
	g.tickets[sha256.Sum256([]byte(ticket))] = editorGrant{slug: rec.Slug, generation: rec.Editor.Generation, expires: now.Add(time.Minute)}
	return ThemeEditorBrowserSession{URL: origin.String() + "/editor/" + rec.Slug + "/bootstrap", Ticket: ticket}, nil
}

func (g *editorGateway) origin(rec record) *url.URL {
	if rec.EditorOrigin != "" {
		if u, err := parseBrowserOrigin(rec.EditorOrigin); err == nil {
			return u
		}
		return &url.URL{}
	}
	return g.publicURL
}

func (g *editorGateway) revoke(slug string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for key, grant := range g.tickets {
		if grant.slug == slug {
			delete(g.tickets, key)
		}
	}
	for key, grant := range g.sessions {
		if grant.slug == slug {
			delete(g.sessions, key)
		}
	}
	for stream, site := range g.streams {
		if site == slug {
			_ = stream.ReadWriteCloser.Close()
		}
	}
}

func (g *editorGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'self'")
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 3)
	if len(parts) != 3 || parts[0] != "editor" || !slugPattern.MatchString(parts[1]) ||
		r.URL.RawPath != "" || strings.Contains(r.URL.Path, "\\") {
		http.NotFound(w, r)
		return
	}
	slug, path := parts[1], parts[2]
	g.manager.mu.Lock()
	hostRec, _ := g.manager.lifecycleRecord(slug)
	origin := g.origin(hostRec)
	g.manager.mu.Unlock()
	if !strings.EqualFold(r.Host, origin.Host) {
		http.Error(w, "Invalid editor host", http.StatusForbidden)
		return
	}
	prefix := "/editor/" + slug + "/"
	if path == "bootstrap" {
		g.bootstrap(w, r, slug, prefix, origin)
		return
	}
	cookie, err := r.Cookie("aeris_editor")
	if err != nil {
		http.Error(w, "Editor session required", http.StatusUnauthorized)
		return
	}
	g.mu.Lock()
	grant, ok := g.sessions[sha256.Sum256([]byte(cookie.Value))]
	g.mu.Unlock()
	if !ok || grant.slug != slug || !time.Now().Before(grant.expires) {
		http.Error(w, "Editor session expired", http.StatusUnauthorized)
		return
	}
	// All modifying requests and every WebSocket upgrade must come from the
	// configured editor origin, never a sibling site or a forged proxy header.
	upgrade := strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
	if upgrade || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		if r.Header.Get("Origin") != origin.String() {
			http.Error(w, "Invalid editor origin", http.StatusForbidden)
			return
		}
	}
	g.manager.mu.Lock()
	rec, readErr := g.manager.lifecycleRecord(slug)
	backend, exists := g.manager.editorBackends[slug]
	_, fenced := g.manager.syncRuns[groupRoot(rec)]
	allowed := readErr == nil && exists && rec.Editor.State == "ready" &&
		rec.Editor.Generation == grant.generation && backend.generation == grant.generation &&
		rec.Environment == "development" && rec.Status == "ready" && rec.Operation == "" && !fenced
	g.manager.mu.Unlock()
	if !allowed {
		http.Error(w, "Editor is not ready", http.StatusConflict)
		return
	}
	if path == "_aeris/idle" || path == "_aeris/idle.js" {
		g.serveIdle(w, r, grant, path)
		return
	}
	// Do not expose code-server's arbitrary local port proxy as another route
	// around the worker's transport policy.
	for _, segment := range strings.Split(path, "/") {
		if segment == ".." || segment == "." || segment == "proxy" || segment == "absproxy" || segment == "login" {
			http.NotFound(w, r)
			return
		}
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(backend.url)
			pr.Out.URL.Path = "/" + path
			pr.Out.URL.RawPath = ""
			pr.Out.Host = origin.Host
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("Cookie")
			pr.Out.Header.Set("Cookie", backend.cookie)
			pr.Out.Header.Del("Forwarded")
			pr.Out.Header.Del("X-Forwarded-Host")
			pr.Out.Header.Del("Accept-Encoding")
			pr.Out.Header.Set("X-Forwarded-Proto", origin.Scheme)
		},
		ModifyResponse: func(res *http.Response) error {
			res.Header.Del("Set-Cookie")
			res.Header.Set("Cache-Control", "no-store")
			if location := res.Header.Get("Location"); location != "" {
				u, err := url.Parse(location)
				if err != nil || (u.IsAbs() && u.Host != backend.url.Host) {
					return errors.New("unexpected editor redirect")
				}
				if strings.HasPrefix(u.Path, "/") {
					u.Scheme, u.Host = "", ""
					u.Path = prefix + strings.TrimPrefix(u.Path, "/")
					res.Header.Set("Location", u.String())
				}
			}
			if res.StatusCode == http.StatusSwitchingProtocols {
				body, ok := res.Body.(io.ReadWriteCloser)
				if !ok {
					return errors.New("invalid editor upgrade")
				}
				stream := &editorStream{ReadWriteCloser: body, gateway: g}
				g.mu.Lock()
				_, valid := g.sessions[sha256.Sum256([]byte(cookie.Value))]
				if valid {
					g.streams[stream] = slug
				}
				g.mu.Unlock()
				if !valid {
					_ = body.Close()
					return errors.New("revoked editor upgrade")
				}
				stream.timerMu.Lock()
				stream.timer = time.AfterFunc(time.Until(grant.expires), func() { _ = stream.Close() })
				stream.timerMu.Unlock()
				res.Body = stream
			} else if path == "" && res.StatusCode == http.StatusOK && strings.HasPrefix(res.Header.Get("Content-Type"), "text/html") {
				body, err := io.ReadAll(io.LimitReader(res.Body, 8<<20+1))
				_ = res.Body.Close()
				if err != nil || len(body) > 8<<20 {
					return errors.New("editor HTML exceeds injection limit")
				}
				script := []byte(`<script defer src="` + prefix + `_aeris/idle.js"></script>`)
				body = bytes.Replace(body, []byte("</head>"), append(script, []byte("</head>")...), 1)
				res.Body = io.NopCloser(bytes.NewReader(body))
				res.ContentLength = int64(len(body))
				res.Header.Set("Content-Length", strconv.Itoa(len(body)))
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "Editor service unavailable", http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, r)
}

func (g *editorGateway) serveIdle(w http.ResponseWriter, r *http.Request, grant editorGrant, path string) {
	if path == "_aeris/idle.js" {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		_, _ = io.WriteString(w, editorIdleClient)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	g.manager.mu.Lock()
	defer g.manager.mu.Unlock()
	if r.Method == http.MethodPost && !g.manager.editorActivityLocked(grant.slug, grant.generation, time.Now()) {
		http.Error(w, "Editor idle deadline expired", http.StatusGone)
		return
	}
	var status ThemeEditorStatus
	g.manager.editorIdleStatusLocked(grant.slug, &status, time.Now())
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		State   string     `json:"state"`
		Timeout int        `json:"idle_timeout_seconds"`
		Warning int        `json:"idle_warning_seconds"`
		Expires *time.Time `json:"idle_expires_at"`
	}{"ready", status.IdleTimeoutSeconds, status.IdleWarningSeconds, status.IdleExpiresAt})
}

const editorIdleClient = `(() => {
  const endpoint = new URL("idle", document.currentScript.src);
  let expires = 0, warningSeconds = 300, lastInput = 0, state = "ready", failure = "", requestSequence = 0;
  const banner = document.createElement("div");
  banner.setAttribute("role", "alert");
  banner.style.cssText = "position:fixed;top:8px;left:50%;transform:translateX(-50%);z-index:2147483647;background:#543900;color:#fff;padding:12px 18px;border:1px solid #ffc65c;border-radius:6px;font:14px sans-serif;display:none;max-width:90vw";
  document.body.appendChild(banner);
  function render() {
    const remaining = Math.ceil((expires - Date.now()) / 1000);
    banner.style.display = failure || state === "stopped" || (expires && remaining <= warningSeconds) ? "block" : "none";
    if (failure) banner.textContent = failure;
    else if (state === "stopped") banner.textContent = "Aeris: The worker confirmed this theme editor is closed. Reopen it from the portal.";
    else if (expires && remaining <= 0) banner.textContent = "Aeris: Idle deadline reached; waiting for worker confirmation. Save your files and check the portal.";
    else banner.textContent = "Aeris: Editor closes in " + Math.ceil(remaining / 60) + " minute(s) without activity. Save your files; type or interact to keep working.";
  }
  async function update(active) {
    const sequence = ++requestSequence;
    try {
      const response = await fetch(endpoint, {method:active ? "POST" : "GET", credentials:"same-origin", cache:"no-store"});
      if (!response.ok) throw new Error("HTTP " + response.status);
      const status = await response.json();
      if (sequence !== requestSequence) return;
      const deadline = status.idle_expires_at === null ? 0 : Date.parse(status.idle_expires_at);
      if (!Number.isFinite(deadline) || !Number.isFinite(status.idle_warning_seconds) || typeof status.state !== "string") {
        throw new Error("Invalid worker status");
      }
      expires = deadline;
      warningSeconds = status.idle_warning_seconds;
      state = status.state;
      failure = "";
    } catch (error) {
      console.error("Aeris editor status check failed", error);
      if (sequence === requestSequence) failure = "Aeris: Cannot check editor idle status (" + error.message + "). Save your files and check the portal; closure is not confirmed.";
    }
    render();
  }
  for (const event of ["keydown", "pointerdown", "wheel", "input"]) {
    document.addEventListener(event, (e) => {
      if (!e.isTrusted || state === "stopped" || Date.now() - lastInput < 10000) return;
      lastInput = Date.now();
      update(true);
    }, {capture:true, passive:true});
  }
  setInterval(render, 1000);
  update(false);
  setInterval(() => update(false), 15000);
})();`

func (g *editorGateway) bootstrap(w http.ResponseWriter, r *http.Request, slug, prefix string, origin *url.URL) {
	if r.Method != http.MethodPost || r.URL.RawQuery != "" {
		http.Error(w, "POST a one-use ticket", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil || len(r.PostForm["ticket"]) != 1 {
		http.Error(w, "Invalid ticket", http.StatusBadRequest)
		return
	}
	key := sha256.Sum256([]byte(r.PostForm.Get("ticket")))
	g.manager.mu.Lock()
	defer g.manager.mu.Unlock()
	rec, err := g.manager.lifecycleRecord(slug)
	_, fenced := g.manager.syncRuns[groupRoot(rec)]
	g.mu.Lock()
	defer g.mu.Unlock()
	grant, ok := g.tickets[key]
	delete(g.tickets, key)
	if err != nil || !ok || grant.slug != slug || !time.Now().Before(grant.expires) ||
		rec.Editor.State != "ready" || rec.Editor.Generation != grant.generation || rec.Status != "ready" ||
		rec.Environment != "development" || rec.Operation != "" || fenced || g.origin(rec).String() != origin.String() {
		http.Error(w, "Ticket expired or editor stopped", http.StatusUnauthorized)
		return
	}
	session, err := randomHex(32)
	if err != nil {
		http.Error(w, "Cannot create session", http.StatusInternalServerError)
		return
	}
	grant.expires = time.Now().Add(time.Hour)
	g.sessions[sha256.Sum256([]byte(session))] = grant
	http.SetCookie(w, &http.Cookie{Name: "aeris_editor", Value: session, Path: prefix, HttpOnly: true,
		Secure: origin.Scheme == "https", SameSite: http.SameSiteLaxMode, MaxAge: 3600, Expires: grant.expires})
	http.Redirect(w, r, prefix+"?folder="+url.QueryEscape(themePath(rec)), http.StatusSeeOther)
}

type editorStream struct {
	io.ReadWriteCloser
	gateway   *editorGateway
	timer     *time.Timer
	timerMu   sync.Mutex
	closeOnce sync.Once
}

func (s *editorStream) Close() error {
	var err error
	s.closeOnce.Do(func() {
		s.gateway.mu.Lock()
		delete(s.gateway.streams, s)
		s.gateway.mu.Unlock()
		s.timerMu.Lock()
		if s.timer != nil {
			s.timer.Stop()
		}
		s.timerMu.Unlock()
		err = s.ReadWriteCloser.Close()
	})
	return err
}

// EditorGatewayURL is intended for operator diagnostics, not authentication.
func (m *Manager) EditorGatewayURL() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.editor == nil {
		return ""
	}
	return m.editor.publicURL.String()
}
