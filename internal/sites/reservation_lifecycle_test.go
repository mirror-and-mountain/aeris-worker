package sites

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
)

func TestReservationsRetainCapacityWhenNonproductionStopped(t *testing.T) {
	runner := &fakeRunner{}
	m := newTestManager(t, runner)
	req := validRequest(t)
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	allocation, _ := req.Resources.total("development")
	status, err := m.ResourceStatus()
	if err != nil || status.Reserved != allocation || !status.EnvironmentReservations {
		t.Fatalf("initial environment reservation: %#v %v", status, err)
	}
	stopped, err := m.Operate(req.Slug, "stop")
	if err != nil || stopped.ReservedResources == nil ||
		stopped.ReservedResources.CPUMillis != allocation.CPUMillis ||
		stopped.ReservedResources.MemoryMB != allocation.MemoryMB {
		t.Fatalf("stopped credit: %#v %v", stopped, err)
	}
	status, err = m.ResourceStatus()
	if err != nil || status.Reserved != allocation {
		t.Fatalf("stopped reservation: %#v %v", status, err)
	}
	m.hostBudget = allocation
	if _, err := m.Operate(req.Slug, "start"); err != nil {
		t.Fatal(err)
	}
	status, err = m.ResourceStatus()
	if err != nil || status.Reserved != allocation {
		t.Fatalf("restart reservation: %#v %v", status, err)
	}
}

func TestReservationsRetainInstalledDiskUntilPurge(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	m.quota, m.diskBudgetMB = &fakeQuota{}, 1024
	m.siteUID, m.siteGID = strconv.Itoa(os.Getuid()), strconv.Itoa(os.Getgid())
	req := validRequest(t)
	req.Resources.DiskMB = 1024
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	if _, err := m.Operate(req.Slug, "stop"); err != nil {
		t.Fatal(err)
	}
	status, err := m.ResourceStatus()
	if err != nil || status.DiskReservedMB != 1024 || status.DiskRemainingMB != 0 {
		t.Fatalf("retained disk: %#v %v", status, err)
	}
	if err := m.Purge(req.Slug, req.Slug); err != nil {
		t.Fatal(err)
	}
	status, err = m.ResourceStatus()
	if err != nil || status.DiskReservedMB != 0 {
		t.Fatalf("purged disk: %#v %v", status, err)
	}
}

func TestReservationsProductionAndUncertainStopsRetainCapacity(t *testing.T) {
	for _, environment := range []string{"production", "staging"} {
		t.Run(environment, func(t *testing.T) {
			runner := &fakeRunner{}
			m := newTestManager(t, runner)
			req := validRequest(t)
			req.Environment = environment
			allocation := DefaultAllocation(environment)
			req.Resources = &allocation
			if _, err := m.Create(req); err != nil {
				t.Fatal(err)
			}
			m.jobs.Wait()
			if environment == "staging" {
				runner.err = errors.New("stop uncertain")
			}
			_, err := m.Operate(req.Slug, "stop")
			if (environment == "staging") != (err != nil) {
				t.Fatalf("stop: %v", err)
			}
			total, _ := allocation.total(environment)
			status, err := m.ResourceStatus()
			if err != nil || status.Reserved != total {
				t.Fatalf("reservation: %#v %v", status, err)
			}
		})
	}
}

type sidecarRunner struct{ *fakeRunner }

func (r sidecarRunner) Run(ctx context.Context, engine string, args, env []string, out io.Writer) error {
	if contains(args, "ps") {
		_, err := io.WriteString(out, `[{"Service":"wordpress","State":"exited"},{"Service":"mariadb","State":"exited"},{"Service":"editor","State":"running"}]`)
		return err
	}
	return r.fakeRunner.Run(ctx, engine, args, env, out)
}

func TestStopRetainsCapacityWhenSidecarRemains(t *testing.T) {
	m := newTestManager(t, sidecarRunner{&fakeRunner{}})
	root := environmentReservationFixture(t, m, "ready")
	if _, err := m.Operate(root.Slug, "stop"); !errors.Is(err, ErrConflict) {
		t.Fatalf("stop: %v", err)
	}
	status, err := m.ResourceStatus()
	total, _ := root.Resources.total("development")
	if err != nil || status.Reserved != total {
		t.Fatalf("sidecar reservation: %#v %v", status, err)
	}
}

func TestConcurrentRestartsKeepTheirExistingReservations(t *testing.T) {
	runner := &fakeRunner{}
	m := newTestManager(t, runner)
	allocation := DefaultAllocation("staging")
	total, _ := allocation.total("staging")
	m.hostBudget = ServiceLimit{CPUMillis: 2 * total.CPUMillis, MemoryMB: 2 * total.MemoryMB}
	for _, slug := range []string{"first", "second"} {
		if err := os.Mkdir(filepath.Join(m.root, slug), 0700); err != nil {
			t.Fatal(err)
		}
		rec := record{Site: Site{Slug: slug, Environment: "staging", Status: "stopped", Resources: allocation}, Project: "aeris-" + slug + "-012345abcdef", ConfirmedStopped: true}
		if err := m.writeRecord(rec); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, slug := range []string{"first", "second"} {
		wg.Add(1)
		go func(i int, slug string) { defer wg.Done(); _, errs[i] = m.Operate(slug, "start") }(i, slug)
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("restart existing reservations: %v", errs)
	}
	status, err := m.ResourceStatus()
	if err != nil || status.Reserved != m.hostBudget {
		t.Fatalf("concurrent restart reservations: %#v %v", status, err)
	}
}

func TestStoppedResizeEnforcesHostingSizeIdentity(t *testing.T) {
	runner := &runtimeRunner{output: `[{"Service":"wordpress","State":"exited"},{"Service":"mariadb","State":"exited"}]`}
	m := newTestManager(t, runner)
	rec := environmentReservationFixture(t, m, "stopped")
	rec.Environment = "production"
	rec.Resources = DefaultAllocation("production")
	rec.SizeID = "basic"
	rec.ConfirmedStopped = true
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	m.hostBudget, _ = rec.Resources.total("production")
	m.hostingSizePolicy = HostingSizePolicy{"production": {
		"basic":    {MaxEnvironments: 1, Resources: rec.Resources},
		"standard": {MaxEnvironments: 1, Resources: rec.Resources},
	}}
	if _, err := m.UpdateHostingSize(rec.Slug, "missing", rec.Resources); !errors.Is(err, ErrConflict) {
		t.Fatalf("unknown size accepted: %v", err)
	}
	site, err := m.UpdateHostingSize(rec.Slug, "standard", rec.Resources)
	if err != nil || site.SizeID != "standard" {
		t.Fatalf("same-allocation size change failed: %#v %v", site, err)
	}
	persisted, err := m.readRecord(rec.Slug)
	if err != nil || persisted.SizeID != "standard" {
		t.Fatalf("changed size identity was not persisted: %#v %v", persisted, err)
	}
	changed := rec.Resources
	changed.WordPress.MemoryMB++
	if _, err := m.UpdateResources(rec.Slug, changed); !errors.Is(err, ErrConflict) {
		t.Fatalf("unclassified resize bypassed policy: %v", err)
	}
}

func TestStoppedResizeUsesOnlyRetainedCredit(t *testing.T) {
	for _, environment := range []string{"development", "production"} {
		t.Run(environment, func(t *testing.T) {
			runner := &runtimeRunner{output: `[{"Service":"wordpress","State":"exited"},{"Service":"mariadb","State":"exited"}]`}
			m := newTestManager(t, runner)
			rec := environmentReservationFixture(t, m, "stopped")
			rec.Environment = environment
			rec.Resources = DefaultAllocation(environment)
			rec.SizeID = "basic"
			rec.ConfirmedStopped = true
			if err := m.writeRecord(rec); err != nil {
				t.Fatal(err)
			}

			old, _ := rec.Resources.total(environment)
			m.hostBudget = old
			next := rec.Resources
			next.WordPress.MemoryMB++
			if _, err := m.UpdateResources(rec.Slug, next); !errors.Is(err, ErrConflict) {
				t.Fatalf("over budget resize: %v", err)
			}
			m.hostBudget.MemoryMB++
			site, err := m.UpdateResources(rec.Slug, next)
			if err != nil || site.Resources != next {
				t.Fatalf("resize: %#v %v", site, err)
			}
			if site.SizeID != "" {
				t.Fatalf("resize retained an unverified hosting size: %q", site.SizeID)
			}
			want := old.MemoryMB + 1
			if site.ReservedResources == nil || site.ReservedResources.MemoryMB != want {
				t.Fatalf("credit: %#v", site.ReservedResources)
			}
		})
	}
}

func TestManagedDNSResizeReportsOverheadAndUsesExactCapacity(t *testing.T) {
	for _, environment := range []string{"development", "production"} {
		for _, managedDNS := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/dns=%t", environment, managedDNS), func(t *testing.T) {
				runner := &runtimeRunner{output: `[{"Service":"wordpress","State":"exited"},{"Service":"mariadb","State":"exited"},{"Service":"dns-proxy","State":"exited"}]`}
				m := newTestManager(t, runner)
				rec := environmentReservationFixture(t, m, "stopped")
				rec.Environment = environment
				rec.Resources = DefaultAllocation(environment)
				rec.ConfirmedStopped = true
				rec.DNSProxyEnabled = managedDNS
				if err := m.writeRecord(rec); err != nil {
					t.Fatal(err)
				}
				site, err := m.siteWithReservationLocked(rec)
				overhead := ServiceLimit{}
				if managedDNS {
					overhead = dnsProxyResourceLimit
				}
				if err != nil || site.ResourceOverhead == nil || *site.ResourceOverhead != overhead {
					t.Fatalf("reported overhead: %#v %v", site.ResourceOverhead, err)
				}
				total, _ := rec.Resources.total(environment)
				wantCredit := ReservationCredit{total.CPUMillis + overhead.CPUMillis, total.MemoryMB + overhead.MemoryMB, 0}
				if site.ReservedResources == nil || *site.ReservedResources != wantCredit {
					t.Fatalf("retained credit: %#v, want %#v", site.ReservedResources, wantCredit)
				}
				next := rec.Resources
				next.SSH.MemoryMB = 1024
				total, _ = next.total(environment)
				m.hostBudget = ServiceLimit{total.CPUMillis + overhead.CPUMillis, total.MemoryMB + overhead.MemoryMB - 1}
				if _, err := m.UpdateResources(rec.Slug, next); !errors.Is(err, ErrInsufficientResources) {
					t.Fatalf("over-budget resize: %v", err)
				}
				m.hostBudget.MemoryMB++
				resized, err := m.UpdateResources(rec.Slug, next)
				if err != nil || resized.Resources != next || resized.ResourceOverhead == nil || *resized.ResourceOverhead != overhead {
					t.Fatalf("exact-capacity resize: %#v %v", resized, err)
				}
			})
		}
	}
}

func TestCapacityRejectionsDoNotChangeStoppedRecord(t *testing.T) {
	runner := &runtimeRunner{output: `[{"Service":"wordpress","State":"exited"},{"Service":"mariadb","State":"exited"}]`}
	m := newTestManager(t, runner)
	rec := environmentReservationFixture(t, m, "stopped")
	rec.ConfirmedStopped = false
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	m.hostBudget, _ = rec.Resources.total(rec.Environment)
	before, err := os.ReadFile(filepath.Join(m.root, rec.Slug, "site.json"))
	if err != nil {
		t.Fatal(err)
	}
	next := rec.Resources
	next.WordPress.MemoryMB++
	if _, err := m.UpdateResources(rec.Slug, next); !errors.Is(err, ErrInsufficientResources) {
		t.Fatalf("resize admission: %v", err)
	}
	after, err := os.ReadFile(filepath.Join(m.root, rec.Slug, "site.json"))
	if err != nil || string(before) != string(after) {
		t.Fatal("rejected resize modified the record")
	}
	rec.ConfirmedStopped = true
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	m.hostBudget.MemoryMB--
	before, _ = os.ReadFile(filepath.Join(m.root, rec.Slug, "site.json"))
	if _, err := m.Operate(rec.Slug, "start"); !errors.Is(err, ErrInsufficientResources) {
		t.Fatalf("start admission: %v", err)
	}
	after, err = os.ReadFile(filepath.Join(m.root, rec.Slug, "site.json"))
	if err != nil || string(before) != string(after) {
		t.Fatal("rejected start modified the record")
	}
}
