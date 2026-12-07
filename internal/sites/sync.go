package sites

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"
)

type EnvironmentConfigRequest struct {
	SyncTemplates json.RawMessage `json:"sync_templates"`
}

type EnvironmentConfigStatus struct {
	Configured   bool     `json:"configured"`
	Environments []string `json:"environments"`
	Pending      []string `json:"pending"`
}

// ConfigureEnvironments installs a worker-owned sync identity and scoped network.
func (m *Manager) ConfigureEnvironments(rootSlug string, req EnvironmentConfigRequest) (EnvironmentConfigStatus, error) {
	var templates map[string]json.RawMessage
	if len(req.SyncTemplates) == 0 || len(req.SyncTemplates) > 64<<10 ||
		json.Unmarshal(req.SyncTemplates, &templates) != nil || templates == nil {
		return EnvironmentConfigStatus{}, fmt.Errorf("%w: sync_templates must be a JSON object", ErrInvalid)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.assertReservationsWithinBudget(); err != nil {
		return EnvironmentConfigStatus{}, err
	}
	root, err := m.lifecycleRecord(rootSlug)
	if err != nil {
		return EnvironmentConfigStatus{}, err
	}
	if err := m.syncConflictLocked(root); err != nil {
		return EnvironmentConfigStatus{}, err
	}
	if root.SourceSiteSlug != "" || (root.Status != "ready" && root.Status != "stopped") {
		return EnvironmentConfigStatus{}, fmt.Errorf("%w: a ready or stopped root site is required", ErrConflict)
	}
	sites, err := m.listLocked()
	if err != nil {
		return EnvironmentConfigStatus{}, err
	}
	members := []record{root}
	result := EnvironmentConfigStatus{Environments: []string{}, Pending: []string{}}
	for _, site := range sites {
		if site.SourceSiteSlug != rootSlug {
			continue
		}
		rec, err := m.lifecycleRecord(site.Slug)
		if err != nil {
			return EnvironmentConfigStatus{}, err
		}
		if rec.Status == "ready" || rec.Status == "stopped" {
			members = append(members, rec)
		} else {
			result.Pending = append(result.Pending, rec.Environment)
		}
	}
	key, public, err := m.groupIdentity(root)
	if err != nil {
		return EnvironmentConfigStatus{}, err
	}
	network := "aeris-sync-" + root.Project[len(root.Project)-12:]
	root.SyncNetwork = network
	root.SyncAlias = "sync-" + root.Project[len(root.Project)-12:]
	if err := m.writeRecord(root); err != nil {
		return EnvironmentConfigStatus{}, err
	}
	members[0] = root
	if err := m.ensureSyncNetwork(root, network); err != nil {
		return EnvironmentConfigStatus{}, err
	}
	type remoteSSH struct {
		Host       string `json:"host"`
		Port       int    `json:"port"`
		Key        string `json:"key"`
		KnownHosts string `json:"known_hosts"`
	}
	type remoteEnvironment struct {
		URL     string            `json:"url"`
		Path    string            `json:"path"`
		SSH     remoteSSH         `json:"ssh"`
		Options map[string]string `json:"options"`
	}
	remotes := map[string]remoteEnvironment{}
	var knownHosts strings.Builder
	for i := range members {
		rec := &members[i]
		env := rec.Environment
		if env == "" {
			env = "development"
		}
		if _, exists := remotes[env]; exists {
			return EnvironmentConfigStatus{}, errors.New("duplicate managed environment")
		}
		rec.SyncNetwork = network
		rec.SyncAlias = "sync-" + rec.Project[len(rec.Project)-12:]
		hostKey, err := m.ensureHostKey(*rec)
		if err != nil {
			return EnvironmentConfigStatus{}, err
		}
		rec.SSH.HostKey = hostKey
		fmt.Fprintf(&knownHosts, "[%s]:2222 %s\n", rec.SyncAlias, hostKey)
		remotes[env] = remoteEnvironment{
			URL: rec.URL, Path: "/var/www/html/public",
			SSH:     remoteSSH{Host: "www-data@" + rec.SyncAlias, Port: 2222, Key: "/run/meros-sync/id", KnownHosts: "/run/meros-sync/known_hosts"},
			Options: map[string]string{},
		}
		result.Environments = append(result.Environments, env)
	}
	for _, rec := range members {
		if err := m.writeRecord(rec); err != nil {
			return EnvironmentConfigStatus{}, err
		}
		if rec.Status == "ready" {
			if err := m.runLifecycle(rec, runtimeServices(rec, "up", "-d", "--no-deps")); err != nil {
				return EnvironmentConfigStatus{}, fmt.Errorf("attach site to sync network: %w", err)
			}
		}
		current := rec.Environment
		if current == "" {
			current = "development"
		}
		config, err := json.Marshal(map[string]any{
			"portal":              map[string]string{"environment": current},
			"remote_environments": remotes, "sync_templates": templates,
		})
		if err != nil {
			return EnvironmentConfigStatus{}, err
		}
		if err := m.installSyncFiles(rec, key, []byte(knownHosts.String()), config); err != nil {
			return EnvironmentConfigStatus{}, err
		}
		sshDir := filepath.Join(m.root, rec.Slug, "ssh")
		if err := writePrivateFile(filepath.Join(sshDir, "managed_key"), public); err != nil {
			return EnvironmentConfigStatus{}, err
		}
		if rec.SSH.State == "enabled" && rec.Status == "ready" {
			userKeys, fingerprints, err := m.userSSHKeys(rec)
			if err != nil {
				return EnvironmentConfigStatus{}, err
			}
			if _, err := m.configureSSHLocked(rec, SSHRequest{Port: rec.SSH.Port}, userKeys, fingerprints); err != nil {
				return EnvironmentConfigStatus{}, fmt.Errorf("configure SSH for %s: %w", rec.Slug, err)
			}
			rec, err = m.readRecord(rec.Slug)
			if err != nil {
				return EnvironmentConfigStatus{}, err
			}
		} else if rec.SSH.State != "" && rec.SSH.State != "disabled" && rec.SSH.State != "enabled" {
			return EnvironmentConfigStatus{}, fmt.Errorf("%w: resolve interrupted SSH configuration", ErrConflict)
		}
		rec.SyncConfigured = true
		if err := m.writeRecord(rec); err != nil {
			return EnvironmentConfigStatus{}, err
		}
	}
	result.Configured = true
	return result, nil
}

func (m *Manager) groupIdentity(root record) ([]byte, []byte, error) {
	dir := filepath.Join(m.root, root.Slug, "sync-group")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, nil, err
	}
	path := filepath.Join(dir, "id")
	key, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		_, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, nil, err
		}
		block, err := ssh.MarshalPrivateKey(private, "")
		if err != nil {
			return nil, nil, err
		}
		key = pem.EncodeToMemory(block)
		if err := writePrivateFile(path, key); err != nil {
			return nil, nil, err
		}
	} else if err != nil {
		return nil, nil, err
	}
	signer, err := ssh.ParsePrivateKey(key)
	if err != nil || signer.PublicKey().Type() != ssh.KeyAlgoED25519 {
		return nil, nil, errors.New("invalid managed sync identity")
	}
	return key, ssh.MarshalAuthorizedKey(signer.PublicKey()), nil
}

func (m *Manager) ensureSyncNetwork(root record, name string) error {
	out := &boundedOutput{limit: 16384}
	env := m.environment(root, Request{})
	if err := m.runner.Run(m.ctx, m.engine, []string{"network", "ls", "--filter", "name=^" + name + "$", "--format", "{{.Name}}"}, env, out); err != nil {
		return fmt.Errorf("list sync networks: %w", err)
	}
	if strings.TrimSpace(out.buffer.String()) == "" {
		if err := m.runner.Run(m.ctx, m.engine, []string{"network", "create", "--label", "aeris.site.group=" + root.Project, name}, env, io.Discard); err != nil {
			return fmt.Errorf("create sync network: %w", err)
		}
		return nil
	}
	if strings.TrimSpace(out.buffer.String()) != name {
		return errors.New("ambiguous sync network")
	}
	out = &boundedOutput{limit: 4096}
	if err := m.runner.Run(m.ctx, m.engine, []string{"network", "inspect", "--format", `{{index .Labels "aeris.site.group"}}`, name}, env, out); err != nil {
		return fmt.Errorf("inspect sync network: %w", err)
	}
	if strings.TrimSpace(out.buffer.String()) != root.Project {
		return errors.New("sync network does not belong to this group")
	}
	return nil
}

func (m *Manager) removeSyncNetwork(root record) error {
	name := root.SyncNetwork
	env := m.environment(root, Request{})
	out := &boundedOutput{limit: 4096}
	if err := m.runner.Run(m.ctx, m.engine, []string{"network", "ls", "--filter", "name=^" + name + "$", "--format", "{{.Name}}"}, env, out); err != nil {
		return err
	}
	if strings.TrimSpace(out.buffer.String()) == "" {
		return nil
	}
	if strings.TrimSpace(out.buffer.String()) != name {
		return errors.New("ambiguous sync network")
	}
	out = &boundedOutput{limit: 4096}
	if err := m.runner.Run(m.ctx, m.engine, []string{"network", "inspect", "--format", `{{index .Labels "aeris.site.group"}}`, name}, env, out); err != nil {
		return err
	}
	if strings.TrimSpace(out.buffer.String()) != root.Project {
		return errors.New("sync network does not belong to this group")
	}
	return m.runner.Run(m.ctx, m.engine, []string{"network", "rm", name}, env, io.Discard)
}

func (m *Manager) installSyncFiles(rec record, key, knownHosts, config []byte) error {
	dir := filepath.Join(m.root, rec.Slug, "sync-input")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	for name, content := range map[string][]byte{"id": key, "known_hosts": knownHosts, "environments.json": config} {
		if err := writePrivateFile(filepath.Join(dir, name), content); err != nil {
			return err
		}
	}
	// The root helper is networkless and writes only this site's named volume.
	script := `set -eu; for f in id known_hosts environments.json; do install -m 0600 -o "$1" -g "$2" "/source/$f" "/target/.$f.new"; mv -f "/target/.$f.new" "/target/$f"; done`
	setup := rec.Resources.Setup
	if _, err := rec.Resources.total(rec.Environment); err != nil {
		return fmt.Errorf("invalid resource reservation: %w", err)
	}
	args := []string{"run", "--rm", "--network", "none", "--cpus", fmt.Sprintf("%.3f", float64(setup.CPUMillis)/1000),
		"--memory", strconv.FormatInt(setup.MemoryMB, 10) + "m", "--user", "0:0", "--entrypoint", "/bin/sh",
		"--mount", "type=bind,src=" + dir + ",dst=/source,readonly",
		"--mount", "type=volume,src=" + rec.Project + "_sync_data,dst=/target",
		m.runtimeImage(rec)}
	uid, gid := m.runtimeIDs(rec)
	args = append(args, "-c", script, "aeris-sync", uid, gid)
	var output bytes.Buffer
	if err := m.runner.Run(m.ctx, m.engine, args, m.environment(rec, Request{}), &output); err != nil {
		return fmt.Errorf("install private sync files: %w", err)
	}
	return nil
}
