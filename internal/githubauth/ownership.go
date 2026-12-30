package githubauth

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/ownerclaim"
	"github.com/eutelic/runnerhub/internal/publicerr"
)

const (
	// oauthBindingCookie ties a GitHub OAuth transaction to the browser that
	// began it (RFC 9700 §2.1: bind state to the user agent).
	oauthBindingCookie = "runnerhub_oauth_state"
	// confirmCookie identifies a pending ownership confirmation.
	confirmCookie = "runnerhub_owner_confirm"
	// ConfirmPath receives the explicit ownership confirmation.
	ConfirmPath = "/auth/github/confirm"
	// ClaimPath serves admin-key claim reissue.
	ClaimPath = "/auth/github/claim"

	confirmTTL  = 10 * time.Minute
	maxConfirms = 32
)

// ownerConfirmation is a verified GitHub sign-in waiting for the browser to
// confirm that this account should become RunnerHub's owner. It lives only in
// memory; a restart simply asks the user to sign in again.
type ownerConfirmation struct {
	login     string
	userID    int64
	tokens    oauthTokens
	state     loginState
	csrf      string
	expiresAt time.Time
}

func (m *Manager) secureCookies() bool { return strings.EqualFold(m.publicURL.Scheme, "https") }

// setScopedCookie sets an HttpOnly cookie that is sent only to /auth/github.
func (m *Manager) setScopedCookie(w http.ResponseWriter, name, value string, maxAge int, same http.SameSite) {
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: ownerclaim.CookiePath, MaxAge: maxAge,
		HttpOnly: true, Secure: m.secureCookies(), SameSite: same,
	})
}

func (m *Manager) clearScopedCookie(w http.ResponseWriter, name string) {
	m.setScopedCookie(w, name, "", -1, http.SameSiteLaxMode)
}

func (m *Manager) claimCookie(r *http.Request) string {
	if c, err := r.Cookie(ownerclaim.CookieName); err == nil {
		return c.Value
	}
	return ""
}

// bindingMatches reports whether the browser presenting r is the one that
// began the OAuth transaction pending describes.
func (m *Manager) bindingMatches(r *http.Request, pending loginState) bool {
	c, err := r.Cookie(oauthBindingCookie)
	if err != nil || c.Value == "" || pending.binding == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(c.Value), []byte(pending.binding)) == 1
}

// errOwnerEmpty marks an owner file that exists but names nobody, which older
// versions could leave behind after a crash. It is never treated as a recorded
// owner and never as permission to take ownership by itself.
//
// It is a fixed reason because its text names a route, which looks like a path.
var errOwnerEmpty error = publicerr.New("read github owner state: owner record is empty; an administrator must reissue a claim at /auth/github/claim (or delete the empty github-owner file)", nil)

// OwnerIDFileName pins the owner's GitHub user ID beside the owner record, as
// "<id> <login>". The owner record stays a plain login so it can be edited by
// hand; the pin counts only while it names that same login. While a rename is
// being recorded it is "<id> <old login> <new login>" and counts for both, so
// the owner is never without a pin between the file writes.
const OwnerIDFileName = "github-owner-id"

// ownerRecord is the recorded owner. ID is GitHub's user ID once it is pinned
// and zero before the owner's first verified sign-in after the record was
// written or edited. renaming means a rename is only partly recorded.
type ownerRecord struct {
	Login    string
	ID       int64
	renaming bool
	pinned   bool // a pin file exists, whether or not it names Login
}

// admits reports whether the GitHub account (login, id) is the owner. Once
// the ID is pinned only that account matches, whatever its login is now.
func (o ownerRecord) admits(login string, id int64) bool {
	if o.ID > 0 {
		return id == o.ID
	}
	return o.Login != "" && strings.EqualFold(o.Login, login)
}

// admitsSession is admits for an existing session. A session stored before
// user IDs were has none: it matches by login until the owner is pinned and
// not at all afterwards, because the login may have had another holder.
func (o ownerRecord) admitsSession(s session) bool {
	return o.admits(s.Login, s.UserID)
}

// readOwner returns the recorded owner, if any. An empty file returns
// errOwnerEmpty so callers fail closed unless they handle recovery. An
// unreadable ID pin is an error: without it the owner cannot be told apart
// from someone who took over a renamed owner's old login.
func (m *Manager) readOwner() (ownerRecord, bool, error) {
	for range 3 {
		owner, ok, pinForAnother, err := m.readOwnerOnce()
		if err != nil || !ok || !pinForAnother {
			return owner, ok, err
		}
		// The pin names another login. That is the lasting state after a
		// manual handover, but also what a read without the locks sees when a
		// whole rename lands between its two file reads: the old login,
		// unpinned. Only then has the record changed, so look again.
		raw, err := readRegular(filepath.Join(m.stateDir, OwnerFileName))
		if err == nil && strings.TrimSpace(string(raw)) == owner.Login {
			return owner, true, nil
		}
	}
	return ownerRecord{}, false, errors.New("read github owner state: the owner record kept changing while it was read")
}

// readRegular reads an auth state file; tests intercept it.
var readRegular = ownerclaim.ReadRegular

// readOwnerOnce reads the owner record and then the pin. pinForAnother means
// a pin exists but does not name the recorded login.
func (m *Manager) readOwnerOnce() (owner ownerRecord, ok, pinForAnother bool, err error) {
	owner, ok, err = m.readOwnerFiles()
	return owner, ok, err == nil && ok && owner.ID == 0 && owner.pinned, err
}

func (m *Manager) readOwnerFiles() (ownerRecord, bool, error) {
	raw, err := readRegular(filepath.Join(m.stateDir, OwnerFileName))
	if errors.Is(err, os.ErrNotExist) {
		return ownerRecord{}, false, nil
	}
	if err != nil {
		return ownerRecord{}, false, fmt.Errorf("read github owner state: %w", err)
	}
	owner := ownerRecord{Login: strings.TrimSpace(string(raw))}
	if owner.Login == "" {
		return ownerRecord{}, false, errOwnerEmpty
	}
	raw, err = readRegular(filepath.Join(m.stateDir, OwnerIDFileName))
	if errors.Is(err, os.ErrNotExist) {
		return owner, true, nil
	}
	if err != nil {
		return ownerRecord{}, false, fmt.Errorf("read github owner id: %w", err)
	}
	parts := strings.Fields(string(raw))
	var id int64
	if len(parts) == 2 || len(parts) == 3 {
		id, err = strconv.ParseInt(parts[0], 10, 64)
	} else {
		err = errors.New("wrong number of fields")
	}
	if err != nil || id <= 0 {
		return ownerRecord{}, false, errors.New("read github owner id: " + OwnerIDFileName + " is malformed; repair it, or see \"The owner's identity\" in docs/SECURITY.md before deleting it")
	}
	owner.pinned = true
	for _, login := range parts[1:] {
		if strings.EqualFold(login, owner.Login) {
			owner.ID, owner.renaming = id, len(parts) == 3
		}
	}
	return owner, true, nil
}

// writeState replaces an auth state file; tests make it fail.
var writeState = ownerclaim.WriteState

// pinOwnerLocked records id as the owner's GitHub user ID under login and
// gives that account's grants the login. first means the owner had no pin
// yet: only then are the grants from before IDs were recorded, which that
// login added, tied to the ID. Later a login proves nothing, because any login
// the owner has held may have belonged to an earlier owner, whose grants must
// stay inactive. The grants are written before the pin, so a crash in between
// leaves them matching by login. The caller holds the ownership locks and has
// verified the account.
func (m *Manager) pinOwnerLocked(login string, id int64, first bool) error {
	if id <= 0 {
		return nil
	}
	if grants, err := m.readGrants(); err != nil {
		// Nobody is admitted through a damaged file. Once it is repaired,
		// grants without an ID are inactive and have to be added again.
		log.Printf("github auth: grants not tied to the owner's user ID: %v", err)
	} else {
		changed := false
		for i, g := range grants {
			if g.CreatedByID != id && !(first && g.CreatedByID == 0 && strings.EqualFold(g.CreatedBy, login)) {
				continue
			}
			if g.CreatedByID != id || g.CreatedBy != login {
				grants[i].CreatedByID, grants[i].CreatedBy, changed = id, login, true
			}
		}
		if changed {
			if err := m.writeGrants(grants); err != nil {
				return fmt.Errorf("tie access grants to the github owner id: %w", err)
			}
		}
	}
	pin := []byte(strconv.FormatInt(id, 10) + " " + login + "\n")
	if err := writeState(filepath.Join(m.stateDir, OwnerIDFileName), pin); err != nil {
		return fmt.Errorf("pin github owner id: %w", err)
	}
	return nil
}

// followOwnerRenameLocked records the pinned owner's new login, or finishes
// recording one that was interrupted. The new login may once have belonged to
// someone else, even to an earlier owner, so the owner must never be left
// unpinned under it: the pin first names the recorded login and the new one,
// then the owner record is replaced, then the grants and the final pin are
// written. The pin covers the owner record after every one of these writes.
// If a step fails, the owner's next sign-in resumes here.
func (m *Manager) followOwnerRenameLocked(owner ownerRecord, login string) error {
	if err := validOwnerLogin(login); err != nil {
		return err
	}
	if owner.Login != login {
		both := []byte(strconv.FormatInt(owner.ID, 10) + " " + owner.Login + " " + login + "\n")
		if err := writeState(filepath.Join(m.stateDir, OwnerIDFileName), both); err != nil {
			return fmt.Errorf("record renamed github owner: %w", err)
		}
		if err := writeState(filepath.Join(m.stateDir, OwnerFileName), []byte(login+"\n")); err != nil {
			return fmt.Errorf("record renamed github owner: %w", err)
		}
		log.Printf("github auth: the owner's GitHub login changed from %q to %q (user ID %d)", owner.Login, login, owner.ID)
	}
	return m.pinOwnerLocked(login, owner.ID, false)
}

// syncBindingLocked keeps a dashboard-created App's binding on the owner's
// current login. The binding decides who may become owner if the owner record
// is lost, so it must not keep naming a login the owner gave up.
func (m *Manager) syncBindingLocked(login string) {
	if m.bindingDir == "" {
		return
	}
	b, bound, err := ownerclaim.ReadBinding(m.bindingDir)
	if err == nil && (!bound || b.Owner == "" || b.Owner == login) {
		return
	}
	if err == nil {
		err = ownerclaim.WriteBinding(m.bindingDir, ownerclaim.Binding{Owner: login})
	}
	if err != nil {
		log.Printf("github auth: the App's owner binding was not updated to %q (retried at the owner's next sign-in): %v", login, err)
	}
}

// readOwnerSettled reads the owner record under the ownership locks, so it is
// never seen between the writes of a pin or a rename. It stops waiting for the
// locks when ctx ends, so an abandoned request does not queue behind them.
func (m *Manager) readOwnerSettled(ctx context.Context) (ownerRecord, bool, error) {
	for !m.ownershipMu.TryLock() {
		select {
		case <-ctx.Done():
			return ownerRecord{}, false, fmt.Errorf("lock github owner state: %w", ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
	defer m.ownershipMu.Unlock()
	unlock, err := ownerclaim.LockContext(ctx, m.stateDir)
	if err != nil {
		return ownerRecord{}, false, fmt.Errorf("lock github owner state: %w", err)
	}
	defer unlock()
	return m.readOwner()
}

func validOwnerLogin(login string) error {
	if !grantLoginPattern.MatchString(login) {
		return errors.New("github returned an unusable login")
	}
	return nil
}

// pinOwner pins the owner's user ID from a session that was verified as the
// recorded login, so the pin does not wait for the owner's next sign-in.
func (m *Manager) pinOwner(s session) {
	m.ownershipMu.Lock()
	defer m.ownershipMu.Unlock()
	unlock, err := ownerclaim.Lock(m.stateDir)
	if err != nil {
		return
	}
	defer unlock()
	owner, ok, err := m.readOwner()
	if err != nil || !ok || owner.ID > 0 || !owner.admitsSession(s) {
		return
	}
	if err := m.pinOwnerLocked(owner.Login, s.UserID, true); err != nil {
		log.Printf("github auth: %v", err)
	}
}

// checkOwner decides whether owner session sid may continue: only while the
// owner record still names its account. The session ends when the record
// names someone else. A missing or unreadable record refuses the request and
// keeps the session, so a repaired record does not need a new sign-in.
func (m *Manager) checkOwner(ctx context.Context, sid string, s session) (session, bool) {
	owner, ok, err := m.readOwner()
	if err != nil || !ok {
		if err == nil {
			err = errors.New("no github owner is recorded")
		}
		log.Printf("github auth: refusing owner session: %v", err)
		return session{}, false
	}
	if !owner.admitsSession(s) {
		// Ending a session is final: look again without a rename in between.
		if owner, ok, err = m.readOwnerSettled(ctx); err != nil || !ok {
			log.Printf("github auth: refusing owner session: the owner record could not be read again (%v)", err)
			return session{}, false
		}
	}
	if !owner.admitsSession(s) {
		m.mu.Lock()
		_, live := m.sessions[sid]
		if live {
			m.dropSessionLocked(sid)
		}
		m.mu.Unlock()
		if live {
			m.recordAccess(sessionEnded(s, "the owner record names another account"))
		}
		return session{}, false
	}
	if owner.ID == 0 && s.UserID > 0 {
		// At most one attempt per backoff: a pin that cannot be written must
		// not cost every request a file lock.
		m.mu.Lock()
		due := !time.Now().Before(m.pinRetryAt)
		if due {
			m.pinRetryAt = time.Now().Add(tokenRefreshBackoff)
		}
		m.mu.Unlock()
		if due {
			m.pinOwner(s)
		}
	}
	if owner.ID > 0 && s.UserID == owner.ID {
		// The session may predate a rename: act under the recorded login,
		// since someone else may hold the old one by now.
		s.Login = owner.Login
	}
	return s, true
}

// ownedError means a readable owner record names a different account.
type ownedError struct{ owner string }

func (e *ownedError) Error() string { return "runnerhub is owned by github user " + e.owner }

// ownershipRefusal is the text shown for a refused owner sign-in. File errors
// name paths on the server, so they go to the log only.
func ownershipRefusal(err error) string {
	var path *fs.PathError
	var link *os.LinkError
	if errors.As(err, &path) || errors.As(err, &link) {
		publicerr.Log("github sign-in", err)
		return "RunnerHub could not read or update its owner record; its log says why"
	}
	return publicerr.Reason("github sign-in", err)
}

// ownershipFor decides whether the GitHub account (login, id) may sign in as
// owner. grant is true when it would newly become owner and needs
// confirmation; nothing is recorded for that. For the recorded owner it pins
// the user ID at the first sign-in and follows a later rename.
func (m *Manager) ownershipFor(login string, id int64, claimToken string) (grant bool, err error) {
	m.ownershipMu.Lock()
	defer m.ownershipMu.Unlock()
	unlock, err := ownerclaim.Lock(m.stateDir)
	if err != nil {
		return false, fmt.Errorf("lock github owner state: %w", err)
	}
	defer unlock()
	return m.ownershipForLocked(login, id, claimToken)
}

func (m *Manager) ownershipForLocked(login string, id int64, claimToken string) (bool, error) {
	if err := os.MkdirAll(m.stateDir, 0o700); err != nil {
		return false, fmt.Errorf("prepare github auth state: %w", err)
	}
	cur, ok, err := m.readOwner()
	if errors.Is(err, errOwnerEmpty) {
		// Recoverable only with a live, matching claim, which an admin key
		// holder issues. Never a silent first-sign-in grab.
		rec, pending, rerr := ownerclaim.Read(filepath.Join(m.stateDir, ownerclaim.FileName))
		if rerr != nil || !pending || !rec.Matches(claimToken, time.Now()) {
			return false, err
		}
		return true, m.mayClaim(login, claimToken, time.Now())
	}
	if err != nil {
		return false, err
	}
	if ok {
		if !cur.admits(login, id) {
			return false, &ownedError{owner: cur.Login}
		}
		switch {
		case cur.ID == 0:
			err = m.pinOwnerLocked(cur.Login, id, true)
		case cur.Login != login || cur.renaming:
			err = m.followOwnerRenameLocked(cur, login)
			cur.Login = login
		}
		if err == nil {
			m.syncBindingLocked(cur.Login)
		}
		return false, err
	}
	return true, m.mayClaim(login, claimToken, time.Now())
}

// mayClaim applies the ownership policy when no owner is recorded; any doubt
// fails closed. A dashboard-created App's binding (kept with its credentials,
// so it survives loss of the auth state) names the only account, or requires
// the claim token, that can become owner. An operator-configured App has no
// binding, and GitHub lets other people sign in to it too, so there the operator
// must have named the owner or have issued a claim with an admin key. The name
// restricts every App and every claim.
func (m *Manager) mayClaim(login, claimToken string, now time.Time) error {
	if m.owner != "" && !strings.EqualFold(m.owner, login) {
		return publicerr.New("You signed in as @"+login+", but this RunnerHub is reserved for another GitHub account. Sign in with that account. If you run this server, correct RUNNERHUB_GITHUB_OWNER in its settings and start RunnerHub again with them.", nil)
	}
	var b ownerclaim.Binding
	bound := false
	if m.bindingDir != "" {
		var err error
		if b, bound, err = ownerclaim.ReadBinding(m.bindingDir); err != nil {
			return fmt.Errorf("read github owner binding: %w", err)
		}
	}
	if !bound && m.requireBinding {
		return ownerclaim.ErrClaimMissing
	}
	if bound && b.Owner != "" && !strings.EqualFold(b.Owner, login) {
		return ownerclaim.ErrOwnerMismatch
	}
	rec, pending, err := ownerclaim.Read(filepath.Join(m.stateDir, ownerclaim.FileName))
	if err != nil {
		return fmt.Errorf("read github owner claim: %w", err)
	}
	if pending {
		if !rec.Matches(claimToken, now) {
			return ownerclaim.ErrPending
		}
		return nil
	}
	if bound && b.Claim {
		return ownerclaim.ErrClaimMissing
	}
	if !bound && m.owner == "" {
		return &ownerUnnamedError{login: login}
	}
	return nil
}

// ownerUnnamedError refuses the first sign-in to an operator-configured App
// while nothing says who may become owner.
type ownerUnnamedError struct{ login string }

func (e *ownerUnnamedError) Error() string { return e.PublicReason() }

func (e *ownerUnnamedError) PublicReason() string {
	return "You signed in as @" + e.login + ", but this RunnerHub has no owner yet and its settings don't say who it should be. If you run this server, set RUNNERHUB_GITHUB_OWNER to your GitHub account name in its settings and start RunnerHub again with them, or use the admin key at " + ClaimPath + "."
}

// claimOwner durably records login as owner. An existing owner is final. The
// owner record is persisted before the claim is consumed, so a crash cannot
// leave neither.
func (m *Manager) claimOwner(login string, id int64, claimToken string) error {
	m.ownershipMu.Lock()
	defer m.ownershipMu.Unlock()
	unlock, err := ownerclaim.Lock(m.stateDir)
	if err != nil {
		return fmt.Errorf("lock github owner state: %w", err)
	}
	defer unlock()

	grant, err := m.ownershipForLocked(login, id, claimToken)
	if err != nil || !grant {
		return err // An existing owner was already checked against login.
	}
	path := filepath.Join(m.stateDir, OwnerFileName)
	if _, _, rerr := m.readOwner(); errors.Is(rerr, errOwnerEmpty) {
		// ownershipForLocked proved a live claim; drop the empty record so
		// the exclusive publication below can succeed.
		log.Printf("github auth: replacing empty owner file %s after verified claim", path)
		// Removed only if it is still the same empty regular file: a real
		// owner written meanwhile is never deleted.
		if err := ownerclaim.RemoveIfEmpty(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("claim github owner: %w", err)
		}
	}
	// A pin left beside an earlier owner record must not apply to this one.
	if err := ownerclaim.Remove(filepath.Join(m.stateDir, OwnerIDFileName)); err != nil {
		return fmt.Errorf("claim github owner: %w", err)
	}
	if err := ownerclaim.CreateOwner(path, login); err != nil {
		// A writer outside this manager may have won publication. Only
		// accept an existing record if it names this exact GitHub account.
		if errors.Is(err, os.ErrExist) {
			if cur, ok, readErr := m.readOwner(); readErr == nil && ok && cur.admits(login, id) {
				return nil
			}
		}
		return fmt.Errorf("claim github owner: %w", err)
	}
	// If this fails, the owner's next sign-in pins the ID.
	if err := m.pinOwnerLocked(login, id, true); err != nil {
		log.Printf("github auth: %v", err)
	}
	m.afterOwnerRecorded(login)
	return nil
}

// afterOwnerRecorded runs only once ownership is durable: it pins the App's
// binding to the new owner and then consumes the claim. Both are best effort
// because ownership is already final; a leftover claim or binding can only
// fail closed.
func (m *Manager) afterOwnerRecorded(login string) {
	if m.bindingDir != "" {
		_ = ownerclaim.WriteBinding(m.bindingDir, ownerclaim.Binding{Owner: login})
	}
	_ = ownerclaim.Remove(filepath.Join(m.stateDir, ownerclaim.FileName))
}

// pageHeaders hardens ownership pages against framing and caching.
func pageHeaders(w http.ResponseWriter, nonce string) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "strict-origin")
	policy := "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"
	if nonce != "" {
		policy += "; connect-src 'self'; script-src 'nonce-" + nonce + "'"
	}
	h.Set("Content-Security-Policy", policy)
}

func ownershipPage(w http.ResponseWriter, nonce, title, body string) {
	pageHeaders(w, nonce)
	fmt.Fprintf(w, `<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>%s</title>
<style>
:root{color-scheme:dark;background:#0b0f14;color:#e8edf3;font:16px/1.5 system-ui,sans-serif}
body{max-width:34rem;margin:3rem auto;padding:0 1rem}
main{background:#141a21;border:1px solid #2a323d;border-radius:12px;padding:1.25rem;overflow-wrap:anywhere}
h1{font-size:1.4rem;line-height:1.25;margin:0}
p:last-child{margin-bottom:0}
a{color:#58a6ff}
button{margin-top:.75rem}
:focus-visible{outline:2px solid #58a6ff;outline-offset:3px}
</style><body><main><h1>%s</h1>%s</main></body></html>`,
		html.EscapeString(title), html.EscapeString(title), body)
}

// signInProblem ends a browser sign-in that failed. It says what happened and
// how to go on; text must hold nothing secret.
func signInProblem(w http.ResponseWriter, status int, title, text string, pending loginState) {
	again := "/auth/github/login"
	if pending.setupReturn {
		again = "/auth/github/setup" // begins the same sign-in, back to the repositories
	}
	problemPage(w, status, title, text, `<a href="`+again+`">Sign in with GitHub again</a> or <a href="/">open the dashboard</a>.`)
}

// setupProblem does the same for a return from installing the App.
func setupProblem(w http.ResponseWriter, status int, title, text string) {
	problemPage(w, status, title, text, `<a href="`+repositoriesPage+`">Open your repositories</a>.`)
}

func problemPage(w http.ResponseWriter, status int, title, text, next string) {
	pageHeaders(w, "")
	w.WriteHeader(status)
	ownershipPage(w, "", title, "<p>"+html.EscapeString(text)+"</p><p>"+next+"</p>")
}

// sameOrigin rejects cross-site form posts. Browsers send Origin (and
// Sec-Fetch-Site) on them; a request carrying neither cannot come from a
// cross-site form, and still needs the CSRF token or admin key.
func (m *Manager) sameOrigin(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	own := auth.OriginOf(m.publicURL.String())
	return own != "" && auth.OriginOf(origin) == own
}

func (m *Manager) askOwnerConfirmation(w http.ResponseWriter, user githubUser, tokens oauthTokens, pending loginState) {
	login := user.Login
	id, err := randomToken(32)
	if err == nil {
		var csrf string
		if csrf, err = randomToken(24); err == nil {
			err = m.storeConfirmation(id, ownerConfirmation{login: login, userID: user.ID, tokens: tokens, state: pending, csrf: csrf, expiresAt: time.Now().Add(confirmTTL)})
			if err == nil {
				m.setScopedCookie(w, confirmCookie, id, int(confirmTTL.Seconds()), http.SameSiteStrictMode)
				ownershipPage(w, "", "Become the RunnerHub owner?", `
<p>You signed in to GitHub as <strong>@`+html.EscapeString(login)+`</strong>.</p>
<p>RunnerHub has no owner yet. Confirming makes <strong>@`+html.EscapeString(login)+`</strong> its permanent administrator. This cannot be undone from the browser.</p>
<form method="post" action="`+ConfirmPath+`">
  <input type="hidden" name="csrf" value="`+html.EscapeString(csrf)+`">
  <button type="submit">Sign in as @`+html.EscapeString(login)+` and become owner</button>
</form>
<p><a href="/">Cancel</a>. If that is not the account you expect, cancel and sign in to GitHub with the right one.</p>`)
				return
			}
		}
	}
	http.Error(w, "could not start ownership confirmation", http.StatusServiceUnavailable)
}

func (m *Manager) storeConfirmation(id string, c ownerConfirmation) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for k, v := range m.confirms {
		if !now.Before(v.expiresAt) {
			delete(m.confirms, k)
		}
	}
	if len(m.confirms) >= maxConfirms {
		return errors.New("too many pending ownership confirmations")
	}
	m.confirms[id] = c
	return nil
}

// ConfirmOwner completes a sign-in that would make the account the owner. It
// requires the confirmation cookie set to this browser, the page's CSRF token
// and a same-origin POST; the ownership policy is evaluated again before the
// owner is recorded.
func (m *Manager) ConfirmOwner(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !m.sameOrigin(r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "could not read the form", http.StatusBadRequest)
		return
	}
	cookie, err := r.Cookie(confirmCookie)
	if err != nil || cookie.Value == "" {
		http.Error(w, "no ownership confirmation is pending for this browser", http.StatusForbidden)
		return
	}
	m.mu.Lock()
	pending, ok := m.confirms[cookie.Value]
	valid := ok && time.Now().Before(pending.expiresAt) &&
		subtle.ConstantTimeCompare([]byte(r.PostForm.Get("csrf")), []byte(pending.csrf)) == 1
	if ok && (valid || !time.Now().Before(pending.expiresAt)) {
		delete(m.confirms, cookie.Value)
	}
	m.mu.Unlock()
	if !valid {
		http.Error(w, "ownership confirmation is invalid or expired; sign in again", http.StatusForbidden)
		return
	}
	m.clearScopedCookie(w, confirmCookie)
	if err := m.claimOwner(pending.login, pending.userID, m.claimCookie(r)); err != nil {
		http.Error(w, ownershipRefusal(err), http.StatusForbidden)
		return
	}
	m.finishLogin(w, r, session{Login: pending.login, UserID: pending.userID}, pending.tokens, pending.state)
}

// IssueClaim lets the holder of a RunnerHub admin key open a fresh ownership
// claim for the calling browser, the recovery path when the original claim
// expired or was lost. It never replaces an existing owner.
func (m *Manager) IssueClaim(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	authorize := m.authorizeAdmin
	m.mu.Unlock()
	if authorize == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	switch r.Method {
	case http.MethodGet:
		claimForm(w)
		return
	case http.MethodPost:
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !m.sameOrigin(r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	fields := strings.Fields(r.Header.Get("Authorization"))
	if len(r.Header.Values("Authorization")) != 1 || len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") || !authorize(fields[1]) {
		http.Error(w, "A valid RunnerHub admin key is required.", http.StatusForbidden)
		return
	}
	token, err := m.reissueClaim()
	if errors.Is(err, errAlreadyOwned) {
		http.Error(w, "RunnerHub already has an owner.", http.StatusConflict)
		return
	}
	if err != nil {
		http.Error(w, "Could not issue an ownership claim.", http.StatusInternalServerError)
		return
	}
	m.setScopedCookie(w, ownerclaim.CookieName, token, int(ownerclaim.Window.Seconds()), http.SameSiteLaxMode)
	w.WriteHeader(http.StatusOK)
}

var errAlreadyOwned = errors.New("runnerhub already has an owner")

func (m *Manager) reissueClaim() (string, error) {
	m.ownershipMu.Lock()
	defer m.ownershipMu.Unlock()
	unlock, err := ownerclaim.Lock(m.stateDir)
	if err != nil {
		return "", fmt.Errorf("lock github owner state: %w", err)
	}
	defer unlock()

	if _, ok, err := m.readOwner(); errors.Is(err, errOwnerEmpty) {
		// The admin key is already verified. An empty owner file records
		// nobody, so reissuing is safe; sign-in still needs the claim.
		log.Printf("github auth: owner file %s is empty; treating as unowned for admin claim reissue", filepath.Join(m.stateDir, OwnerFileName))
	} else if err != nil {
		return "", err
	} else if ok {
		return "", errAlreadyOwned
	}
	token, rec, err := ownerclaim.New(time.Now())
	if err != nil {
		return "", err
	}
	// Recovery may replace a missing marker, but must never relax a
	// verified account binding or overwrite an unreadable one.
	if m.bindingDir != "" {
		_, bound, err := ownerclaim.ReadBinding(m.bindingDir)
		if err != nil {
			return "", err
		}
		if !bound {
			if err := ownerclaim.WriteBinding(m.bindingDir, ownerclaim.Binding{Claim: true}); err != nil {
				return "", err
			}
		}
	}
	if err := ownerclaim.Write(filepath.Join(m.stateDir, ownerclaim.FileName), rec); err != nil {
		return "", err
	}
	return token, nil
}

func claimForm(w http.ResponseWriter) {
	nonce, err := randomToken(24)
	if err != nil {
		http.Error(w, "Could not load ownership recovery.", http.StatusServiceUnavailable)
		return
	}
	ownershipPage(w, nonce, "Claim ownership with the admin key", `
<p>Use this when RunnerHub has no owner yet: you created the GitHub App by hand without setting <code>RUNNERHUB_GITHUB_OWNER</code>, or the setup claim expired or was lost. If the App is bound to a GitHub account, only that account can become owner.</p>
<form method="post" action="`+ClaimPath+`">
  <label>Admin key <input id="key" type="password" autocomplete="off" required></label>
  <button type="submit" disabled>Issue claim to this browser</button>
</form>
<noscript>Enable JavaScript to send the key in the authorization header.</noscript>
<p role="status"></p>
<p hidden id="next"><a href="/auth/github/login">Sign in with GitHub</a> from this browser within one hour and confirm the account.</p>
<script nonce="`+nonce+`">
const form = document.querySelector("form");
const button = form.querySelector("button");
const key = document.getElementById("key");
const message = document.querySelector('[role="status"]');
form.addEventListener("submit", async event => {
  event.preventDefault();
  button.disabled = true;
  message.textContent = "Requesting a claim…";
  const authorization = "Bearer " + key.value.trim();
  key.value = "";
  try {
    const response = await fetch(form.action, {
      method: "POST", mode: "same-origin", redirect: "error",
      headers: {Authorization: authorization}
    });
    if (response.ok) {
      form.hidden = true;
      message.textContent = "Ownership claim issued.";
      document.getElementById("next").hidden = false;
    } else {
      message.textContent = await response.text();
    }
  } catch {
    message.textContent = "Could not reach RunnerHub. Please try again.";
  } finally {
    button.disabled = false;
  }
});
button.disabled = false;
</script>`)
}
