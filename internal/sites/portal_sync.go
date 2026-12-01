package sites

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

var operationIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

type EnvironmentSyncRequest struct {
	OperationID  string `json:"operation_id"`
	Source       string `json:"source"`
	Destination  string `json:"destination"`
	PrivateKey   string `json:"private_key"`
	TemporarySSH bool   `json:"temporary_ssh"`
}

type EnvironmentSyncCancelRequest struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
}

type EnvironmentSyncStatus struct {
	OperationID string  `json:"operation_id"`
	State       string  `json:"state"`
	Error       *string `json:"error"`
	SSHRestored bool    `json:"ssh_restored"`
}

type portalSyncOperation struct {
	EnvironmentSyncStatus
	Root            string   `json:"root"`
	Source          string   `json:"source"`
	Destination     string   `json:"destination"`
	SourceSlug      string   `json:"source_slug"`
	DestinationSlug string   `json:"destination_slug"`
	Temporary       []string `json:"temporary,omitempty"`
	Phase           string   `json:"phase,omitempty"`
	// Written before starting SSH, so recovery also covers a crash during build.
	SourceTouched          bool `json:"source_touched,omitempty"`
	SourceCleanupUncertain bool `json:"source_cleanup_uncertain,omitempty"`
	CancelRequested        bool `json:"cancel_requested,omitempty"`
	CanceledBeforeStart    bool `json:"canceled_before_start,omitempty"`
}

type portalSyncRun struct {
	op     portalSyncOperation
	cancel context.CancelFunc
}

func groupRoot(rec record) string {
	if rec.SourceSiteSlug != "" {
		return rec.SourceSiteSlug
	}
	return rec.Slug
}

func (m *Manager) syncConflictLocked(rec record) error {
	if _, exists := m.syncRuns[groupRoot(rec)]; exists {
		return fmt.Errorf("%w: environment synchronization or SSH recovery is in progress", ErrConflict)
	}
	return nil
}

func (m *Manager) cancelSyncLocked(rec record) {
	run := m.syncRuns[groupRoot(rec)]
	if run != nil && (run.op.SourceSlug == rec.Slug || run.op.DestinationSlug == rec.Slug) && run.cancel != nil {
		run.cancel()
	}
}

func validEnvironment(value string) bool {
	return value == "development" || value == "staging" || value == "production"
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
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 16384 {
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
	if op.CanceledBeforeStart {
		if !op.CancelRequested || op.State != "failed" || !op.SSHRestored || op.Error == nil || *op.Error == "" ||
			op.SourceSlug != "" || op.DestinationSlug != "" || op.SourceTouched || len(op.Temporary) != 0 {
			return op, errors.New("invalid sync cancellation tombstone")
		}
	} else if !slugPattern.MatchString(op.SourceSlug) || !slugPattern.MatchString(op.DestinationSlug) {
		return op, errors.New("invalid sync operation endpoints")
	}
	for _, slug := range op.Temporary {
		if slug != op.SourceSlug && slug != op.DestinationSlug {
			return op, errors.New("invalid temporary SSH endpoint")
		}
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
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("sync operation directory must be private and real")
	}
	file, err := os.CreateTemp(dir, ".operation-*")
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
	return op.EnvironmentSyncStatus, nil
}

// CancelEnvironmentSync fences delayed submissions under the same mutex and
// durable ledger as StartEnvironmentSync. A 200 response may still be queued
// or running while native cancellation/restoration completes; poll GET.
func (m *Manager) CancelEnvironmentSync(root, id string, req EnvironmentSyncCancelRequest) (EnvironmentSyncStatus, error) {
	if !operationIDPattern.MatchString(id) || !validEnvironment(req.Source) ||
		!validEnvironment(req.Destination) || req.Source == req.Destination {
		return EnvironmentSyncStatus{}, fmt.Errorf("%w: UUID and distinct managed environments are required", ErrInvalid)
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
		if rec.SourceSiteSlug != "" || (rec.Environment != "" && rec.Environment != "development") {
			return EnvironmentSyncStatus{}, fmt.Errorf("%w: development root required", ErrInvalid)
		}
		// No endpoint readiness, enrollment, or private identity is needed:
		// cancellation must also fence submissions before provisioning finishes.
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
	if op.Root != root || op.Source != req.Source || op.Destination != req.Destination {
		return EnvironmentSyncStatus{}, fmt.Errorf("%w: operation_id belongs to another synchronization", ErrConflict)
	}
	if op.State == "succeeded" || op.State == "failed" {
		return op.EnvironmentSyncStatus, nil
	}
	op.CancelRequested = true
	if err := m.writeSyncOperation(op); err != nil {
		return EnvironmentSyncStatus{}, err
	}
	if run := m.syncRuns[root]; run != nil && run.op.OperationID == id && run.cancel != nil {
		run.op.CancelRequested = true
		run.cancel()
		return op.EnvironmentSyncStatus, nil
	}
	// If only a pending journal remains, clean up without ever resubmitting
	// data work. The cancellation intent was committed before these effects.
	restoreErr := m.restorePortalSSH(&op, true)
	cleanupErr := errors.Join(removeSyncFile(m.syncOperationPath(id, ".key")), removeSyncFile(m.syncOperationPath(id, ".known_hosts")))
	op.State, op.SSHRestored = "failed", restoreErr == nil && cleanupErr == nil
	message := "Environment synchronization was canceled; it was not retried."
	if !op.SSHRestored {
		message = "Environment synchronization was canceled; SSH restoration is uncertain. Inspect the worker and retry restore."
	}
	op.Error = &message
	if err := m.writeSyncOperation(op); err != nil {
		return EnvironmentSyncStatus{}, err
	}
	if !op.SSHRestored {
		m.syncRuns[root] = &portalSyncRun{op: op}
	}
	return op.EnvironmentSyncStatus, nil
}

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
	if op.State == "queued" || op.State == "running" {
		return EnvironmentSyncStatus{}, fmt.Errorf("%w: synchronization is still active", ErrConflict)
	}
	if op.SSHRestored {
		return op.EnvironmentSyncStatus, nil
	}
	if run := m.syncRuns[root]; run != nil && (run.cancel != nil || run.op.OperationID != op.OperationID) {
		return EnvironmentSyncStatus{}, fmt.Errorf("%w: another synchronization is active", ErrConflict)
	}
	restoreErr := m.restorePortalSSH(&op, false)
	cleanupErr := errors.Join(removeSyncFile(m.syncOperationPath(id, ".key")), removeSyncFile(m.syncOperationPath(id, ".known_hosts")))
	// Restore-only never restarts an explicitly enabled endpoint. Verify any
	// non-temporary endpoint whose source-session cleanup may have failed.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, slug := range []string{op.SourceSlug, op.DestinationSlug} {
		temporary := false
		for _, candidate := range op.Temporary {
			temporary = temporary || slug == candidate
		}
		if temporary {
			continue
		}
		rec, err := m.lifecycleRecord(slug)
		if err == nil && slug == op.SourceSlug && op.SourceCleanupUncertain {
			if rec.SSH.State == "" || rec.SSH.State == "disabled" {
				op.SourceCleanupUncertain = false
			} else {
				err = errors.New("disable source SSH to terminate uncertain source sessions")
			}
		}
		if err == nil && rec.SSH.State == "enabled" {
			output := &boundedOutput{limit: 4096}
			err = m.runSSHContext(ctx, rec, []string{"ps", "--status", "running", "--services", "ssh"}, output)
			if err == nil && strings.TrimSpace(output.buffer.String()) != "ssh" {
				err = errors.New("explicit SSH endpoint unavailable")
			}
		} else if err == nil && rec.SSH.State != "" && rec.SSH.State != "disabled" {
			err = errors.New("explicit SSH state uncertain")
		}
		restoreErr = errors.Join(restoreErr, err)
	}
	op.State, op.SSHRestored = "failed", restoreErr == nil && cleanupErr == nil
	if restoreErr != nil || cleanupErr != nil {
		message := "SSH restoration is still uncertain; inspect the worker and retry restore. Data synchronization was not rerun."
		if op.SourceCleanupUncertain {
			message = "SSH restoration is uncertain; disable source SSH before retrying restore. Data synchronization was not rerun."
		}
		op.Error = &message
	} else {
		message := "SSH restoration completed. The failed data synchronization was not rerun."
		op.Error = &message
	}
	if err := m.writeSyncOperation(op); err != nil {
		return EnvironmentSyncStatus{}, err
	}
	if restoreErr == nil && cleanupErr == nil {
		delete(m.syncRuns, root)
	} else {
		m.syncRuns[root] = &portalSyncRun{op: op}
	}
	return op.EnvironmentSyncStatus, nil
}

func (m *Manager) StartEnvironmentSync(rootSlug string, req EnvironmentSyncRequest) (EnvironmentSyncStatus, error) {
	if !operationIDPattern.MatchString(req.OperationID) || !validEnvironment(req.Source) ||
		!validEnvironment(req.Destination) || req.Source == req.Destination {
		return EnvironmentSyncStatus{}, fmt.Errorf("%w: UUID and distinct managed environments are required", ErrInvalid)
	}
	req.OperationID = strings.ToLower(req.OperationID)
	m.mu.Lock()
	defer m.mu.Unlock()
	prior, err := m.readSyncOperation(req.OperationID)
	if err == nil {
		if prior.Root != rootSlug || prior.Source != req.Source || prior.Destination != req.Destination {
			return EnvironmentSyncStatus{}, fmt.Errorf("%w: operation_id already belongs to another synchronization", ErrConflict)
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
	if root.SourceSiteSlug != "" || (root.Environment != "" && root.Environment != "development") {
		return EnvironmentSyncStatus{}, fmt.Errorf("%w: development root required", ErrInvalid)
	}
	if err := m.syncConflictLocked(root); err != nil {
		return EnvironmentSyncStatus{}, err
	}
	all, err := m.listLocked()
	if err != nil {
		return EnvironmentSyncStatus{}, err
	}
	members := map[string]record{}
	for _, site := range all {
		if site.Slug != rootSlug && site.SourceSiteSlug != rootSlug {
			continue
		}
		rec, err := m.lifecycleRecord(site.Slug)
		if err != nil {
			return EnvironmentSyncStatus{}, err
		}
		env := rec.Environment
		if env == "" && rec.Slug == rootSlug {
			env = "development"
		}
		if _, exists := members[env]; exists {
			return EnvironmentSyncStatus{}, fmt.Errorf("%w: duplicate managed environment", ErrConflict)
		}
		members[env] = rec
	}
	source, sourceExists := members[req.Source]
	destination, destinationExists := members[req.Destination]
	if !sourceExists || !destinationExists {
		return EnvironmentSyncStatus{}, fmt.Errorf("%w: environment is not in this group", ErrInvalid)
	}
	for _, rec := range []record{source, destination} {
		if rec.Status != "ready" || !rec.SyncConfigured || root.SyncNetwork == "" || rec.SyncNetwork != root.SyncNetwork || rec.SSH.HostKey == "" {
			return EnvironmentSyncStatus{}, fmt.Errorf("%w: ready endpoints with managed environment configuration required", ErrConflict)
		}
		if rec.SSH.State != "" && rec.SSH.State != "disabled" && rec.SSH.State != "enabled" {
			return EnvironmentSyncStatus{}, fmt.Errorf("%w: resolve interrupted SSH configuration first", ErrConflict)
		}
		if rec.SSH.State != "enabled" && !req.TemporarySSH {
			return EnvironmentSyncStatus{}, fmt.Errorf("%w: both SSH endpoints must be enabled or temporary_ssh consent supplied", ErrConflict)
		}
	}
	if len(req.PrivateKey) > 16384 {
		return EnvironmentSyncStatus{}, fmt.Errorf("%w: invalid automation private key", ErrInvalid)
	}
	block, rest := pem.Decode([]byte(req.PrivateKey))
	if block == nil || block.Type != "OPENSSH PRIVATE KEY" || len(bytes.TrimSpace(rest)) != 0 {
		return EnvironmentSyncStatus{}, fmt.Errorf("%w: OpenSSH Ed25519 private key required", ErrInvalid)
	}
	raw, err := ssh.ParseRawPrivateKey([]byte(req.PrivateKey))
	if err != nil {
		return EnvironmentSyncStatus{}, fmt.Errorf("%w: invalid automation private key", ErrInvalid)
	}
	if _, ok := raw.(*ed25519.PrivateKey); !ok {
		return EnvironmentSyncStatus{}, fmt.Errorf("%w: Ed25519 private key required", ErrInvalid)
	}
	signer, err := ssh.NewSignerFromKey(raw)
	if err != nil || source.SSH.AutomationKey == "" ||
		strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))) != source.SSH.AutomationKey {
		return EnvironmentSyncStatus{}, fmt.Errorf("%w: automation key does not match the source", ErrInvalid)
	}
	op := portalSyncOperation{
		EnvironmentSyncStatus: EnvironmentSyncStatus{OperationID: req.OperationID, State: "queued", SSHRestored: true},
		Root:                  rootSlug, Source: req.Source, Destination: req.Destination, SourceSlug: source.Slug, DestinationSlug: destination.Slug,
		Phase: "preparation",
	}
	for _, rec := range []record{source, destination} {
		if rec.SSH.State != "enabled" {
			op.Temporary = append(op.Temporary, rec.Slug)
			op.SSHRestored = false
		}
	}
	if err := m.writeSyncOperation(op); err != nil {
		return EnvironmentSyncStatus{}, err
	}
	ctx, cancel := context.WithTimeout(m.ctx, 30*time.Minute)
	run := &portalSyncRun{op: op, cancel: cancel}
	m.syncRuns[rootSlug] = run
	m.jobs.Add(1)
	go m.runPortalSync(ctx, run, []byte(req.PrivateKey))
	return op.EnvironmentSyncStatus, nil
}

func (m *Manager) enableSyncEndpoint(ctx context.Context, slug string) error {
	m.mu.Lock()
	if err := ctx.Err(); err != nil {
		m.mu.Unlock()
		return err
	}
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	if rec.SSH.State == "enabled" {
		m.mu.Unlock()
		output := &boundedOutput{limit: 4096}
		if err := m.runSSHContext(ctx, rec, []string{"ps", "--status", "running", "--services", "ssh"}, output); err != nil {
			return err
		}
		if strings.TrimSpace(output.buffer.String()) != "ssh" {
			return errors.New("SSH endpoint is not available")
		}
		return nil
	}
	existing, err := m.listLocked()
	if err != nil {
		m.mu.Unlock()
		return err
	}
	reserved, err := m.reservedPorts(existing)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	port, err := chooseSSHPort(reserved, m.sshBind)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	keys, fps, err := m.userSSHKeys(rec)
	if err == nil {
		keys, fps, err = m.authorizedSSHKeys(rec, keys, fps)
	}
	if err == nil {
		err = writePrivateFile(filepath.Join(m.root, slug, "ssh", "authorized_keys"), keys)
	}
	if err != nil {
		m.mu.Unlock()
		return err
	}
	rec.SSH.Port, rec.SSH.Fingerprints, rec.SSH.State = port, fps, "updating"
	err = m.writeRecord(rec)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	// Image builds and SSH startup must not hold the API/state mutex.
	if err := m.startSSHContext(ctx, rec); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	current, err := m.lifecycleRecord(slug)
	if err != nil {
		return err
	}
	if current.SSH.State != "updating" {
		return errors.New("SSH was disabled during synchronization")
	}
	current.SSH.State = "enabled"
	return m.writeRecord(current)
}

func (m *Manager) runPortalSync(ctx context.Context, run *portalSyncRun, private []byte) {
	defer m.jobs.Done()
	defer run.cancel()
	keyPath := m.syncOperationPath(run.op.OperationID, ".key")
	hostsPath := m.syncOperationPath(run.op.OperationID, ".known_hosts")
	var operationErr error
	defer func() {
		for i := range private {
			private[i] = 0
		}
		cleanupErr := errors.Join(removeSyncFile(keyPath), removeSyncFile(hostsPath))
		m.finishPortalSync(run, operationErr, cleanupErr)
	}()
	m.mu.Lock()
	run.op.State = "running"
	operationErr = m.writeSyncOperation(run.op)
	m.mu.Unlock()
	if operationErr != nil {
		return
	}
	if operationErr = ctx.Err(); operationErr != nil {
		return
	}
	keyFile, err := os.OpenFile(keyPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		operationErr = err
		return
	}
	_, writeErr := keyFile.Write(private)
	operationErr = errors.Join(writeErr, keyFile.Close())
	if operationErr != nil {
		return
	}
	for i := range private {
		private[i] = 0
	}
	m.mu.Lock()
	run.op.SourceTouched = true
	run.op.Phase = "SSH preparation"
	operationErr = m.writeSyncOperation(run.op)
	m.mu.Unlock()
	if operationErr != nil {
		return
	}
	for _, slug := range []string{run.op.SourceSlug, run.op.DestinationSlug} {
		if operationErr = m.enableSyncEndpoint(ctx, slug); operationErr != nil {
			return
		}
	}
	m.mu.Lock()
	source, err := m.lifecycleRecord(run.op.SourceSlug)
	if err == nil {
		run.op.Phase = "remote synchronization"
		err = m.writeSyncOperation(run.op)
	}
	m.mu.Unlock()
	if err != nil {
		operationErr = err
		return
	}
	address := m.sshBind
	if address == "0.0.0.0" {
		address = "127.0.0.1"
	}
	if address == "::" {
		address = "::1"
	}
	knownHost := "[" + address + "]:" + strconv.Itoa(source.SSH.Port)
	if operationErr = writePrivateFile(hostsPath, []byte(knownHost+" "+source.SSH.HostKey+"\n")); operationErr != nil {
		return
	}
	command := "wp --path=/var/www/html/public meros:env sync " + run.op.Source + " " + run.op.Destination + " --yes"
	args := []string{"-T", "-F", "/dev/null", "-i", keyPath,
		"-o", "BatchMode=yes", "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none",
		"-o", "StrictHostKeyChecking=yes", "-o", "UserKnownHostsFile=" + hostsPath,
		"-o", "GlobalKnownHostsFile=/dev/null", "-o", "ConnectTimeout=15",
		"-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=3",
		"-p", strconv.Itoa(source.SSH.Port), "www-data@" + address, command}
	operationErr = m.runner.Run(ctx, "ssh", args, os.Environ(), io.Discard)
	if ctx.Err() != nil {
		operationErr = ctx.Err()
	}
}

func removeSyncFile(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Cleanup uses an independent deadline: request/worker cancellation must not
// prevent stopping temporary SSH endpoints and the source's remote process.
func (m *Manager) restorePortalSSH(op *portalSyncOperation, interrupt bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var result error
	for _, slug := range op.Temporary {
		rec, err := m.lifecycleRecord(slug)
		if err != nil {
			result = errors.Join(result, err)
			continue
		}
		// Always remove, even after DELETE or an interrupted startup, since an
		// in-flight compose invocation may have created a listener afterward.
		if err := m.runSSHContext(ctx, rec, []string{"rm", "-s", "-f", "ssh"}, io.Discard); err != nil {
			result = errors.Join(result, err)
			continue
		}
		rec.SSH.State, rec.SSH.Port, rec.SSH.PreviousPort, rec.SSH.Fingerprints = "disabled", 0, 0, nil
		result = errors.Join(result, removeSyncFile(filepath.Join(m.root, slug, "ssh", "authorized_keys")), m.writeRecord(rec))
	}
	if interrupt && op.SourceTouched {
		temporary := false
		for _, slug := range op.Temporary {
			temporary = temporary || slug == op.SourceSlug
		}
		if !temporary {
			rec, err := m.lifecycleRecord(op.SourceSlug)
			if err == nil {
				err = m.runSSHContext(ctx, rec, []string{"rm", "-s", "-f", "ssh"}, io.Discard)
				if err == nil && rec.SSH.State == "enabled" {
					err = m.startSSHContext(ctx, rec)
				}
			}
			op.SourceCleanupUncertain = err != nil
			result = errors.Join(result, err)
		}
	}
	return result
}

func (m *Manager) finishPortalSync(run *portalSyncRun, operationErr, cleanupErr error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if run.op.CancelRequested && operationErr == nil {
		operationErr = context.Canceled
	}
	restoreErr := m.restorePortalSSH(&run.op, operationErr != nil)
	run.op.SSHRestored = restoreErr == nil && cleanupErr == nil
	run.op.State = "succeeded"
	if operationErr != nil || cleanupErr != nil || restoreErr != nil {
		run.op.State = "failed"
		message := "Environment synchronization failed during " + run.op.Phase + "; it was not retried."
		if errors.Is(operationErr, context.Canceled) {
			message = "Environment synchronization was canceled; it was not retried."
		}
		if errors.Is(operationErr, context.DeadlineExceeded) {
			message = "Environment synchronization timed out; it was not retried."
		}
		if restoreErr != nil {
			message = "Environment synchronization failed; SSH restoration is uncertain. Inspect the worker and retry restore."
			if run.op.SourceCleanupUncertain {
				message = "Environment synchronization failed; source-session termination is uncertain. Disable source SSH, then retry restore."
			}
		}
		if cleanupErr != nil {
			message = "Environment synchronization failed; ephemeral identity cleanup requires worker inspection."
		}
		run.op.Error = &message
	}
	if err := m.writeSyncOperation(run.op); err != nil {
		// Keep the group blocked if its terminal state cannot be committed.
		run.cancel = nil
		return
	}
	if restoreErr == nil && cleanupErr == nil {
		delete(m.syncRuns, run.op.Root)
	} else {
		run.cancel = nil
	}
}

func (m *Manager) recoverPortalSyncs() error {
	info, err := os.Lstat(m.syncOperationDir())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("sync operation directory must be private and real")
	}
	entries, err := os.ReadDir(m.syncOperationDir())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".json")
		op, err := m.readSyncOperation(id)
		if err != nil {
			return err
		}
		cleanupErr := errors.Join(removeSyncFile(m.syncOperationPath(id, ".key")), removeSyncFile(m.syncOperationPath(id, ".known_hosts")))
		if op.State != "queued" && op.State != "running" && op.SSHRestored && cleanupErr == nil {
			continue
		}
		restoreErr := m.restorePortalSSH(&op, true)
		op.State, op.SSHRestored = "failed", restoreErr == nil && cleanupErr == nil
		message := "Worker interrupted environment synchronization; it was not retried."
		if restoreErr != nil {
			message += " SSH restoration is uncertain; inspect the worker."
		}
		if cleanupErr != nil {
			message += " Ephemeral identity cleanup requires worker inspection."
		}
		op.Error = &message
		if err := m.writeSyncOperation(op); err != nil {
			return err
		}
		if restoreErr != nil || cleanupErr != nil {
			m.syncRuns[op.Root] = &portalSyncRun{op: op}
		}
	}
	return nil
}
