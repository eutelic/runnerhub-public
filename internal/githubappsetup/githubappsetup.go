// Package githubappsetup creates RunnerHub's GitHub App from the dashboard
// using GitHub's App manifest flow, and stores the resulting credentials.
//
// Flow:
//  1. An administrator opens /setup/github-app with a one-time setup link
//     printed by "runnerhubd setup-link" (see setuplink.go), or proves they
//     hold the RunnerHub admin key.
//  2. RunnerHub posts a pre-filled App manifest to GitHub with a single-use
//     state value. A separate secret, kept in a cookie and never sent to
//     GitHub, ties the setup to this browser.
//  3. The user clicks "Create" on GitHub. GitHub redirects back with a
//     temporary code.
//  4. RunnerHub exchanges the code for the App's ID, client ID, client
//     secret and private key.
//  5. For a personal App, the user confirms the account that owns it, which
//     becomes RunnerHub's administrator (see confirm.go).
//  6. RunnerHub writes the credentials to Dir.
//
// Credentials configured through the environment always take precedence. The
// setup endpoints refuse to run once any App is configured.
package githubappsetup

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/eutelic/runnerhub/internal/ownerclaim"
)

const (
	appFile      = "app.json"
	keyFile      = "private-key.pem"
	stateTTL     = time.Hour
	stateCookie  = "runnerhub_app_setup"
	maxPending   = 16
	SetupPath    = "/setup/github-app"
	CallbackPath = "/setup/github-app/callback"
	lockFile     = ".setup.lock"
	// ownerPending marks an owner file this setup created whose App save has
	// not finished; a later setup removes that owner before recording its own.
	ownerPending = ".owner-pending"
)

// Credentials are the values RunnerHub needs from its GitHub App.
type Credentials struct {
	AppID        int64     `json:"app_id"`
	Slug         string    `json:"slug"`
	ClientID     string    `json:"client_id"`
	ClientSecret string    `json:"client_secret"`
	HTMLURL      string    `json:"html_url,omitempty"`
	Owner        string    `json:"owner,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	PrivateKey   []byte    `json:"-"`
}

func (c Credentials) validate() error {
	switch {
	case c.AppID <= 0:
		return errors.New("app id is missing")
	case strings.TrimSpace(c.Slug) == "":
		return errors.New("app slug is missing")
	case strings.TrimSpace(c.ClientID) == "":
		return errors.New("client id is missing")
	case strings.TrimSpace(c.ClientSecret) == "":
		return errors.New("client secret is missing")
	case !bytes.Contains(c.PrivateKey, []byte("PRIVATE KEY-----")):
		return errors.New("private key is missing or not PEM")
	}
	return nil
}

// Load reads credentials saved by a previous setup. ok is false when none
// have been saved yet.
func Load(dir string) (creds Credentials, ok bool, err error) {
	appPath, pemPath := filepath.Join(dir, appFile), filepath.Join(dir, keyFile)
	raw, err := readRegular(appPath)
	if errors.Is(err, os.ErrNotExist) {
		return Credentials{}, false, nil
	}
	if err != nil {
		return Credentials{}, false, err
	}
	if err := json.Unmarshal(raw, &creds); err != nil {
		return Credentials{}, false, fmt.Errorf("parse %s: %w", appPath, err)
	}
	if creds.PrivateKey, err = readRegular(pemPath); err != nil {
		return Credentials{}, false, err
	}
	if err := creds.validate(); err != nil {
		return Credentials{}, false, fmt.Errorf("saved GitHub App in %s is incomplete: %w", dir, err)
	}
	return creds, true, nil
}

func readRegular(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s must be a regular file", path)
	}
	return os.ReadFile(path) // #nosec G304 -- path is under the configured credential directory.
}

// Save writes credentials atomically with owner-only permissions. The key is
// written first, so app.json appearing marks a complete set.
func Save(dir string, c Credentials) error {
	if err := c.validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := writeAtomic(dir, keyFile, c.PrivateKey); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(dir, appFile, append(raw, '\n'))
}

func writeAtomic(dir, name string, data []byte) error {
	target := filepath.Join(dir, name)
	if info, err := os.Lstat(target); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("%s must be a regular file", target)
	}
	tmp, err := os.CreateTemp(dir, "."+name+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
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
	if err := os.Rename(tmp.Name(), target); err != nil {
		return err
	}
	return syncDir(dir)
}

// syncDir makes a rename or create in dir durable across power loss.
func syncDir(dir string) error {
	d, err := os.Open(dir) // #nosec G304 -- configured credential directory.
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil && !errors.Is(err, os.ErrInvalid) {
		return err
	}
	return nil
}

// Config controls a setup Manager.
type Config struct {
	// Dir receives app.json and private-key.pem.
	Dir string
	// PublicURL is the browser-facing RunnerHub URL.
	PublicURL string
	// APIURL is the GitHub REST API base; the web URL is derived from it.
	APIURL string
	// Authorize reports whether the presented key is a RunnerHub admin key,
	// the fallback for a one-time setup link. It is never given an empty key.
	Authorize func(adminKey string) bool
	// OwnerFile is githubauth's owner record. For a personal App, setup writes
	// the login GitHub reports as the App's owner there (unless an owner
	// already exists), so only that account can sign in as owner afterwards.
	OwnerFile string
	// Owner is the only GitHub login that may become owner while none is
	// recorded; see ownerclaim.ConfiguredOwner. Empty adds no restriction.
	Owner string
	// OnConfigured runs after credentials are saved, e.g. to restart.
	OnConfigured func()
	HTTPClient   *http.Client
	Now          func() time.Time
}

// Manager serves the setup pages. It is safe for concurrent use.
type Manager struct {
	cfg     Config
	webURL  string
	mu      sync.Mutex
	pending map[string]pendingSetup
	// confirms holds personal Apps waiting for confirmation, by random ID.
	confirms map[string]confirmation
	done     bool
}

type pendingSetup struct {
	expires time.Time
	// owner is set for a personal App once GitHub has said who owns it.
	owner string
	org   string
	// link is the hash of the setup link that started this setup, if one did.
	link string
	// browser is the secret in the cookie of the browser that started it.
	browser string
}

func New(c Config) (*Manager, error) {
	if c.Dir == "" || c.Authorize == nil {
		return nil, errors.New("github app setup requires a credential directory and an authorizer")
	}
	pub, err := parsePublicURL(c.PublicURL)
	if err != nil {
		return nil, err
	}
	c.PublicURL = pub
	if c.APIURL == "" {
		c.APIURL = "https://api.github.com"
	}
	if err := requireSecureAPI(c.APIURL); err != nil {
		return nil, err
	}
	web, err := webURLFromAPI(c.APIURL)
	if err == nil && web != "https://github.com" && !loopbackURL(c.APIURL) {
		// Browser sign-in (githubauth) talks to github.com only, so an App
		// created on GitHub Enterprise Server here could not sign anyone in.
		err = errors.New("dashboard GitHub App setup supports github.com only; configure a GitHub Enterprise Server App through the environment")
	}
	if err != nil {
		return nil, err
	}
	if c.HTTPClient == nil {
		// Never follow redirects: the one-time conversion code must only go
		// to the validated API URL, never to a downgraded or other host.
		c.HTTPClient = &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return &Manager{cfg: c, webURL: web, pending: map[string]pendingSetup{}, confirms: map[string]confirmation{}}, nil
}

// parsePublicURL validates RUNNERHUB_PUBLIC_URL and drops trailing slashes.
func parsePublicURL(raw string) (string, error) {
	pub, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || (pub.Scheme != "http" && pub.Scheme != "https") || pub.Host == "" {
		return "", errors.New("github app setup requires an absolute http(s) RUNNERHUB_PUBLIC_URL")
	}
	return pub.String(), nil
}

// requireSecureAPI matches the runtime GitHub client: HTTPS, or HTTP only on
// loopback for tests. Setup must not save an App the control plane would
// then refuse to use, nor send the conversion code in plaintext.
func requireSecureAPI(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid GitHub API URL %q", raw)
	}
	if u.Scheme == "https" {
		return nil
	}
	if u.Scheme == "http" && loopbackURL(raw) {
		return nil
	}
	return errors.New("github API URL must use https; http is allowed only for loopback tests")
}

func loopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

// webURLFromAPI maps https://api.github.com to https://github.com and a GHES
// https://host/api/v3 to https://host.
func webURLFromAPI(api string) (string, error) {
	u, err := url.Parse(strings.TrimRight(api, "/"))
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid GitHub API URL %q", api)
	}
	if strings.EqualFold(u.Host, "api.github.com") {
		return "https://github.com", nil
	}
	u.Path = strings.TrimSuffix(u.Path, "/api/v3")
	return strings.TrimRight(u.String(), "/"), nil
}

// ownerPattern accepts GitHub logins, including Enterprise Managed User
// logins (handle_shortcode), which may contain underscores.
var ownerPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,99}$`)

var orgPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?$`)

// Manifest returns the App manifest RunnerHub asks GitHub to create. members
// adds the organization permission Members: read, which sign-in grants for
// organizations and teams need.
func (m *Manager) Manifest(name string, members bool) map[string]any {
	permissions := map[string]string{
		"administration": "write",
		"actions":        "read",
		"pull_requests":  "read",
		"metadata":       "read",
		// Needed for organization runner groups and org-level scale
		// sets; ignored when the App is installed on a personal account.
		"organization_self_hosted_runners": "write",
	}
	if members {
		permissions["members"] = "read"
	}
	return map[string]any{
		"name":          name,
		"url":           m.cfg.PublicURL,
		"description":   "Runs GitHub Actions jobs on your own machines through RunnerHub.",
		"redirect_url":  m.cfg.PublicURL + CallbackPath,
		"callback_urls": []string{m.cfg.PublicURL + "/auth/github/callback"},
		"setup_url":     m.cfg.PublicURL + "/auth/github/setup",
		// Return to RunnerHub after the App is installed or its repository
		// selection changes, so newly granted repositories appear.
		"setup_on_update": true,
		"public":          false,
		// No hook_attributes: RunnerHub takes no webhooks, and GitHub refuses
		// the whole manifest if a webhook URL names localhost, even inactive.
		"default_permissions": permissions,
		"default_events":      []string{},
	}
}

func (m *Manager) configured() bool {
	m.mu.Lock()
	done := m.done
	m.mu.Unlock()
	if done {
		return true
	}
	_, ok, err := Load(m.cfg.Dir)
	return ok || err != nil
}

// ServeHTTP handles SetupPath (GET form, POST start) and CallbackPath.
func (m *Manager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if m.configured() {
		m.page(w, http.StatusConflict, "GitHub is already connected",
			`<p>This RunnerHub already has a GitHub App. <a href="/">Open the dashboard</a>.</p>`)
		return
	}
	switch {
	case r.URL.Path == SetupPath && r.Method == http.MethodGet:
		m.form(w, formState{})
	case r.URL.Path == SetupPath && r.Method == http.MethodPost:
		m.start(w, r)
	case r.URL.Path == CallbackPath && r.Method == http.MethodGet:
		m.callback(w, r)
	case r.URL.Path == ConfirmPath && r.Method == http.MethodPost:
		m.confirm(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (m *Manager) start(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	if err := r.ParseForm(); err != nil {
		m.form(w, formState{problem: "Could not read the form."})
		return
	}
	state := formState{account: r.PostForm.Get("account"), org: strings.TrimSpace(r.PostForm.Get("org")), members: r.PostForm.Get("members") != ""}
	link, problem := m.authorizeStart(r.PostForm)
	if problem != "" {
		state.adminKey = r.PostForm.Get("admin_key") != ""
		state.problem = problem
		m.form(w, state)
		return
	}
	if link != "" {
		state.token = strings.TrimSpace(r.PostForm.Get("setup_token"))
	} else {
		state.adminKey = true
	}
	org, problem := parseAccount(r.PostForm)
	var members bool
	if problem == "" {
		members, problem = parseMembers(r.PostForm, org)
	}
	if problem == "" {
		problem = m.beginSetup(w, org, link, members)
	}
	if problem != "" {
		state.problem = problem
		m.form(w, state)
	}
}

// beginSetup records a pending setup and sends the browser to GitHub. It
// writes nothing if it returns a problem.
func (m *Manager) beginSetup(w http.ResponseWriter, org, link string, members bool) (problem string) {
	if m.saveInProgress() {
		return "Another setup is saving a GitHub App right now. Wait a minute, then reload."
	}
	state, err := randomHex(24)
	if err != nil {
		return "Could not generate a setup token."
	}
	browser, err := randomHex(32)
	if err != nil {
		return "Could not generate a setup token."
	}
	suffix, err := randomHex(3)
	if err != nil {
		return "Could not generate a setup token."
	}
	m.mu.Lock()
	// Check again under the lock, so that a start with a replaced link cannot
	// drop the attempts of the link that replaced it.
	if link != "" && !m.setupLinkCurrent(link) {
		m.mu.Unlock()
		return "This setup link was replaced by a newer one."
	}
	m.dropStale(link)
	if m.attempts(link) >= maxPending {
		m.mu.Unlock()
		return "Too many setup attempts are in progress. Print a new setup link, or try again in an hour."
	}
	m.pending[state] = pendingSetup{expires: m.cfg.Now().Add(stateTTL), org: org, link: link, browser: browser}
	m.mu.Unlock()

	manifest, err := json.Marshal(m.Manifest("RunnerHub "+suffix, members))
	if err != nil {
		return "Could not build the App manifest."
	}
	target := m.webURL + "/settings/apps/new"
	if org != "" {
		target = m.webURL + "/organizations/" + url.PathEscape(org) + "/settings/apps/new"
	}
	target += "?state=" + url.QueryEscape(state)
	m.setBrowserCookie(w, browser, stateTTL)
	m.page(w, http.StatusOK, "Opening GitHub…", `
<form id="manifest" method="post" action="`+htmlEscape(target)+`">
  <input type="hidden" name="manifest" value="`+htmlEscape(string(manifest))+`">
  <p>Taking you to GitHub to create the App. If nothing happens, click the button.</p>
  <button type="submit">Continue to GitHub</button>
</form>
<script>document.getElementById('manifest').submit()</script>`)
	return ""
}

func (m *Manager) callback(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	code := r.URL.Query().Get("code")
	cookie, err := r.Cookie(stateCookie)
	var pending pendingSetup
	ok := false
	if state != "" && code != "" && err == nil {
		pending, ok = m.consume(state, cookie.Value)
	}
	if !ok {
		m.page(w, http.StatusBadRequest, "Setup link expired",
			`<p>This setup link is invalid, expired or was already used. <a href="`+SetupPath+`">Start again</a>.</p>`)
		return
	}
	m.setBrowserCookie(w, "", 0)
	if pending.link != "" && !m.setupLinkCurrent(pending.link) {
		// Printing a new link also stops setups the old one started, in case
		// it reached someone else.
		m.page(w, http.StatusConflict, "This setup link was replaced",
			`<p>A newer setup link was printed after this setup started, or the link is no longer valid. If GitHub shows a new App under your Developer settings, delete it, then open the newest link.</p>`)
		return
	}
	creds, ownerType, err := m.convert(r.Context(), code)
	if err != nil {
		m.page(w, http.StatusBadGateway, "GitHub did not finish creating the App",
			`<p>`+htmlEscape(err.Error())+`</p><p>If GitHub shows a new App under your Developer settings, delete it. Then open your setup link again (it works until it expires) or <a href="`+SetupPath+`">start again</a> with the admin key.</p>`)
		return
	}
	if !m.validateAppOwner(w, pending, creds, ownerType) {
		return
	}
	if pending.org == "" {
		// GitHub, not the user, says who owns the App: the login comes from its
		// API over a verified connection, and validateAppOwner has checked that
		// it is a user account. The state is single use and tied to a secret in
		// the browser that presented the setup link or admin key, so no other
		// browser gets here. That does not prove the code is for the App this
		// browser created: someone who saw the state could send this browser
		// back with the code of an App of their own. So nothing is saved until
		// the user confirms the owner. An organization App needs no such step,
		// because its owner must match the name chosen at the start.
		pending.owner = creds.Owner
		if m.reserved() && !strings.EqualFold(creds.Owner, m.cfg.Owner) {
			m.page(w, http.StatusForbidden, "This RunnerHub is reserved for another account",
				`<p>GitHub created the App <strong>`+htmlEscape(creds.Slug)+`</strong> on <strong>@`+htmlEscape(creds.Owner)+`</strong>, but this RunnerHub is reserved for another GitHub account. RunnerHub did not save the App.</p>
<ol>
  <li>If the App is on your account, <a href="`+htmlEscape(m.webURL+"/settings/apps")+`">delete it on GitHub</a>.</li>
  <li>Sign in to GitHub with the right account.</li>
  <li>Open your setup link again, or <a href="`+SetupPath+`">start again</a> with the admin key.</li>
</ol>
<p class="muted">If you run this server and the reserved account is wrong, correct <code>RUNNERHUB_GITHUB_OWNER</code> in its settings and start RunnerHub again with them.</p>`)
			return
		}
		m.askToConfirm(w, creds, pending)
		return
	}
	m.finishSetup(w, creds, pending)
}

func (m *Manager) validateAppOwner(w http.ResponseWriter, pending pendingSetup, creds Credentials, ownerType string) bool {
	if pending.org != "" {
		if !strings.EqualFold(creds.Owner, pending.org) || (ownerType != "" && !strings.EqualFold(ownerType, "Organization")) {
			m.page(w, http.StatusConflict, "The App was created on a different organization",
				`<p>GitHub created the App on @`+htmlEscape(creds.Owner)+`, but setup was started for organization @`+htmlEscape(pending.org)+`. Delete that App in GitHub's Developer settings, then <a href="`+SetupPath+`">start again</a>.</p>`)
			return false
		}
		return true
	}
	// The recorded owner comes from this answer, so an unknown account type is
	// refused rather than assumed to be a user.
	if !strings.EqualFold(ownerType, "User") || !ownerPattern.MatchString(creds.Owner) {
		m.page(w, http.StatusConflict, "The App was not created on a personal account",
			`<p>GitHub created the App on @`+htmlEscape(creds.Owner)+`, which it does not report as a personal account, but setup was started for one. Delete that App in GitHub's Developer settings, then <a href="`+SetupPath+`">start again</a> and choose “An organization” if that is what you want.</p>`)
		return false
	}
	return true
}

func (m *Manager) finishSetup(w http.ResponseWriter, creds Credentials, pending pendingSetup) {
	var claimToken string
	var claim *ownerclaim.Record
	if pending.org != "" {
		// GitHub does not say which org member created the App, so ownership
		// is bound to this browser's first authenticated GitHub sign-in
		// instead of a typed username (see package ownerclaim).
		token, rec, err := ownerclaim.New(m.cfg.Now())
		if err != nil {
			m.page(w, http.StatusInternalServerError, "Could not save the GitHub App", `<p>Could not generate an ownership claim.</p>`)
			return
		}
		claimToken, claim = token, &rec
	}
	status, claimed, err := m.persist(creds, pending, claim)
	if err != nil {
		title := "Could not save the GitHub App"
		next := m.startOver()
		if status == http.StatusConflict {
			title = "GitHub is already connected"
			next = `<p>If GitHub shows a new App you just created, delete it. <a href="/">Open the dashboard</a>.</p>`
		}
		m.page(w, status, title, `<p>`+htmlEscape(err.Error())+`</p>`+next)
		return
	}
	next := m.ownerInstructions(pending, claimed)
	if claimed {
		http.SetCookie(w, &http.Cookie{
			Name: ownerclaim.CookieName, Value: claimToken, Path: ownerclaim.CookiePath,
			MaxAge: int(ownerclaim.Window.Seconds()), HttpOnly: true, SameSite: http.SameSiteLaxMode,
			Secure: strings.HasPrefix(m.cfg.PublicURL, "https://"),
		})
	}
	// GitHub's own page for choosing repositories. The slug comes from GitHub's
	// conversion response, never from this request. GitHub returns the browser
	// to the App's Setup URL, which starts the sign-in.
	install := m.webURL + "/apps/" + url.PathEscape(strings.TrimSpace(creds.Slug)) + "/installations/new"
	m.page(w, http.StatusOK, "GitHub App created", `
<p>RunnerHub created the App <strong>`+htmlEscape(creds.Slug)+`</strong> and is restarting to use it. Taking you to GitHub to choose repositories.</p>
<p>`+connectNotice+`</p>
<p><a id="continue" href="`+htmlEscape(install)+`">Choose repositories on GitHub</a></p>
<p>After you install the App, GitHub sends you back to RunnerHub. There, `+next+`.</p>
<p class="muted">If RunnerHub does not load when you return, it may still be restarting. Wait a few seconds and reload the page.</p>
<script>setTimeout(function(){location.href=document.getElementById('continue').href},4000)</script>`)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	if m.cfg.OnConfigured != nil {
		go m.cfg.OnConfigured()
	}
}

// ownerInstructions states who can actually become the administrator, which
// is the recorded owner when one already existed (an existing owner is never
// replaced), not whatever was entered during setup.
func (m *Manager) ownerInstructions(pending pendingSetup, claimed bool) string {
	if m.cfg.OwnerFile != "" {
		if raw, err := os.ReadFile(m.cfg.OwnerFile); err == nil {
			if cur := strings.TrimSpace(string(raw)); cur != "" {
				note := ""
				if pending.org == "" && !strings.EqualFold(cur, pending.owner) {
					note = " (RunnerHub already had an owner; the account that created the App was not recorded)"
				} else if pending.org != "" {
					note = " (RunnerHub already had an owner, so no new ownership claim was opened)"
				}
				return `sign in with GitHub as the existing owner @` + htmlEscape(cur) + note
			}
		}
	}
	if pending.org != "" {
		if claimed && m.cfg.Owner != "" {
			return `sign in with GitHub as @` + htmlEscape(m.cfg.Owner) + ` <strong>from this browser within an hour</strong> and confirm; this RunnerHub is reserved for that account`
		}
		if claimed {
			return `sign in with GitHub <strong>from this browser within an hour</strong>; the first account to sign in from it and confirm becomes RunnerHub's administrator (other browsers cannot claim ownership)`
		}
		return `sign in with GitHub`
	}
	return `sign in with GitHub as @` + htmlEscape(pending.owner)
}

// persist saves creds exactly once. An advisory lock on a file in the
// credential directory serialises control processes that share it (the
// kernel releases it if a process dies), and the configured check is
// repeated under that lock. It also records the setup's owner as RunnerHub's
// GitHub owner unless one already exists.
func (m *Manager) persist(creds Credentials, setup pendingSetup, claim *ownerclaim.Record) (status int, claimed bool, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.done {
		return http.StatusConflict, false, errors.New("this RunnerHub already has a GitHub App")
	}
	if err := os.MkdirAll(m.cfg.Dir, 0o700); err != nil {
		return http.StatusInternalServerError, false, err
	}
	unlock, err := waitLock(m.cfg.Dir)
	if errors.Is(err, errLocked) {
		return http.StatusConflict, false, errors.New("another setup is saving a GitHub App right now")
	}
	if err != nil {
		return http.StatusInternalServerError, false, err
	}
	defer unlock()
	if _, ok, err := Load(m.cfg.Dir); ok || err != nil {
		return http.StatusConflict, false, errors.New("this RunnerHub already has a GitHub App")
	}
	// Links are issued under the same lock, so a link that is current here
	// stays current until the save is done. One that merely expired since the
	// setup started still counts.
	if setup.link != "" && !m.setupLinkCurrent(setup.link) {
		return http.StatusGone, false, errors.New("a newer setup link was printed after this setup started, so RunnerHub did not save the App; delete it on GitHub, then open the newest link")
	}
	// The setup link ends with the save, on every path that keeps the App. A
	// failed save keeps it, so the user can retry.
	defer func() {
		if m.done {
			m.discardSetupLink()
			// Nothing else can be saved now, so forget waiting credentials.
			clear(m.pending)
			clear(m.confirms)
		}
	}()
	// The owner (or, for organization Apps, the ownership claim) is recorded
	// before app.json, so a saved App always has one.
	marker := filepath.Join(m.cfg.Dir, ownerPending)
	if m.cfg.OwnerFile != "" {
		// Serialise with sign-in, confirmation and claim reissue in other
		// processes that share the owner state directory.
		unlockOwner, err := ownerclaim.Lock(filepath.Dir(m.cfg.OwnerFile))
		if err != nil {
			return http.StatusInternalServerError, false, err
		}
		defer unlockOwner()
	}
	var created bool
	if claim != nil {
		claimed, err = m.recordClaim(*claim)
	} else {
		created, err = m.recordOwner(setup.owner)
	}
	if err == nil {
		err = m.recordBinding(setup.owner, claim != nil)
	}
	if err == nil {
		err = Save(m.cfg.Dir, creds)
	}
	if err != nil {
		if _, saved, _ := Load(m.cfg.Dir); saved {
			// The App files landed (e.g. only the final directory sync
			// failed). Keep the owner with them; setup is now complete.
			_ = os.Remove(marker)
			m.done = true
			return 0, claimed, nil
		}
		if created {
			_ = os.Remove(m.cfg.OwnerFile) // let a retry choose the owner again
		}
		if claimed {
			_ = ownerclaim.Remove(m.claimPath())
		}
		_ = ownerclaim.RemoveBinding(m.cfg.Dir)
		_ = os.Remove(marker)
		return http.StatusInternalServerError, false, err
	}
	_ = os.Remove(marker)
	m.allowFirstConnect()
	m.done = true
	return 0, claimed, nil
}

// recordBinding persists, with the App credentials, who may become owner if
// the owner record is ever missing: an existing owner keeps ownership, an
// organization App requires a claim, and a personal App is bound to its
// verified account. Without it, losing the auth state would reopen first-come
// ownership.
func (m *Manager) recordBinding(owner string, orgClaim bool) error {
	if m.cfg.OwnerFile == "" {
		return nil
	}
	b := ownerclaim.Binding{Owner: owner}
	if raw, err := os.ReadFile(m.cfg.OwnerFile); err == nil && strings.TrimSpace(string(raw)) != "" {
		b = ownerclaim.Binding{Owner: strings.TrimSpace(string(raw))}
	} else if orgClaim {
		b = ownerclaim.Binding{Claim: true}
	}
	return ownerclaim.WriteBinding(m.cfg.Dir, b)
}

func (m *Manager) claimPath() string {
	return filepath.Join(filepath.Dir(m.cfg.OwnerFile), ownerclaim.FileName)
}

// recordClaim opens an ownership claim for an organization App unless an owner
// already exists (an existing owner keeps ownership and no claim is opened).
// A leftover owner from a crashed earlier setup is cleared first, as in
// recordOwner.
func (m *Manager) recordClaim(rec ownerclaim.Record) (bool, error) {
	if m.cfg.OwnerFile == "" {
		return false, nil
	}
	marker := filepath.Join(m.cfg.Dir, ownerPending)
	if _, err := os.Lstat(marker); err == nil {
		if err := os.Remove(m.cfg.OwnerFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		_ = os.Remove(marker)
	}
	if _, err := os.Lstat(m.cfg.OwnerFile); err == nil {
		_ = ownerclaim.Remove(m.claimPath())
		return false, nil
	}
	if err := ownerclaim.Write(m.claimPath(), rec); err != nil {
		return false, err
	}
	return true, nil
}

// saveLockWait is how long to wait for the save lock. Its holders only write
// a few small files. Tests shorten it.
var saveLockWait = 5 * time.Second

// waitLock takes the lock that serialises saving an App and issuing a setup
// link across processes. It returns errLocked if the holder does not finish.
func waitLock(dir string) (func(), error) {
	deadline := time.Now().Add(saveLockWait)
	for {
		unlock, err := lockDir(filepath.Join(dir, lockFile))
		if !errors.Is(err, errLocked) || time.Now().After(deadline) {
			return unlock, err
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// saveInProgress reports whether another process keeps the save lock.
func (m *Manager) saveInProgress() bool {
	unlock, err := waitLock(m.cfg.Dir)
	if err != nil {
		return errors.Is(err, errLocked)
	}
	unlock()
	return false
}

// recordOwner records owner unless an owner already exists; created reports
// whether this call wrote it. A pending marker in the credential directory
// is written first, so an owner left by an earlier setup that crashed before
// saving its App (including an empty file) is recognised and replaced.
func (m *Manager) recordOwner(owner string) (created bool, err error) {
	if m.cfg.OwnerFile == "" {
		return false, nil
	}
	marker := filepath.Join(m.cfg.Dir, ownerPending)
	if _, err := os.Lstat(marker); err == nil {
		if err := os.Remove(m.cfg.OwnerFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(m.cfg.OwnerFile), 0o700); err != nil {
		return false, err
	}
	if _, err := os.Lstat(m.cfg.OwnerFile); err == nil {
		_ = os.Remove(marker)
		return false, nil // an existing owner keeps ownership
	}
	if err := writeAtomic(m.cfg.Dir, ownerPending, []byte("1\n")); err != nil {
		return false, err
	}
	if err := ownerclaim.CreateOwner(m.cfg.OwnerFile, owner); err != nil {
		if errors.Is(err, os.ErrExist) {
			_ = os.Remove(marker)
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// consume ends the pending setup for state, which GitHub and anyone who saw its
// URL know, only for the browser holding the secret that started it.
func (m *Manager) consume(state, browser string) (pendingSetup, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.pending[state]
	if !ok || !sameSecret(p.browser, browser) {
		return pendingSetup{}, false
	}
	delete(m.pending, state)
	return p, !m.cfg.Now().After(p.expires)
}

var codePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,200}$`)

func (m *Manager) convert(ctx context.Context, code string) (Credentials, string, error) {
	if !codePattern.MatchString(code) {
		return Credentials{}, "", errors.New("GitHub returned an unexpected code")
	}
	parsedAPI, err := url.Parse(strings.TrimSpace(m.cfg.APIURL))
	if err != nil || (parsedAPI.Scheme != "https" && parsedAPI.Scheme != "http") || parsedAPI.Host == "" {
		return Credentials{}, "", errors.New("invalid GitHub API URL")
	}
	endpoint := strings.TrimRight(parsedAPI.String(), "/") + "/app-manifests/" + url.PathEscape(code) + "/conversions"
	// #nosec G704 -- endpoint uses validated operator-configured GitHub API URL and regex-checked code.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return Credentials{}, "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	// #nosec G704 -- endpoint uses validated operator-configured GitHub API URL and regex-checked code.
	resp, err := m.cfg.HTTPClient.Do(req)
	if err != nil {
		return Credentials{}, "", fmt.Errorf("contact GitHub: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Credentials{}, "", err
	}
	if resp.StatusCode != http.StatusCreated {
		return Credentials{}, "", fmt.Errorf("GitHub answered %d when exchanging the setup code", resp.StatusCode)
	}
	var out struct {
		ID           int64  `json:"id"`
		Slug         string `json:"slug"`
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		PEM          string `json:"pem"`
		HTMLURL      string `json:"html_url"`
		Owner        struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		} `json:"owner"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return Credentials{}, "", errors.New("GitHub returned an unreadable App")
	}
	creds := Credentials{
		AppID: out.ID, Slug: out.Slug, ClientID: out.ClientID, ClientSecret: out.ClientSecret,
		HTMLURL: out.HTMLURL, Owner: out.Owner.Login, CreatedAt: m.cfg.Now().UTC(), PrivateKey: []byte(out.PEM),
	}
	if err := creds.validate(); err != nil {
		return Credentials{}, "", fmt.Errorf("GitHub returned an incomplete App: %w", err)
	}
	return creds, strings.TrimSpace(out.Owner.Type), nil
}

func (m *Manager) page(w http.ResponseWriter, status int, title, body string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; form-action 'self' "+m.webURL+"; base-uri 'none'; frame-ancestors 'none'")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>RunnerHub setup</title><style>
body{font:16px/1.5 system-ui,sans-serif;max-width:34rem;margin:3rem auto;padding:0 1rem;color:#1b1f24;background:#fff}
@media (prefers-color-scheme:dark){body{color:#e6e8eb;background:#14171a}input{background:#1d2126;color:inherit;border-color:#3a4047}a{color:#6cb0ff}}
label{display:block;margin:1rem 0;font-weight:600}input{display:block;width:100%;box-sizing:border-box;margin-top:.25rem;padding:.5rem;font:inherit;border:1px solid #c5cbd2;border-radius:6px}
small,.muted{display:block;font-weight:400;opacity:.75;margin-top:.25rem}button{font:inherit;padding:.6rem 1rem;border:0;border-radius:6px;background:#1f6feb;color:#fff;cursor:pointer}
.error{color:#cf222e;font-weight:600}code{font-size:.9em}</style></head><body><h1>`+htmlEscape(title)+`</h1>`+body+`</body></html>`)
}

func htmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#39;")
	return r.Replace(s)
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
