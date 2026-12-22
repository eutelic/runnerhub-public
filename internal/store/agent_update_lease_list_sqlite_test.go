//go:build !localtest

package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestListAgentUpdateLeasesReturnsLatestPerHostNewestFirst(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	empty, err := st.ListAgentUpdateLeases(ctx, 10)
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty list = %+v, %v", empty, err)
	}
	for _, h := range []core.Host{
		{ID: "host-compute", Name: "compute", Provider: "docker", State: core.HostOnline},
		{ID: "host-truenas", Name: "truenas", Provider: "docker", State: core.HostOnline},
	} {
		if err := st.UpsertHost(ctx, h); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := st.BeginAgentUpdateLease(ctx, leaseTarget("host-compute", "op-1")); err != nil {
		t.Fatal(err)
	}
	if err := st.TransitionAgentUpdateLease(ctx, "host-compute", "op-1", "draining", "review", "drain-timed-out"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.BeginAgentUpdateLease(ctx, leaseTarget("host-truenas", "op-2")); err != nil {
		t.Fatal(err)
	}
	got, err := st.ListAgentUpdateLeases(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].OperationID != "op-2" || got[1].OperationID != "op-1" {
		t.Fatalf("order = %+v", got)
	}
	if got[1].State != "review" || got[1].Step != "drain-timed-out" {
		t.Fatalf("review lease not listed: %+v", got[1])
	}
	limited, err := st.ListAgentUpdateLeases(ctx, 1)
	if err != nil || len(limited) != 1 || limited[0].OperationID != "op-2" {
		t.Fatalf("limit = %+v, %v", limited, err)
	}
}

func TestAgentUpdateLeaseOrderingAndLookupUseTimeNotText(t *testing.T) {
	ctx := context.Background()
	st, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// Variable-width RFC3339Nano text: ".12Z" sorts above ".123Z" as text,
	// although 10:00:00.120 is older than 10:00:00.123.
	rows := []struct{ host, op, at string }{
		{"host-a", "update-mid", "2026-12-05T10:00:00.123Z"},
		{"host-b", "update-old", "2026-12-05T10:00:00.12Z"},
		{"host-c", "update-new", "2026-12-05T10:00:01Z"},
	}
	for _, r := range rows {
		at, err := time.Parse(time.RFC3339Nano, r.at)
		if err != nil {
			t.Fatal(err)
		}
		l := leaseTarget(r.host, r.op)
		l.State, l.Step, l.StartedAt, l.UpdatedAt = "succeeded", "verified-and-resumed", at, at
		raw, _ := json.Marshal(l)
		if _, err := st.db.ExecContext(ctx, `INSERT INTO agent_update_leases(host_id,operation_id,data,state,updated_at) VALUES(?,?,?,?,?)`,
			r.host, r.op, raw, l.State, r.at); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.ListAgentUpdateLeases(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].OperationID != "update-new" || got[1].OperationID != "update-mid" || got[2].OperationID != "update-old" {
		t.Fatalf("order = %v, %v, %v", got[0].OperationID, got[1].OperationID, got[2].OperationID)
	}
	l, err := st.GetAgentUpdateLeaseByOperation(ctx, "update-old")
	if err != nil || l.HostID != "host-b" {
		t.Fatalf("lookup = %+v, %v", l, err)
	}
	if _, err := st.GetAgentUpdateLeaseByOperation(ctx, "update-missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing lookup err = %v", err)
	}
}
