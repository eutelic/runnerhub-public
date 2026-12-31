# Dashboard source and verification

The dashboard is served as one `/app.js` asset, assembled once by `web.Handler`
from the ordered files in `web/dashboard/manifest.json`. Go embeds every feature
file, so `go build ./cmd/runnerhubd` still produces a complete deployment without
Node, npm, a generated asset, or a frontend build step. The HTML, CSP, script
request count, and 10-second refresh cadence are unchanged. The served bundle has
a content-derived ETag and revalidates across releases.

All feature files run inside one private function scope. They must not install
window globals or create their own refresh timers. Only `events.js` installs
handlers and `app.js` starts the dashboard. This intentionally retains synchronous
function calls between features instead of introducing async module loading.

## Ownership and shared contracts

- `state.js`: dashboard state, snapshot/caches, drafts and workflow templates.
- `api.js`: authenticated JSON requests (GET/HEAD get a default 15s `AbortController`
  timeout, overridable via `timeoutMs` and respecting caller `signal`s) and
  GitHub login state.
- `refresh.js`: the only fleet data collection/coalescing path; existing cache
  TTLs, partial-failure snapshots, generation/identity stale-cycle guards,
  ~60s auth status rechecks (reset on logout, force refresh, or 401), and
  progressive per-section rendering stay here. Pool recommendations come from
  one `GET /api/v1/pools/recommendations` batch request, not one per pool.
- `format.js` / `dom.js`: pure display/escaping helpers and DOM preservation.
- `hosts.js`, `workers.js`, `pools.js`, `overview.js`, `queue.js`, `history.js`,
  `efficiency.js`: feature renderers and bounded user actions.
- `repositories.js`, `onboarding.js`, `machines.js`, `deployments.js`: setup and
  operation workflows. Their callbacks use the shared API helper and refresh path.
- `access.js`: the owner-only Access section on the Repositories page, which lists,
  adds and removes GitHub sign-in grants. The API enforces the owner check.
- `forget.js`: puts the page back as it was before any data arrived, when someone
  signs out or someone else signs in.
- `navigation.js`, `events.js`, `app.js`: page navigation, delegated bindings and
  startup, respectively.

A new feature belongs in one of these files or a new manifest entry. Keep state
initialization before event installation and startup last. Functions may call
other features in the private bundle, but API calls belong in explicit actions
or the refresh path, never in a render/format helper.

## Failed reads, wide tables and keyboard use

A list that never loaded is unknown, not empty. Its card says it "could not be
loaded", and counts built from it (listeners ready, onboarding checks) say so
instead of showing zero. Without the pool list, Repositories offers no Connect
button, and without the host list bulk connect skips publisher and fast runners,
saying their availability is unknown. A list that loaded before keeps its last
values, except after a 401 or 403, which removes them. An empty answer, `[]` or
`null`, is an empty list.

The header gives the age of the oldest host, pool or worker list on screen that
could not be refreshed ("data from <time>"), and says "Refresh failed" when all
three failed. A failed sign-in status check, including a proxy error, keeps the
current session; before the first answer the page says the status is unknown,
not "signed out". Removing or replacing a token puts the whole page back, as for
any change of person (see "Signing out and changing person"). A rejected API token
is named in the warning, and the token field is shown; a refusal that concerns only
the GitHub session does not name the token. A proxy's HTML error page is reported as
its status code. The deployer status is admin-only, so its refusal to viewers and
operators is not a failure. When `RUNNERHUB_DEPLOYER_ENABLED` is `false`, the
status says `disabled` (the refusal says "turned off") and the Deployments link is
hidden, except while new jobs are paused: that page has the only resume button.

The repository card, bulk connect and "Connect all" send `createOnly: true` to
`POST /api/v1/github/connect`, which then answers 409 if the repository already
has a connected, enabled standard pool. With it, turning a disabled pool back on
keeps that pool's size, isolation, name, admission weight and learned sizing.
Without the field the request updates the pool, as before; the preflight "Create /
connect pool" button does this.

`tab()`, pool status and CI efficiency tables can be focused to scroll them from
the keyboard. Free-text columns (`WRAPPED_COLUMNS` in `format.js`) wrap. "Use an
API token" opens and focuses the token field, and a link to another page moves
focus to that page's heading.

On phones, Active runners stacks the fields for each runner. The warm runner
column omits estimated savings that round to zero. Sign-in problems use the
dashboard’s dark colors even when the browser prefers light pages.

“Runners per turn” is the admission weight when fair scheduling is on. A
“Machine group” (placement domain) shares one resource budget across agents.
In CI efficiency, jobs with comparable inputs have a validation identity.
Avoidable runner time counts only work the analyzer can prove was unnecessary.

## First-run repository setup

"Connect all" (`repositories.js`) connects a standard repository pool for each
installed private repository that lacks one, after one confirmation that lists
them. It shares `planOnboarding` and the request loop with bulk onboarding.
Public and archived repositories, repositories already served by a repository pool or an
enabled non-privileged organization pool, and hidden accounts are left out and
counted. The panel stays hidden until the pool list has loaded.
An archived repository's card says so. Setup skips archived repositories and
the dashboard hides their test workflow links. GitHub's list leaves out
repositories that the App or your GitHub account cannot reach. If such a
repository has an enabled pool, a card built from the pool explains that
(`unreachableRepositories`). It warns only while the pool's listener is not
ready, because a ready listener means that only your account lacks access. Existing pools stay configured.

"Connect all" skips disabled standard runners. To turn one back on with its
saved settings, choose **Enable runner** on the private repository's card.
If a shared organization pool already serves the repository, the card shows
the shared pool instead.

Right after setup, the repositories picked on GitHub connect without that click
(`connectPickedRepositories`). Saving the App writes a one-time permission,
`first-connect`, next to its credentials (`internal/githubappsetup/firstconnect.go`).
`POST /api/v1/github/first-connect` uses it up and returns the repositories to
connect; the dashboard then connects each through the ordinary endpoint. Only the
owner's GitHub session may call it. It returns nothing after an hour, once any
pool exists, when the App covers all repositories, or for more than 25.

The panel then follows each new repository: listener starting, ready for jobs,
first job passed (`findFirstJobs`). The panel clears that progress when the
repository disappears or its pool is disabled, removed or replaced.

"Add test workflow" is a link to GitHub's new-file page on the repository's
default branch, prefilled with the same `smokeWorkflow` text as "Copy smoke
workflow". It is offered only where an enabled pool answers `runs-on: runnerhub`.
The user commits the file on GitHub; RunnerHub writes nothing to the repository.

The guided preflight ends with "How to connect this repository": shared
organization standard, restricted shared publisher, or dedicated pool. The server
decides what is available and recommended (`connectionOptions`); choosing one only
fills in the matching form. Moving repositories to or from a shared pool always
shows the server's preview first, and changing the form discards that preview. See
[Shared organization pools](SHARED_POOLS.md).

## Fleet alerts and notifications

`GET /api/v1/fleet-alerts` returns durable alerts. States are `observing`,
`active`, `resolving`, `resolved` and `grouped`. `grouped` is final: a short
per-pool listener observation became part of the fleet-wide listener incident,
whose ID is always `listeners:none-ready`. The dashboard hides `grouped` rows.
`acknowledgedSeverity` records what the
operator acknowledged; Acknowledge is offered again after a later rise, or when a
further repository of a `runners_exposed` alert becomes public. `sources` lists the
repositories that alert has named.

`GET /api/v1/fleet-alert-delivery` reports whether webhook delivery is configured
and, in `destinations`, each destination's name, filters and last attempt. Any
viewer can read it; only admins get `endpoint` (scheme and host) and `canTest`.
`POST /api/v1/fleet-alert-delivery/test` is admin-only and makes one attempt per
destination. It returns status 200 even if delivery failed: `state` is `delivered`
only if every destination accepted the test, and `results` has one entry for each.
Neither returns the URL path, token or response body. Configuration and the
payload are described in [Self-hosting](SELF_HOSTING.md#alert-notifications).

## Who is looking

`GET /auth/github/status` is public and tells the dashboard who is looking.
`enabled`, `authenticated`, `user` and `role` describe the GitHub sign-in. `access`
describes the credential the API uses for this browser, whatever it is: `via` is
`github`, `key`, `device`, `proxy` or `local` (keyless mode), with `user` and `role`.
`owner` is true for any admin who isn't there through an access grant, including an
admin API key or proxy admin, and means they may add machines when only the owner
can. It isn't enough for `/api/v1/access-grants`, which also needs the owner's own
GitHub session. `access` comes from the same check as every API request. If it is
missing, the API refuses the visitor, and the dashboard shows only the sign-in page.
Features that read GitHub as the person, such as the repository list, still need
`authenticated`.

If a sign-in proxy answers this request with a redirect, a `401`, a `403` or a web
page instead, the dashboard says that the sign-in may have expired and offers a
reload. If it answers `401` while an API key is entered, the message also suggests
clearing the key, because the key replaces the sign-in that the browser sends to the
proxy. Any other error page is reported as an outage with its HTTP status. The
dashboard then keeps what it shows, and the message goes away once the status can be
read again.

The status is read again every 60 seconds, also with auto-refresh off, when the tab
becomes visible again, and at once when another request gets a `401` or a proxy's
`403` page. Such a refusal causes at most one check every 10 seconds and clears
nothing by itself. An API key counts once you press Enter or leave the field.

## Signing out and changing person

When the visitor turns out to be signed out, or someone else, the whole page goes
back to how it was before any data arrived. This includes filters, half-filled forms
and the history filters in the address. If only the role of the same person changed,
forms and the results of actions stay, and all data is read again.

- A new feature needs no code for this as long as its data is only in the page. If it
  also keeps data in a variable and can draw it again without asking the API, reset
  that variable in `forgetPage()`, or in `clearDashboardData()` if it depends on the
  role.
- Requests must go through `j()`. It never answers an action that the previous person
  started, not even with an error, so code after the `await` does not run, `finally`
  included. Reset a "busy" variable in `forgetPage()`.
- Back can bring the whole page out of the browser's memory. It stays hidden until the
  sign-in is checked, and returns with its forms if it is still the same person. During
  an outage it stays hidden and says why.
- `sessionStorage` holds the person of this tab's current visit, under
  `runnerhub-visit`. This also covers a proxy that signs people out and in on its own
  pages. Entries of the browser history from an earlier visit don't fill the filters;
  a link that was just opened does. `runnerhub-connected` lists the repositories connected
  during that visit, and goes with it.
- The names of hidden repository accounts are in `localStorage`, and are removed when
  someone else signs in in the same tab. They stay after a sign-out, and for someone
  who uses a new tab.
- An API key stays in its field and in `sessionStorage` until you clear it or close the
  tab, also when a proxy or GitHub sign-in ends. Clear it before someone else uses the
  tab.

## Scheduling and reservations

`GET /api/v1/hosts` keeps its existing host fields and adds `accounting`: the
scheduler's placement-domain capacity, reservations, active count and busy count.
Agents in one domain display the same totals; do not sum those totals per agent.
Disabled/offline agents cannot reduce the domain's physical capacity, but any
unarchived agent's lower [CPU overcommit](CPU_OVERCOMMIT.md) factor applies. `capacity` is
always physical; `effectiveCpuMillis` is the CPU that placement may reserve now.
`capacityHostIds` lists the agents whose heartbeats supplied `capacity`, and `domainSource`
is `configured` for a set placement domain or `host` when a host is its own domain. Archived
identities resolve to their merged host for retained cleanup reservations.

After a minute without a heartbeat, **Compute → Hosts** shows an online agent
as offline. The card and MCP diagnostics use the same capacity as placement.
A silent agent contributes no capacity. Its workers still reserve resources.
The API sets `heartbeatStale` while the stored host is still online, so the
dashboard waits to offer archive and merge actions.

If no matching agent is reporting, the pool keeps its concurrency and CPU/RAM
settings. Pool recommendations set `hostsNotReporting`, CI efficiency withholds
sizing advice, and skipped auto-tuning records the reason. Check that the
agents are running. Advice resumes automatically when they report again.

`GET /api/v1/workers` adds `reservedResources` computed by the scheduler. This
uses actual provider/isolation and aggregate capability, and retains reservations
for terminal workers with a provider handle until cleanup finishes. The UI must
not recalculate DinD multipliers, resource occupancy or admission rules. Missing
accounting is shown as unknown, never fabricated zero capacity usage.
Without a filter the response holds every worker ever recorded, which can be tens
of megabytes. Use `excludeDeleted=true`, or `window=7d`, `30d` or `90d` for the
non-deleted workers plus those updated in that time, as the Diagnostics page does.

To read the list in pages, add `limit` (1 to 1000). It works with `pool`,
`excludeDeleted` and `window`. The body is still an array, now sorted by worker
ID. Because IDs never change, a worker that is updated while you read is neither
skipped nor repeated. If more workers follow, the response has a
`Link: <…>; rel="next"` header with the URL of the next page, which sets `after`
to the last ID you received. The last page has no such header.

Paging is opt-in. Without `limit` the response is complete, as before, and newest
first. `after` without `limit`, or a `limit` out of range, returns status 400.

Runtime health and recommendations do not read all of a pool's history either.
They use non-deleted workers, recent ones (the last day for runtime health, the
last 7 days for recommendations, plus a day for clock differences) and at least
the pool's newest 50. The average provision, registration, execution and cleanup
times in recommendations therefore cover recent jobs only.

Recommended sizes and automatic sizing read back as far as they need for the
latest 50 jobs with at least two usage samples, up to 90 days. The size is the
same as with the whole history. The counts of stale and incompatible jobs cover
only the jobs that were read.

Pool eligibility messages use the existing recommendation's `capacity` reasons;
pool concurrency uses backend active counts. Worker timestamps can enrich a
message but cannot independently establish that admission is full. These additive
response fields require no new polling endpoints or per-host requests. Existing
API roles, CSRF checks and scheduling policy remain in the backend.

Repository profile setup still previews advertised capabilities from host tags;
this is configuration guidance, not an admission decision. Creating/updating a
profile remains subject to the existing backend validation.

## Verification

Run `go test ./web ./internal/scheduler ./internal/api ./internal/fleet` with Node
on PATH. Web tests assemble the same manifest as production; packaging tests check
all feature files, private scope, a single refresh timer, CSP, HEAD and conditional
ETag requests. Existing dashboard regression tests exercise the assembled source.

Optional real Chromium smoke (install Playwright outside the repository):

```sh
npm install --prefix /tmp/runnerhub-browser playwright@1.56.1
/tmp/runnerhub-browser/node_modules/.bin/playwright install chromium
NODE_PATH=/tmp/runnerhub-browser/node_modules RUNNERHUB_BROWSER_TEST=1 \
  go test ./web -run TestDashboardBrowserSmoke -v -count=1
```

This serves the actual Go bundle and intercepts API responses with deterministic
fixtures. It checks desktop and 390px navigation, host edits across refresh,
backend reservation display, worker activity/history, manual queue inspection,
private globals, and request/timer counts. It does not contact production. CI runs
it on pull requests that change `web/`.
