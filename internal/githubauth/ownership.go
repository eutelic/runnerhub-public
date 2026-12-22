package githubauth

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"html"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/ownerclaim"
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
var errOwnerEmpty = errors.New("read github owner state: owner record is empty; an administrator must reissue a claim at /auth/github/claim (or delete the empty github-owner file)")

// readOwner returns the recorded owner, if any. An empty file returns
// errOwnerEmpty so callers fail closed unless they handle recovery.
func (m *Manager) readOwner() (string, bool, error) {
	raw, err := ownerclaim.ReadRegular(filepath.Join(m.stateDir, OwnerFileName))
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read github owner state: %w", err)
	}
	owner := strings.TrimSpace(string(raw))
	if owner == "" {
		return "", false, errOwnerEmpty
	}
	return owner, true, nil
}

// ownershipFor decides, without changing anything, whether login may sign in.
// grant is true when login would newly become owner and needs confirmation.
func (m *Manager) ownershipFor(login, claimToken string) (grant bool, err error) {
	m.ownershipMu.Lock()
	defer m.ownershipMu.Unlock()
	unlock, err := ownerclaim.Lock(m.stateDir)
	if err != nil {
		return false, fmt.Errorf("lock github owner state: %w", err)
	}
	defer unlock()
	return m.ownershipForLocked(login, claimToken)
}

func (m *Manager) ownershipForLocked(login, claimToken string) (bool, error) {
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
		if strings.EqualFold(cur, login) {
			return false, nil
		}
		return false, fmt.Errorf("runnerhub is owned by github user %s", cur)
	}
	return true, m.mayClaim(login, claimToken, time.Now())
}

// mayClaim applies the ownership policy when no owner is recorded; any doubt
// fails closed. A dashboard-created App's binding (kept with its credentials,
// so it survives loss of the auth state) names the only account, or requires
// the claim token, that can become owner. An operator-configured App has no
// binding and keeps first-sign-in ownership.
func (m *Manager) mayClaim(login, claimToken string, now time.Time) error {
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
	return nil
}

// claimOwner durably records login as owner. An existing owner is final. The
// owner record is persisted before the claim is consumed, so a crash cannot
// leave neither.
func (m *Manager) claimOwner(login, claimToken string) error {
	m.ownershipMu.Lock()
	defer m.ownershipMu.Unlock()
	unlock, err := ownerclaim.Lock(m.stateDir)
	if err != nil {
		return fmt.Errorf("lock github owner state: %w", err)
	}
	defer unlock()

	grant, err := m.ownershipForLocked(login, claimToken)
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
	if err := ownerclaim.CreateOwner(path, login); err != nil {
		// A writer outside this manager may have won publication. Only
		// accept an existing record if it names this exact GitHub account.
		if errors.Is(err, os.ErrExist) {
			if cur, ok, readErr := m.readOwner(); readErr == nil && ok && strings.EqualFold(cur, login) {
				return nil
			}
		}
		return fmt.Errorf("claim github owner: %w", err)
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
<body style="font:16px/1.5 system-ui,sans-serif;max-width:34rem;margin:3rem auto;padding:0 1rem"><h1>%s</h1>%s</body></html>`,
		html.EscapeString(title), html.EscapeString(title), body)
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
	return strings.EqualFold(strings.TrimRight(origin, "/"), m.publicURL.Scheme+"://"+m.publicURL.Host)
}

func (m *Manager) askOwnerConfirmation(w http.ResponseWriter, login string, tokens oauthTokens, pending loginState) {
	id, err := randomToken(32)
	if err == nil {
		var csrf string
		if csrf, err = randomToken(24); err == nil {
			err = m.storeConfirmation(id, ownerConfirmation{login: login, tokens: tokens, state: pending, csrf: csrf, expiresAt: time.Now().Add(confirmTTL)})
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
	if err := m.claimOwner(pending.login, m.claimCookie(r)); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	m.finishLogin(w, r, pending.login, pending.tokens, pending.state)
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
	ownershipPage(w, nonce, "Reissue the ownership claim", `
<p>Use this when the setup claim expired or was lost. If the App is bound to a GitHub account, only that account can become owner.</p>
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
