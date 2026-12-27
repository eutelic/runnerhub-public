// Dashboard access feature. Bundled into a private scope; see docs/DASHBOARD.md.
// Only the owner sees this section. The server enforces that on every request.
function isGrantedUser(){return Boolean(auth.authenticated&&auth.role&&!auth.owner)}
// The server wants the owner's GitHub session, and refuses even that if it takes
// the visitor for someone else, such as the holder of a viewer key.
function canManageAccess(){
  return Boolean(auth.authenticated&&auth.owner&&(auth.access?auth.access.owner:!apiKey()));
}
let accessGrantsBusy=false;
function renderAccessGrants(grants,error=''){
  const owner=canManageAccess();
  show(document.getElementById('access-section'),owner);
  const list=document.getElementById('access-grants');
  if(!owner){list.innerHTML='';renderAccessHosts([]);return}
  if(error){list.innerHTML='<div class="data-warning">Access grants are unavailable: '+esc(error)+'</div>';return}
  if(!Array.isArray(grants)){list.innerHTML='<span class="muted">Loading access grants…</span>';return}
  if(!grants.length){list.innerHTML='<span class="muted">Only you can sign in.</span>';return}
  const kinds={user:'User',org:'Organization',team:'Team'};
  const note=grants.some(x=>x.inactive)
    ?'<div class="data-warning">Inactive grants are not tied to your GitHub account, usually because a previous owner added them, and admit nobody. Add them again to restore access, or remove them.</div>':'';
  const problems=[...new Set(grants.map(x=>x.problem).filter(Boolean))]
    .map(problem=>'<div class="data-warning">'+esc(problem)+'</div>').join('');
  renderPreservingTableScroll(list,note+problems+tab(grants,[
    ['Who',x=>x.name],
    ['Type',x=>kinds[x.kind]||x.kind],
    ['Role',x=>x.role+(x.inactive?' (inactive)':x.problem?' (see note)':'')],
    ['',x=>'<button type="button" class="secondary compact" data-access-remove="'+esc(x.id)+'" data-access-name="'+esc(x.name)+'">Remove</button>',true],
    ['Added',x=>fmtTime(x.createdAt)]
  ]));
}
// Hosts enrolled or renewed by someone who may have lost admin access. They keep receiving jobs
// until the owner archives them.
function renderAccessHosts(hosts){
  const box=document.getElementById('access-hosts');
  if(!Array.isArray(hosts)||!hosts.length){box.innerHTML='';return}
  box.innerHTML='<h3>Hosts to check</h3><div class="data-warning">These hosts were added, or given a new credential, by someone who may no longer have admin access. They keep receiving jobs. Under <a href="#compute-section">Hosts</a>, disable any you don\'t trust, stop the agent there, then archive the host once it is offline.</div>'+
    tab(hosts,[
      ['Host',x=>x.name],
      ['State',x=>x.state+(x.schedulingDisabled?' (scheduling disabled)':'')],
      ['Enrolled by',x=>x.enrolledBy||'—'],
      ['Credential renewed by',x=>x.renewedBy||'—'],
      ['Admin access now',x=>x.adminAccess==='no'?(x.renewedBy&&x.renewedBy!==x.enrolledBy?'None under at least one of these names':'None under this name'):'Unknown: an organization or team grant may admit them']
    ]);
}
async function loadAccessHosts(opts,isCurrent){
  try{
    const hosts=await j('/api/v1/access-grants/hosts',opts);
    if(isCurrent())renderAccessHosts(hosts);
  }catch(e){
    if(isCurrent())document.getElementById('access-hosts').innerHTML='<div class="data-warning">Could not check who enrolled your hosts: '+esc(String(e.message||e))+'</div>';
  }
}
async function loadAccessGrants(opts={},isCurrent=()=>true){
  if(!canManageAccess()){renderAccessGrants(null);return}
  const hostsDone=loadAccessHosts(opts,isCurrent);
  try{
    const grants=await j('/api/v1/access-grants',opts);
    if(isCurrent())renderAccessGrants(grants);
  }catch(e){
    if(isCurrent())renderAccessGrants(null,String(e.message||e));
  }
  await hostsDone;
}
async function changeAccess(action,done){
  if(accessGrantsBusy)return;
  accessGrantsBusy=true;
  const add=document.getElementById('access-add');
  add.disabled=true;
  try{
    await action();
    message(done,'success');
    await loadAccessGrants();
  }catch(e){message(e.message,'error')}
  finally{accessGrantsBusy=false;add.disabled=false}
}
async function addAccessGrant(){
  const field=document.getElementById('access-name');
  const name=field.value.trim();
  if(!name){message('Enter a GitHub user, organization or organization/team.','error');return}
  const kind=document.getElementById('access-kind').value;
  const role=document.getElementById('access-role').value;
  await changeAccess(async()=>{
    await j('/api/v1/access-grants',{method:'POST',headers:{'content-type':'application/json'},
      body:JSON.stringify({kind,name,role})});
    field.value='';
  },name+' can now sign in as '+role+'.');
}
async function removeAccessGrant(button){
  const name=button.dataset.accessName;
  if(!confirm('Remove access for '+name+'? Anyone signed in through it loses access, unless another grant admits them.'))return;
  await changeAccess(()=>j('/api/v1/access-grants/'+encodeURIComponent(button.dataset.accessRemove),{method:'DELETE'}),
    'Access removed for '+name+'.');
}
