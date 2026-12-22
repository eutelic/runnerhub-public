//go:build !localtest

package store

import (
	"context"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestUnmatchedScaleEventLookupIsExactAndIndexed(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, e := range []core.AuditEvent{
		{ResourceID: "runner-a", Result: "ignored", SafeDetail: "late completed for unknown scale-set worker; class=missing-correlation; job_id=job_1; runner=runner-a;"},
		{ResourceID: "runner-b", Result: "ignored", SafeDetail: "late completed for unknown scale-set worker; class=missing-correlation; job_id=jobX1; runner=runner-b;"},
		{ResourceID: "runner-c", Result: "ignored", SafeDetail: "late completed for unknown scale-set worker; class=missing-correlation; job_id=job_10; runner=runner-c;"},
		{ResourceID: "worker-1", Result: "ignored", SafeDetail: "late completed after cleanup; class=late-duplicate; job_id=job_1; runner=r;"},
		{ResourceID: "worker-1", Result: "ok", SafeDetail: "completed; job_id=job_1; runner=r;"},
		{ResourceID: "worker-2", Result: "ignored", SafeDetail: "late started event after idle scale-down"},
	} {
		e.Actor, e.Action, e.ResourceType = "listener", "scale_event", "worker"
		if err := st.AppendAudit(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.ListUnmatchedScaleEvents(ctx, "job_1", []string{"worker-1"}, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ResourceID != "runner-a" {
		t.Fatalf("exact job token lookup returned %+v", got)
	}

	query, args := unmatchedScaleEventsQuery("job_1", []string{"worker-1"}, 20)
	rows, err := st.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	joined := strings.Join(plan, " | ")
	if !strings.Contains(joined, "SEARCH audit_events USING INDEX idx_audit_scale_event_job") {
		t.Fatalf("job lookup must search the expression index, plan: %s", joined)
	}
}
