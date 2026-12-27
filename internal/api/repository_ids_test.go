package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
)

// movedCatalog is a GitHub on which repositories were renamed: live holds the
// current names, redirects the earlier ones that nobody has taken since.
type movedCatalog struct {
	orgPoolCatalog
	live, redirects map[string]int64
	resolveErr      error
	resolved        []string
}

func (c *movedCatalog) GetRepository(_ context.Context, owner, name string) (githubrunner.Repository, error) {
	id := c.live[strings.ToLower(owner+"/"+name)]
	if id == 0 {
		return githubrunner.Repository{}, store.ErrNotFound
	}
	return githubrunner.Repository{ID: id, FullName: owner + "/" + name, Private: true}, nil
}

func (c *movedCatalog) ForOrganizationInstallation(context.Context, core.GitHubScope, int64) (githubrunner.Catalog, error) {
	return c, c.installationErr
}

func (c *movedCatalog) ResolveRepository(_ context.Context, scope core.GitHubScope, installation int64, name string) (int64, error) {
	c.resolved = append(c.resolved, name)
	if c.resolveErr != nil {
		return 0, c.resolveErr
	}
	id := c.live[strings.ToLower(name)]
	if id == 0 {
		id = c.redirects[strings.ToLower(name)]
	}
	// Without an installation, GitHub is asked for the one on the repository.
	if scope.Kind == core.ScopeRepository && installation == 0 && c.live[strings.ToLower(scope.Owner+"/"+scope.Repository)] == 0 {
		return 0, errors.New("no installation")
	}
	return id, nil
}

const (
	poolsRoute   = "/api/v1/pools"
	connectRoute = "/api/v1/github/connect"
)

// renamedRepository sets up acme/old, ID 5, which GitHub now calls acme/new.
func renamedRepository(t *testing.T, saved ...core.RunnerPool) (*Service, *store.SQLite, *movedCatalog) {
	t.Helper()
	svc, db := setupScaleJITTestService(t, saved...)
	c := &movedCatalog{
		orgPoolCatalog: sharedCatalog(),
		live:           map[string]int64{"acme/new": 5, "other/moved": 5, "acme/unrelated": 8},
		redirects:      map[string]int64{"acme/old": 5},
	}
	svc.Catalog = c
	svc.Policy.AllowPrivileged = true
	svc.GitHubAuth = newPreflightGitHubManager(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user/installations":
			fmt.Fprint(w, `{"installations":[{"id":7,"account":{"login":"acme","type":"Organization"}}]}`)
		case "/user/installations/7/repositories":
			var repos []map[string]any
			for name, id := range c.live {
				repos = append(repos, map[string]any{"id": id, "full_name": name, "private": true})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"repositories": repos})
		default:
			http.NotFound(w, r)
		}
	})
	svc.Auth = auth.New(auth.Config{APIKeys: map[string]auth.Principal{
		"admin": {Name: "admin", Role: auth.RoleAdmin}, "operator": {Name: "operator", Role: auth.RoleOperator}}})
	hosts, err := db.ListHosts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	egressRequest(t, svc, "admin", http.MethodPatch, "/api/v1/hosts/"+hosts[0].ID, map[string]any{"tags": map[string]string{"fast": "true"}}, 200)
	return svc, db, c
}

// send uses the browser session for GitHub lookups; the key decides the role.
func sendAs(t *testing.T, svc *Service, role, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(method, path, bytes.NewReader(b))
	orgOwnerSession(r)
	r.Header.Set("Authorization", "Bearer "+role)
	w := httptest.NewRecorder()
	svc.Handler().ServeHTTP(w, r)
	return w
}

func repositoryPoolAt(id, name string, repositoryID int64, edit func(*core.RunnerPool)) core.RunnerPool {
	p := trustedRepository()
	p.ID, p.Name, p.Labels, p.ScaleSetName = id, id, []string{id}, id
	p.Scope.Owner, p.Scope.Repository, _ = strings.Cut(name, "/")
	p.SetRepositoryID(name, repositoryID)
	if edit != nil {
		edit(&p)
	}
	return p
}

func restrictPool(p *core.RunnerPool) { p.EgressPolicy = core.EgressInternetOnly }

func TestNetworkRestrictionFollowsRepository(t *testing.T) {
	onForm := func(name string, extra map[string]any) map[string]any {
		body := map[string]any{"installationId": 7, "repository": name}
		maps.Copy(body, extra)
		return body
	}
	restricted := repositoryPoolAt("restricted", "acme/old", 5, restrictPool)
	older := repositoryPoolAt("restricted", "acme/old", 0, restrictPool)
	shared := func(id int64) core.RunnerPool {
		return repositoryPoolAt("restricted", "acme/old", 0, func(p *core.RunnerPool) {
			restrictPool(p)
			p.Scope = core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"}
			p.AllowedRepositories = []string{"acme/unrelated-too", "Acme/Old"}
			p.SetRepositoryID("acme/unrelated-too", 77)
			p.SetRepositoryID("acme/old", id)
		})
	}
	open := func(name string) core.RunnerPool { return repositoryPoolAt("open", name, 0, nil) }
	forged := open("acme/new")
	forged.GitHubRepositoryIDs = map[string]int64{"acme/new": 8}
	moved := func(name string) core.RunnerPool { return repositoryPoolAt("restricted", name, 0, restrictPool) }
	offline := func(c *movedCatalog) { c.resolveErr = errors.New("GitHub is down") }
	takenOver := func(c *movedCatalog) { c.live["acme/old"] = 9 }

	for _, tc := range []struct {
		name            string
		saved           core.RunnerPool
		change          func(*movedCatalog)
		path            string
		body            any
		operator, admin int
	}{
		{"API", restricted, nil, poolsRoute, open("acme/new"), 403, 201},
		{"API, ID made up by the caller", restricted, nil, poolsRoute, forged, 403, 201},
		{"connect", restricted, nil, connectRoute, onForm("acme/new", nil), 403, 202},
		{"custom profile", restricted, nil, "/api/v1/github/profile", onForm("acme/new", map[string]any{"name": "fast", "enabled": true, "tags": []string{"fast"}}), 403, 202},
		{"publisher", restricted, nil, "/api/v1/github/publisher", onForm("acme/new", map[string]any{"enabled": true}), 403, 202},
		{"transferred", restricted, nil, poolsRoute, open("other/moved"), 403, 201},
		{"shared pool", shared(5), nil, poolsRoute, open("acme/new"), 403, 201},
		{"known ID needs no lookup", restricted, offline, poolsRoute, open("acme/unrelated"), 201, 201},

		{"older pool", older, nil, poolsRoute, open("acme/new"), 403, 201},
		{"older pool, connect", older, nil, connectRoute, onForm("acme/new", nil), 403, 202},
		{"older pool, transferred", older, nil, poolsRoute, open("other/moved"), 403, 201},
		{"older shared pool", shared(0), nil, poolsRoute, open("acme/new"), 403, 201},
		{"older pool, failed lookup", older, offline, poolsRoute, open("acme/new"), 403, 201},
		{"older pool, unrelated repository", older, nil, poolsRoute, open("acme/unrelated"), 201, 201},

		{"old name taken over", restricted, takenOver, poolsRoute, open("acme/old"), 403, 201},
		{"new name while the old one is taken over", restricted, takenOver, poolsRoute, open("acme/new"), 403, 201},
		{"restricted pool given to the repository that took the name", restricted, takenOver, poolsRoute, moved("acme/old"), 403, 201},

		{"restricted pool moved to the new name", restricted, nil, poolsRoute, moved("acme/new"), 201, 201},
		{"older restricted pool moved to the new name", older, nil, poolsRoute, moved("acme/new"), 201, 201},
		{"older restricted pool, failed lookup", older, offline, poolsRoute, moved("acme/new"), 403, 201},
		{"restricted pool moved to another repository", restricted, nil, poolsRoute, moved("acme/unrelated"), 403, 201},

		{"no restriction, failed lookup", open("acme/old"), offline, poolsRoute, repositoryPoolAt("second", "acme/new", 0, nil), 201, 201},
	} {
		for role, want := range map[string]int{"operator": tc.operator, "admin": tc.admin} {
			t.Run(tc.name+" as "+role, func(t *testing.T) {
				svc, _, catalog := renamedRepository(t, tc.saved)
				if tc.change != nil {
					tc.change(catalog)
				}
				w := sendAs(t, svc, role, http.MethodPost, tc.path, tc.body)
				if w.Code != want || want == 403 && !strings.Contains(w.Body.String(), "admin role required") {
					t.Fatalf("got %d want %d: %s", w.Code, want, w.Body)
				}
			})
		}
	}
}

// A form that names the renamed repository edits the pool it already has.
func TestFormsFindRenamedRepository(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		body       map[string]any
	}{
		{"runnerhub", connectRoute, map[string]any{}},
		{"runnerhub-fast", "/api/v1/github/profile", map[string]any{"name": "fast", "enabled": true, "tags": []string{"fast"}}},
		{publisherScaleSetName, "/api/v1/github/publisher", map[string]any{"enabled": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, db, _ := renamedRepository(t, repositoryPoolAt(tc.name, "acme/old", 5, restrictPool))
			// A custom profile is saved only if a host can enforce its restriction.
			hosts, err := db.ListHosts(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			hosts[0].SystemTags = map[string]string{"isolation.container-trusted": "true", core.EgressInternetOnlyTag: "true"}
			if err := db.UpsertHost(t.Context(), hosts[0]); err != nil {
				t.Fatal(err)
			}
			tc.body["installationId"], tc.body["repository"] = 7, "acme/new"
			if w := sendAs(t, svc, "operator", http.MethodPost, tc.path, tc.body); w.Code != 202 {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			pools, err := db.ListPools(t.Context())
			if err != nil || len(pools) != 1 {
				t.Fatalf("pools=%+v err=%v", pools, err)
			}
			p := pools[0]
			if p.ID != tc.name || p.Scope.Repository != "new" || !p.RestrictsEgress() || !maps.Equal(p.GitHubRepositoryIDs, map[string]int64{"acme/new": 5}) {
				t.Fatalf("pool did not follow its repository: %+v", p)
			}
		})
	}
}

// The dashboard doesn't recognize a renamed repository's pool and sends the
// Connect defaults with createOnly. The pool must follow the repository and keep
// its settings, not be refused as already connected.
func TestCreateOnlyConnectFollowsRename(t *testing.T) {
	body := map[string]any{"installationId": 7, "repository": "acme/new", "createOnly": true, "maxConcurrency": 2,
		"isolation": "container-trusted", "autoTuneResources": false, "resources": map[string]any{"cpuMillis": 2500, "memoryBytes": 4 << 30}}
	for _, tc := range []struct {
		name, saved, want string
		disabled          bool
	}{
		{"default name", runnerPoolName("acme", "old"), runnerPoolName("acme", "new"), false},
		{"own name", "release-builders", "release-builders", false},
		{"disabled", "release-builders", "release-builders", true},
	} {
		for _, role := range []string{"operator", "admin"} {
			t.Run(tc.name+" as "+role, func(t *testing.T) {
				svc, db, _ := renamedRepository(t, repositoryPoolAt("runnerhub", "acme/old", 5, func(p *core.RunnerPool) {
					restrictPool(p)
					p.AutoTuneResources = true
					p.Name, p.ScaleSetDisabled, p.GitHubInstallationID = tc.saved, tc.disabled, 7
					p.MaxConcurrency, p.Resources.CPUMillis = 6, 8000
					p.MinIdle, p.MaxIdleAgeSeconds, p.AdaptiveWarmMax = 1, 900, 2
				}))
				if w := sendAs(t, svc, role, http.MethodPost, connectRoute, body); w.Code != 202 {
					t.Fatalf("%d %s", w.Code, w.Body)
				}
				pools, err := db.ListPools(t.Context())
				if err != nil || len(pools) != 1 {
					t.Fatalf("pools=%+v err=%v", pools, err)
				}
				p := pools[0]
				if p.ID != "runnerhub" || p.Name != tc.want || p.Scope.Repository != "new" || !p.RestrictsEgress() || p.ScaleSetDisabled ||
					p.MaxConcurrency != 6 || p.Resources.CPUMillis != 8000 || p.MinIdle != 1 || p.MaxIdleAgeSeconds != 900 || p.AdaptiveWarmMax != 2 || !maps.Equal(p.GitHubRepositoryIDs, map[string]int64{"acme/new": 5}) {
					t.Fatalf("pool did not follow its repository with its settings: %+v", p)
				}
				if !p.AutoTuneResources {
					t.Fatal("automatic sizing was turned off")
				}
				if w := sendAs(t, svc, role, http.MethodPost, connectRoute, body); w.Code != 409 {
					t.Fatalf("connected pool: %d %s", w.Code, w.Body)
				}
			})
		}
	}
}

func TestPreflightKnowsRenamedRestrictedRepository(t *testing.T) {
	for _, id := range []int64{5, 0} {
		svc, _, _ := renamedRepository(t, repositoryPoolAt("restricted", "acme/old", id, restrictPool))
		for role, want := range map[string]bool{"operator": true, "admin": false} {
			w := sendAs(t, svc, role, http.MethodPost, "/api/v1/onboarding/preflight", map[string]any{"repository": "acme/new"})
			if got := strings.Contains(w.Body.String(), "restricted-network-profile"); w.Code != 200 || got != want {
				t.Errorf("ID %d as %s: refused=%t want %t: %d %s", id, role, got, want, w.Code, w.Body)
			}
			w = sendAs(t, svc, role, http.MethodPost, "/api/v1/onboarding/preflight", map[string]any{"repository": "acme/unrelated"})
			if w.Code != 200 || strings.Contains(w.Body.String(), "restricted-network-profile") {
				t.Errorf("ID %d as %s: an unrelated repository is refused: %d %s", id, role, w.Code, w.Body)
			}
		}
	}
}

// An open pool can end up serving a restricted repository without any edit, when
// that repository is given the name the open pool was saved with.
func TestOpenPoolStopsWhenRestrictedRepositoryTakesItsName(t *testing.T) {
	for _, saved := range []int64{9, 0} {
		t.Run(fmt.Sprint("saved ID ", saved), func(t *testing.T) { testOpenPoolStops(t, saved) })
	}
}

func testOpenPoolStops(t *testing.T, saved int64) {
	open := repositoryPoolAt("open", "acme/new", saved, nil)
	svc, db, _ := renamedRepository(t, open, repositoryPoolAt("restricted", "acme/old", 5, restrictPool))
	listed := func() bool {
		t.Helper()
		w := sendAs(t, svc, "admin", http.MethodGet, "/api/v1/scalesets/configs", nil)
		var out []scaleSetConfigResponse
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		return slices.ContainsFunc(out, func(c scaleSetConfigResponse) bool { return c.PoolID == "open" })
	}
	svc.GitHub = &recordingGitHub{}
	// GitHub's waiting jobs wake no host once the listener has asked for its pools.
	wakes := func() bool {
		now := time.Now().UTC()
		pools, err := db.ListPools(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		needed, _ := svc.wakeDemand(scheduler.NewWakePlanner(nil, nil, nil, now), svc.wakePools(pools, now), nil, now)
		return needed["open"] > 0
	}
	svc.recordListenerReport("open", "ready", "", &listenerJobs{Available: 1, ObservedAt: time.Now().UTC()})
	if !wakes() || listed() || wakes() {
		t.Fatal("a stopped pool must not wake a host")
	}
	resize := map[string]any{"maxConcurrency": 3}
	if w := sendAs(t, svc, "operator", http.MethodPatch, "/api/v1/pools/open/resources", resize); w.Code != 409 || !strings.Contains(w.Body.String(), "restricted") {
		t.Fatalf("edit: %d %s", w.Code, w.Body)
	}
	if w := sendAs(t, svc, "admin", http.MethodPost, "/api/v1/pools/open/workers", map[string]any{}); w.Code != 403 || !strings.Contains(w.Body.String(), "restricted") {
		t.Fatalf("worker started: %d %s", w.Code, w.Body)
	}
	for _, status := range []string{svc.scaleSetStatusSnapshot()["open"].Detail, sendAs(t, svc, "admin", http.MethodPatch, "/api/v1/pools/open/resources", resize).Body.String()} {
		if listed() || status != "" && (!strings.Contains(status, "restrict or disable this pool") || !strings.Contains(status, "network access of this pool")) {
			t.Fatalf("the refusal does not say what a reconnect does: %s", status)
		}
	}
	preflight := sendAs(t, svc, "admin", http.MethodPost, "/api/v1/onboarding/preflight", map[string]any{"repository": "acme/new", "profile": "custom", "scaleSetName": "open"})
	if !strings.Contains(preflight.Body.String(), "network-restriction-bypassed") || !strings.Contains(preflight.Body.String(), keepRestrictionHint) {
		t.Fatalf("preflight: %s", preflight.Body)
	}
	if listed() {
		t.Fatal("the listener still serves the pool")
	}
	if w := sendAs(t, svc, "operator", http.MethodPost, poolsRoute, open); w.Code != 403 {
		t.Fatalf("operator reconnect: %d %s", w.Code, w.Body)
	}
	// An admin decides, and the pool is then bound to the repository it serves.
	if w := sendAs(t, svc, "admin", http.MethodPost, poolsRoute, open); w.Code != 201 || !strings.Contains(w.Body.String(), `"notice":"Check the network access: pool \"restricted\"`) {
		t.Fatalf("admin reconnect: %d %s", w.Code, w.Body)
	}
	if p, err := db.GetPool(t.Context(), "open"); err != nil || p.RepositoryID("acme/new") != 5 {
		t.Fatalf("pool=%+v err=%v", p, err)
	}
	if w := sendAs(t, svc, "operator", http.MethodPatch, "/api/v1/pools/open/resources", resize); w.Code != 200 || !listed() {
		t.Fatalf("after the reconnect: %d %s", w.Code, w.Body)
	}
}

// Moving the restricted pool next to a stopped open one would make that an ordinary
// neighbour, which starts again.
func TestMovingRestrictedPoolDoesNotReleaseOpenOne(t *testing.T) {
	const profile, publisher = "/api/v1/github/profile", "/api/v1/github/publisher"
	form := func(extra map[string]any) map[string]any {
		body := map[string]any{"installationId": 7, "repository": "acme/new"}
		maps.Copy(body, extra)
		return body
	}
	for _, tc := range []struct {
		name, pool, path string
		body             any
	}{
		{"connect", "runnerhub", connectRoute, form(nil)},
		{"publisher", publisherScaleSetName, publisher, form(map[string]any{"enabled": true})},
		{"API", "runnerhub", poolsRoute, repositoryPoolAt("runnerhub", "acme/new", 0, restrictPool)},
	} {
		for _, savedID := range []int64{0, 9} { // A rollback can drop the 9 later.
			for _, restrictedID := range []int64{5, 0} {
				if restrictedID == 0 && tc.path != poolsRoute {
					continue // Without its ID the forms do not find the pool, so they add another.
				}
				t.Run(fmt.Sprintf("%s, open pool's ID %d, restricted pool's ID %d", tc.name, savedID, restrictedID), func(t *testing.T) {
					restricted := repositoryPoolAt(tc.pool, "acme/old", restrictedID, restrictPool)
					svc, db, _ := renamedRepository(t, repositoryPoolAt("open", "acme/new", savedID, nil), restricted)
					// Nobody has tried to start the open pool yet.
					w := sendAs(t, svc, "operator", http.MethodPost, tc.path, tc.body)
					if w.Code != 403 || !strings.Contains(w.Body.String(), `pool \"open\" already has the new name`) {
						t.Fatalf("operator: %d %s", w.Code, w.Body)
					}
					// The background lookups and a restart change nothing.
					b := repositoryIDBackfill{s: svc, attempted: map[string]time.Time{}}
					for range 4 {
						if err := b.once(t.Context(), time.Now()); err != nil {
							t.Fatal(err)
						}
					}
					svc.GitHub = &recordingGitHub{}
					start := func() *httptest.ResponseRecorder {
						return sendAs(t, svc, "operator", http.MethodPost, "/api/v1/pools/open/workers", map[string]any{})
					}
					if w := start(); w.Code != 403 || !strings.Contains(w.Body.String(), "restricts") {
						t.Fatalf("the open pool starts: %d %s", w.Code, w.Body)
					}
					if p, err := db.GetPool(t.Context(), "open"); err != nil || p.RepositoryID("acme/new") != savedID {
						t.Fatalf("pool=%+v err=%v", p, err)
					}
					w = sendAs(t, svc, "admin", http.MethodPost, tc.path, tc.body)
					if w.Code >= 300 || !strings.Contains(w.Body.String(), `"notice":"Check the network access: pool \"open\" already has the new name`) {
						t.Fatalf("admin: %d %s", w.Code, w.Body)
					}
				})
			}
		}
	}
}

// What the refusal asks for makes the move possible.
func TestRestrictedPoolMovesOnceTheOpenOneIsSettled(t *testing.T) {
	for name, edit := range map[string]func(*core.RunnerPool){
		"restricted": restrictPool,
		"disabled":   func(p *core.RunnerPool) { p.ScaleSetDisabled = true },
		// An admin reconnected it, which records the ID.
		"accepted": func(p *core.RunnerPool) { p.SetRepositoryID("acme/new", 5) },
	} {
		svc, _, _ := renamedRepository(t, repositoryPoolAt("open", "acme/new", 0, edit), repositoryPoolAt("runnerhub", "acme/old", 5, restrictPool))
		if w := sendAs(t, svc, "operator", http.MethodPost, connectRoute, map[string]any{"installationId": 7, "repository": "acme/new"}); w.Code != 202 {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
}

// Disabling a pool is never refused, so it must not move it either.
func TestDisablingRenamedPoolDoesNotMoveIt(t *testing.T) {
	for id, path := range map[string]string{publisherScaleSetName: "/api/v1/github/publisher", "runnerhub-fast": "/api/v1/github/profile"} {
		svc, db, _ := renamedRepository(t, repositoryPoolAt("open", "acme/new", 0, nil), repositoryPoolAt(id, "acme/old", 5, restrictPool))
		body := map[string]any{"installationId": 7, "repository": "acme/new", "enabled": false}
		if id == "runnerhub-fast" {
			body["name"] = "fast"
		}
		if w := sendAs(t, svc, "operator", http.MethodPost, path, body); w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		if p, err := db.GetPool(t.Context(), id); err != nil || !p.ScaleSetDisabled || p.Scope.Repository != "old" || p.RepositoryID("acme/old") != 5 {
			t.Errorf("pool=%+v err=%v", p, err)
		}
	}
}

func TestOwnerIsToldAboutLooserPoolOfAddedRepository(t *testing.T) {
	svc, db := setupScaleJITTestService(t, repositoryPoolAt("open", "acme/app", 0, nil))
	svc.Catalog = sharedCatalog()
	svc.GitHubAuth = newPreflightGitHubManager(t, orgDiscovery)
	if got := orgRequest(t, svc, orgRoute, orgEnable, 202); strings.Contains(got, `"notice"`) {
		t.Fatalf("notice for an open pool: %s", got)
	}
	pools, err := db.ListPools(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pools {
		if p.Scope.Kind == core.ScopeOrganization {
			p.EgressPolicy, p.AllowedRepositories, p.GitHubRepositoryIDs = core.EgressInternetOnly, []string{"acme/old"}, map[string]int64{"acme/old": 5}
			if err := db.UpsertPool(t.Context(), p); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := orgRequest(t, svc, orgRoute, orgEnable, 202); !strings.Contains(got, `"notice":"Check the network access: pool \"open\"`) {
		t.Fatalf("no notice: %s", got)
	}
}

func TestOwnerIsToldAboutLooserPoolOfNewPool(t *testing.T) {
	svc, _ := setupScaleJITTestService(t, repositoryPoolAt("open", "acme/app", 0, nil))
	svc.Catalog = sharedCatalog()
	svc.GitHubAuth = newPreflightGitHubManager(t, orgDiscovery)
	restricted := strings.Replace(orgEnable, `"enabled"`, `"egressPolicy":"internet-only","enabled"`, 1)
	if got := orgRequest(t, svc, orgRoute, restricted, 202); !strings.Contains(got, `"notice":"Check the network access: pool \"open\"`) {
		t.Fatalf("no notice: %s", got)
	}
}

// An admin follows the advice and restricts the pool that has the new name.
func TestRestrictingStoppedPoolSettlesIt(t *testing.T) {
	stopped := repositoryPoolAt("stopped", "acme/new", 0, nil)
	svc, db, catalog := renamedRepository(t, stopped, repositoryPoolAt("restricted", "acme/old", 5, restrictPool))
	catalog.live["acme/fresh"] = 9
	b := repositoryIDBackfill{s: svc, attempted: map[string]time.Time{}}
	now := time.Now()
	run := func(d time.Duration) {
		t.Helper()
		for end := now.Add(d); now.Before(end); now = now.Add(time.Minute) {
			if err := b.once(t.Context(), now); err != nil {
				t.Fatal(err)
			}
		}
	}
	saved := func(id, name string) (int64, string) {
		t.Helper()
		p, err := db.GetPool(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		return p.RepositoryID(name), svc.repositoryNote(p)
	}
	run(3 * 24 * time.Hour)
	if id, note := saved("stopped", "acme/new"); id != 0 || !strings.Contains(note, "now belongs to") {
		t.Fatalf("before: ID %d, note %q", id, note)
	}
	restrictPool(&stopped)
	if err := db.UpsertPool(t.Context(), stopped); err != nil {
		t.Fatal(err)
	}
	fresh := repositoryPoolAt("fresh", "acme/fresh", 0, nil)
	if err := db.UpsertPool(t.Context(), fresh); err != nil {
		t.Fatal(err)
	}
	run(65 * time.Minute)
	if id, note := saved("stopped", "acme/new"); id != 5 || note != "" {
		t.Errorf("after: ID %d, note %q", id, note)
	}
	if id, _ := saved("fresh", "acme/fresh"); id != 9 {
		t.Errorf("another open pool still has ID %d", id)
	}
}

func TestRestoredAccessToRestrictedRepositoryIsNoticedSoon(t *testing.T) {
	svc, _, catalog := renamedRepository(t, repositoryPoolAt("restricted", "acme/gone", 0, restrictPool))
	b := repositoryIDBackfill{s: svc, attempted: map[string]time.Time{}}
	start := time.Now()
	at := map[int]time.Duration{}
	for d := time.Duration(0); d < 3*24*time.Hour; d += time.Minute {
		if err := b.once(t.Context(), start.Add(d)); err != nil {
			t.Fatal(err)
		}
		at[len(catalog.resolved)] = max(at[len(catalog.resolved)], d)
	}
	n := len(catalog.resolved)
	if gap := at[n-1] - at[n-2]; gap != time.Hour {
		t.Errorf("lookups %s apart after three days, want an hour", gap)
	}
}

func TestBackfillAsksLessOftenForMissingRepositories(t *testing.T) {
	svc, db, catalog := renamedRepository(t, repositoryPoolAt("gone", "acme/gone", 0, nil))
	b := repositoryIDBackfill{s: svc, attempted: map[string]time.Time{}}
	start := time.Now()
	asked := func(from, to time.Duration) int {
		t.Helper()
		before := len(catalog.resolved)
		for at := from; at < to; at += time.Minute {
			if err := b.once(t.Context(), start.Add(at)); err != nil && catalog.resolveErr == nil {
				t.Fatal(err)
			}
		}
		return len(catalog.resolved) - before
	}
	const day = 24 * time.Hour
	if n := asked(0, time.Hour); n != 4 { // After 0, 5, 15 and 35 minutes.
		t.Errorf("%d lookups in the first hour", n)
	}
	asked(time.Hour, 4*day)
	if n := asked(4*day, 9*day); n != 5 {
		t.Errorf("%d lookups in five later days", n)
	}
	// Without an answer nothing is known about the repository.
	fresh := repositoryPoolAt("new", "acme/new", 0, nil)
	if err := db.UpsertPool(t.Context(), fresh); err != nil {
		t.Fatal(err)
	}
	catalog.resolveErr = errors.New("GitHub is down")
	if n := asked(9*day, 9*day+time.Hour); n < 12 {
		t.Errorf("only %d lookups while GitHub is down", n)
	}
	// A pool with nothing to look up yet does not take the turn of another.
	b.attempted["gone"], b.attempted["new"] = start.Add(9*day), start.Add(9*day+time.Minute)
	if n := asked(9*day+2*time.Hour, 9*day+2*time.Hour+time.Minute); n != 1 {
		t.Errorf("%d lookups for the pool that is due", n)
	}
}

func TestMissingIDIsShownOnlyWithRestrictedPools(t *testing.T) {
	gone := repositoryPoolAt("gone", "acme/gone", 0, nil)
	for want, pools := range map[bool][]core.RunnerPool{
		false: {gone},
		true:  {gone, repositoryPoolAt("restricted", "acme/old", 5, restrictPool)},
	} {
		svc, _, _ := renamedRepository(t, pools...)
		b := repositoryIDBackfill{s: svc, attempted: map[string]time.Time{}}
		if err := b.once(t.Context(), time.Now()); err != nil {
			t.Fatal(err)
		}
		w := sendAs(t, svc, "admin", http.MethodGet, "/api/v1/runtime-health", nil)
		if got := strings.Contains(w.Body.String(), "could not read GitHub's ID"); w.Code != 200 || got != want {
			t.Errorf("shown=%t want %t: %s", got, want, w.Body)
		}
	}
}

// The restricted pool may have moved to the new name, where the open one is stale.
func TestStaleOpenPoolNextToMovedRestrictedPool(t *testing.T) {
	for saved, want := range map[int64]int{9: 409, 0: 200} { // Without an ID it is an ordinary neighbour.
		svc, _, _ := renamedRepository(t, repositoryPoolAt("open", "acme/new", saved, nil), repositoryPoolAt("restricted", "acme/new", 5, restrictPool))
		if w := sendAs(t, svc, "operator", http.MethodPatch, "/api/v1/pools/open/resources", map[string]any{"maxConcurrency": 3}); w.Code != want {
			t.Errorf("saved ID %d: %d %s", saved, w.Code, w.Body)
		}
	}
}

// Restricting the pool is the alternative that the refusal names.
func TestPoolWithTakenNameCanBeRestricted(t *testing.T) {
	svc, _, _ := renamedRepository(t, repositoryPoolAt("open", "acme/new", 9, nil), repositoryPoolAt("restricted", "acme/old", 5, restrictPool))
	for _, body := range []map[string]any{{"egressPolicy": core.EgressInternetOnly}, {"maxConcurrency": 3}} {
		if w := sendAs(t, svc, "admin", http.MethodPatch, "/api/v1/pools/open/resources", body); w.Code != 200 {
			t.Fatalf("%v: %d %s", body, w.Code, w.Body)
		}
	}
}

// Once the restricted pool has its repository ID, opening it again is not refused.
func TestAdminIsToldWhenLooseningSettledPool(t *testing.T) {
	const route = "/api/v1/pools/stopped/resources"
	svc, db, _ := renamedRepository(t, repositoryPoolAt("stopped", "acme/new", 0, nil), repositoryPoolAt("restricted", "acme/old", 5, restrictPool))
	edit := func(role string, body map[string]any, code int, notice string) {
		t.Helper()
		w := sendAs(t, svc, role, http.MethodPatch, route, body)
		var got savedPool
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != code {
			t.Fatalf("%v: %d %s", body, w.Code, w.Body)
		}
		if notice == "" && got.Notice != "" || !strings.Contains(got.Notice, notice) {
			t.Fatalf("%v: notice %q, want %q", body, got.Notice, notice)
		}
	}
	open := map[string]any{"egressPolicy": core.EgressOpen}
	edit("admin", map[string]any{"egressPolicy": core.EgressInternetOnly}, 200, "")
	edit("admin", open, 409, "") // Without an ID the pool stays stopped.
	b := repositoryIDBackfill{s: svc, attempted: map[string]time.Time{}}
	if err := b.once(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if p, err := db.GetPool(t.Context(), "stopped"); err != nil || p.RepositoryID("acme/new") != 5 {
		t.Fatalf("ID not saved: %+v %v", p, err)
	}
	edit("operator", open, 403, "")
	edit("admin", map[string]any{"maxConcurrency": 3}, 200, "")
	edit("admin", map[string]any{"egressPolicy": core.EgressInternetOnly, "egressAllow": []string{"10.0.0.5:443"}}, 200, `pool "restricted" restricts the network access`)
	edit("admin", open, 200, `pool "restricted" restricts the network access`)
	edit("admin", map[string]any{"maxConcurrency": 4}, 200, "") // Accepted by now.
}

// Admins may save what others may not, but learn what it does.
func TestAdminIsToldAboutLostRestriction(t *testing.T) {
	old := func(id int64) core.RunnerPool { return repositoryPoolAt("restricted", "acme/old", id, restrictPool) }
	form := func(extra map[string]any) map[string]any {
		body := map[string]any{"installationId": 7, "repository": "acme/new", "enabled": true}
		maps.Copy(body, extra)
		return body
	}
	connect := form(nil)
	delete(connect, "enabled")
	const profile = "/api/v1/github/profile"
	fast := map[string]any{"name": "fast", "tags": []string{"fast"}}
	check := map[string]any{"name": "fast", "tags": []string{"fast"}, "validateOnly": true}
	for _, tc := range []struct {
		name   string
		saved  core.RunnerPool
		down   bool
		path   string
		body   any
		notice string
	}{
		{"connect", old(5), false, connectRoute, connect, "restricts the network access"},
		{"connect, no ID yet", old(0), false, connectRoute, connect, "restricts the network access"},
		{"connect, lookup failed", old(0), true, connectRoute, connect, "GitHub did not confirm"},
		{"publisher", old(5), false, "/api/v1/github/publisher", form(nil), "restricts the network access"},
		{"profile", old(5), false, profile, form(fast), "restricts the network access"},
		{"profile, check only", old(5), false, profile, form(check), "restricts the network access"},
		{"API", old(0), false, poolsRoute, repositoryPoolAt("open", "acme/new", 0, nil), "restricts the network access"},
		{"restricted pool moved away", old(5), false, poolsRoute, repositoryPoolAt("restricted", "acme/unrelated", 0, restrictPool), "loses that restriction"},
		{"unrelated", old(0), false, poolsRoute, repositoryPoolAt("open", "acme/unrelated", 0, nil), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, _, catalog := renamedRepository(t, tc.saved)
			if tc.down {
				catalog.resolveErr = errors.New("GitHub is down")
			}
			w := sendAs(t, svc, "admin", http.MethodPost, tc.path, tc.body)
			var got struct{ Notice string }
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code >= 300 {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			if (got.Notice == "") != (tc.notice == "") || !strings.Contains(got.Notice, tc.notice) {
				t.Fatalf("notice %q, want %q", got.Notice, tc.notice)
			}
		})
	}
}

// Without GitHub's answer an operator can still edit the pool that the repository
// has, but that must not record an ID that may be a restricted repository's.
func TestUnconfirmedEditRecordsNoID(t *testing.T) {
	open := repositoryPoolAt("open", "acme/new", 0, nil)
	svc, db, catalog := renamedRepository(t, open, repositoryPoolAt("restricted", "acme/old", 0, restrictPool))
	catalog.resolveErr = errors.New("GitHub is down")
	if w := sendAs(t, svc, "operator", http.MethodPost, poolsRoute, open); w.Code != 201 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if p, err := db.GetPool(t.Context(), "open"); err != nil || p.GitHubRepositoryIDs != nil {
		t.Fatalf("ids=%v err=%v", p.GitHubRepositoryIDs, err)
	}
	catalog.resolveErr = nil
	if w := sendAs(t, svc, "operator", http.MethodPost, poolsRoute, open); w.Code != 403 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestBackfillWaitsForRateLimit(t *testing.T) {
	shared := repositoryPoolAt("shared", "acme/x", 0, func(p *core.RunnerPool) {
		p.Scope = core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"}
		p.AllowedRepositories = []string{"acme/new", "acme/unrelated"}
	})
	svc, db, catalog := renamedRepository(t, shared)
	now := time.Now()
	catalog.resolveErr = &githubrunner.CatalogStatusError{Status: 403, RateLimited: true, RetryAt: now.Add(time.Hour)}
	b := repositoryIDBackfill{s: svc, attempted: map[string]time.Time{}}
	if err := b.once(t.Context(), now); err == nil || len(catalog.resolved) != 1 {
		t.Fatalf("asked on: %v err=%v", catalog.resolved, err)
	}
	if p, _ := db.GetPool(t.Context(), "shared"); svc.repositoryNote(p) != "" {
		t.Fatalf("a pause looks like a missing repository: %q", svc.repositoryNote(p))
	}
	catalog.resolveErr = nil
	if err := b.once(t.Context(), now.Add(59*time.Minute)); err != nil || len(catalog.resolved) != 1 {
		t.Fatalf("asked too early: %v err=%v", catalog.resolved, err)
	}
	if err := b.once(t.Context(), now.Add(time.Hour)); err != nil || len(catalog.resolved) == 1 {
		t.Fatalf("not resumed: %v err=%v", catalog.resolved, err)
	}
}

func TestRepositoryIDBackfill(t *testing.T) {
	restricted := repositoryPoolAt("z", "acme/old", 0, restrictPool)
	shared := repositoryPoolAt("shared", "acme/x", 0, func(p *core.RunnerPool) {
		p.Scope = core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"}
		p.AllowedRepositories = []string{"acme/New", "acme/gone"}
	})
	svc, db, catalog := renamedRepository(t, repositoryPoolAt("a", "acme/unrelated", 0, nil), restricted, shared,
		repositoryPoolAt("known", "acme/new", 9, nil))
	b := repositoryIDBackfill{s: svc, attempted: map[string]time.Time{}}
	ids := func(id string) map[string]int64 {
		t.Helper()
		p, err := db.GetPool(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		return p.GitHubRepositoryIDs
	}
	now := time.Now()
	catalog.resolveErr = errors.New("GitHub is down")
	if err := b.once(t.Context(), now); err == nil || ids("z") != nil {
		t.Fatalf("failed lookup: ids=%v err=%v", ids("z"), err)
	}
	if !slices.Equal(catalog.resolved, []string{"acme/old"}) {
		t.Fatalf("the restricted pool was not first: %v", catalog.resolved)
	}
	catalog.resolveErr = nil
	if p, _ := db.GetPool(t.Context(), "z"); !strings.Contains(svc.repositoryNote(p), "acme/old: RunnerHub could not read") {
		t.Fatalf("the failure is not shown: %q", svc.repositoryNote(p))
	}
	for range 4 {
		if err := b.once(t.Context(), now); err != nil {
			t.Fatal(err)
		}
	}
	if ids("z") != nil {
		t.Fatal("a failed pool was asked again without a pause")
	}
	// An open pool's ID may turn out to be the restricted one's.
	if ids("a") != nil || ids("shared") != nil {
		t.Fatal("open pools did not wait for the restricted one")
	}
	for range 4 {
		if err := b.once(t.Context(), now.Add(installationRecoveryCooldown)); err != nil {
			t.Fatal(err)
		}
	}
	if p, _ := db.GetPool(t.Context(), "z"); svc.repositoryNote(p) != "" {
		t.Fatalf("outdated note: %q", svc.repositoryNote(p))
	}
	for id, want := range map[string]map[string]int64{
		"z": {"acme/old": 5}, "a": {"acme/unrelated": 8}, "shared": nil, "known": {"acme/new": 9},
	} {
		if got := ids(id); !maps.Equal(got, want) {
			t.Errorf("%s: %v want %v", id, got, want)
		}
	}
	if p, _ := db.GetPool(t.Context(), "z"); !p.RestrictsEgress() {
		t.Error("the backfill lost the profile")
	}

	// The shared pool is open and now serves the restricted repository by name.
	if p, _ := db.GetPool(t.Context(), "shared"); !strings.Contains(svc.repositoryNote(p), `acme/New: this name now belongs to a repository whose network access pool "z" restricts`) || !strings.Contains(svc.repositoryNote(p), "acme/gone: RunnerHub could not read") {
		t.Errorf("note: %q", svc.repositoryNote(p))
	}
	w := sendAs(t, svc, "admin", http.MethodGet, "/api/v1/runtime-health", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "repositoryNote") {
		t.Errorf("runtime health: %d %s", w.Code, w.Body)
	}

	// An edit made during the lookup wins.
	moved := repositoryPoolAt("z", "acme/unrelated", 8, restrictPool)
	if err := db.UpsertPool(t.Context(), moved); err != nil {
		t.Fatal(err)
	}
	if err := svc.saveRepositoryIDs(t.Context(), restricted, map[string]int64{"acme/old": 5}); err != nil || !maps.Equal(ids("z"), map[string]int64{"acme/unrelated": 8}) {
		t.Fatalf("ids=%v err=%v", ids("z"), err)
	}
}

// The backfill must not refuse a worker that is being prepared.
func TestRepositoryIDDoesNotCountAsPoolChange(t *testing.T) {
	p := repositoryPoolAt("p", "acme/new", 0, nil)
	svc, db, _ := renamedRepository(t, p)
	seen, err := db.GetPool(t.Context(), "p")
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.saveRepositoryIDs(t.Context(), seen, map[string]int64{"acme/new": 5}); err != nil {
		t.Fatal(err)
	}
	if got, err := db.GetPool(t.Context(), "p"); err != nil || got.RepositoryID("acme/new") != 5 || !svc.poolUnchanged(t.Context(), seen) {
		t.Fatalf("pool=%+v err=%v", got, err)
	}
	seen.MaxConcurrency++
	if svc.poolUnchanged(t.Context(), seen) {
		t.Fatal("a real change goes unnoticed")
	}
}

func TestOrganizationPoolKeepsRepositoryIDs(t *testing.T) {
	svc, db := setupScaleJITTestService(t)
	svc.Catalog = sharedCatalog()
	svc.GitHubAuth = newPreflightGitHubManager(t, orgDiscovery)
	want := map[string]int64{"acme/app": 5}
	check := func(step string) core.RunnerPool {
		t.Helper()
		pools, err := db.ListPools(t.Context())
		if err != nil || len(pools) != 1 || !maps.Equal(pools[0].GitHubRepositoryIDs, want) {
			t.Fatalf("%s: pools=%+v err=%v", step, pools, err)
		}
		return pools[0]
	}
	orgRequest(t, svc, orgRoute, orgEnable, 202)
	p := check("saved")
	r := httptest.NewRequest(http.MethodPatch, "/api/v1/pools/"+p.ID+"/resources", strings.NewReader(`{"maxConcurrency":3}`))
	orgOwnerSession(r)
	w := httptest.NewRecorder()
	if svc.Handler().ServeHTTP(w, r); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	check("edited")
}
