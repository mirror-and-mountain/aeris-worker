package sites

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	ErrInvalid        = errors.New("invalid site request")
	ErrExists         = errors.New("site already exists")
	ErrNotFound       = errors.New("site not found")
	ErrConflict       = errors.New("site operation conflicts with its current state")
	ErrAddressPartial = errors.New("address update may be partially applied; a private database backup was retained")
	slugPattern       = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,40}$`)
	gitHostPattern    = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)+$`)
	gitRefPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
)

type Request struct {
	Slug            string `json:"slug"`
	ThemeSlug       string `json:"theme_slug,omitempty"`
	Environment     string `json:"environment,omitempty"`
	SourceSiteSlug  string `json:"source_site_slug,omitempty"`
	ManagedIngress  bool   `json:"managed_ingress,omitempty"`
	Title           string `json:"title"`
	Port            int    `json:"port"`
	AutoPort        bool   `json:"auto_port,omitempty"`
	PublicURL       string `json:"public_url,omitempty"`
	AdminUser       string `json:"admin_user"`
	AdminEmail      string `json:"admin_email"`
	AdminPassword   string `json:"admin_password"`
	ThemeSource     string `json:"theme_source,omitempty"`
	ThemeRepository string `json:"theme_repository,omitempty"`
	ThemeRef        string `json:"theme_ref,omitempty"`
}

type Site struct {
	Slug           string `json:"slug"`
	ThemeSlug      string `json:"theme_slug,omitempty"`
	Environment    string `json:"environment,omitempty"`
	SourceSiteSlug string `json:"source_site_slug,omitempty"`
	Title          string `json:"title"`
	Port           int    `json:"port"`
	URL            string `json:"url"`
	Status         string `json:"status"`
	Error          string `json:"error,omitempty"`
}

type record struct {
	Site
	Project                string       `json:"project"`
	DBPassword             string       `json:"db_password"`
	RootPassword           string       `json:"root_password"`
	SSH                    sshRecord    `json:"ssh,omitempty"`
	Editor                 editorRecord `json:"theme_editor,omitempty"`
	ManagedIngress         bool         `json:"managed_ingress,omitempty"`
	ManagedIngressHostname string       `json:"managed_ingress_hostname,omitempty"`
	SyncNetwork            string       `json:"sync_network,omitempty"`
	SyncAlias              string       `json:"sync_alias,omitempty"`
	SyncConfigured         bool         `json:"sync_configured,omitempty"`
	PreviousURL            string       `json:"previous_url,omitempty"`
	Operation              string       `json:"operation,omitempty"`
}

type Runner interface {
	Run(context.Context, string, []string, []string, io.Writer) error
}

type commandRunner struct{}

func (commandRunner) Run(ctx context.Context, engine string, args, env []string, output io.Writer) error {
	cmd := exec.CommandContext(ctx, engine, args...)
	cmd.Env = env
	cmd.Stdout = output
	cmd.Stderr = output
	return cmd.Run()
}

func (commandRunner) RunInput(ctx context.Context, engine string, args, env []string, input io.Reader, output io.Writer) error {
	cmd := exec.CommandContext(ctx, engine, args...)
	cmd.Env = env
	cmd.Stdin = input
	cmd.Stdout = output
	cmd.Stderr = output
	return cmd.Run()
}

func (commandRunner) RunSplit(ctx context.Context, engine string, args, env []string, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, engine, args...)
	cmd.Env = env
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

type Manager struct {
	root               string
	templates          string
	engine             string
	siteUID            string
	siteGID            string
	ctx                context.Context
	runner             Runner
	lock               *os.File
	mu                 sync.Mutex
	jobs               sync.WaitGroup
	checkReady         func(context.Context, record) error
	gitHosts           map[string]bool
	publicURLs         bool
	sshBind            string
	syncRuns           map[string]*portalSyncRun
	editor             *editorGateway
	editorBackends     map[string]editorBackend
	editorPreparations map[string]*editorPreparation
	editorIdle         map[string]*editorIdleState
	editorIdleCancel   context.CancelFunc
	editorIdleDone     chan struct{}
	sshPublicHost      string
	checkEditorSSH     func(context.Context, record) error
}

func NewManager(ctx context.Context, root, templates, engine string) (*Manager, error) {
	return newManager(ctx, root, templates, engine, commandRunner{})
}

func newManager(ctx context.Context, root, templates, engine string, runner Runner) (*Manager, error) {
	return newManagerWithWorkerLock(ctx, root, templates, engine, runner, nil)
}

// NewManagerWithWorkerDataLock transfers an acquired maintenance lock to the
// manager so it remains held throughout managed site operations.
func NewManagerWithWorkerDataLock(ctx context.Context, root, templates, engine string, lock *WorkerDataLock) (*Manager, error) {
	if lock == nil || lock.file == nil {
		return nil, errors.New("a live worker data lock is required")
	}
	absoluteRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve data directory: %w", err)
	}
	if lock.root != absoluteRoot {
		return nil, errors.New("worker data lock belongs to a different directory")
	}
	file := lock.file
	lock.file = nil
	manager, err := newManagerWithWorkerLock(ctx, root, templates, engine, commandRunner{}, file)
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return manager, nil
}

func newManagerWithWorkerLock(ctx context.Context, root, templates, engine string, runner Runner, heldLock *os.File) (*Manager, error) {
	if root == "" || templates == "" || (engine != "podman" && engine != "docker") {
		return nil, errors.New("set AERIS_DATA_DIR, AERIS_COMPOSE_DIR and a supported AERIS_CONTAINER_ENGINE (podman or docker)")
	}
	publicURLs := false
	if value := os.Getenv("AERIS_EXPERIMENTAL_PUBLIC_SITE_URLS"); value != "" {
		var err error
		publicURLs, err = strconv.ParseBool(value)
		if err != nil {
			return nil, errors.New("AERIS_EXPERIMENTAL_PUBLIC_SITE_URLS must be true or false")
		}
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve data directory: %w", err)
	}
	templates, err = filepath.Abs(templates)
	if err != nil {
		return nil, fmt.Errorf("resolve Compose directory: %w", err)
	}
	for _, name := range []string{"compose.yaml", "compose.setup.yaml", "compose.dev.yaml", "Dockerfile", "setup.sh", "deny-git.conf"} {
		if _, err := os.Stat(filepath.Join(templates, name)); err != nil {
			return nil, fmt.Errorf("access Compose template %s: %w", name, err)
		}
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}
	info, err := os.Stat(root)
	if err != nil {
		return nil, fmt.Errorf("inspect data directory: %w", err)
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("data directory must be private (no group or other permissions)")
	}
	lock := heldLock
	if lock == nil {
		lock, err = os.OpenFile(filepath.Join(root, ".worker.lock"), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return nil, fmt.Errorf("open worker lock: %w", err)
		}
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			lock.Close()
			return nil, fmt.Errorf("data directory is already in use: %w", err)
		}
	}
	uid, err := siteID("AERIS_SITE_UID")
	if err != nil {
		lock.Close()
		return nil, err
	}
	gid, err := siteID("AERIS_SITE_GID")
	if err != nil {
		lock.Close()
		return nil, err
	}
	gitHosts, err := allowedGitHosts(os.Getenv("AERIS_GIT_ALLOWED_HOSTS"))
	if err != nil {
		lock.Close()
		return nil, err
	}
	bind := os.Getenv("AERIS_SSH_BIND_ADDRESS")
	if bind == "" {
		bind = "127.0.0.1"
	}
	if net.ParseIP(bind) == nil {
		lock.Close()
		return nil, errors.New("AERIS_SSH_BIND_ADDRESS must be a literal IP address")
	}
	m := &Manager{root: root, templates: templates, engine: engine, siteUID: uid, siteGID: gid, ctx: ctx, runner: runner, lock: lock, gitHosts: gitHosts, publicURLs: publicURLs, sshBind: bind, syncRuns: make(map[string]*portalSyncRun)}
	m.editorBackends = make(map[string]editorBackend)
	m.editorPreparations = make(map[string]*editorPreparation)
	m.editorIdle = make(map[string]*editorIdleState)
	m.checkEditorSSH = m.waitForEditorSSH
	m.sshPublicHost = os.Getenv("AERIS_SSH_PUBLIC_HOST")
	if m.sshPublicHost == "" {
		m.sshPublicHost = "localhost"
	}
	if !validEditorSSHHost(m.sshPublicHost) {
		m.Close()
		return nil, errors.New("AERIS_SSH_PUBLIC_HOST must be a hostname or IP address")
	}
	switch os.Getenv("AERIS_SITE_HEALTH_MODE") {
	case "", "local":
		m.checkReady = func(ctx context.Context, rec record) error { return waitForSite(ctx, rec.Port) }
	case "container":
		m.checkReady = m.waitForContainerSite
	default:
		m.Close()
		return nil, errors.New("AERIS_SITE_HEALTH_MODE must be local or container")
	}
	if err := m.interruptPending(); err != nil {
		m.Close()
		return nil, err
	}
	if err := m.recoverBackups(); err != nil {
		m.Close()
		return nil, err
	}
	if err := m.recoverRestores(); err != nil {
		m.Close()
		return nil, err
	}
	if err := m.recoverPortalSyncs(); err != nil {
		m.Close()
		return nil, err
	}
	if err := m.recoverEditors(); err != nil {
		m.Close()
		return nil, err
	}
	m.startEditorIdleMonitor()
	return m, nil
}

func siteID(name string) (string, error) {
	value := os.Getenv(name)
	if value == "" {
		return "33", nil
	}
	id, err := strconv.ParseUint(value, 10, 31)
	if err != nil || id == 0 {
		return "", fmt.Errorf("%s must be a positive numeric ID", name)
	}
	return strconv.FormatUint(id, 10), nil
}

func (m *Manager) Close() error {
	if m.editorIdleCancel != nil {
		m.editorIdleCancel()
		<-m.editorIdleDone
	}
	m.mu.Lock()
	gateway := m.editor
	for _, preparation := range m.editorPreparations {
		preparation.cancel()
	}
	for _, run := range m.syncRuns {
		if run.cancel != nil {
			run.cancel()
		}
	}
	m.mu.Unlock()
	if gateway != nil {
		gateway.close()
	}
	m.jobs.Wait()
	if err := syscall.Flock(int(m.lock.Fd()), syscall.LOCK_UN); err != nil {
		_ = m.lock.Close()
		return fmt.Errorf("unlock data directory: %w", err)
	}
	return m.lock.Close()
}

func allowedGitHosts(config string) (map[string]bool, error) {
	if config == "" {
		config = "github.com,gitlab.com"
	}
	hosts := make(map[string]bool)
	for _, item := range strings.Split(config, ",") {
		host := strings.ToLower(strings.TrimSpace(item))
		if !gitHostPattern.MatchString(host) || net.ParseIP(host) != nil {
			return nil, errors.New("AERIS_GIT_ALLOWED_HOSTS must contain comma-separated DNS hostnames")
		}
		hosts[host] = true
	}
	return hosts, nil
}

func validate(req Request, gitHosts map[string]bool) error {
	if !slugPattern.MatchString(req.Slug) {
		return fmt.Errorf("%w: slug must start with a lowercase letter or digit and contain at most 41 lowercase letters, digits, hyphens or underscores", ErrInvalid)
	}
	if req.ThemeSlug != "" && !slugPattern.MatchString(req.ThemeSlug) {
		return fmt.Errorf("%w: invalid theme slug", ErrInvalid)
	}
	if req.Environment != "" && req.Environment != "development" && req.Environment != "staging" && req.Environment != "production" {
		return fmt.Errorf("%w: environment must be development, staging or production", ErrInvalid)
	}
	if strings.TrimSpace(req.Title) == "" || len(req.Title) > 160 || strings.ContainsAny(req.Title, "\r\n") {
		return fmt.Errorf("%w: title is required and must be at most 160 characters on one line", ErrInvalid)
	}
	if (req.AutoPort && req.Port != 0) || (!req.AutoPort && (req.Port < 1024 || req.Port > 65535)) {
		return fmt.Errorf("%w: specify either automatic port selection or a port between 1024 and 65535", ErrInvalid)
	}
	if strings.TrimSpace(req.AdminUser) == "" || len(req.AdminUser) > 60 || strings.ContainsAny(req.AdminUser, "\r\n") {
		return fmt.Errorf("%w: administrator username is required", ErrInvalid)
	}
	address, err := mail.ParseAddress(req.AdminEmail)
	if err != nil || address.Address != req.AdminEmail || len(req.AdminEmail) > 254 {
		return fmt.Errorf("%w: administrator email is invalid", ErrInvalid)
	}
	if len(req.AdminPassword) < 12 || len(req.AdminPassword) > 256 || strings.ContainsAny(req.AdminPassword, "\r\n") {
		return fmt.Errorf("%w: administrator password must contain 12–256 bytes and no newlines", ErrInvalid)
	}
	switch req.ThemeSource {
	case "", "composer":
		if req.ThemeRepository != "" || req.ThemeRef != "" || req.SourceSiteSlug != "" {
			return fmt.Errorf("%w: repository and ref require a Git theme source", ErrInvalid)
		}
	case "git":
		if req.SourceSiteSlug != "" {
			return fmt.Errorf("%w: source site requires site theme source", ErrInvalid)
		}
		repository, err := url.Parse(req.ThemeRepository)
		if err != nil || len(req.ThemeRepository) > 2048 || repository.Scheme != "https" ||
			repository.User != nil || repository.Port() != "" || repository.RawQuery != "" ||
			repository.Fragment != "" || repository.Path == "" || repository.Path == "/" ||
			strings.ContainsAny(req.ThemeRepository, "@%?#\\\r\n\t ") ||
			!gitHosts[strings.ToLower(repository.Hostname())] {
			return fmt.Errorf("%w: use a credential-free HTTPS repository on an allowed Git host", ErrInvalid)
		}
		if req.ThemeRef != "" && (!gitRefPattern.MatchString(req.ThemeRef) || strings.Contains(req.ThemeRef, "..") || strings.Contains(req.ThemeRef, "//")) {
			return fmt.Errorf("%w: invalid Git branch or tag", ErrInvalid)
		}
	case "site":
		if !slugPattern.MatchString(req.SourceSiteSlug) || req.SourceSiteSlug == req.Slug || req.ThemeRepository != "" || req.ThemeRef != "" {
			return fmt.Errorf("%w: site theme source requires another source site slug", ErrInvalid)
		}
	default:
		return fmt.Errorf("%w: theme source must be composer, git or site", ErrInvalid)
	}
	return nil
}

func randomHex(bytes int) (string, error) {
	value := make([]byte, bytes)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return hex.EncodeToString(value), nil
}

func (m *Manager) Create(req Request) (Site, error) {
	if err := validate(req, m.gitHosts); err != nil {
		return Site{}, err
	}
	if req.Environment == "" {
		req.Environment = "development"
	}
	if req.ManagedIngress && req.PublicURL == "" {
		return Site{}, fmt.Errorf("%w: managed ingress requires a public URL", ErrInvalid)
	}
	if req.PublicURL != "" {
		if !m.publicURLs {
			return Site{}, fmt.Errorf("%w: public site URLs are not enabled on this worker", ErrInvalid)
		}
		if !validPublicURL(req.PublicURL) {
			return Site{}, fmt.Errorf("%w: public URL must be an HTTPS origin with a lowercase ASCII DNS hostname and no port or path", ErrInvalid)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if req.ThemeSource == "site" {
		source, err := m.lifecycleRecord(req.SourceSiteSlug)
		if err != nil {
			return Site{}, err
		}
		if err := m.syncConflictLocked(source); err != nil {
			return Site{}, err
		}
		sourceEnvironment := source.Environment
		if sourceEnvironment == "" {
			sourceEnvironment = "development"
		}
		if source.Status != "ready" || source.SourceSiteSlug != "" || !validEnvironment(sourceEnvironment) || req.Environment == sourceEnvironment {
			return Site{}, fmt.Errorf("%w: source must be a ready root and destination must use a different environment", ErrConflict)
		}
		theme := source.ThemeSlug
		if theme == "" {
			theme = source.Slug
		}
		if req.ThemeSlug != "" && req.ThemeSlug != theme {
			return Site{}, fmt.Errorf("%w: theme slug must match the source", ErrInvalid)
		}
		req.ThemeSlug = theme
	}
	if req.ThemeSlug == "" {
		req.ThemeSlug = req.Slug
	}
	existing, err := m.listLocked()
	if err != nil {
		return Site{}, err
	}
	if req.ThemeSource == "site" {
		for _, site := range existing {
			if site.SourceSiteSlug == req.SourceSiteSlug && site.Environment == req.Environment {
				return Site{}, fmt.Errorf("%w: environment already exists", ErrExists)
			}
		}
		source, err := m.lifecycleRecord(req.SourceSiteSlug)
		if err != nil {
			return Site{}, err
		}
		sourceEnvironment := source.Environment
		if sourceEnvironment == "" {
			sourceEnvironment = "development"
		}
		if req.Environment == sourceEnvironment {
			return Site{}, fmt.Errorf("%w: child environment must differ from its root", ErrInvalid)
		}
	}
	reserved, err := m.reservedPorts(existing)
	if err != nil {
		return Site{}, err
	}
	if req.AutoPort {
		req.Port, err = choosePort(reserved)
		if err != nil {
			return Site{}, err
		}
	} else {
		for _, site := range reserved {
			if site.Port == req.Port {
				return Site{}, fmt.Errorf("%w: port is already assigned to %s", ErrExists, site.Slug)
			}
		}
		listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(req.Port)))
		if err != nil {
			return Site{}, fmt.Errorf("%w: port %d is unavailable", ErrInvalid, req.Port)
		}
		if err := listener.Close(); err != nil {
			return Site{}, fmt.Errorf("release port check: %w", err)
		}
	}
	suffix, err := randomHex(6)
	if err != nil {
		return Site{}, fmt.Errorf("generate project identifier: %w", err)
	}
	dbPassword, err := randomHex(24)
	if err != nil {
		return Site{}, fmt.Errorf("generate database password: %w", err)
	}
	rootPassword, err := randomHex(24)
	if err != nil {
		return Site{}, fmt.Errorf("generate database root password: %w", err)
	}
	dir := filepath.Join(m.root, req.Slug)
	if err := os.Mkdir(dir, 0700); err != nil {
		if errors.Is(err, os.ErrExist) {
			return Site{}, fmt.Errorf("%w: %s", ErrExists, req.Slug)
		}
		return Site{}, fmt.Errorf("reserve site directory: %w", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "files"), 0700); err != nil {
		return Site{}, fmt.Errorf("create site files directory: %w", err)
	}
	siteURL := fmt.Sprintf("http://localhost:%d", req.Port)
	if req.PublicURL != "" {
		siteURL = req.PublicURL
	}
	rec := record{
		Site:    Site{Slug: req.Slug, ThemeSlug: req.ThemeSlug, Environment: req.Environment, SourceSiteSlug: req.SourceSiteSlug, Title: req.Title, Port: req.Port, URL: siteURL, Status: "provisioning"},
		Project: "aeris-" + req.Slug + "-" + suffix, DBPassword: dbPassword, RootPassword: rootPassword, ManagedIngress: req.ManagedIngress,
	}
	if req.ManagedIngress {
		rec.ManagedIngressHostname = strings.TrimPrefix(req.PublicURL, "https://")
	}
	if err := m.writeRecord(rec); err != nil {
		return Site{}, err
	}
	if req.ThemeSource == "site" {
		if err := m.copyTheme(req.SourceSiteSlug, req.ThemeSlug, filepath.Join(dir, "seed-theme")); err != nil {
			rec.Status = "failed"
			rec.Error = "Theme copy failed; inspect the site before recovery."
			return Site{}, errors.Join(fmt.Errorf("copy source theme: %w", err), m.writeRecord(rec))
		}
	}
	m.jobs.Add(1)
	go func() {
		defer m.jobs.Done()
		m.provision(rec, req)
	}()
	return rec.Site, nil
}

func choosePort(existing []Site) (int, error) {
	used := make(map[int]bool, len(existing))
	for _, site := range existing {
		used[site.Port] = true
	}
	for attempt := 0; attempt < 100; attempt++ {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return 0, fmt.Errorf("allocate a local site port: %w", err)
		}
		port := listener.Addr().(*net.TCPAddr).Port
		if err := listener.Close(); err != nil {
			return 0, fmt.Errorf("release port check: %w", err)
		}
		if port >= 1024 && !used[port] {
			return port, nil
		}
	}
	return 0, errors.New("could not select an unassigned local site port")
}

func validPublicURL(value string) bool {
	if !strings.HasPrefix(value, "https://") {
		return false
	}
	host := strings.TrimPrefix(value, "https://")
	if len(host) > 253 || !gitHostPattern.MatchString(host) || net.ParseIP(host) != nil {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) > 63 {
			return false
		}
	}
	return true
}

func (m *Manager) Get(slug string) (Site, error) {
	if !slugPattern.MatchString(slug) {
		return Site{}, ErrNotFound
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.readRecord(slug)
	if err != nil {
		return Site{}, err
	}
	return m.observeRuntimeLocked(rec)
}

func (m *Manager) List() ([]Site, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sites, err := m.listLocked()
	if err != nil {
		return nil, err
	}
	for i, site := range sites {
		rec, err := m.readRecord(site.Slug)
		if err != nil {
			return nil, err
		}
		sites[i], err = m.observeRuntimeLocked(rec)
		if err != nil {
			return nil, err
		}
	}
	return sites, nil
}

func (m *Manager) UpdateBusy() (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.syncRuns) != 0 {
		return true, nil
	}
	sites, err := m.listLocked()
	if err != nil {
		return false, err
	}
	for _, site := range sites {
		rec, err := m.readRecord(site.Slug)
		if err != nil {
			return false, err
		}
		if editorOpen(rec) {
			return true, nil
		}
		switch site.Status {
		case "provisioning", "operating", "purging":
			return true, nil
		}
	}
	return false, nil
}

func (m *Manager) listLocked() ([]Site, error) {
	entries, err := os.ReadDir(m.root)
	if err != nil {
		return nil, fmt.Errorf("list site directories: %w", err)
	}
	sites := make([]Site, 0)
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == ".environment-sync" || entry.Name() == ".restores" {
			continue
		}
		rec, err := m.readRecord(entry.Name())
		if err != nil {
			return nil, fmt.Errorf("read site %s: %w", entry.Name(), err)
		}
		sites = append(sites, rec.Site)
	}
	return sites, nil
}

func (m *Manager) readRecord(slug string) (record, error) {
	var rec record
	data, err := os.ReadFile(filepath.Join(m.root, slug, "site.json"))
	if errors.Is(err, os.ErrNotExist) {
		return rec, ErrNotFound
	}
	if err != nil {
		return rec, fmt.Errorf("read site metadata: %w", err)
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		return rec, fmt.Errorf("decode site metadata: %w", err)
	}
	if rec.Slug != slug || rec.Project == "" {
		return rec, errors.New("invalid site metadata")
	}
	return rec, nil
}

func (m *Manager) writeRecord(rec record) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encode site metadata: %w", err)
	}
	dir := filepath.Join(m.root, rec.Slug)
	file, err := os.CreateTemp(dir, ".site-*")
	if err != nil {
		return fmt.Errorf("create site metadata: %w", err)
	}
	defer os.Remove(file.Name())
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return fmt.Errorf("write site metadata: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close site metadata: %w", err)
	}
	if err := os.Rename(file.Name(), filepath.Join(dir, "site.json")); err != nil {
		return fmt.Errorf("save site metadata: %w", err)
	}
	return nil
}

func (m *Manager) interruptPending() error {
	sites, err := m.listLocked()
	if err != nil {
		return err
	}
	for _, site := range sites {
		rec, err := m.readRecord(site.Slug)
		if err != nil {
			return err
		}
		if rec.SSH.State == "updating" || rec.SSH.State == "disabling" || (site.Status == "operating" && rec.SSH.State == "enabled") {
			if err := m.runSSH(rec, []string{"rm", "-s", "-f", "ssh"}, io.Discard); err != nil {
				return fmt.Errorf("stop uncertain SSH sidecar for %s: %w", site.Slug, err)
			}
			rec.SSH.State = "disabling"
			if err := m.writeRecord(rec); err != nil {
				return err
			}
		}
		if site.Status != "provisioning" && site.Status != "operating" && site.Status != "purging" {
			continue
		}
		if site.Status == "purging" {
			rec.Status = "purge_failed"
			rec.Error = "Worker stopped during deletion; retry deletion or inspect the site data."
		} else if site.Status == "operating" {
			rec.Status = "failed"
			if rec.Operation == "address" {
				rec.Error = ErrAddressPartial.Error()
			} else {
				rec.Error = "Worker stopped during a lifecycle operation; inspect the site and lifecycle log."
			}
		} else {
			rec.Status = "failed"
			rec.Error = "Worker stopped during provisioning; inspect the site before recovery."
		}
		if err := m.writeRecord(rec); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) provision(rec record, req Request) {
	logPath := filepath.Join(m.root, rec.Slug, "provision.log")
	output, err := os.OpenFile(logPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		env := m.environment(rec, req)
		base := []string{"compose", "-p", rec.Project, "-f", filepath.Join(m.templates, "compose.yaml")}
		setup := append(append([]string{}, base...), "-f", filepath.Join(m.templates, "compose.setup.yaml"))
		if req.ThemeSource == "site" {
			setup = append(setup, "-f", filepath.Join(m.templates, "compose.seed.yaml"))
		}
		setup = append(setup, "--profile", "setup", "run", "--rm", "--build", "setup")
		err = m.runner.Run(m.ctx, m.engine, setup, env, output)
		if err == nil {
			up := append(append([]string{}, base...), "-f", filepath.Join(m.templates, "compose.dev.yaml"), "up", "-d", "--build")
			err = m.runner.Run(m.ctx, m.engine, up, m.environment(rec, Request{}), output)
		}
		if err == nil {
			err = m.checkReady(m.ctx, rec)
			if err != nil {
				fmt.Fprintf(output, "Site readiness check failed: %v\n", err)
			}
		}
		if closeErr := output.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		rec.Status = "failed"
		rec.Error = "Provisioning failed; inspect the worker's site log before recovery."
		slog.Error("site provisioning failed", "site", rec.Slug, "error", err, "log", logPath)
	} else {
		rec.Status = "ready"
	}
	if err := m.writeRecord(rec); err != nil {
		slog.Error("failed to persist site status", "site", rec.Slug, "error", err)
	}
}

func waitForSite(ctx context.Context, port int) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	client := &http.Client{
		Timeout:       3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/", port)
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		req.Host = net.JoinHostPort("localhost", strconv.Itoa(port))
		response, err := client.Do(req)
		if err == nil {
			response.Body.Close()
			if response.StatusCode >= 200 && response.StatusCode < 400 {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("site did not become ready: %w", ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// waitForContainerSite probes the WordPress container when the worker cannot reach host loopback.
func (m *Manager) waitForContainerSite(ctx context.Context, rec record) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	code := `$s=@fsockopen("127.0.0.1",8080,$n,$e,2); if (!$s) exit(1); stream_set_timeout($s,2); fwrite($s,"GET / HTTP/1.0\r\nHost: localhost:` + strconv.Itoa(rec.Port) + `\r\n\r\n"); $status=fgets($s); fclose($s); exit(is_string($status) && preg_match("/^HTTP\/\S+ [23][0-9]{2}/",$status) ? 0 : 1);`
	args := []string{"compose", "-p", rec.Project, "-f", filepath.Join(m.templates, "compose.yaml"), "exec", "-T", "wordpress", "php", "-r", code}
	for {
		if err := m.runner.Run(ctx, m.engine, args, m.environment(rec, Request{}), io.Discard); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("site did not become ready inside its container: %w", ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

func (m *Manager) environment(rec record, req Request) []string {
	source := req.ThemeSource
	if source == "" {
		source = "composer"
	}
	themeSlug := rec.ThemeSlug
	if themeSlug == "" {
		themeSlug = rec.Slug
	}
	environment := rec.Environment
	if environment == "" {
		environment = "development"
	}
	aerisEnvironment := environment
	switch environment {
	case "development":
		aerisEnvironment = "dev"
	case "staging":
		aerisEnvironment = "stage"
	}
	values := map[string]string{
		"COMPOSE_DISABLE_ENV_FILE": "1",
		"AERIS_MANAGED":            "true",
		"AERIS_ENVIRONMENT_TYPE":   aerisEnvironment,
		"SITE_FILES_PATH":          filepath.Join(m.root, rec.Slug, "files"),
		"HTTP_PORT":                strconv.Itoa(rec.Port), "SITE_UID": m.siteUID, "SITE_GID": m.siteGID,
		"MARIADB_DATABASE": "wordpress", "MARIADB_USER": "wordpress",
		"MARIADB_PASSWORD": rec.DBPassword, "MARIADB_ROOT_PASSWORD": rec.RootPassword,
		"SITE_URL": rec.URL, "SITE_TITLE": rec.Title, "SITE_THEME_SLUG": themeSlug, "SITE_ENVIRONMENT": environment,
		"SITE_THEME_SOURCE": source, "SITE_THEME_REPOSITORY": req.ThemeRepository, "SITE_THEME_REF": req.ThemeRef,
		"SITE_THEME_SEED_PATH": filepath.Join(m.root, rec.Slug, "seed-theme"),
		"SYNC_NETWORK_NAME":    rec.SyncNetwork, "SYNC_ALIAS": rec.SyncAlias,
		"SITE_ADMIN_USER": req.AdminUser, "SITE_ADMIN_EMAIL": req.AdminEmail, "SITE_ADMIN_PASSWORD": req.AdminPassword,
	}
	env := make([]string, 0, len(os.Environ())+len(values))
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if _, replaced := values[key]; !replaced && key != "AERIS_API_TOKEN" && key != "AERIS_ADMIN_PASSWORD" {
			env = append(env, entry)
		}
	}
	for key, value := range values {
		env = append(env, key+"="+value)
	}
	return env
}
