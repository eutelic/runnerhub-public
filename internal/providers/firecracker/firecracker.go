package firecracker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/hostinfo"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/providers/process/pidfile"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
)

type Config struct {
	Binary        string
	KernelImage   string
	RootFS        string
	StateDir      string
	HostID        string
	GuestBootArgs string
	MkfsBinary    string
	IPBinary      string
	Bridge        string
}
type vmRun struct {
	proc       *os.Process
	done       chan struct{}
	exitCode   int
	persistErr error
}
type Provider struct {
	cfg        Config
	mutating   sync.Map // guard concurrent create/stop/delete of the same VM
	activeRuns sync.Map // key: worker provider ID; value: *vmRun
}

func New(c Config) (*Provider, error) {
	if c.Binary == "" {
		c.Binary = "firecracker"
	}
	if c.StateDir == "" {
		c.StateDir = "/var/lib/runnerhub/firecracker"
	}
	if c.MkfsBinary == "" {
		c.MkfsBinary = "mkfs.ext4"
	}
	if c.IPBinary == "" {
		c.IPBinary = "ip"
	}
	if c.KernelImage == "" || c.RootFS == "" {
		return nil, errors.New("firecracker kernel and rootfs are required")
	}
	if strings.TrimSpace(c.Bridge) == "" {
		return nil, errors.New("firecracker bridge is required for GitHub network access")
	}
	return &Provider{cfg: c}, nil
}
func (p *Provider) Capabilities(ctx context.Context) (provider.Capabilities, error) {
	if runtime.GOOS != "linux" {
		return provider.Capabilities{}, errors.New("firecracker requires linux")
	}
	if _, err := os.Stat("/dev/kvm"); err != nil {
		return provider.Capabilities{}, errors.New("/dev/kvm unavailable")
	}
	if err := exec.CommandContext(ctx, p.cfg.Binary, "--version").Run(); err != nil {
		return provider.Capabilities{}, err
	}
	if err := exec.CommandContext(ctx, p.cfg.IPBinary, "link", "show", "dev", p.cfg.Bridge).Run(); err != nil {
		return provider.Capabilities{}, fmt.Errorf("firecracker bridge %q unavailable: %w", p.cfg.Bridge, err)
	}
	return provider.Capabilities{Provider: "firecracker", OS: "linux", Architecture: runtime.GOARCH, Capacity: hostinfo.Capacity(p.cfg.StateDir), IsolationModes: []core.IsolationMode{core.IsolationMicroVM}, Features: map[string]bool{"kvm": true, "ephemeralRootFS": true, "dockerInsideVM": true, "perWorkerTap": true}, Labels: map[string]string{"isolation.microvm": "true"}}, nil
}
func (p *Provider) Validate(_ context.Context, s provider.WorkerSpec) error {
	if err := s.RequireTrusted(); err != nil {
		return err
	}
	if strings.TrimSpace(s.WorkerID) == "" || strings.TrimSpace(s.RunnerName) == "" {
		return errors.New("worker id and runner name are required")
	}
	if s.Isolation != core.IsolationMicroVM {
		return errors.New("firecracker provider requires microvm isolation")
	}
	if s.JITConfig == "" {
		return errors.New("jit config required")
	}
	if s.Resources.GPUs > 0 {
		return errors.New("gpu passthrough is not enabled for firecracker provider")
	}
	return nil
}

// CountLocalWorkers counts the workers whose state is still on this machine,
// including ones that have ended but are not deleted yet.
func (p *Provider) CountLocalWorkers(context.Context) (int, error) {
	entries, err := os.ReadDir(p.cfg.StateDir)
	if err != nil && !os.IsNotExist(err) {
		return 0, err
	}
	n := 0
	for _, entry := range entries {
		if entry.IsDir() {
			n++
		}
	}
	return n, nil
}

func (p *Provider) Create(ctx context.Context, s provider.WorkerSpec) (provider.WorkerHandle, error) {
	if err := p.Validate(ctx, s); err != nil {
		return provider.WorkerHandle{}, err
	}
	key := safe(s.WorkerID)
	if key == "" {
		return provider.WorkerHandle{}, errors.New("invalid worker id")
	}
	h := provider.WorkerHandle{ProviderID: key, HostID: p.cfg.HostID}
	if err := p.beginMutation(key); err != nil {
		return h, err
	}
	defer p.mutating.Delete(key)
	st, err := p.Inspect(ctx, h)
	if err != nil {
		return h, err
	}
	if st.State != core.WorkerDeleted && st.State != core.WorkerCompleted && st.State != core.WorkerFailed {
		return h, nil
	}
	dir := filepath.Join(p.cfg.StateDir, key)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return provider.WorkerHandle{}, err
	}
	cleanup := func() { p.teardownTap(context.Background(), key); _ = os.RemoveAll(dir) }
	root := filepath.Join(dir, "rootfs.ext4")
	if err := copyFile(p.cfg.RootFS, root); err != nil {
		cleanup()
		return provider.WorkerHandle{}, err
	}
	seed, err := p.buildSeed(ctx, dir, s.JITConfig)
	if err != nil {
		cleanup()
		return provider.WorkerHandle{}, err
	}
	tap, err := p.setupTap(ctx, key)
	if err != nil {
		cleanup()
		return provider.WorkerHandle{}, err
	}
	mem := s.Resources.MemoryBytes / (1024 * 1024)
	if mem < 512 {
		mem = 512
	}
	vcpus := s.Resources.CPUMillis / 1000
	if vcpus < 1 {
		vcpus = 1
	}
	cfg := map[string]any{"boot-source": map[string]any{"kernel_image_path": p.cfg.KernelImage, "boot_args": defaultString(p.cfg.GuestBootArgs, "console=ttyS0 reboot=k panic=1 pci=off")}, "drives": []map[string]any{{"drive_id": "rootfs", "path_on_host": root, "is_root_device": true, "is_read_only": false}, {"drive_id": "runnerhub-seed", "path_on_host": seed, "is_root_device": false, "is_read_only": true}}, "network-interfaces": []map[string]any{{"iface_id": "eth0", "guest_mac": guestMAC(key), "host_dev_name": tap}}, "machine-config": map[string]any{"vcpu_count": vcpus, "mem_size_mib": mem}}
	b, _ := json.Marshal(cfg)
	cfgPath := filepath.Join(dir, "vm.json")
	if err := os.WriteFile(cfgPath, b, 0600); err != nil {
		cleanup()
		return provider.WorkerHandle{}, err
	}
	exitPath := filepath.Join(dir, "exit-code")
	if err := os.Remove(exitPath); err != nil && !os.IsNotExist(err) {
		cleanup()
		return provider.WorkerHandle{}, err
	}
	cmd := exec.Command(p.cfg.Binary, "--no-api", "--config-file", cfgPath)
	logf, err := os.OpenFile(filepath.Join(dir, "console.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		cleanup()
		return provider.WorkerHandle{}, err
	}
	cmd.Stdout = logf
	cmd.Stderr = logf
	if err := cmd.Start(); err != nil {
		_ = logf.Close()
		cleanup()
		return provider.WorkerHandle{}, err
	}
	if err := pidfile.Write(dir, cmd.Process); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = logf.Close()
		cleanup()
		return provider.WorkerHandle{}, err
	}
	// Register the run before Wait can finish so Inspect never observes a
	// zombie via Signal(0) or misses the exit between Wait and persisting exit-code.
	run := &vmRun{proc: cmd.Process, done: make(chan struct{})}
	p.activeRuns.Store(key, run)
	go func() {
		defer close(run.done)
		err := cmd.Wait()
		code := 0
		if err != nil {
			code = -1
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				code = exitErr.ExitCode()
			}
		}
		run.exitCode = code
		run.persistErr = writeExitCode(dir, code)
		_ = logf.Close()
	}()
	return h, nil
}
func (p *Provider) setupTap(ctx context.Context, key string) (string, error) {
	tap := tapName(key)
	if err := exec.CommandContext(ctx, p.cfg.IPBinary, "link", "show", "dev", tap).Run(); err != nil {
		if out, err := exec.CommandContext(ctx, p.cfg.IPBinary, "tuntap", "add", "dev", tap, "mode", "tap").CombinedOutput(); err != nil {
			return "", fmt.Errorf("create tap: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	if out, err := exec.CommandContext(ctx, p.cfg.IPBinary, "link", "set", "dev", tap, "master", p.cfg.Bridge).CombinedOutput(); err != nil {
		return "", fmt.Errorf("attach tap to bridge: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.CommandContext(ctx, p.cfg.IPBinary, "link", "set", "dev", tap, "up").CombinedOutput(); err != nil {
		return "", fmt.Errorf("bring tap up: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return tap, nil
}
func (p *Provider) teardownTap(ctx context.Context, key string) {
	_ = exec.CommandContext(ctx, p.cfg.IPBinary, "link", "delete", "dev", tapName(key)).Run()
}
func (p *Provider) buildSeed(ctx context.Context, dir, jitConfig string) (string, error) {
	seedDir := filepath.Join(dir, "seed")
	if err := os.MkdirAll(seedDir, 0700); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(seedDir, "jitconfig"), []byte(jitConfig), 0600); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(seedDir, "manifest"), []byte("RUNNERHUB_SEED_V1\n"), 0600); err != nil {
		return "", err
	}
	seed := filepath.Join(dir, "seed.ext4")
	f, err := os.OpenFile(seed, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0600)
	if err != nil {
		return "", err
	}
	if err := f.Truncate(16 << 20); err != nil {
		_ = f.Close()
		return "", err
	}
	_ = f.Close()
	cmd := exec.CommandContext(ctx, p.cfg.MkfsBinary, "-q", "-F", "-d", seedDir, seed)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build firecracker seed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return seed, nil
}
func (p *Provider) Inspect(_ context.Context, h provider.WorkerHandle) (provider.WorkerState, error) {
	key := safe(h.ProviderID)
	if key == "" {
		return provider.WorkerState{}, errors.New("firecracker handle required")
	}
	dir := filepath.Join(p.cfg.StateDir, key)
	if active, ok := p.activeRuns.Load(key); ok {
		run := active.(*vmRun)
		select {
		case <-run.done:
			code := run.exitCode
			if run.persistErr != nil {
				return provider.WorkerState{State: core.WorkerFailed, ExitCode: &code, SafeDetail: "microvm exit code could not be persisted"}, nil
			}
			return exitedState(dir, code), nil
		default:
			return provider.WorkerState{State: core.WorkerReady, SafeDetail: "microvm process running"}, nil
		}
	}

	if b, err := os.ReadFile(filepath.Join(dir, "exit-code")); err == nil {
		code, parseErr := strconv.Atoi(strings.TrimSpace(string(b)))
		if parseErr != nil {
			return provider.WorkerState{}, parseErr
		}
		return exitedState(dir, code), nil
	} else if !os.IsNotExist(err) {
		return provider.WorkerState{}, err
	}
	alive, err := pidfile.Alive(dir, filepath.Join(dir, "vm.json"))
	if os.IsNotExist(err) {
		return provider.WorkerState{State: core.WorkerDeleted}, nil
	}
	if err != nil {
		return provider.WorkerState{}, err
	}
	if alive {
		return provider.WorkerState{State: core.WorkerReady, SafeDetail: "microvm process running"}, nil
	}
	return provider.WorkerState{State: core.WorkerFailed, SafeDetail: core.MicroVMUnverifiedReason}, nil
}

// exitedState classifies a confirmed exit. The guest's console shows the
// runner's output if the root filesystem's init script writes it there.
func exitedState(dir string, code int) provider.WorkerState {
	if version, refused := core.DetectDeprecatedRunner(provider.ReadRunnerOutput(filepath.Join(dir, "console.log"))); refused {
		return provider.WorkerState{State: core.WorkerFailed, ExitCode: &code, SafeDetail: core.DeprecatedRunnerDetail(version)}
	}
	if code == 0 {
		return provider.WorkerState{State: core.WorkerCompleted, ExitCode: &code, SafeDetail: "microvm process exited successfully"}
	}
	return provider.WorkerState{State: core.WorkerFailed, ExitCode: &code, SafeDetail: "microvm process exited unsuccessfully"}
}
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, cpErr := io.Copy(out, in)
	closeErr := out.Close()
	if cpErr != nil {
		return cpErr
	}
	return closeErr
}
func safe(s string) string {
	s = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' {
			return r
		}
		return '-'
	}, s)
	return strings.Trim(s, "-")
}
func tapName(key string) string {
	sum := sha256.Sum256([]byte(key))
	return fmt.Sprintf("rh%x", sum[:6])
}
func guestMAC(key string) string {
	sum := sha256.Sum256([]byte("mac:" + key))
	return fmt.Sprintf("02:%02x:%02x:%02x:%02x:%02x", sum[0], sum[1], sum[2], sum[3], sum[4])
}

// Write atomically so Inspect never parses a partially written exit code.
func writeExitCode(dir string, code int) error {
	f, err := os.CreateTemp(dir, ".runnerhub-exit-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(0600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.WriteString(strconv.Itoa(code)); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, "exit-code"))
}
func defaultString(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
