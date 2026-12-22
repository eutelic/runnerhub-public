//go:build !localtest

package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestHostCPUOvercommitUpgradePersistenceAndStaleWrites(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	st, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	// A row written by an earlier release has neither field.
	if _, err := st.db.ExecContext(ctx, `INSERT INTO hosts(id,data,updated_at) VALUES('h',?,?)`,
		`{"id":"h","name":"compute","provider":"docker","state":"online","capacity":{"cpuMillis":32000}}`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	old, err := st.GetHost(ctx, "h")
	if err != nil || old.CPUOvercommit() != 100 || old.CPUBusyPercent != nil {
		t.Fatalf("upgraded host: %+v %v", old, err)
	}
	if err := st.UpsertHost(ctx, old); err != nil {
		t.Fatal(err)
	}
	if h, err := st.GetHost(ctx, "h"); err != nil || h.CPUOvercommitPercent != 0 {
		t.Fatalf("rewritten legacy host: %+v %v", h, err)
	}
	if _, err := st.UpdateHost(ctx, "h", func(h *core.Host) error { h.CPUOvercommitPercent = 125; return nil }); err != nil {
		t.Fatal(err)
	}
	// A snapshot read before the edit must not undo it.
	busy := 40
	old.CPUBusyPercent = &busy
	for _, write := range []func(context.Context, core.Host) error{st.UpsertHost, st.UpsertHostWithPlacementDomain} {
		if err := write(ctx, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	h, err := st.GetHost(ctx, "h")
	if err != nil || h.CPUOvercommitPercent != 125 || h.CPUBusyPercent == nil || *h.CPUBusyPercent != 40 {
		t.Fatalf("after restart: %+v %v", h, err)
	}
}
