package docker

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/provider"
)

// mirrorDaemon fakes the parts of Docker that own the mirror's resources. Its
// output and exit codes were recorded from Docker 29.8.1.
type mirrorDaemon struct {
	calls []string

	container, foreign bool
	config, health, ip string
	stopped            bool
	volume             bool
	volumeRole, volLbl string
	volumeInUse        bool
	icc                string
	cacheKiB           int64
	restarts           int
	evictions          int
	freeGiB            int64 // 0 means plenty
	filesystem         string
	cannotStart        bool
	fail               string // command prefix that errors
}

var mirrorContainerID = strings.Repeat("c", 64)

// failed reports a command the way execRunner does.
func failed(code int, output string) (string, error) {
	return output, fmt.Errorf("docker: exit status %d: %s", code, sanitize(output))
}

func (d *mirrorDaemon) Run(_ context.Context, _ string, a ...string) (string, error) {
	joined, last := strings.Join(a, " "), a[len(a)-1]
	d.calls = append(d.calls, joined)
	if d.fail != "" && strings.HasPrefix(joined, d.fail) {
		return failed(1, "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?\n")
	}
	if a[0] == "exec" && a[1] == mirrorContainerID {
		return d.exec(strings.Join(a[2:], " "))
	}
	switch {
	case strings.HasPrefix(joined, "inspect --type container") && strings.Contains(joined, registryMirrorPrefix):
		if !d.container {
			return failed(1, "\nError response from daemon: No such container: "+last+"\n")
		}
		owner := strings.TrimPrefix(last, registryMirrorPrefix)
		if d.foreign {
			owner = "someone-else"
		}
		return fmt.Sprintf("%s|%s|%s|%s|%t|%s|%s\n", mirrorContainerID, registryMirrorRole, owner, d.config, !d.stopped, d.health, d.ip), nil
	case strings.HasPrefix(joined, "inspect runnerhub-w1"):
		return failed(1, "\nerror: no such object: "+a[1]+"\n")
	case strings.HasPrefix(joined, "network inspect bridge"):
		if d.icc == "" {
			return "true\n", nil
		}
		return d.icc + "\n", nil
	case strings.HasPrefix(joined, "volume inspect"):
		if !d.volume {
			return failed(1, "\nError response from daemon: get "+last+": no such volume\n")
		}
		return last + "|" + d.volumeRole + "|" + d.volLbl + "\n", nil
	case strings.HasPrefix(joined, "volume create"):
		d.volume, d.volumeRole, d.volLbl = true, registryMirrorRole, strings.TrimPrefix(last, registryMirrorPrefix)
		return last + "\n", nil
	case strings.HasPrefix(joined, "volume rm"):
		if d.volumeInUse {
			return failed(1, "Error response from daemon: remove "+last+": volume is in use - ["+strings.Repeat("e", 64)+"]\n")
		}
		d.volume = false
		return last + "\n", nil
	case joined == "rm -f -v "+mirrorContainerID:
		d.container = false
		return last + "\n", nil
	case strings.HasSuffix(joined, "-Pk /etc/hosts"):
		return d.df("/etc/hostname"), nil
	case joined == "start "+mirrorContainerID:
		if d.cannotStart {
			return failed(1, "Error response from daemon: No such container: "+last+"\nfailed to start containers: "+last+"\n")
		}
		d.stopped, d.health = false, "starting"
		return last + "\n", nil
	case strings.HasPrefix(joined, "run -d --name "+registryMirrorPrefix):
		d.container, d.stopped, d.health, d.ip = true, false, "starting", "172.17.0.9"
		for _, arg := range a {
			if v, ok := strings.CutPrefix(arg, registryMirrorConfig+"="); ok {
				d.config = v
			}
		}
		return mirrorContainerID + "\n", nil
	case a[0] == "run" && strings.Contains(joined, "--entrypoint /bin/bash"):
		return "1001:1001:123", nil
	case a[0] == "create" && strings.Contains(joined, "-dind "):
		return strings.Repeat("d", 64) + "\n", nil
	case a[0] == "create":
		return strings.Repeat("b", 64) + "\n", nil
	}
	return "", nil
}

func (d *mirrorDaemon) exec(command string) (string, error) {
	switch command {
	case "du -sk /var/lib/registry":
		return fmt.Sprintf("%d\t/var/lib/registry\n", d.cacheKiB), nil
	case "df -Pk /var/lib/registry":
		return d.df("/var/lib/registry"), nil
	case "/bin/sh -c kill -HUP 1":
		d.restarts++
	case "/bin/sh -c kill -USR1 1":
		d.evictions++
		d.cacheKiB = 0
	}
	return "", nil
}

func (d *mirrorDaemon) df(mount string) string {
	free, filesystem := d.freeGiB, d.filesystem
	if free == 0 {
		free = 500
	}
	if filesystem == "" {
		filesystem = "/dev/nvme0n1p2"
	}
	return fmt.Sprintf("Filesystem           1024-blocks    Used Available Capacity Mounted on\n%-20s 960200728 442316144 %d  49%% %s\n", filesystem, free<<20, mount)
}

func (d *mirrorDaemon) count(prefix string) (n int) {
	for _, c := range d.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (d *mirrorDaemon) find(prefix, contains string) string {
	i := slices.IndexFunc(d.calls, func(c string) bool { return strings.HasPrefix(c, prefix) && strings.Contains(c, contains) })
	if i < 0 {
		return ""
	}
	return d.calls[i]
}

func newMirrorProvider(t *testing.T, d *mirrorDaemon, mirror RegistryMirrorConfig, dir string) *Provider {
	t.Helper()
	p, err := newWithRunner(Config{StateDir: dir, HostID: "host", AllowedImages: []string{"img"}, AllowPrivilegedWorkers: true, RegistryMirror: mirror}, d)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func wantMirrorStatus(t *testing.T, p *Provider, want string) {
	t.Helper()
	if got, _ := p.registryMirrorStatus(); got != want {
		t.Fatalf("mirror status %q (%s), want %q", got, p.mirror.lastError, want)
	}
}

func TestRegistryMirrorConfigValidation(t *testing.T) {
	for name, tc := range map[string]struct {
		mirror     RegistryMirrorConfig
		privileged bool
		enabled    bool
		wantErr    bool
	}{
		"off by default":         {privileged: true},
		"defaults":               {mirror: RegistryMirrorConfig{Enabled: true}, privileged: true, enabled: true},
		"no DinD workers":        {mirror: RegistryMirrorConfig{Enabled: true}},
		"unpinned image":         {mirror: RegistryMirrorConfig{Enabled: true, Image: "registry:3"}, privileged: true, wantErr: true},
		"negative cache limit":   {mirror: RegistryMirrorConfig{Enabled: true, MaxBytes: -1}, privileged: true, wantErr: true},
		"off skips image checks": {mirror: RegistryMirrorConfig{Image: "registry:3"}, privileged: true},
	} {
		t.Run(name, func(t *testing.T) {
			p, err := newWithRunner(Config{StateDir: t.TempDir(), AllowPrivilegedWorkers: tc.privileged, RegistryMirror: tc.mirror}, &mirrorDaemon{})
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v, want error=%t", err, tc.wantErr)
			}
			if err != nil {
				return
			}
			got := p.cfg.RegistryMirror
			if got.Enabled != tc.enabled || (tc.enabled && (got.Image != images.DefaultRegistryMirrorImage || got.MaxBytes != DefaultRegistryMirrorMaxBytes)) {
				t.Fatalf("mirror config %+v", got)
			}
		})
	}
}

func TestRegistryMirrorLifecycleIsIdempotent(t *testing.T) {
	d := &mirrorDaemon{}
	dir := t.TempDir()
	p := newMirrorProvider(t, d, RegistryMirrorConfig{Enabled: true}, dir)

	p.reconcileRegistryMirror(t.Context())
	wantMirrorStatus(t, p, registryMirrorStarting)
	run := d.find("run -d --name "+registryMirrorPrefix, "")
	for _, want := range []string{
		"--label io.runnerhub.role=registry-mirror", "--label " + registryMirrorLabel + "=" + p.probeSuffix(),
		"--read-only", "--cap-drop ALL", "--network bridge", "--pids-limit 256", "--cpus 1", "--log-opt max-size=10m", "--log-opt max-file=2", "type=volume,src=" + p.registryMirrorName(), images.DefaultRegistryMirrorImage,
	} {
		if !strings.Contains(run, want) {
			t.Errorf("mirror container is missing %q: %s", want, run)
		}
	}
	for _, unwanted := range []string{" -p ", "--publish", "--privileged", "docker.sock", "--network host"} {
		if strings.Contains(run, unwanted) {
			t.Errorf("mirror container has %q: %s", unwanted, run)
		}
	}

	d.health, d.cacheKiB = "healthy", 2048
	// A restarted agent must adopt the running mirror, not replace it.
	for _, agent := range []*Provider{p, p, newMirrorProvider(t, d, RegistryMirrorConfig{Enabled: true}, dir)} {
		agent.reconcileRegistryMirror(t.Context())
		wantMirrorStatus(t, agent, registryMirrorHealthy)
		if _, size := agent.registryMirrorStatus(); size == nil || *size != 2<<20 {
			t.Fatalf("cache size %v", size)
		}
	}
	if runs, volumes, removals := d.count("run -d"), d.count("volume create"), d.count("rm "); runs != 1 || volumes != 1 || removals != 0 {
		t.Fatalf("runs=%d volume creates=%d removals=%d: %v", runs, volumes, removals, d.calls)
	}
}

func healthyMirror(t *testing.T, mirror RegistryMirrorConfig) (*mirrorDaemon, *Provider) {
	t.Helper()
	d := &mirrorDaemon{}
	mirror.Enabled = true
	p := newMirrorProvider(t, d, mirror, t.TempDir())
	p.reconcileRegistryMirror(t.Context())
	d.health = "healthy"
	p.reconcileRegistryMirror(t.Context())
	wantMirrorStatus(t, p, registryMirrorHealthy)
	d.calls = nil
	return d, p
}

func TestRegistryMirrorRestartsInPlaceBeforeReplacing(t *testing.T) {
	t.Run("unhealthy", func(t *testing.T) {
		d, p := healthyMirror(t, RegistryMirrorConfig{})
		d.health = "unhealthy"
		// One step on every second failing pass, then a long pause.
		for pass, want := range []struct{ restarts, evictions, removals int }{
			{0, 0, 0}, {1, 0, 0}, {1, 0, 0}, {1, 1, 0}, {1, 1, 0}, {1, 1, 1},
		} {
			p.reconcileRegistryMirror(t.Context())
			wantMirrorStatus(t, p, registryMirrorUnavailable)
			if got := d.count("rm -f"); d.restarts != want.restarts || d.evictions != want.evictions || got != want.removals {
				t.Fatalf("pass %d: %d restarts, %d evictions, %d removals, want %+v", pass, d.restarts, d.evictions, got, want)
			}
		}
		p.reconcileRegistryMirror(t.Context())
		wantMirrorStatus(t, p, registryMirrorStarting)
		if d.count("run -d") != 1 || d.count("volume rm") != 0 {
			t.Fatalf("mirror was not replaced with its volume kept: %v", d.calls)
		}
		d.health = "unhealthy"
		for range 20 {
			p.reconcileRegistryMirror(t.Context())
			wantMirrorStatus(t, p, registryMirrorUnavailable)
		}
		if d.restarts != 1 || d.evictions != 1 || d.count("rm -f") != 1 {
			t.Fatalf("no pause after a full round: %v", d.calls)
		}
		p.mirror.repairNext = time.Now().Add(-time.Second)
		p.reconcileRegistryMirror(t.Context())
		if d.restarts != 2 {
			t.Fatal("repairs did not resume after the pause")
		}
	})
	t.Run("recovery resets the escalation", func(t *testing.T) {
		d, p := healthyMirror(t, RegistryMirrorConfig{})
		for want := 1; want <= 3; want++ {
			d.health = "unhealthy"
			p.reconcileRegistryMirror(t.Context())
			p.reconcileRegistryMirror(t.Context())
			d.health = "healthy"
			p.reconcileRegistryMirror(t.Context())
			wantMirrorStatus(t, p, registryMirrorHealthy)
			if d.restarts != want || d.evictions != 0 {
				t.Fatalf("round %d: %d restarts, %d evictions", want, d.restarts, d.evictions)
			}
		}
	})
	t.Run("one failed check", func(t *testing.T) {
		d, p := healthyMirror(t, RegistryMirrorConfig{})
		for range 3 {
			d.health = "unhealthy"
			p.reconcileRegistryMirror(t.Context())
			d.health = "healthy"
			p.reconcileRegistryMirror(t.Context())
			wantMirrorStatus(t, p, registryMirrorHealthy)
		}
		if d.restarts != 0 {
			t.Fatal("restarted although the mirror recovered by itself")
		}
	})
	t.Run("stopped", func(t *testing.T) {
		d, p := healthyMirror(t, RegistryMirrorConfig{})
		d.stopped = true
		p.reconcileRegistryMirror(t.Context())
		wantMirrorStatus(t, p, registryMirrorStarting)
		if d.count("start ") != 1 || d.count("rm ")+d.count("run -d") != 0 {
			t.Fatalf("stopped mirror was not started in place: %v", d.calls)
		}
		d.stopped = true // stopped again right away
		p.reconcileRegistryMirror(t.Context())
		if d.count("rm -f") != 1 || d.count("run -d") != 1 || d.count("volume rm") != 0 {
			t.Fatalf("a mirror that keeps stopping was not replaced: %v", d.calls)
		}
	})
	for name, damage := range map[string]func(*mirrorDaemon){
		"cannot start":   func(d *mirrorDaemon) { d.stopped, d.cannotStart = true, true },
		"config changed": func(d *mirrorDaemon) { d.config = "old" },
	} {
		t.Run(name, func(t *testing.T) {
			d, p := healthyMirror(t, RegistryMirrorConfig{})
			damage(d)
			p.reconcileRegistryMirror(t.Context())
			wantMirrorStatus(t, p, registryMirrorStarting)
			if d.count("run -d") != 1 || d.count("rm -f") != 1 || d.count("volume create")+d.count("volume rm") != 0 {
				t.Fatalf("mirror was not replaced with its cache kept: %v", d.calls)
			}
		})
	}
}

func TestRegistryMirrorStaysOffWithoutDiskSpace(t *testing.T) {
	d := &mirrorDaemon{freeGiB: 14}
	p := newMirrorProvider(t, d, RegistryMirrorConfig{Enabled: true}, t.TempDir())
	d.volume, d.volumeRole, d.volLbl = true, registryMirrorRole, p.probeSuffix()
	d.volumeInUse = true
	p.reconcileRegistryMirror(t.Context())
	wantMirrorStatus(t, p, registryMirrorLowDisk)
	if !strings.Contains(p.mirror.lastError, "volume is in use") {
		t.Fatalf("failed volume removal is not reported: %q", p.mirror.lastError)
	}
	d.volumeInUse, p.mirror.spaceRetry = false, time.Time{}
	p.reconcileRegistryMirror(t.Context())
	wantMirrorStatus(t, p, registryMirrorLowDisk)
	if d.volume || d.count("run -d")+d.count("volume create") != 0 {
		t.Fatalf("mirror started, or an old cache was kept, on a full disk: %v", d.calls)
	}
	a := &core.HostResourceAudit{CollectedAt: time.Now()}
	p.auditRegistryMirror(a)
	if a.RegistryMirror == nil || a.RegistryMirror.Status != registryMirrorLowDisk || !a.Valid(time.Now()) {
		t.Fatalf("audit does not say why the mirror is off: %+v", a.RegistryMirror)
	}
	d.calls = nil
	for range 5 {
		p.reconcileRegistryMirror(t.Context())
		wantMirrorStatus(t, p, registryMirrorLowDisk)
	}
	if len(d.calls) != d.count("inspect --type container") {
		t.Fatalf("low disk still changes Docker every pass: %v", d.calls)
	}
	d.freeGiB, p.mirror.spaceRetry = 15, time.Time{}
	p.reconcileRegistryMirror(t.Context())
	wantMirrorStatus(t, p, registryMirrorStarting)
	if d.count("run -d") != 1 {
		t.Fatalf("mirror did not start once space was free: %v", d.calls)
	}
}

func TestRegistryMirrorStartSpaceAppliesToEveryPath(t *testing.T) {
	t.Run("adopted after an agent restart", func(t *testing.T) {
		d, p := healthyMirror(t, RegistryMirrorConfig{})
		d.freeGiB = 14
		p.reconcileRegistryMirror(t.Context())
		wantMirrorStatus(t, p, registryMirrorHealthy)
		restarted := newMirrorProvider(t, d, RegistryMirrorConfig{Enabled: true}, p.cfg.StateDir)
		restarted.reconcileRegistryMirror(t.Context())
		wantMirrorStatus(t, restarted, registryMirrorLowDisk)
		if d.evictions != 0 || d.count("rm ") != 0 {
			t.Fatalf("a running mirror above the floor must be left running: %v", d.calls)
		}
		d.freeGiB = 15
		restarted.reconcileRegistryMirror(t.Context())
		wantMirrorStatus(t, restarted, registryMirrorHealthy)
	})
	t.Run("stopped", func(t *testing.T) {
		d, p := healthyMirror(t, RegistryMirrorConfig{})
		d.stopped, d.freeGiB = true, 14
		p.reconcileRegistryMirror(t.Context())
		wantMirrorStatus(t, p, registryMirrorLowDisk)
		if d.count("start ") != 0 || d.container || d.volume {
			t.Fatalf("a stopped mirror was started or kept its cache on a full disk: %v", d.calls)
		}
	})
}

func TestRegistryMirrorFailsSafeWhenItCannotMeasure(t *testing.T) {
	const du = "exec cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc du"
	const df = "exec cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc df"
	t.Run("size limit works without free space", func(t *testing.T) {
		d, p := healthyMirror(t, RegistryMirrorConfig{MaxBytes: 1 << 30})
		d.fail, d.cacheKiB = df, 2<<20
		p.reconcileRegistryMirror(t.Context())
		wantMirrorStatus(t, p, registryMirrorUnavailable)
		if d.evictions != 1 || !strings.Contains(p.mirror.lastError, "measure free space") {
			t.Fatalf("evictions=%d error=%q", d.evictions, p.mirror.lastError)
		}
	})
	t.Run("free space floor works without size", func(t *testing.T) {
		d, p := healthyMirror(t, RegistryMirrorConfig{})
		d.fail, d.freeGiB = du, 9
		p.reconcileRegistryMirror(t.Context())
		wantMirrorStatus(t, p, registryMirrorUnavailable)
		if d.evictions != 1 {
			t.Fatalf("evictions=%d", d.evictions)
		}
	})
	t.Run("neither", func(t *testing.T) {
		d, p := healthyMirror(t, RegistryMirrorConfig{})
		d.fail = "exec "
		for range 6 {
			p.reconcileRegistryMirror(t.Context())
			wantMirrorStatus(t, p, registryMirrorUnavailable)
		}
		if d.container {
			t.Fatal("a mirror that cannot be measured or signaled keeps growing")
		}
	})
	t.Run("before starting", func(t *testing.T) {
		d := &mirrorDaemon{fail: "run --rm"}
		p := newMirrorProvider(t, d, RegistryMirrorConfig{Enabled: true}, t.TempDir())
		p.reconcileRegistryMirror(t.Context())
		wantMirrorStatus(t, p, registryMirrorUnavailable)
		if d.count("run -d")+d.count("volume create") != 0 {
			t.Fatalf("started without knowing the free space: %v", d.calls)
		}
	})
}

func TestRegistryMirrorReadsFreeSpaceOfOddFilesystemNames(t *testing.T) {
	d, p := healthyMirror(t, RegistryMirrorConfig{})
	d.filesystem, d.freeGiB = "tank/my docker data", 9
	p.reconcileRegistryMirror(t.Context())
	wantMirrorStatus(t, p, registryMirrorLowDisk)
}

func TestRegistryMirrorEvictsWhenDiskRunsLow(t *testing.T) {
	d, p := healthyMirror(t, RegistryMirrorConfig{})
	d.cacheKiB = 8 << 20 // 8 GiB, well under the 20 GiB limit
	step := func(free int64, status string, evictions int) {
		t.Helper()
		d.freeGiB = free
		p.reconcileRegistryMirror(t.Context())
		wantMirrorStatus(t, p, status)
		if d.evictions != evictions {
			t.Fatalf("at %d GiB free: %d evictions, want %d", free, d.evictions, evictions)
		}
	}
	step(10, registryMirrorHealthy, 0)
	step(9, registryMirrorLowDisk, 1)
	step(9, registryMirrorLowDisk, 1) // An empty cache cannot free any more.
	step(12, registryMirrorLowDisk, 1)
	step(15, registryMirrorHealthy, 1)
	step(12, registryMirrorHealthy, 1)
	if d.count("rm ")+d.count("run -d") != 0 {
		t.Fatalf("eviction must keep the container and its address: %v", d.calls)
	}
}

// appendForeignCA does what a privileged job could do to a file it can write.
func appendForeignCA(t *testing.T, dir string) {
	t.Helper()
	foreign, _, _, err := newRegistryMirrorCertificate(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "ca.crt")
	ca, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(ca, foreign...), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRegistryMirrorRejectsTamperedCA(t *testing.T) {
	foreign, _, _, err := newRegistryMirrorCertificate(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for name, tamper := range map[string]func(ca []byte) []byte{
		"appended":  func(ca []byte) []byte { return append(bytes.Clone(ca), foreign...) },
		"prepended": func(ca []byte) []byte { return append(bytes.Clone(foreign), ca...) },
		"replaced":  func([]byte) []byte { return foreign },
		"trailing":  func(ca []byte) []byte { return append(bytes.Clone(ca), '#') },
		"emptied":   func([]byte) []byte { return nil },
	} {
		t.Run(name, func(t *testing.T) {
			dir, now := t.TempDir(), time.Now()
			ca, err := ensureRegistryMirrorFiles(dir, now)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "ca.crt"), tamper(ca), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := loadRegistryMirrorCA(dir, now); err == nil {
				t.Fatal("tampered CA was accepted")
			}
			renewed, err := ensureRegistryMirrorFiles(dir, now)
			if err != nil || bytes.Equal(renewed, ca) || bytes.Contains(renewed, foreign) {
				t.Fatalf("tampered CA was not regenerated: %v", err)
			}
			if stored, err := loadRegistryMirrorCA(dir, now); err != nil || !bytes.Equal(stored, renewed) {
				t.Fatalf("regenerated CA is not usable: %v", err)
			}
		})
	}
}

func TestRegistryMirrorCAOnlyCoversTheMirrorName(t *testing.T) {
	caPEM, _, _, err := newRegistryMirrorCertificate(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(caPEM)
	ca, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	// The real CA key is gone, so reissue its constraints under a known key.
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sign := func(template, parent *x509.Certificate) *x509.Certificate {
		t.Helper()
		der, err := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return cert
	}
	ca.SubjectKeyId, ca.AuthorityKeyId, ca.PublicKey = nil, nil, &key.PublicKey
	root := sign(ca, ca)
	roots := x509.NewCertPool()
	roots.AddCert(root)
	for host, want := range map[string]bool{
		registryMirrorHost: true, "x." + registryMirrorHost: false, "registry-1.docker.io": false, "172.17.0.9": false, "fd00::9": false,
	} {
		leaf := &x509.Certificate{SerialNumber: big.NewInt(2), NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
		if ip := net.ParseIP(host); ip != nil {
			leaf.IPAddresses = []net.IP{ip}
		} else {
			leaf.DNSNames = []string{host}
		}
		if _, err := sign(leaf, root).Verify(x509.VerifyOptions{DNSName: host, Roots: roots}); (err == nil) != want {
			t.Errorf("certificate for %s: err=%v, want valid=%t", host, err, want)
		}
	}
}

func TestRegistryMirrorEvictsInPlaceAboveLimit(t *testing.T) {
	d := &mirrorDaemon{}
	p := newMirrorProvider(t, d, RegistryMirrorConfig{Enabled: true, MaxBytes: 1 << 30}, t.TempDir())
	p.reconcileRegistryMirror(t.Context())
	d.health, d.cacheKiB = "healthy", 1<<20 // exactly the limit
	p.reconcileRegistryMirror(t.Context())
	if d.evictions != 0 {
		t.Fatal("evicted at the limit")
	}
	d.cacheKiB++
	p.reconcileRegistryMirror(t.Context())
	if d.evictions != 1 || d.count("rm -f") != 0 || d.count("run -d") != 1 {
		t.Fatalf("eviction must keep the container and its address: %v", d.calls)
	}
}

func TestRegistryMirrorLeavesForeignResourcesAlone(t *testing.T) {
	for name, d := range map[string]*mirrorDaemon{
		"container":             {container: true, foreign: true, health: "healthy", ip: "172.17.0.9"},
		"volume":                {volume: true},
		"volume with one label": {volume: true, volLbl: (&Provider{cfg: Config{HostID: "host"}}).probeSuffix()},
	} {
		for _, enabled := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s enabled=%t", name, enabled), func(t *testing.T) {
				d.calls = nil
				p := newMirrorProvider(t, d, RegistryMirrorConfig{Enabled: enabled}, t.TempDir())
				p.reconcileRegistryMirror(t.Context())
				if enabled {
					wantMirrorStatus(t, p, registryMirrorUnavailable)
				}
				if d.count("rm ")+d.count("volume rm")+d.count("run -d") != 0 {
					t.Fatalf("touched a foreign resource: %v", d.calls)
				}
			})
		}
	}
}

func TestRegistryMirrorTurnedOffIsRemovedOnce(t *testing.T) {
	d := &mirrorDaemon{}
	dir := t.TempDir()
	newMirrorProvider(t, d, RegistryMirrorConfig{Enabled: true}, dir).reconcileRegistryMirror(t.Context())

	off := newMirrorProvider(t, d, RegistryMirrorConfig{}, dir)
	d.volumeInUse = true
	off.reconcileRegistryMirror(t.Context())
	if _, err := os.Stat(off.registryMirrorDir()); err != nil {
		t.Fatalf("a failed removal must stay retryable: %v", err)
	}
	d.volumeInUse = false
	off.reconcileRegistryMirror(t.Context())
	if d.container || d.volume {
		t.Fatalf("mirror resources left behind: %+v", d)
	}
	if _, err := os.Stat(off.registryMirrorDir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("mirror state left behind: %v", err)
	}
	d.calls = nil
	off.maintainRegistryMirror(t.Context())
	if off.mirror.busy || len(d.calls) != 0 {
		t.Fatalf("a host without the opt-in ran mirror commands: %v", d.calls)
	}
}

func TestDinDWorkerUsesHealthyMirrorAndFallsBack(t *testing.T) {
	const public = "--registry-mirror=https://mirror.gcr.io"
	const local = "--registry-mirror=https://" + registryMirrorHost + ":5000"
	for name, tc := range map[string]struct {
		off       bool
		tamper    bool
		lowDisk   bool
		change    func(*mirrorDaemon)
		wantLocal bool
	}{
		"healthy":                         {change: func(*mirrorDaemon) {}, wantLocal: true},
		"off":                             {off: true, change: func(*mirrorDaemon) {}},
		"unhealthy since last check":      {change: func(d *mirrorDaemon) { d.health = "unhealthy" }},
		"still starting":                  {change: func(d *mirrorDaemon) { d.health = "starting" }},
		"stopped":                         {change: func(d *mirrorDaemon) { d.stopped = true }},
		"gone":                            {change: func(d *mirrorDaemon) { d.container = false }},
		"shared CA was tampered with":     {tamper: true, change: func(*mirrorDaemon) {}},
		"disk was low at last check":      {lowDisk: true, change: func(*mirrorDaemon) {}},
		"no address":                      {change: func(d *mirrorDaemon) { d.ip = "invalid IP" }},
		"replaced by a foreign container": {change: func(d *mirrorDaemon) { d.foreign = true }},
		"Docker cannot answer": {change: func(d *mirrorDaemon) {
			d.fail = "inspect --type container --format {{.Id}}|{{index .Config.Labels \"io.runnerhub.role\"}}|{{index .Config.Labels \"io.runnerhub.registry-mirror\"}}"
		}},
	} {
		t.Run(name, func(t *testing.T) {
			d := &mirrorDaemon{}
			p := newMirrorProvider(t, d, RegistryMirrorConfig{Enabled: !tc.off}, t.TempDir())
			if !tc.off {
				p.reconcileRegistryMirror(t.Context())
				d.health = "healthy"
				p.reconcileRegistryMirror(t.Context())
				wantMirrorStatus(t, p, registryMirrorHealthy)
			}
			tc.change(d)
			if tc.lowDisk {
				d.freeGiB = 9
				p.reconcileRegistryMirror(t.Context())
				wantMirrorStatus(t, p, registryMirrorLowDisk)
			}
			if tc.tamper {
				appendForeignCA(t, p.registryMirrorDir())
			}
			if _, err := p.Create(t.Context(), provider.WorkerSpec{WorkerID: "w1", PoolID: "p1", RunnerName: "r1", JITConfig: "jit", Image: "img", Isolation: core.IsolationContainerDinD}); err != nil {
				t.Fatalf("mirror state must never fail a worker: %v", err)
			}
			runner, sidecar := d.find("create", "--name runnerhub-w1 "), d.find("create", "--name runnerhub-w1-dind ")
			if !strings.HasSuffix(sidecar, public) {
				t.Fatalf("public mirror is not the last fallback: %s", sidecar)
			}
			if tc.wantLocal {
				if !strings.Contains(runner, "--add-host "+registryMirrorHost+":172.17.0.9") ||
					!strings.HasSuffix(sidecar, local+" "+public) ||
					!strings.Contains(sidecar, "src="+filepath.Join(p.workerStateDir("w1"), registryMirrorWorkerCA)+",dst="+registryMirrorCADir+"/ca.crt,readonly") {
					t.Fatalf("worker does not use the mirror first:\n%s\n%s", runner, sidecar)
				}
				if strings.Contains(runner+sidecar, p.registryMirrorDir()) {
					t.Fatalf("a privileged sidecar can write to shared mirror files:\n%s", sidecar)
				}
				if err := p.Delete(t.Context(), provider.WorkerHandle{ProviderID: workerCleanupPrefix + "w1"}); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(filepath.Join(p.workerStateDir("w1"), registryMirrorWorkerCA)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("CA copy outlived its worker: %v", err)
				}
			} else if strings.Contains(runner+sidecar, registryMirrorHost) || strings.Contains(sidecar, "SSL_CERT_DIR") {
				t.Fatalf("worker is not in its previous configuration:\n%s\n%s", runner, sidecar)
			}
		})
	}
}

func TestTrustedWorkerIgnoresMirror(t *testing.T) {
	d := &mirrorDaemon{}
	p := newMirrorProvider(t, d, RegistryMirrorConfig{Enabled: true}, t.TempDir())
	p.reconcileRegistryMirror(t.Context())
	d.health = "healthy"
	p.reconcileRegistryMirror(t.Context())
	d.calls = nil
	_, _ = p.Create(t.Context(), provider.WorkerSpec{WorkerID: "w1", PoolID: "p1", RunnerName: "r1", JITConfig: "jit", Image: "img", Isolation: core.IsolationContainerTrusted})
	if strings.Contains(strings.Join(d.calls, "\n"), registryMirrorHost) {
		t.Fatalf("container-trusted worker was pointed at the mirror: %v", d.calls)
	}
}

func TestRegistryMirrorNotStartedWhenBridgeBlocksContainers(t *testing.T) {
	d := &mirrorDaemon{icc: "false"}
	p := newMirrorProvider(t, d, RegistryMirrorConfig{Enabled: true}, t.TempDir())
	p.reconcileRegistryMirror(t.Context())
	wantMirrorStatus(t, p, registryMirrorUnavailable)
	if d.count("run -d") != 0 {
		t.Fatal("started a mirror no worker can reach")
	}
}

func TestRegistryMirrorCertificate(t *testing.T) {
	dir, now := filepath.Join(t.TempDir(), "mirror"), time.Now()
	ca, err := ensureRegistryMirrorFiles(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := ensureRegistryMirrorFiles(dir, now); err != nil || !bytes.Equal(ca, again) {
		t.Fatalf("certificate is not reused: %v", err)
	}
	if later, err := ensureRegistryMirrorFiles(dir, now.Add(registryMirrorCertLifetime-time.Hour)); err != nil || bytes.Equal(ca, later) {
		t.Fatalf("expiring certificate is not renewed: %v", err)
	}
	block, _ := pem.Decode(ca)
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if !cert.PermittedDNSDomainsCritical || !slices.Equal(cert.PermittedDNSDomains, []string{registryMirrorHost}) {
		t.Fatalf("CA is not limited to the mirror: %v", cert.PermittedDNSDomains)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), "ca") && strings.Contains(e.Name(), "key") {
			t.Fatalf("CA key was stored: %s", e.Name())
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "tls.key"), []byte("torn write"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureRegistryMirrorFiles(dir, now); err != nil {
		t.Fatalf("damaged key is not replaced: %v", err)
	}
	if _, err := loadRegistryMirrorCA(dir, now); err != nil {
		t.Fatal(err)
	}
}

func TestResourceAuditReportsRegistryMirror(t *testing.T) {
	rows := `[{"Id":"1","Names":["/runnerhub-registry-mirror-x"],"State":"running","Labels":{"io.runnerhub.role":"registry-mirror","io.runnerhub.registry-mirror":"OWNER"}},
		{"Id":"2","Names":["/other-agent"],"State":"exited","Labels":{"io.runnerhub.role":"registry-mirror","io.runnerhub.registry-mirror":"other"}}]`
	volumes := `[]`
	collect := func(p *Provider, rows string) *core.HostResourceAudit {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/volumes":
				fmt.Fprint(w, `{"Volumes":`+strings.ReplaceAll(volumes, "OWNER", p.probeSuffix())+`}`)
			case "/containers/json":
				fmt.Fprint(w, strings.ReplaceAll(rows, "OWNER", p.probeSuffix()))
			case "/networks":
				fmt.Fprint(w, `[]`)
			default:
				fmt.Fprint(w, `{"BuildCache":[]}`)
			}
		}))
		defer server.Close()
		a := (auditDocker{client: server.Client(), endpoint: server.URL, mirror: p.probeSuffix()}).collect(t.Context())
		p.auditRegistryMirror(a)
		if !a.Valid(time.Now()) {
			t.Fatalf("invalid audit %+v", a)
		}
		return a
	}
	verdict := func(a *core.HostResourceAudit) string {
		v, _ := core.Host{Provider: "docker", State: core.HostOnline, LastSeenAt: time.Now(), ResourceAudit: a}.ResourceAuditVerdict(time.Now())
		return v
	}
	on := newMirrorProvider(t, &mirrorDaemon{}, RegistryMirrorConfig{Enabled: true, MaxBytes: 5 << 30}, t.TempDir())
	size := int64(4096)
	on.mirror.status, on.mirror.cacheBytes = registryMirrorHealthy, &size
	a := collect(on, rows)
	if m := a.RegistryMirror; m == nil || !m.Enabled || m.State != "running" || m.LimitBytes != 5<<30 || m.CacheBytes == nil || *m.CacheBytes != 4096 {
		t.Fatalf("mirror audit %+v", m)
	}
	if a.StoppedContainers.Count != 0 || verdict(a) != core.ResourceAuditClean {
		t.Fatalf("a wanted mirror is not a leak: %+v", a)
	}
	if a := collect(on, `[]`); a.RegistryMirror == nil || a.RegistryMirror.State != "missing" {
		t.Fatalf("missing mirror %+v", a.RegistryMirror)
	}
	off := newMirrorProvider(t, &mirrorDaemon{}, RegistryMirrorConfig{}, t.TempDir())
	if a := collect(off, rows); a.RegistryMirror == nil || a.RegistryMirror.Enabled || verdict(a) != core.ResourceAuditLeaks {
		t.Fatalf("leftover mirror %+v", a.RegistryMirror)
	}
	if a := collect(off, `[]`); a.RegistryMirror != nil {
		t.Fatalf("audit changed for a host without the opt-in: %+v", a.RegistryMirror)
	}
	volumes = `[{"Name":"m","Labels":{"io.runnerhub.role":"registry-mirror","io.runnerhub.registry-mirror":"OWNER"}}]`
	if a := collect(off, `[]`); a.RegistryMirror == nil || !a.RegistryMirror.LeftoverVolume || verdict(a) != core.ResourceAuditLeaks {
		t.Fatalf("leftover volume %+v", a.RegistryMirror)
	}
	volumes = strings.ReplaceAll(volumes, "OWNER", "other")
	if a := collect(off, `[]`); a.RegistryMirror != nil {
		t.Fatalf("another agent's volume was reported: %+v", a.RegistryMirror)
	}
}

// Its firewall would drop everything a restricted worker sends to the mirror.
func TestRestrictedWorkerIgnoresMirror(t *testing.T) {
	_, p := healthyMirror(t, RegistryMirrorConfig{})
	dir := t.TempDir()
	spec := provider.WorkerSpec{WorkerID: "w1", Isolation: core.IsolationContainerDinD}
	for _, policy := range []string{core.EgressInternetOnly, "some-future-profile"} {
		spec.EgressPolicy = policy
		if m := p.registryMirrorForWorker(t.Context(), spec, dir); len(m.runner)+len(m.sidecar)+len(m.daemon) != 0 {
			t.Fatalf("%s: worker was pointed at the mirror: %+v", policy, m)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, registryMirrorWorkerCA)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worker was given the mirror's CA: %v", err)
	}
	spec.EgressPolicy = ""
	if m := p.registryMirrorForWorker(t.Context(), spec, dir); len(m.daemon) == 0 {
		t.Fatal("an open worker lost the mirror")
	}
	p.cfg.IsolateWorkers = true
	if m := p.registryMirrorForWorker(t.Context(), spec, dir); len(m.daemon) != 0 {
		t.Fatal("a worker on its own bridge was pointed at the mirror")
	}
}
