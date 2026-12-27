package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestExposedPoolIncident(t *testing.T) {
	ctx := t.Context()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "runnerhub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}
	if err := st.UpsertPool(ctx, core.RunnerPool{ID: "p", Name: "app", Scope: scope}); err != nil {
		t.Fatal(err)
	}
	for _, w := range []core.Worker{
		{ID: "busy", PoolID: "p", RunnerName: "runner-busy", GitHubRunnerID: 1, State: core.WorkerBusy},
		{ID: "idle", PoolID: "p", RunnerName: "runner-idle", GitHubRunnerID: 2, State: core.WorkerReady},
		{ID: "gone", PoolID: "p", RunnerName: "runner-gone", GitHubRunnerID: 3, State: core.WorkerCleanupPending, GitHubDeregistered: true},
	} {
		if err := st.UpsertWorker(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	svc := &Service{Store: st, Exposure: &githubrunner.ExposureStatus{}}
	sample := func(after time.Duration) store.FleetAlert {
		t.Helper()
		now = now.Add(after)
		if err := svc.reconcileFleetAlertsAt(ctx, now); err != nil {
			t.Fatal(err)
		}
		alert, err := st.GetFleetAlert(ctx, "exposed:p")
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
		return alert
	}
	svc.Exposure.SetPool("p", githubrunner.PoolExposure{Answered: true})
	if alert := sample(0); alert.ID != "" {
		t.Fatalf("incident for a private repository: %+v", alert)
	}
	public := []string{"repository is public"}
	svc.Exposure.SetPool("p", githubrunner.PoolExposure{Answered: true, Public: public})
	alert := sample(time.Minute)
	if alert.State != store.FleetAlertActive || alert.Severity != "critical" || alert.Repository != "acme/app" ||
		!strings.Contains(alert.Detail, "repository is public") || !strings.Contains(alert.Detail, "Idle runners still to remove: 1.") ||
		!strings.Contains(alert.Detail, "left running (1): runner-busy.") || strings.Contains(alert.Detail, "runner-gone") {
		t.Fatalf("incident: %+v", alert)
	}
	// After a restart nothing is known until GitHub has answered again.
	svc = &Service{Store: st, Exposure: &githubrunner.ExposureStatus{}}
	sample(time.Minute)
	if alert := sample(10 * time.Minute); alert.State != store.FleetAlertActive {
		t.Fatalf("a restart must not end the incident: %+v", alert)
	}
	svc.Exposure.SetPool("p", githubrunner.PoolExposure{Answered: true})
	if alert := sample(time.Minute); alert.State != store.FleetAlertResolving {
		t.Fatalf("private again: %+v", alert)
	}
	if alert := sample(6 * time.Minute); alert.State != store.FleetAlertResolved {
		t.Fatalf("private again: %+v", alert)
	}
}

const extraRepository = "GitHub runner group additionally allows repository acme/api"

func newExposureFleet(t *testing.T) (*alertFleet, func(githubrunner.PoolExposure)) {
	f := newAlertFleet(t, 1, webhookConfig)
	f.svc.Exposure = &githubrunner.ExposureStatus{}
	return f, func(e githubrunner.PoolExposure) { f.svc.Exposure.SetPool("p00", e) }
}

func TestMismatchAlertBecomesCritical(t *testing.T) {
	f, set := newExposureFleet(t)
	wider := githubrunner.PoolExposure{Answered: true, Wider: map[string]time.Time{extraRepository: f.now}}
	set(wider)
	f.sample()
	alert := f.alert("wider:p00")
	if alert.State != store.FleetAlertActive || alert.Severity != "warning" || strings.Contains(alert.Title, "untrusted") ||
		!strings.Contains(alert.Detail, extraRepository) || !strings.Contains(alert.Detail, "update the pool in RunnerHub, or correct the runner group on GitHub") ||
		!strings.Contains(alert.Detail, "if this lasts 15 minutes") {
		t.Fatalf("mismatch: %+v", alert)
	}
	wider.Lasted = []string{extraRepository}
	set(wider)
	f.sample()
	if alert := f.alert("wider:p00"); alert.Severity != "critical" || strings.Contains(alert.Title, "untrusted") ||
		!strings.Contains(alert.Detail, "update the pool") || !strings.Contains(alert.Detail, "are removed from GitHub") {
		t.Fatalf("mismatch that lasted: %+v", alert)
	}
}

func TestPublicAccessIsAnnouncedAfterAnAcknowledgedMismatch(t *testing.T) {
	f, set := newExposureFleet(t)
	mismatch := githubrunner.PoolExposure{Answered: true, Wider: map[string]time.Time{extraRepository: f.now}, Lasted: []string{extraRepository}}
	set(mismatch)
	f.run(10)
	f.wantEvents("open wider:p00 critical")
	f.act("wider:p00", "acknowledge")

	public := mismatch
	public.Public = []string{"allowlisted repository acme/app is public"}
	set(public)
	f.run(4)
	f.wantOpen(`{"exposed:p00":"active","wider:p00":"resolving"}`)
	f.run(6)
	f.wantOpen(`{"exposed:p00":"active"}`)
	events := map[string]string{}
	for {
		d, ok, err := f.st.ClaimFleetAlertDelivery(t.Context(), "", f.now, f.now.Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		events[d.Event+" "+d.Alert.ID+" "+d.Alert.Severity] = d.Alert.Detail
	}
	if len(events) != 2 || !strings.Contains(events["open exposed:p00 critical"], "acme/app is public") ||
		!strings.Contains(events["resolve wider:p00 critical"], "tracked as its own alert") {
		t.Fatalf("events %q", events)
	}
	// Private again, while the mismatch is still there.
	set(mismatch)
	f.run(10)
	f.wantOpen(`{"wider:p00":"active"}`)
	set(githubrunner.PoolExposure{Answered: true})
	f.run(10)
	f.wantOpen(`{}`)
}

func TestRepositoryThatTheAppCannotSeeRaisesAWarning(t *testing.T) {
	f, set := newExposureFleet(t)
	set(githubrunner.PoolExposure{Missing: []string{"acme/deleted"}})
	f.run(7)
	alert := f.alert("unseen:p00")
	if alert.State != store.FleetAlertActive || alert.Severity != "warning" || !strings.Contains(alert.Title, "pool-p00") ||
		!strings.Contains(alert.Detail, "acme/deleted") || !strings.Contains(alert.Detail, "Remove the repository from pool pool-p00, correct its name") {
		t.Fatalf("%+v", alert)
	}
	f.svc.Exposure = &githubrunner.ExposureStatus{} // Restart.
	f.run(10)
	f.wantOpen(`{"unseen:p00":"active"}`)
	set(githubrunner.PoolExposure{Answered: true})
	f.run(10)
	f.wantOpen(`{}`)
}

func TestUnclearAnswerAfterRestartKeepsTheIncident(t *testing.T) {
	f, set := newExposureFleet(t)
	set(githubrunner.PoolExposure{Answered: true, Public: []string{"repository is public"}})
	f.run(2)
	f.svc.Exposure = &githubrunner.ExposureStatus{}
	set(githubrunner.PoolExposure{Missing: []string{"acme/deleted"}})
	f.run(10)
	f.wantOpen(`{"exposed:p00":"active","unseen:p00":"active"}`)
}

type forkCatalog struct {
	apiFakeCatalog
	run bool
	err error
}

func (c forkCatalog) ForkPullRequestWorkflows(context.Context, string, string) (bool, error) {
	return c.run, c.err
}

func TestPreflightWarnsAboutForkWorkflowsWithoutBlocking(t *testing.T) {
	for name, tc := range map[string]struct {
		catalog forkCatalog
		want    string
	}{
		"allowed":       {forkCatalog{run: true}, "runs workflows from fork pull requests"},
		"blocked":       {forkCatalog{}, ""},
		"no permission": {forkCatalog{err: &githubrunner.CatalogStatusError{Status: 403}}, "Not checked"},
	} {
		t.Run(name, func(t *testing.T) {
			svc := &Service{Catalog: tc.catalog}
			status, _ := svc.evaluateBackendGitHub(t.Context(), "acme", "app", 0, nil)
			if status.Status != "ready" || len(status.Blockers) != 0 {
				t.Fatalf("the setting must never block: %+v", status)
			}
			if got := strings.Join(status.Warnings, " "); (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Fatalf("warnings %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRuntimeHealthNamesRepositoriesThatRunForkPullRequests(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	pool := core.RunnerPool{ID: "p", Name: "shared", GitHubInstallationID: 7, Scope: core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"},
		AllowedRepositories: []string{"acme/open", "acme/closed", "acme/unknown"}}
	if err := st.UpsertPool(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st, Exposure: &githubrunner.ExposureStatus{}}
	svc.Exposure.SetForkWorkflows("acme/open", githubrunner.ForkWorkflowsAllowed)
	svc.Exposure.SetForkWorkflows("acme/closed", githubrunner.ForkWorkflowsBlocked)
	w := httptest.NewRecorder()
	svc.runtimeHealth(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(w.Body.String(), `"forkWorkflows":{"allowed":["acme/open"],"not_checked":["acme/unknown"]}`) {
		t.Fatal(w.Body.String())
	}
}

func TestSecondPublicRepositoryIsAnnouncedAfterAnAcknowledgment(t *testing.T) {
	f, set := newExposureFleet(t)
	public := func(names ...string) {
		e := githubrunner.PoolExposure{Answered: true, PublicSources: names}
		for _, name := range names {
			e.Public = append(e.Public, "allowlisted repository "+name+" is public")
		}
		set(e)
	}
	public("acme/app")
	f.run(10)
	f.wantEvents("open exposed:p00 critical")
	f.act("exposed:p00", "acknowledge")
	f.run(10)
	f.wantEvents()

	public("acme/app", "acme/api")
	f.run(2)
	f.wantEvents("open exposed:p00 critical")
	if alert := f.alert("exposed:p00"); !alert.AcknowledgedAt.IsZero() || !strings.Contains(alert.Detail, "acme/api") {
		t.Fatalf("%+v", alert)
	}
	f.act("exposed:p00", "acknowledge")
	// Fewer, or the same again, is nothing new.
	public("acme/app")
	f.run(5)
	public("acme/app", "acme/api")
	f.run(300)
	f.wantEvents()
	if f.alert("exposed:p00").AcknowledgedAt.IsZero() {
		t.Fatal("acknowledgment lost")
	}
}
