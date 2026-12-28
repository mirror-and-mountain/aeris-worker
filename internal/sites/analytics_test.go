package sites

import (
	"errors"
	"slices"
	"testing"
)

const testAnalyticsWebsiteID = "0b0f6c6e-5d5c-4c58-9a83-2f0d8b7f7e11"

func productionRequest(t *testing.T) Request {
	t.Helper()
	req := validRequest(t)
	allocation := DefaultAllocation("production")
	req.Environment, req.Resources = "production", &allocation
	return req
}

func TestAnalyticsValidation(t *testing.T) {
	valid := []Analytics{{}, {ScriptURL: "https://analytics.example.com/script.js", WebsiteID: testAnalyticsWebsiteID}}
	for _, analytics := range valid {
		if err := analytics.Validate(); err != nil {
			t.Errorf("%#v rejected: %v", analytics, err)
		}
	}
	invalid := []Analytics{
		{ScriptURL: "https://analytics.example.com/script.js"},
		{WebsiteID: testAnalyticsWebsiteID},
		{ScriptURL: "http://analytics.example.com/script.js", WebsiteID: testAnalyticsWebsiteID},
		{ScriptURL: "https://user:pass@analytics.example.com/script.js", WebsiteID: testAnalyticsWebsiteID},
		{ScriptURL: "https://analytics.example.com/script.js?x=1", WebsiteID: testAnalyticsWebsiteID},
		{ScriptURL: "https://analytics.example.com:8443/script.js", WebsiteID: testAnalyticsWebsiteID},
		{ScriptURL: "https://127.0.0.1/script.js", WebsiteID: testAnalyticsWebsiteID},
		{ScriptURL: `https://analytics.example.com/"onload=x`, WebsiteID: testAnalyticsWebsiteID},
		{ScriptURL: "https://analytics.example.com/script.js", WebsiteID: "0B0F6C6E-5D5C-4C58-9A83-2F0D8B7F7E11"},
	}
	for _, analytics := range invalid {
		if err := analytics.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%#v accepted: %v", analytics, err)
		}
	}
}

func TestUpdateAnalyticsRecreatesProductionAppWithTracker(t *testing.T) {
	runner := &fakeRunner{}
	m := newTestManager(t, runner)
	req := productionRequest(t)
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	analytics := Analytics{ScriptURL: "https://analytics.example.com/script.js", WebsiteID: testAnalyticsWebsiteID}
	calls := len(runner.args)
	site, err := m.UpdateAnalytics(req.Slug, analytics)
	if err != nil || site.Status != "ready" || site.Analytics == nil || *site.Analytics != analytics {
		t.Fatalf("analytics update = %#v, %v", site, err)
	}
	recreated := false
	for i, args := range runner.args[calls:] {
		if contains(args, "--force-recreate") && contains(args, appService) &&
			slices.Contains(runner.envs[calls+i], "AERIS_ANALYTICS_SCRIPT_URL="+analytics.ScriptURL) &&
			slices.Contains(runner.envs[calls+i], "AERIS_ANALYTICS_WEBSITE_ID="+analytics.WebsiteID) {
			recreated = true
		}
	}
	if !recreated {
		t.Fatal("production app was not recreated with the tracker variables")
	}

	calls = len(runner.args)
	if _, err := m.UpdateAnalytics(req.Slug, analytics); err != nil || len(runner.args) != calls {
		t.Fatalf("unchanged analytics ran %d commands: %v", len(runner.args)-calls, err)
	}

	site, err = m.UpdateAnalytics(req.Slug, Analytics{})
	if err != nil || site.Analytics != nil {
		t.Fatalf("disable analytics = %#v, %v", site, err)
	}
	rec, err := m.lifecycleRecord(req.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if script, website := analyticsEnvironment(rec); script != "" || website != "" {
		t.Fatalf("disabled analytics still exported %q %q", script, website)
	}
}

func TestUpdateAnalyticsRequiresProduction(t *testing.T) {
	m := newTestManager(t, &fakeRunner{})
	req := validRequest(t)
	if _, err := m.Create(req); err != nil {
		t.Fatal(err)
	}
	m.jobs.Wait()
	_, err := m.UpdateAnalytics(req.Slug, Analytics{ScriptURL: "https://analytics.example.com/script.js", WebsiteID: testAnalyticsWebsiteID})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("development analytics error = %v", err)
	}
	rec := record{Site: Site{Environment: "production", Analytics: &Analytics{ScriptURL: "https://a.example.com/s.js", WebsiteID: testAnalyticsWebsiteID}}, Demo: &demoRecord{}}
	if script, _ := analyticsEnvironment(rec); script != "" {
		t.Fatal("demo environment exported analytics")
	}
}
