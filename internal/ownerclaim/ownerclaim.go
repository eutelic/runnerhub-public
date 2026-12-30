// Package ownerclaim binds RunnerHub ownership of an organization GitHub App
// to the browser session that completed setup. GitHub does not say which
// organization member created an App, so setup records a short-lived claim
// (a hash of a random token held only by the operator's browser) and the first
// authenticated GitHub sign-in that presents the token becomes the owner.
// Everyone else is refused while a claim is pending.
package ownerclaim

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/eutelic/runnerhub/internal/publicerr"
)

const (
	// FileName sits next to the github-owner file in the auth state directory.
	FileName = "github-owner-claim"
	// CookieName carries the claim token in the operator's browser.
	CookieName = "runnerhub_owner_claim"
	// CookiePath keeps the token off every route except GitHub sign-in.
	CookiePath = "/auth/github"
	// Window is how long after setup the claim stays open.
	Window = time.Hour
	// BindingFileName is stored next to the GitHub App credentials (not in the
	// auth state directory) so that losing or resetting the auth state cannot
	// silently reopen first-come ownership of a dashboard-created App.
	BindingFileName = "github-owner-binding"
)

// ErrClaimMissing means ownership of this App requires a claim but none is
// open (it was lost, consumed or never written). Ownership fails closed until
// an administrator reissues a claim with the RunnerHub admin key.
//
// It is a fixed reason because its text names a route, which looks like a path.
var ErrClaimMissing error = publicerr.New("runnerhub ownership requires a claim and none is open; reissue one with the RunnerHub admin key at /auth/github/claim", nil)

var loginPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,99}$`)

// ConfiguredOwner reads RUNNERHUB_GITHUB_OWNER, the only GitHub account that may
// become owner while none is recorded. It may be empty.
func ConfiguredOwner(raw string) (string, error) {
	owner := strings.TrimPrefix(strings.TrimSpace(raw), "@")
	if owner != "" && !loginPattern.MatchString(owner) {
		return "", fmt.Errorf("RUNNERHUB_GITHUB_OWNER is %.100q, which is not a GitHub account name; use the name in your GitHub profile address, such as octocat for github.com/octocat", raw)
	}
	return owner, nil
}

// ErrOwnerMismatch means the App is bound to a specific GitHub account.
var ErrOwnerMismatch = errors.New("this RunnerHub is bound to a different github account")

// ErrPending means an ownership claim exists but the caller did not prove it: it
// is open in another browser, or it expired. Setup and the admin key both open
// one. It is a fixed reason because its text names a route.
var ErrPending error = publicerr.New("runnerhub ownership is reserved for the browser that completed setup or used the admin key, for one hour; sign in from that browser, or if the hour is over, use the admin key at /auth/github/claim", nil)

// Record is the stored claim: only the token's digest and an expiry.
type Record struct {
	Hash    string
	Expires time.Time
}

// New returns a fresh token and the record that verifies it.
func New(now time.Time) (string, Record, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", Record{}, err
	}
	token := hex.EncodeToString(b)
	return token, Record{Hash: digest(token), Expires: now.Add(Window)}, nil
}

func digest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Matches reports whether token proves the claim and the window is still open.
func (r Record) Matches(token string, now time.Time) bool {
	if token == "" || r.Hash == "" || now.After(r.Expires) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(digest(token)), []byte(r.Hash)) == 1
}

// Write stores rec atomically and durably with owner-only permissions,
// replacing any earlier claim.
func Write(path string, rec Record) error {
	return writeAtomic(path, []byte(fmt.Sprintf("%s\n%d\n", rec.Hash, rec.Expires.Unix())), os.Rename)
}

// CreateOwner publishes a complete, synced owner file without replacing a
// winner. Linking within the same directory makes publication exclusive.
func CreateOwner(path, login string) error {
	if login == "" || strings.TrimSpace(login) != login || strings.ContainsAny(login, "\r\n") {
		return errors.New("invalid github owner")
	}
	return writeAtomic(path, []byte(login+"\n"), publishExclusive)
}

// linkFile and syncFile are os.Link and (*os.File).Sync, replaceable in tests.
var (
	linkFile = os.Link
	syncFile = func(f *os.File) error { return f.Sync() }
)

// publishExclusive publishes the synced temp file at path without ever
// replacing an existing file. A hard link makes the final file appear complete
// in one step. Some FUSE, SMB and NFS mounts cannot hard-link; there it falls
// back to an exclusive create of the final path. That fallback is never
// destructive (O_EXCL), and a crash inside it can leave at worst an empty
// file, which the auth layer treats as "no owner recorded" only when an
// administrator reissues a claim.
func publishExclusive(tmp, path string) error {
	err := linkFile(tmp, path)
	if err == nil || errors.Is(err, os.ErrExist) || !linkUnsupported(err) {
		return err
	}
	data, rerr := os.ReadFile(tmp) // #nosec G304 -- temp file we just created.
	if rerr != nil {
		return rerr
	}
	f, cerr := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- caller-controlled state directory.
	if cerr != nil {
		return cerr
	}
	if _, werr := f.Write(data); werr != nil {
		f.Close()
		os.Remove(path)
		return werr
	}
	if serr := syncFile(f); serr != nil {
		f.Close()
		os.Remove(path)
		return serr
	}
	if clerr := f.Close(); clerr != nil {
		os.Remove(path)
		return clerr
	}
	return nil
}

// linkUnsupported reports errors meaning the filesystem cannot hard-link.
func linkUnsupported(err error) bool {
	for _, target := range []error{syscall.ENOTSUP, syscall.EOPNOTSUPP, syscall.EPERM, syscall.EXDEV, syscall.ENOSYS, syscall.EMLINK} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

// WriteState replaces an auth state file atomically and durably with
// owner-only permissions. Call it under Lock.
func WriteState(path string, data []byte) error {
	return writeAtomic(path, data, os.Rename)
}

func writeAtomic(path string, data []byte, publish func(string, string) error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".owner-claim-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := publish(name, path); err != nil {
		return err
	}
	return SyncDir(dir)
}

// SyncDir makes a rename, create or removal in dir durable across power loss.
func SyncDir(dir string) error {
	d, err := os.Open(dir) // #nosec G304 -- caller-controlled state directory.
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil && !errors.Is(err, os.ErrInvalid) {
		return err
	}
	return nil
}

// Read loads the claim; ok is false when none exists. A malformed file is an
// error so callers fail closed instead of reopening first-come ownership.
func Read(path string) (rec Record, ok bool, err error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Record{}, false, nil
	}
	if err != nil {
		return Record{}, false, err
	}
	parts := strings.Fields(string(raw))
	if len(parts) != 2 || len(parts[0]) != sha256.Size*2 {
		return Record{}, false, errors.New("malformed owner claim file")
	}
	secs, perr := strconv.ParseInt(parts[1], 10, 64)
	if perr != nil {
		return Record{}, false, errors.New("malformed owner claim file")
	}
	return Record{Hash: parts[0], Expires: time.Unix(secs, 0)}, true, nil
}

// Remove deletes the claim and makes the removal durable; a missing file is
// not an error.
func Remove(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return SyncDir(filepath.Dir(path))
}

// Binding records how ownership of a dashboard-created App may be acquired
// when no owner is recorded. It is written with the App credentials, before
// them, so a saved App always has one.
type Binding struct {
	// Claim means the owner is whoever redeems an open claim token.
	Claim bool
	// Owner means only this GitHub login may become owner.
	Owner string
}

// WriteBinding durably stores b in dir.
func WriteBinding(dir string, b Binding) error {
	var line string
	switch {
	case b.Claim:
		line = "claim\n"
	case strings.TrimSpace(b.Owner) != "":
		line = "owner " + strings.TrimSpace(b.Owner) + "\n"
	default:
		return errors.New("owner binding needs a claim or an owner")
	}
	return writeAtomic(filepath.Join(dir, BindingFileName), []byte(line), os.Rename)
}

// ReadBinding loads the binding in dir. ok is false when none exists; a
// malformed file is an error so callers fail closed.
func ReadBinding(dir string) (b Binding, ok bool, err error) {
	raw, err := os.ReadFile(filepath.Join(dir, BindingFileName)) // #nosec G304 -- credential directory.
	if errors.Is(err, os.ErrNotExist) {
		return Binding{}, false, nil
	}
	if err != nil {
		return Binding{}, false, err
	}
	parts := strings.Fields(string(raw))
	switch {
	case len(parts) == 1 && parts[0] == "claim":
		return Binding{Claim: true}, true, nil
	case len(parts) == 2 && parts[0] == "owner":
		return Binding{Owner: parts[1]}, true, nil
	}
	return Binding{}, false, errors.New("malformed owner binding file")
}

// RemoveBinding deletes the binding in dir (setup rollback).
func RemoveBinding(dir string) error {
	return Remove(filepath.Join(dir, BindingFileName))
}
