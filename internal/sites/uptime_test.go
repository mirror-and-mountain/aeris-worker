package sites

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func uptimeFixture(t *testing.T) (*Manager, Site) {
	t.Helper()
	m := newTestManager(t, &fakeRunner{})
	m.uptimeCancel()
	<-m.uptimeDone
	site, err := m.Create(validRequest(t))
	if err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	site, err = m.Get(site.Slug)
	if err != nil {
		t.Fatal(err)
	}
	return m, site
}

func enableUptime(t *testing.T, m *Manager, site Site) UptimeStatus {
	t.Helper()
	enabled := true
	status, err := m.ConfigureUptime(site.Slug, UptimeRequest{
		Enabled: &enabled, Token: "10000000-0000-4000-8000-000000000001", ExpectedURL: site.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	return status
}

func uptimeSample(t *testing.T, m *Manager, slug string, at time.Time) uptimeRecord {
	t.Helper()
	if err := m.checkSiteUptime(context.Background(), slug, at); err != nil {
		t.Fatal(err)
	}
	state, err := m.readUptimeLocked(slug)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func TestUptimeRequiresOptInAndThreeConsecutiveFailuresAndPersistsRecovery(t *testing.T) {
	m, site := uptimeFixture(t)
	probes := 0
	m.probeUptime = func(context.Context, record) error {
		probes++
		return errors.New("private diagnostic detail")
	}
	at := time.Now().UTC()
	if state := uptimeSample(t, m, site.Slug, at); state.Enabled || probes != 0 {
		t.Fatalf("disabled monitor probed the environment: %+v, probes=%d", state, probes)
	}
	enableUptime(t, m, site)
	for attempt := 0; attempt < 3; attempt++ {
		state := uptimeSample(t, m, site.Slug, at.Add(time.Duration(attempt)*time.Minute))
		if state.ConsecutiveFailures != attempt+1 || (state.State == "down") != (attempt == 2) {
			t.Fatalf("failure threshold not respected at attempt %d: %+v", attempt+1, state)
		}
	}
	state := uptimeSample(t, m, site.Slug, at.Add(3*time.Minute))
	if state.Sequence != 1 || len(state.Transitions) != 1 || state.Transitions[0].State != "down" {
		t.Fatalf("duplicate/missing down event: %+v", state)
	}
	uptimeSample(t, m, site.Slug, at.Add(3*time.Minute+30*time.Second))
	if probes != 4 {
		t.Fatalf("monitor did not respect its interval: %d probes", probes)
	}
	m.probeUptime = func(context.Context, record) error { return nil }
	state = uptimeSample(t, m, site.Slug, at.Add(4*time.Minute))
	if state.State != "up" || state.Sequence != 2 || state.ConsecutiveFailures != 0 || state.Transitions[1].State != "up" {
		t.Fatalf("missing recovery: %+v", state)
	}
	reopened, err := (&Manager{root: m.root}).readUptimeLocked(site.Slug)
	if err != nil || reopened.Sequence != 2 || reopened.Outage {
		t.Fatalf("monitor state was not durable: %+v, %v", reopened, err)
	}
	again := enableUptime(t, m, site)
	if again.Sequence != 2 {
		t.Fatal("idempotent configuration reset history")
	}
}

func TestUptimePausesForPlannedStopsButDetectsUnexpectedContainerStops(t *testing.T) {
	m, site := uptimeFixture(t)
	enableUptime(t, m, site)
	m.probeUptime = func(context.Context, record) error { return errors.New("unavailable") }
	at := time.Now().UTC()
	if _, err := m.Operate(site.Slug, "stop"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		state := uptimeSample(t, m, site.Slug, at.Add(time.Duration(i)*time.Minute))
		if state.State != "paused" || state.Sequence != 0 || state.ConsecutiveFailures != 0 {
			t.Fatalf("planned stop produced downtime: %+v", state)
		}
	}
	if _, err := m.Operate(site.Slug, "start"); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	rec, err := m.readRecord(site.Slug)
	if err == nil {
		rec.Status = "stopped"
		err = m.writeRecord(rec)
	}
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	for i := 4; i < 7; i++ {
		uptimeSample(t, m, site.Slug, at.Add(time.Duration(i)*time.Minute))
	}
	state, _ := m.readUptimeLocked(site.Slug)
	if state.State != "down" || state.Sequence != 1 {
		t.Fatalf("unexpected stop was incorrectly treated as planned: %+v", state)
	}
}

func TestUptimeSuccessfulSamplesResetTheFailureThresholdWithoutFalseRecovery(t *testing.T) {
	m, site := uptimeFixture(t)
	enableUptime(t, m, site)
	at := time.Now().UTC()
	for i, failures := range []int{0, 1, 2, 0, 1, 2, 0} {
		m.probeUptime = func(context.Context, record) error {
			if failures != 0 {
				return errors.New("temporary failure")
			}
			return nil
		}
		state := uptimeSample(t, m, site.Slug, at.Add(time.Duration(i)*time.Minute))
		if state.ConsecutiveFailures != failures || state.Sequence != 0 || state.Outage {
			t.Fatalf("intermittent failure triggered an outage or recovery at sample %d: %+v", i, state)
		}
	}
}

func TestUptimeDiscardsProbesOverlappingOperationsAndPreferenceChanges(t *testing.T) {
	m, site := uptimeFixture(t)
	enableUptime(t, m, site)
	at := time.Now().UTC()
	m.probeUptime = func(context.Context, record) error {
		op, err := m.emergency.begin(context.Background(), site.Slug)
		if err != nil {
			return err
		}
		m.emergency.finish(op)
		return errors.New("planned interruption")
	}
	state := uptimeSample(t, m, site.Slug, at)
	if state.ConsecutiveFailures != 0 || state.CheckedAt != nil {
		t.Fatalf("overlapping operation was counted as a failure: %+v", state)
	}
	m.probeUptime = func(context.Context, record) error {
		enabled := false
		_, err := m.ConfigureUptime(site.Slug, UptimeRequest{
			Enabled: &enabled, Token: "10000000-0000-4000-8000-000000000002", ExpectedURL: site.URL,
		})
		if err != nil {
			t.Fatal(err)
		}
		return errors.New("stale failure")
	}
	state = uptimeSample(t, m, site.Slug, at.Add(time.Minute))
	if state.Enabled || state.Sequence != 0 || state.CheckedAt != nil || state.State != "disabled" {
		t.Fatalf("disabled preference was overwritten: %+v", state)
	}
}

func TestUptimeChecksPauseForActiveBackupSyncAndEmergencyFences(t *testing.T) {
	m, site := uptimeFixture(t)
	enableUptime(t, m, site)
	m.probeUptime = func(context.Context, record) error {
		t.Fatal("maintenance must not make an HTTP probe")
		return nil
	}
	op, err := m.emergency.begin(context.Background(), site.Slug)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	state := uptimeSample(t, m, site.Slug, at)
	m.emergency.finish(op)
	if state.State != "paused" || state.Sequence != 0 {
		t.Fatalf("active operation was not paused: %+v", state)
	}
	m.mu.Lock()
	m.syncRuns[site.Slug] = &portalSyncRun{}
	m.mu.Unlock()
	state = uptimeSample(t, m, site.Slug, at.Add(time.Minute))
	if state.State != "paused" {
		t.Fatalf("sync fence was not paused: %+v", state)
	}
	m.mu.Lock()
	delete(m.syncRuns, site.Slug)
	m.mu.Unlock()
	if _, err := m.emergency.request(site.Slug); err != nil {
		t.Fatal(err)
	}
	state = uptimeSample(t, m, site.Slug, at.Add(2*time.Minute))
	if state.State != "paused" {
		t.Fatalf("emergency intent was not paused: %+v", state)
	}
}

func TestUptimeChecksPauseForUnresolvedRuntimeUpgrade(t *testing.T) {
	m, site := uptimeFixture(t)
	enableUptime(t, m, site)
	m.probeUptime = func(context.Context, record) error {
		t.Fatal("an unresolved runtime upgrade must not be probed")
		return nil
	}
	rec, err := m.readRecord(site.Slug)
	if err != nil {
		t.Fatal(err)
	}
	rec.Status = "failed"
	rec.RuntimeUpgradeID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	state := uptimeSample(t, m, site.Slug, time.Now().UTC())
	if state.State != "paused" || state.Sequence != 0 {
		t.Fatalf("unresolved runtime upgrade was not paused: %+v", state)
	}
}

func TestUptimeConfigurationValidatesIdentityAndBoundsRetainedHistory(t *testing.T) {
	m, site := uptimeFixture(t)
	enabled := true
	if _, err := m.ConfigureUptime(site.Slug, UptimeRequest{
		Enabled: &enabled, Token: "10000000-0000-4000-8000-000000000001", ExpectedURL: "https://another.example.test",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("accepted a different environment address: %v", err)
	}
	if _, err := m.ConfigureUptime("../elsewhere", UptimeRequest{Enabled: &enabled, Token: "not-a-token"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("accepted invalid monitoring identity: %v", err)
	}
	enableUptime(t, m, site)
	state, _ := m.readUptimeLocked(site.Slug)
	at := time.Now().UTC()
	state.Sequence, state.Outage, state.State = 101, true, "down"
	for sequence := uint64(2); sequence <= 101; sequence++ {
		kind := "up"
		if sequence%2 == 1 {
			kind = "down"
		}
		state.Transitions = append(state.Transitions, UptimeTransition{Sequence: sequence, State: kind, At: at.Add(-time.Hour)})
	}
	if err := m.writeUptimeLocked(site.Slug, state); err != nil {
		t.Fatal(err)
	}
	m.probeUptime = func(context.Context, record) error { return nil }
	state = uptimeSample(t, m, site.Slug, at)
	if state.Sequence != 102 || len(state.Transitions) != 100 || state.Transitions[0].Sequence != 3 {
		t.Fatalf("history not bounded/ordered: %+v", state)
	}
}

func TestUptimeReadinessProbeUsesLocalPortAndDoesNotFollowRedirects(t *testing.T) {
	targetHits := 0
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", target.URL)
		w.WriteHeader(http.StatusFound)
	}))
	defer server.Close()
	_, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := waitForSite(ctx, port); err != nil {
		t.Fatal(fmt.Errorf("redirect should count as a responding application: %w", err))
	}
	if targetHits != 0 {
		t.Fatal("probe followed a redirect outside the owned runtime")
	}
}

func TestSiteReadinessProbeAcceptsSlowResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(3500 * time.Millisecond)
		w.WriteHeader(http.StatusMovedPermanently)
	}))
	defer server.Close()

	port := server.Listener.Addr().(*net.TCPAddr).Port
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	if err := waitForSite(ctx, port); err != nil {
		t.Fatalf("slow successful response should count as ready: %v", err)
	}
}

func TestSiteReadinessProbeRespectsContextDeadline(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()

	port := server.Listener.Addr().(*net.TCPAddr).Port
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := waitForSite(ctx, port); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked probe should respect its context deadline: %v", err)
	}
}
