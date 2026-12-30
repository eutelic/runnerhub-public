package machinebootstrap

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"net"
	"strings"
	"syscall"
	"time"
)

// SSHSetupError carries fixed advice for the dashboard. SSH output and
// addresses can appear in the cause and must stay out of operation records.
type SSHSetupError struct {
	reason string
	cause  error
}

func (e *SSHSetupError) Error() string        { return e.reason }
func (e *SSHSetupError) PublicReason() string { return e.reason }
func (e *SSHSetupError) Unwrap() error        { return e.cause }

const (
	hostKeyMismatch = "The SSH host key does not match the verified fingerprint. Setup stopped. Check the fingerprint on the machine's trusted console before trying again."
	// A busy SSH server can also leave some of its keys out of a scan.
	hostKeyMissing     = "The machine did not present the verified SSH host key. Setup stopped. Scan the host key again and compare it with the fingerprint on the machine's trusted console."
	protectedKeyAdvice = "The SSH private key needs a passphrase, which RunnerHub cannot enter. Use a key without one, or leave the key empty and use only the SSH password."
	// The probe has to outlast the seconds Linux needs to report that no
	// machine answers at an address on the local network.
	probeTimeout = 5 * time.Second
	scanSeconds  = 10
)

// loginDenied names what usually stops the kind of login that was tried.
func (req Request) loginDenied() string {
	switch {
	case req.Password != "" && req.PrivateKey != "":
		return "The machine refused the SSH login. Check the SSH user name, the password and the private key. The key must belong to that user and must not need a passphrase."
	case req.Password != "":
		return "The machine refused the SSH login. Check the SSH user name and password. If the machine accepts only keys, enter a private key instead."
	case req.PrivateKey != "":
		return "The machine refused the SSH login. Check the SSH user name, and that the private key belongs to that user and does not need a passphrase."
	}
	return "The machine refused the SSH login. Check the SSH user name, and enter the password or a private key for that user."
}

// ssh reads only keys with Unix line endings and a final newline. Pasting
// often loses them.
func normalizePrivateKey(key string) string {
	return strings.TrimSpace(strings.ReplaceAll(key, "\r\n", "\n")) + "\n"
}

// passphraseProtected recognizes a private key that ssh would ask a passphrase
// for. Nothing can answer that, and sshpass waits for it forever.
func passphraseProtected(key string) bool {
	// Like ssh, look at the first private key. Other blocks can come before it:
	// openssl writes the parameters of an elliptic curve first.
	block, rest := pem.Decode([]byte(normalizePrivateKey(key)))
	for block != nil && !strings.HasSuffix(block.Type, "PRIVATE KEY") {
		block, rest = pem.Decode(rest)
	}
	if block == nil {
		return false
	}
	if block.Type == "ENCRYPTED PRIVATE KEY" || strings.Contains(block.Headers["Proc-Type"], "ENCRYPTED") {
		return true
	}
	// OpenSSH's own format starts with a fixed text, then the length and the
	// name of the cipher.
	cipher, ok := bytes.CutPrefix(block.Bytes, []byte("openssh-key-v1\x00"))
	return ok && len(cipher) >= 4 && !bytes.HasPrefix(cipher[4:], []byte("none"))
}

func (req Request) explainLogin(err error) error {
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "host key verification failed"), strings.Contains(msg, "remote host identification has changed"):
		return &SSHSetupError{hostKeyMismatch, err}
	case strings.Contains(msg, "passphrase"):
		return &SSHSetupError{protectedKeyAdvice, err}
	case strings.Contains(msg, "load key "):
		return &SSHSetupError{"RunnerHub could not read the SSH private key. Paste the complete private key, including its first and last lines.", err}
	case strings.Contains(msg, "permission denied"):
		return &SSHSetupError{req.loginDenied(), err}
	}
	return err
}

// ssh-keyscan often exits with status 1 and no explanation. Only after a
// failed scan, try a short TCP connection to distinguish a closed port from
// one that answered without providing an SSH host key. A server that waits for
// the client to speak, such as a web server, keeps the scan busy until its time
// is up, so a slow scan does not mean that the port is blocked. Send no
// credentials.
func explainScan(ctx context.Context, host, port string, cause error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	dialer := net.Dialer{Timeout: probeTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	if err == nil {
		conn.Close()
	}
	return &SSHSetupError{scanAdvice(err), cause}
}

func scanAdvice(err error) string {
	var dns *net.DNSError
	var network net.Error
	switch {
	case err == nil:
		return "The port answered without an SSH host key. Check that an SSH server is listening on that port."
	case errors.As(err, &dns):
		return "RunnerHub could not look up that host name. Check the name, or enter the machine's IP address instead."
	case errors.As(err, &network) && network.Timeout():
		return "The machine did not answer. Check the address, that the machine is online, and that its firewall allows RunnerHub to reach the SSH port."
	case errors.Is(err, syscall.ECONNREFUSED):
		return "The machine refused the SSH connection. Check that the SSH server is running on the specified port."
	default:
		return "RunnerHub could not reach the machine. Check the address, and that the machine is online and reachable from RunnerHub."
	}
}
