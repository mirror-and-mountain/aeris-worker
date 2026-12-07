package sites

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// emergencyRegistry is deliberately independent of the manager's operation
// mutex: a stuck operation must not prevent its cancellation from being signalled.
type emergencyRegistry struct {
	mu        sync.Mutex
	stopMu    sync.Mutex
	dir       string
	opsDir    string
	active    map[*emergencyOperation]struct{}
	orphaned  map[string]bool
	revisions map[string]uint64
}

type emergencyOperation struct {
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	slugs  map[string]struct{}
	file   string
}

type emergencyIntent struct {
	Generation string `json:"generation"`
	State      string `json:"state"`
	Proof      string `json:"proof,omitempty"`
	Purpose    string `json:"purpose,omitempty"`
}

type contextWriter struct {
	ctx    context.Context
	writer io.Writer
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r *contextReader) Read(data []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(data)
}

func (w *contextWriter) Write(data []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	return w.writer.Write(data)
}

func newEmergencyRegistry(root string) (*emergencyRegistry, error) {
	dir := filepath.Join(root, ".emergency-intents")
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("emergency intent directory must be private and real")
	}
	parent, err := os.Open(root)
	if err != nil {
		return nil, err
	}
	err = errors.Join(parent.Sync(), parent.Close())
	if err != nil {
		return nil, fmt.Errorf("sync emergency intent parent: %w", err)
	}
	opsDir := filepath.Join(dir, ".operations")
	if err := os.Mkdir(opsDir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	info, err = os.Lstat(opsDir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("emergency operation directory must be private and real")
	}
	entries, err := os.ReadDir(opsDir)
	if err != nil {
		return nil, err
	}
	orphaned := make(map[string]bool)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 4096 {
			return nil, errors.New("invalid emergency operation record")
		}
		data, err := os.ReadFile(filepath.Join(opsDir, entry.Name()))
		var slugs []string
		if err != nil || json.Unmarshal(data, &slugs) != nil || len(slugs) == 0 {
			return nil, errors.New("invalid emergency operation record")
		}
		for _, slug := range slugs {
			if !slugPattern.MatchString(slug) {
				return nil, errors.New("invalid emergency operation slug")
			}
			orphaned[slug] = true
		}
	}
	parent, err = os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err := errors.Join(parent.Sync(), parent.Close()); err != nil {
		return nil, err
	}
	return &emergencyRegistry{dir: dir, opsDir: opsDir, active: make(map[*emergencyOperation]struct{}), orphaned: orphaned, revisions: make(map[string]uint64)}, nil
}

func (r *emergencyRegistry) begin(parent context.Context, slugs ...string) (*emergencyOperation, error) {
	if len(slugs) == 0 {
		return nil, ErrInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	sites := make(map[string]struct{}, len(slugs))
	for _, slug := range slugs {
		if !slugPattern.MatchString(slug) {
			return nil, ErrInvalid
		}
		if r.orphaned[slug] {
			return nil, fmt.Errorf("%w: previous worker operation is unconfirmed", ErrConflict)
		}
		intent, err := r.readIntent(slug)
		if err != nil {
			return nil, err
		}
		if intent != nil && intent.State != "released" {
			return nil, fmt.Errorf("%w: emergency inspection required", ErrConflict)
		}
		sites[slug] = struct{}{}
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, err
	}
	file := hex.EncodeToString(random[:])
	if err := r.writeOperation(file, sites); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	op := &emergencyOperation{ctx: ctx, cancel: cancel, done: make(chan struct{}), slugs: sites, file: file}
	r.active[op] = struct{}{}
	for slug := range sites {
		r.revisions[slug]++
	}
	return op, nil
}

func (r *emergencyRegistry) finish(op *emergencyOperation) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.active[op]; !ok {
		return
	}
	delete(r.active, op)
	op.cancel()
	if err := os.Remove(filepath.Join(r.opsDir, op.file)); err != nil {
		for slug := range op.slugs {
			r.orphaned[slug] = true
		}
	} else if dir, err := os.Open(r.opsDir); err != nil {
		for slug := range op.slugs {
			r.orphaned[slug] = true
		}
	} else if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
		for slug := range op.slugs {
			r.orphaned[slug] = true
		}
	}
	close(op.done)
}

func (r *emergencyRegistry) attach(op *emergencyOperation, slugs ...string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := op.ctx.Err(); err != nil {
		return err
	}
	for _, slug := range slugs {
		if !slugPattern.MatchString(slug) {
			return ErrInvalid
		}
		if r.orphaned[slug] {
			return fmt.Errorf("%w: previous worker operation is unconfirmed", ErrConflict)
		}
		intent, err := r.readIntent(slug)
		if err != nil {
			return err
		}
		if intent != nil && intent.State != "released" {
			return fmt.Errorf("%w: emergency inspection required", ErrConflict)
		}
	}
	updated := make(map[string]struct{}, len(op.slugs)+len(slugs))
	for slug := range op.slugs {
		updated[slug] = struct{}{}
	}
	for _, slug := range slugs {
		updated[slug] = struct{}{}
	}
	if err := r.writeOperation(op.file, updated); err != nil {
		return err
	}
	op.slugs = updated
	for _, slug := range slugs {
		r.revisions[slug]++
	}
	return nil
}

// request persists intent before signalling any matching operation. It returns
// the completion channels; the caller must bound its wait and treat timeouts as
// unconfirmed. Operations linking environments fence all their members.
func (r *emergencyRegistry) request(slugs ...string) ([]<-chan struct{}, error) {
	return r.requestForPurpose("", nil, slugs...)
}

func (r *emergencyRegistry) requestForPurpose(purpose string, check func() error, slugs ...string) ([]<-chan struct{}, error) {
	if len(slugs) == 0 {
		return nil, ErrInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if check != nil {
		if err := check(); err != nil {
			return nil, err
		}
	}
	sites := make(map[string]struct{}, len(slugs))
	for _, slug := range slugs {
		if !slugPattern.MatchString(slug) {
			return nil, ErrInvalid
		}
		sites[slug] = struct{}{}
	}
	selected := make(map[*emergencyOperation]struct{})
	for changed := true; changed; {
		changed = false
		for op := range r.active {
			if _, found := selected[op]; found {
				continue
			}
			for slug := range op.slugs {
				if _, found := sites[slug]; found {
					selected[op] = struct{}{}
					for member := range op.slugs {
						sites[member] = struct{}{}
					}
					changed = true
					break
				}
			}
		}
	}
	var persistErr error
	for slug := range sites {
		r.revisions[slug]++
		var random [16]byte
		if _, err := rand.Read(random[:]); err != nil {
			persistErr = errors.Join(persistErr, err)
			continue
		}
		intentPurpose := ""
		if purpose == "demo-expiry" && len(slugs) == 1 && slug == slugs[0] {
			intentPurpose = purpose
		}
		if err := r.writeIntent(slug, emergencyIntent{Generation: hex.EncodeToString(random[:]), State: "active", Purpose: intentPurpose}); err != nil {
			persistErr = errors.Join(persistErr, err)
		}
	}
	done := make([]<-chan struct{}, 0, len(selected))
	for op := range selected {
		op.cancel()
		done = append(done, op.done)
	}
	return done, persistErr
}

// monitoringSnapshot fences samples even when an operation starts and finishes
// during the HTTP probe, so planned downtime cannot increment failure counters.
func (r *emergencyRegistry) monitoringSnapshot(slugs ...string) (bool, uint64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	busy := false
	var revision uint64
	for _, slug := range slugs {
		revision += r.revisions[slug]
		busy = busy || r.orphaned[slug]
		intent, err := r.readIntent(slug)
		if err != nil {
			return true, revision, err
		}
		busy = busy || (intent != nil && intent.State != "released")
		for operation := range r.active {
			if _, found := operation.slugs[slug]; found {
				busy = true
			}
		}
	}
	return busy, revision, nil
}

func (r *emergencyRegistry) readIntent(slug string) (*emergencyIntent, error) {
	path := filepath.Join(r.dir, slug)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 4096 {
		return nil, errors.New("invalid emergency intent file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var intent emergencyIntent
	if json.Unmarshal(data, &intent) != nil || len(intent.Generation) != 32 ||
		strings.Trim(intent.Generation, "0123456789abcdef") != "" || (intent.State != "active" && intent.State != "released") ||
		(intent.Purpose != "" && intent.Purpose != "demo-expiry") {
		// Previous versions used a plain marker; it must remain fenced until retried.
		return &emergencyIntent{State: "legacy"}, nil
	}
	return &intent, nil
}

func (r *emergencyRegistry) writeIntent(slug string, intent emergencyIntent) error {
	return writePrivateJSON(r.dir, slug, intent)
}

func (r *emergencyRegistry) writeOperation(file string, slugs map[string]struct{}) error {
	values := make([]string, 0, len(slugs))
	for slug := range slugs {
		values = append(values, slug)
	}
	return writePrivateJSON(r.opsDir, file, values)
}

func writePrivateJSON(directory, name string, value any) error {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	path := filepath.Join(directory, name)
	next := filepath.Join(directory, "."+hex.EncodeToString(random[:]))
	f, err := os.OpenFile(next, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("create private record: %w", err)
	}
	defer os.Remove(next)
	data, err := json.Marshal(value)
	if err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return fmt.Errorf("persist private record: %w", err)
	}
	if err := os.Rename(next, path); err != nil {
		return fmt.Errorf("replace private record: %w", err)
	}
	dir, err := os.Open(directory)
	if err != nil {
		return err
	}
	err = errors.Join(dir.Sync(), dir.Close())
	if err != nil {
		return fmt.Errorf("sync private record directory: %w", err)
	}
	return nil
}
