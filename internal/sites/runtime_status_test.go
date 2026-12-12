package sites

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const healthyRuntimeJSON = `[{"Service":"wordpress","State":"running","Health":""},{"Service":"mariadb","State":"running","Health":"healthy"},{"Service":"dev-tools","State":"running","Health":""}]`

type runtimeRunner struct {
	output string
	err    error
	calls  int
}

func (r *runtimeRunner) Run(ctx context.Context, _ string, args, _ []string, output io.Writer) error {
	r.calls++
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("runtime inspection needs a deadline")
	}
	if !contains(args, "ps") || !contains(args, "--all") {
		return errors.New("status inspection attempted a mutation")
	}
	if r.err != nil {
		return r.err
	}
	_, err := io.WriteString(output, r.output)
	return err
}

func TestRuntimeStatusObservesContainersInsteadOfSavedReady(t *testing.T) {
	tests := []struct {
		name, output, want string
	}{
		{"running", healthyRuntimeJSON, "ready"},
		{"stopped", `[{"Service":"wordpress","State":"exited"},{"Service":"mariadb","State":"exited"},{"Service":"dev-tools","State":"exited"}]`, "stopped"},
		{"removed", `[]`, "removed"},
		{"empty", "", "removed"},
		{"partial", `[{"Service":"wordpress","State":"running"},{"Service":"mariadb","State":"exited"}]`, "failed"},
		{"unhealthy", strings.Replace(healthyRuntimeJSON, `"healthy"`, `"unhealthy"`, 1), "failed"},
		{"starting", strings.Replace(healthyRuntimeJSON, `"healthy"`, `"starting"`, 1), "failed"},
		{"paused", strings.Replace(healthyRuntimeJSON, `"running"`, `"paused"`, 1), "failed"},
		{"ndjson", "{\"Service\":\"wordpress\",\"State\":\"running\"}\n{\"Service\":\"mariadb\",\"State\":\"running\",\"Health\":\"healthy\"}\n{\"Service\":\"dev-tools\",\"State\":\"running\"}\n", "ready"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runner := &runtimeRunner{output: tt.output}
			m := newTestManager(t, runner)
			rec := runtimeFixture(t, m, "ready")
			got, err := m.Get(rec.Slug)
			if err != nil || got.Status != tt.want {
				t.Fatalf("Get = %#v, %v; want %s", got, err, tt.want)
			}
			sites, err := m.List()
			if err != nil || len(sites) != 1 || sites[0].Status != tt.want {
				t.Fatalf("List = %#v, %v", sites, err)
			}
			if tt.want == "failed" && got.Error == "" {
				t.Fatal("degraded runtime has no explanation")
			}
			saved, err := m.readRecord(rec.Slug)
			if err != nil {
				t.Fatal(err)
			}
			if tt.want == "stopped" || tt.want == "removed" {
				if saved.Status != tt.want {
					t.Fatal("observed lifecycle state was not reconciled for subsequent start commands")
				}
			}
		})
	}
}

func TestRuntimeStatusDoesNotRequireDevelopmentToolsOutsideDevelopment(t *testing.T) {
	for _, environment := range []string{"staging", "production"} {
		t.Run(environment, func(t *testing.T) {
			runner := &runtimeRunner{output: `[{"Service":"wordpress","State":"running"},{"Service":"mariadb","State":"running","Health":"healthy"}]`}
			m := newTestManager(t, runner)
			rec := runtimeFixture(t, m, "ready")
			rec.Environment = environment
			if err := m.writeRecord(rec); err != nil {
				t.Fatal(err)
			}
			got, err := m.Get(rec.Slug)
			if err != nil || got.Status != "ready" {
				t.Fatalf("Get = %#v, %v", got, err)
			}
		})
	}
}

func TestRuntimeStatusRequiresManagedDNS(t *testing.T) {
	for _, tt := range []struct {
		name, output, want string
	}{
		{"missing", healthyRuntimeJSON, "failed"},
		{"stopped", strings.TrimSuffix(healthyRuntimeJSON, "]") + `,{"Service":"dns-proxy","State":"exited"}]`, "failed"},
		{"unverified", strings.TrimSuffix(healthyRuntimeJSON, "]") + `,{"Service":"dns-proxy","State":"running"}]`, "failed"},
		{"healthy", strings.TrimSuffix(healthyRuntimeJSON, "]") + `,{"Service":"dns-proxy","State":"running","Health":"healthy"}]`, "ready"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := newTestManager(t, &runtimeRunner{output: tt.output})
			rec := runtimeFixture(t, m, "ready")
			rec.DNSProxyEnabled = true
			if err := m.writeRecord(rec); err != nil {
				t.Fatal(err)
			}

			got, err := m.Get(rec.Slug)
			if err != nil || got.Status != tt.want {
				t.Fatalf("Get = %#v, %v; want %s", got, err, tt.want)
			}
			saved, err := m.readRecord(rec.Slug)
			if err != nil || saved.Status != "ready" {
				t.Fatalf("DNS outage changed durable lifecycle state: %#v, %v", saved, err)
			}
		})
	}
}

func TestRuntimeStatusPersistsNonDNSFailuresDuringDNSOutage(t *testing.T) {
	output := `[{"Service":"wordpress","State":"exited"},{"Service":"mariadb","State":"running","Health":"healthy"},{"Service":"dev-tools","State":"running"}]`
	m := newTestManager(t, &runtimeRunner{output: output})
	rec := runtimeFixture(t, m, "ready")
	rec.DNSProxyEnabled = true
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Get(rec.Slug); err != nil {
		t.Fatal(err)
	}
	saved, err := m.readRecord(rec.Slug)
	if err != nil || saved.Status != "failed" {
		t.Fatalf("non-DNS failure was not persisted: %#v, %v", saved, err)
	}
}

func TestRuntimeStatusRecoversObservedFailure(t *testing.T) {
	tests := []struct {
		name, output, want string
	}{
		{"healthy", healthyRuntimeJSON, "ready"},
		{"still unhealthy", strings.Replace(healthyRuntimeJSON, `"healthy"`, `"starting"`, 1), "failed"},
		{"stopped", `[{"Service":"wordpress","State":"exited"},{"Service":"mariadb","State":"exited"},{"Service":"dev-tools","State":"exited"}]`, "stopped"},
		{"removed", `[]`, "removed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runner := &runtimeRunner{output: tt.output}
			m := newTestManager(t, runner)
			rec := runtimeFixture(t, m, "failed")
			rec.Error = observedRuntimeFailure
			if err := m.writeRecord(rec); err != nil {
				t.Fatal(err)
			}
			got, err := m.Get(rec.Slug)
			if err != nil || got.Status != tt.want {
				t.Fatalf("Get = %#v, %v; want %s", got, err, tt.want)
			}
			saved, err := m.readRecord(rec.Slug)
			if err != nil || saved.Status != tt.want || (tt.want == "failed" && saved.Error != observedRuntimeFailure) || (tt.want != "failed" && saved.Error != "") {
				t.Fatalf("unexpected saved state: %#v, %v", saved, err)
			}
		})
	}
}

func TestRuntimeStatusObservedFailureDoesNotClearOperationFences(t *testing.T) {
	for _, field := range []string{"operation", "runtime-upgrade"} {
		t.Run(field, func(t *testing.T) {
			runner := &runtimeRunner{output: healthyRuntimeJSON}
			m := newTestManager(t, runner)
			rec := runtimeFixture(t, m, "failed")
			rec.Error = observedRuntimeFailure
			if field == "operation" {
				rec.Operation = "restore"
			} else {
				rec.RuntimeUpgradeID = "01234567-89ab-cdef-0123-456789abcdef"
			}
			if err := m.writeRecord(rec); err != nil {
				t.Fatal(err)
			}
			got, err := m.Get(rec.Slug)
			if err != nil || got.Status != "failed" || runner.calls != 0 {
				t.Fatalf("fenced failure changed: %#v, %v; inspection calls=%d", got, err, runner.calls)
			}
		})
	}
}

func TestRuntimeStatusObservedFailureWaitsForManagedDNS(t *testing.T) {
	runner := &runtimeRunner{output: healthyRuntimeJSON}
	m := newTestManager(t, runner)
	rec := runtimeFixture(t, m, "failed")
	rec.Error, rec.DNSProxyEnabled = observedRuntimeFailure, true
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	got, err := m.Get(rec.Slug)
	if err != nil || got.Status != "failed" {
		t.Fatalf("DNS outage cleared failure: %#v, %v", got, err)
	}
	saved, err := m.readRecord(rec.Slug)
	if err != nil || saved.Status != "failed" || saved.Error != observedRuntimeFailure {
		t.Fatalf("DNS outage changed saved failure: %#v, %v", saved, err)
	}
	runner.output = strings.TrimSuffix(healthyRuntimeJSON, "]") + `,{"Service":"dns-proxy","State":"running","Health":"healthy"}]`
	got, err = m.Get(rec.Slug)
	if err != nil || got.Status != "ready" || got.Error != "" {
		t.Fatalf("healthy DNS did not clear observed failure: %#v, %v", got, err)
	}
}

func TestRuntimeStatusObservedFailureRequiresSuccessfulInspection(t *testing.T) {
	runner := &runtimeRunner{err: errors.New("engine unavailable")}
	m := newTestManager(t, runner)
	rec := runtimeFixture(t, m, "failed")
	rec.Error = observedRuntimeFailure
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Get(rec.Slug); err == nil {
		t.Fatal("accepted a failed runtime inspection")
	}
	saved, err := m.readRecord(rec.Slug)
	if err != nil || saved.Status != "failed" || saved.Error != observedRuntimeFailure {
		t.Fatalf("inspection failure changed saved state: %#v, %v", saved, err)
	}
}

func TestRuntimeStatusPreservesPendingAndFailedOperations(t *testing.T) {
	for _, state := range []string{"provisioning", "operating", "purging", "purge_failed", "failed"} {
		t.Run(state, func(t *testing.T) {
			runner := &runtimeRunner{err: errors.New("must not inspect")}
			m := newTestManager(t, runner)
			rec := runtimeFixture(t, m, state)
			rec.Error = "An operation requires inspection."
			if err := m.writeRecord(rec); err != nil {
				t.Fatal(err)
			}
			got, err := m.Get(rec.Slug)
			if err != nil || got.Status != state || got.Error != rec.Error || runner.calls != 0 {
				t.Fatalf("Get = %#v, %v; inspection calls = %d", got, err, runner.calls)
			}
		})
	}
}

func TestRuntimeStatusDoesNotInventSuccessWhenInspectionFails(t *testing.T) {
	for _, output := range []string{"invalid JSON", `[{"Service":"wordpress"}]`} {
		runner := &runtimeRunner{output: output}
		m := newTestManager(t, runner)
		rec := runtimeFixture(t, m, "ready")
		if _, err := m.Get(rec.Slug); err == nil {
			t.Fatal("accepted malformed runtime response")
		}
		runner.err = errors.New("engine unavailable")
		if _, err := m.List(); err == nil {
			t.Fatal("reported saved ready state when engine inspection failed")
		}
		saved, err := m.readRecord(rec.Slug)
		if err != nil || saved.Status != "ready" {
			t.Fatalf("uncertain inspection changed durable state: %#v, %v", saved, err)
		}
	}
}

func TestRuntimeStatusDetectsExternallyStartedSite(t *testing.T) {
	runner := &runtimeRunner{output: healthyRuntimeJSON}
	m := newTestManager(t, runner)
	rec := runtimeFixture(t, m, "stopped")
	got, err := m.Get(rec.Slug)
	if err != nil || got.Status != "ready" {
		t.Fatalf("Get = %#v, %v", got, err)
	}
}

func runtimeFixture(t *testing.T, m *Manager, state string) record {
	t.Helper()
	rec := record{Site: Site{Slug: "example-site", Status: state}, Project: "aeris-example-site-012345abcdef"}
	if err := os.MkdirAll(filepath.Join(m.root, rec.Slug), 0700); err != nil {
		t.Fatal(err)
	}
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	return rec
}
