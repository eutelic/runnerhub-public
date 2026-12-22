package githubappsetup

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/ownerclaim"
)

// A one-time setup link proves that whoever opens it controls the host: only
// they can run "runnerhubd setup-link", which leaves the token's hash and
// expiry in the credential directory. The token itself is only ever in the
// printed URL's fragment and in the setup form's POST body. It must never be
// logged or written to disk.
const (
	// SetupLinkTTL is how long a setup link can start a setup.
	SetupLinkTTL     = time.Hour
	setupLinkFile    = "setup-link"
	setupLinkMaxSize = 128
	// setupLinkSkew tolerates small clock corrections after issue.
	setupLinkSkew = 5 * time.Minute
)

// ErrConfigured means a GitHub App is already saved, so setup is closed.
var ErrConfigured = errors.New("this RunnerHub already has a GitHub App; open the dashboard and sign in with GitHub")

// ErrBusy means a GitHub App was being saved the whole time the link waited.
var ErrBusy = errors.New("RunnerHub is saving a GitHub App right now, so no link was printed; try again in a few seconds")

var setupTokenPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// IssueSetupLink stores a fresh token's hash in dir, replacing any earlier
// link, and returns the URL to open. It must run as the user the server runs
// as, because the server ignores a file it does not own.
func IssueSetupLink(dir, publicURL string, now time.Time) (string, error) {
	base, err := parsePublicURL(publicURL)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("%s does not exist; start RunnerHub first", dir)
	}
	if err != nil && !errors.Is(err, fs.ErrPermission) {
		return "", err
	}
	if err != nil || !ownedByUs(info) {
		return "", fmt.Errorf("%s belongs to another user; run this as the user RunnerHub runs as (in the control container, use runnerhub-setup-link)", dir)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", dir)
	}
	// Under the save lock, a link either replaces the one before it in time to
	// stop that link's setup, or finds the App that setup saved.
	unlock, err := waitLock(dir)
	if errors.Is(err, errLocked) {
		return "", ErrBusy
	}
	if err != nil {
		return "", err
	}
	defer unlock()
	if err := requireUnconfigured(dir); err != nil {
		return "", err
	}
	token, rec, err := ownerclaim.New(now)
	if err != nil {
		return "", err
	}
	rec.Expires = now.Add(SetupLinkTTL)
	if err := writeAtomic(dir, setupLinkFile, formatSetupLink(rec)); err != nil {
		return "", err
	}
	return base + SetupPath + "#token=" + token, nil
}

func requireUnconfigured(dir string) error {
	_, ok, err := Load(dir)
	if err != nil {
		return fmt.Errorf("a GitHub App is saved but cannot be used: %w", err)
	}
	if ok {
		return ErrConfigured
	}
	return nil
}

func formatSetupLink(rec ownerclaim.Record) []byte {
	return []byte(rec.Hash + "\n" + strconv.FormatInt(rec.Expires.Unix(), 10) + "\n")
}

// readSetupLink loads the stored link. Anything but a small, private, regular
// file owned by this user, in exactly the format written, is an error.
func readSetupLink(dir string) (ownerclaim.Record, error) {
	path := filepath.Join(dir, setupLinkFile)
	if info, err := os.Lstat(path); err != nil {
		return ownerclaim.Record{}, err
	} else if !info.Mode().IsRegular() {
		return ownerclaim.Record{}, errors.New("setup link file must be a regular file")
	}
	f, err := openSetupLink(path)
	if err != nil {
		return ownerclaim.Record{}, err
	}
	defer f.Close()
	// Check the open file, not the path, so it cannot be swapped in between.
	info, err := f.Stat()
	if err != nil {
		return ownerclaim.Record{}, err
	}
	if !info.Mode().IsRegular() || !privateFile(info) || !ownedByUs(info) {
		return ownerclaim.Record{}, errors.New("setup link file must be a regular file private to the RunnerHub user")
	}
	raw, err := io.ReadAll(io.LimitReader(f, setupLinkMaxSize+1))
	if err != nil {
		return ownerclaim.Record{}, err
	}
	malformed := errors.New("setup link file is malformed")
	hash, rest, _ := strings.Cut(string(raw), "\n")
	secs, err := strconv.ParseInt(strings.TrimSuffix(rest, "\n"), 10, 64)
	if len(raw) > setupLinkMaxSize || err != nil || !setupTokenPattern.MatchString(hash) {
		return ownerclaim.Record{}, malformed
	}
	rec := ownerclaim.Record{Hash: hash, Expires: time.Unix(secs, 0)}
	if string(formatSetupLink(rec)) != string(raw) {
		return ownerclaim.Record{}, malformed
	}
	return rec, nil
}

// matchSetupLink reports whether token is the current, unexpired setup link,
// and returns the link's hash so the callback can tell if it was replaced.
func (m *Manager) matchSetupLink(token string) (hash string, ok bool) {
	if !setupTokenPattern.MatchString(token) {
		return "", false
	}
	rec, err := readSetupLink(m.cfg.Dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Printf("GitHub App setup link refused: %v", err)
		}
		return "", false
	}
	now := m.cfg.Now()
	if rec.Expires.After(now.Add(SetupLinkTTL + setupLinkSkew)) {
		log.Printf("GitHub App setup link refused: its expiry is too far in the future")
		return "", false
	}
	return rec.Hash, rec.Matches(token, now)
}

// setupLinkCurrent reports whether the link that started a setup is still the
// latest one. A link that has merely expired still counts: expiry limits when a
// setup can start, and the started setup has limits of its own (stateTTL on
// GitHub, then confirmTTL), so a user who takes a while can still finish.
func (m *Manager) setupLinkCurrent(hash string) bool {
	rec, err := readSetupLink(m.cfg.Dir)
	return err == nil && subtle.ConstantTimeCompare([]byte(rec.Hash), []byte(hash)) == 1
}

// discardSetupLink ends the link once an App is saved. A failure is only
// logged: setup already refuses every request after that.
func (m *Manager) discardSetupLink() {
	err := os.Remove(filepath.Join(m.cfg.Dir, setupLinkFile))
	if err == nil {
		err = syncDir(m.cfg.Dir)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("could not remove the used GitHub App setup link: %v", err)
	}
}
