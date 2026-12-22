package proxmox

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
)

func TestCreateWaitsForPartialCloneDeletion(t *testing.T) {
	for _, deleteFailure := range []bool{false, true} {
		name := "delete succeeds"
		if deleteFailure {
			name = "delete task fails"
		}
		t.Run(name, func(t *testing.T) {
			snippetDir := filepath.Join(t.TempDir(), "snippets")
			if !deleteFailure {
				if err := os.WriteFile(snippetDir, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}

			var cloned, deleteFinished atomic.Bool
			var deleteStatusPolls atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/config"):
					if !cloned.Load() {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					_, _ = w.Write([]byte(`{"data":{"name":"` + vmName("worker") + `"}}`))
					return
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/clone"):
					cloned.Store(true)
					_, _ = w.Write([]byte(`{"data":"UPID:clone"}`))
					return
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/tasks/UPID:clone/status"):
					_, _ = w.Write([]byte(`{"data":{"status":"stopped","exitstatus":"OK"}}`))
					return
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/status/stop"):
					// Stopping an already-stopped partial clone may fail. Deletion
					// still has to be attempted and awaited.
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(`{"errors":"already stopped"}`))
					return
				case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/config"):
					if _, err := os.Stat(filepath.Join(snippetDir, "runnerhub-worker.yaml")); err != nil {
						t.Errorf("bootstrap snippet missing before config update: %v", err)
					}
					http.Error(w, "config update failed", http.StatusInternalServerError)
					return
				case r.Method == http.MethodDelete:
					_, _ = w.Write([]byte(`{"data":"UPID:delete"}`))
					return
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/tasks/"):
					poll := deleteStatusPolls.Add(1)
					if poll == 1 {
						_, _ = w.Write([]byte(`{"data":{"status":"running"}}`))
						return
					}
					deleteFinished.Store(true)
					exitStatus := "OK"
					if deleteFailure {
						exitStatus = "ERROR: test-secret"
					}
					_, _ = w.Write([]byte(`{"data":{"status":"stopped","exitstatus":"` + exitStatus + `"}}`))
					return
				default:
					t.Errorf("unexpected Proxmox request %s %s", r.Method, r.URL.Path)
					http.Error(w, "unexpected request", http.StatusBadRequest)
				}
			}))
			defer server.Close()

			p, err := New(Config{
				BaseURL: server.URL, TokenID: "test-token", TokenSecret: "test-secret",
				Node: "node", TemplateVMID: 100, SnippetDir: snippetDir, HTTPClient: server.Client(),
			})
			if err != nil {
				t.Fatal(err)
			}
			handle, err := p.Create(t.Context(), provider.WorkerSpec{
				WorkerID: "worker", RunnerName: "runner", Isolation: core.IsolationVMProvider, JITConfig: "jit",
			})
			if err == nil || !cloned.Load() || !deleteFinished.Load() || deleteStatusPolls.Load() < 2 {
				t.Fatalf("create error=%v cloned=%t deleteFinished=%t deletePolls=%d", err, cloned.Load(), deleteFinished.Load(), deleteStatusPolls.Load())
			}
			if deleteFailure {
				if !strings.HasPrefix(err.Error(), "proxmox partial VM cleanup failed") || strings.Contains(err.Error(), "test-secret") {
					t.Fatalf("expected sanitized cleanup failure first: %v", err)
				}
				if handle.ProviderID != strconv.Itoa(100000+hashID("worker")%800000)+"@worker" {
					t.Fatalf("failed delete did not return the clone handle: %+v", handle)
				}
				if _, err := os.Stat(filepath.Join(snippetDir, "runnerhub-worker.yaml")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("bootstrap snippet remained after failed delete: %v", err)
				}
			}
			if !deleteFailure && strings.Contains(err.Error(), "partial VM cleanup failed") {
				t.Fatalf("successful deletion reported cleanup failure: %v", err)
			}
		})
	}
}

func TestCreateWithMissingSnippetDirectoryUsesBoundedCleanup(t *testing.T) {
	var deleted, cloned atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/config"):
			if !cloned.Load() {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(`{"data":{"name":"` + vmName("worker") + `"}}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/clone"):
			cloned.Store(true)
			_, _ = w.Write([]byte(`{"data":"UPID:clone"}`))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/tasks/UPID:clone/status"):
			_, _ = w.Write([]byte(`{"data":{"status":"stopped","exitstatus":"OK"}}`))
		case r.Method == http.MethodDelete:
			deleted.Store(true)
			_, _ = w.Write([]byte(`{"data":""}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/status/stop"):
			_, _ = w.Write([]byte(`{"data":""}`))
		default:
			t.Errorf("unexpected Proxmox request %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	p, err := New(Config{BaseURL: server.URL, TokenID: "test-token", TokenSecret: "test-secret", Node: "node", TemplateVMID: 100, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.Create(t.Context(), provider.WorkerSpec{
		WorkerID: "worker", RunnerName: "runner", Isolation: core.IsolationVMProvider, JITConfig: "jit",
	})
	if err == nil || !strings.Contains(err.Error(), "snippet directory is required") || !deleted.Load() {
		t.Fatalf("create error=%v delete requested=%t", err, deleted.Load())
	}
}

func TestCreateReplay(t *testing.T) {
	for _, status := range []string{"running", "stopped", "error"} {
		t.Run(status, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/config"):
					w.Write([]byte(`{"data":{"name":"runnerhub-Test--1"}}`))
				case strings.HasSuffix(r.URL.Path, "/status/current"):
					if status == "error" {
						http.Error(w, "failed", 500)
						return
					}
					w.Write([]byte(`{"data":{"status":"` + status + `"}}`))
				case status == "stopped" && r.Method == "PUT":
					w.Write([]byte("{}"))
				case status == "stopped" && strings.HasSuffix(r.URL.Path, "/status/start"):
					http.Error(w, "start failed", 500)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
			}))
			defer server.Close()
			dir := t.TempDir()
			p := Provider{cfg: Config{BaseURL: server.URL, Node: "node", SnippetDir: dir}, client: server.Client()}
			h, err := p.Create(t.Context(), provider.WorkerSpec{WorkerID: "Test__1", RunnerName: "runner", JITConfig: "secret", Isolation: core.IsolationVMProvider})
			want := strconv.Itoa(100000+hashID("Test__1")%800000) + "@Test--1"
			if (err == nil) != (status == "running") || h.ProviderID != want {
				t.Fatalf("handle=%+v error=%v", h, err)
			}
			if _, err := os.Stat(filepath.Join(dir, "runnerhub-Test--1.yaml")); status != "stopped" && !os.IsNotExist(err) {
				t.Fatal("unexpected snippet")
			}
		})
	}
}

func TestCleanupRequiresOwnedVM(t *testing.T) {
	var reads, writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			reads.Add(1)
			w.Write([]byte(`{"data":{"name":"runnerhub-Test_1"}}`))
			return
		}
		writes.Add(1)
		w.Write([]byte("{}"))
	}))
	defer server.Close()
	p := Provider{cfg: Config{BaseURL: server.URL, Node: "node", TemplateVMID: 123456}, client: server.Client()}
	for _, id := range []string{"", "100", "100000", "100000@", "100000@a@b", "100000@../x", "100000@-a", "100000@a_", "0100000@x", "900000@x", "123456@x"} {
		h := provider.WorkerHandle{ProviderID: id}
		if p.Stop(t.Context(), h) == nil || p.Delete(t.Context(), h) == nil {
			t.Fatalf("accepted %q", id)
		}
	}
	if reads.Load() != 0 {
		t.Fatal("queried invalid handles")
	}
	h := provider.WorkerHandle{ProviderID: "100000@other"}
	if p.Stop(t.Context(), h) == nil || p.Delete(t.Context(), h) == nil || writes.Load() != 0 {
		t.Fatal("accepted foreign VM")
	}
	h.ProviderID = strconv.Itoa(100000+hashID("Test_1")%800000) + "@Test-1"
	if err := p.Delete(t.Context(), h); err != nil || writes.Load() != 2 {
		t.Fatalf("legacy delete: %v, writes=%d", err, writes.Load())
	}
}

func TestCreateCloneFailureCleansUpOrReturnsHandle(t *testing.T) {
	for _, deleteFailure := range []bool{false, true} {
		name := "cleanup succeeds"
		if deleteFailure {
			name = "cleanup fails returns handle"
		}
		t.Run(name, func(t *testing.T) {
			var stopCalled, deleteCalled, cloned atomic.Bool
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/config"):
					if !cloned.Load() {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					_, _ = w.Write([]byte(`{"data":{"name":"` + vmName("worker") + `"}}`))
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/clone"):
					// Clone task starts and allocates the VMID before failing.
					cloned.Store(true)
					_, _ = w.Write([]byte(`{"data":"UPID:clone"}`))
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/tasks/UPID:clone/status"):
					_, _ = w.Write([]byte(`{"data":{"status":"stopped","exitstatus":"ERROR: disk full"}}`))
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/status/stop"):
					stopCalled.Store(true)
					_, _ = w.Write([]byte(`{"data":""}`))
				case r.Method == http.MethodDelete:
					deleteCalled.Store(true)
					if deleteFailure {
						http.Error(w, "VM is locked (clone)", http.StatusInternalServerError)
						return
					}
					_, _ = w.Write([]byte(`{"data":""}`))
				default:
					t.Errorf("unexpected Proxmox request %s %s", r.Method, r.URL.Path)
					http.Error(w, "unexpected request", http.StatusBadRequest)
				}
			}))
			defer server.Close()

			p, err := New(Config{
				BaseURL: server.URL, TokenID: "test-token", TokenSecret: "test-secret",
				Node: "node", TemplateVMID: 100, HostID: "host-1", SnippetDir: t.TempDir(), HTTPClient: server.Client(),
			})
			if err != nil {
				t.Fatal(err)
			}
			handle, err := p.Create(t.Context(), provider.WorkerSpec{
				WorkerID: "worker", RunnerName: "runner", Isolation: core.IsolationVMProvider, JITConfig: "jit",
			})
			if err == nil || !stopCalled.Load() || !deleteCalled.Load() {
				t.Fatalf("create err=%v stop=%t delete=%t", err, stopCalled.Load(), deleteCalled.Load())
			}
			wantHandle := strconv.Itoa(100000+hashID("worker")%800000) + "@worker"
			if deleteFailure {
				if handle.ProviderID != wantHandle || handle.HostID != "host-1" {
					t.Fatalf("expected non-empty handle %q on failed cleanup, got %+v", wantHandle, handle)
				}
				if !strings.Contains(err.Error(), "proxmox partial VM cleanup failed") || !strings.Contains(err.Error(), "disk full") {
					t.Fatalf("expected joined cleanup and clone error, got %v", err)
				}
			} else {
				if handle.ProviderID != "" {
					t.Fatalf("expected empty handle after successful cleanup, got %+v", handle)
				}
				if !strings.Contains(err.Error(), "disk full") {
					t.Fatalf("expected clone error, got %v", err)
				}
			}
		})
	}
}

func TestCreateCloneFailureForeignVMIDIsNotDestroyed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config func(w http.ResponseWriter)
		reason string
	}{
		{"foreign owner", func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"data":{"name":"someone-elses-vm"}}`)) }, `already owned by "someone-elses-vm"`},
		{"ownership unconfirmable", func(w http.ResponseWriter) { http.Error(w, "boom", http.StatusInternalServerError) }, "boom"},
		{"error echoes auth header", func(w http.ResponseWriter) {
			http.Error(w, "bad request: Authorization: PVEAPIToken=test-token=test-secret", http.StatusBadGateway)
		}, "PVEAPIToken=test-token=[redacted]"},
		{"foreign name echoes secret", func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"data":{"name":"vm-test-secret"}}`)) }, `already owned by "vm-[redacted]"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cloned, destructive atomic.Bool
			var clonedVMID atomic.Value
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/config"):
					if !cloned.Load() {
						w.WriteHeader(http.StatusNotFound) // preflight: VMID looked free
						return
					}
					tc.config(w) // another client claimed it before our clone
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/clone"):
					_ = r.ParseForm()
					clonedVMID.Store(r.PostForm.Get("newid"))
					cloned.Store(true)
					_, _ = w.Write([]byte(`{"data":"UPID:clone"}`))
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/tasks/UPID:clone/status"):
					_, _ = w.Write([]byte(`{"data":{"status":"stopped","exitstatus":"ERROR: VM already exists"}}`))
				case strings.HasSuffix(r.URL.Path, "/status/stop") || r.Method == http.MethodDelete:
					destructive.Store(true)
					_, _ = w.Write([]byte(`{"data":""}`))
				default:
					http.Error(w, "unexpected request", http.StatusBadRequest)
				}
			}))
			defer server.Close()
			p, err := New(Config{
				BaseURL: server.URL, TokenID: "test-token", TokenSecret: "test-secret",
				Node: "node", TemplateVMID: 100, HostID: "host-1", SnippetDir: t.TempDir(), HTTPClient: server.Client(),
			})
			if err != nil {
				t.Fatal(err)
			}
			handle, err := p.Create(t.Context(), provider.WorkerSpec{
				WorkerID: "worker", RunnerName: "runner", Isolation: core.IsolationVMProvider, JITConfig: "jit",
			})
			if err == nil || !strings.Contains(err.Error(), "already exists") {
				t.Fatalf("expected clone error, got %v", err)
			}
			// The skip note names the VMID and why ownership was not confirmed.
			vmid, _ := clonedVMID.Load().(string)
			if vmid == "" || !strings.Contains(err.Error(), "partial VM "+vmid+" cleanup skipped") || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("expected cleanup-skipped note with VMID %q and %q, got %v", vmid, tc.reason, err)
			}
			if strings.Contains(err.Error(), "test-secret") {
				t.Fatalf("token secret leaked into error: %v", err)
			}
			if destructive.Load() {
				t.Fatal("stop/delete issued against a VM not confirmed ours")
			}
			if handle.ProviderID != "" {
				t.Fatalf("expected empty handle, got %+v", handle)
			}
		})
	}
}

func TestCreateAmbiguousCloneResponseIsNotDestructiveOnForeignVM(t *testing.T) {
	for _, tc := range []struct {
		name  string
		clone string
		task  string
	}{
		{"empty UPID", `{"data":""}`, ""},
		{"stopped task with empty exitstatus", `{"data":"UPID:clone"}`, `{"data":{"status":"stopped","exitstatus":""}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cloned, destructive atomic.Bool
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/config"):
					if !cloned.Load() {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					_, _ = w.Write([]byte(`{"data":{"name":"someone-elses-vm"}}`))
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/clone"):
					cloned.Store(true)
					_, _ = w.Write([]byte(tc.clone))
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/tasks/UPID:clone/status"):
					_, _ = w.Write([]byte(tc.task))
				case strings.HasSuffix(r.URL.Path, "/status/stop") || r.Method == http.MethodDelete:
					destructive.Store(true)
					_, _ = w.Write([]byte(`{"data":""}`))
				default:
					t.Errorf("unexpected Proxmox request %s %s", r.Method, r.URL.Path)
					http.Error(w, "unexpected request", http.StatusBadRequest)
				}
			}))
			defer server.Close()
			p, err := New(Config{
				BaseURL: server.URL, TokenID: "test-token", TokenSecret: "test-secret",
				Node: "node", TemplateVMID: 100, HostID: "host-1", SnippetDir: t.TempDir(), HTTPClient: server.Client(),
			})
			if err != nil {
				t.Fatal(err)
			}
			handle, err := p.Create(t.Context(), provider.WorkerSpec{
				WorkerID: "worker", RunnerName: "runner", Isolation: core.IsolationVMProvider, JITConfig: "jit",
			})
			if err == nil {
				t.Fatal("expected ambiguous clone to fail")
			}
			if destructive.Load() {
				t.Fatal("stop/delete issued against a foreign VM")
			}
			if handle.ProviderID != "" {
				t.Fatalf("expected empty handle, got %+v", handle)
			}
		})
	}
}

func TestTaskExitStatusRedactsTokenSecret(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			_, _ = w.Write([]byte(`{"data":"UPID:job"}`))
		case strings.Contains(r.URL.Path, "/tasks/UPID:job/status"):
			_, _ = w.Write([]byte(`{"data":{"status":"stopped","exitstatus":"ERROR: auth PVEAPIToken=test-token=test-secret"}}`))
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	p, err := New(Config{
		BaseURL: server.URL, TokenID: "test-token", TokenSecret: "test-secret",
		Node: "node", TemplateVMID: 100, HostID: "host-1", SnippetDir: t.TempDir(), HTTPClient: server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	err = p.task(t.Context(), http.MethodPost, "/api2/json/nodes/node/qemu/101/status/start", nil)
	if err == nil || strings.Contains(err.Error(), "test-secret") || !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("expected redacted task failure, got %v", err)
	}
}
