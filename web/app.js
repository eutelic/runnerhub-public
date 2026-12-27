// Dashboard entry point. The Go asset handler assembles dashboard/manifest.json.
rememberPage();
openHistoryEntry();
initPageNav();
window.addEventListener('popstate',()=>{
  openHistoryEntry();
  if(activityPageVisible()&&canUseAPI())loadHistory();
});
signedOut=true; // Until the first refresh knows better.
window.addEventListener('pagehide',event=>{if(event.persisted)hidePage()});
window.addEventListener('pageshow',event=>{if(event.persisted)checkRestoredPage()});
document.addEventListener('visibilitychange',()=>{
  if(!document.hidden&&Date.now()-authLoadedAt>10000)void checkSignIn();
});
renderMachineBootstrap();
refresh();
refreshMachineOperation();
refreshRecentOperations();
setInterval(()=>{
  if(document.hidden)return;
  renderMachineBootstrap();
  refreshMachineOperation();
  if(pageHidden||els.autoRefresh?.checked){refreshRecentOperations();if(!refreshInFlight)refresh()}
  else if(Date.now()-authLoadedAt>60000)void checkSignIn();
},10000);
