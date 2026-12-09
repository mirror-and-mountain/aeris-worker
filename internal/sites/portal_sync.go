package sites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

var (
	operationIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	databaseTableName  = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}$`)
)

const (
	maxSyncTables      = 500
	maxSyncFileBytes   = int64(100 << 30)
	maxSyncFileEntries = 1_000_000
	maxSyncDatabase    = int64(100 << 30)
)

// EnvironmentSyncSelection names the data that a worker-owned sync may copy.
// Database and Tables are mutually exclusive: Database selects the full DB,
// while a non-empty Tables list selects those tables only.
type EnvironmentSyncSelection struct {
	Theme    bool     `json:"theme"`
	Plugins  bool     `json:"plugins"`
	Uploads  bool     `json:"uploads"`
	Database bool     `json:"database"`
	Tables   []string `json:"tables"`
}

type EnvironmentSyncRequest struct {
	OperationID string                   `json:"operation_id"`
	Source      string                   `json:"source"`
	Destination string                   `json:"destination"`
	Selection   EnvironmentSyncSelection `json:"selection"`
}

type EnvironmentSyncCancelRequest struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	RetainFence bool   `json:"retain_fence,omitempty"`
}

type EnvironmentSyncStatus struct {
	OperationID string  `json:"operation_id"`
	State       string  `json:"state"`
	Error       *string `json:"error"`
	// Kept for API compatibility. Native sync never changes SSH configuration.
	SSHRestored bool `json:"ssh_restored"`
}

type portalSyncOperation struct {
	EnvironmentSyncStatus
	Mode                string                   `json:"mode,omitempty"`
	Role                string                   `json:"role,omitempty"`
	Root                string                   `json:"root"`
	Source              string                   `json:"source"`
	Destination         string                   `json:"destination"`
	SourceSlug          string                   `json:"source_slug,omitempty"`
	DestinationSlug     string                   `json:"destination_slug,omitempty"`
	Selection           EnvironmentSyncSelection `json:"selection"`
	Phase               string                   `json:"phase,omitempty"`
	BundleSize          int64                    `json:"bundle_size,omitempty"`
	BundleSHA256        string                   `json:"bundle_sha256,omitempty"`
	ThemeSeed           bool                     `json:"theme_seed,omitempty"`
	SafetyBackupID      string                   `json:"safety_backup_id,omitempty"`
	Mutated             bool                     `json:"mutated,omitempty"`
	CancelRequested     bool                     `json:"cancel_requested,omitempty"`
	CanceledBeforeStart bool                     `json:"canceled_before_start,omitempty"`
	Resolved            bool                     `json:"resolved,omitempty"`
	Legacy              bool                     `json:"legacy,omitempty"`
}

type portalSyncRun struct {
	op        portalSyncOperation
	cancel    context.CancelFunc
	transfers int
}

func groupRoot(rec record) string {
	if rec.SourceSiteSlug != "" {
		return rec.SourceSiteSlug
	}
	return rec.Slug
}

func (m *Manager) syncConflictLocked(rec record) error {
	if _, exists := m.syncRuns[groupRoot(rec)]; exists {
		return fmt.Errorf("%w: environment synchronization or recovery is in progress", ErrConflict)
	}
	members, err := m.listLocked()
	if err != nil {
		return err
	}
	for _, site := range members {
		member, err := m.readRecord(site.Slug)
		if err != nil {
			return err
		}
		if groupRoot(member) == groupRoot(rec) {
			if member.RuntimeUpgradeID != "" {
				return fmt.Errorf("%w: runtime upgrade or recovery is in progress", ErrConflict)
			}
			if editorOpen(member) {
				return fmt.Errorf("%w: close the development theme editor before modifying this environment group", ErrConflict)
			}
		}
	}
	return nil
}

func validEnvironment(value string) bool {
	return value == "development" || value == "staging" || value == "production"
}

func (m *Manager) SelectiveSyncSupported() bool {
	if m == nil {
		return false
	}
	_, canExport := m.runner.(splitRunner)
	_, canImport := m.runner.(inputRunner)
	return canExport && canImport
}

// RetainedSyncCancellationSupported reports support for cancellation without
// implicitly acknowledging and releasing a failed synchronization.
func (m *Manager) RetainedSyncCancellationSupported() bool {
	return m.SelectiveSyncSupported()
}

func validateSyncSelection(selection EnvironmentSyncSelection) error {
	if selection.Database && len(selection.Tables) != 0 {
		return fmt.Errorf("%w: select either the full database or specific tables", ErrInvalid)
	}
	if len(selection.Tables) > maxSyncTables {
		return fmt.Errorf("%w: too many selected database tables", ErrInvalid)
	}
	seen := make(map[string]bool, len(selection.Tables))
	for _, table := range selection.Tables {
		if !databaseTableName.MatchString(table) || seen[table] {
			return fmt.Errorf("%w: table names must be unique SQL identifiers", ErrInvalid)
		}
		seen[table] = true
	}
	if !selection.Theme && !selection.Plugins && !selection.Uploads && !selection.Database && len(selection.Tables) == 0 {
		return fmt.Errorf("%w: select at least one sync component", ErrInvalid)
	}
	return nil
}

func (m *Manager) syncOperationDir() string { return filepath.Join(m.root, ".environment-sync") }
func (m *Manager) syncOperationPath(id, suffix string) string {
	return filepath.Join(m.syncOperationDir(), strings.ToLower(id)+suffix)
}

func (m *Manager) readSyncOperation(id string) (portalSyncOperation, error) {
	var op portalSyncOperation
	if !operationIDPattern.MatchString(id) {
		return op, ErrInvalid
	}
	path := m.syncOperationPath(id, ".json")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return op, ErrNotFound
	}
	if err != nil {
		return op, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 64<<10 {
		return op, errors.New("invalid private sync operation record")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return op, err
	}
	if err := json.Unmarshal(data, &op); err != nil {
		return op, err
	}
	if op.OperationID != strings.ToLower(id) || !slugPattern.MatchString(op.Root) ||
		!validEnvironment(op.Source) || !validEnvironment(op.Destination) || op.Source == op.Destination {
		return op, errors.New("invalid sync operation metadata")
	}
	if op.Mode != "" && (op.Mode != "distributed" || (op.Role != "source" && op.Role != "destination")) {
		return op, errors.New("invalid sync operation mode")
	}
	if op.ThemeSeed && (op.Mode != "distributed" || op.Role != "source" ||
		!reflect.DeepEqual(normalizeDistributedSelection(op.Selection), EnvironmentSyncSelection{Theme: true})) {
		return op, errors.New("invalid theme seed operation")
	}
	if op.SafetyBackupID != "" && (op.Mode != "distributed" || op.Role != "destination" || !operationIDPattern.MatchString(op.SafetyBackupID)) {
		return op, errors.New("invalid sync safety backup")
	}
	if !op.Legacy && !op.CanceledBeforeStart {
		if !slugPattern.MatchString(op.SourceSlug) || !slugPattern.MatchString(op.DestinationSlug) ||
			validateSyncSelection(op.Selection) != nil {
			return op, errors.New("invalid sync operation endpoints or selection")
		}
	} else if !op.Legacy && (!op.CancelRequested || op.State != "failed" || op.SourceSlug != "" || op.DestinationSlug != "") {
		return op, errors.New("invalid sync cancellation tombstone")
	}
	switch op.State {
	case "queued", "running", "succeeded", "failed":
	default:
		return op, errors.New("invalid sync operation state")
	}
	return op, nil
}

func (m *Manager) writeSyncOperation(op portalSyncOperation) error {
	data, err := json.Marshal(op)
	if err != nil {
		return err
	}
	dir := m.syncOperationDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return errors.New("sync operation directory must be private and real")
	}
	file, err := os.CreateTemp(dir, ".operation-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), m.syncOperationPath(op.OperationID, ".json")); err != nil {
		return err
	}
	directory, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}

func (m *Manager) EnvironmentSyncStatus(root, id string) (EnvironmentSyncStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	op, err := m.readSyncOperation(id)
	if err != nil {
		return EnvironmentSyncStatus{}, err
	}
	if op.Root != root {
		return EnvironmentSyncStatus{}, ErrNotFound
	}
	if op.Mode != "" {
		return EnvironmentSyncStatus{}, ErrNotFound
	}
	return op.EnvironmentSyncStatus, nil
}

// EnvironmentTables returns the prefixed database table names from one member
// of the root's environment group. Names are returned exactly as WP-CLI reports
// them and must be submitted unchanged in the selection.tables field.
func (m *Manager) EnvironmentTables(rootSlug, environment string) ([]string, error) {
	if !validEnvironment(environment) {
		return nil, ErrInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	root, err := m.lifecycleRecord(rootSlug)
	if err != nil {
		return nil, err
	}
	if root.SourceSiteSlug != "" {
		return nil, fmt.Errorf("%w: root site required", ErrInvalid)
	}
	if err := m.syncConflictLocked(root); err != nil {
		return nil, err
	}
	members, err := m.environmentMembersLocked(root)
	if err != nil {
		return nil, err
	}
	rec, exists := members[environment]
	if !exists {
		return nil, fmt.Errorf("%w: environment is not in this group", ErrInvalid)
	}
	if rec.Status != "ready" {
		return nil, fmt.Errorf("%w: selected environment must be ready", ErrConflict)
	}
	return m.environmentTables(rec)
}

// SiteTables returns table names for a ready site that belongs to a valid
// root/child group. The route addresses the source site directly.
func (m *Manager) SiteTables(slug string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return nil, err
	}
	root, err := m.lifecycleRecord(groupRoot(rec))
	if err != nil {
		return nil, err
	}
	if root.SourceSiteSlug != "" {
		return nil, fmt.Errorf("%w: invalid site group root", ErrConflict)
	}
	if err := m.syncConflictLocked(root); err != nil {
		return nil, err
	}
	members, err := m.environmentMembersLocked(root)
	if err != nil {
		return nil, err
	}
	found := false
	for _, member := range members {
		found = found || member.Slug == rec.Slug
	}
	if !found {
		return nil, fmt.Errorf("%w: site is not a valid member of its group", ErrConflict)
	}
	if rec.Status != "ready" {
		return nil, fmt.Errorf("%w: selected environment must be ready", ErrConflict)
	}
	return m.environmentTables(rec)
}

func (m *Manager) environmentMembersLocked(root record) (map[string]record, error) {
	members := make(map[string]record)
	rootEnvironment := root.Environment
	if rootEnvironment == "" {
		rootEnvironment = "development"
	}
	if !validEnvironment(rootEnvironment) {
		return nil, fmt.Errorf("%w: invalid root environment", ErrConflict)
	}
	members[rootEnvironment] = root
	sites, err := m.listLocked()
	if err != nil {
		return nil, err
	}
	for _, site := range sites {
		if site.SourceSiteSlug != root.Slug {
			continue
		}
		rec, err := m.lifecycleRecord(site.Slug)
		if err != nil {
			return nil, err
		}
		if !validEnvironment(rec.Environment) || rec.Environment == rootEnvironment {
			return nil, fmt.Errorf("%w: child environments must be valid and differ from the root environment", ErrConflict)
		}
		if _, exists := members[rec.Environment]; exists {
			return nil, fmt.Errorf("%w: duplicate environment in site group", ErrConflict)
		}
		members[rec.Environment] = rec
	}
	return members, nil
}

func (m *Manager) environmentTables(rec record) ([]string, error) {
	args := m.siteComposeArgs(rec, "exec", "-T", "wordpress", "wp", "--path=/var/www/html/public", "db", "tables", "--all-tables-with-prefix", "--format=csv")
	output := &boundedOutput{limit: 64 << 10}
	if err := m.runner.Run(m.ctx, m.engine, args, m.environment(rec, Request{}), output); err != nil {
		return nil, fmt.Errorf("list environment database tables: %w", err)
	}
	tables := []string{}
	if value := strings.TrimSpace(output.buffer.String()); value != "" {
		tables = strings.Split(value, ",")
	}
	if len(tables) > maxSyncTables {
		return nil, fmt.Errorf("%w: environment has more than %d database tables", ErrConflict, maxSyncTables)
	}
	seen := make(map[string]bool, len(tables))
	for _, table := range tables {
		if !databaseTableName.MatchString(table) || seen[table] {
			return nil, errors.New("worker received an invalid table name from WordPress")
		}
		seen[table] = true
	}
	return tables, nil
}

// CancelEnvironmentSync writes a durable tombstone before allowing a delayed
// POST with the same operation ID to run. RetainFence keeps failed native
// commands fenced until an operator invokes restore after inspecting state.
func (m *Manager) CancelEnvironmentSync(root, id string, req EnvironmentSyncCancelRequest) (EnvironmentSyncStatus, error) {
	if !operationIDPattern.MatchString(id) || !validEnvironment(req.Source) ||
		!validEnvironment(req.Destination) || req.Source == req.Destination {
		return EnvironmentSyncStatus{}, fmt.Errorf("%w: UUID and distinct environments are required", ErrInvalid)
	}
	id = strings.ToLower(id)
	m.mu.Lock()
	defer m.mu.Unlock()
	op, err := m.readSyncOperation(id)
	if errors.Is(err, ErrNotFound) {
		rec, err := m.lifecycleRecord(root)
		if err != nil {
			return EnvironmentSyncStatus{}, err
		}
		if rec.SourceSiteSlug != "" {
			return EnvironmentSyncStatus{}, fmt.Errorf("%w: root site required", ErrInvalid)
		}
		message := "Environment synchronization was canceled before it started; it will not be run."
		op = portalSyncOperation{
			EnvironmentSyncStatus: EnvironmentSyncStatus{OperationID: id, State: "failed", Error: &message, SSHRestored: true},
			Root:                  root, Source: req.Source, Destination: req.Destination, CancelRequested: true, CanceledBeforeStart: true,
		}
		if err := m.writeSyncOperation(op); err != nil {
			return EnvironmentSyncStatus{}, err
		}
		return op.EnvironmentSyncStatus, nil
	}
	if err != nil {
		return EnvironmentSyncStatus{}, err
	}
	if op.Mode != "" {
		return EnvironmentSyncStatus{}, ErrNotFound
	}
	if op.Root != root || op.Source != req.Source || op.Destination != req.Destination {
		return EnvironmentSyncStatus{}, fmt.Errorf("%w: operation ID belongs to another synchronization", ErrConflict)
	}
	if op.State == "succeeded" || op.State == "failed" {
		if op.State == "failed" && !op.CanceledBeforeStart && !op.Resolved && !req.RetainFence {
			op.Resolved = true
			op.SSHRestored = true
			if err := m.writeSyncOperation(op); err != nil {
				return EnvironmentSyncStatus{}, err
			}
			delete(m.syncRuns, root)
		}
		return op.EnvironmentSyncStatus, nil
	}
	op.CancelRequested = true
	if err := m.writeSyncOperation(op); err != nil {
		return EnvironmentSyncStatus{}, err
	}
	if run := m.syncRuns[root]; run != nil && run.op.OperationID == id && run.cancel != nil {
		run.op.CancelRequested = true
		run.cancel()
	}
	return op.EnvironmentSyncStatus, nil
}

// RestoreEnvironmentSync never repeats data work. It only clears the durable
// group fence after an operator has inspected the destination and handled any
// rollback using the portal's pre-sync safety backup.
func (m *Manager) RestoreEnvironmentSync(root, id string) (EnvironmentSyncStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	op, err := m.readSyncOperation(id)
	if err != nil {
		return EnvironmentSyncStatus{}, err
	}
	if op.Root != root {
		return EnvironmentSyncStatus{}, ErrNotFound
	}
	if op.Mode != "" {
		return EnvironmentSyncStatus{}, ErrNotFound
	}
	if op.State == "queued" || op.State == "running" {
		return EnvironmentSyncStatus{}, fmt.Errorf("%w: synchronization is still active", ErrConflict)
	}
	if op.State == "succeeded" || op.Resolved {
		return op.EnvironmentSyncStatus, nil
	}
	op.Resolved = true
	op.SSHRestored = true
	if err := m.writeSyncOperation(op); err != nil {
		return EnvironmentSyncStatus{}, err
	}
	delete(m.syncRuns, root)
	return op.EnvironmentSyncStatus, nil
}

func (m *Manager) StartEnvironmentSync(rootSlug string, req EnvironmentSyncRequest) (EnvironmentSyncStatus, error) {
	if !operationIDPattern.MatchString(req.OperationID) || !validEnvironment(req.Source) ||
		!validEnvironment(req.Destination) || req.Source == req.Destination {
		return EnvironmentSyncStatus{}, fmt.Errorf("%w: UUID and distinct environments are required", ErrInvalid)
	}
	if err := validateSyncSelection(req.Selection); err != nil {
		return EnvironmentSyncStatus{}, err
	}
	req.OperationID = strings.ToLower(req.OperationID)
	operation, err := m.emergency.begin(m.ctx, rootSlug)
	if err != nil {
		return EnvironmentSyncStatus{}, err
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
		return EnvironmentSyncStatus{}, err
	}
	prior, err := m.readSyncOperation(req.OperationID)
	if err == nil {
		if prior.Mode != "" {
			return EnvironmentSyncStatus{}, fmt.Errorf("%w: operation ID belongs to another synchronization", ErrConflict)
		}
		if prior.Legacy {
			return EnvironmentSyncStatus{}, fmt.Errorf("%w: legacy synchronization requires manual recovery; submit a new operation ID", ErrConflict)
		}
		if prior.Root != rootSlug || prior.Source != req.Source || prior.Destination != req.Destination ||
			(!prior.CanceledBeforeStart && !reflect.DeepEqual(prior.Selection, req.Selection)) {
			return EnvironmentSyncStatus{}, fmt.Errorf("%w: operation ID already belongs to another selection", ErrConflict)
		}
		return prior.EnvironmentSyncStatus, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return EnvironmentSyncStatus{}, err
	}
	root, err := m.lifecycleRecord(rootSlug)
	if err != nil {
		return EnvironmentSyncStatus{}, err
	}
	if root.SourceSiteSlug != "" {
		return EnvironmentSyncStatus{}, fmt.Errorf("%w: root site required", ErrInvalid)
	}
	if err := m.syncConflictLocked(root); err != nil {
		return EnvironmentSyncStatus{}, err
	}
	members, err := m.environmentMembersLocked(root)
	if err != nil {
		return EnvironmentSyncStatus{}, err
	}
	source, sourceExists := members[req.Source]
	destination, destinationExists := members[req.Destination]
	if !sourceExists || !destinationExists {
		return EnvironmentSyncStatus{}, fmt.Errorf("%w: environment is not in this group", ErrInvalid)
	}
	if err := m.emergency.attach(operation, source.Slug, destination.Slug); err != nil {
		return EnvironmentSyncStatus{}, err
	}
	for _, rec := range []record{source, destination} {
		if rec.Status != "ready" || (rec.SSH.State != "" && rec.SSH.State != "disabled" && rec.SSH.State != "enabled") {
			return EnvironmentSyncStatus{}, fmt.Errorf("%w: source and destination must be ready with settled SSH state", ErrConflict)
		}
	}
	if err := m.assertReservationsWithinBudget(); err != nil {
		return EnvironmentSyncStatus{}, err
	}
	if len(req.Selection.Tables) != 0 {
		sourceTables, err := m.environmentTables(source)
		if err != nil {
			return EnvironmentSyncStatus{}, err
		}
		available := make(map[string]bool, len(sourceTables))
		for _, table := range sourceTables {
			available[table] = true
		}
		for _, table := range req.Selection.Tables {
			if !available[table] {
				return EnvironmentSyncStatus{}, fmt.Errorf("%w: selected table %q is not in the source environment", ErrInvalid, table)
			}
		}
	}
	op := portalSyncOperation{
		EnvironmentSyncStatus: EnvironmentSyncStatus{OperationID: req.OperationID, State: "queued", SSHRestored: true},
		Root:                  rootSlug, Source: req.Source, Destination: req.Destination,
		SourceSlug: source.Slug, DestinationSlug: destination.Slug, Selection: req.Selection, Phase: "queued",
	}
	if err := m.writeSyncOperation(op); err != nil {
		return EnvironmentSyncStatus{}, err
	}
	ctx, cancel := context.WithTimeout(operation.ctx, 30*time.Minute)
	run := &portalSyncRun{op: op, cancel: cancel}
	m.syncRuns[rootSlug] = run
	m.jobs.Add(1)
	transferred = true
	go func() {
		defer m.emergency.finish(operation)
		m.runEnvironmentSync(ctx, run, source, destination)
	}()
	return op.EnvironmentSyncStatus, nil
}

func (m *Manager) runEnvironmentSync(ctx context.Context, run *portalSyncRun, source, destination record) {
	defer m.jobs.Done()
	defer run.cancel()
	err := m.applyEnvironmentSync(ctx, run, source, destination)
	m.mu.Lock()
	defer m.mu.Unlock()
	err = errors.Join(err, ctx.Err())
	if run.op.CancelRequested && err == nil {
		err = context.Canceled
	}
	if err == nil {
		current, readErr := m.lifecycleRecord(destination.Slug)
		if readErr != nil {
			err = readErr
		} else {
			current.Status, current.Operation, current.Error = "ready", "", ""
			err = m.writeRecord(current)
		}
	}
	if err != nil {
		message := "Environment synchronization failed during " + run.op.Phase + "; it was not retried. Inspect the destination and use its safety backup if recovery is needed."
		if errors.Is(err, context.Canceled) {
			message = "Environment synchronization was canceled; it was not retried. Inspect the destination before releasing the group."
		} else if errors.Is(err, context.DeadlineExceeded) {
			message = "Environment synchronization timed out; it was not retried. Inspect the destination before releasing the group."
		}
		run.op.State, run.op.Error = "failed", &message
		if run.op.Mutated {
			if rec, readErr := m.lifecycleRecord(destination.Slug); readErr == nil {
				stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Minute)
				stopErr := m.runLifecycleContext(stopCtx, rec, runtimeServices(rec, "stop"))
				stopCancel()
				rec.Status, rec.Operation, rec.Error = "failed", "environment-sync", message
				if writeErr := errors.Join(stopErr, m.writeRecord(rec)); writeErr != nil {
					run.op.Error = stringPointer("Environment synchronization outcome is uncertain; inspect the worker and destination before recovery.")
				}
			} else {
				run.op.Error = stringPointer("Environment synchronization outcome is uncertain; inspect the worker and destination before recovery.")
			}
		}
	} else {
		run.op.State, run.op.Error, run.op.Phase = "succeeded", nil, "complete"
	}
	run.op.SSHRestored = true
	if writeErr := m.writeSyncOperation(run.op); writeErr != nil {
		run.cancel = nil
		return
	}
	if run.op.State == "succeeded" {
		delete(m.syncRuns, run.op.Root)
	} else {
		run.cancel = nil
	}
}

func stringPointer(value string) *string { return &value }

func (m *Manager) applyEnvironmentSync(ctx context.Context, run *portalSyncRun, source, destination record) (result error) {
	work := m.syncOperationPath(run.op.OperationID, ".work")
	if err := os.Mkdir(work, 0700); err != nil {
		return err
	}
	defer func() { result = errors.Join(result, os.RemoveAll(work)) }()
	if err := m.syncPhase(ctx, run, "preparing"); err != nil {
		return err
	}

	var dumpPath string
	if run.op.Selection.Database || len(run.op.Selection.Tables) != 0 {
		if err := m.verifyMatchingTablePrefixes(ctx, source, destination, run.op.Selection); err != nil {
			return err
		}
		dumpPath = filepath.Join(work, "database.sql")
		if err := m.exportSyncDatabase(ctx, source, run.op.Selection, dumpPath); err != nil {
			return err
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if err := m.syncPhase(ctx, run, "pausing destination"); err != nil {
		return err
	}
	if err := m.markSyncMutation(ctx, run); err != nil {
		return err
	}
	m.mu.Lock()
	current, err := m.lifecycleRecord(destination.Slug)
	if err == nil {
		current.Status, current.Operation, current.Error = "operating", "environment-sync", ""
		err = m.writeRecord(current)
	}
	m.mu.Unlock()
	if err != nil {
		return err
	}
	if err := m.runLifecycleContext(ctx, destination, runtimeServices(destination, "stop")); err != nil {
		return fmt.Errorf("pause destination site: %w", err)
	}
	if run.op.Selection.Theme || run.op.Selection.Plugins || run.op.Selection.Uploads {
		if err := m.syncPhase(ctx, run, "copying files"); err != nil {
			return err
		}
		if err := m.syncSelectedDirectories(ctx, source, destination, run.op.Selection, run.op.OperationID); err != nil {
			return err
		}
	}
	if dumpPath != "" {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := m.syncPhase(ctx, run, "importing database"); err != nil {
			return err
		}
		if err := m.importSyncDatabase(ctx, destination, run.op.Selection, dumpPath); err != nil {
			return err
		}
		if err := m.rewriteSyncURLs(ctx, source, destination, run.op.Selection); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := m.syncPhase(ctx, run, "resuming destination"); err != nil {
		return err
	}
	if err := m.runLifecycleContext(ctx, destination, runtimeServices(destination, "up", "-d", "--no-deps")); err != nil {
		return fmt.Errorf("resume destination site: %w", err)
	}
	if err := m.checkReady(ctx, destination); err != nil {
		return fmt.Errorf("verify resumed destination: %w", err)
	}
	return nil
}

func (m *Manager) syncPhase(ctx context.Context, run *portalSyncRun, phase string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	run.op.Phase = phase
	return m.writeSyncOperation(run.op)
}

func (m *Manager) markSyncMutation(ctx context.Context, run *portalSyncRun) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	run.op.Mutated = true
	return m.writeSyncOperation(run.op)
}

func (m *Manager) verifyMatchingTablePrefixes(ctx context.Context, source, destination record, selection EnvironmentSyncSelection) error {
	sourcePrefix, err := m.siteTablePrefix(ctx, source)
	if err != nil {
		return err
	}
	destinationPrefix, err := m.siteTablePrefix(ctx, destination)
	if err != nil {
		return err
	}
	if sourcePrefix != destinationPrefix {
		return fmt.Errorf("%w: source and destination WordPress table prefixes differ", ErrConflict)
	}
	for _, table := range selection.Tables {
		if !strings.HasPrefix(table, sourcePrefix) {
			return fmt.Errorf("%w: selected table must use the WordPress table prefix", ErrInvalid)
		}
	}
	return nil
}

func (m *Manager) siteTablePrefix(ctx context.Context, rec record) (string, error) {
	args := m.siteComposeArgs(rec, "exec", "-T", "wordpress", "wp", "--path=/var/www/html/public", "config", "get", "table_prefix", "--type=variable")
	output := &boundedOutput{limit: 1024}
	if err := m.runner.Run(ctx, m.engine, args, m.environment(rec, Request{}), output); err != nil {
		return "", fmt.Errorf("inspect WordPress table prefix: %w", err)
	}
	prefix := strings.TrimSpace(output.buffer.String())
	if prefix == "" || strings.Trim(prefix, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_") != "" {
		return "", errors.New("WordPress table prefix is invalid")
	}
	return prefix, nil
}

func (m *Manager) exportSyncDatabase(ctx context.Context, source record, selection EnvironmentSyncSelection, path string) error {
	dump, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer dump.Close()
	log, err := os.OpenFile(filepath.Join(m.root, source.Slug, "sync.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	script := `export MYSQL_PWD="$MARIADB_PASSWORD"; if [ "$#" -gt 0 ]; then exec mariadb-dump --skip-ssl --host=127.0.0.1 --user="$MARIADB_USER" --single-transaction --tables -- "$MARIADB_DATABASE" "$@"; else exec mariadb-dump --skip-ssl --host=127.0.0.1 --user="$MARIADB_USER" --single-transaction --routines --triggers --events -- "$MARIADB_DATABASE"; fi`
	args := m.siteComposeArgs(source, "exec", "-T", "mariadb", "sh", "-c", script, "aeris-sync-dump")
	args = append(args, selection.Tables...)
	runner, ok := m.runner.(splitRunner)
	if !ok {
		_ = log.Close()
		return errors.New("runner cannot separate database export and diagnostics")
	}
	err = runner.RunSplit(ctx, m.engine, args, m.environment(source, Request{}), &limitedWriter{writer: dump, limit: maxSyncDatabase}, log)
	closeErr := errors.Join(dump.Sync(), dump.Close(), log.Close())
	if err != nil || closeErr != nil {
		return fmt.Errorf("export selected source database: %w", errors.Join(err, closeErr))
	}
	return nil
}

func (m *Manager) importSyncDatabase(ctx context.Context, destination record, selection EnvironmentSyncSelection, path string) error {
	dump, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dump.Close()
	log, err := os.OpenFile(filepath.Join(m.root, destination.Slug, "sync.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer log.Close()
	if selection.Database {
		reset := "DROP DATABASE IF EXISTS `wordpress`; CREATE DATABASE `wordpress` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;\n"
		rootScript := `export MYSQL_PWD="$MARIADB_ROOT_PASSWORD"; exec mariadb --skip-ssl --host=127.0.0.1 --user=root`
		if err := m.runSyncInput(ctx, destination, []string{"exec", "-T", "mariadb", "sh", "-c", rootScript}, strings.NewReader(reset), log); err != nil {
			return fmt.Errorf("reset destination database: %w", err)
		}
	}
	importScript := `export MYSQL_PWD="$MARIADB_PASSWORD"; exec mariadb --binary-mode --skip-ssl --host=127.0.0.1 --user="$MARIADB_USER" -- "$MARIADB_DATABASE"`
	if err := m.runSyncInput(ctx, destination, []string{"exec", "-T", "mariadb", "sh", "-c", importScript}, dump, log); err != nil {
		return fmt.Errorf("import selected destination database: %w", err)
	}
	return nil
}

func (m *Manager) runSyncInput(ctx context.Context, rec record, args []string, input io.Reader, output io.Writer) error {
	runner, ok := m.runner.(inputRunner)
	if !ok {
		return errors.New("runner cannot stream database input")
	}
	base := m.siteComposeArgs(rec, args...)
	return runner.RunInput(ctx, m.engine, base, m.environment(rec, Request{}), input, output)
}

func (m *Manager) rewriteSyncURLs(ctx context.Context, source, destination record, selection EnvironmentSyncSelection) error {
	log, err := os.OpenFile(filepath.Join(m.root, destination.Slug, "sync.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer log.Close()
	if source.URL != destination.URL {
		args := []string{"run", "--rm", "--no-deps", "--env", "WP_CLI_CONFIG_PATH=/dev/null", "--entrypoint", "wp", "wordpress",
			"--path=/var/www/html/public", "--skip-plugins", "--skip-themes", "search-replace", source.URL, destination.URL, "--skip-columns=guid", "--precise"}
		if selection.Database {
			args = append(args, "--all-tables-with-prefix")
		} else {
			args = append(args, selection.Tables...)
		}
		if err := m.runSyncCommand(ctx, destination, args, log); err != nil {
			return fmt.Errorf("rewrite serialized WordPress URLs: %w", err)
		}
	}
	for _, option := range []string{"home", "siteurl"} {
		args := []string{"run", "--rm", "--no-deps", "--env", "WP_CLI_CONFIG_PATH=/dev/null", "--entrypoint", "wp", "wordpress",
			"--path=/var/www/html/public", "--skip-plugins", "--skip-themes", "option", "update", option, destination.URL}
		if err := m.runSyncCommand(ctx, destination, args, log); err != nil {
			return fmt.Errorf("preserve destination WordPress URL: %w", err)
		}
	}
	return nil
}

func (m *Manager) runSyncCommand(ctx context.Context, rec record, args []string, output io.Writer) error {
	return m.runner.Run(ctx, m.engine, m.siteComposeArgs(rec, args...), m.environment(rec, Request{}), output)
}

func (m *Manager) siteComposeArgs(rec record, args ...string) []string {
	base := []string{"compose", "-p", rec.Project, "-f", filepath.Join(m.runtimeTemplates(rec), "compose.yaml"), "-f", filepath.Join(m.runtimeTemplates(rec), "compose.dev.yaml")}
	if rec.SyncNetwork != "" {
		base = append(base, "-f", filepath.Join(m.runtimeTemplates(rec), "compose.sync.yaml"))
	}
	return append(base, args...)
}

type syncDirectory struct {
	name   string
	source string
	target string
}

func (m *Manager) syncSelectedDirectories(ctx context.Context, source, destination record, selection EnvironmentSyncSelection, id string) error {
	theme := source.ThemeSlug
	if theme == "" {
		theme = source.Slug
	}
	sourceContent := filepath.Join(m.root, source.Slug, "files", "public", "wp-content")
	return m.syncSelectedDirectoriesFrom(ctx, sourceContent, theme, destination, selection, id)
}

func (m *Manager) syncSelectedDirectoriesFrom(ctx context.Context, sourceContent, theme string, destination record, selection EnvironmentSyncSelection, id string) error {
	destinationTheme := destination.ThemeSlug
	if destinationTheme == "" {
		destinationTheme = destination.Slug
	}
	destinationContent := filepath.Join(m.root, destination.Slug, "files", "public", "wp-content")
	var dirs []syncDirectory
	if selection.Theme {
		dirs = append(dirs, syncDirectory{"theme", filepath.Join(sourceContent, "themes", theme), filepath.Join(destinationContent, "themes", destinationTheme)})
	}
	if selection.Plugins {
		dirs = append(dirs, syncDirectory{"plugins", filepath.Join(sourceContent, "plugins"), filepath.Join(destinationContent, "plugins")})
	}
	if selection.Uploads {
		dirs = append(dirs, syncDirectory{"uploads", filepath.Join(sourceContent, "uploads"), filepath.Join(destinationContent, "uploads")})
	}
	type replacement struct {
		name        string
		destination string
		backup      string
		hadPrevious bool
	}
	var applied []replacement
	budget := &syncCopyBudget{}
	rootFD, err := unix.Open(m.root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open site data root: %w", err)
	}
	root := os.NewFile(uintptr(rootFD), m.root)
	defer root.Close()
	rollback := func() error {
		var rollbackErr error
		for i := len(applied) - 1; i >= 0; i-- {
			item := applied[i]
			if err := os.RemoveAll(item.destination); err != nil {
				rollbackErr = errors.Join(rollbackErr, err)
				continue
			}
			if item.hadPrevious {
				rollbackErr = errors.Join(rollbackErr, os.Rename(item.backup, item.destination))
			}
		}
		return rollbackErr
	}
	for _, item := range dirs {
		if err := ensureRealDirectoryChain(filepath.Join(m.root, destination.Slug), filepath.Dir(item.target)); err != nil {
			return fmt.Errorf("destination %s directory: %w", item.name, err)
		}
		stage := item.target + ".aeris-sync-" + id + ".stage"
		backup := item.target + ".aeris-sync-" + id + ".previous"
		if _, err := os.Lstat(stage); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("sync staging path already exists for %s", item.name)
		}
		if _, err := os.Lstat(backup); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("sync recovery path already exists for %s", item.name)
		}
		sourceRelative, err := filepath.Rel(m.root, item.source)
		if err != nil {
			return err
		}
		sourceDir, err := openSyncDirectoryAt(int(root.Fd()), sourceRelative)
		if err != nil {
			return fmt.Errorf("source %s directory: %w", item.name, err)
		}
		destinationRelative, err := filepath.Rel(m.root, item.target)
		if err != nil {
			sourceDir.Close()
			return err
		}
		destinationDir, destinationErr := openSyncDirectoryAt(int(root.Fd()), destinationRelative)
		if errors.Is(destinationErr, os.ErrNotExist) {
			destinationDir = nil
		} else if destinationErr != nil {
			sourceDir.Close()
			return fmt.Errorf("open destination %s directory: %w", item.name, destinationErr)
		}
		copyErr := copySyncTree(sourceDir, destinationDir, stage, budget, item.name == "theme")
		closeErr := errors.Join(sourceDir.Close(), closeSyncFile(destinationDir))
		if err := errors.Join(copyErr, closeErr); err != nil {
			_ = os.RemoveAll(stage)
			return fmt.Errorf("stage %s: %w", item.name, errors.Join(err, rollback()))
		}
		targetInfo, targetErr := os.Lstat(item.target)
		hadPrevious := targetErr == nil
		if targetErr != nil && !errors.Is(targetErr, os.ErrNotExist) {
			_ = os.RemoveAll(stage)
			return errors.Join(targetErr, rollback())
		}
		if hadPrevious && (!targetInfo.IsDir() || targetInfo.Mode()&os.ModeSymlink != 0) {
			_ = os.RemoveAll(stage)
			return errors.Join(fmt.Errorf("destination %s is not a real directory", item.name), rollback())
		}
		if hadPrevious {
			if err := os.Rename(item.target, backup); err != nil {
				_ = os.RemoveAll(stage)
				return errors.Join(err, rollback())
			}
		}
		if err := os.Rename(stage, item.target); err != nil {
			if hadPrevious {
				err = errors.Join(err, os.Rename(backup, item.target))
			}
			_ = os.RemoveAll(stage)
			return errors.Join(err, rollback())
		}
		applied = append(applied, replacement{item.name, item.target, backup, hadPrevious})
	}
	for _, item := range applied {
		destinationRelative := strings.TrimPrefix(item.destination, filepath.Join(m.root, destination.Slug, "files"))
		destinationRelative = filepath.ToSlash(destinationRelative)
		uid, gid := m.runtimeIDs(destination)
		chownArgs := []string{"run", "--rm", "--no-deps", "--user", "0", "--entrypoint", "chown", "wordpress", "-R",
			uid + ":" + gid, "/var/www/html" + destinationRelative}
		if err := m.runSyncCommand(ctx, destination, chownArgs, io.Discard); err != nil {
			return fmt.Errorf("set destination %s ownership: %w", item.name, errors.Join(err, rollback()))
		}
	}
	for _, item := range applied {
		if item.hadPrevious {
			if err := os.RemoveAll(item.backup); err != nil {
				return err
			}
		}
	}
	return nil
}

func ensureRealDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("path is not a real directory")
	}
	return nil
}

func ensureRealDirectoryChain(base, target string) error {
	if err := ensureRealDirectory(base); err != nil {
		return err
	}
	relative, err := filepath.Rel(base, target)
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return errors.New("path is outside the site directory")
	}
	current := base
	for _, part := range strings.Split(relative, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		if err := ensureRealDirectory(current); err != nil {
			return err
		}
	}
	return nil
}

type syncCopyBudget struct {
	bytes   int64
	entries int
}

type limitedWriter struct {
	writer io.Writer
	limit  int64
	wrote  int64
}

func (w *limitedWriter) Write(data []byte) (int, error) {
	if int64(len(data)) > w.limit-w.wrote {
		return 0, errors.New("source database exceeds the sync size limit")
	}
	n, err := w.writer.Write(data)
	w.wrote += int64(n)
	return n, err
}

func openSyncDirectoryAt(rootFD int, relative string) (*os.File, error) {
	relative = filepath.Clean(relative)
	if relative == "." || filepath.IsAbs(relative) || relative == ".." ||
		strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return nil, errors.New("sync directory path is outside the site data root")
	}
	fd, err := unix.Dup(rootFD)
	if err != nil {
		return nil, err
	}
	for _, part := range strings.Split(relative, string(filepath.Separator)) {
		next, openErr := unix.Openat(fd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		unix.Close(fd)
		if openErr != nil {
			return nil, openErr
		}
		fd = next
	}
	return os.NewFile(uintptr(fd), relative), nil
}

func closeSyncFile(file *os.File) error {
	if file == nil {
		return nil
	}
	return file.Close()
}

func copySyncTree(source, preserve *os.File, destination string, budget *syncCopyBudget, theme bool) error {
	sourceInfo, err := source.Stat()
	if err != nil {
		return err
	}
	if err := os.Mkdir(destination, 0700); err != nil {
		return err
	}
	if err := copySyncDirectory(source, destination, "", budget, theme, true); err != nil {
		return err
	}
	if preserve != nil {
		scanned := 0
		if err := preserveSyncEntries(preserve, destination, "", budget, theme, &scanned); err != nil {
			return err
		}
	}
	return os.Chmod(destination, sourceInfo.Mode().Perm()&^0002)
}

func copySyncDirectory(source *os.File, destination, relative string, budget *syncCopyBudget, theme, filter bool) error {
	before, err := source.Stat()
	if err != nil {
		return err
	}
	for {
		entries, readErr := source.ReadDir(128)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return readErr
		}
		for _, entry := range entries {
			name := entry.Name()
			childRelative := filepath.Join(relative, name)
			if filter && (protectedSyncName(name) || excludedThemeCacheConfig(childRelative, theme)) {
				continue
			}
			if err := countSyncEntry(budget); err != nil {
				return err
			}
			input, info, err := openSyncEntry(int(source.Fd()), name)
			if err != nil {
				return err
			}
			target := filepath.Join(destination, name)
			if info.IsDir() {
				err = os.Mkdir(target, 0700)
				if err == nil {
					err = copySyncDirectory(input, target, childRelative, budget, theme, filter)
				}
				err = errors.Join(err, input.Close())
				if err == nil {
					err = os.Chmod(target, info.Mode().Perm()&^0002)
				}
			} else if info.Mode().IsRegular() {
				err = copySyncFile(input, target, info, budget)
			} else {
				err = errors.New("selected data contains a non-regular file")
				err = errors.Join(err, input.Close())
			}
			if err != nil {
				return err
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
	}
	after, err := source.Stat()
	if err != nil || !before.ModTime().Equal(after.ModTime()) {
		return errors.Join(errors.New("selected data directory changed during copy"), err)
	}
	return nil
}

func preserveSyncEntries(source *os.File, destination, relative string, budget *syncCopyBudget, theme bool, scanned *int) error {
	for {
		entries, readErr := source.ReadDir(128)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return readErr
		}
		for _, entry := range entries {
			*scanned++
			if *scanned > maxSyncFileEntries {
				return errors.New("destination data exceeds the file entry limit")
			}
			name := entry.Name()
			childRelative := filepath.Join(relative, name)
			if excludedThemeCacheConfig(childRelative, theme) {
				continue
			}
			target := filepath.Join(destination, childRelative)
			if protectedSyncName(name) {
				if err := ensureSyncStageParent(destination, filepath.Dir(target)); err != nil {
					return err
				}
				if err := copySyncNode(int(source.Fd()), name, target, budget); err != nil {
					return err
				}
				continue
			}
			var stat unix.Stat_t
			if err := unix.Fstatat(int(source.Fd()), name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return err
			}
			if stat.Mode&unix.S_IFMT != unix.S_IFDIR {
				continue
			}
			child, _, err := openSyncEntry(int(source.Fd()), name)
			if err != nil {
				return err
			}
			err = preserveSyncEntries(child, destination, childRelative, budget, theme, scanned)
			err = errors.Join(err, child.Close())
			if err != nil {
				return err
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
	}
}

func ensureSyncStageParent(root, target string) error {
	relative, err := filepath.Rel(root, target)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return errors.New("preserved path is outside the sync stage")
	}
	if relative == "." {
		return nil
	}
	parts := strings.Split(relative, string(filepath.Separator))
	current := root
	for _, part := range parts {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			if err := os.Mkdir(current, 0700); err != nil {
				return err
			}
			continue
		}
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.Join(errors.New("preserved path conflicts with selected source data"), err)
		}
	}
	return nil
}

func protectedSyncName(name string) bool {
	return name == ".env" || strings.HasPrefix(name, ".env.") ||
		name == ".git" || name == ".meros-sync" || name == "auth.json"
}

func excludedThemeCacheConfig(relative string, theme bool) bool {
	return theme && filepath.ToSlash(relative) == "bootstrap/cache/config.php"
}

func countSyncEntry(budget *syncCopyBudget) error {
	budget.entries++
	if budget.entries > maxSyncFileEntries {
		return errors.New("selected data exceeds the file entry limit")
	}
	return nil
}

func openSyncEntry(parent int, name string) (*os.File, os.FileInfo, error) {
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open selected data entry without following links: %w", err)
	}
	file := os.NewFile(uintptr(fd), name)
	info, err := file.Stat()
	if err != nil {
		return nil, nil, errors.Join(err, file.Close())
	}
	return file, info, nil
}

func copySyncFile(input *os.File, target string, info os.FileInfo, budget *syncCopyBudget) error {
	if !info.Mode().IsRegular() {
		return errors.Join(errors.New("selected data contains a non-regular file"), input.Close())
	}
	if info.Size() > maxSyncFileBytes-budget.bytes {
		return errors.Join(errors.New("selected data exceeds the size limit"), input.Close())
	}
	budget.bytes += info.Size()
	output, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm()&^0002)
	if err != nil {
		return errors.Join(err, input.Close())
	}
	copied, copyErr := io.Copy(output, io.LimitReader(input, info.Size()+1))
	after, statErr := input.Stat()
	if copyErr == nil && (copied != info.Size() || statErr != nil || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime())) {
		copyErr = errors.New("selected data file changed during copy")
	}
	return errors.Join(copyErr, statErr, input.Close(), output.Sync(), output.Close())
}

func copySyncNode(parent int, name, target string, budget *syncCopyBudget) error {
	if err := countSyncEntry(budget); err != nil {
		return err
	}
	input, info, err := openSyncEntry(parent, name)
	if err != nil {
		return err
	}
	if info.IsDir() {
		if err := os.Mkdir(target, 0700); err != nil {
			return errors.Join(err, input.Close())
		}
		err = copySyncDirectory(input, target, "", budget, false, false)
		err = errors.Join(err, input.Close())
		if err == nil {
			err = os.Chmod(target, info.Mode().Perm()&^0002)
		}
		return err
	}
	return copySyncFile(input, target, info, budget)
}

func removeSyncFile(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (m *Manager) recoverPortalSyncs() error {
	info, err := os.Lstat(m.syncOperationDir())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return errors.New("sync operation directory must be private and real")
	}
	entries, err := os.ReadDir(m.syncOperationDir())
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".json")
		if err := m.migrateLegacySyncOperation(id); err != nil {
			return err
		}
		op, err := m.readSyncOperation(id)
		if err != nil {
			return fmt.Errorf("read environment sync journal %s: %w", id, err)
		}
		if op.State == "queued" || op.State == "running" {
			message := "Worker restarted during environment synchronization; data work was not retried. Inspect the destination and its safety backup."
			op.State, op.Error, op.SSHRestored = "failed", &message, true
			if err := m.writeSyncOperation(op); err != nil {
				return err
			}
		}
		if op.State == "failed" && !op.Resolved && op.Mutated {
			rec, readErr := m.lifecycleRecord(op.DestinationSlug)
			if readErr != nil {
				return fmt.Errorf("read interrupted sync destination: %w", readErr)
			}
			message := "Environment synchronization failed or was interrupted; inspect the destination and its safety backup."
			rec.Status, rec.Operation, rec.Error = "failed", "environment-sync", message
			if err := errors.Join(m.runLifecycle(rec, runtimeServices(rec, "stop")), m.writeRecord(rec)); err != nil {
				return fmt.Errorf("fence interrupted sync destination: %w", err)
			}
		}
		if !op.Resolved && (op.State == "failed" || (op.Mode == "distributed" && op.State == "succeeded")) {
			if _, exists := m.syncRuns[op.Root]; exists {
				return fmt.Errorf("multiple unresolved synchronization fences for %s", op.Root)
			}
			m.syncRuns[op.Root] = &portalSyncRun{op: op}
		}
		if err := errors.Join(removeSyncFile(m.syncOperationPath(id, ".key")), removeSyncFile(m.syncOperationPath(id, ".known_hosts"))); err != nil {
			return fmt.Errorf("remove legacy sync identity material: %w", err)
		}
		work := m.syncOperationPath(id, ".work")
		if err := os.RemoveAll(work); err != nil {
			return err
		}
		if op.Mode == "distributed" {
			if err := os.RemoveAll(m.syncOperationPath(id, ".export-work")); err != nil {
				return err
			}
			if err := os.RemoveAll(m.syncOperationPath(id, ".import-work")); err != nil {
				return err
			}
			if err := removeSyncFile(m.syncOperationPath(id, ".incoming")); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *Manager) migrateLegacySyncOperation(id string) error {
	path := m.syncOperationPath(id, ".json")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 64<<10 {
		return errors.New("invalid legacy environment sync journal")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if _, current := fields["selection"]; current {
		return nil
	}
	var legacy struct {
		OperationID         string  `json:"operation_id"`
		State               string  `json:"state"`
		Error               *string `json:"error"`
		SSHRestored         bool    `json:"ssh_restored"`
		Root                string  `json:"root"`
		Source              string  `json:"source"`
		Destination         string  `json:"destination"`
		SourceSlug          string  `json:"source_slug"`
		DestinationSlug     string  `json:"destination_slug"`
		CancelRequested     bool    `json:"cancel_requested"`
		CanceledBeforeStart bool    `json:"canceled_before_start"`
	}
	if err := json.Unmarshal(data, &legacy); err != nil || legacy.OperationID != strings.ToLower(id) ||
		!slugPattern.MatchString(legacy.Root) || !validEnvironment(legacy.Source) ||
		!validEnvironment(legacy.Destination) || legacy.Source == legacy.Destination {
		return errors.New("invalid legacy environment sync journal; inspect worker state before upgrade recovery")
	}
	state := legacy.State
	if state != "succeeded" {
		state = "failed"
	}
	message := legacy.Error
	if state == "failed" {
		message = stringPointer("Legacy environment synchronization was not resumed after upgrade. Inspect the destination and its safety backup before releasing the group.")
	}
	op := portalSyncOperation{
		EnvironmentSyncStatus: EnvironmentSyncStatus{OperationID: strings.ToLower(id), State: state, Error: message, SSHRestored: legacy.SSHRestored},
		Root:                  legacy.Root, Source: legacy.Source, Destination: legacy.Destination,
		SourceSlug: legacy.SourceSlug, DestinationSlug: legacy.DestinationSlug,
		CancelRequested: legacy.CancelRequested, CanceledBeforeStart: legacy.CanceledBeforeStart,
		Mutated:  state == "failed" && !legacy.CanceledBeforeStart,
		Resolved: legacy.CanceledBeforeStart || state == "succeeded", Legacy: true,
	}
	if err := m.writeSyncOperation(op); err != nil {
		return err
	}
	return errors.Join(removeSyncFile(m.syncOperationPath(id, ".key")), removeSyncFile(m.syncOperationPath(id, ".known_hosts")))
}
