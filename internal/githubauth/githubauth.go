package githubauth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/ownerclaim"
)

const (
	sessionCookieName = "runnerhub_session"
	sessionsFileName  = "github-sessions.json"
	// OwnerFileName records the GitHub login that owns this RunnerHub. The
	// dashboard GitHub App setup pre-creates it for the setup administrator.
	// OwnerIDFileName pins that account's user ID at its first sign-in.
	OwnerFileName             = "github-owner"
	apiVersion                = "2026-03-10"
	persistentSessionLifetime = 90 * 24 * time.Hour
	tokenRefreshSkew          = 5 * time.Minute
	discoveryCacheTTL         = 60 * time.Second
	discoveryFetchTimeout     = 30 * time.Second
	tokenRefreshTimeout       = 30 * time.Second
	tokenRefreshBackoff       = 30 * time.Second
	// maxDiscoveryPages bounds pagination (100 items/page) per discovery list.
	maxDiscoveryPages = 50
	// repositoriesPage is the dashboard view listing connected repositories.
	repositoriesPage = "/#repositories-section"
	// maxLoginStates bounds sign-ins that were started but not finished.
	// Anyone can start one, so the oldest makes room for a new one.
	maxLoginStates = 4096
)

type Config struct {
	ClientID     string
	ClientSecret string
	AppSlug      string
	PublicURL    string
	APIURL       string
	StateDir     string
	HTTPClient   *http.Client
	QueueTokens  QueueTokenSource
	// BindingDir holds the owner binding written with a dashboard-created
	// App's credentials (see package ownerclaim). RequireBinding makes a
	// missing binding fail closed: set it only for such Apps. Operator-
	// configured Apps leave it false; there Owner or a claim issued with an
	// admin key decides who becomes owner.
	BindingDir     string
	RequireBinding bool
	// Owner is the only GitHub login that may become owner while none is
	// recorded; see ownerclaim.ConfiguredOwner. Empty adds no restriction.
	Owner string
}

type Manager struct {
	clientID     string
	clientSecret string
	appSlug      string
	publicURL    *url.URL
	apiURL       *url.URL
	stateDir     string
	http         *http.Client
	queueTokens  QueueTokenSource

	ownershipMu    sync.Mutex // serializes owner, binding and claim file transactions
	bindingDir     string
	requireBinding bool
	owner          string
	authorizeAdmin func(string) bool
	auditAccess    func(AccessEvent)

	mu       sync.Mutex
	states   map[string]loginState
	confirms map[string]ownerConfirmation
	sessions map[string]session
	// refreshing dedupes concurrent token refreshes per session id;
	// refreshBackoff suppresses retries after a failed refresh;
	// persistDirty means the on-disk sessions file is behind memory.
	refreshing     map[string]*refreshFlight
	refreshBackoff map[string]time.Time
	persistDirty   bool
	// pinRetryAt spaces attempts to pin the owner's user ID from a session.
	pinRetryAt time.Time
	// background counts goroutines that outlive the request that started
	// them, so tests can wait before their state directory is removed.
	background sync.WaitGroup

	discoveryMu          sync.Mutex
	installationsCache   map[string]installationCacheEntry
	repositoriesCache    map[string]repositoryCacheEntry
	installationsPending map[string]*installationFlight
	repositoriesPending  map[string]*repositoryFlight
	// discoveryGen fences in-flight discovery: invalidateDiscovery bumps it so
	// flights started earlier are neither joined nor cached.
	discoveryGen map[string]uint64
}

type refreshFlight struct {
	done chan struct{}
}

// SetAdminAuthorizer enables admin-key claim reissue: ok reports whether a
// presented key is a RunnerHub admin key. Without it reissue is disabled.
func (m *Manager) SetAdminAuthorizer(ok func(adminKey string) bool) {
	m.mu.Lock()
	m.authorizeAdmin = ok
	m.mu.Unlock()
}

type session struct {
	Login            string    `json:"login"`
	Token            string    `json:"token"`
	RefreshToken     string    `json:"refreshToken,omitempty"`
	CSRF             string    `json:"csrf"`
	ExpiresAt        time.Time `json:"expiresAt"`
	TokenExpiresAt   time.Time `json:"tokenExpiresAt,omitempty"`
	RefreshExpiresAt time.Time `json:"refreshExpiresAt,omitempty"`
	// GrantID names the access grant this session depends on. Empty means the
	// owner's session. UserID is always set for granted sessions; it is zero
	// in owner sessions from before access grants existed.
	GrantID string `json:"grantId,omitempty"`
	UserID  int64  `json:"userId,omitempty"`

	// In-memory state of a granted session; see checkAccess. It is not
	// persisted, so a restart checks membership again.
	accessCheckedAt time.Time
	accessRetryAt   time.Time
	accessFlight    *refreshFlight
	accessGen       uint64    // counts token refreshes; outdates running checks
	role            auth.Role // set only on the copy checkAccess returns
}

type persistedSessions struct {
	Version  int                `json:"version"`
	Sessions map[string]session `json:"sessions"`
	// Granted sessions are stored apart: RunnerHub versions without grants
	// treat every entry in Sessions as an administrator.
	Granted map[string]session `json:"grantedSessions,omitempty"`
}

type oauthTokens struct {
	AccessToken      string
	RefreshToken     string
	AccessExpiresAt  time.Time
	RefreshExpiresAt time.Time
}

type oauthTokenResponse struct {
	AccessToken           string `json:"access_token"`
	ExpiresIn             int64  `json:"expires_in"`
	RefreshToken          string `json:"refresh_token"`
	RefreshTokenExpiresIn int64  `json:"refresh_token_expires_in"`
	Error                 string `json:"error"`
	Description           string `json:"error_description"`
}

type Installation struct {
	Suspended         bool   `json:"suspended,omitempty"`
	ID                int64  `json:"id"`
	Account           string `json:"account"`
	AccountType       string `json:"accountType,omitempty"`
	ActionsPermission string `json:"actionsPermission,omitempty"`
	PermissionsKnown  bool   `json:"permissionsKnown,omitempty"`

	// For membershipProblem; not part of the API.
	accountID         int64
	membersPermission string

	// selected is true when the account picked repositories one by one, and
	// false for "All repositories" or an answer that does not say.
	selected bool
}

type ConnectedRepository struct {
	ID                int64  `json:"id"`
	FullName          string `json:"fullName"`
	Private           bool   `json:"private"`
	Archived          bool   `json:"archived,omitempty"`
	DefaultBranch     string `json:"defaultBranch"`
	InstallationID    int64  `json:"installationId"`
	Account           string `json:"account"`
	AccountType       string `json:"accountType,omitempty"`
	ActionsPermission string `json:"actionsPermission,omitempty"`
	PermissionsKnown  bool   `json:"permissionsKnown,omitempty"`
}

type installationCacheEntry struct {
	Items     []Installation
	ExpiresAt time.Time
}

type repositoryCacheEntry struct {
	Items     []ConnectedRepository
	ExpiresAt time.Time
}

type installationFlight struct {
	gen   uint64
	done  chan struct{}
	items []Installation
	err   error
}

type repositoryFlight struct {
	gen   uint64
	done  chan struct{}
	items []ConnectedRepository
	err   error
}

type Status struct {
	Enabled       bool   `json:"enabled"`
	Authenticated bool   `json:"authenticated"`
	User          string `json:"user,omitempty"`
	CSRF          string `json:"csrf,omitempty"`
	InstallURL    string `json:"installUrl,omitempty"`
	// Owner is true for the RunnerHub owner; Role is the session's role.
	Owner bool   `json:"owner,omitempty"`
	Role  string `json:"role,omitempty"`
}

func New(c Config) (*Manager, error) {
	if strings.TrimSpace(c.ClientID) == "" {
		return nil, errors.New("github auth client id is required")
	}
	if strings.TrimSpace(c.ClientSecret) == "" {
		return nil, errors.New("github auth client secret is required")
	}
	if strings.TrimSpace(c.AppSlug) == "" {
		return nil, errors.New("github app slug is required")
	}
	publicURL, err := url.Parse(strings.TrimRight(c.PublicURL, "/"))
	if err != nil || publicURL.Scheme == "" || publicURL.Host == "" {
		return nil, errors.New("runnerhub public URL is invalid")
	}
	apiRaw := strings.TrimSpace(c.APIURL)
	if apiRaw == "" {
		apiRaw = "https://api.github.com"
	}
	apiURL, err := url.Parse(strings.TrimRight(apiRaw, "/"))
	if err != nil || apiURL.Scheme == "" || apiURL.Host == "" {
		return nil, errors.New("github API URL is invalid")
	}
	stateDir := strings.TrimSpace(c.StateDir)
	if stateDir == "" {
		stateDir = "."
	}
	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	m := &Manager{
		clientID:             strings.TrimSpace(c.ClientID),
		clientSecret:         strings.TrimSpace(c.ClientSecret),
		appSlug:              strings.TrimSpace(c.AppSlug),
		publicURL:            publicURL,
		apiURL:               apiURL,
		stateDir:             stateDir,
		http:                 client,
		queueTokens:          c.QueueTokens,
		bindingDir:           strings.TrimSpace(c.BindingDir),
		requireBinding:       c.RequireBinding,
		owner:                c.Owner,
		states:               map[string]loginState{},
		confirms:             map[string]ownerConfirmation{},
		sessions:             map[string]session{},
		installationsCache:   map[string]installationCacheEntry{},
		repositoriesCache:    map[string]repositoryCacheEntry{},
		installationsPending: map[string]*installationFlight{},
		repositoriesPending:  map[string]*repositoryFlight{},
		discoveryGen:         map[string]uint64{},
		refreshing:           map[string]*refreshFlight{},
		refreshBackoff:       map[string]time.Time{},
	}
	if err := m.loadSessions(); err != nil {
		return nil, err
	}
	return m, nil
}

type loginState struct {
	expiresAt      time.Time
	mcpRequest     string
	workerApproval string
	// setupReturn marks a sign-in begun by Setup, so it ends on the
	// dashboard's repositories. It selects a fixed destination only and is
	// never derived from the request's query.
	setupReturn bool
	// binding ties the OAuth transaction to the browser that began it: the
	// same value is set in an HttpOnly cookie and must come back on the
	// callback, so a state or code planted in another browser is rejected.
	binding string
}

func (m *Manager) BeginLogin(w http.ResponseWriter, r *http.Request) {
	requestID := r.URL.Query().Get("mcp_request")
	if decoded, err := base64.RawURLEncoding.DecodeString(requestID); err != nil || len(decoded) != 24 {
		requestID = ""
	}
	workerApprovalID := ""
	if requestID == "" {
		if id := r.URL.Query().Get("worker_approval"); auth.ValidWorkerApprovalID(id) {
			workerApprovalID = id
		}
	}
	m.startLogin(w, r, loginState{mcpRequest: requestID, workerApproval: workerApprovalID})
}

// startLogin begins an OAuth transaction bound to this browser. pending says
// where the sign-in ends; its expiry and binding are set here.
func (m *Manager) startLogin(w http.ResponseWriter, r *http.Request, pending loginState) {
	state, err := randomToken(32)
	if err != nil {
		http.Error(w, "could not start github login", http.StatusInternalServerError)
		return
	}
	binding, err := randomToken(32)
	if err != nil {
		http.Error(w, "could not start github login", http.StatusInternalServerError)
		return
	}
	m.mu.Lock()
	now := time.Now()
	oldest := ""
	for id, old := range m.states {
		if !now.Before(old.expiresAt) {
			delete(m.states, id)
		} else if oldest == "" || old.expiresAt.Before(m.states[oldest].expiresAt) {
			oldest = id
		}
	}
	if len(m.states) >= maxLoginStates {
		delete(m.states, oldest)
	}
	pending.expiresAt, pending.binding = now.Add(10*time.Minute), binding
	m.states[state] = pending
	m.mu.Unlock()
	m.setScopedCookie(w, oauthBindingCookie, binding, int((10 * time.Minute).Seconds()), http.SameSiteLaxMode)

	q := url.Values{}
	q.Set("client_id", m.clientID)
	q.Set("redirect_uri", m.callbackURL())
	q.Set("state", state)
	q.Set("prompt", "select_account")
	http.Redirect(w, r, "https://github.com/login/oauth/authorize?"+q.Encode(), http.StatusFound)
}

// maxLoginCodeBytes is far above the 20 characters of GitHub's codes.
const maxLoginCodeBytes = 1 << 10

// Callback ends a browser sign-in. It reports whether the owner signed in on
// the way back from installing the App.
func (m *Manager) Callback(w http.ResponseWriter, r *http.Request) bool {
	code := r.URL.Query().Get("code")
	if len(code) > maxLoginCodeBytes {
		signInProblem(w, http.StatusBadRequest, "Sign-in did not finish", "GitHub sent an answer that RunnerHub does not recognize.", loginState{})
		return false
	}
	code = strings.TrimSpace(code)
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	pending, valid := m.consumeState(state)
	bound := m.bindingMatches(r, pending)
	m.clearScopedCookie(w, oauthBindingCookie)
	if state == "" || !valid || !bound {
		signInProblem(w, http.StatusBadRequest, "Sign-in expired", "This sign-in was already used, took too long, or began in another browser.", loginState{})
		return false
	}
	if code == "" {
		title, text := "Sign-in did not finish", "GitHub did not complete the sign-in."
		if r.URL.Query().Get("error") == "access_denied" {
			title, text = "Sign-in cancelled", "You cancelled the sign-in on GitHub. Nothing was changed."
		}
		signInProblem(w, http.StatusBadRequest, title, text, pending)
		return false
	}
	tokens, err := m.exchangeCode(r, code)
	if err != nil {
		signInProblem(w, http.StatusBadGateway, "Sign-in did not finish", "RunnerHub could not complete the sign-in with GitHub.", pending)
		return false
	}
	user, err := m.githubIdentity(r.Context(), tokens.AccessToken)
	if err != nil {
		signInProblem(w, http.StatusBadGateway, "Sign-in did not finish", "RunnerHub could not ask GitHub who you are.", pending)
		return false
	}
	login := user.Login
	claimToken := m.claimCookie(r)
	grant, err := m.ownershipFor(login, user.ID, claimToken)
	var owned *ownedError
	if errors.As(err, &owned) {
		// Someone else is the recorded owner: only an access grant admits
		// this account. Any other ownership error stays a refusal.
		if access, checked, ok := m.signInGrant(r.Context(), tokens.AccessToken, user); ok {
			if m.finishLogin(w, r, session{Login: login, UserID: user.ID, GrantID: access.ID, accessCheckedAt: checked}, tokens, pending) {
				m.recordAccess(AccessEvent{Login: login, Action: "access_sign_in", GrantID: access.ID, Detail: access.describe()})
			}
			return false
		}
	}
	var unnamed *ownerUnnamedError
	if errors.As(err, &unnamed) {
		problemPage(w, http.StatusForbidden, "Choose who owns this RunnerHub", unnamed.PublicReason(), `<a href="`+ClaimPath+`">Use the admin key</a> or <a href="/">open the dashboard</a>.`)
		return false
	}
	if err != nil {
		signInProblem(w, http.StatusForbidden, "You can't sign in with this account", ownershipRefusal(err), pending)
		return false
	}
	if grant {
		// Becoming owner is irreversible and the GitHub account may not be
		// the one the operator expects: show it and require a CSRF-protected
		// confirmation before anything is recorded or any session issued.
		m.askOwnerConfirmation(w, user, tokens, pending)
		return false
	}
	return m.finishLogin(w, r, session{Login: login, UserID: user.ID}, tokens, pending) && pending.setupReturn
}

// finishLogin creates the browser session for an authorized login. s says who
// it is for; the tokens and expiry are filled in here. It reports whether the
// session was created.
func (m *Manager) finishLogin(w http.ResponseWriter, r *http.Request, s session, tokens oauthTokens, pending loginState) bool {
	if m.claimCookie(r) != "" {
		// The claim is single-use; never leave the token in the browser.
		m.clearScopedCookie(w, ownerclaim.CookieName)
	}
	sid, err := randomToken(32)
	if err != nil {
		http.Error(w, "could not create session", http.StatusInternalServerError)
		return false
	}
	csrf, err := randomToken(24)
	if err != nil {
		http.Error(w, "could not create session", http.StatusInternalServerError)
		return false
	}
	expiresAt := time.Now().Add(persistentSessionLifetime)
	if !tokens.RefreshExpiresAt.IsZero() && tokens.RefreshExpiresAt.Before(expiresAt) {
		expiresAt = tokens.RefreshExpiresAt
	} else if tokens.RefreshToken == "" && !tokens.AccessExpiresAt.IsZero() && tokens.AccessExpiresAt.Before(expiresAt) {
		expiresAt = tokens.AccessExpiresAt
	}
	s.Token, s.RefreshToken, s.CSRF = tokens.AccessToken, tokens.RefreshToken, csrf
	s.ExpiresAt, s.TokenExpiresAt, s.RefreshExpiresAt = expiresAt, tokens.AccessExpiresAt, tokens.RefreshExpiresAt
	// The new cookie replaces this browser's old one, so nobody could use or
	// sign out of the old session, and its GitHub token would stay on disk.
	oldSID := ""
	if c, err := r.Cookie(sessionCookieName); err == nil {
		oldSID = c.Value
	}
	m.mu.Lock()
	old, replaced := m.sessions[oldSID]
	delete(m.sessions, oldSID)
	m.sessions[sid] = s
	persistErr := m.persistSessionsLocked()
	if persistErr != nil {
		delete(m.sessions, sid)
		if replaced {
			m.sessions[oldSID] = old
		}
	} else {
		delete(m.refreshBackoff, oldSID)
	}
	m.mu.Unlock()
	if persistErr != nil {
		http.Error(w, "could not persist github session", http.StatusInternalServerError)
		return false
	}

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    sid,
		Path:     "/",
		HttpOnly: true,
		Secure:   strings.EqualFold(m.publicURL.Scheme, "https"),
		SameSite: http.SameSiteLaxMode,
		Expires:  expiresAt,
		MaxAge:   int(time.Until(expiresAt).Seconds()),
	})
	destination := "/"
	switch {
	case pending.mcpRequest != "":
		destination = "/mcp/connections?request=" + url.QueryEscape(pending.mcpRequest)
	case pending.workerApproval != "":
		destination = "/mcp/connections?worker_approval=" + url.QueryEscape(pending.workerApproval)
	case pending.setupReturn:
		// Another browser signed in as this account may have cached the
		// installations from before this one was added.
		m.invalidateDiscovery(s)
		destination = repositoriesPage
	}
	http.Redirect(w, r, destination, http.StatusFound)
	return true
}

func (m *Manager) Install(w http.ResponseWriter, r *http.Request) {
	s, ok := m.sessionFor(r, false)
	if !ok {
		http.Redirect(w, r, "/auth/github/login", http.StatusFound)
		return
	}
	if s.GrantID != "" {
		http.Error(w, "only the RunnerHub owner can install the GitHub App", http.StatusForbidden)
		return
	}
	target := "https://github.com/apps/" + url.PathEscape(m.appSlug) + "/installations/new"
	http.Redirect(w, r, target, http.StatusFound)
}

// Setup is the App's Setup URL: GitHub sends the browser here after the App is
// installed or its repository selection changes. Without a session it begins
// the ordinary sign-in, ignoring every query parameter; the sign-in then lists
// what the account can really access. Sign-in never returns here, so a browser
// that loses its session cannot loop between RunnerHub and GitHub.
//
// It reports whether the signed-in user came back from an installation that
// their account can access.
func (m *Manager) Setup(w http.ResponseWriter, r *http.Request) bool {
	s, ok := m.sessionFor(r, false)
	if !ok {
		m.startLogin(w, r, loginState{setupReturn: true})
		return false
	}
	query := r.URL.Query()
	if !query.Has("installation_id") && !query.Has("setup_action") {
		// Not GitHub's return but the link of a sign-in that ended early.
		m.startLogin(w, r, loginState{setupReturn: true})
		return false
	}
	if query.Get("setup_action") == "request" {
		setupProblem(w, http.StatusOK, "Waiting for approval", "GitHub asked an owner of the organization to approve the RunnerHub App. Its repositories appear here once they do.")
		return false
	}
	id, err := strconv.ParseInt(strings.TrimSpace(query.Get("installation_id")), 10, 64)
	if err != nil || id <= 0 {
		setupProblem(w, http.StatusBadRequest, "Installation not recognized", "GitHub did not say which installation this is.")
		return false
	}
	m.invalidateDiscovery(s)
	installations, err := m.cachedInstallations(r.Context(), s)
	var apiErr *githubAPIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnauthorized {
		// GitHub no longer accepts this session's token, for example because
		// it belongs to a previous App: sign in again.
		m.startLogin(w, r, loginState{setupReturn: true})
		return false
	}
	if err != nil {
		setupProblem(w, http.StatusBadGateway, "Could not check the installation", "GitHub did not answer. The App may still be installed; reload the repositories page in a moment.")
		return false
	}
	found := false
	for _, installation := range installations {
		if installation.ID == id {
			found = true
			break
		}
	}
	if !found {
		setupProblem(w, http.StatusForbidden, "No access to this installation", "The GitHub account you are signed in with cannot access this installation. Sign in to RunnerHub with the account that installed the App.")
		return false
	}
	http.Redirect(w, r, repositoriesPage, http.StatusFound)
	return true
}

// Logout ends the browser's session. It needs only the cookie and CSRF token:
// signing out must work even when access is refused or GitHub is unreachable.
func (m *Manager) Logout(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	m.mu.Lock()
	s, ok := m.sessions[cookie.Value]
	if !ok || !s.csrfMatches(r) {
		m.mu.Unlock()
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	delete(m.sessions, cookie.Value)
	delete(m.refreshBackoff, cookie.Value)
	persistErr := m.persistSessionsLocked()
	m.mu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   strings.EqualFold(m.publicURL.Scheme, "https"),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
	if persistErr != nil {
		http.Error(w, "could not persist github logout", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (m *Manager) Authenticate(r *http.Request) (auth.Principal, bool) {
	s, ok := m.sessionFor(r, r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions)
	if !ok {
		return auth.Principal{}, false
	}
	if s.GrantID != "" {
		return auth.Principal{Name: "github:" + s.Login, Role: s.role, Granted: true}, true
	}
	return auth.Principal{Name: "github:" + s.Login, Role: auth.RoleAdmin}, true
}

func (m *Manager) Status(r *http.Request) Status {
	out := Status{Enabled: true, InstallURL: "/auth/github/install"}
	if s, ok := m.sessionFor(r, false); ok {
		out.Authenticated = true
		out.User = s.Login
		out.CSRF = s.CSRF
		out.Owner, out.Role = true, "admin"
		if s.GrantID != "" {
			out.Owner, out.Role, out.InstallURL = false, "", ""
			for name, role := range grantRoles {
				if role == s.role {
					out.Role = name
				}
			}
		}
	}
	return out
}

// The clones are never nil, so that an empty list is sent as [] and not null.
func cloneInstallations(items []Installation) []Installation {
	return append([]Installation{}, items...)
}

func cloneRepositories(items []ConnectedRepository) []ConnectedRepository {
	return append([]ConnectedRepository{}, items...)
}

// discoveryKey separates cached GitHub answers by account. A login can move to
// another account, so it is used only for owner sessions stored before user IDs
// were. The prefixes keep a numeric login apart from an ID.
func discoveryKey(s session) string {
	if s.UserID > 0 {
		return "id:" + strconv.FormatInt(s.UserID, 10)
	}
	return loginDiscoveryKey(s.Login)
}

func loginDiscoveryKey(login string) string {
	return "login:" + strings.ToLower(strings.TrimSpace(login))
}

func (m *Manager) invalidateDiscovery(s session) {
	// Another browser of the same account may use the other key: the login
	// key if it signed in before user IDs were stored, the ID key if after.
	keys := map[string]bool{discoveryKey(s): true, loginDiscoveryKey(s.Login): true}
	m.mu.Lock()
	for _, other := range m.sessions {
		if strings.EqualFold(other.Login, s.Login) || s.UserID > 0 && other.UserID == s.UserID {
			keys[discoveryKey(other)] = true
		}
	}
	m.mu.Unlock()
	m.discoveryMu.Lock()
	defer m.discoveryMu.Unlock()
	for key := range keys {
		m.discoveryGen[key]++
		delete(m.installationsCache, key)
		delete(m.repositoriesCache, key)
		// Drop pending flights so new callers start a fresh one; the old leaders
		// still finish for their existing waiters but can no longer cache.
		delete(m.installationsPending, key)
		delete(m.repositoriesPending, key)
	}
}

// detachedContext returns a context that survives ctx's cancellation (so one
// client disconnecting cannot poison shared waiters) but is bounded. Call it
// synchronously, before handing work to a goroutine.
func detachedContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), discoveryFetchTimeout)
}

func (m *Manager) cachedInstallations(ctx context.Context, s session) ([]Installation, error) {
	key := discoveryKey(s)
	now := time.Now()
	m.discoveryMu.Lock()
	if entry, ok := m.installationsCache[key]; ok && entry.ExpiresAt.After(now) {
		items := cloneInstallations(entry.Items)
		m.discoveryMu.Unlock()
		return items, nil
	}
	pending, joined := m.installationsPending[key]
	if !joined {
		pending = &installationFlight{gen: m.discoveryGen[key], done: make(chan struct{})}
		m.installationsPending[key] = pending
		dctx, cancel := detachedContext(ctx)
		go m.runInstallationFlight(dctx, cancel, key, s.Token, pending)
	}
	m.discoveryMu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-pending.done:
	}
	return cloneInstallations(pending.items), pending.err
}

func (m *Manager) runInstallationFlight(ctx context.Context, cancel context.CancelFunc, key, token string, f *installationFlight) {
	defer cancel()
	items, err := m.installations(ctx, token)
	m.discoveryMu.Lock()
	f.items = cloneInstallations(items)
	f.err = err
	if m.installationsPending[key] == f {
		delete(m.installationsPending, key)
	}
	if err == nil && m.discoveryGen[key] == f.gen {
		m.installationsCache[key] = installationCacheEntry{Items: cloneInstallations(items), ExpiresAt: time.Now().Add(discoveryCacheTTL)}
	}
	close(f.done)
	m.discoveryMu.Unlock()
}

func (m *Manager) cachedRepositories(ctx context.Context, s session) ([]ConnectedRepository, error) {
	key := discoveryKey(s)
	now := time.Now()
	m.discoveryMu.Lock()
	if entry, ok := m.repositoriesCache[key]; ok && entry.ExpiresAt.After(now) {
		items := cloneRepositories(entry.Items)
		m.discoveryMu.Unlock()
		return items, nil
	}
	pending, joined := m.repositoriesPending[key]
	if !joined {
		pending = &repositoryFlight{gen: m.discoveryGen[key], done: make(chan struct{})}
		m.repositoriesPending[key] = pending
		dctx, cancel := detachedContext(ctx)
		go m.runRepositoryFlight(dctx, cancel, key, s, pending)
	}
	m.discoveryMu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-pending.done:
	}
	return cloneRepositories(pending.items), pending.err
}

func (m *Manager) runRepositoryFlight(ctx context.Context, cancel context.CancelFunc, key string, s session, f *repositoryFlight) {
	defer cancel()
	installations, err := m.cachedInstallations(ctx, s)
	var items []ConnectedRepository
	if err == nil {
		for _, installation := range installations {
			var repos []ConnectedRepository
			repos, err = m.repositoriesForInstallation(ctx, s.Token, installation)
			if err != nil {
				break
			}
			items = append(items, repos...)
		}
	}
	m.discoveryMu.Lock()
	f.items = cloneRepositories(items)
	f.err = err
	if m.repositoriesPending[key] == f {
		delete(m.repositoriesPending, key)
	}
	if err == nil && m.discoveryGen[key] == f.gen {
		m.repositoriesCache[key] = repositoryCacheEntry{Items: cloneRepositories(items), ExpiresAt: time.Now().Add(discoveryCacheTTL)}
	}
	close(f.done)
	m.discoveryMu.Unlock()
}

func (m *Manager) AccessibleInstallations(r *http.Request) ([]Installation, error) {
	s, ok := m.sessionFor(r, false)
	if !ok {
		return nil, errors.New("github login required")
	}
	return m.cachedInstallations(r.Context(), s)
}

func (m *Manager) ConnectedRepositories(r *http.Request) ([]ConnectedRepository, error) {
	s, ok := m.sessionFor(r, false)
	if !ok {
		return nil, errors.New("github login required")
	}
	return m.cachedRepositories(r.Context(), s)
}

func (m *Manager) ValidateRepository(r *http.Request, installationID int64, fullName string) (ConnectedRepository, error) {
	repos, err := m.ConnectedRepositories(r)
	if err != nil {
		return ConnectedRepository{}, err
	}
	for _, repo := range repos {
		if repo.InstallationID == installationID && strings.EqualFold(repo.FullName, strings.TrimSpace(fullName)) {
			return repo, nil
		}
	}
	return ConnectedRepository{}, errors.New("repository is not accessible through the selected github app installation")
}

// IsOwnerRequest reports whether r changes something on behalf of the owner's
// own GitHub session, with its CSRF token.
func (m *Manager) IsOwnerRequest(r *http.Request) bool {
	_, _, err := m.ownerSession(r, true)
	return err == nil
}

// PickedRepositories returns the private repositories that were picked one by
// one when the App was installed, except archived ones, which run no jobs. all reports that some installation covers all
// repositories instead; nobody picked those, so none of them are returned.
func (m *Manager) PickedRepositories(r *http.Request) (picked []ConnectedRepository, all bool, err error) {
	installations, err := m.AccessibleInstallations(r)
	if err != nil {
		return nil, false, err
	}
	selected := map[int64]bool{}
	for _, installation := range installations {
		if installation.Suspended {
			continue
		}
		selected[installation.ID] = installation.selected
		all = all || !installation.selected
	}
	repos, err := m.ConnectedRepositories(r)
	if err != nil {
		return nil, false, err
	}
	for _, repo := range repos {
		if repo.Private && !repo.Archived && selected[repo.InstallationID] {
			picked = append(picked, repo)
		}
	}
	return picked, all, nil
}

func (m *Manager) callbackURL() string {
	u := *m.publicURL
	u.Path = strings.TrimRight(u.Path, "/") + "/auth/github/callback"
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func (m *Manager) sessionFor(r *http.Request, requireCSRF bool) (session, bool) {
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		return session{}, false
	}
	s, ok := m.liveSession(r.Context(), cookie.Value)
	if !ok || requireCSRF && !s.csrfMatches(r) {
		return session{}, false
	}
	return s, true
}

func (s session) csrfMatches(r *http.Request) bool {
	csrf := r.Header.Get("X-RunnerHub-CSRF")
	return s.CSRF != "" && subtle.ConstantTimeCompare([]byte(csrf), []byte(s.CSRF)) == 1
}

// canRefresh reports whether GitHub may still exchange the session's refresh
// token for a new access token.
func (s session) canRefresh(now time.Time) bool {
	return s.RefreshToken != "" && (s.RefreshExpiresAt.IsZero() || now.Before(s.RefreshExpiresAt))
}

// liveSession returns session sid if it may be used now. It refreshes the
// GitHub token when due and re-checks the access of granted sessions.
func (m *Manager) liveSession(ctx context.Context, sid string) (session, bool) {
	for {
		s, ok, wait, done := m.sessionStep(ctx, sid)
		if !ok {
			return session{}, false
		}
		if done {
			if s.GrantID != "" {
				return m.checkAccess(ctx, sid)
			}
			return m.checkOwner(ctx, sid, s)
		}
		select {
		case <-ctx.Done():
			return session{}, false
		case <-wait.done:
		}
	}
}

// sessionStep evaluates the session under m.mu without holding it across any
// network call. done=true means s is usable; otherwise wait is another
// request's in-flight refresh to wait for before re-evaluating.
func (m *Manager) sessionStep(ctx context.Context, sid string) (s session, ok bool, wait *refreshFlight, done bool) {
	now := time.Now()
	m.mu.Lock()
	if m.persistDirty {
		// A previous persist failed; retry so rotated tokens reach disk.
		if err := m.persistSessionsLocked(); err != nil {
			log.Printf("githubauth: retry persisting sessions failed: %v", err)
		}
	}
	s, ok = m.sessions[sid]
	if ok && now.After(s.ExpiresAt) {
		m.dropSessionLocked(sid)
		m.mu.Unlock()
		return session{}, false, nil, true
	}
	if !ok {
		m.mu.Unlock()
		return session{}, false, nil, true
	}
	if s.TokenExpiresAt.IsZero() || !now.Add(tokenRefreshSkew).After(s.TokenExpiresAt) {
		m.mu.Unlock()
		return s, true, nil, true
	}
	// Backoff only defers refresh while the access token is still valid; once it
	// has expired, a refresh is the only way to keep the session.
	tokenExpired := now.After(s.TokenExpiresAt)
	if !s.canRefresh(now) || (now.Before(m.refreshBackoff[sid]) && !tokenExpired) {
		// Cannot (or should not yet) refresh: keep serving the old token only
		// while it is still valid.
		if tokenExpired {
			m.dropSessionLocked(sid)
			m.mu.Unlock()
			return session{}, false, nil, true
		}
		m.mu.Unlock()
		return s, true, nil, true
	}
	if flight, running := m.refreshing[sid]; running {
		m.mu.Unlock()
		return session{}, true, flight, false
	}
	flight := &refreshFlight{done: make(chan struct{})}
	m.refreshing[sid] = flight
	refreshToken := s.RefreshToken
	m.mu.Unlock()

	// Detached from this request: the refresh token rotates server-side, so a
	// client disconnect must not abandon the response carrying the new one.
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tokenRefreshTimeout)
	tokens, refreshErr := m.refreshAccessToken(refreshCtx, refreshToken)
	cancel()

	m.mu.Lock()
	delete(m.refreshing, sid)
	var result session
	resultOK := false
	if cur, exists := m.sessions[sid]; exists {
		if refreshErr == nil {
			cur.Token = tokens.AccessToken
			if tokens.RefreshToken != "" {
				cur.RefreshToken = tokens.RefreshToken
			}
			cur.TokenExpiresAt = tokens.AccessExpiresAt
			if !tokens.RefreshExpiresAt.IsZero() {
				cur.RefreshExpiresAt = tokens.RefreshExpiresAt
			}
			// Granted sessions: check membership again, with the new token.
			cur.accessCheckedAt, cur.accessRetryAt = time.Time{}, time.Time{}
			cur.accessGen++
			m.sessions[sid] = cur
			delete(m.refreshBackoff, sid)
			if !time.Now().Add(tokenRefreshSkew).Before(cur.TokenExpiresAt) {
				// Short-lived token (expires_in <= skew): don't refresh again
				// immediately; wait until half its lifetime has elapsed.
				m.refreshBackoff[sid] = time.Now().Add(time.Until(cur.TokenExpiresAt) / 2)
			}
			result, resultOK = cur, true
			if err := m.persistSessionsLocked(); err != nil {
				// Memory has the rotated tokens; the next request retries.
				log.Printf("githubauth: persisting refreshed session failed (will retry): %v", err)
			}
		} else {
			m.refreshBackoff[sid] = time.Now().Add(tokenRefreshBackoff)
			if time.Now().After(cur.TokenExpiresAt) {
				// Refresh failed and the access token is dead: drop the session.
				m.dropSessionLocked(sid)
			} else {
				result, resultOK = cur, true
			}
		}
	}
	close(flight.done)
	m.mu.Unlock()
	// Return the outcome directly rather than re-evaluating, so a short-lived
	// token can never spin the refresh loop.
	return result, resultOK, nil, true
}

// dropSessionLocked removes a session and its refresh bookkeeping.
func (m *Manager) dropSessionLocked(sid string) {
	delete(m.sessions, sid)
	delete(m.refreshBackoff, sid)
	if err := m.persistSessionsLocked(); err != nil {
		log.Printf("githubauth: persisting session removal failed: %v", err)
	}
}

func (m *Manager) consumeState(state string) (loginState, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pending, ok := m.states[state]
	delete(m.states, state)
	return pending, ok && time.Now().Before(pending.expiresAt)
}

func (m *Manager) exchangeCode(r *http.Request, code string) (oauthTokens, error) {
	body, _ := json.Marshal(map[string]string{
		"client_id":     m.clientID,
		"client_secret": m.clientSecret,
		"code":          code,
		"redirect_uri":  m.callbackURL(),
	})
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "https://github.com/login/oauth/access_token", bytes.NewReader(body))
	if err != nil {
		return oauthTokens{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	return m.doOAuthTokenRequest(req, "exchange", m.clientSecret, code)
}

func (m *Manager) refreshAccessToken(ctx context.Context, refreshToken string) (oauthTokens, error) {
	form := url.Values{}
	form.Set("client_id", m.clientID)
	form.Set("client_secret", m.clientSecret)
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://github.com/login/oauth/access_token", strings.NewReader(form.Encode()))
	if err != nil {
		return oauthTokens{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return m.doOAuthTokenRequest(req, "refresh", m.clientSecret, refreshToken)
}

var percentEscape = regexp.MustCompile(`%[0-9A-F]{2}`)

// redactSecrets removes what a request carried from the answer to it, which a
// proxy in between may echo, in any of the echoedForms. The caller passes our
// own secret first: a visitor chooses the login code, and one that overlaps the
// secret in the text must not leave part of it behind.
func redactSecrets(text string, secrets []string) string {
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		forms := echoedForms(secret)
		// Longest first, so that no form leaves part of a longer one behind.
		slices.SortFunc(forms, func(a, b string) int { return len(b) - len(a) })
		var pairs []string
		for _, form := range forms {
			pairs = append(pairs, form, "[REDACTED]")
		}
		// One pass for all forms: a code such as "E" also occurs in "[REDACTED]",
		// so a pass for each form would double the text every time.
		text = strings.NewReplacer(pairs...).Replace(text)
	}
	return text
}

// echoedForms lists how a secret can come back: percent-encoded as in a form or
// a path, with either case of hex digits, or as it is or escaped in JSON once or
// twice, each also with "/" written as "\/".
func echoedForms(secret string) []string {
	var forms []string
	for _, form := range []string{url.QueryEscape(secret), url.PathEscape(secret)} {
		forms = append(forms, form, percentEscape.ReplaceAllStringFunc(form, strings.ToLower))
	}
	for _, html := range []bool{true, false} {
		once := jsonEscaped(secret, html)
		for _, form := range []string{secret, once, jsonEscaped(once, html)} {
			forms = append(forms, form, strings.ReplaceAll(form, "/", `\/`))
		}
	}
	return forms
}

// jsonEscaped is value as written between the quotes of a JSON string. Encoders
// differ in whether they escape <, > and &.
func jsonEscaped(value string, html bool) string {
	var b strings.Builder
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(html)
	_ = encoder.Encode(value) // A string always encodes.
	return strings.TrimSuffix(strings.TrimPrefix(b.String(), `"`), "\"\n")
}

// oauthRefusal is GitHub's refusal of a token request. Only the log gets its
// answer.
type oauthRefusal struct {
	status int
	text   string
}

func (e *oauthRefusal) Error() string { return e.text }

func (e *oauthRefusal) PublicReason() string {
	return fmt.Sprintf("GitHub refused the sign-in (HTTP %d); sign in again", e.status)
}

func (m *Manager) doOAuthTokenRequest(req *http.Request, operation string, secrets ...string) (oauthTokens, error) {
	resp, err := m.http.Do(req)
	if err != nil {
		return oauthTokens{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// Another success status may carry the tokens themselves.
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return oauthTokens{}, fmt.Errorf("github oauth %s returned %d", operation, resp.StatusCode)
		}
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		text := redactSecrets(strings.TrimSpace(string(msg)), secrets)
		// Cut after redacting, so that no part of a secret is left at the end.
		if len(text) > 512 {
			text = text[:512]
		}
		return oauthTokens{}, &oauthRefusal{resp.StatusCode, fmt.Sprintf("github oauth %s returned %d: %s", operation, resp.StatusCode, text)}
	}
	var out oauthTokenResponse
	if err := decodeAnswer(resp.Body, maxTokenAnswerBytes, &out); err != nil {
		return oauthTokens{}, fmt.Errorf("github oauth %s: %w", operation, err)
	}
	if out.Error != "" {
		return oauthTokens{}, fmt.Errorf("github oauth: %s: %s", redactSecrets(out.Error, secrets), redactSecrets(out.Description, secrets))
	}
	if strings.TrimSpace(out.AccessToken) == "" {
		return oauthTokens{}, errors.New("github oauth returned an empty access token")
	}
	now := time.Now()
	tokens := oauthTokens{AccessToken: strings.TrimSpace(out.AccessToken), RefreshToken: strings.TrimSpace(out.RefreshToken)}
	if out.ExpiresIn > 0 {
		tokens.AccessExpiresAt = now.Add(time.Duration(out.ExpiresIn) * time.Second)
	}
	if out.RefreshTokenExpiresIn > 0 {
		tokens.RefreshExpiresAt = now.Add(time.Duration(out.RefreshTokenExpiresIn) * time.Second)
	}
	return tokens, nil
}

func (m *Manager) githubIdentity(ctx context.Context, token string) (githubUser, error) {
	var out githubUser
	if err := m.apiGETCtx(ctx, token, "/user", &out); err != nil {
		return githubUser{}, err
	}
	out.Login = strings.TrimSpace(out.Login)
	if out.Login == "" {
		return githubUser{}, errors.New("github returned an empty login")
	}
	return out, nil
}

func (m *Manager) installations(ctx context.Context, token string) ([]Installation, error) {
	var installations []Installation
	for page := 1; ; page++ {
		if page > maxDiscoveryPages {
			return nil, fmt.Errorf("github installations exceed %d pages", maxDiscoveryPages)
		}
		var out struct {
			Installations []struct {
				ID          int64             `json:"id"`
				Permissions map[string]string `json:"permissions"`
				SuspendedAt string            `json:"suspended_at"`
				Selection   string            `json:"repository_selection"`
				Account     struct {
					ID    int64  `json:"id"`
					Login string `json:"login"`
					Type  string `json:"type"`
				} `json:"account"`
			} `json:"installations"`
		}
		if err := m.apiGETCtx(ctx, token, fmt.Sprintf("/user/installations?per_page=100&page=%d", page), &out); err != nil {
			return nil, err
		}
		for _, item := range out.Installations {
			if item.ID > 0 {
				installations = append(installations, Installation{
					ID:                item.ID,
					Account:           item.Account.Login,
					AccountType:       item.Account.Type,
					ActionsPermission: item.Permissions["actions"],
					PermissionsKnown:  item.Permissions != nil,
					accountID:         item.Account.ID,
					membersPermission: item.Permissions["members"],
					Suspended:         item.SuspendedAt != "",
					selected:          item.Selection == "selected",
				})
			}
		}
		if len(out.Installations) < 100 {
			break
		}
	}
	return installations, nil
}

func (m *Manager) repositoriesForInstallation(ctx context.Context, token string, installation Installation) ([]ConnectedRepository, error) {
	var all []ConnectedRepository
	for page := 1; ; page++ {
		if page > maxDiscoveryPages {
			return nil, fmt.Errorf("github repositories for installation %d exceed %d pages", installation.ID, maxDiscoveryPages)
		}
		var out struct {
			Repositories []struct {
				ID            int64  `json:"id"`
				FullName      string `json:"full_name"`
				Private       bool   `json:"private"`
				Archived      bool   `json:"archived"`
				DefaultBranch string `json:"default_branch"`
			} `json:"repositories"`
		}
		path := fmt.Sprintf("/user/installations/%d/repositories?per_page=100&page=%d", installation.ID, page)
		if err := m.apiGETCtx(ctx, token, path, &out); err != nil {
			return nil, err
		}
		for _, repo := range out.Repositories {
			all = append(all, ConnectedRepository{
				ID:                repo.ID,
				FullName:          repo.FullName,
				Private:           repo.Private,
				Archived:          repo.Archived,
				DefaultBranch:     repo.DefaultBranch,
				InstallationID:    installation.ID,
				Account:           installation.Account,
				AccountType:       installation.AccountType,
				ActionsPermission: installation.ActionsPermission,
				PermissionsKnown:  installation.PermissionsKnown,
			})
		}
		if len(out.Repositories) < 100 {
			break
		}
	}
	return all, nil
}

// githubAPIError preserves safe API failure metadata for queue diagnostics.
// Never persist Authorization or raw response bodies in this error.
type githubAPIError struct {
	StatusCode          int
	Message             string
	RequestID           string
	AcceptedPermissions string
	RateRemaining       string
	RateReset           string
	RetryAfter          string
	// SSORequired means the organization enforces SAML single sign-on and this
	// token was not authorized for it.
	SSORequired bool
}

func (e *githubAPIError) Error() string {
	return fmt.Sprintf("github api returned %d: %s", e.StatusCode, e.Message)
}

// PublicReason leaves out GitHub's own message.
func (e *githubAPIError) PublicReason() string {
	switch {
	case e.StatusCode == http.StatusUnauthorized:
		return "GitHub no longer accepts this sign-in (HTTP 401); sign in again"
	case e.rateLimited():
		return fmt.Sprintf("GitHub is rate limiting RunnerHub (HTTP %d); try again later", e.StatusCode)
	case e.StatusCode == http.StatusForbidden || e.StatusCode == http.StatusNotFound:
		return fmt.Sprintf("GitHub denied access (HTTP %d); check the GitHub App's installation and permissions", e.StatusCode)
	}
	return fmt.Sprintf("GitHub returned HTTP %d; try again later", e.StatusCode)
}

// Keep only bounded, printable permission names and levels. This header is
// diagnostic evidence from an upstream API, never an authorization grant.
func safeAcceptedGitHubPermissions(raw string) string {
	value := strings.TrimSpace(raw)
	if len(value) > 160 {
		return ""
	}
	for _, ch := range value {
		if ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' ||
			ch >= '0' && ch <= '9' || strings.ContainsRune("_-=,; .", ch) {
			continue
		}
		return ""
	}
	return value
}

func (m *Manager) apiGET(r *http.Request, token, path string, out any) error {
	return m.apiGETCtx(r.Context(), token, path, out)
}

func (m *Manager) apiGETCtx(ctx context.Context, token, path string, out any) error {
	u := *m.apiURL
	u.Path = strings.TrimRight(u.Path, "/") + strings.SplitN(path, "?", 2)[0]
	if parts := strings.SplitN(path, "?", 2); len(parts) == 2 {
		u.RawQuery = parts[1]
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	resp, err := m.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var payload struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(body, &payload)
		message := strings.TrimSpace(payload.Message)
		if message == "" {
			message = http.StatusText(resp.StatusCode)
		}
		// GitHub's error message is untrusted: bound its length, never return the
		// raw body (which may contain documentation URLs or other arbitrary data).
		if len(message) > 240 {
			message = message[:240]
		}
		requestID := strings.TrimSpace(resp.Header.Get("X-GitHub-Request-Id"))
		if len(requestID) > 80 {
			requestID = ""
		}
		return &githubAPIError{
			StatusCode:          resp.StatusCode,
			Message:             message,
			RequestID:           requestID,
			AcceptedPermissions: safeAcceptedGitHubPermissions(resp.Header.Get("X-Accepted-GitHub-Permissions")),
			RateRemaining:       resp.Header.Get("X-RateLimit-Remaining"),
			RateReset:           resp.Header.Get("X-RateLimit-Reset"),
			RetryAfter:          resp.Header.Get("Retry-After"),
			SSORequired:         strings.HasPrefix(strings.TrimSpace(resp.Header.Get("X-GitHub-SSO")), "required"),
		}
	}
	return decodeAnswer(resp.Body, maxAPIAnswerBytes, out)
}

const (
	maxTokenAnswerBytes = 64 << 10
	// maxAPIAnswerBytes leaves ample room for a full page of repositories or jobs.
	maxAPIAnswerBytes = 32 << 20
)

// decodeAnswer decodes GitHub's JSON answer, but reads no more than limit bytes.
func decodeAnswer(body io.Reader, limit int64, out any) error {
	limited := &io.LimitedReader{R: body, N: limit + 1}
	err := json.NewDecoder(limited).Decode(out)
	if limited.N <= 0 {
		return fmt.Errorf("GitHub's answer is longer than %d bytes", limit)
	}
	return err
}

func (s session) usable(sid string, now time.Time) bool {
	return strings.TrimSpace(sid) != "" && strings.TrimSpace(s.Login) != "" && strings.TrimSpace(s.Token) != "" &&
		strings.TrimSpace(s.CSRF) != "" && now.Before(s.ExpiresAt)
}

func (m *Manager) loadSessions() error {
	path := filepath.Join(m.stateDir, sessionsFileName)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read github sessions: %w", err)
	}
	var persisted persistedSessions
	if err := json.Unmarshal(data, &persisted); err != nil {
		return fmt.Errorf("decode github sessions: %w", err)
	}
	now := time.Now()
	for sid, s := range persisted.Sessions {
		if s.usable(sid, now) && s.GrantID == "" {
			m.sessions[sid] = s
		}
	}
	for sid, s := range persisted.Granted {
		// Without a grant it would be an owner session.
		if s.usable(sid, now) && s.GrantID != "" && s.UserID > 0 {
			m.sessions[sid] = s
		}
	}
	return nil
}

// persistSessionsLocked writes all sessions and records whether the file is
// now behind memory so later requests can retry.
func (m *Manager) persistSessionsLocked() error {
	err := m.writeSessionsLocked()
	m.persistDirty = err != nil
	return err
}

func (m *Manager) writeSessionsLocked() error {
	if err := os.MkdirAll(m.stateDir, 0o700); err != nil {
		return fmt.Errorf("prepare github auth state: %w", err)
	}
	out := persistedSessions{Version: 1, Sessions: map[string]session{}, Granted: map[string]session{}}
	now := time.Now()
	for sid, s := range m.sessions {
		if !now.Before(s.ExpiresAt) {
			continue // Never used again: don't keep its GitHub token on disk.
		}
		if s.GrantID != "" {
			out.Granted[sid] = s
		} else {
			out.Sessions[sid] = s
		}
	}
	payload, err := json.Marshal(out)
	if err != nil {
		return fmt.Errorf("encode github sessions: %w", err)
	}
	tmp, err := os.CreateTemp(m.stateDir, ".github-sessions-*")
	if err != nil {
		return fmt.Errorf("create github sessions temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("secure github sessions temp file: %w", err)
	}
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write github sessions: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync github sessions: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close github sessions: %w", err)
	}
	path := filepath.Join(m.stateDir, sessionsFileName)
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replace github sessions: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("secure github sessions file: %w", err)
	}
	return nil
}

func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
