// Dashboard entry point. The Go asset handler assembles dashboard/manifest.json.
restoreHistoryFiltersFromURL();
initPageNav();
window.addEventListener('popstate',()=>{
  restoreHistoryFiltersFromURL();
  if(activityPageVisible()&&(auth.authenticated||els.token.value))loadHistory();
});
renderMachineBootstrap();
refresh();
refreshMachineOperation();
refreshRecentOperations();
setInterval(()=>{
  if(document.hidden)return;
  renderMachineBootstrap();
  refreshMachineOperation();
  if(els.autoRefresh?.checked){refreshRecentOperations();if(!refreshInFlight)refresh()}
},10000);
