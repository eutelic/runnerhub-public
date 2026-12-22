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
- `navigation.js`, `events.js`, `app.js`: page navigation, delegated bindings and
  startup, respectively.

A new feature belongs in one of these files or a new manifest entry. Keep state
initialization before event installation and startup last. Functions may call
other features in the private bundle, but API calls belong in explicit actions
or the refresh path, never in a render/format helper.

## First-run repository setup

"Connect all" (`repositories.js`) connects a standard repository pool for each
installed private repository that lacks one, after one confirmation that lists
them. It shares `planOnboarding` and the request loop with bulk onboarding.
Public repositories, repositories already served by a repository pool or an
enabled non-privileged organization pool, and hidden accounts are left out and
counted. The panel stays hidden until the pool list has loaded.

"Add test workflow" is a link to GitHub's new-file page on the repository's
default branch, prefilled with the same `smokeWorkflow` text as "Copy smoke
workflow". It is offered only where an enabled pool answers `runs-on: runnerhub`.
The user commits the file on GitHub; RunnerHub writes nothing to the repository.

## Scheduling and reservations

`GET /api/v1/hosts` keeps its existing host fields and adds `accounting`: the
scheduler's placement-domain capacity, reservations, active count and busy count.
Agents in one domain display the same totals; do not sum those totals per agent.
Disabled/offline agents cannot reduce the domain's admissible capacity. Archived
identities resolve to their merged host for retained cleanup reservations.

`GET /api/v1/workers` adds `reservedResources` computed by the scheduler. This
uses actual provider/isolation and aggregate capability, and retains reservations
for terminal workers with a provider handle until cleanup finishes. The UI must
not recalculate DinD multipliers, resource occupancy or admission rules. Missing
accounting is shown as unknown, never fabricated zero capacity usage.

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
private globals, and request/timer counts. It does not contact production.
