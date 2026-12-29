package githubauth

import (
	"bytes"
	"context"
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
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/ownerclaim"
)

const (
	// GrantsFileName stores access grants next to the owner record.
	GrantsFileName = "github-access-grants.json"

	grantUser = "user"
	grantOrg  = "org"
	grantTeam = "team"

	// maxGrants bounds the GitHub calls one sign-in can cause and keeps the
	// file well below ownerclaim.ReadRegular's limit.
	maxGrants = 50
	// accessRecheckInterval bounds how long a granted session runs on an old
	// membership answer, even if its GitHub token never needs a refresh.
	accessRecheckInterval = 15 * time.Minute
	// rateLimitPause is GitHub's minimum wait after a rate limit that does not
	// say when to come back.
	rateLimitPause = time.Minute
	// grantProblemTimeout bounds how long listing grants waits for GitHub.
	grantProblemTimeout = 5 * time.Second
)

// grantRoles are the roles a grant can carry. The scaler role is a machine
// credential and never grantable.
var grantRoles = map[string]auth.Role{
	"viewer": auth.RoleViewer, "operator": auth.RoleOperator, "admin": auth.RoleAdmin,
}

var (
	grantLoginPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,99}$`)
	grantSlugPattern  = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}$`)
)

// AccessGrant lets one GitHub user, or the members of an organization or team,
// sign in with a role. GitHub IDs decide who matches: names can be renamed and
// then registered by someone else.
type AccessGrant struct {
	ID   string `json:"id"`
	Kind string `json:"kind"` // user, org or team
	// Name is the login, organization or "organization/team" when added.
	Name string `json:"name"`
	// GitHubID is the user, organization or team ID.
	GitHubID int64 `json:"githubId"`
	// OrgID is the organization that contains a team.
	OrgID     int64     `json:"orgId,omitempty"`
	Role      string    `json:"role"`
	CreatedAt time.Time `json:"createdAt"`
	// CreatedBy is the owner who added the grant, and CreatedByID that
	// account's GitHub user ID. The grant is honoured only while that account
	// is still the recorded owner. Grants from before owner IDs were recorded
	// match by login until the owner's ID is pinned, which gives them the ID.
	CreatedBy   string `json:"createdBy"`
	CreatedByID int64  `json:"createdById,omitempty"`
}

// activeFor reports whether the recorded owner is the account that added g.
// Once the owner's ID is pinned only the ID counts: pinning tied the owner's
// earlier grants to it, and a login may have belonged to another owner before.
func (g AccessGrant) activeFor(owner ownerRecord) bool {
	if owner.ID > 0 {
		return g.CreatedByID == owner.ID
	}
	return owner.Login != "" && strings.EqualFold(g.CreatedBy, owner.Login)
}

// ListedGrant is a grant as shown to the owner. Inactive grants are not tied
// to the current owner's account, usually because a previous owner added
// them, and admit nobody.
type ListedGrant struct {
	AccessGrant
	Inactive bool `json:"inactive"`
	// Problem says why GitHub may not confirm an organization's or team's
	// memberships, usually because the App lacks Members: read. Until that is
	// fixed the grant admits nobody.
	Problem string `json:"problem,omitempty"`
}

// AccessEvent reports a sign-in, role change or ended session of a person
// admitted by an access grant.
type AccessEvent struct {
	Login, Action, GrantID, Detail string
}

// SetAccessAuditor sets where access events are recorded.
func (m *Manager) SetAccessAuditor(record func(AccessEvent)) {
	m.mu.Lock()
	m.auditAccess = record
	m.mu.Unlock()
}

// recordAccess must be called without m.mu: the auditor writes to a database.
func (m *Manager) recordAccess(events ...AccessEvent) {
	m.mu.Lock()
	record := m.auditAccess
	m.mu.Unlock()
	if record == nil {
		return
	}
	for _, e := range events {
		record(e)
	}
}

func (g AccessGrant) describe() string { return g.Role + " for " + g.Kind + " " + g.Name }

func sessionEnded(s session, reason string) AccessEvent {
	return AccessEvent{Login: s.Login, Action: "access_session_ended", GrantID: s.GrantID, Detail: reason}
}

type grantsFile struct {
	Version int           `json:"version"`
	Grants  []AccessGrant `json:"grants"`
}

// GrantError is a refusal that is safe to show, with its HTTP status.
type GrantError struct {
	Status int
	Detail string
}

func (e *GrantError) Error() string { return e.Detail }

var errGrantsUnreadable = &GrantError{http.StatusInternalServerError,
	"access grants cannot be read, so only the owner can sign in; repair or remove " + GrantsFileName + " in the auth state directory"}

// githubUser is the authenticated GitHub account behind a token.
type githubUser struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Type  string `json:"type"`
}

func validGrant(g AccessGrant) bool {
	if g.ID == "" || g.GitHubID <= 0 || g.CreatedByID < 0 || grantRoles[g.Role] == auth.RoleNone {
		return false
	}
	return validGrantName(g.Kind, g.Name) && (g.Kind == grantTeam) == (g.OrgID > 0)
}

func validGrantName(kind, name string) bool {
	switch kind {
	case grantUser, grantOrg:
		return grantLoginPattern.MatchString(name)
	case grantTeam:
		org, slug, ok := strings.Cut(name, "/")
		return ok && grantLoginPattern.MatchString(org) && grantSlugPattern.MatchString(slug)
	}
	return false
}

// readGrants loads every grant. A missing file means no grants; anything
// unexpected is an error, so a damaged file admits nobody but the owner.
// Granted requests read it each time: removing a grant, or the file, takes
// effect on the next request with no cache to invalidate.
func (m *Manager) readGrants() ([]AccessGrant, error) {
	raw, err := ownerclaim.ReadRegular(filepath.Join(m.stateDir, GrantsFileName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read github access grants: %w", err)
	}
	var file grantsFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil {
		return nil, fmt.Errorf("decode github access grants: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("decode github access grants: trailing data")
	}
	if file.Version != 1 {
		return nil, fmt.Errorf("unsupported github access grants version %d", file.Version)
	}
	seen := map[string]bool{}
	for _, g := range file.Grants {
		if !validGrant(g) || seen[g.ID] {
			return nil, errors.New("github access grants contain an invalid entry")
		}
		seen[g.ID] = true
	}
	return file.Grants, nil
}

// activeGrants loads the grants that count now: those added by the current
// owner. Without a readable, non-empty owner record there are none, and the
// error says so.
func (m *Manager) activeGrants() ([]AccessGrant, error) {
	return m.activeGrantsFor(m.readOwner())
}

// activeGrantsSettled is activeGrants under the ownership locks, so the owner
// record and the grants are never seen between the writes of a pin or rename.
func (m *Manager) activeGrantsSettled() ([]AccessGrant, error) {
	m.ownershipMu.Lock()
	defer m.ownershipMu.Unlock()
	unlock, err := ownerclaim.Lock(m.stateDir)
	if err != nil {
		return nil, fmt.Errorf("lock github owner state: %w", err)
	}
	defer unlock()
	return m.activeGrantsFor(m.readOwner())
}

func (m *Manager) activeGrantsFor(owner ownerRecord, ok bool, err error) ([]AccessGrant, error) {
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("no github owner is recorded")
	}
	grants, err := m.readGrants()
	if err != nil {
		return nil, err
	}
	var active []AccessGrant
	for _, g := range grants {
		if g.activeFor(owner) {
			active = append(active, g)
		}
	}
	return active, nil
}

// changeGrants applies change to the stored grants under the same locks as the
// owner record and replaces the file atomically.
func (m *Manager) changeGrants(change func([]AccessGrant) ([]AccessGrant, error)) error {
	m.ownershipMu.Lock()
	defer m.ownershipMu.Unlock()
	unlock, err := ownerclaim.Lock(m.stateDir)
	if err != nil {
		return fmt.Errorf("lock github access grants: %w", err)
	}
	defer unlock()
	grants, err := m.readGrants()
	if err != nil {
		log.Printf("github auth: %v", err)
		return errGrantsUnreadable
	}
	if grants, err = change(grants); err != nil {
		return err
	}
	return m.writeGrants(grants)
}

// writeGrants replaces the grants file. The caller holds the ownership locks.
func (m *Manager) writeGrants(grants []AccessGrant) error {
	data, err := json.MarshalIndent(grantsFile{Version: 1, Grants: grants}, "", "  ")
	if err != nil {
		return err
	}
	return writeState(filepath.Join(m.stateDir, GrantsFileName), append(data, '\n'))
}

// ownerSession returns the request's session, and the owner record, only if
// the session belongs to the recorded owner. A role, however high, never
// satisfies it.
func (m *Manager) ownerSession(r *http.Request, requireCSRF bool) (session, ownerRecord, error) {
	refused := &GrantError{http.StatusForbidden, "only the RunnerHub owner, signed in with GitHub, can manage access"}
	s, ok := m.sessionFor(r, requireCSRF)
	if !ok || s.GrantID != "" {
		return session{}, ownerRecord{}, refused
	}
	owner, ok, err := m.readOwner()
	if err != nil || !ok || !owner.admitsSession(s) {
		return session{}, ownerRecord{}, refused
	}
	return s, owner, nil
}

// Grants lists the access grants for the owner, including inactive ones.
func (m *Manager) Grants(r *http.Request) ([]ListedGrant, error) {
	s, owner, err := m.ownerSession(r, false)
	if err != nil {
		return nil, err
	}
	grants, err := m.readGrants()
	if err != nil {
		log.Printf("github auth: %v", err)
		return nil, errGrantsUnreadable
	}
	out := make([]ListedGrant, 0, len(grants))
	asked := false
	var installations []Installation
	var askErr error
	for _, g := range grants {
		l := ListedGrant{AccessGrant: g, Inactive: !g.activeFor(owner)}
		if g.Kind != grantUser && !l.Inactive {
			if !asked {
				asked = true
				// The list must stay usable, to remove a grant, while GitHub
				// is slow.
				ctx, cancel := context.WithTimeout(r.Context(), grantProblemTimeout)
				installations, askErr = m.cachedInstallations(ctx, s)
				cancel()
			}
			org, _, _ := strings.Cut(g.Name, "/")
			if askErr != nil {
				l.Problem = "RunnerHub could not ask GitHub whether the App may read the members of " + org + "."
			} else {
				l.Problem = membershipProblem(installations, g.organizationID(), org)
			}
		}
		out = append(out, l)
	}
	return out, nil
}

// organizationID is the organization whose membership g depends on.
func (g AccessGrant) organizationID() int64 {
	if g.Kind == grantTeam {
		return g.OrgID
	}
	return g.GitHubID
}

// membershipProblem explains why the App cannot read the members of an
// organization, or returns "". It is advice for the owner, never a decision:
// only GitHub's membership answers admit anyone. id is the organization's
// GitHub ID, or zero to match by login.
func membershipProblem(installations []Installation, id int64, org string) string {
	for _, i := range installations {
		if id > 0 && i.accountID != id || id == 0 && !strings.EqualFold(i.Account, org) {
			continue
		}
		switch {
		case i.Suspended:
			return "The GitHub App's installation on " + org + " is suspended, so GitHub can't confirm who is a member."
		case i.PermissionsKnown && i.membersPermission != "read" && i.membersPermission != "write":
			return "The GitHub App has no permission to read the members of " + org + ", so GitHub can't confirm who is a member. " +
				"In the App's settings on GitHub, set the organization permission Members to Read-only, then accept the change on " + org + "'s installation page."
		}
		return ""
	}
	return "GitHub doesn't show you an installation of the App on " + org + ". If it isn't installed there, GitHub can't confirm who is a member."
}

// AdminAccess says whether a GitHub login still has admin access.
type AdminAccess string

const (
	AdminAccessYes     AdminAccess = "yes"
	AdminAccessNo      AdminAccess = "no"
	AdminAccessUnknown AdminAccess = "unknown"
)

// AdminAccess returns, for the owner's session, a function that says whether a
// login has admin access now. It uses only what RunnerHub has stored: with an
// organization or team grant for admins, anyone without a session may be a
// member, so the answer is unknown. Logins can be renamed, so it is a hint for
// the owner and must not decide access.
func (m *Manager) AdminAccess(r *http.Request) (func(login string) AdminAccess, error) {
	_, owner, err := m.ownerSession(r, false)
	if err != nil {
		return nil, err
	}
	grants, err := m.readGrants()
	if err != nil {
		log.Printf("github auth: %v", err)
		return nil, errGrantsUnreadable
	}
	known := map[string]bool{strings.ToLower(owner.Login): true}
	admin := map[string]bool{}
	otherwise := AdminAccessNo
	for _, g := range grants {
		if !g.activeFor(owner) || g.Role != "admin" {
			continue
		}
		admin[g.ID] = true
		if g.Kind == grantUser {
			known[strings.ToLower(g.Name)] = true
		} else {
			otherwise = AdminAccessUnknown
		}
	}
	now := time.Now()
	m.mu.Lock()
	for _, s := range m.sessions {
		if admin[s.GrantID] && now.Before(s.ExpiresAt) {
			known[strings.ToLower(s.Login)] = true
		}
	}
	m.mu.Unlock()
	return func(login string) AdminAccess {
		if known[strings.ToLower(login)] {
			return AdminAccessYes
		}
		return otherwise
	}, nil
}

// AddGrant resolves name on GitHub with the owner's token and stores a grant.
// It requires the owner's session and CSRF token. The grant's CreatedBy is the
// login that was verified.
func (m *Manager) AddGrant(r *http.Request, kind, name, role string) (AccessGrant, error) {
	s, owner, err := m.ownerSession(r, true)
	if err != nil {
		return AccessGrant{}, err
	}
	name = strings.TrimPrefix(strings.TrimSpace(name), "@")
	if !validGrantName(kind, name) {
		return AccessGrant{}, &GrantError{http.StatusBadRequest, "enter a GitHub user, an organization, or organization/team-slug, with the matching kind (user, org or team)"}
	}
	if grantRoles[role] == auth.RoleNone {
		return AccessGrant{}, &GrantError{http.StatusBadRequest, "role must be viewer, operator or admin"}
	}
	id, err := randomToken(12)
	if err != nil {
		return AccessGrant{}, err
	}
	g := AccessGrant{ID: id, Kind: kind, Name: name, Role: role, CreatedAt: time.Now().UTC(), CreatedBy: owner.Login, CreatedByID: owner.ID}
	if err := m.resolveGrant(r.Context(), s, &g); err != nil {
		return AccessGrant{}, err
	}
	if !validGrant(g) {
		return AccessGrant{}, &GrantError{http.StatusBadGateway, "GitHub returned an unexpected answer for " + name}
	}
	err = m.changeGrants(func(grants []AccessGrant) ([]AccessGrant, error) {
		// The owner may have been pinned, or have changed, during the GitHub
		// call. A grant stored for a stale record would be inactive.
		owner, ok, err := m.readOwner()
		if err != nil || !ok || !owner.admitsSession(s) {
			return nil, &GrantError{http.StatusForbidden, "only the RunnerHub owner, signed in with GitHub, can manage access"}
		}
		g.CreatedBy, g.CreatedByID = owner.Login, owner.ID
		if len(grants) >= maxGrants {
			return nil, &GrantError{http.StatusConflict, fmt.Sprintf("at most %d grants are supported, including inactive ones; remove some or use a team", maxGrants)}
		}
		for _, old := range grants {
			// An inactive grant from a previous owner doesn't stand in the way.
			if old.Kind == g.Kind && old.GitHubID == g.GitHubID && old.activeFor(owner) {
				return nil, &GrantError{http.StatusConflict, old.Name + " already has " + old.Role + " access; remove that grant first to change it"}
			}
		}
		return append(grants, g), nil
	})
	if err != nil {
		return AccessGrant{}, err
	}
	return g, nil
}

// resolveGrant fills in GitHub's IDs and spelling for g.Name. For an
// organization or team the call needs the same permission as the later
// membership checks, so a grant that could never work is refused here.
func (m *Manager) resolveGrant(ctx context.Context, s session, g *AccessGrant) error {
	token := s.Token
	if g.Kind == grantUser {
		var u githubUser
		if err := m.apiGETCtx(ctx, token, "/users/"+g.Name, &u); err != nil {
			return grantLookupError(err, "GitHub has no user named "+g.Name)
		}
		if u.Type != "User" {
			return &GrantError{http.StatusBadRequest, g.Name + " is not a GitHub user account"}
		}
		g.GitHubID, g.Name = u.ID, u.Login
		return nil
	}
	org, slug, _ := strings.Cut(g.Name, "/")
	mem, err := m.orgMembership(ctx, token, org)
	if err != nil {
		return m.orgLookupError(ctx, s, err, org, "GitHub did not confirm your membership of "+org)
	}
	if !mem.active() {
		return &GrantError{http.StatusBadRequest, "you are not an active member of " + org}
	}
	if g.Kind == grantOrg {
		g.GitHubID, g.Name = mem.Organization.ID, mem.Organization.Login
		return nil
	}
	var team struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
	}
	if err := m.apiGETCtx(ctx, token, "/orgs/"+mem.Organization.Login+"/teams/"+slug, &team); err != nil {
		return m.orgLookupError(ctx, s, err, org, "GitHub did not return the team "+g.Name)
	}
	g.GitHubID, g.OrgID, g.Name = team.ID, mem.Organization.ID, mem.Organization.Login+"/"+team.Slug
	return nil
}

// orgLookupError is grantLookupError for an organization or team. A refusal
// also says what is wrong with the App's installation, if RunnerHub can tell.
func (m *Manager) orgLookupError(ctx context.Context, s session, err error, org, denied string) error {
	out := grantLookupError(err, denied)
	var refused *GrantError
	if !errors.As(out, &refused) || refused.Status != http.StatusBadRequest {
		return out
	}
	var api *githubAPIError
	if errors.As(err, &api) && api.SSORequired {
		refused.Detail += ". " + org + " requires SAML single sign-on: sign in at https://github.com/orgs/" + org + "/sso, then sign out of RunnerHub and sign in again"
		return refused
	}
	// The owner may have just changed the installation on GitHub.
	m.invalidateDiscovery(s)
	ctx, cancel := context.WithTimeout(ctx, grantProblemTimeout)
	defer cancel()
	if installations, err := m.cachedInstallations(ctx, s); err == nil {
		if problem := membershipProblem(installations, 0, org); problem != "" {
			refused.Detail += ". " + strings.TrimSuffix(problem, ".")
			return refused
		}
	}
	refused.Detail += "; check the name, that you are a member, and that the GitHub App is installed on the organization with the organization permission Members: read"
	return refused
}

func grantLookupError(err error, denied string) error {
	var api *githubAPIError
	if errors.As(err, &api) && !mayRecover(err) && (api.StatusCode == http.StatusNotFound || api.StatusCode == http.StatusForbidden) {
		return &GrantError{http.StatusBadRequest, denied}
	}
	return &GrantError{http.StatusBadGateway, "GitHub could not be reached to check this grant; try again"}
}

// RemoveGrant deletes a grant. Sessions that relied on it end, unless another
// grant admits the same person: that is asked of GitHub before they continue.
// It requires the owner's session and CSRF token, and returns the removed grant
// and the owner login that was verified.
func (m *Manager) RemoveGrant(r *http.Request, id string) (AccessGrant, string, error) {
	_, owner, err := m.ownerSession(r, true)
	if err != nil {
		return AccessGrant{}, "", err
	}
	var removed AccessGrant
	var left []AccessGrant // active grants that remain
	err = m.changeGrants(func(grants []AccessGrant) ([]AccessGrant, error) {
		for i, g := range grants {
			if g.ID == id {
				removed = g
				grants = append(grants[:i:i], grants[i+1:]...)
				for _, g := range grants {
					if g.activeFor(owner) {
						left = append(left, g)
					}
				}
				return grants, nil
			}
		}
		return nil, &GrantError{http.StatusNotFound, "this grant no longer exists"}
	})
	if err != nil {
		return AccessGrant{}, "", err
	}
	// Access through this grant already stopped: checkAccess no longer finds
	// it. Settle the affected sessions now, so that a stored GitHub token does
	// not wait on disk for its owner's next visit.
	var undecided []string
	var ended []AccessEvent
	m.mu.Lock()
	for sid, s := range m.sessions {
		switch {
		case s.GrantID != id:
		case mayMatch(left, s.UserID):
			undecided = append(undecided, sid)
		default:
			m.dropSessionLocked(sid)
			ended = append(ended, sessionEnded(s, "the access grant was removed"))
		}
	}
	m.mu.Unlock()
	m.recordAccess(ended...)
	if len(undecided) > 0 {
		ctx := context.WithoutCancel(r.Context())
		m.background.Add(1)
		go func() {
			defer m.background.Done()
			for _, sid := range undecided {
				m.liveSession(ctx, sid)
				// Still on the removed grant: GitHub did not say whether
				// another one admits this person. They can sign in again.
				m.mu.Lock()
				s, ok := m.sessions[sid]
				if ok = ok && s.GrantID == id; ok {
					m.dropSessionLocked(sid)
				}
				m.mu.Unlock()
				if ok {
					m.recordAccess(sessionEnded(s, "the access grant was removed"))
				}
			}
		}()
	}
	return removed, owner.Login, nil
}

type orgMembership struct {
	State        string `json:"state"`
	Role         string `json:"role"`
	Organization struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
	} `json:"organization"`
}

// active excludes pending invitations and billing managers, who are not
// organization members.
func (o orgMembership) active() bool {
	return o.State == "active" && (o.Role == "member" || o.Role == "admin")
}

func (m *Manager) orgMembership(ctx context.Context, token, org string) (orgMembership, error) {
	var out orgMembership
	err := m.apiGETCtx(ctx, token, "/user/memberships/orgs/"+org, &out)
	return out, err
}

// grantAdmits reports whether u, the account behind token, matches g now.
// Membership is asked with the user's own token: GitHub answers only if the
// App is installed on the organization with Members: read. An error means the
// membership is unknown, which callers treat as no access.
func (m *Manager) grantAdmits(ctx context.Context, token string, g AccessGrant, u githubUser) (bool, error) {
	var err error
	admitted := false
	switch g.Kind {
	case grantUser:
		return g.GitHubID == u.ID, nil
	case grantOrg:
		var mem orgMembership
		mem, err = m.orgMembership(ctx, token, g.Name)
		// The name may belong to a different organization by now.
		admitted = mem.active() && mem.Organization.ID == g.GitHubID
	case grantTeam:
		if !grantLoginPattern.MatchString(u.Login) {
			return false, nil
		}
		var mem struct {
			State string `json:"state"`
			Role  string `json:"role"`
		}
		err = m.apiGETCtx(ctx, token, fmt.Sprintf("/organizations/%d/team/%d/memberships/%s", g.OrgID, g.GitHubID, url.PathEscape(u.Login)), &mem)
		// GitHub reports organization owners as maintainers. Its documentation
		// does not say whether it does so for owners outside the team, who
		// would then pass; they could add themselves to the team anyway.
		admitted = mem.State == "active" && (mem.Role == "member" || mem.Role == "maintainer")
	}
	var api *githubAPIError
	if errors.As(err, &api) && api.StatusCode == http.StatusNotFound {
		return false, nil
	}
	return admitted && err == nil, err
}

// matchGrant picks the highest-role grant in grants that admits u. A grant that
// cannot be verified never matches. If none matches, err is why one could not be
// verified, preferring a failure that may pass (see mayRecover). With a match,
// err is such a passing failure of a grant ranked before it, if there was one:
// the answer stands, but a higher role may apply once GitHub can say.
func (m *Manager) matchGrant(ctx context.Context, token string, u githubUser, grants []AccessGrant) (AccessGrant, bool, error) {
	if u.ID <= 0 {
		return AccessGrant{}, false, nil
	}
	grants = append([]AccessGrant(nil), grants...)
	sort.SliceStable(grants, func(i, j int) bool {
		a, b := grants[i], grants[j]
		if a.Role != b.Role {
			return grantRoles[a.Role].AtLeast(grantRoles[b.Role])
		}
		return a.Kind == grantUser && b.Kind != grantUser
	})
	var unknown error
	for _, g := range grants {
		ok, err := m.grantAdmits(ctx, token, g, u)
		if err != nil {
			log.Printf("github auth: could not verify membership for the %s grant to %s; treating it as no match: %q", g.Role, g.Name, err)
			if unknown == nil || mayRecover(err) {
				unknown = err
			}
			continue
		}
		if ok {
			if unknown != nil && !mayRecover(unknown) {
				unknown = nil
			}
			return g, true, unknown
		}
	}
	return AccessGrant{}, false, unknown
}

// signInGrant returns the grant that admits u at sign-in, if any, and when
// that answer was asked for (see checkedAt).
func (m *Manager) signInGrant(ctx context.Context, token string, u githubUser) (AccessGrant, time.Time, bool) {
	grants, err := m.activeGrants()
	if err != nil {
		log.Printf("github auth: refusing sign-in by non-owner: %v", err)
		return AccessGrant{}, time.Time{}, false
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, tokenRefreshTimeout)
	defer cancel()
	g, ok, err := m.matchGrant(ctx, token, u, grants)
	return g, checkedAt(started, err), ok
}

// checkedAt is the time to record for a membership answer asked at started.
// uncertain is matchGrant's error beside a match: a higher grant could not be
// verified, so the answer is aged to be asked again after retryPause instead of
// after a full accessRecheckInterval. That pause runs from the
// end of the check: one that took as long as the pause must not be due again
// the moment it is stored.
func checkedAt(started time.Time, uncertain error) time.Time {
	if uncertain != nil {
		return time.Now().Add(retryPause(uncertain) - accessRecheckInterval)
	}
	return started
}

// retryPause is how long to wait before asking GitHub again after err: at
// least tokenRefreshBackoff and at most accessRecheckInterval. In between it
// follows GitHub's rules for rate limits: wait for Retry-After, else until
// X-RateLimit-Reset if no requests remain, else a minute.
func retryPause(err error) time.Duration {
	var api *githubAPIError
	if !errors.As(err, &api) {
		return tokenRefreshBackoff
	}
	pause := tokenRefreshBackoff
	if secs, err := strconv.ParseInt(strings.TrimSpace(api.RetryAfter), 10, 32); err == nil && secs > 0 {
		pause = time.Duration(secs) * time.Second
	} else if api.rateLimited() {
		pause = rateLimitPause
		reset, err := strconv.ParseInt(strings.TrimSpace(api.RateReset), 10, 64)
		if err == nil && strings.TrimSpace(api.RateRemaining) == "0" {
			// Bound the value before converting it, so that it cannot overflow.
			// Reset is in whole seconds: come back just after it.
			now := time.Now().Unix()
			reset = min(max(reset, now), now+int64(accessRecheckInterval/time.Second))
			pause = time.Duration(reset-now+1) * time.Second
		}
	}
	return min(max(pause, tokenRefreshBackoff), accessRecheckInterval)
}

// mayRecover reports whether err leaves open what GitHub would say: a network
// error, a GitHub failure or a rate limit. Any other answer is GitHub's
// refusal.
func mayRecover(err error) bool {
	var api *githubAPIError
	if !errors.As(err, &api) {
		return true
	}
	return api.StatusCode >= 500 || api.rateLimited()
}

// rateLimited reports whether GitHub refused the request for its rate, not its
// permission. Primary limits answer 403 or 429 with no requests remaining;
// secondary limits answer 403 or 429 with Retry-After or a message saying so.
func (e *githubAPIError) rateLimited() bool {
	if e.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if e.StatusCode != http.StatusForbidden {
		return false
	}
	return strings.TrimSpace(e.RateRemaining) == "0" || strings.TrimSpace(e.RetryAfter) != "" ||
		strings.Contains(strings.ToLower(e.Message), "rate limit")
}

// checkAccess decides whether the granted session sid may continue, and with
// which role. It needs a readable owner record, and the role always comes from
// a stored grant of that owner. Membership is asked of GitHub again after every
// token refresh, when the session's grant is gone, and at least every
// accessRecheckInterval; requests that arrive meanwhile wait for the answer.
func (m *Manager) checkAccess(ctx context.Context, sid string) (session, bool) {
	settled := false // grants were read under the ownership locks
	for {
		if ctx.Err() != nil {
			return session{}, false
		}
		read := m.activeGrants
		if settled {
			read = m.activeGrantsSettled
		}
		grants, err := read()
		if err != nil {
			log.Printf("github auth: refusing granted session: %v", err)
			return session{}, false
		}
		m.mu.Lock()
		s, ok := m.sessions[sid]
		if !ok || s.GrantID == "" {
			m.mu.Unlock()
			return session{}, false
		}
		grant, granted := findGrant(grants, s.GrantID)
		if !granted && !mayMatch(grants, s.UserID) {
			if !settled {
				// Ending a session is final: look again without a pin or
				// rename in between.
				m.mu.Unlock()
				settled = true
				continue
			}
			m.dropSessionLocked(sid)
			m.mu.Unlock()
			m.recordAccess(sessionEnded(s, "the access grant was removed or is inactive"))
			return session{}, false
		}
		now := time.Now()
		if age := now.Sub(s.accessCheckedAt); granted && age >= 0 && age < accessRecheckInterval {
			m.mu.Unlock()
			s.role = grantRoles[grant.Role]
			return s, true
		}
		if now.Before(s.accessRetryAt) {
			m.mu.Unlock()
			return session{}, false
		}
		if flight := s.accessFlight; flight != nil {
			m.mu.Unlock()
			select {
			case <-ctx.Done():
				return session{}, false
			case <-flight.done:
			}
			continue
		}
		s.accessFlight = &refreshFlight{done: make(chan struct{})}
		m.sessions[sid] = s
		m.mu.Unlock()
		m.recheckAccess(ctx, sid, s, grants)
	}
}

func findGrant(grants []AccessGrant, id string) (AccessGrant, bool) {
	for _, g := range grants {
		if g.ID == id {
			return g, true
		}
	}
	return AccessGrant{}, false
}

// mayMatch reports whether any grant could admit the user without asking GitHub.
func mayMatch(grants []AccessGrant, userID int64) bool {
	for _, g := range grants {
		if g.Kind != grantUser || g.GitHubID == userID {
			return true
		}
	}
	return false
}

// recheckAccess asks GitHub which of grants admits s now and records the
// answer, so a session follows its highest matching grant. The session ends on
// a refusal. If GitHub cannot say, it is refused until a later check succeeds,
// so an outage does not sign people out for good.
func (m *Manager) recheckAccess(ctx context.Context, sid string, s session, grants []AccessGrant) {
	started := time.Now()
	// Requests waiting for this answer continue once it is stored and audited.
	defer close(s.accessFlight.done)
	// Detached: other requests wait for this answer.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tokenRefreshTimeout)
	defer cancel()
	var grant AccessGrant
	admitted := false
	u, err := m.githubIdentity(ctx, s.Token)
	if err == nil && u.ID == s.UserID {
		grant, admitted, err = m.matchGrant(ctx, s.Token, u, grants)
	}
	if event, ok := m.settleAccess(sid, s, u, grant, admitted, err, started); ok {
		m.recordAccess(event)
	}
}

// settleAccess applies the outcome of a membership check that began with s.
func (m *Manager) settleAccess(sid string, s session, u githubUser, grant AccessGrant, admitted bool, err error, started time.Time) (AccessEvent, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.sessions[sid]
	if !ok {
		return AccessEvent{}, false
	}
	cur.accessFlight = nil
	m.sessions[sid] = cur
	if cur.accessGen != s.accessGen {
		// The token was refreshed meanwhile. That calls for a check with the
		// new token, which this answer must not replace.
		return AccessEvent{}, false
	}
	if admitted {
		changed := cur.GrantID != grant.ID
		persist := changed || cur.Login != u.Login
		cur.Login, cur.GrantID, cur.accessCheckedAt = u.Login, grant.ID, checkedAt(started, err)
		m.sessions[sid] = cur
		if persist {
			if err := m.persistSessionsLocked(); err != nil {
				log.Printf("github auth: persisting changed access failed (will retry): %v", err)
			}
		}
		return AccessEvent{Login: cur.Login, Action: "access_grant_changed", GrantID: grant.ID, Detail: "now " + grant.describe()}, changed
	}
	if err != nil {
		log.Printf("github auth: could not re-check access for %s: %q", s.Login, err)
		var api *githubAPIError
		rejected := errors.As(err, &api) && api.StatusCode == http.StatusUnauthorized
		if mayRecover(err) || rejected && cur.canRefresh(time.Now()) {
			cur.accessRetryAt = time.Now().Add(retryPause(err))
			m.sessions[sid] = cur
			return AccessEvent{}, false
		}
	}
	m.dropSessionLocked(sid)
	if err != nil {
		return sessionEnded(s, "GitHub refused the membership check"), true
	}
	return sessionEnded(s, "GitHub no longer confirms a membership that has access"), true
}
