package docker

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/provider"
)

// TestIsolatedWorkerRuntime checks with real workers what jobs can reach with
// and without RUNNERHUB_DOCKER_ISOLATE_WORKERS. Like TestEgressRuntime it is
// opt-in, and only for a disposable Docker daemon:
//
//	RUNNERHUB_EGRESS_RUNTIME=disposable go test -run TestIsolatedWorkerRuntime ./internal/providers/docker
func TestIsolatedWorkerRuntime(t *testing.T) {
	if os.Getenv("RUNNERHUB_EGRESS_RUNTIME") != "disposable" {
		t.Skip("set RUNNERHUB_EGRESS_RUNTIME=disposable to run against a disposable Docker daemon")
	}
	const (
		runnerImage = "runnerhub-isolated-runtime:local"
		buildName   = "rh-isolated-test-build"
		hostName    = "rh-isolated-test-host"
		lanName     = "rh-isolated-test-lan"
		hostIP      = "10.98.0.1"
		lanIP       = "10.98.0.2"
		alpine      = "alpine:3.20"
	)
	sh := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	cleanup := func() { _ = exec.Command("docker", "rm", "-f", "-v", buildName, hostName, lanName).Run() }
	cleanup()
	t.Cleanup(cleanup)

	// A service on the host and one on a private subnet behind it.
	sh("run", "-d", "--name", hostName, "--privileged", "--network", "host", "--pid", "host", "--entrypoint", "sh", images.DefaultDinDImage, "-c", "exec nc -lk -p 9000 -e echo ok")
	sh("run", "-d", "--name", lanName, "--cap-add", "NET_ADMIN", "--network", "none", "--entrypoint", "sh", images.DefaultDinDImage, "-c", "exec nc -lk -p 8000 -e echo ok")
	sh("exec", hostName, "sh", "-ec", "ip link add rhiso0 type veth; peer=$(ip link | sed -n 's/^[0-9]*: \\([a-z0-9]*\\)@rhiso0:.*/\\1/p'); ip link set $peer name rhiso1; ip addr add "+hostIP+"/24 dev rhiso0; ip link set rhiso0 up; ip link set rhiso1 netns "+
		sh("inspect", lanName, "--format", "{{.State.Pid}}"))
	sh("exec", lanName, "sh", "-ec", "ip addr add "+lanIP+"/24 dev rhiso1; ip link set rhiso1 up; ip route add default via "+hostIP)

	stub := filepath.Join(t.TempDir(), "run.sh")
	if err := os.WriteFile(stub, []byte("#!/bin/bash\nexec sleep infinity\n"), 0o755); err != nil { //nolint:gosec // executable test stub
		t.Fatal(err)
	}
	sh("create", "--name", buildName, images.DefaultRunnerImage)
	sh("cp", stub, buildName+":/home/runner/run.sh")
	sh("commit", buildName, runnerImage)

	stateDir, err := os.MkdirTemp("", "rh-isolated-runtime-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
	p, err := New(Config{StateDir: stateDir, HostID: "isolated-runtime", AllowedImages: []string{runnerImage}, PullPolicy: "missing", AllowPrivilegedWorkers: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	create := func(id string, isolation core.IsolationMode) string {
		t.Helper()
		h, err := p.Create(ctx, provider.WorkerSpec{WorkerID: id, PoolID: "p", RunnerName: id, JITConfig: "jit", Image: runnerImage, Isolation: isolation})
		if err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
		t.Cleanup(func() {
			if err := p.Delete(context.Background(), h); err != nil {
				t.Errorf("delete %s: %v", id, err)
			}
		})
		return h.ProviderID
	}
	address := func(container string) string {
		t.Helper()
		return sh("inspect", container, "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}")
	}
	check := func(what, container, ip, port string, want bool) {
		t.Helper()
		dial := fmt.Sprintf("timeout 3 bash -c 'exec 3<>/dev/tcp/%s/%s'", ip, port)
		if got := exec.Command("docker", "exec", container, "bash", "-c", dial+" || "+dial).Run() == nil; got != want {
			t.Errorf("%s: reachable=%t, want %t", what, got, want)
		}
	}
	// A job with a service container whose port is published in its own daemon.
	serve := func(dind string) {
		t.Helper()
		for i := 0; exec.Command("docker", "exec", dind, "docker", "info").Run() != nil; i++ {
			if i == 60 {
				t.Fatal("inner Docker daemon did not start")
			}
			time.Sleep(time.Second)
		}
		sh("exec", dind, "docker", "run", "-d", "-p", "5432:5432", alpine, "nc", "-lk", "-p", "5432", "-e", "echo", "ok")
	}

	shared := create("rt-shared", core.IsolationContainerDinD)
	neighbour := create("rt-neighbour", core.IsolationContainerTrusted)
	serve(shared)
	check("default: another job's service", neighbour, address(shared), "5432", true)

	p.cfg.IsolateWorkers = true
	service := create("rt-service", core.IsolationContainerDinD)
	isolated := create("rt-isolated", core.IsolationContainerTrusted)
	serve(service)
	check("isolated: its own service", service, address(service), "5432", true)
	check("isolated: another isolated job's service", isolated, address(service), "5432", false)
	check("isolated: a service on the shared bridge", isolated, address(shared), "5432", false)
	check("shared bridge: an isolated job's service", neighbour, address(service), "5432", false)
	for name, container := range map[string]string{"trusted": isolated, "DinD": service} {
		check(name+": public name", container, "github.com", "443", true)
		check(name+": LAN", container, lanIP, "8000", true)
		check(name+": host", container, hostIP, "9000", true)
	}

	// Nested containers keep the resolvers that they have on the shared bridge.
	resolvers := func(dind string) (servers []string) {
		for _, line := range strings.Split(sh("exec", dind, "docker", "run", "--rm", alpine, "cat", "/etc/resolv.conf"), "\n") {
			if server, ok := strings.CutPrefix(line, "nameserver "); ok {
				servers = append(servers, server)
			}
		}
		return servers
	}
	if before, after := resolvers(shared), resolvers(service); len(before) == 0 || !slices.Equal(before, after) {
		t.Errorf("nested resolvers: shared bridge %v, isolated %v", before, after)
	}
	sh("exec", service, "docker", "run", "--rm", alpine, "nc", "-z", "-w", "5", "github.com", "443")

	for _, id := range []string{service, isolated, shared, neighbour} {
		if err := p.Delete(ctx, provider.WorkerHandle{ProviderID: id}); err != nil {
			t.Fatalf("delete: %v", err)
		}
	}
	if out := sh("network", "ls", "-q", "--filter", "label="+workerNetworkLabel); out != "" {
		t.Errorf("networks left behind: %s", out)
	}
}

// TestExhaustedNetworksRuntime uses up a real daemon's address pools, so it too
// is only for a disposable one. It needs no image.
func TestExhaustedNetworksRuntime(t *testing.T) {
	if os.Getenv("RUNNERHUB_EGRESS_RUNTIME") != "disposable" {
		t.Skip("set RUNNERHUB_EGRESS_RUNTIME=disposable to run against a disposable Docker daemon")
	}
	docker := func(args ...string) (string, error) {
		out, err := exec.Command("docker", args...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	var fill []string
	t.Cleanup(func() {
		for _, name := range fill {
			_, _ = docker("network", "rm", name)
		}
	})
	for {
		name := fmt.Sprintf("rh-agent-fill-%d", len(fill))
		out, err := docker("network", "create", name)
		if err != nil {
			if !addressPoolsExhausted(fmt.Errorf("%s", out)) {
				t.Fatalf("not recognized as a full daemon: %s", out)
			}
			break
		}
		fill = append(fill, name)
	}
	t.Logf("%d networks filled the address pools", len(fill))

	p, err := New(Config{StateDir: t.TempDir(), HostID: "full-runtime", IsolateWorkers: true})
	if err != nil {
		t.Fatal(err)
	}
	stateDir := p.workerStateDir("w1")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	spec := provider.WorkerSpec{WorkerID: "w1"}
	if _, err := p.prepareWorkerNetwork(t.Context(), spec, stateDir); err == nil || p.egress.exhausted() == "" {
		t.Fatalf("full=%q err=%v", p.egress.exhausted(), err)
	}
	if err := p.releaseWorkerNetwork(t.Context(), stateDir); err != nil {
		t.Fatal(err)
	}
	probe := func(full bool) {
		t.Helper()
		p.egress.mu.Lock()
		p.egress.networkProbed = time.Time{} // Do not wait for the interval.
		p.egress.mu.Unlock()
		p.networksExhausted()
		waitForProbe(t, p)
		if (p.egress.exhausted() != "") != full {
			t.Fatalf("full=%q, want %t", p.egress.exhausted(), full)
		}
	}
	probe(true)
	if out, err := docker("network", "rm", fill[0]); err != nil {
		t.Fatal(out)
	}
	fill = fill[1:]
	// Other software may use the name of the test network.
	taken := p.workerNetworkName(networkProbeWorker)
	if out, err := docker("network", "create", taken); err != nil {
		t.Fatal(out)
	}
	fill = append(fill, taken)
	probe(true)
	if reason := p.egress.exhausted(); reason != egressProbeNameTaken {
		t.Fatalf("reason %q", reason)
	}
	if out, err := docker("network", "rm", taken); err != nil {
		t.Fatalf("the probe removed another network: %s", out)
	}
	fill = fill[:len(fill)-1]
	probe(false)
	if _, err := p.prepareWorkerNetwork(t.Context(), spec, stateDir); err != nil {
		t.Fatalf("the host has room, yet: %v", err)
	}
	if err := p.releaseWorkerNetwork(t.Context(), stateDir); err != nil {
		t.Fatal(err)
	}
	if out, _ := docker("network", "ls", "-q", "--filter", "label="+workerNetworkLabel); out != "" {
		t.Fatalf("networks left behind: %s", out)
	}
	for _, name := range fill {
		if _, err := docker("network", "inspect", name); err != nil {
			t.Errorf("another network was removed: %s", name)
		}
	}
}
