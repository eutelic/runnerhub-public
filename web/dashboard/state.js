// Dashboard state feature. Bundled into a private scope; see docs/DASHBOARD.md.
const els={
  token:document.getElementById('apitoken'),
  hosts:document.getElementById('hosts'),
  pools:document.getElementById('pools'),
  activeRunners:document.getElementById('active-runners'),
  activeRunnerSummary:document.getElementById('active-runner-summary'),
  workers:document.getElementById('workers'),
  workerSummary:document.getElementById('worker-summary'),
  audit:document.getElementById('audit'),
  ciEfficiency:document.getElementById('ci-efficiency'),
  queueLatency:document.getElementById('queue-latency'),
  msg:document.getElementById('msg'),
  repos:document.getElementById('repos'),
  repoSearch:document.getElementById('repo-search'),
  repoShowPublic:document.getElementById('repo-show-public'),
  authstatus:document.getElementById('authstatus'),
  account:document.getElementById('account'),
  login:document.getElementById('login'),
  install:document.getElementById('install'),
  logout:document.getElementById('logout'),
  legacy:document.getElementById('legacy-auth'),
  deployerSummary:document.getElementById('deployer-summary'),
  deployerStatus:document.getElementById('deployer-status'),
  repairDeployer:document.getElementById('repair-deployer'),
  deployerAppsList:document.getElementById('deployer-apps-list'),
  deployerSetup:document.getElementById('deployer-setup'),
  deployerTokenResult:document.getElementById('deployer-token-result'),
  deployerWorkflowToken:document.getElementById('deployer-workflow-token'),
  fleetOverview:document.getElementById('fleet-overview'),
  fleetWarning:document.getElementById('fleet-data-warning'),
  dataFreshness:document.getElementById('data-freshness'),
  refreshNow:document.getElementById('refresh-now'),
  autoRefresh:document.getElementById('auto-refresh'),
  activeRunnerFilter:document.getElementById('active-runner-filter'),
  githubQueueRefresh:document.getElementById('github-queue-refresh'),
  githubQueueSummary:document.getElementById('github-queue-summary'),
  sourceLink:document.getElementById('source-link')
};
let csrf='';
let auth={enabled:false,authenticated:false};
let lastRepoRenderArgs=null;
let organizationPoolInstallations=[];
let organizationPoolRepositories=[];
let organizationPoolRecords=new Map();
let organizationPoolLoadedAccount='';
const bulkSelected=new Set();
let bulkConnecting=false;
// Outcome of "Connect all" per lowercased repository, and its busy label.
const connectAllResults=new Map();
let connectAllProgress='';
let connectedRestored=false; // restoreConnected ran on this page
// Whether this page has asked to connect the repositories picked during setup.
let firstConnectAsked=false;
let hiddenRepoAccounts=loadHiddenRepoAccounts();
const hostDrafts=new Map();
const hostCPUOvercommitDrafts=new Map();
const hostAvailabilityDrafts=new Map();
const hostUpdateChecks=new Map();
const hostUpdateOperations=new Map();
const snapshot={};
let githubQueueGeneration=0;
let githubQueueScan={loading:false,complete:false,at:0,rows:[],total:0};
const MACHINE_BOOTSTRAP_KEY='runnerhub-machine-bootstrap-v1';
let machineBootstrap=loadMachineBootstrap();
let machineOperation=null;
let machineOperationPolling=false;
let refreshInFlight=false;
let refreshPending=false;
let refreshPendingForce=false;
let authLoadedAt=0;
let refreshGeneration=0;
let snapshotGeneration=0;
let activeRefreshController=null;
let activeRefreshIdentity='';
let historyOffset=0;
let historyRequestSequence=0;
let historyLastUpdated=0;
// When each list in snapshot last arrived; a retained list keeps its old time.
const snapshotAt={};
// Set by the last refresh, so the token field it points to stays visible.
let apiTokenRejected=false;
// Whether any sign-in status has arrived, and the failure message still shown.
let authKnown=false;
// The token that the last sign-in status was for, and the failure message still shown.
let authToken=null;
let authErrorText='';
let repositoryInventoryAt=0;
let dashboardIdentity='';
let deployerAppsLastLoaded=0;
let deployerBootstrapStatus=null;
let deployerAppsBusy=false;
let deployerAppsReload=false;
let deployerAppsLast=null;
let deployerAppsRenderedWithoutRepos=false;
let deployerAppsError='';
let deployerPortProbeGeneration=0;
let deployerPortProbeResult=null;
let deployerPortProbeTimer=null;
// Generation whose resume POST is in flight; survives banner redraws.
let maintenanceResumePending='';
// What the server said, but not what the person typed or did.
function clearDashboardData(){
  snapshotGeneration++;
  deployerBootstrapStatus=null;
  deployerAppsLastLoaded=0;
  deployerAppsReload=false;
  deployerAppsError='';
  deployerAppsLast=null;
  deployerAppsRenderedWithoutRepos=false;
  if(els.deployerAppsList)els.deployerAppsList.textContent='Discovering TrueNAS apps…';
  for(const key of Object.keys(snapshot))delete snapshot[key];
  for(const key of Object.keys(snapshotAt))delete snapshotAt[key];
  apiTokenRejected=false;
  repositoryInventoryAt=0;
  githubQueueGeneration++;
  githubQueueScan={loading:false,complete:false,at:0,rows:[],total:0};
  renderGitHubQueue();
  recommendationCache={key:'',at:0,value:new Map(),errors:[]};
  efficiencyCache={key:'',at:0,value:[],errors:[]};
  latencyCache={at:0,value:null,error:''};
  historyLastUpdated=0;
  historyRequestSequence++;
}
function clearDashboardSnapshot(){
  clearDashboardData();
  resetSmokeVerification();
  resetOnboardingPreflight();
  clearOrganizationMigration();
  resetConnectAll();
  hostDrafts.clear();
  hostCPUOvercommitDrafts.clear();
  hostAvailabilityDrafts.clear();
  hostUpdateChecks.clear();
  hostUpdateOperations.clear();
}
// Kept byte-for-byte in sync with the dev CLI template by dashboard-ux.test.cjs.
const smokeWorkflow=String.raw`name: RunnerHub smoke

on:
  workflow_dispatch:

permissions:
  contents: read

jobs:
  smoke:
    runs-on: runnerhub
    timeout-minutes: 10
    steps:
      - name: Verify RunnerHub worker
        run: |
          set -euo pipefail
          printf 'runner=%s os=%s arch=%s\n' "$RUNNER_NAME" "$RUNNER_OS" "$RUNNER_ARCH"
          test -n "$RUNNER_NAME"
          test -n "$RUNNER_OS"
          test -n "$RUNNER_ARCH"
          test -d "$RUNNER_TEMP"
          echo "RunnerHub smoke test passed"
`;
let recommendationCache={key:'',at:0,value:new Map(),errors:[]};
let efficiencyCache={key:'',at:0,value:[],errors:[]};
let latencyCache={at:0,value:null,error:''};
const VERCEL_PROFILE_NAME='runnerhub-vercel';
const VERCEL_MACHINE_TAG='vercel';
const VERCEL_CLI_VERSION='59.16.0';
const vercelWorkflowTemplate=[
  'name: Deploy to Vercel',
  '',
  'on:',
  '  push:',
  '    branches: [main]',
  '  workflow_dispatch:',
  '',
  'concurrency:',
  '  group: vercel-production-${{ github.repository }}',
  '  cancel-in-progress: false',
  '',
  'jobs:',
  '  deploy:',
  '    runs-on: runnerhub-vercel',
  '    environment: production',
  '    permissions:',
  '      contents: read',
  '    env:',
  '      VERCEL_TOKEN: ${{ secrets.VERCEL_TOKEN }}',
  '      VERCEL_ORG_ID: ${{ vars.VERCEL_ORG_ID }}',
  '      VERCEL_PROJECT_ID: ${{ vars.VERCEL_PROJECT_ID }}',
  '    steps:',
  '      - uses: actions/checkout@v6',
  '      - uses: actions/setup-node@v6',
  '        with:',
  '          node-version: 24',
  '      - name: Pull Vercel production settings',
  '        run: npx --yes vercel@'+VERCEL_CLI_VERSION+' pull --yes --environment=production --token="'+ '$VERCEL_TOKEN' +'"',
  '      - name: Build Vercel output',
  '        run: npx --yes vercel@'+VERCEL_CLI_VERSION+' build --prod --token="'+ '$VERCEL_TOKEN' +'"',
  '      - name: Stage production deployment',
  '        id: deploy',
  '        shell: bash',
  '        run: |',
  '          set -euo pipefail',
  '          url="$(npx --yes vercel@'+VERCEL_CLI_VERSION+' deploy --prebuilt --prod --skip-domain --token="'+ '$VERCEL_TOKEN' +'")"',
  '          echo "url=$url" >> "$GITHUB_OUTPUT"',
  '          echo "### Vercel staged deployment" >> "$GITHUB_STEP_SUMMARY"',
  '          echo "$url" >> "$GITHUB_STEP_SUMMARY"',
  '      - name: Verify staged deployment',
  '        run: npx --yes vercel@'+VERCEL_CLI_VERSION+' inspect "${{ steps.deploy.outputs.url }}" --token="'+ '$VERCEL_TOKEN' +'"',
  '      - name: Promote to production',
  '        run: npx --yes vercel@'+VERCEL_CLI_VERSION+' promote "${{ steps.deploy.outputs.url }}" --yes --token="'+ '$VERCEL_TOKEN' +'"',
].join('\n');

