package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/machinebootstrap"
	"github.com/eutelic/runnerhub/internal/publicerr"
	"github.com/eutelic/runnerhub/internal/store"
)

// Every way out for error text gets the same private values.
func TestNoExitShowsPrivateText(t *testing.T) {
	const secret = "s3cr3tValue"
	jwt := "eyJ" + strings.Repeat("h", 20) + "." + strings.Repeat("p", 24) + "." + strings.Repeat("s", 24)
	cases := []struct {
		name, text string
		private    []string
		secretOnly bool // no address or path, so nothing but redaction hides it
	}{
		{"GitHub token", "bad token ghs_" + secret, []string{secret}, true},
		{"password", "password=" + secret + " rejected", []string{secret}, true},
		{"environment", "AWS_SECRET_ACCESS_KEY=" + secret, []string{secret}, true},
		{"escaped JSON", `answer \"password\":\"` + secret + `\"`, []string{secret}, true},
		{"cookie", "Cookie: a=1; session=" + secret, []string{secret}, true},
		{"flag", "login --token " + secret, []string{secret}, true},
		{"header", "Authorization: [Bearer " + secret + "]", []string{secret}, true},
		{"JWT", "rejected " + jwt, []string{jwt}, true},
		{"URL with credentials", "Get https://user:" + secret + "@nas.example/x", []string{secret, "nas.example"}, false},
		{"IPv4", "contact 10.9.8.7 refused", []string{"10.9.8.7"}, false},
		{"IPv6", "contact fd00:1:2:3::7 refused", []string{"fd00"}, false},
		{"host name", "connect to nas.internal:5000 refused", []string{"nas.internal"}, false},
		{"server path", "open /run/private/control.db", []string{"/run/private"}, false},
		{"home path", "read ~/.ssh/id_ed25519", []string{"id_ed25519"}, false},
		{"Windows path", `open C:\private\x`, []string{"private"}, false},
		{"Windows share", `open \\nas\data\x`, []string{`nas\data`}, false},
	}
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	send := leakService(t, &Service{Store: st})
	answer := func(status int, err error) string {
		w := httptest.NewRecorder()
		problem(w, status, err)
		return w.Body.String()
	}
	lastAudit := func(detail string) string {
		if err := st.AppendAudit(t.Context(), core.AuditEvent{Action: "test", SafeDetail: detail}); err != nil {
			t.Fatal(err)
		}
		return send("GET", "/api/v1/audit?limit=1", "viewer", "").Body.String()
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logged := captureLog(t)
			raw := errors.New(tc.text)
			internal := &url.Error{Op: "Get", URL: "x", Err: raw} // Hidden by type.
			worker := core.Worker{ID: fmt.Sprintf("w%d", i), State: core.WorkerFailed, FailureReason: tc.text, ProviderDiagnostics: "image pull\n" + tc.text}
			if err := st.UpsertWorker(t.Context(), worker); err != nil {
				t.Fatal(err)
			}
			texts := map[string]string{
				"Describe":           publicerr.Describe(raw),
				"wrapped":            publicerr.Describe(fmt.Errorf("check: %w", internal)),
				"agentFailureReason": agentFailureReason(tc.text),
				"docker error":       agentFailureReason("container exited; docker error: " + tc.text + " (exit code 1)"),
				"HTTP 500":           answer(500, raw),
				"HTTP 502":           answer(502, internal),
				"HTTP 409, by type":  answer(409, internal),
				"audit":              lastAudit(publicerr.Reason("test", raw)),
				"MCP worker":         send("GET", "/api/v1/mcp/workers/"+worker.ID, "admin", "").Body.String(),
				"MCP job":            send("GET", "/api/v1/mcp/jobs/"+worker.ID+"/diagnostics", "admin", "").Body.String(),
			}
			if tc.secretOnly {
				texts["HTTP 400"], texts["HTTP 409"] = answer(400, raw), answer(409, raw)
				texts["raw audit"] = lastAudit(tc.text)
				w := httptest.NewRecorder()
				problemForRequester(w, 502, raw)
				texts["requester"] = w.Body.String()
			}
			for exit, text := range texts {
				// JSON escapes backslashes.
				var plain any
				if json.Unmarshal([]byte(text), &plain) == nil {
					text += fmt.Sprint(plain)
				}
				for _, private := range tc.private {
					if text == "" || strings.Contains(text, private) {
						t.Errorf("%s shows %q: %s", exit, private, text)
					}
				}
			}
			if !strings.Contains(texts["MCP job"], "mentions an image pull") {
				t.Errorf("MCP job answer has no evidence: %s", texts["MCP job"])
			}
			if strings.Contains(logged.String(), secret) || strings.Contains(logged.String(), jwt) || logged.Len() == 0 {
				t.Errorf("server log: %s", logged)
			}
		})
	}
}

// Real messages from Docker and the tools around it.
func TestAgentFailureReasonsForRealMessages(t *testing.T) {
	const daemon = "docker: exit status 1: Error response from daemon: "
	for _, tc := range []struct{ text, want string }{
		{daemon + `failed to create task for container: failed to create shim task: OCI runtime create failed: runc create failed: unable to start container process: error during container init: exec: "/entrypoint.sh": permission denied: unknown`, "entrypoint could not be started"},
		{`container exited; docker error: runc create failed: unable to start container process: exec: "/missing": stat /missing: no such file or directory: unknown`, "container exited; the runner image's entrypoint"},
		{`exec /entrypoint.sh: exec format error`, "entrypoint could not be started"},
		{daemon + "pull access denied for acme/runner, repository does not exist or may require 'docker login': denied: requested access to the resource is denied", "registry refused"},
		{daemon + "denied: permission_denied: read_package", "registry refused"},
		{daemon + `Head "https://registry.example.com/v2/x/manifests/1": denied: denied`, "registry refused"},
		{daemon + `Head "https://registry.example.com/v2/x/manifests/1": unauthorized: authentication required`, "registry refused"},
		{"docker: exit status 1: permission denied while trying to connect to the Docker daemon socket at unix:///var/run/docker.sock", "lacks a permission"},
		{"mkdir /var/lib/runnerhub: permission denied", "lacks a permission"},
		{"write /data/x: disk quota exceeded", "disk quota"},
		{"create systemd helper: missing Docker container ID", "resource limits"},
		{daemon + `could not select device driver "nvidia" with capabilities: [[gpu]]`, "GPU driver"},
		{daemon + `unknown or invalid runtime name: nvidia`, "GPU driver"},
		{daemon + `Conflict. The container name "/rh-1" is already in use by container "abc". You have to remove (or rename) that container to be able to reuse that name.`, "container with the worker's name already exists"},
		{daemon + `Get "https://registry.example.com/v2/": tls: failed to verify certificate: x509: certificate signed by unknown authority`, "does not trust the certificate"},
		{daemon + `Get "https://registry.example.com/v2/": net/http: request canceled while waiting for connection (Client.Timeout exceeded while awaiting headers)`, "registry took too long"},
		{daemon + `Get "https://registry.example.com/v2/": dial tcp: lookup registry.example.com: no such host`, "could not reach the image registry"},
		{"create worker network: Docker has no free address pool; add default-address-pools to its configuration: " + daemon + "all predefined address pools have been fully subnetted", "add default-address-pools"},
		{"network rh-net-w1 belongs to something else", "belongs to something else; remove or rename it"},
		{"inspect worker network: docker: exit status 1: odd", "own network could not be set up"},
		{`egress DNS server "fd00::1" must be an IPv4 address`, "RUNNERHUB_EGRESS_DNS on the agent"},
		{`egress DNS server "127.0.0.53" is not reachable from a worker`, "RUNNERHUB_EGRESS_DNS on the agent"},
		{"egress DNS server 10.9.8.7 is private; add exactly 10.9.8.7/32:53 to the pool's egress allowlist", "port 53 to the pool's egress allowlist"},
		{"runnerhub-egress-failure=no_pinned_helper_image", "pinned by digest"},
		{"Docker-in-Docker image must be digest-pinned when privileged workers are enabled: x", "pinned by digest"},
		{"runner image returned invalid runner uid \"x\"", "no usable runner user"},
		{"budget container name in use: container is not owned by this worker", "already exists on the host"},
		{"proxmox returned 401: authentication failure", "check the API token"},
		{"proxmox task failed: storage 'x' is full", "check its task log"},
		{"create tap: exit status 1: ioctl(TUNSETIFF): Operation not permitted", "microVMs"},
		{`native runner template has absolute symlink "bin/x"`, "reinstall the runner"},
		{"the workers on this machine could not be counted: docker: exit status 1: dial unix /run/docker.sock", "could not be counted; check Docker"},
		{"systemd-logind did not say whether this machine can sleep: exit status 1: no such unit", "did not say whether this machine can sleep; check"},
		{"the systemd version is unknown: exit status 1", "version is unknown; check"},
		{"something nobody has seen", "could not finish this step"},
	} {
		got := agentFailureReason(tc.text)
		if !strings.Contains(got, tc.want) || !strings.Contains(got, "server log") {
			t.Errorf("%q\n became %q, want %q", tc.text, got, tc.want)
		}
		if again := agentFailureReason(got); again != got {
			t.Errorf("a stored reason changed from %q to %q", got, again)
		}
	}
}

// Records hold raw text from older versions and reasons from this one.
func TestStartupEvidenceForOldAndNewRecords(t *testing.T) {
	for evidence, raw := range map[string]string{
		"exhausted storage": "docker: write /data: no space left on device",
		"permission denial": "docker: open /data: permission denied",
		"an image pull":     "image pull failed: manifest unknown",
		"a timeout":         "docker: context deadline exceeded",
		"registration":      "runner registration failed at 10.9.8.7",
		"cgroups":           "cgroup setup failed at /sys/fs/cgroup",
		"Docker-in-Docker":  "dind did not start",
	} {
		for age, reason := range map[string]string{"old": raw, "new": agentFailureReason(raw)} {
			if got := strings.Join(workerStartupEvidence(core.Worker{FailureReason: reason}), " "); !strings.Contains(got, evidence) {
				t.Errorf("%s record %q: evidence %q lacks %q", age, reason, got, evidence)
			}
		}
	}
	pull := agentFailureReason(`image pull failed: Get "https://registry.example.com/v2/": context deadline exceeded`)
	if got := workerStartupEvidence(core.Worker{FailureReason: pull}); len(got) != 2 {
		t.Errorf("slow image pull %q gives %q", pull, got)
	}
}

func TestReplacedFailureReasonsAreLogged(t *testing.T) {
	const raw = "odd output from 10.9.8.7"
	logged := captureLog(t)
	wk := core.Worker{ID: "w-event", State: core.WorkerProvisioning}
	if err := applyScaleEventState(&wk, scaleEventRequest{Detail: raw}, "failed"); err != nil {
		t.Fatal(err)
	}
	if wk.FailureReason != agentFailureUnknown || !strings.Contains(logged.String(), raw) || !strings.Contains(logged.String(), "w-event") {
		t.Errorf("scale event: reason %q, log %s", wk.FailureReason, logged)
	}
	logged.Reset()
	f := newInspectFailureFixture(t, core.WorkerFailed)
	wk = f.get(t)
	wk.FailureReason = raw // An older version saved it.
	if err := f.st.UpsertWorker(f.ctx, wk); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.enqueueTerminalCleanup(f.ctx, &wk); err != nil {
		t.Fatal(err)
	}
	events, err := f.st.ListAudit(f.ctx, 10)
	if err != nil || len(events) != 1 || events[0].SafeDetail != agentFailureUnknown {
		t.Fatalf("audit %+v, %v", events, err)
	}
	if !strings.Contains(logged.String(), raw) {
		t.Errorf("clean-up is not logged: %s", logged)
	}
}

// Listeners repeat the check every ten seconds.
func TestSecurityCheckFailureIsLoggedOnChange(t *testing.T) {
	logged := captureLog(t)
	s := &Service{}
	fail := func(pool, text string) {
		t.Helper()
		if err := s.hideSecurityError(pool, &url.Error{Op: "Get", URL: "https://10.9.8.7", Err: errors.New(text)}); err == nil || strings.Contains(err.Error(), "10.9.8.7") {
			t.Fatalf("got %v", err)
		}
	}
	lines := func(want int) {
		t.Helper()
		if got := strings.Count(logged.String(), "\n"); got != want {
			t.Fatalf("%d log lines, want %d: %s", got, want, logged)
		}
	}
	for i := range 5 {
		fail("a", fmt.Sprintf("read from port %d", i))
	}
	lines(1)
	fail("b", "x")
	lines(2)
	if err := s.hideSecurityError("a", errors.New("open 10.9.8.7")); err == nil {
		t.Fatal("no error")
	}
	lines(3) // Another reason.
	if err := s.hideSecurityError("a", nil); err != nil {
		t.Fatal(err)
	}
	fail("a", "x")
	lines(4) // A new outage.
	s.securityFailures["a"] = securityFailure{s.securityFailures["a"].reason, s.securityFailures["a"].logged.Add(-securityLogInterval)}
	fail("a", "x")
	lines(5)
}

// Reasons that other parts of RunnerHub read, or that already say what to do.
func TestNewAgentReasonsPassUnchanged(t *testing.T) {
	for _, reason := range []string{
		core.DeprecatedRunnerDetail("2.337.0"), "runner exited (exit code 1)",
		"this agent was not started with RUNNERHUB_ALLOW_IDLE_SLEEP=true", "not supported with this provider",
		"sleep command does not match this enrolled provider", "suspending is not set up", "not supported from inside a container",
		"not supported without systemd", "the systemd version is unknown", "the control plane's address is unknown",
		"the control plane's address could not be looked up", "the control plane runs on this machine", "this machine's addresses are unknown",
		"2 workers are still on this machine", "systemd 245 is too old; 248 or later is required", "not supported on darwin",
		`systemd-logind does not let this agent suspend the machine ("challenge")`,
		"jit config required", "proxmox partial VM cleanup failed while deleting the cloned VM",
	} {
		if got := agentFailureReason(reason); got != reason {
			t.Errorf("%q became %q", reason, got)
		}
		if got := agentFailureReason(reason + " at 10.9.8.7"); strings.Contains(got, "10.9.8.7") {
			t.Errorf("%q lets an address through: %q", reason, got)
		}
	}
}

func TestDiagnosticExcerptHidesKeysAndJobOutput(t *testing.T) {
	const body = "bXktc2VjcmV0LWtleQ"
	got := workerDiagnosticExcerpt(core.Worker{ProviderDiagnostics: "jq: command not found\n-----BEGIN PRIVATE KEY-----\n" + body + "\n" + body + "\n-----END PRIVATE KEY-----\npassword=\"cut\nRunning \x1b[0mjob: build\nquote\" job text"})
	if strings.Contains(got, body) || strings.Contains(got, "job text") || !strings.Contains(got, "jq: command not found") || !strings.HasSuffix(got, "[job output omitted]") {
		t.Fatalf("got %q", got)
	}
}

func TestSleepRefusalKeepsAgentOutputPrivate(t *testing.T) {
	logged := captureLog(t)
	i := newIdleTest(t)
	i.idle()
	if err := i.answer(i.command(), false, "the workers on this machine could not be counted: docker: exit status 1: 10.9.8.7 /run/private"); err != nil {
		t.Fatal(err)
	}
	const reason = "its agent refused: the workers on this machine could not be counted; check Docker on the host"
	i.call("view", "GET", "", "", 200, "Kept awake: "+reason)
	checkPrivate(t, logged, reason, map[string]string{"audit": i.audited("sleep_host", "refused"), "note": i.svc.idleSleep.note(i.host("nas"))})
}

// refusedSetup is a machine that holds a credential of another RunnerHub.
type refusedSetup struct{ hub *agenthub.Hub }

func (m refusedSetup) Bootstrap(ctx context.Context, req machinebootstrap.Request, token string, _ machinebootstrap.WaitForHost) (core.Host, error) {
	_, err := m.hub.Enroll(ctx, token, agent.EnrollRequest{Name: req.HostName, Provider: "docker", StoredHostID: "host-old", StoredToken: "none"})
	return core.Host{}, fmt.Errorf("remote output from 10.9.8.7: %w", err)
}

func TestRefusedSetupKeepsItsAdvice(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.UpsertHost(t.Context(), core.Host{ID: "host-old", Name: "builder", Provider: "docker", State: core.HostOffline}); err != nil {
		t.Fatal(err)
	}
	hub, err := agenthub.New(st, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st, Hub: hub, MachineBootstrap: refusedSetup{hub}, MachineBootstrapURL: "https://runnerhub.example",
		Auth: auth.New(auth.Config{APIKeys: map[string]auth.Principal{"admin-key": {Name: "admin", Role: auth.RoleAdmin}}})}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/hosts/bootstrap", strings.NewReader(`{"address":"192.0.2.20","user":"compute","hostKeyFingerprint":"SHA256:trusted","name":"builder"}`))
	req.Header.Set("Authorization", "Bearer admin-key")
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rr, req)
	// The advice names a directory on the machine, which must not hide it.
	if body := rr.Body.String(); rr.Code != http.StatusBadGateway || !strings.Contains(body, "state directory (/var/lib/runnerhub,") || strings.Contains(body, "10.9.8.7") {
		t.Fatalf("status=%d body=%s", rr.Code, body)
	}
}
