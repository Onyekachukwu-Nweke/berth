package usecase

import (
	"strings"
	"testing"
)

func TestCanonicalEnvironment(t *testing.T) {
	for in, want := range map[string]string{
		"production": "production", "Prod": "production", "prd": "production", "LIVE": "production",
		"staging": "staging", "stage": "staging", "STG": "staging",
		"development": "development", "dev": "development", "develop": "development",
		// main is a branch, not an alias: it must never resolve to production.
		"main": "main", "qa": "qa", "UAT": "uat",
	} {
		if got := CanonicalEnvironment(in); got != want {
			t.Errorf("CanonicalEnvironment(%q) = %q, want %q", in, got, want)
		}
	}
	if got := CanonicalEnvironment("  live  "); got != "production" {
		t.Errorf("surrounding spaces aren't trimmed: %q", got)
	}
	if !SameEnvironment("prod", "Production") || SameEnvironment("prod", "staging") || SameEnvironment("main", "production") {
		t.Error("SameEnvironment disagrees with the alias table")
	}
}

// The agency fixture's acme rule is "production" -> acme-prod. A repo that
// calls it "prod" matches the same rule, and a developer may deploy "prod"
// there and nowhere else.
func TestAliases_RuleMatchesTheRepoSpelling(t *testing.T) {
	a, _, _ := agencyFixture(t)
	p, _ := a.Policy()
	target, ok := p.TargetFor("agency", "acme-site", "prod")
	if !ok || target.ServerID != "acme-prod" {
		t.Fatalf("TargetFor(prod) = %+v, %v; want acme-prod via the production rule", target, ok)
	}
	if err := a.CheckDeploy(dev, "agency", "acme-site", "prod", "acme-prod"); err != nil {
		t.Errorf("deploying prod to the production server: %v", err)
	}
	if err := a.CheckDeploy(dev, "agency", "acme-site", "live", "shared-dev"); !IsForbidden(err) {
		t.Errorf("deploying live (production) to the dev box = %v, want a refusal", err)
	}
	if err := a.CheckDeploy(dev, "agency", "acme-site", "dev", "shared-dev"); err != nil {
		t.Errorf("deploying dev to the development server: %v", err)
	}
}

// A repo override spelled differently still overrides its client's rule.
func TestAliases_RepoOverrideBeatsClientRuleAcrossSpellings(t *testing.T) {
	a, _, _ := agencyFixture(t)
	if err := a.SaveRepoRule(RepoRule{Owner: "agency", Repo: "acme-site", Environment: "dev", ServerID: "acme-prod"}); err != nil {
		t.Fatal(err)
	}
	p, _ := a.Policy()
	targets := p.TargetsFor("agency", "acme-site")
	n := 0
	for _, tg := range targets {
		if SameEnvironment(tg.Environment, "development") {
			n++
			if tg.ServerID != "acme-prod" || tg.Source != "repo" {
				t.Errorf("development target = %+v, want the repo override", tg)
			}
		}
	}
	if n != 1 {
		t.Errorf("got %d development targets, want one: %+v", n, targets)
	}
}

// "dev" next to an existing "development" is the same environment twice.
func TestAliases_SavingASecondSpellingIsRefused(t *testing.T) {
	a, _, _ := agencyFixture(t)
	err := a.SaveEnvRule(EnvRule{ClientID: "acme", Environment: "dev", ServerID: "shared-dev"})
	if !IsForbidden(err) || !strings.Contains(err.Error(), "development") {
		t.Errorf("SaveEnvRule(dev) = %v, want a refusal naming development", err)
	}
	// The same name (any case) is an update, not a duplicate.
	if err := a.SaveEnvRule(EnvRule{ClientID: "acme", Environment: "Development", ServerID: "shared-dev"}); err != nil {
		t.Errorf("re-saving development: %v", err)
	}
	// Another client has its own environments.
	if err := a.SaveEnvRule(EnvRule{ClientID: "globex", Environment: "dev", ServerID: "shared-dev"}); err != nil {
		t.Errorf("globex dev: %v", err)
	}
}

func TestAliases_EveryProductionSpellingGatesMigrations(t *testing.T) {
	h := Hook{When: HookMigration}
	for _, env := range []string{"production", "prod", "prd", "live"} {
		if !h.RequiresConfirmation(env) {
			t.Errorf("migration in %q not gated", env)
		}
	}
	for _, env := range []string{"staging", "dev", "main", "qa"} {
		if h.RequiresConfirmation(env) {
			t.Errorf("migration in %q gated; only production is", env)
		}
	}
}

// Targets take the repo's own spelling, and the repo's environments without a
// server are listed apart.
func TestMergeGitHubEnvironments(t *testing.T) {
	view := TargetsView{Targets: []Target{
		{Environment: "production", ServerID: "acme-prod", Source: "client"},
		{Environment: "development", ServerID: "shared-dev", Source: "client"},
	}}
	MergeGitHubEnvironments(&view, []string{"prod", "development", "qa", "Preview"})

	if view.Targets[0].Environment != "prod" || view.Targets[0].Rule != "production" {
		t.Errorf("production target = %+v, want the repo's name prod under the production rule", view.Targets[0])
	}
	if view.Targets[1].Environment != "development" || view.Targets[1].Rule != "" {
		t.Errorf("development target = %+v, want it unchanged", view.Targets[1])
	}
	if strings.Join(view.Unassigned, ",") != "Preview,qa" {
		t.Errorf("unassigned = %v, want Preview,qa", view.Unassigned)
	}
}
