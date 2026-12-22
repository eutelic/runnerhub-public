// Test loader for the exact feature order used by the embedded Go asset handler.
const fs = require('node:fs');
const path = require('node:path');
function dashboardSource() {
  const files = JSON.parse(fs.readFileSync(path.join(__dirname,'dashboard/manifest.json'),'utf8'));
  return files.map(file=>'\n// '+file+'\n'+fs.readFileSync(path.join(__dirname,file),'utf8')+'\n').join('');
}
module.exports = {dashboardSource};
