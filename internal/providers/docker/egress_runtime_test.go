package docker

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/provider"
)

// TestEgressRuntime runs real workers against a disposable Docker daemon and
// checks what a job can reach. It changes that daemon host's firewall and adds
// interfaces, so it is opt-in and must never point at a shared machine:
//
//	RUNNERHUB_EGRESS_RUNTIME=disposable go test -run TestEgressRuntime ./internal/providers/docker
//
// TMPDIR has to be a path the daemon can bind-mount.
func TestEgressRuntime(t *testing.T) {
	if os.Getenv("RUNNERHUB_EGRESS_RUNTIME") != "disposable" {
		t.Skip("set RUNNERHUB_EGRESS_RUNTIME=disposable to run against a disposable Docker daemon")
	}
	const (
		runnerImage = "runnerhub-egress-runtime:local"
		hostIP      = "10.99.0.1"
		lanIP       = "10.99.0.2"
		hostName    = "rh-egress-test-host"
		lanName     = "rh-egress-test-lan"
		publicName  = "rh-egress-test-published"
	)
	sh := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}

	// The fixture: a neighbour on a private subnet behind the Docker host, a
	// service on the host itself and one published from another container.
	cleanup := func() {
		_ = exec.Command("docker", "rm", "-f", "-v", hostName, lanName, publicName, "rh-egress-test-build").Run()
	}
	cleanup()
	t.Cleanup(cleanup)
	serve := func(port string) string { return "nc -lk -p " + port + " -e echo ok & " }
	sh("run", "-d", "--name", hostName, "--privileged", "--network", "host", "--pid", "host", "--entrypoint", "sh", images.DefaultDinDImage, "-c", serve("9000")+"wait")
	sh("run", "-d", "--name", lanName, "--cap-add", "NET_ADMIN", "--network", "none", "--entrypoint", "sh", images.DefaultDinDImage, "-c", serve("8000")+serve("8001")+"wait")
	sh("run", "-d", "--name", publicName, "-p", "5000:5000", "--entrypoint", "sh", images.DefaultDinDImage, "-c", serve("5000")+"wait")
	host := func(script string) string { t.Helper(); return sh("exec", hostName, "sh", "-ec", script) }
	// BusyBox ip ignores the peer name, so find the peer and rename it.
	host("ip link add rhtest0 type veth; peer=$(ip link | sed -n 's/^[0-9]*: \\([a-z0-9]*\\)@rhtest0:.*/\\1/p'); ip link set $peer name rhtest1; ip addr add " + hostIP + "/24 dev rhtest0; ip link set rhtest0 up; ip link set rhtest1 netns " +
		sh("inspect", lanName, "--format", "{{.State.Pid}}"))
	sh("exec", lanName, "sh", "-ec", "ip addr add "+lanIP+"/24 dev rhtest1; ip link set rhtest1 up; ip route add default via "+hostIP)
	// New containers copy the search domains of the daemon's host.
	resolvConf := "/proc/$(pgrep -o dockerd)/root/etc/resolv.conf"
	original := host("cat " + resolvConf)
	t.Cleanup(func() {
		cmd := exec.Command("docker", "exec", "-i", hostName, "sh", "-c", "cat >"+resolvConf)
		cmd.Stdin = strings.NewReader(original + "\n")
		_ = cmd.Run()
	})
	host("echo 'search corp.example' >>" + resolvConf)
	// A rule RunnerHub does not own must survive everything below.
	host("iptables -t raw -N OPERATOR-RULES; iptables -t raw -A OPERATOR-RULES -d 192.0.2.1 -j DROP; iptables -t raw -A PREROUTING -j OPERATOR-RULES")
	t.Cleanup(func() {
		_ = exec.Command("docker", "exec", hostName, "sh", "-c", "iptables -t raw -D PREROUTING -j OPERATOR-RULES; iptables -t raw -F OPERATOR-RULES; iptables -t raw -X OPERATOR-RULES").Run()
	})
	rawTables := func() string {
		t.Helper()
		return regexp.MustCompile(`(?m)^#.*\n?|\[\d+:\d+\]`).ReplaceAllString(host("iptables-save -t raw; ip6tables-save -t raw"), "")
	}
	before := rawTables()

	// The real runner image with a stand-in for the Actions runner.
	stub := filepath.Join(t.TempDir(), "run.sh")
	if err := os.WriteFile(stub, []byte("#!/bin/bash\nexec sleep infinity\n"), 0o755); err != nil { //nolint:gosec // executable test stub
		t.Fatal(err)
	}
	sh("create", "--name", "rh-egress-test-build", images.DefaultRunnerImage)
	sh("cp", stub, "rh-egress-test-build:/home/runner/run.sh")
	sh("commit", "rh-egress-test-build", runnerImage)

	stateDir, err := os.MkdirTemp("", "rh-egress-runtime-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
	p, err := New(Config{StateDir: stateDir, HostID: "egress-runtime", AllowedImages: []string{runnerImage, images.DefaultRunnerImage}, PullPolicy: "missing", AllowPrivilegedWorkers: true})
	if err != nil {
		t.Fatal(err)
	}
	// The firewall helper must be the image that production picks.
	if image, err := p.egressHelperImage(); err != nil || image != images.DefaultRunnerImage {
		t.Fatalf("helper image %q: %v", image, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	p.checkEgress(ctx)
	if ok, reason := p.egress.result(); !ok {
		t.Fatalf("host cannot enforce internet-only egress: %s", reason)
	}
	if got := rawTables(); got != before {
		t.Fatalf("the probe left rules behind:\n%s", got)
	}

	create := func(id string, isolation core.IsolationMode, policy string, allow ...string) string {
		t.Helper()
		h, err := p.Create(ctx, provider.WorkerSpec{
			WorkerID: id, PoolID: "p", RunnerName: id, JITConfig: "jit", Image: runnerImage,
			Isolation: isolation, EgressPolicy: policy, EgressAllow: allow,
		})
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
	// Two attempts keep a lost packet from failing a "reachable" check.
	reach := func(container, ip, port string) func() bool {
		dial := fmt.Sprintf("timeout 3 bash -c 'exec 3<>/dev/tcp/%s/%s'", ip, port)
		return func() bool {
			return exec.Command("docker", "exec", container, "bash", "-c", dial+" || "+dial).Run() == nil
		}
	}
	// A blocked destination only shows as a timeout, so checks run together
	// until settle reports them.
	var pending sync.WaitGroup
	check := func(what string, reachable func() bool, want bool) {
		pending.Go(func() {
			if got := reachable(); got != want {
				t.Errorf("%s: reachable=%t, want %t", what, got, want)
			}
		})
	}
	settle := pending.Wait
	gateway := func(container string) string {
		return sh("inspect", container, "--format", "{{range .NetworkSettings.Networks}}{{.Gateway}}{{end}}")
	}

	open := create("rt-open", core.IsolationContainerTrusted, "")
	check("open: LAN", reach(open, lanIP, "8000"), true)
	check("open: host", reach(open, hostIP, "9000"), true)
	check("open: gateway", reach(open, gateway(open), "9000"), true)

	strict := create("rt-strict", core.IsolationContainerTrusted, core.EgressInternetOnly)
	check("internet-only: public", reach(strict, "1.1.1.1", "443"), true)
	check("internet-only: public name", reach(strict, "github.com", "443"), true)
	check("internet-only: LAN", reach(strict, lanIP, "8000"), false)
	check("internet-only: host", reach(strict, hostIP, "9000"), false)
	check("internet-only: gateway", reach(strict, gateway(strict), "9000"), false)
	check("internet-only: published port", reach(strict, hostIP, "5000"), false)
	check("internet-only: other worker's bridge", reach(strict, gateway(open), "9000"), false)

	// The host's search domain must not reach a restricted worker.
	search := func(container string, nested ...string) string {
		return sh(append(append([]string{"exec", container}, nested...), "sh", "-c", "grep '^search' /etc/resolv.conf || true")...)
	}
	if got := search(open); !strings.Contains(got, "corp.example") {
		t.Errorf("the fixture has no search domain to inherit: %q", got)
	}
	if got := search(strict); strings.Contains(got, "corp.example") {
		t.Errorf("internet-only worker inherited %q", got)
	}

	// Only an exact address with a port opens the Docker host.
	broad := create("rt-broad", core.IsolationContainerTrusted, core.EgressInternetOnly, "10.99.0.0/24", "10.99.0.1")
	check("broad exception: LAN", reach(broad, lanIP, "8000"), true)
	check("broad exception: host", reach(broad, hostIP, "9000"), false)

	allowed := create("rt-allow", core.IsolationContainerTrusted, core.EgressInternetOnly, lanIP+":8000", hostIP+":5000")
	check("allowlist: LAN port", reach(allowed, lanIP, "8000"), true)
	check("allowlist: other LAN port", reach(allowed, lanIP, "8001"), false)
	check("allowlist: host port", reach(allowed, hostIP, "9000"), false)
	check("allowlist: port published on the host", reach(allowed, hostIP, "5000"), true)

	dind := create("rt-dind", core.IsolationContainerDinD, core.EgressInternetOnly)
	for i := 0; ; i++ {
		if exec.Command("docker", "exec", dind, "docker", "info").Run() == nil {
			break
		}
		if i == 60 {
			t.Fatal("inner Docker daemon did not start")
		}
		time.Sleep(time.Second)
	}
	check("DinD runner: LAN", reach(dind, lanIP, "8000"), false)
	check("DinD runner: public", reach(dind, "1.1.1.1", "443"), true)
	const alpine = "alpine:3.20"
	sh("exec", dind, "docker", "pull", "-q", alpine)
	nested := func(script string, args ...string) func() bool {
		command := append(append([]string{"exec", dind, "docker", "run", "--rm"}, args...), alpine, "sh", "-c", script)
		return func() bool { return exec.Command("docker", command...).Run() == nil }
	}
	for _, network := range []string{"bridge", "job"} {
		if network == "job" {
			sh("exec", dind, "docker", "network", "create", network)
		}
		if got := search(dind, "docker", "run", "--rm", "--network", network, alpine); strings.Contains(got, "corp.example") {
			t.Errorf("nested container on %s inherited %q", network, got)
		}
	}
	check("nested: public name", nested("nc -z -w 3 github.com 443 || nc -z -w 3 github.com 443"), true)
	check("nested: LAN", nested("nc -z -w 3 "+lanIP+" 8000"), false)
	check("nested: host", nested("nc -z -w 3 "+hostIP+" 9000"), false)
	// A nested privileged container owns the worker's network namespace, so
	// nothing enforced inside it would hold.
	check("nested privileged: LAN after a firewall flush", nested(
		"apk add -q iptables; iptables -F; iptables -t nat -L >/dev/null; iptables -P OUTPUT ACCEPT; nc -z -w 3 "+lanIP+" 8000", "--privileged", "--network", "host"), false)
	settle()

	// Without the rules the same destinations are reachable, over IPv6 too once
	// a privileged job turns it on. That is what a firewall reload on the host
	// does, and the next check repairs it.
	names := p.egressNames("rt-dind")
	host("sysctl -qw net.ipv6.conf." + names.bridge + ".disable_ipv6=0; ip -6 addr add fd99::1/64 dev " + names.bridge)
	overIPv6 := nested("sysctl -qw net.ipv6.conf.eth0.disable_ipv6=0; ip -6 addr add fd99::2/64 dev eth0 2>/dev/null; sleep 3; ping -6 -c 1 -W 3 fd99::1", "--privileged", "--network", "host")
	check("IPv6: host", overIPv6, false)
	settle()
	for _, tool := range []string{"iptables", "ip6tables"} {
		host(tool + " -t raw -D PREROUTING -i " + names.bridge + " -j " + names.chain)
	}
	check("rules lost: LAN", reach(dind, lanIP, "8000"), true)
	check("rules lost: IPv6 host", overIPv6, true)
	settle()
	p.checkEgress(ctx)
	if ok, reason := p.egress.result(); !ok {
		t.Fatalf("re-apply failed: %s", reason)
	}
	check("rules re-applied: LAN", reach(dind, lanIP, "8000"), false)
	check("rules re-applied: IPv6 host", overIPv6, false)
	settle()

	// The network's labels are enough to restore a worker with a lost record.
	record := filepath.Join(p.workerStateDir("rt-allow"), egressMarker)
	if err := os.WriteFile(record, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	names = p.egressNames("rt-allow")
	host("iptables -t raw -D PREROUTING -i " + names.bridge + " -j " + names.chain + "; iptables -t raw -F " + names.chain)
	p.checkEgress(ctx)
	check("record lost: allowed LAN port", reach(allowed, lanIP, "8000"), true)
	check("record lost: other LAN port", reach(allowed, lanIP, "8001"), false)
	settle()

	// A host that cannot restore rules stops its restricted workers, and only
	// those.
	working := p.cfg
	p.cfg.AllowedImages, p.cfg.PullPolicy = []string{"missing@sha256:" + strings.Repeat("0", 64)}, "never"
	for range egressRestoreAttempts {
		p.checkEgress(ctx)
	}
	if got := p.egress.isolationState(); got != core.EgressIsolationStopped {
		t.Errorf("isolation=%q", got)
	}
	for id, want := range map[string]core.WorkerState{open: core.WorkerReady, strict: core.WorkerFailed, dind: core.WorkerFailed} {
		running := sh("inspect", id, "--format", "{{.State.Running}}")
		if state, err := p.Inspect(ctx, provider.WorkerHandle{ProviderID: id}); err != nil || state.State != want || (running == "true") != (want == core.WorkerReady) {
			t.Errorf("after failed restores: running=%s state=%+v err=%v", running, state, err)
		}
	}
	p.cfg = working
	p.checkEgress(ctx)
	if ok, reason := p.egress.result(); !ok || p.egress.isolationState() != "" {
		t.Errorf("the host did not recover: %q %q", reason, p.egress.isolationState())
	}

	for _, id := range []string{dind, allowed, broad, strict, open} {
		if err := p.Delete(ctx, provider.WorkerHandle{ProviderID: id}); err != nil {
			t.Fatalf("delete: %v", err)
		}
	}
	if got := rawTables(); got != before {
		t.Errorf("raw tables changed after cleanup.\nbefore:\n%s\nafter:\n%s", before, got)
	}
	if out := sh("network", "ls", "-q", "--filter", "label="+egressLabel); out != "" {
		t.Errorf("networks left behind: %s", out)
	}
}
