const {test} = require('node:test');
const assert = require('node:assert/strict');
const vm = require('node:vm');

const source = require('./dashboard-source.cjs').dashboardSource();
const testSource = source.replace(/initPageNav\(\);[\s\S]*$/, 'initPageNav();renderMachineBootstrap();');

function createDashboard(endpoints = {}) {
  const elements = new Map();
  const element = id => {
    if (!elements.has(id)) {
      const classes = new Set();
      elements.set(id, {
        id,
        value: '',
        checked: true,
        innerHTML: '',
        textContent: '',
        className: '',
        dataset: {},
        disabled: false,
        handlers: {},
        classList: {
          toggle(name, on) { if (on) classes.add(name); else classes.delete(name); },
          contains(name) { return classes.has(name); }
        },
        addEventListener(name, handler) { this.handlers[name] = handler; },
        focus() {},
        querySelector() { return null; },
        querySelectorAll() { return []; },
        contains() { return false; }
      });
    }
    return elements.get(id);
  };
  const calls = [];
  const requestOptions = new Map();
  const document = {
    activeElement: {tagName: 'BODY'},
    hidden: false,
    getElementById: element,
    querySelector() { return null; },
    querySelectorAll() { return []; },
    body: {classList: {add() {}}}
  };
  const location = {hostname: 'localhost', origin: 'http://localhost:8788', pathname: '/', hash: '', search: ''};
  const history = {pushState() {}, replaceState() {}};
  const ctx = vm.createContext({
    document,
    window: {addEventListener() {}, confirm() { return true; }},
    location,
    history,
    sessionStorage: {
      getItem(key) { return key === 'runnerhub-token' ? 'test-token' : null; },
      setItem() {},
      removeItem() {}
    },
    localStorage: {getItem() { return null; }, setItem() {}},
    CSS: {escape(text) { return text; }},
    fetch: async (path, options = {}) => {
      calls.push(path);
      requestOptions.set(path, options);
      if (path === '/auth/github/status') {
        return {json: async () => ({enabled: true, authenticated: true, csrf: 'csrf', user: 'tester'})};
      }
      const value = endpoints[path] ?? [];
      if (value instanceof Error) {
        return {ok: false, text: async () => JSON.stringify({error: value.message, detail: value.message})};
      }
      return {ok: true, text: async () => JSON.stringify(value)};
    },
    console, Date, Number, Map, Set, URL, URLSearchParams
  });
  vm.runInContext(testSource, ctx, {filename: 'app.js'});
  return {ctx, element, calls, requestOptions, endpoints};
}

test('guided preflight preset selection updates fields and invalidates prior readiness', () => {
  const {ctx, element} = createDashboard();
  element('apply-preflight-pool').disabled = false;
  element('preflight-profile').value = 'publisher';
  vm.runInContext('applyOnboardingPreflightPreset()', ctx);

  assert.equal(element('preflight-label').value, 'runnerhub-publisher');
  assert.equal(element('preflight-isolation').value, 'container-dind');
  assert.equal(element('preflight-memory').value, '8');
  assert.equal(element('apply-preflight-pool').disabled, true);
  assert.equal(element('preflight-yaml-preview').textContent, 'runs-on: "runnerhub-publisher"');
  assert.equal(element('copy-preflight-yaml').dataset.copyRunnerLabel, 'runnerhub-publisher');

  element('preflight-profile').value = 'windows';
  vm.runInContext('applyOnboardingPreflightPreset()', ctx);
  assert.equal(element('preflight-label').value, 'runnerhub-windows');
  assert.equal(element('preflight-isolation').value, 'host-persistent');
  assert.equal(element('preflight-os').value, 'windows');
  assert.equal(element('preflight-arch').value, 'amd64');
  assert.equal(element('preflight-yaml-preview').textContent, 'runs-on: "runnerhub-windows"');
  assert.equal(element('copy-preflight-yaml').dataset.copyRunnerLabel, 'runnerhub-windows');
});

test('guided preflight renders blockers, label routing, host mismatches, and safe fixes without enabling apply', async () => {
  const preflightResult = {
    repository: 'eutelic/sample_tool',
    ready: false,
    status: 'blocked',
    targetLabels: ['runnerhub-publisher'],
    runsOnYaml: 'runs-on: "runnerhub-publisher"',
    eligibleHostCount: 0,
    github: {
      status: 'ready',
      private: true,
      installationId: 42,
      actionsPermission: 'write',
      permissionsKnown: true
    },
    labelRoutes: [
      {
        label: 'runnerhub-publisher',
        poolName: 'eutelic-sample-tool-publisher',
        listenerState: 'error',
        eligibleHostCount: 0,
        status: 'blocked',
        detail: 'GitHub App installation mapping is missing; reconnect this repository to register its scale set.'
      }
    ],
    profiles: [
      {
        profile: 'standard',
        label: 'runnerhub',
        runsOnYaml: 'runs-on: "runnerhub"',
        isolation: 'container-trusted',
        eligibleHostCount: 1,
        status: 'ready'
      },
      {
        profile: 'windows',
        label: 'runnerhub-windows',
        runsOnYaml: 'runs-on: "runnerhub-windows"',
        isolation: 'host-persistent',
        eligibleHostCount: 0,
        status: 'blocked',
        blockers: ['requires an online native Windows amd64 host']
      }
    ],
    hostChecks: [
      {
        hostId: 'h1',
        hostName: '<script>truenas</script>',
        provider: 'docker',
        os: 'linux',
        architecture: 'amd64',
        state: 'online',
        eligible: false,
        mismatches: ['dind'],
        reason: 'host does not allow privileged Docker-in-Docker'
      }
    ],
    fixes: [
      {
        code: 'dind-host-required',
        title: 'Enable DinD on a Docker host',
        detail: 'Enable privileged publisher support.',
        href: '#compute-section'
      },
      {
        code: 'unsafe-link',
        title: 'Unsafe link test',
        detail: 'Should strip javascript href.',
        href: 'javascript:alert(1)'
      }
    ],
    limitations: [
      'Preflight evaluates point-in-time host capabilities without modifying configuration.'
    ]
  };

  const {ctx, element, requestOptions} = createDashboard({
    '/api/v1/onboarding/preflight': preflightResult
  });
  vm.runInContext(`snapshot.repos=[{fullName:'eutelic/sample_tool',private:true,installationId:42}];`, ctx);
  element('preflight-repo').value = 'eutelic/sample_tool';
  element('preflight-profile').value = 'publisher';
  vm.runInContext('applyOnboardingPreflightPreset()', ctx);

  await vm.runInContext('runOnboardingPreflight()', ctx);

  const sent = JSON.parse(requestOptions.get('/api/v1/onboarding/preflight').body);
  assert.equal(sent.repository, 'eutelic/sample_tool');
  assert.equal(sent.installationId, 42);
  assert.equal(sent.profile, 'publisher');
  assert.equal(element('apply-preflight-pool').disabled, true);

  const html = element('onboarding-preflight-results').innerHTML;
  assert.match(html, /eutelic\/sample_tool/);
  assert.match(html, /GitHub App installation mapping is missing/);
  assert.match(html, /dind/);
  assert.match(html, /&lt;script&gt;truenas&lt;\/script&gt;/);
  assert.doesNotMatch(html, /<script>truenas/);
  assert.doesNotMatch(html, /javascript:alert/);
  assert.match(html, /href="#compute-section"/);
  assert.match(html, /data-copy-runner-label="runnerhub-publisher"/);
  assert.match(html, /point-in-time host capabilities/);
});

test('guided preflight enables pool creation only when ready and invalidates on input change', async () => {
  const {ctx, element, calls, requestOptions} = createDashboard({
    '/api/v1/onboarding/preflight': {
      repository: 'acme/app',
      ready: true,
      status: 'ready',
      targetLabels: ['runnerhub-fast'],
      runsOnYaml: 'runs-on: "runnerhub-fast"',
      eligibleHostCount: 1,
      github: {status: 'ready', private: true, installationId: 19, actionsPermission: 'read', permissionsKnown: true},
      labelRoutes: [],
      profiles: [],
      hostChecks: [{hostId: 'h1', hostName: 'fast-node', provider: 'docker', os: 'linux', architecture: 'amd64', state: 'online', eligible: true, unavailable: {reason: 'closed until Monday'}}],
      fixes: []
    },
    '/api/v1/github/profile': {enabled: true, notice: 'No matching host takes new work right now'}
  });
  element('preflight-repo').value = 'acme/app';
  element('preflight-profile').value = 'fast';
  vm.runInContext('applyOnboardingPreflightPreset()', ctx);

  await vm.runInContext('runOnboardingPreflight()', ctx);
  assert.equal(element('apply-preflight-pool').disabled, false);

  assert.match(element('onboarding-preflight-results').innerHTML, /closed until Monday/);

  // Editing an input invalidates prior preflight.
  vm.runInContext('invalidateOnboardingPreflight()', ctx);
  assert.equal(element('apply-preflight-pool').disabled, true);

  // Re-run preflight and create pool.
  await vm.runInContext('runOnboardingPreflight()', ctx);
  assert.equal(element('apply-preflight-pool').disabled, false);
  vm.runInContext('const shown=[];message=text=>shown.push(text)', ctx);
  await vm.runInContext('applyOnboardingPreflightPool()', ctx);

  assert.ok(calls.includes('/api/v1/github/profile'));
  const profileReq = JSON.parse(requestOptions.get('/api/v1/github/profile').body);
  assert.equal(profileReq.repository, 'acme/app');
  assert.equal(profileReq.installationId, 19);
  assert.equal(profileReq.name, 'runnerhub-fast');
  assert.deepEqual(profileReq.tags, ['fast']);
  assert.match(element('onboarding-preflight-results').innerHTML, /Connection requested:/);
  assert.match(element('onboarding-preflight-results').innerHTML, /data-copy-runner-label="runnerhub-fast"/);
  assert.match(vm.runInContext('shown.join("\\n")', ctx), /configured for acme\/app\. No matching host takes new work right now\./);

  // Sign-out / snapshot reset clears preflight state.
  vm.runInContext('clearDashboardSnapshot()', ctx);
  assert.equal(element('apply-preflight-pool').disabled, true);
  assert.match(element('onboarding-preflight-results').innerHTML, /Choose a repository and profile/);
});

test('onboarding stages distinguish connection requested, listener ready, and smoke workflow succeeded', async () => {
  const endpoint = '/api/v1/workers/history?repository=acme%2Fapp&jobId=99&limit=100';
  const {ctx, element} = createDashboard({
    [endpoint]: {
      items: [{
        repository: 'acme/app',
        poolId: 'p1',
        jobId: '99',
        workflowRunId: 12,
        jobName: 'smoke',
        state: 'deleted',
        jobResult: 'success'
      }]
    }
  });
  vm.runInContext(`auth.authenticated=true;
    snapshot.repos=[{fullName:'acme/app',private:true}];
    snapshot.pools=[{id:'p1',githubInstallationId:7,scaleSetName:'runnerhub',scope:{owner:'acme',repository:'app'}}];
    renderOnboardingChecklist(
      [{id:'h1',state:'online'}],
      snapshot.pools,
      [{poolId:'p1',state:'ready'}],
      [{account:'acme'}],
      snapshot.repos
    );`, ctx);

  let checksHtml = element('repository-onboarding-checks').innerHTML;
  assert.match(checksHtml, /1\. Connection requested/);
  assert.match(checksHtml, /2\. Listener ready/);
  assert.match(checksHtml, /3\. Smoke workflow succeeded/);
  assert.match(checksHtml, /Not verified/);

  element('smoke-job-url').value = 'https://github.com/acme/app/actions/runs/12/job/99';
  await vm.runInContext('verifySmokeJob()', ctx);

  assert.equal(element('smoke-job-status').className, 'status-message success');
  assert.match(element('smoke-job-status').textContent, /Smoke job passed on the standard runner for acme\/app\./);
  assert.equal(element('smoke-job-success').classList.contains('hidden'), false);
  assert.match(element('smoke-job-success').innerHTML, /Smoke verified/);
  assert.match(element('smoke-job-success').innerHTML, /#99/);

  checksHtml = element('repository-onboarding-checks').innerHTML;
  assert.match(checksHtml, /Verified on acme\/app/);

  vm.runInContext('clearDashboardSnapshot()', ctx);
  assert.equal(element('smoke-job-success').classList.contains('hidden'), true);
  assert.equal(element('smoke-job-success').innerHTML, '');
});

test('connection choices follow the server and only fill in the matching form', () => {
  const {ctx, element, calls} = createDashboard();
  ctx.result = {repository: 'acme/app', connectionOptions: [
    {kind: 'shared-standard', title: 'Shared', label: 'runnerhub-org', available: true, recommended: true, detail: 'ok'},
    {kind: 'shared-publisher', title: 'Publisher', label: 'runnerhub-publisher', available: false, detail: '<i>off</i>'},
    {kind: 'dedicated', title: 'Dedicated', label: 'runnerhub', available: true, connected: true, detail: 'ok'},
    {kind: 'other" onclick="x', title: 'Unknown', available: true}
  ]};
  const html = vm.runInContext('renderConnectionOptions(result)', ctx);
  assert.match(html, /recommended/);
  assert.match(html, /data-connection-kind="shared-standard"/);
  assert.doesNotMatch(html, /data-connection-kind="(shared-publisher|dedicated|other)/);
  assert.doesNotMatch(html, /<i>|Unknown/);

  const options = [{value: 'acme/app', selected: false}, {value: 'acme/web', selected: true}];
  element('org-pool-repositories').options = options;
  element('org-pool-account').value = 'acme';
  vm.runInContext("lastOnboardingPreflight=result;organizationPoolInstallations=[{id:7,account:'acme'}]", ctx);
  const before = calls.length;
  vm.runInContext("chooseConnection('shared-publisher')", ctx);
  assert.equal(options[0].selected, false);
  vm.runInContext("chooseConnection('shared-standard')", ctx);
  assert.deepEqual(options.map(o => o.selected), [true, false]);
  assert.equal(element('org-pool-name').value, 'runnerhub-org');
  assert.equal(element('org-pool-isolation').value, 'container-trusted');
  // An existing pool keeps its own class, so none is chosen for it.
  vm.runInContext("lastOnboardingPreflight.connectionOptions[0].poolId='org1';chooseConnection('shared-standard')", ctx);
  assert.equal(element('org-pool-isolation').value, '');
  assert.equal(calls.length, before);
});
