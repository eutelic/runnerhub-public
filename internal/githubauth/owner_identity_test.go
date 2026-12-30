package githubauth

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/ownerclaim"
)

func putState(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readState(dir, name string) string {
	raw, _ := os.ReadFile(filepath.Join(dir, name))
	return string(raw)
}

// ownerSignIn signs in as the account GitHub currently reports at /user.
func ownerSignIn(t *testing.T, m *Manager, gh *fakeGitHub, user string) (*http.Cookie, int) {
	t.Helper()
	gh.set("/user", user)
	cookie, rec := signIn(t, m)
	return cookie, rec.Code
}

func TestOwnerIsMatchedByUserIDOnceSeen(t *testing.T) {
	m, gh, dir := grantManager(t)
	boss, _ := ownerSignIn(t, m, gh, `{"id":7,"login":"Boss"}`)
	if p, ok := principalFor(m, boss); !ok || p.Granted || p.Role != auth.RoleAdmin {
		t.Fatalf("owner = %+v %v", p, ok)
	}
	if got := readState(dir, OwnerIDFileName); got != "7 boss\n" {
		t.Fatalf("owner id pin = %q", got)
	}

	// Someone else now holds the login the record names.
	if c, code := ownerSignIn(t, m, gh, `{"id":8,"login":"boss"}`); c != nil || code != http.StatusForbidden {
		t.Fatalf("another account with the owner's login: cookie=%v status=%d", c, code)
	}

	// The owner renamed their account: the record follows the ID.
	renamed, code := ownerSignIn(t, m, gh, `{"id":7,"login":"chief"}`)
	if renamed == nil {
		t.Fatalf("renamed owner was refused: %d", code)
	}
	if p, ok := principalFor(m, renamed); !ok || p.Granted || p.Name != "github:chief" {
		t.Fatalf("renamed owner = %+v %v", p, ok)
	}
	if owner, pin := readState(dir, OwnerFileName), readState(dir, OwnerIDFileName); owner != "chief\n" || pin != "7 chief\n" {
		t.Fatalf("record = %q, pin = %q", owner, pin)
	}
	// The earlier browser is the same account and keeps working, under the
	// login the record holds now.
	if p, ok := principalFor(m, boss); !ok || p.Name != "github:chief" {
		t.Fatalf("the owner's other browser after the rename = %+v %v", p, ok)
	}
	if c, _ := ownerSignIn(t, m, gh, `{"id":8,"login":"boss"}`); c != nil {
		t.Fatal("the old login signed in as owner after the rename")
	}
}

func TestOwnerRenameKeepsGrantsAndBinding(t *testing.T) {
	appDir := t.TempDir()
	m, gh, _ := grantManager(t, userGrant("viewer"))
	m.bindingDir = appDir
	if err := ownerclaim.WriteBinding(appDir, ownerclaim.Binding{Owner: "boss"}); err != nil {
		t.Fatal(err)
	}
	guest, _ := signIn(t, m) // octocat, through the grant
	if _, code := ownerSignIn(t, m, gh, `{"id":7,"login":"boss"}`); code != http.StatusFound {
		t.Fatalf("owner sign-in = %d", code)
	}
	grants, err := m.readGrants()
	if err != nil || len(grants) != 1 || grants[0].CreatedByID != 7 {
		t.Fatalf("grant was not tied to the owner's user ID: %+v %v", grants, err)
	}
	owner, _ := ownerSignIn(t, m, gh, `{"id":7,"login":"chief"}`)
	gh.set("/user", `{"id":42,"login":"octocat"}`)
	ageCheck(m, guest.Value)
	if p, ok := principalFor(m, guest); !ok || p.Role != auth.RoleViewer {
		t.Fatalf("grant stopped working after the owner's rename: %+v %v", p, ok)
	}
	r := sessionReq(owner.Value)
	if listed, err := m.Grants(r); err != nil || len(listed) != 1 || listed[0].Inactive {
		t.Fatalf("grants = %+v %v", listed, err)
	}
	if b, ok, err := ownerclaim.ReadBinding(appDir); err != nil || !ok || b.Owner != "chief" {
		t.Fatalf("binding = %+v %v %v", b, ok, err)
	}
	// A grant the renamed owner adds now carries the ID too.
	gh.set("/users/hubot", `{"id":9,"login":"hubot","type":"User"}`)
	r = sessionReq(owner.Value)
	r.Method = http.MethodPost
	r.Header.Set("X-RunnerHub-CSRF", m.sessions[owner.Value].CSRF)
	if g, err := m.AddGrant(r, "user", "hubot", "viewer"); err != nil || g.CreatedBy != "chief" || g.CreatedByID != 7 {
		t.Fatalf("added grant = %+v %v", g, err)
	}
}

func TestOwnerSessionEndsWhenTheRecordNamesSomeoneElse(t *testing.T) {
	m, gh, dir := grantManager(t)
	events := recordEvents(m)
	boss, _ := ownerSignIn(t, m, gh, `{"id":7,"login":"boss"}`)

	// Missing or unreadable: refused, but the session survives the repair.
	if err := os.Remove(filepath.Join(dir, OwnerFileName)); err != nil {
		t.Fatal(err)
	}
	if _, ok := principalFor(m, boss); ok {
		t.Fatal("owner session admitted without an owner record")
	}
	putState(t, dir, OwnerFileName, "boss\n")
	putState(t, dir, OwnerIDFileName, "not-a-number boss\n")
	if _, ok := principalFor(m, boss); ok {
		t.Fatal("owner session admitted with an unreadable ID pin")
	}
	if c, code := ownerSignIn(t, m, gh, `{"id":7,"login":"boss"}`); c != nil || code != http.StatusForbidden {
		t.Fatalf("sign-in with an unreadable ID pin: cookie=%v status=%d", c, code)
	}
	putState(t, dir, OwnerIDFileName, "7 boss\n")
	if _, ok := principalFor(m, boss); !ok {
		t.Fatal("owner session did not survive the repair")
	}
	if len(events()) != 0 {
		t.Fatalf("events = %q", events())
	}

	// The record is handed to another account.
	putState(t, dir, OwnerFileName, "heir\n")

	// While another process changes the owner state, a request that was given
	// up does not wait for the lock. It is refused, and the session is kept.
	unlock, err := ownerclaim.Lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	start := time.Now()
	if _, ok := m.Authenticate(sessionReq(boss.Value).WithContext(gone)); ok {
		t.Fatal("the previous owner authenticated while the owner state was locked")
	}
	if waited := time.Since(start); waited > 2*time.Second {
		t.Fatalf("an abandoned request waited %s for the owner lock", waited)
	}
	unlock()
	// The same holds while this process changes the owner state.
	m.ownershipMu.Lock()
	start = time.Now()
	if _, ok := m.Authenticate(sessionReq(boss.Value).WithContext(gone)); ok {
		t.Fatal("the previous owner authenticated while the owner state was being changed")
	}
	if waited := time.Since(start); waited > 2*time.Second {
		t.Fatalf("an abandoned request waited %s for the ownership mutex", waited)
	}
	m.ownershipMu.Unlock()
	if len(events()) != 0 || !strings.Contains(readState(dir, sessionsFileName), boss.Value) {
		t.Fatalf("the session ended without a settled read: events = %q", events())
	}

	r := sessionReq(boss.Value)
	if _, ok := m.Authenticate(r); ok {
		t.Fatal("the previous owner still authenticates")
	}
	if _, err := m.Grants(r); err == nil {
		t.Fatal("the previous owner still manages access")
	}
	if strings.Contains(readState(dir, sessionsFileName), boss.Value) {
		t.Fatal("the previous owner's token stayed on disk")
	}
	if want := []string{"boss access_session_ended  the owner record names another account"}; !slices.Equal(events(), want) {
		t.Fatalf("events = %q", events())
	}

	// The stale pin does not apply to the new login, which is pinned afresh.
	heir, _ := ownerSignIn(t, m, gh, `{"id":11,"login":"heir"}`)
	if _, ok := principalFor(m, heir); !ok {
		t.Fatal("the new owner could not sign in")
	}
	if got := readState(dir, OwnerIDFileName); got != "11 heir\n" {
		t.Fatalf("owner id pin = %q", got)
	}
	// The previous owner comes back only through a grant, never as owner.
	if c, code := ownerSignIn(t, m, gh, `{"id":7,"login":"boss"}`); c != nil || code != http.StatusForbidden {
		t.Fatalf("previous owner sign-in: cookie=%v status=%d", c, code)
	}
}

func TestExistingOwnerSessionPinsTheUserID(t *testing.T) {
	m, _, dir := grantManager(t, AccessGrant{ID: "old", Kind: "user", Name: "octocat", GitHubID: 42, Role: "viewer", CreatedBy: "BOSS"})
	m.mu.Lock()
	m.sessions["new"] = session{Login: "boss", UserID: 7, Token: "t", CSRF: "c", ExpiresAt: time.Now().Add(time.Hour)}
	m.sessions["old"] = session{Login: "boss", Token: "t", CSRF: "c", ExpiresAt: time.Now().Add(time.Hour)}
	m.mu.Unlock()
	// A session from before user IDs were stored matches by login and cannot
	// pin.
	if _, ok := m.Authenticate(sessionReq("old")); !ok || readState(dir, OwnerIDFileName) != "" {
		t.Fatalf("legacy session: ok=%v pin=%q", ok, readState(dir, OwnerIDFileName))
	}
	if _, ok := m.Authenticate(sessionReq("new")); !ok || readState(dir, OwnerIDFileName) != "7 boss\n" {
		t.Fatalf("session with a user ID: ok=%v pin=%q", ok, readState(dir, OwnerIDFileName))
	}
	if grants, err := m.readGrants(); err != nil || grants[0].CreatedByID != 7 {
		t.Fatalf("grants = %+v %v", grants, err)
	}
	// Once pinned, a session proves the account only by its user ID: one
	// without, or of another account with the owner's login, ends.
	m.mu.Lock()
	m.sessions["other"] = session{Login: "boss", UserID: 8, Token: "t", CSRF: "c", ExpiresAt: time.Now().Add(time.Hour)}
	m.mu.Unlock()
	for _, sid := range []string{"old", "other"} {
		if _, ok := m.Authenticate(sessionReq(sid)); ok {
			t.Fatalf("session %q authenticated as the pinned owner", sid)
		}
		if _, kept := m.sessions[sid]; kept {
			t.Fatalf("session %q was kept", sid)
		}
	}
	if _, ok := m.Authenticate(sessionReq("new")); !ok {
		t.Fatal("the owner's session ended")
	}
}

func TestGrantsFollowTheOwnersUserID(t *testing.T) {
	byID := AccessGrant{CreatedBy: "boss", CreatedByID: 7}
	byLogin := AccessGrant{CreatedBy: "Boss"}
	for name, tc := range map[string]struct {
		grant AccessGrant
		owner ownerRecord
		want  bool
	}{
		"same account":                {byID, ownerRecord{Login: "boss", ID: 7}, true},
		"same account, renamed":       {byID, ownerRecord{Login: "chief", ID: 7}, true},
		"login taken by another":      {byID, ownerRecord{Login: "boss", ID: 8}, false},
		"owner not pinned yet":        {byID, ownerRecord{Login: "boss", ID: 0}, true},
		"record handed over, no pin":  {byID, ownerRecord{Login: "heir", ID: 0}, false},
		"legacy grant, owner pinned":  {byLogin, ownerRecord{Login: "boss", ID: 7}, false},
		"legacy grant, not pinned":    {byLogin, ownerRecord{Login: "boss", ID: 0}, true},
		"legacy grant, other login":   {byLogin, ownerRecord{Login: "chief", ID: 0}, false},
		"legacy grant, nobody owns":   {byLogin, ownerRecord{}, false},
		"grant by nobody, empty name": {AccessGrant{}, ownerRecord{}, false},
	} {
		if got := tc.grant.activeFor(tc.owner); got != tc.want {
			t.Errorf("%s: active = %v, want %v", name, got, tc.want)
		}
	}
}

func TestRenameDoesNotReviveAnEarlierOwnersGrants(t *testing.T) {
	// "chief" once owned this RunnerHub as another account and left grants
	// behind. The current owner, boss, later renames to chief.
	earlier := AccessGrant{ID: "earlier", Kind: "user", Name: "octocat", GitHubID: 42, Role: "admin", CreatedBy: "Chief"}
	m, gh, dir := grantManager(t, earlier, teamGrant("viewer"))
	ownerSignIn(t, m, gh, `{"id":7,"login":"boss"}`)
	owner, _ := ownerSignIn(t, m, gh, `{"id":7,"login":"chief"}`)
	listed, err := m.Grants(sessionReq(owner.Value))
	if err != nil || len(listed) != 2 {
		t.Fatalf("grants = %+v %v", listed, err)
	}
	for _, g := range listed {
		switch g.ID {
		case "earlier":
			if !g.Inactive || g.CreatedByID != 0 {
				t.Fatalf("an earlier owner's grant became the renamed owner's: %+v", g)
			}
		default:
			if g.Inactive || g.CreatedByID != 7 || g.CreatedBy != "chief" {
				t.Fatalf("the owner's grant did not follow the rename: %+v", g)
			}
		}
	}
	gh.set("/user", `{"id":42,"login":"octocat"}`)
	if c, _ := signIn(t, m); c != nil {
		t.Fatal("an earlier owner's admin grant admitted someone")
	}
	// Deleting the ID file, as advised when it is damaged, keeps the owner's
	// grants: they name the current login.
	if err := os.Remove(filepath.Join(dir, OwnerIDFileName)); err != nil {
		t.Fatal(err)
	}
	if grants, err := m.activeGrants(); err != nil || len(grants) != 2 {
		// Without a pin both match by login again, as before IDs existed.
		t.Fatalf("active grants without a pin = %+v %v", grants, err)
	}
}

func TestOwnerSignInCorrectsTheBinding(t *testing.T) {
	appDir := t.TempDir()
	m, gh, _ := grantManager(t)
	m.bindingDir = appDir
	// A rename's binding update was lost, or the record was handed over.
	for _, stale := range []ownerclaim.Binding{{Owner: "old-login"}, {Owner: "BOSS"}} {
		if err := ownerclaim.WriteBinding(appDir, stale); err != nil {
			t.Fatal(err)
		}
		ownerSignIn(t, m, gh, `{"id":7,"login":"boss"}`)
		if b, ok, err := ownerclaim.ReadBinding(appDir); err != nil || !ok || b.Owner != "boss" {
			t.Fatalf("binding %+v became %+v %v %v", stale, b, ok, err)
		}
	}
	// A claim binding is a different policy and is left alone.
	if err := ownerclaim.WriteBinding(appDir, ownerclaim.Binding{Claim: true}); err != nil {
		t.Fatal(err)
	}
	ownerSignIn(t, m, gh, `{"id":7,"login":"boss"}`)
	if b, _, _ := ownerclaim.ReadBinding(appDir); !b.Claim {
		t.Fatalf("claim binding replaced: %+v", b)
	}
}

func TestClaimDropsAnEarlierOwnersPin(t *testing.T) {
	// Without a user ID no new pin is written, so the old one must be gone.
	for id, wantPin := range map[int64]string{0: "", 9: "9 operator\n"} {
		m, dir := newOwnershipManager(t, Config{Owner: "operator"})
		putState(t, dir, OwnerIDFileName, "5 operator\n")
		if err := m.claimOwner("operator", id, ""); err != nil {
			t.Fatal(err)
		}
		if got := readState(dir, OwnerIDFileName); got != wantPin {
			t.Fatalf("id %d: owner id pin = %q", id, got)
		}
		if owner, ok, err := m.readOwner(); err != nil || !ok || owner.ID == 5 || !owner.admits("operator", id) {
			t.Fatalf("id %d: owner = %+v %v %v", id, owner, ok, err)
		}
	}
}

// An earlier owner, account 5, was called "chief" and left a grant and
// sessions behind. The current owner, boss (account 7), renames to chief.
func earlierOwnerChief(t *testing.T) (*Manager, *fakeGitHub, string) {
	earlier := AccessGrant{ID: "earlier", Kind: "user", Name: "octocat", GitHubID: 42, Role: "admin", CreatedBy: "Chief"}
	m, gh, dir := grantManager(t, earlier, teamGrant("viewer"))
	m.mu.Lock()
	m.sessions["legacy"] = session{Login: "chief", Token: "t", CSRF: "c", ExpiresAt: time.Now().Add(time.Hour)}
	m.sessions["stored"] = session{Login: "chief", UserID: 5, Token: "t", CSRF: "c", ExpiresAt: time.Now().Add(time.Hour)}
	m.mu.Unlock()
	return m, gh, dir
}

func expectOnlyTheRenamedOwner(t *testing.T, m *Manager, gh *fakeGitHub, dir string) {
	t.Helper()
	for _, sid := range []string{"legacy", "stored"} {
		if p, ok := m.Authenticate(sessionReq(sid)); ok {
			t.Fatalf("the earlier owner's %s session authenticated: %+v", sid, p)
		}
	}
	owner, code := ownerSignIn(t, m, gh, `{"id":7,"login":"chief"}`)
	if owner == nil {
		t.Fatalf("the renamed owner was refused: %d", code)
	}
	if record, pin := readState(dir, OwnerFileName), readState(dir, OwnerIDFileName); record != "chief\n" || pin != "7 chief\n" {
		t.Fatalf("record = %q, pin = %q", record, pin)
	}
	grants, err := m.readGrants()
	if err != nil || len(grants) != 2 {
		t.Fatalf("grants = %+v %v", grants, err)
	}
	for _, g := range grants {
		if earlier := g.ID == "earlier"; earlier != (g.CreatedByID == 0) || !earlier && g.CreatedBy != "chief" {
			t.Fatalf("grant after the rename: %+v", g)
		}
	}
	gh.set("/user", `{"id":42,"login":"octocat"}`)
	if c, _ := signIn(t, m); c != nil {
		t.Fatal("the earlier owner's admin grant admitted someone")
	}
	if c, _ := ownerSignIn(t, m, gh, `{"id":5,"login":"chief"}`); c != nil {
		t.Fatal("the earlier owner signed in as owner")
	}
}

func TestRenameToAnEarlierOwnersLogin(t *testing.T) {
	m, gh, dir := earlierOwnerChief(t)
	ownerSignIn(t, m, gh, `{"id":7,"login":"boss"}`)
	ownerSignIn(t, m, gh, `{"id":7,"login":"chief"}`)
	expectOnlyTheRenamedOwner(t, m, gh, dir)
}

func TestInterruptedRenameNeverUnpinsTheOwner(t *testing.T) {
	for name, record := range map[string]string{
		"before the owner record was replaced": "boss\n",
		"after the owner record was replaced":  "chief\n",
	} {
		m, gh, dir := earlierOwnerChief(t)
		before, _ := ownerSignIn(t, m, gh, `{"id":7,"login":"boss"}`)
		// The rename stopped here: the pin names both logins.
		putState(t, dir, OwnerFileName, record)
		putState(t, dir, OwnerIDFileName, "7 boss chief\n")
		if p, ok := principalFor(m, before); !ok || p.Granted {
			t.Fatalf("%s: the owner's session = %+v %v", name, p, ok)
		}
		if got := readState(dir, OwnerIDFileName); got != "7 boss chief\n" {
			t.Fatalf("%s: a request rewrote the pin to %q", name, got)
		}
		expectOnlyTheRenamedOwner(t, m, gh, dir)
		if _, ok := principalFor(m, before); !ok {
			t.Fatalf("%s: the owner's other browser lost its session", name)
		}
	}
}

func TestGrantAddedWhileTheOwnerIsPinnedIsActive(t *testing.T) {
	m, gh, dir := grantManager(t)
	m.mu.Lock()
	m.sessions["owner"] = session{Login: "boss", UserID: 7, Token: "t", CSRF: "c", ExpiresAt: time.Now().Add(time.Hour)}
	m.pinRetryAt = time.Now().Add(time.Hour) // this request does not pin
	m.mu.Unlock()
	gh.set("/users/hubot", `{"id":9,"login":"hubot","type":"User"}`)
	gh.hook = func(path string) {
		if path == "/users/hubot" { // another request pins meanwhile
			putState(t, dir, OwnerIDFileName, "7 boss\n")
		}
	}
	r := sessionReq("owner")
	r.Method = http.MethodPost
	r.Header.Set("X-RunnerHub-CSRF", "c")
	g, err := m.AddGrant(r, "user", "hubot", "viewer")
	if err != nil || g.CreatedByID != 7 {
		t.Fatalf("added grant = %+v %v", g, err)
	}
	if active, err := m.activeGrants(); err != nil || len(active) != 1 {
		t.Fatalf("the new grant is inactive: %+v %v", active, err)
	}
	// The record is handed over during the GitHub call: nothing is stored.
	gh.hook = func(path string) {
		if path == "/users/hubot" {
			putState(t, dir, OwnerFileName, "heir\n")
		}
	}
	gh.set("/users/hubot", `{"id":10,"login":"hubot2","type":"User"}`)
	if _, err := m.AddGrant(r, "user", "hubot", "admin"); err == nil {
		t.Fatal("a previous owner added a grant")
	}
	if grants, _ := m.readGrants(); len(grants) != 1 {
		t.Fatalf("grants = %+v", grants)
	}
}

func TestSessionsSurviveARenameInProgress(t *testing.T) {
	m, gh, _ := grantManager(t, userGrant("viewer"))
	guest, _ := signIn(t, m)
	boss, _ := ownerSignIn(t, m, gh, `{"id":7,"login":"boss"}`)
	// Requests arrive throughout the rename, between its file writes too.
	stop, polled := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(polled)
		for {
			select {
			case <-stop:
				return
			default:
				principalFor(m, boss)
				principalFor(m, guest)
			}
		}
	}()
	for i, login := range []string{"chief", "boss", "chief", "boss", "chief"} {
		if c, code := ownerSignIn(t, m, gh, `{"id":7,"login":"`+login+`"}`); c == nil {
			t.Fatalf("rename %d refused: %d", i, code)
		}
	}
	close(stop)
	<-polled
	m.mu.Lock()
	_, owner := m.sessions[boss.Value]
	_, granted := m.sessions[guest.Value]
	m.mu.Unlock()
	if !owner || !granted {
		t.Fatalf("sessions ended by a rename: owner kept=%v, granted kept=%v", owner, granted)
	}
}

func TestRepeatedRenamesNeverAdoptAnEarlierOwnersGrants(t *testing.T) {
	m, gh, dir := earlierOwnerChief(t)
	for _, login := range []string{"boss", "chief", "third", "chief", "boss"} {
		if c, code := ownerSignIn(t, m, gh, `{"id":7,"login":"`+login+`"}`); c == nil {
			t.Fatalf("owner refused as %s: %d", login, code)
		}
		grants, err := m.readGrants()
		if err != nil || len(grants) != 2 {
			t.Fatalf("as %s: grants = %+v %v", login, grants, err)
		}
		for _, g := range grants {
			if earlier := g.ID == "earlier"; earlier != (g.CreatedByID == 0) || earlier && g.CreatedBy != "Chief" || !earlier && g.CreatedBy != login {
				t.Fatalf("as %s: grant = %+v", login, g)
			}
		}
		gh.set("/user", `{"id":42,"login":"octocat"}`)
		if c, _ := signIn(t, m); c != nil {
			t.Fatalf("as %s: the earlier owner's admin grant admitted someone", login)
		}
	}
	if got := readState(dir, OwnerIDFileName); got != "7 boss\n" {
		t.Fatalf("owner id pin = %q", got)
	}
}

// Every state write of two renames in a row fails once. Whatever is left on
// disk, the owner stays identified by ID, nobody else gets in, and the owner's
// next sign-in completes the rename.
func TestFailedRenameWritesNeverUnpinTheOwner(t *testing.T) {
	realWrite := writeState
	t.Cleanup(func() { writeState = realWrite })
	renames := []string{"chief", "third", "boss", "chief"}
	for failAt := 0; ; failAt++ {
		m, gh, dir := earlierOwnerChief(t)
		ownerSignIn(t, m, gh, `{"id":7,"login":"boss"}`)
		writes, failed := 0, false
		writeState = func(path string, data []byte) error {
			// Session files are written elsewhere; only owner state counts.
			writes++
			if writes-1 == failAt {
				failed = true
				return errors.New("disk full")
			}
			if err := realWrite(path, data); err != nil {
				return err
			}
			// The pin must cover the record after every single write, not
			// only once a sign-in has finished.
			if owner, ok, err := m.readOwner(); err != nil || !ok || owner.ID != 7 {
				t.Fatalf("write %d failed; after a later write: owner = %+v %v %v (record %q, pin %q)", failAt,
					owner, ok, err, readState(dir, OwnerFileName), readState(dir, OwnerIDFileName))
			}
			return nil
		}
		for _, login := range renames {
			ownerSignIn(t, m, gh, `{"id":7,"login":"`+login+`"}`)
			owner, ok, err := m.readOwner()
			if err != nil || !ok || owner.ID != 7 {
				t.Fatalf("write %d failed, signing in as %s: owner = %+v %v %v (record %q, pin %q)", failAt, login,
					owner, ok, err, readState(dir, OwnerFileName), readState(dir, OwnerIDFileName))
			}
			for _, sid := range []string{"legacy", "stored"} {
				if _, ok := m.Authenticate(sessionReq(sid)); ok {
					t.Fatalf("write %d failed: the earlier owner's %s session authenticated", failAt, sid)
				}
			}
		}
		writeState = realWrite
		if !failed {
			if failAt < 8 {
				t.Fatalf("only %d state writes over %d renames", writes, len(renames))
			}
			break
		}
		expectOnlyTheRenamedOwner(t, m, gh, dir)
	}
}

// interceptPinRead runs change just before the n-th read of the ID file, as
// if another request wrote the state between this one's two file reads.
func interceptPinRead(t *testing.T, n int, change func()) {
	t.Helper()
	real, reads := readRegular, 0
	t.Cleanup(func() { readRegular = real })
	readRegular = func(path string) ([]byte, error) {
		if filepath.Base(path) == OwnerIDFileName {
			if reads++; reads == n {
				change()
			}
		}
		return real(path)
	}
}

func TestOwnerReadSeesARenameThatLandsBetweenItsFileReads(t *testing.T) {
	m, _, dir := grantManager(t)
	putState(t, dir, OwnerIDFileName, "7 boss\n")
	// The record is read as "boss"; a whole rename completes before the pin
	// is read. Unnoticed, that reads as "boss" without a pin, which an earlier
	// holder of that login would match.
	interceptPinRead(t, 1, func() {
		putState(t, dir, OwnerFileName, "chief\n")
		putState(t, dir, OwnerIDFileName, "7 chief\n")
	})
	if owner, ok, err := m.readOwner(); err != nil || !ok || owner.Login != "chief" || owner.ID != 7 {
		t.Fatalf("owner = %+v %v %v, want chief pinned to 7", owner, ok, err)
	}
}

func TestOwnerReadFailsWhenTheRecordNeverSettles(t *testing.T) {
	m, _, dir := grantManager(t)
	putState(t, dir, OwnerIDFileName, "7 boss\n")
	// Every read of the record finds a different login, none of which the
	// pin names. No answer is better than an unpinned one.
	real, reads := readRegular, 0
	t.Cleanup(func() { readRegular = real })
	readRegular = func(path string) ([]byte, error) {
		if filepath.Base(path) == OwnerFileName {
			reads++
			return []byte("login-" + strconv.Itoa(reads) + "\n"), nil
		}
		return real(path)
	}
	if owner, ok, err := m.readOwner(); err == nil || ok {
		t.Fatalf("owner = %+v %v %v, want an error", owner, ok, err)
	}
}

func TestOwnerReadAnswersAfterAManualHandover(t *testing.T) {
	m, _, dir := grantManager(t)
	// The pin still names the previous owner until the new one signs in.
	putState(t, dir, OwnerFileName, "heir\n")
	putState(t, dir, OwnerIDFileName, "7 boss\n")
	if _, _, pinForAnother, _ := m.readOwnerOnce(); !pinForAnother {
		t.Fatal("a pin that names another login was not reported")
	}
	if owner, ok, err := m.readOwner(); err != nil || !ok || owner.Login != "heir" || owner.ID != 0 {
		t.Fatalf("handover state: %+v %v %v", owner, ok, err)
	}
}
