package machinebootstrap

import (
	"context"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/publicerr"
)

func sshTools(t *testing.T, scripts map[string]string) {
	t.Helper()
	dir := t.TempDir()
	for name, script := range scripts {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
}

func TestBootstrapValidatesAddressBeforeSSH(t *testing.T) {
	sshTools(t, map[string]string{"ssh": `
case "$*" in
  *" -p 2222 "*" runner@2001:db8::1 sh -s") exit 0 ;;
  *) exit 1 ;;
esac`})
	req := Request{User: "runner", HostName: "host", ControlPlaneURL: "https://control.example", AgentImage: "example/agent"}
	wait := func(context.Context, string) (core.Host, error) { return core.Host{ID: "ready"}, nil }
	for _, address := range []string{"-v", "[-v]:22", "nas;echo", "münchen.local", "host:70000", "[::1]:0"} {
		req.Address = address
		_, _, want := splitAddress(address)
		_, err := (SSH{}).Bootstrap(t.Context(), req, "token", wait)
		if !errors.Is(err, ErrInvalidAddress) || err.Error() != want.Error() {
			t.Errorf("Bootstrap(%q) = %v, want only %v", address, err, want)
		}
	}
	req.Address = "[2001:db8::1]:2222"
	if host, err := (SSH{}).Bootstrap(t.Context(), req, "token", wait); err != nil || host.ID != "ready" {
		t.Fatalf("bracketed IPv6: %v", err)
	}
	req.User = "-v"
	if _, err := (SSH{}).Bootstrap(t.Context(), req, "token", wait); err == nil || !strings.Contains(err.Error(), "SSH user") {
		t.Errorf("option-like SSH user: %v", err)
	}
}

func TestScanExplainsMissingSSHServer(t *testing.T) {
	sshTools(t, map[string]string{"ssh-keyscan": "exit 1", "ssh-keygen": "exit 1"})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_, err = (SSH{}).ScanHostKey(t.Context(), address)
	listener.Close()
	if err == nil || !strings.Contains(err.Error(), "SSH server") || strings.Contains(err.Error(), "exit status") {
		t.Errorf("non-SSH port: %v", err)
	}
	_, err = (SSH{}).ScanHostKey(t.Context(), address)
	if err == nil || !strings.Contains(err.Error(), "refused") || !strings.Contains(err.Error(), "port") {
		t.Errorf("closed port: %v", err)
	}
}

func TestBootstrapRefusesChangedKeyBeforeLogin(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LOGIN", filepath.Join(dir, "login"))
	sshTools(t, map[string]string{
		"ssh-keyscan": "echo placeholder", "ssh-keygen": "echo SHA256:changed",
		"ssh": `: > "$LOGIN"`,
	})
	req := Request{Address: "host", User: "runner", HostName: "worker", ControlPlaneURL: "https://control.example",
		AgentImage: "example/agent", HostKeyFingerprint: "SHA256:original"}
	_, err := (SSH{}).Bootstrap(t.Context(), req, "token", func(context.Context, string) (core.Host, error) {
		t.Fatal("waited for enrollment after key changed")
		return core.Host{}, nil
	})
	if err == nil || !strings.Contains(publicerr.Describe(err), "trusted console") || strings.Contains(err.Error(), "SHA256:") {
		t.Fatal("expected verification advice without fingerprints")
	}
	if _, err := os.Stat(os.Getenv("LOGIN")); !os.IsNotExist(err) {
		t.Fatal("attempted login after host key changed")
	}
}

func TestScanAdviceForNameAndTimeout(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&net.DNSError{IsNotFound: true}, "IP address"},
		{&net.DNSError{IsTimeout: true}, "IP address"},
		{context.DeadlineExceeded, "firewall"},
		{syscall.EHOSTUNREACH, "online"},
	} {
		if got := scanAdvice(&net.OpError{Op: "dial", Err: tc.err}); !strings.Contains(got, tc.want) {
			t.Errorf("scanAdvice(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

func TestLoginAdviceFitsTheCredentials(t *testing.T) {
	denied := errors.New("remote bootstrap failed: runner@nas: Permission denied (publickey).")
	for _, tc := range []struct {
		req  Request
		err  error
		want string
	}{
		{Request{Password: "p"}, denied, "enter a private key instead"},
		{Request{PrivateKey: "k"}, denied, "does not need a passphrase"},
		{Request{Password: "p", PrivateKey: "k"}, denied, "the password and the private key"},
		{Request{}, denied, "enter the password or a private key"},
		{Request{PrivateKey: "k"}, errors.New("Load key: incorrect passphrase supplied to decrypt private key"), "Use a key without one"},
		{Request{PrivateKey: "k"}, errors.New(`Load key "id": error in libcrypto`), "complete private key"},
	} {
		if got := publicerr.Describe(tc.req.explainLogin(tc.err)); !strings.Contains(got, tc.want) {
			t.Errorf("%q, want %q", got, tc.want)
		}
	}
}

func TestBootstrapRepairsPastedKeyLineEndings(t *testing.T) {
	saved := filepath.Join(t.TempDir(), "key")
	t.Setenv("SAVED", saved)
	cat, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CAT", cat)
	sshTools(t, map[string]string{"ssh": `while [ "$1" != -i ]; do shift; done; "$CAT" "$2" > "$SAVED"`})
	req := Request{Address: "host", User: "runner", HostName: "worker", ControlPlaneURL: "https://control.example",
		AgentImage: "example/agent", PrivateKey: "\r\nfirst\r\nmiddle\r\nlast"}
	wait := func(context.Context, string) (core.Host, error) { return core.Host{ID: "ready"}, nil }
	if _, err := (SSH{}).Bootstrap(t.Context(), req, "token", wait); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(saved); err != nil || string(got) != "first\nmiddle\nlast\n" {
		t.Errorf("key file = %q, %v", got, err)
	}
}

func TestBootstrapRefusesKeysWithPassphraseBeforeLogin(t *testing.T) {
	opensshKey := func(cipher string) *pem.Block {
		data := binary.BigEndian.AppendUint32([]byte("openssh-key-v1\x00"), uint32(len(cipher)))
		return &pem.Block{Type: "OPENSSH PRIVATE KEY", Bytes: append(append(data, cipher...), make([]byte, 64)...)}
	}
	body := make([]byte, 64)
	for name, tc := range map[string]struct {
		block     *pem.Block
		protected bool
	}{
		"OpenSSH":                 {opensshKey("none"), false},
		"OpenSSH with passphrase": {opensshKey("aes256-ctr"), true},
		"PEM":                     {&pem.Block{Type: "RSA PRIVATE KEY", Bytes: body}, false},
		"PEM with passphrase":     {&pem.Block{Type: "RSA PRIVATE KEY", Headers: map[string]string{"Proc-Type": "4,ENCRYPTED", "DEK-Info": "AES-128-CBC,00"}, Bytes: body}, true},
		"PKCS8":                   {&pem.Block{Type: "PRIVATE KEY", Bytes: body}, false},
		"PKCS8 with passphrase":   {&pem.Block{Type: "ENCRYPTED PRIVATE KEY", Bytes: body}, true},
		"cut off":                 {&pem.Block{Type: "OPENSSH PRIVATE KEY", Bytes: []byte("openssh-key-v1\x00")}, false},
	} {
		t.Run(name, func(t *testing.T) {
			key := strings.ReplaceAll(strings.TrimSpace(string(pem.EncodeToMemory(tc.block))), "\n", "\r\n")
			// The missing SSH client is only noticed after the key was accepted.
			_, err := SSH{SSHBinary: "/missing/ssh"}.Bootstrap(t.Context(), Request{Address: "host", User: "user", Password: "p", PrivateKey: key, HostName: "h", ControlPlaneURL: "https://hub.example", AgentImage: "agent"}, "token", func(context.Context, string) (core.Host, error) { return core.Host{}, nil })
			if err == nil || (err.Error() == protectedKeyAdvice) != tc.protected {
				t.Fatalf("got %v", err)
			}
		})
	}
	parameters := string(pem.EncodeToMemory(&pem.Block{Type: "EC PARAMETERS", Bytes: body}))
	protected := string(pem.EncodeToMemory(opensshKey("aes256-ctr")))
	if !passphraseProtected(parameters + protected) {
		t.Error("a block before the key hides the passphrase")
	}
	if passphraseProtected(parameters + string(pem.EncodeToMemory(opensshKey("none"))) + protected) {
		t.Error("a second key, which ssh does not read, counts")
	}
	if passphraseProtected("") || passphraseProtected("not a key") {
		t.Error("text that is no key counts as protected")
	}
}
