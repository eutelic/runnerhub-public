package main

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

type lostRequest struct {
	*testing.T
	*scaler
	gh     *fakeScaleSetRunnerClient
	refuse bool // The controller does not confirm that the runner is unknown.
	// onAdmission runs before the controller answers a request for a worker.
	onAdmission func()
}

func newLostRequest(t *testing.T) *lostRequest {
	f := &lostRequest{T: t, gh: &fakeScaleSetRunnerClient{named: map[string]*scaleset.RunnerReference{}}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/pools/p/scale-admission" {
			_ = json.NewEncoder(w).Encode(scaleAdmissionResponse{Verified: true, Healthy: true})
			return
		}
		var in struct {
			RunnerName       string `json:"runnerName"`
			GitHubRunnerID   int64  `json:"githubRunnerId"`
			AbandonIfMissing bool   `json:"abandonIfMissing"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in.AbandonIfMissing && f.refuse {
			w.WriteHeader(http.StatusConflict)
			return
		}
		if in.AbandonIfMissing {
			_ = json.NewEncoder(w).Encode(map[string]any{"poolId": "p", "runnerName": in.RunnerName, "githubRunnerId": in.GitHubRunnerID, "abandoned": true})
			return
		}
		f.onAdmission()
		_ = json.NewEncoder(w).Encode(workerResponse{ID: "w", PoolID: "p", RunnerName: in.RunnerName, GitHubRunnerID: in.GitHubRunnerID, State: "requested"})
	}))
	t.Cleanup(server.Close)
	f.scaler = &scaler{journal: registrationJournal(t.TempDir()), scaleSetID: 10, max: 5, github: f.gh, names: map[string]string{},
		logger: slog.New(slog.DiscardHandler), hub: runnerHubClient{base: server.URL, http: server.Client(), poolID: "p"}}
	return f
}

func (f *lostRequest) files(pattern string) []string {
	f.Helper()
	files, err := filepath.Glob(filepath.Join(string(f.journal), pattern))
	if err != nil {
		f.Fatal(err)
	}
	return files
}

func (f *lostRequest) note(name string, age time.Duration) {
	f.Helper()
	if path, err := f.journal.noteRequest(name, time.Now().Add(-age)); err != nil || path == "" {
		f.Fatal(path, err)
	}
}

func (f *lostRequest) recover(workers ...workerResponse) {
	f.Helper()
	if err := f.recoverRegistrations(f.Context(), workers, newRemovalBudget()); err != nil {
		f.Fatal(err)
	}
}

// GitHub made a runner, but its reply never arrived.
func TestRunnerOfInterruptedRequestIsRemoved(t *testing.T) {
	f := newLostRequest(t)
	f.gh.generateErr = errors.New("connection lost")
	if _, err := f.provisionRunners(t.Context(), t.Context(), poolHealthResponse{Healthy: true}, 1, 1); err == nil {
		t.Fatal("the request did not fail")
	}
	notes := f.files("*")
	if len(notes) != 1 || !strings.HasSuffix(notes[0], requestNoteSuffix) {
		t.Fatalf("journal %v", notes)
	}
	var note registration
	data, err := os.ReadFile(notes[0])
	if err != nil || json.Unmarshal(data, &note) != nil || note.Name == "" {
		t.Fatalf("%s %v", data, err)
	}
	f.gh.named[note.Name] = &scaleset.RunnerReference{ID: 42, Name: note.Name, RunnerScaleSetID: 10}

	f.recover()
	if len(f.gh.namedCalls) != 0 {
		t.Fatal("asked about a request that may still be running")
	}
	note.AskedAt = note.AskedAt.Add(-lostRequestAge)
	if err := f.journal.write(notes[0], note); err != nil {
		t.Fatal(err)
	}
	f.recover()
	if !slices.Equal(f.gh.removeCalls, []int64{42}) || len(f.files("*")) != 0 {
		t.Fatalf("removed %v, journal %v", f.gh.removeCalls, f.files("*"))
	}
}

func TestInterruptedRequestRecovery(t *testing.T) {
	const name = "runnerhub-1-0"
	for _, tc := range []struct {
		name     string
		age      time.Duration
		found    *scaleset.RunnerReference
		err      error
		workers  []workerResponse
		looksUp  bool
		noteLeft bool
	}{
		{name: "never created", age: time.Hour, looksUp: true},
		{name: "another name", age: time.Hour, found: &scaleset.RunnerReference{ID: 42, Name: "someone-elses", RunnerScaleSetID: 10}, looksUp: true},
		{name: "another scale set", age: time.Hour, found: &scaleset.RunnerReference{ID: 42, Name: name, RunnerScaleSetID: 11}, looksUp: true},
		{name: "no scale set", age: time.Hour, found: &scaleset.RunnerReference{ID: 42, Name: name}, looksUp: true},
		{name: "GitHub fails", age: time.Hour, err: errors.New("unavailable"), looksUp: true, noteLeft: true},
		{name: "known worker", age: time.Hour, found: &scaleset.RunnerReference{ID: 42, Name: name, RunnerScaleSetID: 10}, looksUp: true,
			workers: []workerResponse{{ID: "w", PoolID: "p", RunnerName: name, GitHubRunnerID: 42, State: "busy"}}},
		{name: "too recent", age: lostRequestAge - time.Minute, found: &scaleset.RunnerReference{ID: 42, Name: name, RunnerScaleSetID: 10}, noteLeft: true},
		{name: "GitHub removed it by now", age: lostRequestExpiry + time.Minute, found: &scaleset.RunnerReference{ID: 42, Name: name, RunnerScaleSetID: 10}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLostRequest(t)
			f.gh.named[name], f.gh.namedErr = tc.found, tc.err
			f.note(name, tc.age)
			f.recover(tc.workers...)
			f.recover(tc.workers...)
			if len(f.gh.removeCalls) != 0 {
				t.Errorf("removed %v", f.gh.removeCalls)
			}
			// The second pass comes too soon for another lookup.
			if want := map[bool]int{true: 1}[tc.looksUp]; len(f.gh.namedCalls) != want {
				t.Errorf("%d lookups, want %d", len(f.gh.namedCalls), want)
			}
			if left := len(f.files("*")) == 1; left != tc.noteLeft {
				t.Errorf("journal %v", f.files("*"))
			}
		})
	}
}

// A runner that can't be removed yet must not keep new ones from starting.
func TestInterruptedRequestIsRetriedWithoutBlocking(t *testing.T) {
	const name = "runnerhub-1-0"
	f := newLostRequest(t)
	f.gh.named[name] = &scaleset.RunnerReference{ID: 42, Name: name, RunnerScaleSetID: 10}
	f.note(name, time.Hour)
	pass := func(removals, left int) {
		t.Helper()
		f.nextLostLookup = time.Time{}
		f.recover()
		if len(f.gh.removeCalls) != removals || len(f.files("*"+requestNoteSuffix)) != left || len(f.files("*.json")) != 0 {
			t.Fatalf("removed %v, journal %v", f.gh.removeCalls, f.files("*"))
		}
	}
	f.refuse = true
	pass(0, 1)
	f.refuse, f.gh.removeErr = false, errors.New("forbidden")
	pass(1, 1)
	f.gh.removeErr = nil
	pass(2, 0)
}

// A runner that GitHub refuses to remove must not hold up the others.
func TestInterruptedRequestsTakeTurns(t *testing.T) {
	f := newLostRequest(t)
	for i, name := range []string{"a", "b", "c", "d"} {
		f.gh.named[name] = &scaleset.RunnerReference{ID: i + 1, Name: name, RunnerScaleSetID: 10}
		f.note(name, 5*time.Hour-time.Duration(i)*time.Hour)
	}
	f.gh.removeErrs = map[int64]error{1: errors.New("forbidden"), 3: errors.New("forbidden")}
	for range 7 {
		f.nextLostLookup = time.Time{}
		f.recover()
		f.recover() // Within the same minute, nothing is asked.
	}
	if want := []int64{1, 2, 3, 4, 1, 3, 1}; !slices.Equal(f.gh.removeCalls, want) || len(f.files("*")) != 2 {
		t.Fatalf("removed %v, want %v; journal %v", f.gh.removeCalls, want, f.files("*"))
	}
}

func TestInvalidRequestNoteIsDropped(t *testing.T) {
	f := newLostRequest(t)
	for name, text := range map[string]string{"1": "{", "2": "{}", "3": `{"name":"x"}`} {
		if err := os.WriteFile(filepath.Join(string(f.journal), name+requestNoteSuffix), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.recover()
	if len(f.gh.namedCalls) != 0 || len(f.files("*")) != 0 {
		t.Fatalf("lookups %v, journal %v", f.gh.namedCalls, f.files("*"))
	}
}

// The note must be gone before anyone else can get the credentials.
func TestRequestNoteEndsBeforeAdmission(t *testing.T) {
	f := newLostRequest(t)
	f.gh.jit = &scaleset.RunnerScaleSetJitRunnerConfig{Runner: &scaleset.RunnerReference{ID: 42}, EncodedJITConfig: "jit"}
	admitted := false
	f.onAdmission = func() {
		admitted = true
		if notes := f.files("*" + requestNoteSuffix); len(notes) != 0 {
			t.Errorf("notes at admission: %v", notes)
		}
	}
	if _, err := f.provisionRunners(t.Context(), t.Context(), poolHealthResponse{Healthy: true}, 1, 1); err != nil || !admitted {
		t.Fatal(admitted, err)
	}
	if left := f.files("*"); len(left) != 0 {
		t.Fatalf("journal %v", left)
	}
}

// Without a note, or if it can't be removed, no worker may be created.
func TestRequestNoteFailuresStopAdmission(t *testing.T) {
	f := newLostRequest(t)
	f.onAdmission = func() { t.Error("a worker was requested") }
	journal := f.journal
	f.journal += "/missing"
	if _, err := f.provisionRunners(t.Context(), t.Context(), poolHealthResponse{Healthy: true}, 1, 1); err == nil || f.gh.generateCalls != 0 {
		t.Fatalf("GitHub was asked %d times, %v", f.gh.generateCalls, err)
	}
	f.journal = journal
	stuck := filepath.Join(string(journal), "stuck"+requestNoteSuffix)
	if err := os.MkdirAll(filepath.Join(stuck, "child"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admitRegistration(t.Context(), registration{Name: "n", ID: 42, request: stuck}, "jit", false, false); err == nil || !slices.Equal(f.gh.removeCalls, []int64{42}) {
		t.Fatalf("removed %v, %v", f.gh.removeCalls, err)
	}
}

func TestRequestNotesAreLimited(t *testing.T) {
	f := newLostRequest(t)
	for i := range maxRequestNotes {
		f.note("runner", time.Duration(i)*time.Second)
	}
	if path, err := f.journal.noteRequest("one more", time.Now()); err != nil || path != "" || len(f.files("*")) != maxRequestNotes {
		t.Fatalf("%q %v", path, err)
	}
}
