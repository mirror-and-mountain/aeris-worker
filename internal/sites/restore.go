package sites

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mirror-and-mountain/aeris-worker/internal/apps"
	"github.com/mirror-and-mountain/aeris-worker/internal/backup"
	"github.com/mirror-and-mountain/aeris-worker/internal/networkguard"
	"github.com/mirror-and-mountain/aeris-worker/internal/runtimerelease"
)

const MaxRestoreBundleSize int64 = 10 << 30

func (m *Manager) RestoreSupported() bool {
	if m == nil {
		return false
	}
	_, ok := m.runner.(inputRunner)
	return ok
}

func (m *Manager) ExternalRestoreSupported() bool {
	return m.RestoreSupported()
}

// RestoreResourceHoldsSupported reports whether restores can consume capacity holds.
func (m *Manager) RestoreResourceHoldsSupported() bool {
	return m.RestoreSupported()
}

func (m *Manager) DemoRestoreSupported() bool {
	if m == nil || !m.ExternalRestoreSupported() {
		return false
	}
	_, ok := m.runner.(privateInputRunner)
	return ok
}

func (m *Manager) BackupKeepStoppedSupported() bool {
	if m == nil {
		return false
	}
	_, ok := m.runner.(splitRunner)
	return ok
}

type RestoreReceipt struct {
	OperationID string `json:"operation_id"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
}

type RestoreCreate struct {
	Application            string              `json:"application"`
	ThemeSlug              string              `json:"theme_slug"`
	Environment            string              `json:"environment"`
	SizeID                 string              `json:"size_id,omitempty"`
	ResourceHoldID         string              `json:"resource_hold_id,omitempty"`
	SourceSiteSlug         string              `json:"source_site_slug,omitempty"`
	Title                  string              `json:"title"`
	PublicURL              string              `json:"public_url,omitempty"`
	ManagedIngress         bool                `json:"managed_ingress"`
	ManagedIngressHostname string              `json:"managed_ingress_hostname,omitempty"`
	Resources              *ResourceAllocation `json:"resources,omitempty"`
	RestoreStopped         bool                `json:"restore_stopped,omitempty"`
}

type RestoreRequest struct {
	OperationID    string                 `json:"operation_id"`
	Size           int64                  `json:"size"`
	SHA256         string                 `json:"sha256"`
	Create         *RestoreCreate         `json:"create,omitempty"`
	KeepStopped    bool                   `json:"keep_stopped,omitempty"`
	ExternalSource *RestoreExternalSource `json:"external_source,omitempty"`
	Demo           *DemoRestoreOptions    `json:"demo,omitempty"`
}

type DemoRestoreOptions struct {
	LifetimeSeconds int64    `json:"lifetime_seconds"`
	ResetTables     []string `json:"reset_tables"`
}

type DemoRestoreRequest struct {
	Restore       RestoreRequest                `json:"restore"`
	Options       DemoRestoreOptions            `json:"options"`
	Administrator WordPressAdministratorRequest `json:"administrator"`
}

type RestoreExternalSource struct {
	SiteSlug    string `json:"site_slug"`
	Environment string `json:"environment"`
}

type RestoreStatus struct {
	OperationID string  `json:"operation_id"`
	SiteSlug    string  `json:"site_slug"`
	State       string  `json:"state"`
	Phase       string  `json:"phase"`
	Error       *string `json:"error"`
}

type restoreJournal struct {
	RestoreReceipt
	Request *RestoreRequest   `json:"request,omitempty"`
	Status  *RestoreStatus    `json:"status,omitempty"`
	Seed    *themeSeedBinding `json:"theme_seed,omitempty"`
	Deleted bool              `json:"deleted,omitempty"`
}

func validRestoreReceipt(id string, size int64, digest string) bool {
	if !operationIDPattern.MatchString(id) || size <= 0 || size > MaxRestoreBundleSize || len(digest) != 64 || digest != strings.ToLower(digest) {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

func (m *Manager) restoreDir() string { return filepath.Join(m.root, ".restores") }
func (m *Manager) restorePath(id, suffix string) string {
	return filepath.Join(m.restoreDir(), strings.ToLower(id)+suffix)
}

func (m *Manager) ensureRestoreDir() error {
	if err := os.Mkdir(m.restoreDir(), 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(m.restoreDir())
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return errors.New("restore directory must be private and real")
	}
	return nil
}

func (m *Manager) readRestore(id string) (restoreJournal, error) {
	var j restoreJournal
	if !operationIDPattern.MatchString(id) {
		return j, ErrInvalid
	}
	if err := m.ensureRestoreDir(); err != nil {
		return j, err
	}
	path := m.restorePath(id, ".json")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return j, ErrNotFound
	}
	if err != nil {
		return j, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 16384 {
		return j, errors.New("invalid restore journal")
	}
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &j) != nil || j.OperationID != strings.ToLower(id) || !validRestoreReceipt(j.OperationID, j.Size, j.SHA256) {
		return j, errors.New("invalid restore journal")
	}
	if (j.Request == nil) != (j.Status == nil) {
		return j, errors.New("invalid restore journal operation")
	}
	if j.Seed != nil && (j.Request != nil || !j.Seed.valid()) {
		return j, errors.New("invalid theme seed journal")
	}
	if j.Status != nil && (j.Status.OperationID != j.OperationID || !slugPattern.MatchString(j.Status.SiteSlug) ||
		(j.Status.State != "queued" && j.Status.State != "running" && j.Status.State != "succeeded" && j.Status.State != "failed")) {
		return j, errors.New("invalid restore status")
	}
	return j, nil
}

func (m *Manager) writeRestore(j restoreJournal) error {
	data, err := json.Marshal(j)
	if err != nil {
		return err
	}
	if err := m.ensureRestoreDir(); err != nil {
		return err
	}
	file, err := os.CreateTemp(m.restoreDir(), ".journal-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	err = errors.Join(err, file.Close())
	if err != nil {
		return err
	}
	if err := os.Rename(file.Name(), m.restorePath(j.OperationID, ".json")); err != nil {
		return err
	}
	dir, err := os.Open(m.restoreDir())
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// UploadRestore consumes the complete bounded request before publishing it.
func (m *Manager) UploadRestore(id string, size int64, digest string, body io.Reader) (RestoreReceipt, error) {
	id = strings.ToLower(id)
	receipt := RestoreReceipt{OperationID: id, Size: size, SHA256: digest}
	if !validRestoreReceipt(id, size, digest) {
		return RestoreReceipt{}, ErrInvalid
	}
	m.mu.Lock()
	journal, err := m.readRestore(id)
	if err != nil && !errors.Is(err, ErrNotFound) {
		m.mu.Unlock()
		return RestoreReceipt{}, err
	}
	if err == nil && (journal.Deleted || journal.RestoreReceipt != receipt) {
		m.mu.Unlock()
		return RestoreReceipt{}, fmt.Errorf("%w: operation ID already used", ErrConflict)
	}
	if m.restoreUploads == nil {
		m.restoreUploads = make(map[string]int)
	}
	m.restoreUploads[id]++
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.restoreUploads[id]--
		if m.restoreUploads[id] == 0 {
			delete(m.restoreUploads, id)
		}
		m.mu.Unlock()
	}()
	file, err := os.CreateTemp(m.restoreDir(), ".upload-")
	if err != nil {
		return RestoreReceipt{}, err
	}
	defer os.Remove(file.Name())
	hash := sha256.New()
	n, copyErr := io.CopyN(io.MultiWriter(file, hash), body, size)
	var extra [1]byte
	extraCount, extraErr := io.ReadFull(body, extra[:])
	if extraErr == io.EOF {
		extraErr = nil
	}
	syncErr := file.Sync()
	closeErr := file.Close()
	if copyErr != nil || extraErr != nil || syncErr != nil || closeErr != nil {
		if errors.Is(copyErr, io.EOF) || errors.Is(copyErr, io.ErrUnexpectedEOF) {
			return RestoreReceipt{}, fmt.Errorf("%w: bundle size mismatch", ErrInvalid)
		}
		return RestoreReceipt{}, errors.Join(copyErr, extraErr, syncErr, closeErr)
	}
	if n != size || extraCount != 0 || hex.EncodeToString(hash.Sum(nil)) != digest {
		return RestoreReceipt{}, fmt.Errorf("%w: bundle size or checksum mismatch", ErrInvalid)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	j, err := m.readRestore(id)
	if err == nil {
		if j.Deleted || j.RestoreReceipt != receipt {
			return RestoreReceipt{}, fmt.Errorf("%w: operation ID already used", ErrConflict)
		}
		return receipt, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return RestoreReceipt{}, err
	}
	if err := os.Rename(file.Name(), m.restorePath(id, ".tar.gz")); err != nil {
		return RestoreReceipt{}, err
	}
	if err := m.writeRestore(restoreJournal{RestoreReceipt: receipt}); err != nil {
		return RestoreReceipt{}, err
	}
	return receipt, nil
}

// CancelThemeSeedUpload fences late uploads and reports whether an upload is still draining.
func (m *Manager) CancelThemeSeedUpload(receipt RestoreReceipt) (bool, error) {
	receipt.OperationID = strings.ToLower(receipt.OperationID)
	if !validRestoreReceipt(receipt.OperationID, receipt.Size, receipt.SHA256) {
		return false, ErrInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	journal, err := m.readRestore(receipt.OperationID)
	if errors.Is(err, ErrNotFound) {
		journal = restoreJournal{RestoreReceipt: receipt}
	} else if err != nil {
		return false, err
	}
	if journal.RestoreReceipt != receipt || journal.Request != nil || journal.Seed != nil {
		return false, fmt.Errorf("%w: upload is bound to another operation", ErrConflict)
	}
	journal.Deleted = true
	if err := m.writeRestore(journal); err != nil {
		return false, err
	}
	if err := os.Remove(m.restorePath(receipt.OperationID, ".tar.gz")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	return m.restoreUploads[receipt.OperationID] != 0, nil
}

func (m *Manager) DeleteRestoreBundle(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, err := m.readRestore(id)
	if err != nil {
		return err
	}
	if j.Status != nil && (j.Status.State == "queued" || j.Status.State == "running") {
		return fmt.Errorf("%w: restore is active", ErrConflict)
	}
	j.Deleted = true
	if err := m.writeRestore(j); err != nil {
		return err
	}
	if err := os.Remove(m.restorePath(id, ".tar.gz")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (m *Manager) RestoreStatus(slug, id string) (RestoreStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, err := m.readRestore(id)
	if err != nil {
		return RestoreStatus{}, err
	}
	if j.Status == nil || j.Status.SiteSlug != slug {
		return RestoreStatus{}, ErrNotFound
	}
	return *j.Status, nil
}

func (m *Manager) StartRestore(slug string, req RestoreRequest) (RestoreStatus, error) {
	if req.Demo != nil {
		return RestoreStatus{}, fmt.Errorf("%w: demo restores require the dedicated operation", ErrInvalid)
	}
	return m.startRestore(slug, req, nil)
}

// StartDemoRestore prepares a standalone demo without persisting its administrator password.
func (m *Manager) StartDemoRestore(slug string, request DemoRestoreRequest) (RestoreStatus, error) {
	req := request.Restore
	if req.Demo != nil || req.Create == nil || req.Create.Environment != "development" ||
		req.Create.SourceSiteSlug != "" || !req.Create.ManagedIngress || req.Create.PublicURL == "" ||
		req.Create.RestoreStopped || req.KeepStopped || req.ExternalSource == nil ||
		request.Options.LifetimeSeconds <= 0 || request.Options.LifetimeSeconds > int64((time.Duration(1<<63-1))/time.Second) ||
		len(request.Options.ResetTables) > 500 {
		return RestoreStatus{}, fmt.Errorf("%w: invalid demo restore", ErrInvalid)
	}
	if err := requireCapability(req.Create.Application, apps.WordPressAdmin); err != nil {
		return RestoreStatus{}, err
	}
	seen := make(map[string]bool)
	for _, table := range request.Options.ResetTables {
		if !databaseTableName.MatchString(table) || seen[table] {
			return RestoreStatus{}, fmt.Errorf("%w: invalid or duplicate demo table", ErrInvalid)
		}
		seen[table] = true
	}
	if err := validateWordPressAdministrator(request.Administrator); err != nil {
		return RestoreStatus{}, err
	}
	if _, ok := m.runner.(privateInputRunner); !ok {
		return RestoreStatus{}, errors.New("worker command runner cannot provide private input with separate output")
	}
	options := request.Options
	options.ResetTables = append([]string(nil), request.Options.ResetTables...)
	req.Demo = &options
	return m.startRestore(slug, req, &request.Administrator)
}

func (m *Manager) startRestore(slug string, req RestoreRequest, administrator *WordPressAdministratorRequest) (RestoreStatus, error) {
	req.OperationID = strings.ToLower(req.OperationID)
	if !slugPattern.MatchString(slug) || !validRestoreReceipt(req.OperationID, req.Size, req.SHA256) {
		return RestoreStatus{}, ErrInvalid
	}
	if req.ExternalSource != nil && (!slugPattern.MatchString(req.ExternalSource.SiteSlug) || !validEnvironment(req.ExternalSource.Environment)) {
		return RestoreStatus{}, ErrInvalid
	}
	slugs := []string{slug}
	if req.Create != nil && req.Create.SourceSiteSlug != "" {
		slugs = append(slugs, req.Create.SourceSiteSlug)
	}
	operation, err := m.emergency.begin(m.ctx, slugs...)
	if err != nil {
		return RestoreStatus{}, err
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
		return RestoreStatus{}, err
	}
	j, err := m.readRestore(req.OperationID)
	if err != nil {
		return RestoreStatus{}, err
	}
	if j.Size != req.Size || j.SHA256 != req.SHA256 {
		return RestoreStatus{}, fmt.Errorf("%w: bundle receipt mismatch", ErrConflict)
	}
	if j.Seed != nil {
		return RestoreStatus{}, fmt.Errorf("%w: bundle is reserved for a theme seed", ErrConflict)
	}
	if j.Request != nil {
		if req.Demo != nil {
			return RestoreStatus{}, fmt.Errorf("%w: inspect the existing demo restore instead of resubmitting credentials", ErrConflict)
		}
		old, _ := json.Marshal(j.Request)
		newRequest, _ := json.Marshal(req)
		if j.Status.SiteSlug != slug || !bytes.Equal(old, newRequest) {
			return RestoreStatus{}, fmt.Errorf("%w: operation ID already used", ErrConflict)
		}
		return *j.Status, nil
	}
	if j.Deleted {
		return RestoreStatus{}, fmt.Errorf("%w: bundle was deleted", ErrConflict)
	}
	info, err := os.Lstat(m.restorePath(req.OperationID, ".tar.gz"))
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() != req.Size {
		return RestoreStatus{}, errors.New("restore bundle missing or invalid")
	}
	if _, ok := m.runner.(inputRunner); !ok {
		return RestoreStatus{}, errors.New("runner cannot stream database input")
	}
	var rec record
	if req.Create == nil {
		if err := m.assertReservationsWithinBudget(); err != nil {
			return RestoreStatus{}, err
		}
		rec, err = m.lifecycleRecord(slug)
		if err != nil {
			return RestoreStatus{}, err
		}
		if rec.Demo != nil {
			return RestoreStatus{}, fmt.Errorf("%w: demo sites only permit cleanup", ErrConflict)
		}
		if err := m.syncConflictLocked(rec); err != nil {
			return RestoreStatus{}, err
		}
		if rec.Status != "ready" || (rec.SSH.State != "" && rec.SSH.State != "disabled" && rec.SSH.State != "enabled") {
			return RestoreStatus{}, fmt.Errorf("%w: ready site and settled SSH required", ErrConflict)
		}
	} else {
		var demo *demoRecord
		if req.Demo != nil {
			demo = &demoRecord{ProvisionDeadline: time.Now().UTC().Add(2 * time.Hour), LifetimeSeconds: req.Demo.LifetimeSeconds}
		}
		rec, err = m.reserveRestoreSite(slug, *req.Create, demo)
		if err != nil {
			return RestoreStatus{}, err
		}
	}
	j.Request = &req
	j.Status = &RestoreStatus{OperationID: req.OperationID, SiteSlug: slug, State: "queued", Phase: "queued"}
	// Journal first: a restart can never replay a potentially destructive operation.
	if err := m.writeRestore(j); err != nil {
		if req.Create != nil {
			rec.Status, rec.Error = "failed", "Restore reservation failed; inspect worker state."
			err = errors.Join(err, m.writeRecord(rec))
		}
		return RestoreStatus{}, err
	}
	rec.Status, rec.Operation, rec.Error = "operating", "restore", ""
	if err := m.writeRecord(rec); err != nil {
		message := "Restore reservation failed; inspect worker state."
		j.Status.State, j.Status.Phase, j.Status.Error = "failed", "failed", &message
		return RestoreStatus{}, errors.Join(err, m.writeRestore(j))
	}
	status := *j.Status
	m.jobs.Add(1)
	transferred = true
	go func() {
		defer m.jobs.Done()
		defer m.emergency.finish(operation)
		m.runRestore(operation.ctx, rec, j, administrator)
	}()
	return status, nil
}

func (m *Manager) reserveRestoreSite(slug string, c RestoreCreate, demo *demoRecord) (record, error) {
	if !slugPattern.MatchString(c.ThemeSlug) || !validEnvironment(c.Environment) || strings.TrimSpace(c.Title) == "" || len(c.Title) > 160 || strings.ContainsAny(c.Title, "\x00\r\n") {
		return record{}, ErrInvalid
	}
	if _, ok := apps.Lookup(c.Application); !ok {
		return record{}, fmt.Errorf("%w: application must be one of %s", ErrInvalid, strings.Join(apps.IDs(), ", "))
	}
	if c.SizeID != "" && !hostingSizeIDPattern.MatchString(c.SizeID) {
		return record{}, fmt.Errorf("%w: invalid hosting size ID", ErrInvalid)
	}
	if c.Resources == nil {
		return record{}, fmt.Errorf("%w: explicit service resource limits are required", ErrInvalid)
	}
	if err := m.admitHeldEnvironment(Request{Slug: slug, Environment: c.Environment, SizeID: c.SizeID,
		SourceSiteSlug: c.SourceSiteSlug, ResourceHoldID: c.ResourceHoldID, Resources: c.Resources}); err != nil {
		return record{}, err
	}
	quotaProjectID, err := m.reserveQuotaProject(*c.Resources)
	if err != nil {
		return record{}, err
	}
	if c.ManagedIngress && c.PublicURL == "" || c.PublicURL != "" && !validPublicURL(c.PublicURL) {
		return record{}, ErrInvalid
	}
	if c.ManagedIngressHostname != "" && (!c.ManagedIngress || !validPublicURL("https://"+c.ManagedIngressHostname)) {
		return record{}, fmt.Errorf("%w: invalid managed ingress hostname", ErrInvalid)
	}
	if c.SourceSiteSlug != "" && !slugPattern.MatchString(c.SourceSiteSlug) {
		return record{}, fmt.Errorf("%w: invalid source site slug", ErrInvalid)
	}
	if c.SourceSiteSlug != "" {
		root, err := m.lifecycleRecord(c.SourceSiteSlug)
		if err != nil {
			return record{}, err
		}
		if err := m.syncConflictLocked(root); err != nil {
			return record{}, err
		}
		theme := root.ThemeSlug
		if theme == "" {
			theme = root.Slug
		}
		rootEnvironment := root.Environment
		if rootEnvironment == "" {
			rootEnvironment = "development"
		}
		settledRoot := root.Status == "ready" || ((root.Status == "stopped" || root.Status == "removed") && root.ConfirmedStopped)
		if root.Application != c.Application {
			return record{}, fmt.Errorf("%w: environments of a site must use the same application", ErrConflict)
		}
		if !settledRoot || root.Demo != nil || root.SourceSiteSlug != "" || !validEnvironment(rootEnvironment) || rootEnvironment == c.Environment || theme != c.ThemeSlug || root.Slug == slug {
			return record{}, fmt.Errorf("%w: destination root, environment or theme mismatch", ErrConflict)
		}
	}
	existing, err := m.listLocked()
	if err != nil {
		return record{}, err
	}
	for _, s := range existing {
		if s.Slug == slug || c.SourceSiteSlug != "" && s.SourceSiteSlug == c.SourceSiteSlug && s.Environment == c.Environment {
			return record{}, ErrExists
		}
	}
	reserved, err := m.reservedPorts(existing)
	if err != nil {
		return record{}, err
	}
	port, err := choosePort(reserved)
	if err != nil {
		return record{}, err
	}
	suffix, err := randomHex(6)
	if err != nil {
		return record{}, err
	}
	db, err := randomHex(24)
	if err != nil {
		return record{}, err
	}
	rootPassword, err := randomHex(24)
	if err != nil {
		return record{}, err
	}
	url := fmt.Sprintf("http://localhost:%d", port)
	if c.PublicURL != "" {
		url = c.PublicURL
	}
	rec := record{
		ResourceHoldID:  c.ResourceHoldID,
		Site:            Site{Slug: slug, Application: c.Application, ThemeSlug: c.ThemeSlug, Environment: c.Environment, SizeID: c.SizeID, SourceSiteSlug: c.SourceSiteSlug, Title: c.Title, Port: port, URL: url, Status: "provisioning", Resources: *c.Resources},
		Project:         "aeris-" + slug + "-" + suffix,
		DBPassword:      db,
		RootPassword:    rootPassword,
		ManagedIngress:  c.ManagedIngress,
		QuotaProjectID:  quotaProjectID,
		Demo:            demo,
		DNSProxyEnabled: m.dnsEnabled,
	}
	rec.NetworkBridge, err = networkguard.BridgeForProject(rec.Project)
	if err != nil {
		return record{}, fmt.Errorf("reserve environment network: %w", err)
	}
	rec.Identity, err = m.reserveSiteIdentity(slug)
	if err != nil {
		return record{}, fmt.Errorf("reserve site ownership: %w", err)
	}
	if demo == nil {
		if err := m.applyRuntimeDefault(&rec); err != nil {
			return record{}, err
		}
	}
	if quotaProjectID != 0 {
		rec.QuotaState = "applying"
	}
	if c.ManagedIngress {
		rec.ManagedIngressHostname = strings.TrimPrefix(c.PublicURL, "https://")
		if c.ManagedIngressHostname != "" {
			rec.ManagedIngressHostname = c.ManagedIngressHostname
		}
	}
	dir := filepath.Join(m.root, slug)
	if demo == nil {
		if err := os.Mkdir(dir, 0700); err != nil {
			if errors.Is(err, os.ErrExist) {
				return record{}, ErrExists
			}
			return record{}, err
		}
		if err := os.Mkdir(filepath.Join(dir, "files"), 0700); err != nil {
			return record{}, err
		}
		if err := m.writeRecord(rec); err != nil {
			return record{}, err
		}
	} else {
		stage, err := os.MkdirTemp(m.restoreDir(), ".demo-reservation-")
		if err != nil {
			return record{}, err
		}
		defer os.RemoveAll(stage)
		if err := os.Mkdir(filepath.Join(stage, "files"), 0700); err != nil {
			return record{}, err
		}
		if err := writePrivateJSON(stage, "site.json", rec); err != nil {
			return record{}, err
		}
		if _, err := os.Lstat(dir); err == nil {
			return record{}, ErrExists
		} else if !errors.Is(err, os.ErrNotExist) {
			return record{}, err
		}
		if err := os.Rename(stage, dir); err != nil {
			return record{}, fmt.Errorf("publish demo reservation: %w", err)
		}
		for _, path := range []string{m.root, m.restoreDir()} {
			parent, err := os.Open(path)
			if err != nil {
				return record{}, err
			}
			if err := errors.Join(parent.Sync(), parent.Close()); err != nil {
				return record{}, err
			}
		}
	}
	if err := m.applyQuotaReservation(&rec); err != nil {
		rec.Status, rec.Error = "failed", "Disk quota setup is uncertain; inspect the project quota before recovery."
		return record{}, errors.Join(fmt.Errorf("prepare disk quota: %w", err), m.writeRecord(rec))
	}
	return rec, nil
}

func (m *Manager) restorePhase(ctx context.Context, j *restoreJournal, phase string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	j.Status.State, j.Status.Phase = "running", phase
	return m.writeRestore(*j)
}

func (m *Manager) runRestore(ctx context.Context, rec record, j restoreJournal, administrator *WordPressAdministratorRequest) {
	err := m.applyRestore(ctx, rec, &j, administrator)
	if err == nil && j.Request.Demo != nil {
		err = m.activateDemoClock(ctx, rec.Slug)
	}
	keepStopped := j.Request.KeepStopped || (j.Request.Create != nil && j.Request.Create.RestoreStopped)
	if err == nil && keepStopped {
		if rec.SSH.State == "enabled" {
			err = m.runSSHContext(ctx, rec, []string{"rm", "-s", "-f", "ssh"}, io.Discard)
		}
		if err == nil {
			err = m.runLifecycleContext(ctx, rec, []string{"stop"})
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	err = errors.Join(err, ctx.Err())
	current, readErr := m.lifecycleRecord(rec.Slug)
	demoSaved := false
	if err == nil && readErr == nil && j.Request.Demo != nil {
		m.emergency.mu.Lock()
		now := time.Now().UTC()
		if ctx.Err() != nil || current.Demo == nil || current.Demo.StartedAt == nil || current.Demo.ExpiresAt == nil || current.demoExpired(now) {
			err = errors.New("demo provisioning deadline elapsed before readiness")
		} else {
			current.Status, current.Error, current.Operation = "ready", "", ""
			err = m.writeRecord(current)
			demoSaved = err == nil
		}
		m.emergency.mu.Unlock()
	}
	if err != nil || readErr != nil {
		slog.Error("restore failed", "site", rec.Slug, "operation", j.OperationID, "error", errors.Join(err, readErr))
		message := "Restore failed or was interrupted; inspect the site before recovery."
		j.Status.State, j.Status.Phase, j.Status.Error = "failed", "failed", &message
		if readErr == nil {
			m.fenceRestore(current, message)
		}
	} else if demoSaved {
		j.Status.State, j.Status.Phase = "succeeded", "complete"
	} else {
		current.Status, current.Error, current.Operation = "ready", "", ""
		if keepStopped {
			current.Status = "stopped"
			current.ConfirmedStopped = false
		}
		if writeErr := m.writeRecord(current); writeErr != nil {
			message := "Restore outcome is uncertain; inspect the site before recovery."
			j.Status.State, j.Status.Phase, j.Status.Error = "failed", "failed", &message
			m.fenceRestore(current, message)
		} else if keepStopped {
			site, inspectErr := m.observeRuntimeLocked(current)
			if inspectErr != nil || (site.Status != "stopped" && site.Status != "removed") {
				message := "Restore stop could not be confirmed; inspect the site before recovery."
				j.Status.State, j.Status.Phase, j.Status.Error = "failed", "failed", &message
				m.fenceRestore(current, message)
			} else {
				j.Status.State, j.Status.Phase = "succeeded", "complete"
			}
		} else {
			j.Status.State, j.Status.Phase = "succeeded", "complete"
		}
	}
	if err := m.writeRestore(j); err != nil {
		slog.Error("cannot persist restore outcome", "error", err)
		if j.Status.State == "succeeded" && readErr == nil {
			m.fenceRestore(current, "Restore outcome is uncertain; inspect the site before recovery.")
		}
	}
}

// Called with m.mu held so SSH revocation cannot race a final fence.
func (m *Manager) fenceRestore(rec record, message string) {
	var stopSSH error
	if rec.SSH.State == "enabled" {
		stopSSH = m.runSSH(rec, []string{"rm", "-s", "-f", "ssh"}, io.Discard)
	}
	stopSite := m.runLifecycle(rec, runtimeServices(rec, "stop"))
	rec.Status, rec.Error, rec.Operation = "failed", message, "restore"
	if err := errors.Join(stopSSH, stopSite, m.writeRecord(rec)); err != nil {
		slog.Error("cannot completely fence failed restore", "site", rec.Slug, "error", err)
	}
}

func (m *Manager) recoverRestores() error {
	if err := m.ensureRestoreDir(); err != nil {
		return err
	}
	entries, err := os.ReadDir(m.restoreDir())
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".upload-") || strings.HasPrefix(name, ".journal-") || strings.HasPrefix(name, ".stage-") || strings.HasPrefix(name, ".theme-seed-") || strings.HasPrefix(name, ".demo-reservation-") {
			if err := os.RemoveAll(filepath.Join(m.restoreDir(), name)); err != nil {
				return err
			}
			continue
		}
		id := strings.TrimSuffix(name, ".json")
		if id == name || !operationIDPattern.MatchString(id) {
			continue
		}
		j, err := m.readRestore(id)
		if err != nil {
			return err
		}
		if j.Status != nil && (j.Status.State == "queued" || j.Status.State == "running") {
			message := "Worker restarted during restore; inspect the site before recovery."
			j.Status.State, j.Status.Phase, j.Status.Error = "failed", "failed", &message
			if rec, err := m.lifecycleRecord(j.Status.SiteSlug); err == nil {
				if err := m.runSSH(rec, []string{"rm", "-s", "-f", "ssh"}, io.Discard); err != nil {
					return fmt.Errorf("stop uncertain restore SSH: %w", err)
				}
				if err := m.runLifecycle(rec, runtimeServices(rec, "stop")); err != nil {
					return fmt.Errorf("stop uncertain restore site: %w", err)
				}
				rec.Status, rec.Operation, rec.Error = "failed", "restore", message
				if err := m.writeRecord(rec); err != nil {
					return err
				}
			} else if !errors.Is(err, ErrNotFound) {
				return err
			}
			if err := m.writeRestore(j); err != nil {
				return err
			}
		}
		if j.Deleted {
			if err := os.Remove(m.restorePath(id, ".tar.gz")); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

func parseSourceKey(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return "", errors.New("source application environment is missing or invalid")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var key string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "APP_KEY=") {
			value := strings.TrimSpace(strings.TrimPrefix(line, "APP_KEY="))
			value = strings.Trim(value, `"'`)
			if key != "" || value == "" || strings.ContainsAny(value, "\x00\r\n'\"\\$# ") {
				return "", errors.New("source application key is invalid")
			}
			key = value
		}
	}
	if key == "" {
		return "", errors.New("source application key is missing")
	}
	return key, nil
}

func replaceAppKey(existing []byte, key string) []byte {
	var result []string
	for _, line := range strings.Split(string(existing), "\n") {
		if !strings.HasPrefix(line, "APP_KEY=") && line != "" {
			result = append(result, line)
		}
	}
	result = append(result, "APP_KEY="+key)
	return []byte(strings.Join(result, "\n") + "\n")
}

func (m *Manager) validateRestoreIdentity(rec record, manifest backup.Manifest, external *RestoreExternalSource) error {
	theme := rec.ThemeSlug
	if theme == "" {
		theme = rec.Slug
	}
	sourceURL, urlErr := url.Parse(manifest.URL)
	if manifest.Application != rec.Application || manifest.ThemeSlug != theme || !slugPattern.MatchString(manifest.SiteSlug) || urlErr != nil ||
		(sourceURL.Scheme != "http" && sourceURL.Scheme != "https") || sourceURL.Host == "" ||
		sourceURL.User != nil || sourceURL.RawQuery != "" || sourceURL.Fragment != "" || sourceURL.Path != "" {
		return errors.New("backup site identity does not match destination")
	}
	if external != nil {
		if manifest.SiteSlug != external.SiteSlug || manifest.Environment != external.Environment {
			return errors.New("backup does not match the approved external source")
		}
	} else if manifest.SiteSlug != rec.Slug {
		m.mu.Lock()
		defer m.mu.Unlock()
		source, err := m.lifecycleRecord(manifest.SiteSlug)
		if err != nil || groupRoot(source) != groupRoot(rec) {
			return errors.New("backup must belong to the same site group")
		}
	}
	return nil
}

// prepareRestoreFiles makes staged backup files safe to install into rec:
// site-local infrastructure is dropped, the destination environment is kept
// with the source application key, and WordPress apps get a fresh config.
func (m *Manager) prepareRestoreFiles(ctx context.Context, rec record, stage string, manifest backup.Manifest) error {
	definition, ok := apps.Lookup(rec.Application)
	if !ok {
		return fmt.Errorf("%w: unknown application", ErrInvalid)
	}
	files := filepath.Join(stage, "files")
	workspace := filepath.Join(files, filepath.FromSlash(definition.WorkspaceDir))
	info, err := os.Lstat(workspace)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("backup has no real site workspace directory")
	}
	key, err := parseSourceKey(filepath.Join(files, ".env"))
	if err != nil {
		return err
	}
	var destinationEnv []byte
	destinationFiles := filepath.Join(m.root, rec.Slug, "files")
	if info, err := os.Lstat(destinationFiles); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("destination files must be a real directory")
	}
	envPath := filepath.Join(m.root, rec.Slug, "files", ".env")
	if info, err := os.Lstat(envPath); err == nil {
		if !info.Mode().IsRegular() || info.Size() > 1<<20 {
			return errors.New("invalid destination environment")
		}
		destinationEnv, err = os.ReadFile(envPath)
		if err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	theme := recordTheme(rec)
	// Source infrastructure and path-dependent settings must never be imported.
	for _, name := range append([]string{".env"}, definition.SiteLocalPaths(theme)...) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := os.RemoveAll(filepath.Join(files, filepath.FromSlash(name))); err != nil {
			return err
		}
	}
	code := files
	for _, part := range strings.Split(definition.CodePath(theme), "/") {
		if part == "" {
			continue
		}
		code = filepath.Join(code, part)
		info, err := os.Lstat(code)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("backup code path must be a real directory")
		}
	}
	// Unanchored code excludes are site-local markers at any depth.
	markers := []string{".git"}
	for _, exclude := range definition.CodeExcludes {
		if !strings.HasPrefix(exclude, "/") {
			markers = append(markers, exclude)
		}
	}
	if err := filepath.WalkDir(files, func(path string, entry os.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		if path == files {
			return nil
		}
		name := entry.Name()
		if slices.Contains(markers, name) || name == ".env" || (strings.HasPrefix(name, ".env.") && name != envExample) {
			if err := os.RemoveAll(path); err != nil {
				return err
			}
			if entry.IsDir() {
				return filepath.SkipDir
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(files, ".env"), replaceAppKey(destinationEnv, key), 0600); err != nil {
		return err
	}
	if !definition.Supports(apps.WordPressCLI) {
		return nil
	}
	if manifest.TablePrefix == "" {
		return errors.New("WordPress backup has no table prefix")
	}
	return writeRestoredWordPressConfig(rec, workspace, manifest.TablePrefix)
}

// writeRestoredWordPressConfig writes wp-config.php for the destination
// database with fresh salts.
func writeRestoredWordPressConfig(rec record, public, tablePrefix string) error {
	salts := make([]string, 8)
	for i := range salts {
		var err error
		salts[i], err = randomHex(32)
		if err != nil {
			return err
		}
	}
	config := "<?php\n"
	if strings.HasPrefix(rec.URL, "https://") {
		config += `$_SERVER["HTTPS"] = "on";` + "\n"
	}
	for key, value := range map[string]string{"DB_NAME": databaseName(rec), "DB_USER": databaseName(rec), "DB_PASSWORD": rec.DBPassword, "DB_HOST": databaseService, "DB_CHARSET": "utf8mb4", "DB_COLLATE": "utf8mb4_unicode_ci"} {
		config += "define(" + strconv.Quote(key) + ", " + strconv.Quote(value) + ");\n"
	}
	for i, name := range []string{"AUTH_KEY", "SECURE_AUTH_KEY", "LOGGED_IN_KEY", "NONCE_KEY", "AUTH_SALT", "SECURE_AUTH_SALT", "LOGGED_IN_SALT", "NONCE_SALT"} {
		config += "define(" + strconv.Quote(name) + ", " + strconv.Quote(salts[i]) + ");\n"
	}
	config += "$table_prefix = " + strconv.Quote(tablePrefix) + ";\n"
	config += "define('WP_DEBUG', defined('AERIS_ENVIRONMENT_TYPE') && AERIS_ENVIRONMENT_TYPE === 'dev');\n"
	config += "if (!defined('ABSPATH')) define('ABSPATH', __DIR__ . '/');\nrequire_once ABSPATH . 'wp-settings.php';\n"
	return os.WriteFile(filepath.Join(public, "wp-config.php"), []byte(config), 0600)
}

func (m *Manager) restoreCommand(rec record, args []string, input io.Reader, output io.Writer) error {
	return m.restoreCommandContext(m.ctx, rec, args, input, output)
}

func (m *Manager) restoreCommandContext(ctx context.Context, rec record, args []string, input io.Reader, output io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	base := m.siteComposeArgs(rec, args...)
	if input != nil {
		return m.runner.(inputRunner).RunInput(ctx, m.engine, base, m.environment(rec, Request{}), input, output)
	}
	return m.runner.Run(ctx, m.engine, base, m.environment(rec, Request{}), output)
}

func (m *Manager) bindDemoRuntime(ctx context.Context, rec *record, source *backup.Runtime) error {
	if source != nil {
		if !validRuntimeID(source.SiteUID) || !validRuntimeID(source.SiteGID) {
			return errors.New("demo backup has invalid runtime ownership")
		}
		if _, err := runtimerelease.VerifyForUse(m.root, source.Release); err != nil {
			return fmt.Errorf("verify demo source runtime: %w", err)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	current, err := m.lifecycleRecord(rec.Slug)
	if err != nil {
		return err
	}
	if current.Demo == nil || current.Status != "operating" || current.Operation != "restore" {
		return fmt.Errorf("%w: demo restore reservation changed", ErrConflict)
	}
	if source == nil {
		current.Runtime = nil
	} else {
		uid, gid := m.runtimeIDs(current)
		current.Runtime = &runtimeBinding{Release: source.Release, SiteUID: uid, SiteGID: gid}
	}
	if err := m.writeRecord(current); err != nil {
		return fmt.Errorf("save demo source runtime: %w", err)
	}
	*rec = current
	return nil
}

func (m *Manager) applyRestore(ctx context.Context, rec record, j *restoreJournal, administrator *WordPressAdministratorRequest) (result error) {
	if err := m.restorePhase(ctx, j, "validating"); err != nil {
		return err
	}
	file, err := os.Open(m.restorePath(j.OperationID, ".tar.gz"))
	if err != nil {
		return err
	}
	stage := filepath.Join(m.restoreDir(), ".stage-"+j.OperationID)
	manifest, extractErr := backup.Extract(&contextReader{ctx: ctx, reader: file}, stage)
	closeErr := file.Close()
	defer os.RemoveAll(stage)
	if err := errors.Join(extractErr, closeErr); err != nil {
		return err
	}
	if err := m.validateRestoreIdentity(rec, manifest, j.Request.ExternalSource); err != nil {
		return err
	}
	if j.Request.Demo != nil {
		if !manifest.RuntimeRecorded {
			return errors.New("demo backup does not identify its source runtime; create a new source backup")
		}
		if err := m.bindDemoRuntime(ctx, &rec, manifest.Runtime); err != nil {
			return err
		}
	}
	if err := m.prepareRestoreFiles(ctx, rec, stage, manifest); err != nil {
		return err
	}
	if j.Request.Demo != nil {
		if err := validateDemoRestoreFiles(stage); err != nil {
			return err
		}
	}
	if err := m.restorePhase(ctx, j, "pausing"); err != nil {
		return err
	}
	m.mu.Lock()
	current, err := m.lifecycleRecord(rec.Slug)
	if err == nil && current.SSH.State == "enabled" {
		err = m.runSSHContext(ctx, current, []string{"rm", "-s", "-f", "ssh"}, io.Discard)
	}
	m.mu.Unlock()
	if err != nil {
		return err
	}
	mutated := false
	defer func() {
		if result != nil && mutated {
			result = errors.Join(result, m.runLifecycleContext(ctx, rec, runtimeServices(rec, "stop")))
			m.mu.Lock()
			current, err := m.lifecycleRecord(rec.Slug)
			if err == nil && current.SSH.State == "enabled" {
				err = m.runSSHContext(ctx, current, []string{"rm", "-s", "-f", "ssh"}, io.Discard)
			}
			m.mu.Unlock()
			result = errors.Join(result, err)
		}
	}()
	mutated = true
	if j.Request.Create == nil {
		if err := m.runLifecycleContext(ctx, rec, runtimeServices(rec, "stop")); err != nil {
			return err
		}
	}
	if err := m.restorePhase(ctx, j, "starting database"); err != nil {
		return err
	}
	if err := m.runLifecycleContext(ctx, rec, []string{"up", "-d", "--wait", databaseService}); err != nil {
		return err
	}
	log, err := os.OpenFile(filepath.Join(m.root, rec.Slug, "restore.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer log.Close()
	if err := m.restorePhase(ctx, j, "importing database"); err != nil {
		return err
	}
	rootScript := `export MYSQL_PWD="$MARIADB_ROOT_PASSWORD"; exec mariadb --skip-ssl --host=127.0.0.1 --user=root`
	database := databaseName(rec)
	reset := "DROP DATABASE IF EXISTS `" + database + "`; CREATE DATABASE `" + database + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;\n"
	if err := m.restoreCommandContext(ctx, rec, []string{"exec", "-T", databaseService, "sh", "-c", rootScript}, strings.NewReader(reset), log); err != nil {
		return fmt.Errorf("reset destination database: %w", err)
	}
	dump, err := os.Open(filepath.Join(stage, "database.sql"))
	if err != nil {
		return err
	}
	importScript := `export MYSQL_PWD="$MARIADB_PASSWORD"; exec mariadb --binary-mode --skip-ssl --host=127.0.0.1 --user="$MARIADB_USER" -- "$MARIADB_DATABASE"`
	importErr := m.restoreCommandContext(ctx, rec, []string{"exec", "-T", databaseService, "sh", "-c", importScript}, dump, log)
	if err := errors.Join(importErr, dump.Close()); err != nil {
		return fmt.Errorf("import database: %w", err)
	}
	if err := m.restorePhase(ctx, j, "installing files"); err != nil {
		return err
	}
	files := filepath.Join(m.root, rec.Slug, "files")
	previous := filepath.Join(m.root, rec.Slug, "restore-previous-"+j.OperationID)
	if err := os.Rename(files, previous); err != nil {
		return err
	}
	if rec.Resources.DiskMB > 0 {
		if err := os.Mkdir(files, 0700); err != nil {
			return err
		}
		if m.quota == nil || rec.QuotaProjectID == 0 || rec.QuotaState != "active" {
			return errors.New("disk quota ownership is uncertain")
		}
		if err := m.quota.assignDirectory(rec.QuotaProjectID, files); err != nil {
			return fmt.Errorf("assign restored files to the disk quota: %w", err)
		}
		if err := copyRestoreFiles(ctx, filepath.Join(stage, "files"), files); err != nil {
			return fmt.Errorf("copy restored files within the disk quota: %w", err)
		}
	} else if err := os.Rename(filepath.Join(stage, "files"), files); err != nil {
		return err
	}

	// The engine owns the bind mount mapping, including rootless and desktop engines.
	if err := m.restoreCommandContext(ctx, rec, m.siteFilesOwnershipArgs(rec, "/var/www/html", true), nil, log); err != nil {
		return fmt.Errorf("set restored file ownership: %w", err)
	}
	if apps.Supports(rec.Application, apps.WordPressCLI) {
		if err := m.rewriteRestoredWordPressURLs(ctx, j, rec, manifest, log); err != nil {
			return err
		}
	}
	if j.Request.Demo != nil {
		if err := m.restorePhase(ctx, j, "resetting demo data"); err != nil {
			return err
		}
		if administrator == nil {
			return errors.New("demo administrator credentials are unavailable")
		}
		if err := m.resetDemoData(ctx, rec, j.Request.Demo.ResetTables, *administrator); err != nil {
			return err
		}
	}
	if err := m.restorePhase(ctx, j, "starting site"); err != nil {
		return err
	}
	if err := m.runLifecycleContext(ctx, rec, []string{"up", "-d", "--build"}); err != nil {
		return err
	}
	if err := m.checkReady(ctx, rec); err != nil {
		return err
	}
	m.mu.Lock()
	current, err = m.lifecycleRecord(rec.Slug)
	if err == nil && current.SSH.State == "enabled" {
		err = m.startSSHContext(ctx, current)
	} else if err == nil && current.SSH.State != "" && current.SSH.State != "disabled" {
		err = errors.New("SSH state is unsettled")
	}
	m.mu.Unlock()
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return os.RemoveAll(previous)
}

func copyRestoreFiles(ctx context.Context, source, destination string) error {
	return filepath.WalkDir(source, func(path string, entry os.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(source, path)
		if err != nil || relative == "." {
			return err
		}
		target := filepath.Join(destination, relative)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		switch {
		case info.IsDir():
			return os.Mkdir(target, info.Mode().Perm())
		case info.Mode()&os.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case info.Mode().IsRegular():
			input, err := os.Open(path)
			if err != nil {
				return err
			}
			output, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
			if err != nil {
				_ = input.Close()
				return err
			}
			_, copyErr := io.Copy(output, &contextReader{ctx: ctx, reader: input})
			return errors.Join(copyErr, output.Close(), input.Close())
		default:
			return errors.New("invalid staged restore file")
		}
	})
}

// rewriteRestoredWordPressURLs points restored WordPress data at rec's URL.
func (m *Manager) rewriteRestoredWordPressURLs(ctx context.Context, j *restoreJournal, rec record, manifest backup.Manifest, log io.Writer) error {
	if err := m.restorePhase(ctx, j, "rewriting URLs"); err != nil {
		return err
	}
	var commands [][]string
	if manifest.URL != rec.URL {
		commands = append(commands, []string{"search-replace", manifest.URL, rec.URL, "--all-tables-with-prefix", "--skip-columns=guid", "--precise"})
	}
	commands = append(commands, []string{"option", "update", "home", rec.URL}, []string{"option", "update", "siteurl", rec.URL})
	for _, command := range commands {
		args := []string{"run", "--rm", "--no-deps", "--env", "WP_CLI_CONFIG_PATH=/dev/null", "--entrypoint", "wp", appService, "--path=/var/www/html/public", "--skip-plugins", "--skip-themes"}
		args = append(args, command...)
		if err := m.restoreCommandContext(ctx, rec, args, nil, log); err != nil {
			return fmt.Errorf("rewrite WordPress URLs: %w", err)
		}
	}
	return nil
}
