// Dashboard navigation feature. Bundled into a private scope; see docs/DASHBOARD.md.
function initPageNav(){
  const links=[...document.querySelectorAll('.page-nav a[data-page]')];
  const views=[...document.querySelectorAll('[data-page-view]')];
  if(!links.length||!views.length)return;
  const pageFromHash=()=>dashboardPageFromHash(location.hash,links);
  const activate=page=>{
    document.body.classList.add('page-navigation');
    views.forEach(view=>view.classList.toggle('page-view-active',view.dataset.pageView===page));
    links.forEach(link=>{
      if(link.dataset.page===page)link.setAttribute('aria-current','page');
      else link.removeAttribute('aria-current');
    });
  };
  links.forEach(link=>link.addEventListener('click',event=>{
    event.preventDefault();
    const href=link.getAttribute('href');
    if(location.hash!==href)history.pushState(null,'',href);
    activate(link.dataset.page);
    window.scrollTo(0,0);
    const heading=views.find(view=>view.dataset.pageView===link.dataset.page)?.querySelector('h2');
    if(heading){heading.tabIndex=-1;heading.focus?.({preventScroll:true})}
    if(link.dataset.page==='activity'&&(auth.authenticated||els.token.value))loadHistory();
  }));
  // Each page is a whole view, so a hash change (deep link, reload, in-page
  // link such as #compute-section, back/forward) shows that view from its top
  // instead of letting the browser jump to the matching card mid-page.
  const activateFromHash=()=>{
    activate(pageFromHash());
    window.scrollTo(0,0);
    requestAnimationFrame(()=>window.scrollTo(0,0));
  };
  window.addEventListener('popstate',activateFromHash);
  window.addEventListener('hashchange',activateFromHash);
  activateFromHash();
}
// Shared investigation links use the short #activity form; nav links use
// the section IDs. Both, and the bare page name, select the same page.
function dashboardPageFromHash(hash,links=[...document.querySelectorAll('.page-nav a[data-page]')]){
  const value=String(hash||'').replace(/^\/(?=#)/,'');
  const match=links.find(link=>link.getAttribute('href')===value||'#'+link.dataset.page===value);
  return match?.dataset.page||links[0]?.dataset.page||'overview';
}
function activityPageVisible(){
  return dashboardPageFromHash(location.hash)==='activity';
}
function message(text,kind=''){
  els.msg.className='status-message'+(kind?' '+kind:'');
  els.msg.textContent=text||'';
  show(document.getElementById('message-container'),Boolean(text));
}
