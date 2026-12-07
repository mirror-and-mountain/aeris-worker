package sites

import (
	"errors"
	"testing"
)

func TestManagedIngressRemainsBoundAcrossAddressChange(t *testing.T) {
	t.Setenv("AERIS_EXPERIMENTAL_PUBLIC_SITE_URLS", "true")
	for _, legacy := range []bool{false, true} {
		name := "new-record"
		if legacy {
			name = "legacy-record"
		}
		t.Run(name, func(t *testing.T) {
			runner := &addressRunner{}
			m := newTestManager(t, runner)
			req := validRequest(t)
			req.PublicURL, req.ManagedIngress = "https://old.example.test", true
			if _, err := m.Create(req); err != nil {
				t.Fatal(err)
			}
			m.jobs.Wait()
			rec, err := m.readRecord(req.Slug)
			if err != nil || rec.ManagedIngressHostname != "old.example.test" {
				t.Fatalf("created ingress binding = %q, %v", rec.ManagedIngressHostname, err)
			}
			if legacy {
				rec.ManagedIngressHostname = ""
				if err := m.writeRecord(rec); err != nil {
					t.Fatal(err)
				}
			}
			runner.home, runner.siteURL = req.PublicURL, req.PublicURL
			if _, err := m.UpdateWordPressAddress(req.Slug, req.PublicURL, "https://new.example.test"); err != nil {
				t.Fatal(err)
			}
			rec, err = m.readRecord(req.Slug)
			if err != nil || rec.ManagedIngressHostname != "old.example.test" || !rec.ManagedIngress {
				t.Fatalf("address change lost ingress binding: %#v, %v", rec, err)
			}
			if err := m.ReleaseManagedIngress(req.Slug, "new.example.test", true); !errors.Is(err, ErrInvalid) {
				t.Fatalf("new hostname released old ingress: %v", err)
			}
			if err := m.Purge(req.Slug, req.Slug); !errors.Is(err, ErrConflict) {
				t.Fatalf("wrong-host release cleared purge guard: %v", err)
			}
			if err := m.ReleaseManagedIngress(req.Slug, "old.example.test", true); err != nil {
				t.Fatalf("old hostname could not release ingress: %v", err)
			}
			if err := m.ReleaseManagedIngress(req.Slug, "old.example.test", true); err != nil {
				t.Fatalf("repeated release failed: %v", err)
			}
			if err := m.ReleaseManagedIngress(req.Slug, "new.example.test", true); !errors.Is(err, ErrInvalid) {
				t.Fatalf("wrong hostname accepted after release: %v", err)
			}
			if err := m.Purge(req.Slug, req.Slug); err != nil {
				t.Fatalf("purge after release: %v", err)
			}
		})
	}
}

func TestManagedIngressRequiresPublicURLAndLegacyReleaseFallsBack(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	req := validRequest(t)
	req.ManagedIngress = true
	if _, err := m.Create(req); !errors.Is(err, ErrInvalid) {
		t.Fatalf("managed ingress without public URL accepted: %v", err)
	}

	t.Setenv("AERIS_EXPERIMENTAL_PUBLIC_SITE_URLS", "true")
	m = newTestManager(t, &fakeRunner{})
	req.PublicURL = "https://legacy.example.test"
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	rec, err := m.readRecord(req.Slug)
	if err != nil {
		t.Fatal(err)
	}
	rec.ManagedIngressHostname = ""
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	if err := m.ReleaseManagedIngress(req.Slug, "legacy.example.test", true); err != nil {
		t.Fatalf("legacy URL fallback failed: %v", err)
	}
	rec, err = m.readRecord(req.Slug)
	if err != nil || rec.ManagedIngressHostname != "legacy.example.test" || rec.ManagedIngress {
		t.Fatalf("legacy release did not retain hostname: %#v, %v", rec, err)
	}
	rec.URL = "https://new.example.test"
	rec.Status = "operating"
	if err := m.writeRecord(rec); err != nil {
		t.Fatal(err)
	}
	if err := m.ReleaseManagedIngress(req.Slug, "legacy.example.test", true); err != nil {
		t.Fatalf("repeated release during operation failed: %v", err)
	}
	if err := m.ReleaseManagedIngress(req.Slug, "new.example.test", true); !errors.Is(err, ErrInvalid) {
		t.Fatalf("changed hostname accepted after release: %v", err)
	}
}
