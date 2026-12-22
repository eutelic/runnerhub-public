//go:build !localtest

package store

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestHostResourceAuditKeepsLatestSnapshotAcrossUpsertsAndRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	db, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	host := core.Host{ID: "docker-host", Provider: "docker", State: core.HostOnline}
	now := time.Now().UTC().Truncate(time.Second)
	snapshot := &core.HostResourceAudit{
		CollectedAt: now,
		DanglingVolumes: core.AuditDanglingVolumes{
			AuditResourceNames: core.AuditResourceNames{Count: 1, Names: []string{"volume"}},
			OldestCreatedAt:    now.Add(-time.Hour),
		},
	}
	for _, audit := range []*core.HostResourceAudit{
		nil, snapshot, nil, {CollectedAt: now.Add(-time.Minute)}, {CollectedAt: now},
	} {
		host.ResourceAudit = audit
		if err := db.UpsertHost(ctx, host); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := db.GetHost(ctx, host.ID)
	if err != nil || !reflect.DeepEqual(got.ResourceAudit, snapshot) {
		t.Fatalf("stored audit = %+v, error = %v", got.ResourceAudit, err)
	}
	next := &core.HostResourceAudit{CollectedAt: now.Add(time.Minute)}
	host.ResourceAudit = next
	if err := db.UpsertHost(ctx, host); err != nil {
		t.Fatal(err)
	}
	hosts, err := db.ListHosts(ctx)
	if err != nil || len(hosts) != 1 || !reflect.DeepEqual(hosts[0].ResourceAudit, next) {
		t.Fatalf("latest audit = %+v, error = %v", hosts, err)
	}
}
