package sites

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type splitRunner interface {
	RunSplit(context.Context, string, []string, []string, io.Writer, io.Writer) error
}

func (m *Manager) UpdateWordPressAddress(slug, expectedCurrentURL, newURL string) (Site, error) {
	if !m.publicURLs || !validPublicURL(newURL) || expectedCurrentURL == "" {
		return Site{}, fmt.Errorf("%w: a public HTTPS origin and worker public URL opt-in are required", ErrInvalid)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.lifecycleRecord(slug)
	if err != nil {
		return Site{}, err
	}
	if err := m.syncConflictLocked(rec); err != nil {
		return Site{}, err
	}
	if rec.Status != "ready" {
		return Site{}, fmt.Errorf("%w: site must be ready", ErrConflict)
	}
	if rec.URL != expectedCurrentURL && !(rec.URL == newURL && rec.PreviousURL == expectedCurrentURL) {
		return Site{}, fmt.Errorf("%w: site URL no longer matches expected_url", ErrConflict)
	}
	home, err := m.readWPOption(rec, "home")
	if err != nil {
		return Site{}, fmt.Errorf("read WordPress home: %w", err)
	}
	siteURL, err := m.readWPOption(rec, "siteurl")
	if err != nil {
		return Site{}, fmt.Errorf("read WordPress siteurl: %w", err)
	}
	if home != rec.URL || siteURL != rec.URL {
		return Site{}, fmt.Errorf("%w: WordPress URL does not match the worker record", ErrConflict)
	}
	if rec.URL == newURL {
		return m.siteWithReservationLocked(rec)
	}
	if rec.ManagedIngress && rec.ManagedIngressHostname == "" {
		hostname, err := managedIngressHostname(rec)
		if err != nil {
			return Site{}, fmt.Errorf("%w: cannot determine the managed ingress hostname", ErrConflict)
		}
		rec.ManagedIngressHostname = hostname
	}
	if err := m.backupAddressDatabase(rec); err != nil {
		return Site{}, fmt.Errorf("back up database before address update: %w", err)
	}
	oldURL := rec.URL
	if strings.HasPrefix(oldURL, "http://") {
		if err := m.backupAddressConfig(rec); err != nil {
			return Site{}, fmt.Errorf("back up WordPress configuration before address update: %w", err)
		}
	}
	rec.Status = "operating"
	rec.Operation = "address"
	rec.Error = ""
	if err := m.writeRecord(rec); err != nil {
		return Site{}, err
	}
	if strings.HasPrefix(oldURL, "http://") {
		code := `$p="/var/www/html/public/wp-config.php"; $s=file_get_contents($p); if ($s===false || !str_starts_with($s,"<?php")) exit(1); $m='$_SERVER["HTTPS"] = "on";'; if (!str_contains($s,$m)) { $s="<?php\n".$m."\n".substr($s,5); if (file_put_contents($p,$s,LOCK_EX)!==strlen($s)) exit(1); }`
		args := []string{"compose", "-p", rec.Project, "-f", filepath.Join(m.runtimeTemplates(rec), "compose.yaml"), "exec", "-T", "wordpress", "php", "-r", code}
		if err := m.runner.Run(m.ctx, m.engine, args, m.environment(rec, Request{}), io.Discard); err != nil {
			return Site{}, m.addressFailure(rec, err)
		}
	}
	operations := [][]string{
		{"search-replace", oldURL, newURL, "--all-tables-with-prefix", "--skip-columns=guid", "--precise"},
		{"option", "update", "home", newURL},
		{"option", "update", "siteurl", newURL},
	}
	for _, args := range operations {
		if err := m.runAddressWP(rec, args, io.Discard); err != nil {
			return Site{}, m.addressFailure(rec, err)
		}
	}
	home, err = m.readWPOption(rec, "home")
	if err != nil || home != newURL {
		return Site{}, m.addressFailure(rec, errors.Join(err, errors.New("WordPress home verification failed")))
	}
	siteURL, err = m.readWPOption(rec, "siteurl")
	if err != nil || siteURL != newURL {
		return Site{}, m.addressFailure(rec, errors.Join(err, errors.New("WordPress siteurl verification failed")))
	}
	rec.URL, rec.PreviousURL, rec.Status, rec.Error, rec.Operation = newURL, oldURL, "ready", "", ""
	if err := m.writeRecord(rec); err != nil {
		return Site{}, errors.Join(ErrAddressPartial, err)
	}
	return m.siteWithReservationLocked(rec)
}

func (m *Manager) readWPOption(rec record, option string) (string, error) {
	output := &boundedOutput{limit: 4096}
	if err := m.runAddressWP(rec, []string{"option", "get", option}, output); err != nil {
		return "", err
	}
	return strings.TrimSpace(output.buffer.String()), nil
}

func (m *Manager) runAddressWP(rec record, command []string, output io.Writer) error {
	return m.runAddressWPContext(m.ctx, rec, command, output)
}

func (m *Manager) runAddressWPContext(ctx context.Context, rec record, command []string, output io.Writer) error {
	args := []string{"compose", "-p", rec.Project, "-f", filepath.Join(m.runtimeTemplates(rec), "compose.yaml"), "exec", "-T", "wordpress", "wp", "--path=/var/www/html/public", "--skip-plugins", "--skip-themes"}
	args = append(args, command...)
	if err := m.runner.Run(ctx, m.engine, args, m.environment(rec, Request{}), output); err != nil {
		return fmt.Errorf("WordPress address command failed: %w", err)
	}
	return nil
}

func (m *Manager) backupAddressDatabase(rec record) error {
	runner, ok := m.runner.(splitRunner)
	if !ok {
		return errors.New("runner cannot separate backup output from diagnostics")
	}
	dir := filepath.Join(m.root, rec.Slug, "address-backups")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	suffix, err := randomHex(12)
	if err != nil {
		return err
	}
	backup, err := os.OpenFile(filepath.Join(dir, suffix+".sql"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	log, err := os.OpenFile(filepath.Join(m.root, rec.Slug, "address.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		backup.Close()
		return err
	}
	script := `export MYSQL_PWD="$MARIADB_PASSWORD"; exec mariadb-dump --skip-ssl --host=127.0.0.1 --user="$MARIADB_USER" --single-transaction --routines --triggers -- "$MARIADB_DATABASE"`
	args := []string{"compose", "-p", rec.Project, "-f", filepath.Join(m.runtimeTemplates(rec), "compose.yaml"), "exec", "-T", "mariadb", "sh", "-c", script}
	runErr := runner.RunSplit(m.ctx, m.engine, args, m.environment(rec, Request{}), backup, log)
	info, statErr := backup.Stat()
	if statErr == nil && info.Size() == 0 {
		statErr = errors.New("database backup was empty")
	}
	syncErr := backup.Sync()
	closeErr := backup.Close()
	logErr := log.Close()
	return errors.Join(runErr, statErr, syncErr, closeErr, logErr)
}

func (m *Manager) backupAddressConfig(rec record) error {
	runner, ok := m.runner.(splitRunner)
	if !ok {
		return errors.New("runner cannot separate backup output from diagnostics")
	}
	suffix, err := randomHex(12)
	if err != nil {
		return err
	}
	path := filepath.Join(m.root, rec.Slug, "address-backups", suffix+"-wp-config.php")
	backup, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	log, err := os.OpenFile(filepath.Join(m.root, rec.Slug, "address.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		backup.Close()
		return err
	}
	args := []string{"compose", "-p", rec.Project, "-f", filepath.Join(m.runtimeTemplates(rec), "compose.yaml"), "exec", "-T", "wordpress", "cat", "/var/www/html/public/wp-config.php"}
	runErr := runner.RunSplit(m.ctx, m.engine, args, m.environment(rec, Request{}), backup, log)
	syncErr := backup.Sync()
	closeErr := backup.Close()
	logErr := log.Close()
	return errors.Join(runErr, syncErr, closeErr, logErr)
}

func (m *Manager) addressFailure(rec record, cause error) error {
	rec.Status = "failed"
	rec.Error = ErrAddressPartial.Error()
	var stopErr error
	if rec.SSH.State != "" && rec.SSH.State != "disabled" {
		if err := m.runSSH(rec, []string{"rm", "-s", "-f", "ssh"}, io.Discard); err != nil {
			stopErr = fmt.Errorf("stop SSH after address failure: %w", err)
		}
	}
	return errors.Join(ErrAddressPartial, cause, stopErr, m.writeRecord(rec))
}
