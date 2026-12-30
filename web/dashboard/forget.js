// Dashboard forget feature. Bundled into a private scope; see docs/DASHBOARD.md.
// When someone signs out or is replaced, nothing they saw may stay in the page.
// A list of the areas to clear would miss the next one somebody adds, so the
// page is remembered before any data arrives, and put back exactly like that.
let pageNodes=[];
let pageEpoch=0; // Counts how often the page was put back.
let pageHasData=false; // Whether the API answered anything since then.
let signedOut=false; // As of the last refresh.
let signedOutTidy=null;
const signedOutText='You are signed out. Sign in and try again.';

// Without this, Back can fill in what the last person typed: browsers save the
// fields of a page they leave, and restore them after this script has run.
for(const field of document.querySelectorAll('input,textarea,select')){
  if(!field.hasAttribute('autocomplete'))field.setAttribute('autocomplete','off');
}

function rememberPage(){
  // The sign-in controls and preferences hold no fleet data. loadAuth and
  // renderAccess always write the first group themselves.
  const keep=new Set([els.account,els.authstatus,els.login,els.install,els.logout,els.legacy,els.dataFreshness,
    els.token,els.refreshNow,els.autoRefresh,els.repoShowPublic]);
  pageNodes=[];
  const visit=node=>{
    const children=[...(node.childNodes||[])];
    if(!keep.has(node))pageNodes.push({node,children,text:node.data,value:node.value,checked:node.checked,
      attributes:new Map([...(node.attributes||[])].map(a=>[a.name,a.value]))});
    children.forEach(visit);
  };
  visit(document.body);
}

function restorePage(){
  // Putting back the original nodes, not copies, keeps their event handlers.
  for(const {node,children,text,attributes} of pageNodes){
    if(text!==undefined){if(node.data!==text)node.data=text;continue}
    const now=node.childNodes||[];
    if(now.length!==children.length||children.some((child,i)=>child!==now[i]))node.replaceChildren(...children);
    // Which page is open and what has focus is not data.
    const skip=new Set(['open','tabindex','aria-current']);
    if(node===document.body||attributes.has('data-page-view'))skip.add('class');
    for(const {name} of [...(node.attributes||[])])if(!skip.has(name)&&!attributes.has(name))node.removeAttribute(name);
    for(const [name,value] of attributes)if(!skip.has(name)&&node.getAttribute(name)!==value)node.setAttribute(name,value);
  }
  // After the children, because a select needs its options.
  for(const {node,value,checked} of pageNodes){
    if(!/^(INPUT|SELECT|TEXTAREA)$/.test(node.tagName))continue;
    if(node.value!==value)node.value=value;
    if(node.checked!==checked)node.checked=checked;
  }
}

function forgetPage(){
  pageEpoch++;
  const release=document.getElementById('lost-release');
  if(release?.open)release.close();
  pageHasData=false;
  lastRepoRenderArgs=lastOnboardingChecklistArgs=null;
  organizationPoolInstallations=[];
  organizationPoolRepositories=[];
  organizationPoolRecords=new Map();
  organizationPoolLoadedAccount='';
  bulkSelected.clear();
  alertDeliveryStatus=null;
  clearTimeout(deployerPortProbeTimer);
  deployerPortProbeGeneration++;
  deployerPortProbeResult=null;
  // j never answers the actions that are still running, so they can't do this.
  bulkConnecting=alertTestPending=accessGrantsBusy=machineOperationPolling=deployerAppsBusy=false;
  maintenanceResumePending='';
  endVisit();
  clearDashboardSnapshot();
  resetFleetAlertState();
  restorePage();
  dropHistoryFilters();
  enrollmentBlocked=false;
  renderEnrollmentPolicy();
}

// An action that was still running can write its outcome after the sign-out.
// Wait until it has, then clear the page again.
function tidySignedOutPage(){
  if(!pageEpoch||signedOutTidy)return;
  signedOutTidy=setTimeout(()=>{
    signedOutTidy=null;
    if(signedOut){
      forgetPage();
      if(authKnown)renderSignedOutDashboard();
      else renderUnknownDashboard();
    }
  },0);
}

// A visit is one person's time in this tab. It outlives a reload, because a
// sign-in proxy usually signs people out and in on pages of its own. Entries of
// the browser history carry its ID, so that nobody gets another's filters.
const VISIT_KEY='runnerhub-visit';
let visit=loadVisit();
let openedLink=false; // The address came from a link, not from an earlier visit.
function loadVisit(){
  try{
    const saved=JSON.parse(sessionStorage.getItem(VISIT_KEY)||'null');
    if(saved?.id)return saved;
  }catch{}
  return {id:newVisitID(),person:'',ended:false};
}
function newVisitID(){return Date.now()+'-'+Math.random()}
function saveVisit(changes){
  visit={...visit,...changes};
  try{sessionStorage.setItem(VISIT_KEY,JSON.stringify(visit))}catch{}
}
function endVisit(){
  saveVisit({id:newVisitID(),ended:true});
  machineBootstrap=machineOperation=null;
  try{sessionStorage.removeItem(MACHINE_BOOTSTRAP_KEY);sessionStorage.removeItem(CONNECTED_KEY)}catch{}
}
// person is who the server named, or '' for nobody.
function updateVisit(person){
  if(visit.person&&!visit.ended&&person!==visit.person){
    endVisit();
    if(openedLink)history.replaceState({visit:visit.id},'');
    else dropHistoryFilters();
  }
  openedLink=false;
  if(!person||person===visit.person&&!visit.ended)return;
  if(visit.person&&person!==visit.person)showAllRepoAccounts();
  saveVisit({person,ended:false});
}
function openHistoryEntry(){
  const by=history.state?.visit;
  if(by&&by!==visit.id)return dropHistoryFilters();
  // A link that was opened, or a jump within the page, has no mark yet.
  openedLink=!by&&!dashboardIdentity;
  if(!by){saveVisit();history.replaceState({visit:visit.id},'')}
  restoreHistoryFiltersFromURL();
}
function dropHistoryFilters(){
  for(const [,id] of historyQueryFields)document.getElementById(id).value='';
  historyOffset=0;
  writeHistoryFiltersToURL(location.hash);
}

// The browser can keep the whole page in memory and show it again on Back, long
// after a sign-out. It is hidden until the server has said who is looking.
let pageHidden=false;
let pageHides=0;
function hidePage(){
  pageHidden=true;
  pageHides++;
  authLoadedAt=0; // What was known before proves nothing now.
  document.body.classList.add('checking-sign-in');
  explainHiddenPage('Checking your sign-in…');
}
function showPage(){
  pageHidden=false;
  document.body.classList.remove('checking-sign-in');
  explainHiddenPage('');
}
function explainHiddenPage(text){
  const box=document.getElementById('sign-in-check');
  box.textContent=text;
  show(box,Boolean(text));
}
function checkRestoredPage(){
  if(!pageHidden)hidePage();
  activeRefreshController?.abort(new Error('page restored'));
  void refresh(true);
}
