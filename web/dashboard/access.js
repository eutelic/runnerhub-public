// Dashboard access feature. Bundled into a private scope; see docs/DASHBOARD.md.
// Only the owner sees this section. The server enforces that on every request.
function isGrantedUser(){return Boolean(auth.authenticated&&auth.role&&!auth.owner)}
let accessGrantsBusy=false;
function renderAccessGrants(grants,error=''){
  const owner=Boolean(auth.authenticated&&auth.owner);
  show(document.getElementById('access-section'),owner);
  const list=document.getElementById('access-grants');
  if(!owner){list.innerHTML='';return}
  if(error){list.innerHTML='<div class="data-warning">Access grants are unavailable: '+esc(error)+'</div>';return}
  if(!Array.isArray(grants)){list.innerHTML='<span class="muted">Loading access grants…</span>';return}
  if(!grants.length){list.innerHTML='<span class="muted">Only you can sign in.</span>';return}
  const kinds={user:'User',org:'Organization',team:'Team'};
  const note=grants.some(x=>x.inactive)
    ?'<div class="data-warning">Inactive grants are not tied to your GitHub account, usually because a previous owner added them, and admit nobody. Add them again to restore access, or remove them.</div>':'';
  renderPreservingTableScroll(list,note+tab(grants,[
    ['Who',x=>x.name],
    ['Type',x=>kinds[x.kind]||x.kind],
    ['Role',x=>x.role+(x.inactive?' (inactive)':'')],
    ['',x=>'<button type="button" class="secondary compact" data-access-remove="'+esc(x.id)+'" data-access-name="'+esc(x.name)+'">Remove</button>',true],
    ['Added',x=>fmtTime(x.createdAt)]
  ]));
}
async function loadAccessGrants(opts={},isCurrent=()=>true){
  if(!auth.authenticated||!auth.owner){renderAccessGrants(null);return}
  try{
    const grants=await j('/api/v1/access-grants',opts);
    if(isCurrent())renderAccessGrants(grants);
  }catch(e){
    if(isCurrent())renderAccessGrants(null,String(e.message||e));
  }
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
