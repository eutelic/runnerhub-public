package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestDockerResourceAuditClassifiesAndBoundsInventory(t *testing.T) {
	makeContainer := func(n int, name, worker, role, parent, state string) map[string]any {
		return map[string]any{
			"ID": fmt.Sprintf("%064x", n), "Names": []string{"/" + name}, "State": state,
			"Labels": map[string]string{
				"io.runnerhub.worker": worker, "io.runnerhub.role": role, "io.runnerhub.parent": parent,
				"secret-label": "sensitive-label-value",
			},
			"Mounts": []map[string]string{{"Source": "/secret/mount"}},
		}
	}
	var volumes, containers []map[string]any
	volumes = append(volumes,
		map[string]any{"Name": "new-volume", "CreatedAt": "2026-11-02T03:00:00+01:00", "Mountpoint": "/secret/mount"},
		map[string]any{"Name": "old-volume", "CreatedAt": "2026-11-01T00:00:00Z"},
		map[string]any{"Name": "ghp_longtokenfixture12345678"},
	)
	for i := 0; i < core.HostResourceAuditSampleLimit; i++ {
		volumes = append(volumes, map[string]any{"Name": fmt.Sprintf("v-%d", i)})
	}
	id1, id2 := fmt.Sprintf("%064x", 1), fmt.Sprintf("%064x", 2)
	containers = append(containers,
		makeContainer(1, "runnerhub-worker-true", "worker-true", "runner", "", "running"),
		makeContainer(2, "runnerhub-worker-stopped", "worker-stopped", "runner", "", "exited"),
		makeContainer(3, "runnerhub-worker-true-dind", "worker-true", "dind", id1, "running"),
		makeContainer(4, "runnerhub-worker-stopped-dind", "worker-stopped", "dind", id2, "running"),
		makeContainer(5, "wrong-worker-dind", "worker-wrong", "dind", id1, "running"),
		makeContainer(6, "runnerhub-worker-true-dind", "", "", "", "running"),
		makeContainer(7, "runnerhub-agent", "", "", "", "exited"),
		makeContainer(8, "runnerhub-worker-created", "", "", "", "created"),
		makeContainer(9, "runnerhub-worker-dead", "", "", "", "dead"),
		makeContainer(10, "third-party", "", "", "", "exited"),
		makeContainer(11, "runnerhub-worker-orphan-dind", "", "", "", "exited"),
	)
	for i := 0; i < core.HostResourceAuditSampleLimit; i++ {
		containers = append(containers, makeContainer(20+i, "worker", "worker-extra", "runner", "", "exited"))
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected Docker method %s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.Path {
		case "/volumes":
			if got := r.URL.Query().Get("filters"); got != `{"dangling":["true"]}` {
				t.Errorf("volume filters = %q", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Volumes": volumes})
		case "/containers/json":
			if r.URL.Query().Get("all") != "1" {
				t.Error("Docker phase did not request stopped containers")
			}
			_ = json.NewEncoder(w).Encode(containers)
		case "/networks":
			fmt.Fprint(w, `[{"Id":"empty","Name":"runnerhub-empty"},{"Id":"used","Name":"job-network","Labels":{"io.runnerhub.worker":"worker-true"}},{"Id":"other","Name":"unrelated"},{"Id":"deleted","Name":"runnerhub-deleted"}]`)
		case "/networks/empty":
			fmt.Fprint(w, `{"Id":"empty","Containers":{}}`)
		case "/networks/used":
			fmt.Fprint(w, `{"Id":"used","Containers":{"attached":{"Name":"third-party"}}}`)
		case "/networks/deleted":
			http.NotFound(w, r)
		case "/v1.44/system/df":
			if r.URL.Query().Get("type") != "build-cache" {
				t.Error("request included filesystem disk usage")
			}
			fmt.Fprint(w, `{"BuildCache":[{"Size":4096,"Shared":false},{"Size":16384,"Shared":true}]}`)
		default:
			if strings.HasPrefix(r.URL.Path, "/containers/") {
				fmt.Fprint(w, `{"State":{"Status":"exited","ExitCode":137,"FinishedAt":"2026-11-05T03:00:00Z"},"Config":{"Env":["SECRET=secret-env-value"]},"Mounts":[{"Source":"/secret/mount"}]}`)
				return
			}
			t.Errorf("unexpected Docker request %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	audit := (auditDocker{client: server.Client(), endpoint: server.URL}).collect(t.Context())
	if len(audit.UnavailableChecks) != 0 || !audit.Valid(time.Now()) {
		t.Fatalf("incomplete or invalid audit %+v", audit)
	}
	if v := audit.DanglingVolumes; v.Count != len(volumes) || len(v.Names) != core.HostResourceAuditSampleLimit ||
		v.TotalBytes != nil || v.OldestCreatedAt.UTC().Format(time.RFC3339) != "2026-11-01T00:00:00Z" ||
		v.NewestCreatedAt.UTC().Format(time.RFC3339) != "2026-11-02T02:00:00Z" {
		t.Fatalf("dangling volumes %+v", v)
	}
	if c := audit.StoppedContainers; c.Count != 24 || len(c.Containers) != core.HostResourceAuditSampleLimit {
		t.Fatalf("stopped containers %+v", c)
	}
	sample := audit.StoppedContainers.Containers
	if sample[0].WorkerID != "worker-stopped" || sample[0].State != "exited" || sample[0].ExitCode == nil ||
		*sample[0].ExitCode != 137 || sample[0].FinishedAt.IsZero() ||
		sample[1].State != "created" || sample[1].ExitCode != nil || sample[2].State != "dead" {
		t.Fatalf("stopped container details %+v", sample[:3])
	}
	if o := audit.OrphanDinDSidecars; o.Count != 3 || strings.Join(o.WorkerIDs, ",") != "worker-stopped,worker-wrong,worker-orphan" {
		t.Fatalf("orphan sidecars %+v", o)
	}
	if n := audit.EmptyNetworks; n.Count != 1 || strings.Join(n.Names, ",") != "runnerhub-empty" {
		t.Fatalf("empty networks %+v", n)
	}
	if audit.BuildCacheBytes == nil || *audit.BuildCacheBytes != 4096 {
		t.Fatalf("build cache bytes %v", audit.BuildCacheBytes)
	}
	payload, err := json.Marshal(audit)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"longtokenfixture", "sensitive-label-value", "secret-env-value", "/secret/mount"} {
		if strings.Contains(string(payload), secret) {
			t.Errorf("audit exposed %q", secret)
		}
	}
}

func TestDockerResourceAuditReportsOrphanBudgetContainers(t *testing.T) {
	old, fresh := time.Now().Add(-time.Hour).Unix(), time.Now().Unix()
	container := func(n int, name, worker, role, state string, created int64) map[string]any {
		return map[string]any{
			"ID": fmt.Sprintf("%064x", n), "Names": []string{"/" + name}, "State": state, "Created": created,
			"Labels": map[string]string{"io.runnerhub.worker": worker, "io.runnerhub.role": role},
		}
	}
	containers := []map[string]any{
		container(1, "runnerhub-worker-live", "worker-live", "runner", "running", old),
		container(2, "runnerhub-worker-live-budget", "worker-live", "budget", "running", old),
		container(3, "runnerhub-worker-gone-budget", "worker-gone", "budget", "running", old),
		container(4, "runnerhub-worker-starting-budget", "worker-starting", "budget", "running", fresh),
		container(5, "runnerhub-worker-stopped-budget", "worker-stopped", "budget", "exited", old),
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/volumes":
			fmt.Fprint(w, `{"Volumes":[]}`)
		case r.URL.Path == "/containers/json":
			_ = json.NewEncoder(w).Encode(containers)
		case r.URL.Path == "/networks":
			fmt.Fprint(w, `[]`)
		case strings.HasSuffix(r.URL.Path, "/system/df"):
			fmt.Fprint(w, `{"BuildCache":[]}`)
		default:
			fmt.Fprint(w, `{"State":{"Status":"exited","ExitCode":137}}`)
		}
	}))
	defer server.Close()

	audit := (auditDocker{client: server.Client(), endpoint: server.URL}).collect(t.Context())
	if o := audit.OrphanBudgetContainers; o.Count != 1 || strings.Join(o.WorkerIDs, ",") != "worker-gone" {
		t.Fatalf("orphan budget containers %+v", o)
	}
	if audit.OrphanDinDSidecars.Count != 0 || audit.StoppedContainers.Count != 1 {
		t.Fatalf("budget containers misclassified: %+v", audit)
	}
	host := core.Host{Provider: "docker", State: core.HostOnline, LastSeenAt: time.Now(), ResourceAudit: audit}
	if verdict, reason := host.ResourceAuditVerdict(time.Now()); verdict != core.ResourceAuditLeaks || !strings.Contains(reason, "1 budget container(s) without a live runner") {
		t.Fatalf("verdict=%s reason=%q", verdict, reason)
	}
}

func TestDockerResourceAuditReportsPartialInventory(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/volumes":
			fmt.Fprint(w, `{"Volumes":[{"Name":"a","UsageData":{"Size":25}},{"Name":"b","UsageData":{"Size":10}}]}`)
		case "/containers/json":
			http.Error(w, "private daemon error", http.StatusServiceUnavailable)
		case "/networks":
			fmt.Fprint(w, `[]`)
		case "/v1.44/system/df":
			w.WriteHeader(http.StatusBadRequest)
		case "/v1.42/system/df":
			fmt.Fprint(w, `{"BuildCache":[]}`)
		default:
			t.Errorf("unexpected Docker request %s", r.URL)
		}
	}))
	defer server.Close()
	audit := (auditDocker{client: server.Client(), endpoint: server.URL}).collect(t.Context())
	if strings.Join(audit.UnavailableChecks, ",") != core.AuditCheckContainers {
		t.Fatalf("unavailable checks %+v", audit.UnavailableChecks)
	}
	if audit.DanglingVolumes.TotalBytes == nil || *audit.DanglingVolumes.TotalBytes != 35 {
		t.Fatalf("dangling volumes %+v", audit.DanglingVolumes)
	}
	if audit.BuildCacheBytes == nil || *audit.BuildCacheBytes != 0 {
		t.Fatalf("build cache bytes %v", audit.BuildCacheBytes)
	}
}

func TestResourceAuditCacheRefreshesInBackground(t *testing.T) {
	cache := &resourceAuditCache{}
	release := make(chan struct{})
	defer close(release)
	started := make(chan time.Time, 1)
	audit := &core.HostResourceAudit{CollectedAt: time.Now()}
	collect := func(ctx context.Context) *core.HostResourceAudit {
		deadline, _ := ctx.Deadline()
		started <- deadline
		<-release
		return audit
	}
	if cache.snapshot(t.Context(), collect) != nil {
		t.Fatal("first snapshot should be pending")
	}
	select {
	case deadline := <-started:
		if remaining := time.Until(deadline); remaining <= 0 || remaining > resourceAuditTimeout {
			t.Fatalf("unexpected collector deadline %s", deadline)
		}
	case <-time.After(time.Second):
		t.Fatal("collector never started")
	}
	shouldNotCollect := func(context.Context) *core.HostResourceAudit {
		t.Error("refreshed before the cache interval")
		return nil
	}
	if cache.snapshot(t.Context(), shouldNotCollect) != nil {
		t.Fatal("snapshot waited on or exposed unfinished collection")
	}
	select {
	case <-started:
		t.Fatal("collector ran twice")
	default:
	}
}
