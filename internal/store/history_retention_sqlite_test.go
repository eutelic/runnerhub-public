//go:build !localtest

package store

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/core"
)

const testHistoryRetention = 200 * 24 * time.Hour

type historyFixture struct {
	*testing.T
	s        *SQLite
	now, old time.Time // old lies past the limit.
}

func newHistoryFixture(t *testing.T) historyFixture {
	t.Helper()
	s, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	now := time.Now().UTC()
	return historyFixture{T: t, s: s, now: now, old: now.Add(-testHistoryRetention - time.Hour)}
}

func (f historyFixture) must(err error) {
	f.Helper()
	if err != nil {
		f.Fatal(err)
	}
}

func (f historyFixture) exec(query string, args ...any) {
	f.Helper()
	_, err := f.s.db.ExecContext(f.Context(), query, args...)
	f.must(err)
}

// saveWorker stores w with its own update time in the updated_at column too.
func (f historyFixture) saveWorker(w core.Worker) {
	f.Helper()
	f.must(f.s.UpsertWorker(f.Context(), w))
	f.exec(`UPDATE workers SET updated_at=? WHERE id=?`, w.UpdatedAt.Format(time.RFC3339Nano), w.ID)
}

// fillPools makes KeptPoolWorkers newer workers, so that age alone decides.
func (f historyFixture) fillPools(pools ...string) {
	f.Helper()
	for _, pool := range pools {
		for i := range KeptPoolWorkers {
			f.saveWorker(core.Worker{ID: fmt.Sprintf("new-%s-%02d", pool, i), PoolID: pool, State: core.WorkerDeleted, CreatedAt: f.now, UpdatedAt: f.now.Add(-time.Hour)})
		}
	}
}

func (f historyFixture) prune(opts RetentionOptions) HistoryPruneResult {
	f.Helper()
	res, err := f.s.PruneRetention(f.Context(), f.now, opts)
	f.must(err)
	return res.History
}

func (f historyFixture) column(query string) (out []string) {
	f.Helper()
	rows, err := f.s.db.QueryContext(f.Context(), query)
	f.must(err)
	defer rows.Close()
	for rows.Next() {
		var v string
		f.must(rows.Scan(&v))
		out = append(out, v)
	}
	f.must(rows.Err())
	return out
}

func TestPruneHistoryDeletesOnlySettledOldWorkers(t *testing.T) {
	f := newHistoryFixture(t)
	ctx := t.Context()
	f.fillPools("p")
	for _, state := range []core.HostState{core.HostOnline, core.HostArchived, core.HostOffline, core.HostDraining, core.HostEnrolling, core.HostError} {
		f.must(f.s.UpsertHost(ctx, core.Host{ID: string(state), State: state,
			PendingLostCleanup: []core.LostWorkerCleanup{{WorkerID: "keep pending on " + string(state)}}}))
	}
	recent := f.now.Add(-testHistoryRetention + time.Hour)
	settled := func(id string) core.Worker {
		return core.Worker{ID: id, PoolID: "p", HostID: "online", State: core.WorkerDeleted, CleanupOutcome: core.CleanupOutcomeRemoved,
			CreatedAt: f.old, StartedAt: f.old, CompletedAt: f.old, UpdatedAt: f.old, GitHubRunnerID: 7, FailureReason: "old failure"}
	}
	for id, change := range map[string]func(*core.Worker){
		"delete settled":        func(*core.Worker) {},
		"delete already gone":   func(w *core.Worker) { w.CleanupOutcome, w.ProviderHandle = core.CleanupOutcomeAlreadyGone, "container" },
		"delete no outcome":     func(w *core.Worker) { w.CleanupOutcome = "" },
		"delete archived host":  func(w *core.Worker) { w.HostID = "archived" },
		"delete host is gone":   func(w *core.Worker) { w.HostID = "removed" },
		"keep unknown outcome":  func(w *core.Worker) { w.CleanupOutcome, w.ProviderHandle = "", "container" },
		"keep failed":           func(w *core.Worker) { w.State = core.WorkerFailed },
		"keep busy":             func(w *core.Worker) { w.State = core.WorkerBusy },
		"keep completed":        func(w *core.Worker) { w.State = core.WorkerCompleted },
		"keep no state":         func(w *core.Worker) { w.State = "" },
		"keep lost":             func(w *core.Worker) { w.HostLostAt = f.old },
		"keep unconfirmed":      func(w *core.Worker) { w.UnconfirmedCreate = true },
		"keep cleanup pending":  func(w *core.Worker) { w.CleanupOutcome = core.CleanupOutcomePending },
		"keep cleanup failed":   func(w *core.Worker) { w.CleanupOutcome = core.CleanupOutcomeFailed },
		"keep unverified":       func(w *core.Worker) { w.CleanupOutcome = core.CleanupOutcomeUnverified },
		"keep cleanup error":    func(w *core.Worker) { w.CleanupError = "denied" },
		"keep cleanup retry":    func(w *core.Worker) { w.CleanupRetry = &core.ProviderCleanupRetry{Attempts: 1} },
		"keep GitHub retry":     func(w *core.Worker) { w.GitHubDeregistrationRetry = &core.GitHubDeregistrationRetry{Attempts: 1} },
		"keep diagnostics":      func(w *core.Worker) { w.JobDiagnostics = &core.JobDiagnostics{RunnerLog: "tail", CapturedAt: f.now} },
		"keep offline host":     func(w *core.Worker) { w.HostID = "offline" },
		"keep draining host":    func(w *core.Worker) { w.HostID = "draining" },
		"keep enrolling host":   func(w *core.Worker) { w.HostID = "enrolling" },
		"keep host in error":    func(w *core.Worker) { w.HostID = "error" },
		"keep changed lately":   func(w *core.Worker) { w.UpdatedAt = recent },
		"keep completed lately": func(w *core.Worker) { w.CompletedAt = recent },
		"keep seen lately":      func(w *core.Worker) { w.ProviderSeenAt = recent },
		"keep future time":      func(w *core.Worker) { w.StartedAt = f.now.AddDate(3, 0, 0) },
		"keep no creation":      func(w *core.Worker) { w.CreatedAt = time.Time{} },
		"keep unset clock":      func(w *core.Worker) { w.CreatedAt = time.Unix(3600, 0).UTC() },
		"keep small pool":       func(w *core.Worker) { w.PoolID = "small" },

		"keep pending on online": func(*core.Worker) {},
		"keep retry":             func(*core.Worker) {},
		"keep command":           func(*core.Worker) {},
		"keep audit":             func(*core.Worker) {},
		"keep saved lately":      func(*core.Worker) {},
		"keep no saved time":     func(*core.Worker) {},
		"keep odd saved time":    func(*core.Worker) {},
		"keep unreadable":        func(*core.Worker) {},
		"keep unreadable time":   func(*core.Worker) {},
	} {
		w := settled(id)
		change(&w)
		f.saveWorker(w)
	}
	if ok, err := f.s.ClaimInfraRetry(ctx, InfraRetry{ID: "r", WorkerID: "keep retry", CreatedAt: f.now, UpdatedAt: f.now}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	f.exec(`INSERT INTO agent_commands(id,host_id,worker_id,command_type,payload,created_at,acked_at) VALUES('c','online','keep command','delete','','','')`)
	f.must(f.s.AppendAudit(ctx, core.AuditEvent{ResourceType: "worker", ResourceID: "keep audit", CreatedAt: f.now}))
	f.must(f.s.AppendAudit(ctx, core.AuditEvent{ResourceType: "pool", ResourceID: "delete settled", CreatedAt: f.now}))
	f.exec(`UPDATE workers SET updated_at=? WHERE id='keep saved lately'`, recent.Format(time.RFC3339Nano))
	f.exec(`UPDATE workers SET updated_at=? WHERE id='keep changed lately'`, f.old.Format(time.RFC3339Nano))
	f.exec(`UPDATE workers SET updated_at='' WHERE id='keep no saved time'`)
	f.exec(`UPDATE workers SET updated_at='2020-13-40' WHERE id='keep odd saved time'`)
	f.exec(`UPDATE workers SET data='[]' WHERE id='keep unreadable'`)
	f.exec(`UPDATE workers SET data=json_set(data,'$.startedAt','yesterday') WHERE id='keep unreadable time'`)

	all := f.column(`SELECT id FROM workers ORDER BY id`)
	if res := f.prune(RetentionOptions{}); res.Deleted != nil || !slices.Equal(f.column(`SELECT id FROM workers ORDER BY id`), all) {
		t.Fatalf("history was deleted without the setting: %+v", res)
	}
	res := f.prune(RetentionOptions{HistoryRetention: testHistoryRetention})
	left := f.column(`SELECT id FROM workers ORDER BY id`)
	for _, id := range all {
		if strings.HasPrefix(id, "delete") == slices.Contains(left, id) {
			t.Errorf("%s: kept=%v", id, slices.Contains(left, id))
		}
	}
	if res.Deleted["workers"] != 5 || res.Next != (HistoryCursor{}) {
		t.Errorf("result %+v", res)
	}
	// A row whose saved time is newer is not past the limit.
	if want := int64(len(left) - KeptPoolWorkers - 1); res.Kept != want {
		t.Errorf("kept %d old rows, want %d", res.Kept, want)
	}
}

func TestPruneHistoryKeepsNewestWorkersOfEachPool(t *testing.T) {
	f := newHistoryFixture(t)
	for i := range KeptPoolWorkers + 5 {
		f.saveWorker(core.Worker{ID: fmt.Sprintf("w%03d", i), PoolID: "p", State: core.WorkerDeleted,
			CreatedAt: f.old.AddDate(0, 0, -i), UpdatedAt: f.old.AddDate(0, 0, -i)})
	}
	f.prune(RetentionOptions{HistoryRetention: testHistoryRetention})
	left := f.column(`SELECT id FROM workers ORDER BY id`)
	if len(left) != KeptPoolWorkers || left[len(left)-1] != fmt.Sprintf("w%03d", KeptPoolWorkers-1) {
		t.Fatalf("left %d: %v", len(left), left)
	}
}

// A quiet host in a busy pool keeps the worker that names its runner's version.
func TestPruneHistoryKeepsLatestRunnerOfEachHost(t *testing.T) {
	f := newHistoryFixture(t)
	f.fillPools("p", "other")
	for _, host := range []string{"quiet", "refused", "containers"} {
		f.must(f.s.UpsertHost(t.Context(), core.Host{ID: host, State: core.HostOnline}))
	}
	want := []string{"keep microVM", "keep other pool", "keep quiet", "keep refused"}
	for id, change := range map[string]func(*core.Worker){
		"keep quiet":      func(*core.Worker) {},
		"keep other pool": func(w *core.Worker) { w.PoolID = "other" },
		"keep microVM": func(w *core.Worker) {
			w.Isolation, w.UpdatedAt = core.IsolationMicroVM, f.old.Add(time.Minute)
		},
		"keep refused": func(w *core.Worker) {
			w.HostID, w.GitHubRunnerVersion, w.RefusedRunnerVersion = "refused", "", "2.300.0"
		},
		"delete older":           func(w *core.Worker) { w.UpdatedAt = f.old.Add(-time.Hour) },
		"delete newer unnamed":   func(w *core.Worker) { w.UpdatedAt, w.GitHubRunnerVersion = f.old.Add(time.Minute), "" },
		"delete container":       func(w *core.Worker) { w.HostID, w.Isolation = "containers", core.IsolationContainerTrusted },
		"delete host is unknown": func(w *core.Worker) { w.HostID = "removed" },
	} {
		w := core.Worker{ID: id, PoolID: "p", HostID: "quiet", State: core.WorkerDeleted, CleanupOutcome: core.CleanupOutcomeRemoved,
			Isolation: core.IsolationHostPersistent, GitHubRunnerVersion: "2.300.0", CreatedAt: f.old.Add(-time.Hour), UpdatedAt: f.old}
		change(&w)
		f.saveWorker(w)
	}
	f.prune(RetentionOptions{HistoryRetention: testHistoryRetention})
	if left := f.column(`SELECT id FROM workers WHERE id NOT LIKE 'new-%' ORDER BY id`); !slices.Equal(left, want) {
		t.Fatalf("left %q, want %q", left, want)
	}
	latest, err := f.s.ListLatestHostRunners(t.Context(), "p")
	if err != nil || len(latest) != 3 {
		t.Fatalf("latest runners %+v, %v", latest, err)
	}
}

func TestPruneHistoryDeletesOnlyFinishedOldRecords(t *testing.T) {
	f := newHistoryFixture(t)
	ctx := t.Context()
	old, recent := f.old, f.now.Add(-testHistoryRetention+time.Hour)

	for id, change := range map[string]func(*Operation){
		"delete succeeded":  func(*Operation) {},
		"delete failed":     func(o *Operation) { o.State = "failed" },
		"keep blocked":      func(o *Operation) { o.State = "blocked" },
		"keep unknown":      func(o *Operation) { o.State = "unknown" },
		"keep waiting":      func(o *Operation) { o.State, o.Kind = "waiting", OperationKindMaintenanceDrain },
		"keep no end":       func(o *Operation) { o.EndedAt = nil },
		"keep ended lately": func(o *Operation) { o.EndedAt = &recent },
		"keep no start":     func(o *Operation) { o.StartedAt = time.Time{} },
		"keep changed":      func(o *Operation) { o.UpdatedAt = recent },
		"keep unreadable":   func(*Operation) {},
	} {
		op := Operation{ID: id, Kind: "deployer-install", Target: id, State: "succeeded", StartedAt: old, UpdatedAt: old, LastProgressAt: old, EndedAt: &old}
		change(&op)
		_, _, err := f.s.StartOperation(ctx, op)
		f.must(err)
	}
	f.exec(`UPDATE operations SET data='x' WHERE id='keep unreadable'`)

	for id, change := range map[string]func(*FleetAlert){
		"delete resolved":      func(*FleetAlert) {},
		"delete grouped":       func(a *FleetAlert) { a.State, a.ResolvedAt = FleetAlertGrouped, time.Time{} },
		"delete mute expired":  func(a *FleetAlert) { a.MutedUntil = f.now.Add(-time.Hour) },
		"keep observing":       func(a *FleetAlert) { a.State = FleetAlertObserving },
		"keep active":          func(a *FleetAlert) { a.State = FleetAlertActive },
		"keep resolving":       func(a *FleetAlert) { a.State = FleetAlertResolving },
		"keep acknowledged":    func(a *FleetAlert) { a.AcknowledgedAt = old },
		"keep muted":           func(a *FleetAlert) { a.MutedUntil = f.now.Add(time.Hour) },
		"keep resolved lately": func(a *FleetAlert) { a.ResolvedAt = recent },
		"keep seen lately":     func(a *FleetAlert) { a.LastSeenAt = recent },
		"keep not resolved":    func(a *FleetAlert) { a.ResolvedAt = time.Time{} },
		"keep no first time":   func(a *FleetAlert) { a.FirstSeenAt = time.Time{} },
		"keep audited":         func(*FleetAlert) {},
		"keep delivery":        func(*FleetAlert) {},
		"keep announcement":    func(*FleetAlert) {},
		"keep saved lately":    func(*FleetAlert) {},
	} {
		a := FleetAlert{ID: id, State: FleetAlertResolved, FirstSeenAt: old, LastSeenAt: old, ResolvedAt: old}
		change(&a)
		f.must(f.s.UpsertFleetAlert(ctx, a))
	}
	f.exec(`UPDATE fleet_alerts SET updated_at=? WHERE id!='keep saved lately'`, old.Format(time.RFC3339Nano))
	f.must(f.s.AppendAudit(ctx, core.AuditEvent{ResourceType: "fleet_alert", ResourceID: "keep audited", CreatedAt: f.now}))
	f.exec(`INSERT INTO fleet_alert_deliveries(id,alert_id,incident_id,state,next_attempt_at,data) VALUES('d','keep delivery','i','failed',0,'{}')`)
	f.exec(`INSERT INTO fleet_alert_announcements(incident_id,alert_id,data) VALUES('i','keep announcement','{}')`)

	for name, change := range map[string]func(*CIWorkflowRun){
		"delete/completed":  func(*CIWorkflowRun) {},
		"keep/running":      func(r *CIWorkflowRun) { r.Status = "in_progress" },
		"keep/no-status":    func(r *CIWorkflowRun) { r.Status = "" },
		"keep/created":      func(r *CIWorkflowRun) { r.CreatedAt = recent },
		"keep/rerun":        func(r *CIWorkflowRun) { r.RunStartedAt = recent },
		"keep/saved-lately": func(*CIWorkflowRun) {},
	} {
		r := CIWorkflowRun{Repository: name, RunID: 1, Attempt: 1, Status: "completed", CreatedAt: old, UpdatedAt: old}
		change(&r)
		f.must(f.s.UpsertCIWorkflowRun(ctx, r))
	}
	for name, change := range map[string]func(*CIPullRequest){
		"delete/closed":     func(*CIPullRequest) {},
		"keep/open":         func(p *CIPullRequest) { p.State = "open" },
		"keep/no-state":     func(p *CIPullRequest) { p.State = "" },
		"keep/merged":       func(p *CIPullRequest) { p.MergedAt = recent },
		"keep/saved-lately": func(*CIPullRequest) {},
	} {
		p := CIPullRequest{Repository: name, Number: 1, State: "closed", MergedAt: old}
		change(&p)
		f.must(f.s.UpsertCIPullRequest(ctx, p))
	}
	for name, end := range map[string]time.Time{"delete/old": old, "keep/recent": recent, "keep/saved-lately": old} {
		f.must(f.s.UpsertCIFinding(ctx, name, ciaudit.Finding{JobID: "1", DetectorID: "d", AnalysisVersion: "v", Class: ciaudit.EvidenceConfirmed,
			Interval: ciaudit.Interval{Start: end.Add(-time.Hour), End: end}}))
	}
	for name, retry := range map[string]time.Time{"delete/old": old, "keep/retry": f.now.Add(time.Hour), "keep/saved-lately": old} {
		f.must(f.s.UpsertCIWorkflowRunQuarantine(ctx, CIWorkflowRunQuarantine{Repository: name, RunID: 1, FailureCount: 1, Reason: "r",
			LastFailureAt: old.Add(-time.Hour), RetryAfter: retry}))
	}
	f.must(f.s.ensureCIValidationCertificateSchema(ctx))
	f.exec(`INSERT INTO ci_validation_certificates VALUES('r','k',?,'{}',?)`, old.UnixNano(), old.Format(time.RFC3339Nano))
	tables := map[string]string{"operations": "id", "fleet_alerts": "id", "ci_workflow_runs": "repository",
		"ci_pull_requests": "repository", "ci_findings": "repository", "ci_workflow_run_quarantines": "repository"}
	before := map[string][]string{}
	for table, id := range tables {
		if id == "repository" {
			f.exec(`UPDATE `+table+` SET updated_at=? WHERE repository!='keep/saved-lately'`, old.Format(time.RFC3339Nano))
		}
		before[table] = f.column(`SELECT ` + id + ` FROM ` + table)
	}
	res := f.prune(RetentionOptions{HistoryRetention: testHistoryRetention})
	for table, id := range tables {
		left := f.column(`SELECT ` + id + ` FROM ` + table)
		for _, name := range before[table] {
			if strings.HasPrefix(name, "delete") == slices.Contains(left, name) {
				t.Errorf("%s %s: kept=%v", table, name, slices.Contains(left, name))
			}
		}
	}
	if len(f.column(`SELECT validation_key FROM ci_validation_certificates`)) != 1 {
		t.Error("a validation certificate was deleted")
	}
	const want = "Older than 200 days, deleted: CI findings: 1, CI pull requests: 1, CI run failures: 1, CI runs: 1, alerts: 3, operations: 2. " +
		"Kept because still needed or unreadable: "
	if got := res.Summary(testHistoryRetention); !strings.HasPrefix(got, want) {
		t.Errorf("summary %q", got)
	}
}

// A sweep stops after a number of rows and continues where it stopped, without
// reading kept rows again.
func TestPruneHistoryInParts(t *testing.T) {
	f := newHistoryFixture(t)
	f.fillPools("p")
	for i := range 700 {
		w := core.Worker{ID: fmt.Sprintf("old%03d", i), PoolID: "p", State: core.WorkerDeleted, CreatedAt: f.old, UpdatedAt: f.old}
		if i%7 == 0 {
			w.HostLostAt = f.old
		}
		f.saveWorker(w)
	}
	var parts int
	var deleted, kept int64
	opts := RetentionOptions{HistoryRetention: testHistoryRetention, HistoryMaxRows: 300}
	for {
		res := f.prune(opts)
		parts, deleted, kept = parts+1, deleted+res.Deleted["workers"], kept+res.Kept
		if res.Next == (HistoryCursor{}) {
			break
		}
		if !strings.Contains(res.Summary(opts.HistoryRetention), "continues later") {
			t.Fatalf("summary %q", res.Summary(opts.HistoryRetention))
		}
		opts.HistoryCursor = res.Next
		if parts > 9 {
			t.Fatal("the sweep does not end")
		}
	}
	if parts != 3 || deleted != 600 || kept != 100 {
		t.Fatalf("parts=%d deleted=%d kept=%d", parts, deleted, kept)
	}
	if res := f.prune(RetentionOptions{HistoryRetention: testHistoryRetention}); res.Deleted["workers"] != 0 || res.Kept != 100 {
		t.Fatalf("second sweep %+v", res)
	}
}

// With a nightly stop, a sweep starts again after a few parts. Recent rows must
// not use those up, or what comes after them would never be deleted.
func TestPruneHistorySkipsRecentRowsFaster(t *testing.T) {
	f := newHistoryFixture(t)
	f.fillPools("p", "q", "r", "s") // 200 recent workers come first.
	f.saveWorker(core.Worker{ID: "old", PoolID: "p", State: core.WorkerDeleted, CreatedAt: f.old, UpdatedAt: f.old})
	for _, tc := range []struct {
		rows    int
		deleted int64
	}{{10, 0}, {30, 1}} {
		res := f.prune(RetentionOptions{HistoryRetention: testHistoryRetention, HistoryMaxRows: tc.rows})
		if res.Deleted["workers"] != tc.deleted || (res.Next == HistoryCursor{}) != (tc.deleted == 1) {
			t.Fatalf("%d rows: %+v", tc.rows, res)
		}
	}
}

// A small rest of the row limit must not shrink the batches: each one is a
// transaction, and recent rows would then be read one at a time.
func TestPruneHistoryKeepsItsBatchSize(t *testing.T) {
	f := newHistoryFixture(t)
	for i := range 250 {
		f.saveWorker(core.Worker{ID: fmt.Sprint("old", i), PoolID: "p", State: core.WorkerDeleted, HostLostAt: f.old, CreatedAt: f.old, UpdatedAt: f.old})
	}
	for rows, kept := range map[int]int64{10: historyBatchSize, historyBatchSize + 1: 2 * historyBatchSize} {
		if res := f.prune(RetentionOptions{HistoryRetention: testHistoryRetention, HistoryMaxRows: rows}); res.Kept != kept {
			t.Errorf("limit %d: checked %d old rows, want %d", rows, res.Kept, kept)
		}
	}
}

func TestPruneHistoryRefusesShortRetention(t *testing.T) {
	f := newHistoryFixture(t)
	f.fillPools("p")
	f.saveWorker(core.Worker{ID: "old", PoolID: "p", State: core.WorkerDeleted, CreatedAt: f.old, UpdatedAt: f.old})
	_, err := f.s.PruneRetention(t.Context(), f.now, RetentionOptions{HistoryRetention: MinHistoryRetention - time.Second})
	if err == nil || !strings.Contains(err.Error(), "at least 150 days") {
		t.Fatalf("err=%v", err)
	}
	if _, err := f.s.GetWorker(t.Context(), "old"); err != nil {
		t.Fatal(err)
	}
	for _, age := range []time.Duration{-1, 0, MinHistoryRetention} {
		if err := CheckHistoryRetention(age); err != nil {
			t.Errorf("%v: %v", age, err)
		}
	}
}
