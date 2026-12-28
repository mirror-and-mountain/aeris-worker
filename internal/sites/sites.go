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
	"net/netip"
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

	"github.com/mirror-and-mountain/aeris-worker/internal/apps"
	"github.com/mirror-and-mountain/aeris-worker/internal/networkguard"
	"github.com/mirror-and-mountain/aeris-worker/internal/runtimerelease"
	"github.com/mirror-and-mountain/aeris-worker/internal/stack"
)

var (
	ErrInvalid               = errors.New("invalid site request")
	ErrExists                = errors.New("site already exists")
	ErrNotFound              = errors.New("site not found")
	ErrConflict              = errors.New("site operation conflicts with its current state")
	ErrInsufficientResources = fmt.Errorf("%w: insufficient resources", ErrConflict)
	ErrEnvironmentLimit      = fmt.Errorf("%w: maximum number of environments reached", ErrConflict)
	ErrAddressPartial        = errors.New("address update may be partially applied; a private database backup was retained")
	slugPattern              = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,40}$`)
	gitHostPattern           = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)+$`)
	gitRefPattern            = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
)

type Request struct {
	Slug             string              `json:"slug"`
	Application      string              `json:"application"`
	ThemeSlug        string              `json:"theme_slug,omitempty"`
	Environment      string              `json:"environment,omitempty"`
	SizeID           string              `json:"size_id,omitempty"`
	SourceSiteSlug   string              `json:"source_site_slug,omitempty"`
	ManagedIngress   bool                `json:"managed_ingress,omitempty"`
	Title            string              `json:"title"`
	Port             int                 `json:"port"`
	AutoPort         bool                `json:"auto_port,omitempty"`
	PublicURL        string              `json:"public_url,omitempty"`
	AdminUser        string              `json:"admin_user"`
	AdminEmail       string              `json:"admin_email"`
	AdminPassword    string              `json:"admin_password"`
	Source           string              `json:"source,omitempty"`
	ThemeSeed        *ThemeSeedRequest   `json:"theme_seed,omitempty"`
	SourceRepository string              `json:"source_repository,omitempty"`
	SourceRef        string              `json:"source_ref,omitempty"`
	Resources        *ResourceAllocation `json:"resources,omitempty"`
	ResourceHoldID   string              `json:"resource_hold_id,omitempty"`
}

type Site struct {
	Slug              string             `json:"slug"`
	Application       string             `json:"application"`
	ThemeSlug         string             `json:"theme_slug,omitempty"`
	Environment       string             `json:"environment,omitempty"`
	SizeID            string             `json:"size_id,omitempty"`
	SourceSiteSlug    string             `json:"source_site_slug,omitempty"`
	Title             string             `json:"title"`
	Port              int                `json:"port"`
	URL               string             `json:"url"`
	Status            string             `json:"status"`
	Error             string             `json:"error,omitempty"`
	Resources         ResourceAllocation `json:"resources"`
	ReservedResources *ReservationCredit `json:"reserved_resources,omitempty"`
	ResourceOverhead  *ServiceLimit      `json:"resource_overhead,omitempty"`
	Uptime            *UptimeStatus      `json:"uptime,omitempty"`
	IsDemo            bool               `json:"is_demo,omitempty"`
	DemoExpiresAt     *time.Time         `json:"demo_expires_at,omitempty"`
	DemoProvisionBy   *time.Time         `json:"demo_provision_by,omitempty"`
	RuntimeVersion    string             `json:"runtime_version,omitempty"`
	RuntimeReference  string             `json:"runtime_reference,omitempty"`
	MariaDBSeries     string             `json:"mariadb_series,omitempty"`
	Analytics         *Analytics         `json:"analytics,omitempty"`
}

type record struct {
	Site
	ResourceHoldID         string               `json:"resource_hold_id,omitempty"`
	Project                string               `json:"project"`
	DBPassword             string               `json:"db_password"`
	RootPassword           string               `json:"root_password"`
	SSH                    sshRecord            `json:"ssh,omitempty"`
	DevelopmentSSH         developmentSSHRecord `json:"development_ssh,omitempty"`
	EditorOrigin           string               `json:"editor_origin,omitempty"`
	Editor                 editorRecord         `json:"theme_editor,omitempty"`
	ManagedIngress         bool                 `json:"managed_ingress,omitempty"`
	ManagedIngressHostname string               `json:"managed_ingress_hostname,omitempty"`
	SyncNetwork            string               `json:"sync_network,omitempty"`
	SyncAlias              string               `json:"sync_alias,omitempty"`
	SyncConfigured         bool                 `json:"sync_configured,omitempty"`
	PreviousURL            string               `json:"previous_url,omitempty"`
	Operation              string               `json:"operation,omitempty"`
	QuotaProjectID         uint32               `json:"quota_project_id,omitempty"`
	QuotaState             string               `json:"quota_state,omitempty"`
	ConfirmedStopped       bool                 `json:"confirmed_stopped,omitempty"`
	Demo                   *demoRecord          `json:"demo,omitempty"`
	Runtime                *runtimeBinding      `json:"runtime_release,omitempty"`
	Identity               *siteIdentity        `json:"site_identity,omitempty"`
	DatabaseDirectory      string               `json:"database_directory,omitempty"`
	NetworkBridge          string               `json:"network_bridge,omitempty"`
	DNSProxyEnabled        bool                 `json:"dns_proxy_enabled,omitempty"`
	RetainedDatabases      []string             `json:"retained_databases,omitempty"`
	RuntimeUpgradeID       string               `json:"runtime_upgrade_id,omitempty"`
}

type Runner interface {
	Run(context.Context, string, []string, []string, io.Writer) error
}

type commandRunner struct{}

func ensureNetworkPolicy(ctx context.Context, engine string, args, environment []string) error {
	if engine != "docker" || len(args) == 0 || args[0] != "compose" {
		return nil
	}
	values := make(map[string]string, len(environment))
	for _, entry := range environment {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			values[key] = value
		}
	}
	if values["AERIS_NETWORKGUARD_ENABLED"] != "true" {
		return nil
	}
	uplinks := splitNetworkValues(values["AERIS_NETWORKGUARD_UPLINKS"])
	if len(uplinks) == 0 {
		return errors.New("managed Docker operation refused: network uplinks are not configured")
	}
	var protected []netip.Prefix
	for _, value := range splitNetworkValues(values["AERIS_NETWORKGUARD_PROTECTED_SUBNETS"]) {
		prefix, err := netip.ParsePrefix(value)
		if err != nil || prefix != prefix.Masked() {
			return fmt.Errorf("managed Docker operation refused: invalid protected subnet %q", value)
		}
		protected = append(protected, prefix)
	}
	dataDir := values["AERIS_DATA_DIR"]
	if dataDir == "" {
		return errors.New("managed Docker operation refused: worker data directory is not configured")
	}
	bridges, err := networkguard.ManagedBridges(dataDir)
	if err != nil {
		return fmt.Errorf("managed Docker operation refused: read environment network reservations: %w", err)
	}
	if err := networkguard.Apply(ctx, networkguard.Config{Bridges: bridges, Uplinks: uplinks, ProtectedSubnets: protected}); err != nil {
		return fmt.Errorf("managed Docker operation refused because the host network policy could not be verified: %w", err)
	}
	return nil
}

func splitNetworkValues(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	values := strings.Split(value, ",")
	for i := range values {
		values[i] = strings.TrimSpace(values[i])
	}
	return values
}

func operationCommand(ctx context.Context, engine string, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, engine, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

func (commandRunner) Run(ctx context.Context, engine string, args, env []string, output io.Writer) error {
	args, env, err := prepareManagedCompose(ctx, engine, args, env)
	if err != nil {
		return err
	}
	cmd := operationCommand(ctx, engine, args)
	cmd.Env = env
	cmd.Stdout = output
	cmd.Stderr = output
	return cmd.Run()
}

func (commandRunner) RunInput(ctx context.Context, engine string, args, env []string, input io.Reader, output io.Writer) error {
	args, env, err := prepareManagedCompose(ctx, engine, args, env)
	if err != nil {
		return err
	}
	cmd := operationCommand(ctx, engine, args)
	cmd.Env = env
	cmd.Stdin = input
	cmd.Stdout = output
	cmd.Stderr = output
	return cmd.Run()
}

func (commandRunner) RunInputSplit(ctx context.Context, engine string, args, env []string, input io.Reader, stdout, stderr io.Writer) error {
	args, env, err := prepareManagedCompose(ctx, engine, args, env)
	if err != nil {
		return err
	}
	cmd := operationCommand(ctx, engine, args)
	cmd.Env = env
	cmd.Stdin = input
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

func (commandRunner) RunSplit(ctx context.Context, engine string, args, env []string, stdout, stderr io.Writer) error {
	args, env, err := prepareManagedCompose(ctx, engine, args, env)
	if err != nil {
		return err
	}
	cmd := operationCommand(ctx, engine, args)
	cmd.Env = env
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

type Manager struct {
	root                  string
	templates             string
	engine                string
	siteUID               string
	siteGID               string
	ctx                   context.Context
	runner                Runner
	lock                  *os.File
	mu                    sync.Mutex
	emergency             *emergencyRegistry
	jobs                  sync.WaitGroup
	checkReady            func(context.Context, record) error
	probeUptime           func(context.Context, record) error
	uptimeCancel          context.CancelFunc
	uptimeDone            chan struct{}
	demoCancel            context.CancelFunc
	demoDone              chan struct{}
	gitHosts              map[string]bool
	dnsEnabled            bool
	sshBind               string
	sshPolicy             SSHPolicy
	sshFirewallActive     bool
	applySSHIngress       func(context.Context, networkguard.SSHIngress) error
	syncRuns              map[string]*portalSyncRun
	restoreUploads        map[string]int
	editor                *editorGateway
	editorBackends        map[string]editorBackend
	editorPreparations    map[string]*editorPreparation
	editorIdle            map[string]*editorIdleState
	nativeIdle            map[string]*editorIdleState
	editorIdleCancel      context.CancelFunc
	editorIdleDone        chan struct{}
	nativeHeartbeatDone   chan struct{}
	sshPublicHost         string
	checkEditorSSH        func(context.Context, record) error
	hostID                string
	hostname              string
	hostBudget            ServiceLimit
	maxEnvironments       int64
	environmentTypeLimits EnvironmentTypeLimits
	hostingSizePolicy     HostingSizePolicy
	hostCapacity          ServiceLimit
	hostOverhead          ServiceLimit
	quota                 quotaBackend
	diskBudgetMB          int64
	runtimeDefault        *runtimerelease.Snapshot
	runtimeDefaultErr     error
	identityMu            sync.RWMutex
	identities            *siteIdentityRegistry
	identityErr           error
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
		return nil, errors.New("set AERIS_DATA_DIR, AERIS_TEMPLATES_DIR and a supported AERIS_CONTAINER_ENGINE (podman or docker)")
	}
	hostname, err := reportedHostname()
	if err != nil {
		return nil, err
	}
	maxEnvironments, err := configuredEnvironmentLimit()
	if err != nil {
		return nil, err
	}
	environmentTypeLimits, err := configuredEnvironmentTypeLimits()
	if err != nil {
		return nil, err
	}
	hostingSizePolicy, err := configuredHostingSizePolicy()
	if err != nil {
		return nil, err
	}
	dnsEnabled := false
	if value := os.Getenv("AERIS_DNS_ENABLED"); value != "" {
		dnsEnabled, err = strconv.ParseBool(value)
		if err != nil {
			return nil, errors.New("AERIS_DNS_ENABLED must be true or false")
		}
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve data directory: %w", err)
	}
	templates, err = filepath.Abs(templates)
	if err != nil {
		return nil, fmt.Errorf("resolve templates directory: %w", err)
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
	if err := stack.Prepare(templates, root); err != nil {
		lock.Close()
		return nil, fmt.Errorf("prepare environment templates: %w", err)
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
	m := &Manager{root: root, templates: templates, engine: engine, siteUID: uid, siteGID: gid, ctx: ctx, runner: runner, lock: lock, gitHosts: gitHosts, dnsEnabled: dnsEnabled, sshBind: bind, hostname: hostname, maxEnvironments: maxEnvironments, environmentTypeLimits: environmentTypeLimits, hostingSizePolicy: hostingSizePolicy, syncRuns: make(map[string]*portalSyncRun)}
	m.sshPolicy, err = configuredSSHPolicy()
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	if err := m.configureSiteIdentities(); err != nil {
		_ = lock.Close()
		return nil, err
	}
	m.emergency, err = newEmergencyRegistry(root)
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	m.hostID, err = hostIdentity(root)
	if err == nil {
		err = m.configureHostBudget()
	}
	if err == nil {
		m.quota, m.diskBudgetMB, err = configureDiskQuota(root)
	}
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	m.editorBackends = make(map[string]editorBackend)
	m.editorPreparations = make(map[string]*editorPreparation)
	m.editorIdle = make(map[string]*editorIdleState)
	m.nativeIdle = make(map[string]*editorIdleState)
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
	m.probeUptime = m.checkReady
	if err := m.loadRuntimeDefault(); err != nil {
		m.runtimeDefaultErr = err
		slog.Error("Default runtime configuration is unavailable; new environments are disabled", "error", err)
	}
	if err := m.recoverRuntimeUpgrades(); err != nil {
		m.Close()
		return nil, err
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
	if err := m.recoverDevelopmentSSH(); err != nil {
		m.Close()
		return nil, err
	}
	if err := m.initializeSSHFirewall(); err != nil {
		m.Close()
		return nil, err
	}
	m.startEditorIdleMonitor()
	m.startUptimeMonitor()
	m.startDemoExpiryMonitor()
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
	if m.demoCancel != nil {
		m.demoCancel()
		<-m.demoDone
	}
	if m.uptimeCancel != nil {
		m.uptimeCancel()
		<-m.uptimeDone
	}
	if m.editorIdleCancel != nil {
		m.editorIdleCancel()
		<-m.editorIdleDone
		<-m.nativeHeartbeatDone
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
	var stopErr error
	m.mu.Lock()
	for slug := range m.nativeIdle {
		rec, err := m.lifecycleRecord(slug)
		if err == nil && nativeSSHOpen(rec) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			_, err = m.disableDevelopmentSSHLocked(rec, ctx)
			cancel()
		}
		stopErr = errors.Join(stopErr, err)
	}
	m.mu.Unlock()
	if m.quota != nil {
		if err := m.quota.close(); err != nil {
			_ = m.lock.Close()
			return err
		}
	}
	if err := syscall.Flock(int(m.lock.Fd()), syscall.LOCK_UN); err != nil {
		_ = m.lock.Close()
		return fmt.Errorf("unlock data directory: %w", err)
	}
	return errors.Join(stopErr, m.lock.Close())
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
	application, ok := apps.Lookup(req.Application)
	if !ok {
		return fmt.Errorf("%w: application must be one of %s", ErrInvalid, strings.Join(apps.IDs(), ", "))
	}
	if req.ThemeSeed != nil {
		if err := requireCapability(req.Application, apps.ThemeSeed); err != nil {
			return err
		}
	}
	if req.ThemeSlug != "" && !slugPattern.MatchString(req.ThemeSlug) {
		return fmt.Errorf("%w: invalid theme slug", ErrInvalid)
	}
	if req.Environment != "" && req.Environment != "development" && req.Environment != "staging" && req.Environment != "production" {
		return fmt.Errorf("%w: environment must be development, staging or production", ErrInvalid)
	}
	if req.SizeID != "" && !hostingSizeIDPattern.MatchString(req.SizeID) {
		return fmt.Errorf("%w: invalid hosting size ID", ErrInvalid)
	}
	if strings.TrimSpace(req.Title) == "" || len(req.Title) > 160 || strings.ContainsAny(req.Title, "\r\n") {
		return fmt.Errorf("%w: title is required and must be at most 160 characters on one line", ErrInvalid)
	}
	if (req.AutoPort && req.Port != 0) || (!req.AutoPort && (req.Port < 1024 || req.Port > 65535)) {
		return fmt.Errorf("%w: specify either automatic port selection or a port between 1024 and 65535", ErrInvalid)
	}
	if err := validateAdministrator(req, application); err != nil {
		return err
	}
	if req.Source != "" && !application.AcceptsSource(req.Source) {
		return fmt.Errorf("%w: %s sites accept the sources %s", ErrInvalid, application.ID, strings.Join(application.Sources, ", "))
	}
	switch req.Source {
	case "", "composer":
		if req.SourceRepository != "" || req.SourceRef != "" || req.SourceSiteSlug != "" || req.ThemeSeed != nil {
			return fmt.Errorf("%w: repository and ref require a Git source", ErrInvalid)
		}
	case "git":
		if req.SourceSiteSlug != "" || req.ThemeSeed != nil {
			return fmt.Errorf("%w: source site requires the site source", ErrInvalid)
		}
		repository, err := url.Parse(req.SourceRepository)
		if err != nil || len(req.SourceRepository) > 2048 || repository.Scheme != "https" ||
			repository.User != nil || repository.Port() != "" || repository.RawQuery != "" ||
			repository.Fragment != "" || repository.Path == "" || repository.Path == "/" ||
			strings.ContainsAny(req.SourceRepository, "@%?#\\\r\n\t ") ||
			!gitHosts[strings.ToLower(repository.Hostname())] {
			return fmt.Errorf("%w: use a credential-free HTTPS repository on an allowed Git host", ErrInvalid)
		}
		if req.SourceRef != "" && (!gitRefPattern.MatchString(req.SourceRef) || strings.Contains(req.SourceRef, "..") || strings.Contains(req.SourceRef, "//")) {
			return fmt.Errorf("%w: invalid Git branch or tag", ErrInvalid)
		}
	case "site":
		if !slugPattern.MatchString(req.SourceSiteSlug) || req.SourceSiteSlug == req.Slug || req.SourceRepository != "" || req.SourceRef != "" || req.ThemeSeed != nil {
			return fmt.Errorf("%w: the site source requires another source site slug", ErrInvalid)
		}
	case "seed":
		if req.ThemeSeed == nil || !validRestoreReceipt(req.ThemeSeed.OperationID, req.ThemeSeed.Size, req.ThemeSeed.SHA256) ||
			!slugPattern.MatchString(req.ThemeSeed.Source.SiteSlug) || !validEnvironment(req.ThemeSeed.Source.Environment) ||
			!validEnvironment(req.Environment) || req.Environment == req.ThemeSeed.Source.Environment ||
			!slugPattern.MatchString(req.ThemeSlug) || (req.SourceSiteSlug != "" && (!slugPattern.MatchString(req.SourceSiteSlug) || req.SourceSiteSlug == req.Slug)) ||
			req.SourceRepository != "" || req.SourceRef != "" {
			return fmt.Errorf("%w: invalid external theme seed", ErrInvalid)
		}
	default:
		return fmt.Errorf("%w: source must be composer, git, site or seed", ErrInvalid)
	}
	return nil
}

// validateAdministrator requires administrator credentials for apps that
// create one during setup and rejects them for every other app.
func validateAdministrator(req Request, application apps.Definition) error {
	if !application.Supports(apps.WordPressAdmin) {
		if req.AdminUser != "" || req.AdminEmail != "" || req.AdminPassword != "" {
			return fmt.Errorf("%w: %s sites do not create an administrator", ErrInvalid, application.ID)
		}
		return nil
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
	if req.Resources == nil {
		return Site{}, fmt.Errorf("%w: explicit service resource limits are required", ErrInvalid)
	}
	if req.ManagedIngress && req.PublicURL == "" {
		return Site{}, fmt.Errorf("%w: managed ingress requires a public URL", ErrInvalid)
	}
	if req.PublicURL != "" && !validPublicURL(req.PublicURL) {
		return Site{}, fmt.Errorf("%w: public URL must be an HTTPS origin with a lowercase ASCII DNS hostname and no port or path", ErrInvalid)
	}
	slugs := []string{req.Slug}
	if req.SourceSiteSlug != "" {
		slugs = append(slugs, req.SourceSiteSlug)
	}
	operation, err := m.emergency.begin(m.ctx, slugs...)
	if err != nil {
		return Site{}, err
	}
	transferred := false
	defer func() {
		if !transferred {
			m.emergency.finish(operation)
		}
	}()
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := operation.ctx.Err(); err != nil {
		return Site{}, err
	}
	if err := m.admitHeldEnvironment(req); err != nil {
		return Site{}, err
	}
	quotaProjectID, err := m.reserveQuotaProject(*req.Resources)
	if err != nil {
		return Site{}, err
	}
	if req.SourceSiteSlug != "" {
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
		if source.Application != req.Application {
			return Site{}, fmt.Errorf("%w: environments of a site must use the same application", ErrConflict)
		}
		if source.Status != "ready" || source.Demo != nil || source.SourceSiteSlug != "" || !validEnvironment(sourceEnvironment) || req.Environment == sourceEnvironment {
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
	for _, site := range existing {
		if site.Slug == req.Slug {
			return Site{}, fmt.Errorf("%w: %s", ErrExists, req.Slug)
		}
	}
	if req.SourceSiteSlug != "" {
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
	var seedDirectory string
	if req.Source == "seed" {
		seedDirectory, err = m.prepareThemeSeed(operation.ctx, req)
		if err != nil {
			return Site{}, err
		}
		defer func() {
			if err := os.RemoveAll(seedDirectory); err != nil {
				slog.Error("failed to remove private theme seed staging", "site", req.Slug, "error", err)
			}
		}()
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
	siteURL := fmt.Sprintf("http://localhost:%d", req.Port)
	if req.PublicURL != "" {
		siteURL = req.PublicURL
	}
	rec := record{
		ResourceHoldID:  req.ResourceHoldID,
		Site:            Site{Slug: req.Slug, Application: req.Application, ThemeSlug: req.ThemeSlug, Environment: req.Environment, SizeID: req.SizeID, SourceSiteSlug: req.SourceSiteSlug, Title: req.Title, Port: req.Port, URL: siteURL, Status: "provisioning", Resources: *req.Resources},
		Project:         "aeris-" + req.Slug + "-" + suffix,
		DBPassword:      dbPassword,
		RootPassword:    rootPassword,
		ManagedIngress:  req.ManagedIngress,
		QuotaProjectID:  quotaProjectID,
		DNSProxyEnabled: m.dnsEnabled,
	}
	rec.NetworkBridge, err = networkguard.BridgeForProject(rec.Project)
	if err != nil {
		return Site{}, fmt.Errorf("reserve environment network: %w", err)
	}
	rec.Identity, err = m.reserveSiteIdentity(req.Slug)
	if err != nil {
		return Site{}, fmt.Errorf("reserve site ownership: %w", err)
	}
	if err := m.applyRuntimeDefault(&rec); err != nil {
		return Site{}, err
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
	if quotaProjectID != 0 {
		rec.QuotaState = "applying"
	}
	if req.ManagedIngress {
		rec.ManagedIngressHostname = strings.TrimPrefix(req.PublicURL, "https://")
	}
	if err := m.writeRecord(rec); err != nil {
		return Site{}, err
	}
	if err := m.applyQuotaReservation(&rec); err != nil {
		rec.Status, rec.Error = "failed", "Disk quota setup is uncertain; inspect the project quota before recovery."
		return Site{}, errors.Join(fmt.Errorf("prepare disk quota: %w", err), m.writeRecord(rec))
	}
	if req.Source == "site" {
		if err := m.copyCode(operation.ctx, req.Application, req.SourceSiteSlug, req.ThemeSlug, filepath.Join(dir, "setup-source")); err != nil {
			rec.Status = "failed"
			rec.Error = "Code copy failed; inspect the site before recovery."
			return Site{}, errors.Join(fmt.Errorf("copy source code: %w", err), m.writeRecord(rec))
		}
	}
	if req.Source == "seed" {
		if err := os.Rename(filepath.Join(seedDirectory, "theme"), filepath.Join(dir, "setup-source")); err != nil {
			rec.Status = "failed"
			rec.Error = "Theme seed staging failed; inspect the site before recovery."
			return Site{}, errors.Join(fmt.Errorf("stage source theme: %w", err), m.writeRecord(rec))
		}
		if err := os.RemoveAll(seedDirectory); err != nil {
			rec.Status = "failed"
			rec.Error = "Theme seed cleanup failed; inspect the site before recovery."
			return Site{}, errors.Join(fmt.Errorf("remove private theme seed staging: %w", err), m.writeRecord(rec))
		}
	}
	if err := operation.ctx.Err(); err != nil {
		rec.Status, rec.Error = "failed", "Provisioning interrupted; inspect the site before recovery."
		return Site{}, errors.Join(err, m.writeRecord(rec))
	}
	m.jobs.Add(1)
	transferred = true
	go func() {
		defer m.jobs.Done()
		defer m.emergency.finish(operation)
		m.provision(operation.ctx, rec, req)
	}()
	return m.siteWithReservationLocked(rec)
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
	observed, err := m.observeRuntimeLocked(rec)
	if err != nil {
		return Site{}, err
	}
	rec, err = m.readRecord(slug)
	if err != nil {
		return Site{}, err
	}
	rec.Site = observed
	return m.withUptimeLocked(m.siteWithReservationLocked(rec))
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
		observed, err := m.observeRuntimeLocked(rec)
		if err != nil {
			return nil, err
		}
		rec, err = m.readRecord(site.Slug)
		if err != nil {
			return nil, err
		}
		rec.Site = observed
		sites[i], err = m.withUptimeLocked(m.siteWithReservationLocked(rec))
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
	return m.listSites(false)
}

func (m *Manager) listStartupSites() ([]Site, error) {
	return m.listSites(true)
}

func (m *Manager) listSites(recoverFencedRuntime bool) ([]Site, error) {
	entries, err := os.ReadDir(m.root)
	if err != nil {
		return nil, fmt.Errorf("list site directories: %w", err)
	}
	sites := make([]Site, 0)
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == ".environment-sync" || entry.Name() == ".restores" || entry.Name() == ".emergency-intents" || entry.Name() == ".runtime-releases" || entry.Name() == ".capacity-holds" || entry.Name() == stack.AssembledDir {
			continue
		}
		rec, err := m.readRecord(entry.Name())
		if err != nil && recoverFencedRuntime {
			original := err
			rec, err = m.runtimeRecoveryRecord(entry.Name())
			if err != nil {
				err = errors.Join(original, err)
			} else {
				slog.Error("runtime snapshot is damaged; site remains fenced for recovery", "site", entry.Name(), "error", original)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("read site %s: %w", entry.Name(), err)
		}
		sites = append(sites, rec.Site)
	}
	return sites, nil
}

func (m *Manager) readRecord(slug string) (record, error) {
	rec, err := m.readRecordUnchecked(slug)
	if err != nil {
		return record{}, err
	}
	if rec.Runtime != nil {
		if !validRuntimeID(rec.Runtime.SiteUID) || !validRuntimeID(rec.Runtime.SiteGID) {
			return record{}, errors.New("invalid site runtime ownership")
		}
		if _, err := runtimerelease.Verify(m.root, rec.Runtime.Release); err != nil {
			return record{}, fmt.Errorf("verify site runtime release: %w", err)
		}
		rec.RuntimeVersion = rec.Runtime.Release.Manifest.Version
		rec.RuntimeReference = rec.Runtime.Release.Reference
		rec.MariaDBSeries = rec.Runtime.Release.Manifest.MariaDBSeries
	} else {
		rec.RuntimeVersion, rec.RuntimeReference, rec.MariaDBSeries = "", "", ""
	}
	if err := m.validateDatabaseDirectories(rec); err != nil {
		return record{}, err
	}
	if rec.RuntimeUpgradeID != "" && (!operationIDPattern.MatchString(rec.RuntimeUpgradeID) || rec.RuntimeUpgradeID != strings.ToLower(rec.RuntimeUpgradeID)) {
		return record{}, errors.New("invalid runtime upgrade reservation")
	}
	return rec, nil
}

func (m *Manager) readRecordUnchecked(slug string) (record, error) {
	rec, err := m.readRecordMetadata(slug)
	if err != nil {
		return record{}, err
	}
	if err := m.validateSiteIdentity(rec); err != nil {
		return record{}, fmt.Errorf("validate site ownership: %w", err)
	}
	return rec, nil
}

func (m *Manager) readRecordMetadata(slug string) (record, error) {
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
	if rec.NetworkBridge != "" {
		expected, err := networkguard.BridgeForProject(rec.Project)
		if err != nil || rec.NetworkBridge != expected {
			return record{}, errors.New("invalid site network bridge reservation")
		}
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
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("sync site metadata: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close site metadata: %w", err)
	}
	if err := os.Rename(file.Name(), filepath.Join(dir, "site.json")); err != nil {
		return fmt.Errorf("save site metadata: %w", err)
	}
	directory, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open site metadata directory: %w", err)
	}
	defer directory.Close()
	if err := directory.Sync(); err != nil {
		return fmt.Errorf("sync site metadata directory: %w", err)
	}
	root, err := os.Open(m.root)
	if err != nil {
		return fmt.Errorf("open worker data directory: %w", err)
	}
	defer root.Close()
	if err := root.Sync(); err != nil {
		return fmt.Errorf("sync worker data directory: %w", err)
	}
	return nil
}

func (m *Manager) interruptPending() error {
	sites, err := m.listStartupSites()
	if err != nil {
		return err
	}
	for _, site := range sites {
		rec, err := m.readRecord(site.Slug)
		if err != nil {
			rec, err = m.runtimeRecoveryRecord(site.Slug)
			if err == nil {
				continue
			}
		}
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

func (m *Manager) provision(ctx context.Context, rec record, req Request) {
	logPath := filepath.Join(m.root, rec.Slug, "provision.log")
	output, err := os.OpenFile(logPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		env := m.environment(rec, req)
		base := m.composeArgs(rec, "compose.yaml")
		setupLayers := []string{"compose.yaml", "compose.setup.yaml"}
		if req.Source == "site" || req.Source == "seed" {
			setupLayers = append(setupLayers, "compose.source.yaml")
		}
		setup := append(m.composeArgs(rec, setupLayers...), "--profile", "setup", "run", "--rm", "--build", "setup")
		err = ctx.Err()
		if err == nil {
			ownership := append(append([]string{}, base...), m.siteFilesOwnershipArgs(rec, "/var/www/html", true)...)
			err = m.runner.Run(ctx, m.engine, ownership, m.environment(rec, Request{}), output)
			if err != nil {
				fmt.Fprintf(output, "Failed to prepare site file ownership: %v\n", err)
			}
		}
		if err == nil {
			err = ctx.Err()
		}
		if err == nil {
			err = m.runner.Run(ctx, m.engine, setup, env, output)
		}
		if err == nil {
			err = ctx.Err()
		}
		if err == nil {
			up := append(m.composeArgs(rec, "compose.yaml", "compose.dev.yaml"), "up", "-d", "--build")
			err = m.runner.Run(ctx, m.engine, up, m.environment(rec, Request{}), output)
		}
		if err == nil {
			err = ctx.Err()
		}
		if err == nil {
			err = m.checkReady(ctx, rec)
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
	if err == nil {
		err = ctx.Err()
	}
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

// siteFilesOwnershipArgs prepares bind-mount ownership through the container engine.
func (m *Manager) siteFilesOwnershipArgs(rec record, path string, build bool) []string {
	uid, gid := m.runtimeIDs(rec)
	args := []string{"run"}
	if build {
		args = append(args, "--build")
	}
	return append(args, "--rm", "--no-deps", "--user", "0", "--cap-add", "CHOWN", "--cap-add", "DAC_OVERRIDE",
		"--entrypoint", "chown", appService, "-R", uid+":"+gid, path)
}

func waitForSite(ctx context.Context, port int) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	client := &http.Client{
		Timeout:       20 * time.Second,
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
	args := append(m.composeArgs(rec, "compose.yaml"), "exec", "-T", appService, "php", "-r", code)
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
	application, _ := apps.Lookup(rec.Application)
	source := req.Source
	if source == "seed" {
		source = "site"
	}
	if source == "" {
		source = application.DefaultSource()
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
	if rec.Demo != nil {
		aerisEnvironment = "demo"
	}
	uid, gid := m.runtimeIDs(rec)
	bridge := rec.NetworkBridge
	if bridge == "" {
		bridge, _ = networkguard.BridgeForProject(rec.Project)
	}
	values := map[string]string{
		"COMPOSE_DISABLE_ENV_FILE":    "1",
		"COMPOSE_PROFILES":            "",
		"AERIS_MANAGED":               "true",
		"AERIS_ENVIRONMENT_TYPE":      aerisEnvironment,
		"AERIS_DEMO_LIFETIME_SECONDS": "",
		"AERIS_DEMO_STARTED_AT":       "",
		"AERIS_DEMO_EXPIRES_AT":       "",
		"AERIS_ANALYTICS_SCRIPT_URL":  "",
		"AERIS_ANALYTICS_WEBSITE_ID":  "",
		"SITE_FILES_PATH":             filepath.Join(m.root, rec.Slug, "files"),
		"SITE_WORKSPACE_PATH":         filepath.Join(m.root, rec.Slug, "files", application.WorkspaceDir),
		"SITE_WORKSPACE_TARGET":       workspacePath(rec),
		"AERIS_NETWORK_NAME":          rec.Project + "-net",
		"AERIS_NETWORK_BRIDGE":        bridge,
		"AERIS_CONTAINER_RUNTIME":     "runc",
		"SITE_DB_STORAGE":             "database_data",
		"SITE_EDITOR_HOME_STORAGE":    "editor_home",
		"SITE_SSH_HOME_STORAGE":       "editor_ssh_home",
		"HTTP_PORT":                   strconv.Itoa(rec.Port), "SITE_UID": uid, "SITE_GID": gid,
		"MARIADB_DATABASE": databaseName(rec), "MARIADB_USER": databaseName(rec),
		"MARIADB_PASSWORD": rec.DBPassword, "MARIADB_ROOT_PASSWORD": rec.RootPassword,
		"SITE_URL": rec.URL, "SITE_TITLE": rec.Title, "SITE_THEME_SLUG": themeSlug, "SITE_ENVIRONMENT": environment,
		"SITE_SOURCE": source, "SITE_SOURCE_REPOSITORY": req.SourceRepository, "SITE_SOURCE_REF": req.SourceRef,
		"SITE_SOURCE_PATH":  filepath.Join(m.root, rec.Slug, "setup-source"),
		"SYNC_NETWORK_NAME": rec.SyncNetwork, "SYNC_ALIAS": rec.SyncAlias,
		"SITE_ADMIN_USER": req.AdminUser, "SITE_ADMIN_EMAIL": req.AdminEmail, "SITE_ADMIN_PASSWORD": req.AdminPassword,
		"AERIS_RUNTIME_DOCKERFILE": "Dockerfile",
		"AERIS_APP_IMAGE":          m.localImage(rec, "runtime"),
		"AERIS_SETUP_IMAGE":        m.localImage(rec, "setup"),
		"AERIS_SSH_IMAGE":          m.localImage(rec, "ssh"),
		"AERIS_EDITOR_IMAGE":       m.localImage(rec, "editor"),
		"AERIS_DATABASE_IMAGE":     "mariadb:10.11",
	}
	if rec.Demo != nil {
		values["AERIS_DEMO_LIFETIME_SECONDS"] = strconv.FormatInt(rec.Demo.LifetimeSeconds, 10)
		if rec.Demo.StartedAt != nil && rec.Demo.ExpiresAt != nil {
			values["AERIS_DEMO_STARTED_AT"] = strconv.FormatInt(rec.Demo.StartedAt.Unix(), 10)
			values["AERIS_DEMO_EXPIRES_AT"] = strconv.FormatInt(rec.Demo.ExpiresAt.Unix(), 10)
		}
	}
	values["AERIS_ANALYTICS_SCRIPT_URL"], values["AERIS_ANALYTICS_WEBSITE_ID"] = analyticsEnvironment(rec)
	if rec.Runtime != nil {
		values["AERIS_RUNTIME_DOCKERFILE"] = "Dockerfile.aeris-runtime"
		values["AERIS_DATABASE_IMAGE"] = rec.Runtime.Release.Manifest.Images["mariadb"]
	}
	if runtime := os.Getenv("AERIS_CONTAINER_RUNTIME"); runtime != "" {
		values["AERIS_CONTAINER_RUNTIME"] = runtime
	}
	if rec.Resources.DiskMB > 0 {
		values["SITE_DB_STORAGE"] = filepath.Join(m.root, rec.Slug, "database")
		values["SITE_EDITOR_HOME_STORAGE"] = filepath.Join(m.root, rec.Slug, "editor-home")
		values["SITE_SSH_HOME_STORAGE"] = filepath.Join(m.root, rec.Slug, "ssh-home")
	}
	if rec.DatabaseDirectory != "" {
		values["SITE_DB_STORAGE"] = filepath.Join(m.root, rec.Slug, rec.DatabaseDirectory)
	}
	resources := rec.Resources
	_, resourceError := resources.total(rec.Environment)
	for name, limit := range resources.runtimeLimits() {
		if resourceError != nil {
			values["AERIS_"+name+"_CPUS"] = "invalid"
			values["AERIS_"+name+"_MEMORY"] = "invalid"
			continue
		}
		values["AERIS_"+name+"_CPUS"] = strconv.FormatFloat(float64(limit.CPUMillis)/1000, 'f', 3, 64)
		values["AERIS_"+name+"_MEMORY"] = strconv.FormatInt(limit.MemoryMB, 10) + "m"
	}
	if environment == "development" {
		values["COMPOSE_PROFILES"] = "development"
	}
	for key, value := range application.Environment(environment) {
		// App variables never replace the worker's own.
		if _, exists := values[key]; !exists {
			values[key] = value
		}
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
