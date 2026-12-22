// DOM helpers shared by dashboard feature renderers.
function show(el,on){el.classList.toggle('hidden',!on)}
function bind(id,event,handler){const el=document.getElementById(id);if(el)el.addEventListener(event,handler)}
// Focus identity of the focused control inside container: an explicit data-focus-key when
// present (unique per control+action), else the full set of its data-* attributes, else its id.
function captureFocus(container){
  const el=typeof document==='undefined'?null:document.activeElement;
  if(!el||el===container||typeof container.contains!=='function'||!container.contains(el))return null;
  const quote=v=>'"'+String(v).replace(/["\\]/g,'\\$&')+'"';
  const attrs=[...(el.attributes||[])];
  const key=attrs.find(a=>a.name==='data-focus-key');
  let selector='';
  if(key)selector='[data-focus-key='+quote(key.value)+']';
  else{
    const data=attrs.filter(a=>a.name.startsWith('data-'));
    if(data.length)selector=data.map(a=>'['+a.name+'='+quote(a.value)+']').join('');
    else if(el.id)selector='#'+(typeof CSS!=='undefined'&&CSS.escape?CSS.escape(el.id):el.id);
  }
  return selector?{selector,tag:String(el.tagName||'').toLowerCase()}:null;
}
function restoreFocus(container,saved){
  if(!saved)return;
  const next=[...container.querySelectorAll(saved.selector)].find(n=>String(n.tagName||'').toLowerCase()===saved.tag);
  if(next&&typeof next.focus==='function')next.focus({preventScroll:true});
}
// Background refreshes must not disturb text entry; buttons, links and summaries are safe to
// rerender because focus is restored to the equivalent control.
function isEditableFocus(container){
  const el=typeof document==='undefined'?null:document.activeElement;
  if(!el||!container||!container.contains(el))return false;
  return ['INPUT','TEXTAREA','SELECT'].includes(el.tagName)||el.isContentEditable===true;
}
function renderPreservingTableScroll(container,html){
  if(!container)return;
  if(container.innerHTML===html)return;
  const scroll=[...container.querySelectorAll('.table-wrap')].map(w=>({left:w.scrollLeft,top:w.scrollTop}));
  const openDetails=[...container.querySelectorAll('details')].map(d=>d.open);
  const focus=captureFocus(container);
  container.innerHTML=html;
  container.querySelectorAll('details').forEach((d,i)=>{if(openDetails[i])d.open=true});
  restoreFocus(container,focus);
  container.querySelectorAll('.table-wrap').forEach((w,i)=>{
    const pos=scroll[i];
    if(!pos)return;
    w.scrollLeft=pos.left;
    w.scrollTop=pos.top;
  });
}

