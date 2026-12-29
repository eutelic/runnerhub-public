package githubappsetup

import (
	"crypto/subtle"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/ownerclaim"
)

const (
	// ConfirmPath receives the user's decision about a personal App's owner.
	ConfirmPath = "/setup/github-app/confirm"
	confirmTTL  = 10 * time.Minute
)

// confirmation is a converted personal App waiting for the browser that
// started its setup to accept the App's owner as RunnerHub's administrator.
// The credentials are held in memory only: they must not reach a page, a log
// or the disk before that.
type confirmation struct {
	expires time.Time
	csrf    string
	setup   pendingSetup
	creds   Credentials
}

// askToConfirm holds creds and asks whether their owner is the right one.
func (m *Manager) askToConfirm(w http.ResponseWriter, creds Credentials, setup pendingSetup) {
	id, err := randomHex(16)
	csrf, csrfErr := randomHex(32)
	if err != nil || csrfErr != nil || !m.holdConfirmation(id, confirmation{csrf: csrf, setup: setup, creds: creds}) {
		m.setBrowserCookie(w, "", 0)
		m.page(w, http.StatusServiceUnavailable, "Could not finish setup",
			`<p>RunnerHub cannot hold another App for confirmation right now.</p>`+m.startOver())
		return
	}
	// Outlive the confirmation even if the setup took most of its hour.
	m.setBrowserCookie(w, setup.browser, confirmTTL)
	effect := `This account will become RunnerHub's administrator.`
	if cur := m.existingOwner(); cur != "" {
		effect = `RunnerHub already has an administrator, @` + htmlEscape(cur) + `, and that does not change.`
	}
	m.page(w, http.StatusOK, "Is this your GitHub account?", `
<p>GitHub created the App <strong>`+htmlEscape(creds.Slug)+`</strong> on <strong>@`+htmlEscape(creds.Owner)+`</strong>. `+effect+`</p>
<p>If you don't recognize this account, or meant to use another one, cancel.</p>
<form method="post" action="`+ConfirmPath+`">
  <input type="hidden" name="id" value="`+id+`">
  <input type="hidden" name="csrf" value="`+csrf+`">
  <button type="submit" name="decision" value="confirm">Confirm @`+htmlEscape(creds.Owner)+`</button>
  <button type="submit" name="decision" value="cancel" style="background:#6e7781">Cancel</button>
</form>
<p class="muted">Confirm within 10 minutes. Nothing is saved until you do.</p>`)
}

// confirm handles the answer. Anything but an explicit "confirm" cancels.
func (m *Manager) confirm(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	var c confirmation
	ok := false
	if cookie, err := r.Cookie(stateCookie); err == nil && r.ParseForm() == nil {
		c, ok = m.takeConfirmation(r.PostForm.Get("id"), cookie.Value, r.PostForm.Get("csrf"))
	}
	if !ok {
		m.page(w, http.StatusBadRequest, "Confirmation expired",
			`<p>This confirmation is invalid, expired or was already used, so RunnerHub saved nothing for it.</p>`+m.startOver())
		return
	}
	m.setBrowserCookie(w, "", 0)
	if r.PostForm.Get("decision") != "confirm" {
		m.page(w, http.StatusOK, "Setup canceled", `<p>RunnerHub did not save the App <strong>`+htmlEscape(c.creds.Slug)+`</strong>.</p>`+m.startOver())
		return
	}
	m.finishSetup(w, c.creds, c.setup)
}

// startOver tells the user how to clean up an App RunnerHub did not keep.
func (m *Manager) startOver() string {
	return `<p>If the App is on your account, <a href="` + htmlEscape(m.webURL+"/settings/apps") + `">delete it on GitHub</a>. Then open your setup link again, or <a href="` + SetupPath + `">start again</a> with the admin key.</p>`
}

func (m *Manager) holdConfirmation(id string, c confirmation) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dropStale("")
	if m.done || m.attempts(c.setup.link) >= maxPending {
		return false
	}
	c.expires = m.cfg.Now().Add(confirmTTL)
	m.confirms[id] = c
	// Forget the credentials on time even if no further request arrives.
	time.AfterFunc(confirmTTL+time.Second, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.confirms, id)
	})
	return true
}

// takeConfirmation returns a held App once, to the browser that started its
// setup and only from the page RunnerHub showed it. A wrong guess leaves it.
func (m *Manager) takeConfirmation(id, browser, csrf string) (confirmation, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dropStale("")
	c, ok := m.confirms[id]
	if !ok || !sameSecret(c.setup.browser, browser) || !sameSecret(c.csrf, csrf) {
		return confirmation{}, false
	}
	delete(m.confirms, id)
	return c, true
}

// sameSecret compares in constant time and never matches an empty secret.
func sameSecret(want, got string) bool {
	return want != "" && subtle.ConstantTimeCompare([]byte(want), []byte(got)) == 1
}

// dropStale forgets expired attempts and, when link is the current setup
// link, every attempt an earlier link started. m.mu must be held.
func (m *Manager) dropStale(link string) {
	now := m.cfg.Now()
	stale := func(expires time.Time, started pendingSetup) bool {
		return now.After(expires) || (link != "" && started.link != "" && started.link != link)
	}
	for state, p := range m.pending {
		if stale(p.expires, p) {
			delete(m.pending, state)
		}
	}
	for id, c := range m.confirms {
		if stale(c.expires, c.setup) {
			delete(m.confirms, id)
		}
	}
}

// attempts counts the unfinished setups started with link, or with the admin
// key if link is empty. Counting them apart keeps a leaked link from using up
// the admin key's attempts. m.mu must be held.
func (m *Manager) attempts(link string) int {
	n := 0
	for _, p := range m.pending {
		if p.link == link {
			n++
		}
	}
	for _, c := range m.confirms {
		if c.setup.link == link {
			n++
		}
	}
	return n
}

// setBrowserCookie stores the secret that ties a setup to this browser. It is
// never sent to GitHub, unlike the state.
func (m *Manager) setBrowserCookie(w http.ResponseWriter, value string, ttl time.Duration) {
	maxAge := int(ttl.Seconds())
	if value == "" {
		maxAge = -1
	}
	http.SetCookie(w, &http.Cookie{
		Name: stateCookie, Value: value, Path: SetupPath, MaxAge: maxAge,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: strings.HasPrefix(m.cfg.PublicURL, "https://"),
	})
}

// reserved reports whether only cfg.Owner may become owner.
func (m *Manager) reserved() bool { return m.cfg.Owner != "" && m.existingOwner() == "" }

// existingOwner returns the owner a save would keep. An owner left by a setup
// that crashed before saving does not count, as in recordOwner.
func (m *Manager) existingOwner() string {
	if m.cfg.OwnerFile == "" {
		return ""
	}
	if _, err := os.Lstat(filepath.Join(m.cfg.Dir, ownerPending)); err == nil {
		return ""
	}
	raw, err := ownerclaim.ReadRegular(m.cfg.OwnerFile)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}
