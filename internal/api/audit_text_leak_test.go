package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/deployer"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/policy"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/publicerr"
	"github.com/eutelic/runnerhub/internal/store"
)

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(previous) })
	return &out
}

// checkPrivate expects reason, and no address or path, in every text, and the
// full error in the log.
func checkPrivate(t *testing.T, logged *bytes.Buffer, reason string, texts map[string]string) {
	t.Helper()
	for where, text := range texts {
		for _, private := range []string{"10.9.8.7", "/run/private"} {
			if strings.Contains(text, private) {
				t.Errorf("%s leaks %q: %s", where, private, text)
			}
		}
		if !strings.Contains(text, reason) {
			t.Errorf("%s lacks the reason %q: %s", where, reason, text)
		}
	}
	for _, full := range []string{"10.9.8.7", "/run/private"} {
		if !strings.Contains(logged.String(), full) {
			t.Errorf("server log lost %q: %s", full, logged)
		}
	}
}

type leakCatalog struct {
	apiFakeCatalog
	err    error
	public bool
}

func (c leakCatalog) GetRepository(_ context.Context, owner, name string) (githubrunner.Repository, error) {
	return githubrunner.Repository{ID: 1, FullName: owner + "/" + name, Private: !c.public}, c.err
}

func leakService(t *testing.T, svc *Service) func(method, path, user, body string) *httptest.ResponseRecorder {
	t.Helper()
	svc.Auth = auth.New(auth.Config{APIKeys: auth.ParseKeys("admin:admin:admin,viewer:viewer:viewer,scaler:scaler:scaler")})
	handler := svc.Handler()
	return func(method, path, user, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+user)
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		return out
	}
}

// A failed security check refuses a scale worker and its listener's
// configuration. Both reasons are viewer-readable.
func TestSecurityCheckFailuresKeepInternalErrorsPrivate(t *testing.T) {
	refused := &url.Error{Op: "Get", URL: "https://10.9.8.7/repos", Err: &fs.PathError{Op: "open", Path: "/run/private/ca.pem", Err: syscall.EACCES}}
	for _, tc := range []struct {
		name, reason string
		catalog      leakCatalog
	}{
		{name: "network", catalog: leakCatalog{err: refused}, reason: "check its network connection"},
		{name: "untyped", catalog: leakCatalog{err: errors.New("proxy 10.9.8.7: open /run/private/ca.pem")}, reason: "see the RunnerHub server log"},
		{name: "public repository", catalog: leakCatalog{public: true}, reason: "repository is public"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logged := captureLog(t)
			st, err := store.OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			pool := core.RunnerPool{ID: "pool", Name: "secure", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}, Labels: []string{"secure"},
				Isolation: core.IsolationContainerTrusted, Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}, MaxConcurrency: 1, RunnerGroupID: 1, Image: "img", GitHubInstallationID: 5}
			if err := st.UpsertPool(t.Context(), pool); err != nil {
				t.Fatal(err)
			}
			send := leakService(t, &Service{Store: st, Catalog: tc.catalog, Policy: policy.Engine{AllowedImages: map[string]struct{}{"img": {}}}})
			worker := send("POST", "/api/v1/pools/pool/scale-workers", "scaler", `{"runnerName":"r","jitConfig":"x"}`)
			if configs := send("GET", "/api/v1/scalesets/configs", "scaler", ""); worker.Code != 403 || configs.Code != 200 {
				t.Fatalf("worker %d %s, configs %d %s", worker.Code, worker.Body, configs.Code, configs.Body)
			}
			events, err := st.ListAudit(t.Context(), 10)
			if err != nil {
				t.Fatal(err)
			}
			texts := map[string]string{"response": worker.Body.String(), "status": send("GET", "/api/v1/scalesets/status", "viewer", "").Body.String()}
			for _, e := range events {
				texts[e.Action] = e.SafeDetail
			}
			if texts["scale_request_worker"] == "" || texts["scaleset_configuration"] == "" {
				t.Fatalf("not audited: %+v", events)
			}
			if tc.catalog.err == nil {
				logged.WriteString("10.9.8.7 /run/private") // A fixed reason has nothing to log.
			}
			checkPrivate(t, logged, tc.reason, texts)
		})
	}
}

type leakStore struct {
	store.Store
	err error
}

func (s leakStore) ListPools(context.Context) ([]core.RunnerPool, error) { return nil, s.err }
func (s leakStore) GetWorker(context.Context, string) (core.Worker, error) {
	return core.Worker{}, s.err
}

// Viewers can call most GET endpoints.
func TestViewerResponsesKeepInternalErrorsPrivate(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	logged := captureLog(t)
	private := errors.New("connect 10.9.8.7: open /run/private/control.db")
	out := leakService(t, &Service{Store: leakStore{st, private}})("GET", "/api/v1/pools", "viewer", "")
	if out.Code != 500 {
		t.Fatalf("status %d", out.Code)
	}
	checkPrivate(t, logged, "see the RunnerHub server log", map[string]string{"response": out.Body.String()})

	// A refusal hides internal errors by type, and keeps text about the request.
	logged.Reset()
	w := httptest.NewRecorder()
	problem(w, http.StatusConflict, &fs.PathError{Op: "read 10.9.8.7", Path: "/run/private/x", Err: syscall.EIO})
	checkPrivate(t, logged, "see the RunnerHub server log", map[string]string{"refusal": w.Body.String()})
	w = httptest.NewRecorder()
	problem(w, http.StatusBadRequest, errors.New("egress allowlist entry 10.0.0.0/8 is too broad"))
	if !strings.Contains(w.Body.String(), "10.0.0.0/8 is too broad") {
		t.Fatalf("validation reason lost: %s", w.Body)
	}
}

// Docker and script output reaches the control plane in SafeError, from
// current and older agents alike.
func TestAgentErrorsKeepInternalErrorsPrivate(t *testing.T) {
	const where = " 10.9.8.7:5000 /run/private/docker.sock"
	for _, tc := range []struct{ name, text, reason string }{
		{"pull refused", "docker: exit status 1: pull access denied for x at" + where, "registry refused the runner image"},
		{"daemon down", "docker: exit status 1: Cannot connect to the Docker daemon at" + where, "check that Docker is running"},
		{"disk full", "docker: exit status 125: write" + where + ": no space left on device", "disk is full"},
		{"network", "docker: exit status 1: dial tcp" + where + ": i/o timeout", "network connection and DNS"},
		{"script", "zfs failed: exit status 2: odd output" + where, "see the RunnerHub server log"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logged := captureLog(t)
			f := newInspectFailureFixture(t, core.WorkerReady)
			f.deliver(t, agent.CommandInspect, agent.CommandResult{SafeError: tc.text})
			f.deliver(t, agent.CommandInspect, agent.CommandResult{OK: true, State: &provider.WorkerState{State: core.WorkerFailed, SafeDetail: tc.text}})
			texts := map[string]string{"failure": f.get(t).FailureReason}
			f.deliver(t, agent.CommandDelete, agent.CommandResult{SafeError: tc.text})
			texts["cleanup"] = f.get(t).CleanupError
			events, err := f.st.ListAudit(f.ctx, 20)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range events {
				if e.Action == "inspect_unavailable" || e.Action == "command_result" {
					texts[e.Action+" "+e.SafeDetail[:12]] = e.SafeDetail
				}
			}
			if len(texts) < 4 {
				t.Fatalf("not audited: %+v", events)
			}
			checkPrivate(t, logged, tc.reason, texts)
		})
	}
	for _, fixed := range []string{agent.UnsupportedCommandError, core.NativeRunnerUnverifiedReason, `image "ghcr.io/acme/runner:1" is not allowlisted`,
		"provider inspection failed 8 consecutive times: container exited; OOM killed (exit code 137)", "container exited; OOM killed", "container exited (exit code 1)",
		core.ForcedAgentUpdateReasonPrefix + "op_1", "GitHub confirmed terminal job conclusion: timed_out", "the worker could not be queued: " + publicerr.Database} {
		if got := agentFailureReason(fixed); got != fixed {
			t.Errorf("fixed reason %q became %q", fixed, got)
		}
	}
}

func TestFailedWakeKeepsInternalErrorsPrivate(t *testing.T) {
	logged := captureLog(t)
	w := newWakeTest(t)
	w.result(w.wake(), false, "could not send the wake packet\nwrite udp4 0.0.0.0->10.9.8.7:9: /run/private")
	texts := map[string]string{"attempt": w.host("nas").WakeAttempt.Error}
	events, err := w.st.ListAudit(t.Context(), 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Action == "wake_host_result" {
			texts["audit"] = e.SafeDetail
		}
	}
	if len(texts) != 2 {
		t.Fatalf("not audited: %+v", events)
	}
	checkPrivate(t, logged, "check the sending host's network connection", texts)
}

// The Deployments page shows admins fixed reasons too, also for what an older
// deployer recorded.
func TestDeploymentsPageKeepsInternalErrorsPrivate(t *testing.T) {
	const private = "dial tcp 10.9.8.7:443: open /run/private/ca.pem"
	listing := func(status int, body string) (*httptest.ResponseRecorder, *bytes.Buffer) {
		logged := captureLog(t)
		stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}))
		defer stub.Close()
		root := t.TempDir()
		for path, content := range map[string]string{"secrets/truenas-api-key": managedTestKey, "state.json": `{"deployerUrl":"` + stub.URL + `"}`,
			"config/automatic-publishing.json/x": ""} { // The settings file is a directory.
			path = filepath.Join(root, path)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
		}
		out := leakService(t, &Service{DeployerBootstrap: &deployer.BootstrapManager{Root: root}})("GET", "/api/v1/deployer/apps", "admin", "")
		if strings.Contains(out.Body.String(), root) || !strings.Contains(logged.String(), root) && status == 200 {
			t.Errorf("settings path: response %s, log %s", out.Body, logged)
		}
		return out, logged
	}
	out, logged := listing(502, private)
	checkPrivate(t, logged, "TrueNAS did not complete the request", map[string]string{"list": out.Body.String()})

	out, logged = listing(200, `{"apps":[{"name":"demo","lastDeployment":{"result":"failed","detail":"`+private+`"}}]}`)
	logged.WriteString(private) // The deployer holds this one.
	checkPrivate(t, logged, "TrueNAS did not complete this redeploy", map[string]string{"last deployment": out.Body.String()})
	if !strings.Contains(out.Body.String(), "Automatic publishing settings could not be read; see the RunnerHub server log.") {
		t.Errorf("no settings warning: %s", out.Body)
	}
}
