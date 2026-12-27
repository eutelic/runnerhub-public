package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
)

// fakeSuspender stands in for the machine: no test here can suspend one.
type fakeSuspender struct {
	mu        sync.Mutex
	ready     error
	suspended int
}

func (f *fakeSuspender) Ready(context.Context) error { return f.ready }
func (f *fakeSuspender) Suspend(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.suspended++
	return nil
}

// workerCounts answers one count after the other, and repeats the last.
type workerCounts struct {
	counts []int
	err    error
	onLook func()
}

func (w *workerCounts) CountLocalWorkers(context.Context) (int, error) {
	if w.onLook != nil {
		w.onLook()
	}
	n := w.counts[0]
	if len(w.counts) > 1 {
		w.counts = w.counts[1:]
	}
	return n, w.err
}

func TestSleepHostNeedsPermissionFromBothSides(t *testing.T) {
	for name, tc := range map[string]struct {
		noOptIn, noCounter, leaseOver bool
		provider                      string
		ready                         error
		workers                       workerCounts
		status                        int
		reported                      string // the refusal sent to the control plane
		asked, suspended              bool
	}{
		"idle":                    {workers: workerCounts{counts: []int{0}}, status: 204, asked: true, suspended: true},
		"control plane refuses":   {workers: workerCounts{counts: []int{0}}, status: 400, asked: true},
		"control plane too old":   {workers: workerCounts{counts: []int{0}}, status: 401, asked: true},
		"control plane fails":     {workers: workerCounts{counts: []int{0}}, status: 503, asked: true},
		"worker appears":          {workers: workerCounts{counts: []int{0, 1}}, status: 204, asked: true},
		"no local opt-in":         {noOptIn: true, workers: workerCounts{counts: []int{0}}, status: 204, reported: "RUNNERHUB_ALLOW_IDLE_SLEEP"},
		"worker on the machine":   {workers: workerCounts{counts: []int{2}}, status: 204, reported: "2 workers"},
		"workers unknown":         {workers: workerCounts{counts: []int{0}, err: errors.New("no docker")}, status: 204, reported: "no docker"},
		"provider cannot count":   {noCounter: true, workers: workerCounts{counts: []int{0}}, status: 204, reported: "not supported"},
		"machine cannot sleep":    {ready: errors.New("inhibited"), workers: workerCounts{counts: []int{0}}, status: 204, reported: "inhibited"},
		"for another provider":    {provider: "docker", workers: workerCounts{counts: []int{0}}, status: 204, reported: "does not match"},
		"command already dropped": {leaseOver: true, workers: workerCounts{counts: []int{0}}, status: 204},
	} {
		t.Run(name, func(t *testing.T) {
			var results []CommandResult
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/commands/renew") {
					_ = json.NewEncoder(w).Encode(!tc.leaseOver)
					return
				}
				var res CommandResult
				if err := json.NewDecoder(r.Body).Decode(&res); err != nil {
					t.Error(err)
				}
				results = append(results, res)
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			suspender := &fakeSuspender{ready: tc.ready}
			cfg := ClientConfig{ControlPlaneURL: srv.URL, EnrollmentToken: "t", Name: "h", Provider: "process"}
			if !tc.noOptIn {
				cfg.Sleep = &SleepConfig{Suspender: suspender}
				if !tc.noCounter {
					cfg.Sleep.Workers = &tc.workers
				}
			}
			c, err := NewClient(cfg, nil)
			if err != nil {
				t.Fatal(err)
			}
			cmd := Command{ID: "s", WorkerID: "s", Type: CommandSleepHost, Provider: "process", LeaseAttempt: 1}
			if tc.provider != "" {
				cmd.Provider = tc.provider
			}
			err = c.runCommand(t.Context(), nil, cmd, provider.Capabilities{})
			if (suspender.suspended == 1) != tc.suspended || suspender.suspended > 1 {
				t.Fatalf("suspended %d times, want %t (%v)", suspender.suspended, tc.suspended, err)
			}
			if tc.asked && !tc.suspended && err == nil {
				t.Fatal("staying awake was not reported")
			}
			// Permission is asked for once, whatever the answer.
			if want := tc.asked || tc.reported != ""; len(results) != map[bool]int{true: 1}[want] {
				t.Fatalf("results %+v", results)
			}
			if len(results) == 1 && (results[0].OK != tc.asked || !strings.Contains(results[0].SafeError, tc.reported)) {
				t.Fatalf("result %+v", results[0])
			}
		})
	}
}

func TestSleepHostWithoutAnAnswerStaysAwake(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/commands/renew") {
			_ = json.NewEncoder(w).Encode(true)
			return
		}
		panic(http.ErrAbortHandler) // The answer is lost on its way.
	}))
	defer srv.Close()
	suspender := &fakeSuspender{}
	c, err := NewClient(ClientConfig{ControlPlaneURL: srv.URL, EnrollmentToken: "t", Name: "h", Provider: "process",
		Sleep: &SleepConfig{Suspender: suspender, Workers: &workerCounts{counts: []int{0}}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.runCommand(t.Context(), nil, Command{ID: "s", WorkerID: "s", Type: CommandSleepHost, Provider: "process"}, provider.Capabilities{}); err == nil || suspender.suspended != 0 {
		t.Fatalf("suspended %d times, err %v", suspender.suspended, err)
	}
}

// The timeouts stand still while the machine is suspended, for example because
// someone closed its lid. The permission from before that is worthless.
func TestSleepPermissionExpiresByTheWallClock(t *testing.T) {
	for _, tc := range []struct {
		jump      time.Duration
		suspended int
	}{{permissionLifetime, 1}, {permissionLifetime + time.Second, 0}, {-time.Second, 0}} {
		now, looks := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC), 0
		workers := &workerCounts{counts: []int{0}, onLook: func() {
			if looks++; looks == 2 { // The last look, after the permission.
				now = now.Add(tc.jump)
			}
		}}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/commands/renew") {
				_ = json.NewEncoder(w).Encode(true)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		suspender := &fakeSuspender{}
		c, err := NewClient(ClientConfig{ControlPlaneURL: srv.URL, EnrollmentToken: "t", Name: "h", Provider: "process",
			Sleep: &SleepConfig{Suspender: suspender, Workers: workers, now: func() time.Time { return now }}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		err = c.runCommand(t.Context(), nil, Command{ID: "s", WorkerID: "s", Type: CommandSleepHost, Provider: "process"}, provider.Capabilities{})
		srv.Close()
		if suspender.suspended != tc.suspended || (err == nil) != (tc.suspended == 1) {
			t.Fatalf("after %s: suspended %d times, %v", tc.jump, suspender.suspended, err)
		}
	}
	if clock := (&SleepConfig{}).wallClock(); strings.Contains(clock.String(), "m=") {
		t.Fatalf("%s has a monotonic reading", clock)
	}
}

func TestMachineClock(t *testing.T) {
	const path = "proc/sys/kernel/random/boot_id"
	files := fstest.MapFS{path: {Data: []byte("0F2A1B3C-1111-2222-3333-44445555666a\n")}}
	clock := ReadMachineClock(files)
	if runtime.GOOS != "linux" {
		if clock != nil {
			t.Fatal("reported on an unsupported system")
		}
		return
	}
	if !clock.Valid() || strings.Contains(clock.BootID, "0f2a") {
		t.Fatalf("clock %+v", clock)
	}
	files[path] = &fstest.MapFile{Data: []byte("0f2a1b3c-1111-2222-3333-44445555666b")}
	if other := ReadMachineClock(files); other == nil || other.BootID == clock.BootID {
		t.Fatalf("another start has clock %+v", other)
	}
	for _, bad := range []fstest.MapFS{{}, {path: {Data: []byte("x")}}} {
		if got := ReadMachineClock(bad); got != nil {
			t.Fatalf("clock %+v without a boot ID", got)
		}
	}
}

func TestMachineClockIsSentOnlyIfAccepted(t *testing.T) {
	accepts, sent := false, false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		_, sent = body["machineClock"]
		if accepts {
			w.Header().Set(MachineClockHeader, "1")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c, err := NewClient(ClientConfig{ControlPlaneURL: srv.URL, EnrollmentToken: "t", Name: "h", Provider: "process",
		MachineClock: func() *core.MachineClock { return &core.MachineClock{BootID: "b"} }}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for n, want := range []bool{false, false, true} {
		accepts = n > 0
		if err := c.sendHeartbeat(t.Context(), auditTestProvider{}); err != nil {
			t.Fatal(err)
		}
		if sent != want {
			t.Fatalf("heartbeat %d: sent %t", n, sent)
		}
	}
}

type labelProvider struct{ provider.Provider }

func (labelProvider) Capabilities(context.Context) (provider.Capabilities, error) {
	return provider.Capabilities{Labels: map[string]string{"os": "linux", core.IdleSleepTag: core.IdleSleepAllowed}}, nil
}

func TestCapabilitiesReportLocalSleepPermission(t *testing.T) {
	report := func(sleep *SleepConfig) map[string]string {
		cap, err := (&Client{cfg: ClientConfig{Sleep: sleep}}).capabilities(t.Context(), labelProvider{})
		if err != nil {
			t.Fatal(err)
		}
		return cap.Labels
	}
	counter := &workerCounts{counts: []int{0}}
	for want, sleep := range map[string]*SleepConfig{
		core.IdleSleepAllowed:              NewSleepConfig(t.Context(), &fakeSuspender{}, counter),
		"not on this machine":              NewSleepConfig(t.Context(), &fakeSuspender{ready: errors.New("not on this machine")}, counter),
		"not supported with this provider": NewSleepConfig(t.Context(), &fakeSuspender{}, nil),
	} {
		if got := report(sleep); got[core.IdleSleepTag] != want || got["os"] != "linux" {
			t.Errorf("labels %v, want %q", got, want)
		}
	}
}

func TestSleepCommandRunsAloneWithMutations(t *testing.T) {
	if !CommandSleepHost.UsesMutationSlot() {
		t.Fatal("a worker could be created while the machine goes to sleep")
	}
}

// fakeSystemd answers the programs that SystemdSuspender runs.
type fakeSystemd struct {
	version, canSuspend string
	err                 error
	ran                 [][]string
}

func (f *fakeSystemd) run(_ context.Context, name string, args ...string) (string, error) {
	f.ran = append(f.ran, append([]string{name}, args...))
	switch {
	case name == "busctl":
		return f.canSuspend, f.err
	case name == "systemctl" && slices.Equal(args, []string{"--version"}):
		return f.version, nil
	}
	return "", f.err
}

func TestSystemdSuspenderReady(t *testing.T) {
	good := func() (SystemdSuspender, *fakeSystemd) {
		f := &fakeSystemd{version: "systemd 259 (259.1-1)\n+PAM", canSuspend: "s \"yes\"\n"}
		return SystemdSuspender{ControlPlaneURL: "https://hub.example.com", OS: "linux", Run: f.run,
			Files:    fstest.MapFS{"run/systemd/system/x": {}},
			LookupIP: func(context.Context, string) ([]net.IP, error) { return []net.IP{net.ParseIP("192.0.2.1")}, nil },
			LocalAddrs: func() ([]net.Addr, error) {
				return []net.Addr{&net.IPNet{IP: net.ParseIP("192.0.2.7"), Mask: net.CIDRMask(24, 32)}}, nil
			}}, f
	}
	for name, tc := range map[string]struct {
		change func(*SystemdSuspender, *fakeSystemd)
		want   string
	}{
		"ready":      {func(*SystemdSuspender, *fakeSystemd) {}, ""},
		"macOS":      {func(s *SystemdSuspender, _ *fakeSystemd) { s.OS = "darwin" }, "not supported on darwin"},
		"not set up": {func(s *SystemdSuspender, _ *fakeSystemd) { s.Run = nil }, "not set up"},
		"container": {func(s *SystemdSuspender, _ *fakeSystemd) {
			s.Files = fstest.MapFS{".dockerenv": {}, "run/systemd/system/x": {}}
		}, "container"},
		"no systemd":                {func(s *SystemdSuspender, _ *fakeSystemd) { s.Files = fstest.MapFS{} }, "without systemd"},
		"old systemd":               {func(_ *SystemdSuspender, f *fakeSystemd) { f.version = "systemd 247 (247)" }, "too old"},
		"unknown systemd":           {func(_ *SystemdSuspender, f *fakeSystemd) { f.version = "" }, "unknown"},
		"needs a password":          {func(_ *SystemdSuspender, f *fakeSystemd) { f.canSuspend = `s "challenge"` }, "does not let"},
		"cannot sleep":              {func(_ *SystemdSuspender, f *fakeSystemd) { f.canSuspend = `s "na"` }, "does not let"},
		"logind missing":            {func(_ *SystemdSuspender, f *fakeSystemd) { f.err = errors.New("no such unit") }, "no such unit"},
		"control plane on loopback": {func(s *SystemdSuspender, _ *fakeSystemd) { s.ControlPlaneURL = "http://127.0.0.1:8080" }, "runs on this machine"},
		"control plane here": {func(s *SystemdSuspender, _ *fakeSystemd) {
			s.LookupIP = func(context.Context, string) ([]net.IP, error) { return []net.IP{net.ParseIP("192.0.2.7")}, nil }
		}, "runs on this machine"},
		"control plane by address": {func(s *SystemdSuspender, _ *fakeSystemd) { s.ControlPlaneURL = "http://192.0.2.7:8080" }, "runs on this machine"},
		"name lookup fails": {func(s *SystemdSuspender, _ *fakeSystemd) {
			s.LookupIP = func(context.Context, string) ([]net.IP, error) { return nil, errors.New("x") }
		}, "could not be looked up"},
		"own addresses unknown": {func(s *SystemdSuspender, _ *fakeSystemd) {
			s.LocalAddrs = func() ([]net.Addr, error) { return nil, errors.New("x") }
		}, "addresses are unknown"},
	} {
		s, f := good()
		tc.change(&s, f)
		err := s.Ready(t.Context())
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
		for _, ran := range f.ran {
			if slices.Contains(ran, "suspend") {
				t.Errorf("%s: the check ran %v", name, ran)
			}
		}
	}

	s, f := good()
	if err := s.Suspend(t.Context()); err != nil || len(f.ran) != 1 || !slices.Equal(f.ran[0], []string{"systemctl", "--check-inhibitors=yes", "suspend"}) {
		t.Fatalf("ran %v, %v", f.ran, err)
	}
	f.err = errors.New("inhibited")
	if err := s.Suspend(t.Context()); err == nil {
		t.Fatal("a failed suspend was not reported")
	}
	if err := (SystemdSuspender{OS: "linux"}).Suspend(t.Context()); err == nil {
		t.Fatal("suspended without a way to run programs")
	}
}

func TestSleepTimeoutsFitTheClosedPeriod(t *testing.T) {
	// The control plane takes new work again after 90 seconds of heartbeats.
	if total := sleepConfirmTimeout + sleepCheckTimeout + suspendTimeout; total > 60*time.Second {
		t.Fatalf("the steps after asking can take %s", total)
	}
}
