package githubappsetup

import (
	"net/http"
	"net/url"
	"strings"
)

const (
	accountPersonal     = "personal"
	accountOrganization = "organization"
	setupLinkCommand    = "docker compose exec control runnerhub-setup-link"
)

// formState is what the setup form shows, notably after a rejected submission.
type formState struct {
	problem string
	// token is echoed back only after it was verified, so that fixing another
	// field does not need the link again.
	token string
	// adminKey keeps the admin key field open.
	adminKey bool
	account  string
	org      string
	members  bool
}

// authorizeStart checks the setup link or, as a fallback, the admin key. It
// returns the hash of the link used, if any, or a problem to show the user.
func (m *Manager) authorizeStart(form url.Values) (linkHash, problem string) {
	token := strings.TrimSpace(form.Get("setup_token"))
	if token != "" {
		if hash, ok := m.matchSetupLink(token); ok {
			return hash, ""
		}
	}
	key := strings.TrimSpace(form.Get("admin_key"))
	switch {
	case key != "" && m.cfg.Authorize(key):
		return "", ""
	case key != "":
		return "", "That admin key is not valid for this RunnerHub."
	case token != "":
		return "", "This setup link has expired, was replaced by a newer one or is incomplete. Print a new one."
	}
	return "", "Open a setup link or enter the admin key."
}

// parseAccount returns the organization to create the App on, or "" for the
// user's personal account.
func parseAccount(form url.Values) (org, problem string) {
	org = strings.TrimSpace(form.Get("org"))
	switch form.Get("account") {
	case accountPersonal:
		if org != "" {
			return "", "You entered an organization name. Choose “An organization”, or clear the name."
		}
		return "", ""
	case accountOrganization:
		if org == "" {
			return "", "Enter the organization's name."
		}
	case "": // A caller without the choice: the name decides.
	default:
		return "", "Choose where to create the GitHub App."
	}
	if org != "" && !orgPattern.MatchString(org) {
		return "", "That is not a valid GitHub organization name."
	}
	return org, ""
}

// parseMembers reports whether the user asked for the organization permission
// Members: read. Only an organization App can use it: a personal App is private
// and cannot be installed on an organization.
func parseMembers(form url.Values, org string) (members bool, problem string) {
	switch form.Get("members") {
	case "":
		return false, ""
	case "read":
		if org == "" {
			return false, "Reading organization members only works with an organization App. Clear that choice, or choose “An organization”."
		}
		return true, ""
	}
	return false, "Choose whether RunnerHub may read the organization's members."
}

func (m *Manager) form(w http.ResponseWriter, s formState) {
	status := http.StatusOK
	msg := ""
	if s.problem != "" {
		status = http.StatusBadRequest
		msg = `<p class="error" role="alert">` + htmlEscape(s.problem) + `</p>`
	}
	open, personal, organization, members := "", " checked", "", ""
	if s.adminKey {
		open = " open"
	}
	if s.members {
		members = " checked"
	}
	if s.account == accountOrganization {
		personal, organization = "", " checked"
	}
	// This page is shown before the link or key is checked, so it does not name
	// the account.
	who := `For a personal App, the GitHub account that creates it becomes RunnerHub's administrator. For an organization App, it is the first account that signs in from this browser after setup and confirms.`
	if m.reserved() {
		who = `Only the GitHub account in <code>RUNNERHUB_GITHUB_OWNER</code> can become this RunnerHub's administrator. Sign in to GitHub with that account before you continue.`
	}
	// Everything works without JavaScript through the admin key. The script
	// only takes the token out of the URL fragment, which browsers never send
	// to a server, and hides fields that do not apply.
	m.page(w, status, "Connect RunnerHub to GitHub", `<style>
fieldset{border:0;margin:1.5rem 0;padding:0}legend{font-weight:600;padding:0}
.choice{font-weight:400;margin:.5rem 0}.choice input{display:inline;width:auto;margin:0 .5rem 0 0}
pre{overflow-x:auto;padding:.75rem;border:1px solid #8884;border-radius:6px}summary{cursor:pointer}
</style>`+msg+`
<p>RunnerHub needs its own GitHub App to register runners and see queued jobs. GitHub will create one for you with the right settings. You only need to confirm it.</p>
<form method="post" action="`+SetupPath+`" autocomplete="off">
  <input type="hidden" id="setup-token" name="setup_token" value="`+htmlEscape(s.token)+`">
  <p id="link-note" hidden>You opened a one-time setup link, so no admin key is needed.</p>
  <div id="proof">
    <p>First, show that you run this RunnerHub. In the folder with its <code>compose.yaml</code>, print a one-time setup link and open it:</p>
    <pre>`+setupLinkCommand+`</pre>
    <p class="muted">On TrueNAS, open a shell in the control container and run <code>runnerhub-setup-link</code>. A link works for an hour. If you already have one, open it again.</p>
    <details`+open+`>
      <summary>Use the admin key instead</summary>
      <label>Admin key
        <input name="admin_key" type="password" autocomplete="off">
        <small>The <code>RUNNERHUB_ADMIN_KEY</code> value from your <code>.env</code> file. On TrueNAS, open a shell in the control container and run <code>cat /run/runnerhub-secrets/admin-key</code>.</small>
      </label>
    </details>
  </div>
  <fieldset>
    <legend>Where should GitHub create the App?</legend>
    <label class="choice"><input type="radio" name="account" value="`+accountPersonal+`"`+personal+`>My personal account</label>
    <label class="choice"><input type="radio" id="organization" name="account" value="`+accountOrganization+`"`+organization+`>An organization</label>
    <p class="muted">`+who+`</p>
    <div id="org-field"><label>Organization name
      <input id="org" name="org" value="`+htmlEscape(s.org)+`" pattern="[A-Za-z0-9\-]{1,39}">
      <small>Only for an organization App.</small>
    </label>
    <label class="choice"><input type="checkbox" id="members" name="members" value="read"`+members+`>Let RunnerHub read the organization's members
      <small>Only needed if you want to let everyone in the organization or one of its teams sign in to RunnerHub. You can also add this later on GitHub.</small>
    </label></div>
  </fieldset>
  <p class="muted">`+connectNotice+`</p>
  <button type="submit">Create GitHub App</button>
</form>
<script>
(function(){
  var get=function(id){return document.getElementById(id)},token=get('setup-token'),org=get('org'),members=get('members');
  function readLink(){
    if(location.hash.indexOf('#token=')===0){
      token.value=location.hash.slice(7);
      history.replaceState(null,'',location.pathname);
    }
    get('proof').hidden=token.value!=='';
    get('link-note').hidden=token.value==='';
  }
  function showOrg(){
    var on=get('organization').checked;
    get('org-field').hidden=!on;org.disabled=members.disabled=!on;org.required=on;
  }
  readLink();showOrg();
  addEventListener('hashchange',readLink);
  document.addEventListener('change',showOrg);
  addEventListener('pageshow',showOrg);
})();
</script>`)
}
