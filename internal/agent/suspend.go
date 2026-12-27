package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
)

// minSystemdVersion is the first with systemctl --check-inhibitors.
const minSystemdVersion = 248

// SystemdSuspender suspends a Linux machine through systemd-logind.
type SystemdSuspender struct {
	// ControlPlaneURL is where this agent reports to. A machine that hosts it
	// must stay awake.
	ControlPlaneURL string
	// Run executes a program and returns its standard output. Without it the
	// machine is never suspended, so a test cannot do that by accident.
	Run func(ctx context.Context, name string, args ...string) (string, error)

	// These describe the machine.
	OS         string
	Files      fs.FS
	LookupIP   func(ctx context.Context, host string) ([]net.IP, error)
	LocalAddrs func() ([]net.Addr, error)
}

// NewSystemdSuspender returns a suspender for the machine it runs on.
func NewSystemdSuspender(controlPlaneURL string) SystemdSuspender {
	return SystemdSuspender{
		ControlPlaneURL: controlPlaneURL, Run: runProgram, OS: runtime.GOOS, Files: os.DirFS("/"),
		LookupIP: func(ctx context.Context, host string) ([]net.IP, error) {
			return net.DefaultResolver.LookupIP(ctx, "ip", host)
		},
		LocalAddrs: net.InterfaceAddrs,
	}
}

func runProgram(ctx context.Context, name string, args ...string) (string, error) {
	// #nosec G204 -- the callers below pass fixed programs and arguments.
	out, err := exec.CommandContext(ctx, name, args...).Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(exit.Stderr) > 0 {
		err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exit.Stderr)))
	}
	return string(out), err
}

func (s SystemdSuspender) Ready(ctx context.Context) error {
	if s.OS != "linux" {
		return fmt.Errorf("not supported on %s", s.OS)
	}
	if s.Run == nil || s.Files == nil || s.LookupIP == nil || s.LocalAddrs == nil {
		return errors.New("suspending is not set up")
	}
	if detectContainer(s.Files) {
		return errors.New("not supported from inside a container")
	}
	if _, err := fs.Stat(s.Files, "run/systemd/system"); err != nil {
		return errors.New("not supported without systemd")
	}
	if err := s.checkSystemdVersion(ctx); err != nil {
		return err
	}
	if err := s.checkControlPlane(ctx); err != nil {
		return err
	}
	out, err := s.Run(ctx, "busctl", "call", "org.freedesktop.login1", "/org/freedesktop/login1", "org.freedesktop.login1.Manager", "CanSuspend")
	if err != nil {
		return fmt.Errorf("systemd-logind did not say whether this machine can sleep: %w", err)
	}
	if answer := strings.TrimSpace(out); answer != `s "yes"` {
		return fmt.Errorf("systemd-logind does not let this agent suspend the machine (%q)", answer)
	}
	return nil
}

func (s SystemdSuspender) checkSystemdVersion(ctx context.Context) error {
	out, err := s.Run(ctx, "systemctl", "--version")
	if err != nil {
		return fmt.Errorf("the systemd version is unknown: %w", err)
	}
	fields := strings.Fields(out) // systemd 259 (259-1)
	if len(fields) < 2 || fields[0] != "systemd" {
		return errors.New("the systemd version is unknown")
	}
	major, _, _ := strings.Cut(fields[1], ".")
	version, err := strconv.Atoi(major)
	if err != nil {
		return errors.New("the systemd version is unknown")
	}
	if version < minSystemdVersion {
		return fmt.Errorf("systemd %d is too old; %d or later is required", version, minSystemdVersion)
	}
	return nil
}

// checkControlPlane refuses if the control plane has one of this machine's own
// addresses. It cannot see through a proxy or tunnel on another machine.
func (s SystemdSuspender) checkControlPlane(ctx context.Context) error {
	u, err := url.Parse(s.ControlPlaneURL)
	if err != nil || u.Hostname() == "" {
		return errors.New("the control plane's address is unknown")
	}
	host := u.Hostname()
	if loopbackHost(host) {
		return errors.New("the control plane runs on this machine")
	}
	ips := []net.IP{net.ParseIP(host)}
	if ips[0] == nil {
		if ips, err = s.LookupIP(ctx, host); err != nil || len(ips) == 0 {
			return errors.New("the control plane's address could not be looked up")
		}
	}
	local, err := s.LocalAddrs()
	if err != nil || len(local) == 0 {
		return errors.New("this machine's addresses are unknown")
	}
	for _, ip := range ips {
		if ip.IsLoopback() || ip.IsUnspecified() {
			return errors.New("the control plane runs on this machine")
		}
		for _, addr := range local {
			if network, ok := addr.(*net.IPNet); ok && network.IP.Equal(ip) {
				return errors.New("the control plane runs on this machine")
			}
		}
	}
	return nil
}

// Suspend asks for a normal suspend. systemd refuses while a program holds a
// sleep inhibitor, and may start to sleep only after this has returned.
func (s SystemdSuspender) Suspend(ctx context.Context) error {
	if s.OS != "linux" || s.Run == nil {
		return errors.New("suspending is not set up")
	}
	if _, err := s.Run(ctx, "systemctl", "--check-inhibitors=yes", "suspend"); err != nil {
		return fmt.Errorf("suspend this machine: %w", err)
	}
	return nil
}
