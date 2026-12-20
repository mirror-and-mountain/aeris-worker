package cli

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mirror-and-mountain/aeris-worker/internal/runtimerelease"
)

type fakeRuntimeDefault struct {
	snapshot        *runtimerelease.Snapshot
	selected        *runtimerelease.Snapshot
	defaultErr      error
	selectErr       error
	selectCalls     int
	selectedRef     string
	selectedVersion string
}

func (f *fakeRuntimeDefault) DefaultRuntimeRelease() (*runtimerelease.Snapshot, error) {
	return f.snapshot, f.defaultErr
}

func (f *fakeRuntimeDefault) SetDefaultRuntimeRelease(_ context.Context, reference, version string) (*runtimerelease.Snapshot, error) {
	f.selectCalls++
	f.selectedRef = reference
	f.selectedVersion = version
	if f.selectErr != nil {
		return nil, f.selectErr
	}
	return f.selected, nil
}

func TestConfigureBundledRuntimeAppliesAndPinsProfileRelease(t *testing.T) {
	reference := "ghcr.io/mirror-and-mountain/aeris-worker-release@sha256:" + strings.Repeat("a", 64)
	manager := &fakeRuntimeDefault{
		selected: &runtimerelease.Snapshot{Reference: reference,
			Manifest: runtimerelease.Manifest{Version: "v1.2.3"}},
	}
	if err := configureBundledRuntime(context.Background(), manager, reference, "v1.2.3"); err != nil {
		t.Fatal(err)
	}
	if manager.selectCalls != 1 || manager.selectedRef != reference || manager.selectedVersion != "v1.2.3" {
		t.Fatalf("profile runtime was not selected: %#v", manager)
	}
}

func TestRuntimeProvisioningReadinessAllowsForReleaseValidation(t *testing.T) {
	if got := initialWorkerReadinessTimeout(installationConfig{}); got != 20*time.Second {
		t.Fatalf("ordinary worker readiness timeout = %s", got)
	}
	if got := initialWorkerReadinessTimeout(installationConfig{RuntimeReference: "selected"}); got != 11*time.Minute {
		t.Fatalf("provisioned runtime readiness timeout = %s", got)
	}
}

func TestConfigureBundledRuntimeIsIdempotentAndRejectsChangedSelection(t *testing.T) {
	reference := "ghcr.io/mirror-and-mountain/aeris-worker-release@sha256:" + strings.Repeat("b", 64)
	manager := &fakeRuntimeDefault{snapshot: &runtimerelease.Snapshot{Reference: reference,
		Manifest: runtimerelease.Manifest{Version: "v2.0.0"}}}
	if err := configureBundledRuntime(context.Background(), manager, reference, "v2.0.0"); err != nil {
		t.Fatal(err)
	}
	if manager.selectCalls != 0 {
		t.Fatal("matching installed default was fetched again")
	}
	if err := configureBundledRuntime(context.Background(), manager, reference, "v1.2.3"); err == nil {
		t.Fatal("accepted a different profile release over the installed default")
	}
	if manager.selectCalls != 0 {
		t.Fatal("changed selection attempted to overwrite the installed default")
	}
}

func TestConfigureBundledRuntimeFailsClosedOnInvalidOrUnavailableSelection(t *testing.T) {
	reference := "ghcr.io/mirror-and-mountain/aeris-worker-release@sha256:" + strings.Repeat("c", 64)
	manager := &fakeRuntimeDefault{}
	for _, selection := range [][2]string{{"", ""}, {reference, ""}, {"wrong", "v1.2.3"}, {reference, "latest"}} {
		candidate := &fakeRuntimeDefault{}
		err := configureBundledRuntime(context.Background(), candidate, selection[0], selection[1])
		if selection == [2]string{"", ""} {
			if err != nil {
				t.Fatalf("empty optional selection rejected: %v", err)
			}
		} else if err == nil {
			t.Fatalf("invalid selection accepted: %#v", selection)
		}
		if candidate.selectCalls != 0 {
			t.Fatalf("invalid selection made a runtime request: %#v", candidate)
		}
	}
	manager.defaultErr = errors.New("unavailable")
	if err := configureBundledRuntime(context.Background(), manager, reference, "v1.2.3"); err == nil {
		t.Fatal("ignored unavailable existing default")
	}
	manager.defaultErr = nil
	manager.selectErr = errors.New("fetch failed")
	if err := configureBundledRuntime(context.Background(), manager, reference, "v1.2.3"); err == nil {
		t.Fatal("ignored runtime fetch failure")
	}
}
