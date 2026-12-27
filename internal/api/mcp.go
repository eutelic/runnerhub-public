package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/mcpaccess"
)

func (s *Service) mcpWorkerApprovalCreate(w http.ResponseWriter, r *http.Request) {
	if s.Auth == nil || s.Auth.WorkerApprovals() == nil {
		http.Error(w, "worker approvals unavailable", http.StatusServiceUnavailable)
		return
	}
	principal := auth.PrincipalFrom(r.Context())
	if !principal.MCP || principal.Role != auth.RoleOperator || principal.ID == "" {
		http.Error(w, "paired MCP operator required", http.StatusForbidden)
		return
	}
	var in struct {
		PoolID     string `json:"pool_id"`
		Repository string `json:"repository"`
		Workflow   string `json:"workflow"`
		Public     bool   `json:"public"`
	}
	if !decode(w, r, &in) {
		return
	}
	var err error
	if in.PoolID, in.Repository, in.Workflow, err = auth.CanonicalWorkerStart(in.PoolID, in.Repository, in.Workflow); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	device := firstNonEmpty(principal.DisplayName, principal.Name)
	app, err := s.Auth.WorkerApprovals().Request(principal.ID, device, in.PoolID, in.Repository, in.Workflow, in.Public)
	if err != nil {
		if errors.Is(err, auth.ErrWorkerApprovalDeviceLimit) || errors.Is(err, auth.ErrWorkerApprovalLimit) {
			w.Header().Set("Retry-After", "120")
			http.Error(w, err.Error(), http.StatusTooManyRequests)
			return
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":           app.ID,
		"code":         app.Code,
		"status":       app.Status,
		"expires_at":   app.Expires,
		"approval_url": "/mcp/connections?worker_approval=" + url.QueryEscape(app.ID),
	})
}

func (s *Service) mcpWorkerApprovalStatus(w http.ResponseWriter, r *http.Request) {
	if s.Auth == nil || s.Auth.WorkerApprovals() == nil {
		http.Error(w, "worker approvals unavailable", http.StatusServiceUnavailable)
		return
	}
	principal := auth.PrincipalFrom(r.Context())
	if !principal.MCP || principal.Role != auth.RoleOperator || principal.ID == "" {
		http.Error(w, "paired MCP operator required", http.StatusForbidden)
		return
	}
	app, token, ok := s.Auth.WorkerApprovals().GetForOwner(r.PathValue("id"), principal.ID)
	if !ok {
		http.Error(w, "unknown or expired worker approval", http.StatusNotFound)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	resp := map[string]any{
		"id":         app.ID,
		"code":       app.Code,
		"status":     app.Status,
		"expires_at": app.Expires,
	}
	if app.Status == "approved" && token != "" {
		resp["token"] = token
	}
	writeJSON(w, http.StatusOK, resp)
}

// mcpWorkerApprovalList shows non-MCP operators and administrators exactly what
// each pending worker start would authorize before they decide.
func (s *Service) mcpWorkerApprovalList(w http.ResponseWriter, r *http.Request) {
	if s.Auth == nil || s.Auth.WorkerApprovals() == nil {
		http.Error(w, "worker approvals unavailable", http.StatusServiceUnavailable)
		return
	}
	principal := auth.PrincipalFrom(r.Context())
	if principal.MCP || !principal.AtLeast(auth.RoleOperator) {
		http.Error(w, "non-MCP operator or administrator required", http.StatusForbidden)
		return
	}
	pending := s.Auth.WorkerApprovals().ListPending()
	items := make([]map[string]any, 0, len(pending))
	for _, app := range pending {
		items = append(items, map[string]any{
			"id": app.ID, "code": app.Code, "device": app.Device, "pool_id": app.PoolID,
			"repository": app.Repository, "workflow": app.Workflow, "public": app.Public,
			"created": app.Created, "expires_at": app.Expires,
		})
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"approvals": items})
}

func (s *Service) mcpWorkerApprovalDecide(w http.ResponseWriter, r *http.Request) {
	if s.Auth == nil || s.Auth.WorkerApprovals() == nil {
		http.Error(w, "worker approvals unavailable", http.StatusServiceUnavailable)
		return
	}
	principal := auth.PrincipalFrom(r.Context())
	if principal.MCP || !principal.AtLeast(auth.RoleOperator) {
		http.Error(w, "non-MCP operator or administrator required", http.StatusForbidden)
		return
	}
	var in struct {
		Action string `json:"action"`
	}
	if !decode(w, r, &in) {
		return
	}
	app, err := s.Auth.WorkerApprovals().Decide(r.PathValue("id"), strings.TrimSpace(in.Action))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"id":         app.ID,
		"status":     app.Status,
		"expires_at": app.Expires,
	})
}

func pairResponse(status string, entry mcpaccess.Entry) map[string]any {
	result := map[string]any{"status": status, "pairing_version": 2}
	switch status {
	case "pending":
		result["request_id"] = entry.RequestID
		result["code"] = entry.Code()
		result["expires_at"] = entry.Expires
	case "approved":
		result["scope"] = entry.Scope
	}
	return result
}

func (s *Service) mcpPairStatus(w http.ResponseWriter, r *http.Request) {
	if s.MCP == nil {
		http.Error(w, "pairing unavailable", http.StatusServiceUnavailable)
		return
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		token = ""
	}
	w.Header().Set("Cache-Control", "no-store")
	status, entry := s.MCP.Pairing(token)
	writeJSON(w, http.StatusOK, pairResponse(status, entry))
}

func (s *Service) mcpPairRequest(w http.ResponseWriter, r *http.Request) {
	if s.MCP == nil {
		http.Error(w, "pairing unavailable", http.StatusServiceUnavailable)
		return
	}
	if r.Header.Get("Content-Type") != "application/json" {
		http.Error(w, "JSON required", http.StatusUnsupportedMediaType)
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, 513))
	if err != nil || len(data) > 512 {
		http.Error(w, "invalid request size", http.StatusBadRequest)
		return
	}
	var input struct {
		Name  string `json:"name"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(data, &input); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	_, err = s.MCP.Request(input.Token, input.Name, s.clientSource(r))
	switch {
	case errors.Is(err, mcpaccess.ErrRateLimited):
		w.Header().Set("Retry-After", "60")
		http.Error(w, "pairing is rate limited; retry shortly", http.StatusTooManyRequests)
		return
	case errors.Is(err, mcpaccess.ErrCapacity):
		w.Header().Set("Retry-After", "60")
		http.Error(w, "too many pending device requests; retry shortly", http.StatusServiceUnavailable)
		return
	case err != nil:
		http.Error(w, "connection request rejected", http.StatusBadRequest)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	status, entry := s.MCP.Pairing(input.Token)
	writeJSON(w, http.StatusOK, pairResponse(status, entry))
}

func (s *Service) mcpConnections(w http.ResponseWriter, r *http.Request) {
	if s.MCP == nil || s.Auth == nil {
		http.Error(w, "pairing unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	var form url.Values
	if r.Method == http.MethodPost {
		var valid bool
		form, valid = mcpConnectionForm(w, r)
		if !valid {
			return
		}
		if csrf := form.Get("csrf"); csrf != "" {
			r = r.Clone(r.Context())
			r.Header.Set("X-RunnerHub-CSRF", csrf)
		}
	}
	principal, err := s.Auth.Authenticate(r)
	if err != nil {
		if r.Method == http.MethodGet && s.GitHubAuth != nil {
			if id := r.URL.Query().Get("request"); validMCPRequestID(id) {
				http.Redirect(w, r, "/auth/github/login?mcp_request="+url.QueryEscape(id), http.StatusFound)
				return
			}
			if id := r.URL.Query().Get("worker_approval"); auth.ValidWorkerApprovalID(id) {
				http.Redirect(w, r, "/auth/github/login?worker_approval="+url.QueryEscape(id), http.StatusFound)
				return
			}
		}
		http.Error(w, "sign in as RunnerHub administrator", http.StatusUnauthorized)
		return
	}
	if !principal.IsAdmin() {
		http.Error(w, "administrator required", http.StatusForbidden)
		return
	}
	// A paired device keeps its access after the person who approved it loses
	// theirs, so an access grant is not enough.
	if !principal.CanActAsOwner() {
		http.Error(w, "only the RunnerHub owner can manage MCP connections", http.StatusForbidden)
		return
	}
	if r.Method == http.MethodPost {
		if action, ok := strings.CutPrefix(form.Get("action"), "worker-"); ok {
			s.decideWorkerApprovalForm(w, r, form.Get("id"), action)
			return
		}
		if err := s.MCP.Decide(form.Get("id"), form.Get("action")); err != nil {
			http.Error(w, "unknown or expired connection", http.StatusNotFound)
			return
		}
		http.Redirect(w, r, "/mcp/connections", http.StatusSeeOther)
		return
	}
	s.showMCPConnections(w, r)
}

func mcpConnectionForm(w http.ResponseWriter, r *http.Request) (url.Values, bool) {
	if !mcpSameOrigin(r) || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		http.Error(w, "RunnerHub refused this form because it did not come from its own page. If you were on the MCP connections page, let your reverse proxy pass on the original Host header.", http.StatusForbidden)
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, 1025))
	if err != nil || len(data) > 1024 {
		http.Error(w, "invalid form size", http.StatusBadRequest)
		return nil, false
	}
	form, err := url.ParseQuery(string(data))
	if err != nil || len(form["id"]) != 1 || len(form["action"]) != 1 ||
		len(form.Get("id")) > 128 || len(form["csrf"]) > 1 {
		http.Error(w, "invalid action", http.StatusBadRequest)
		return nil, false
	}
	return form, true
}

func (s *Service) showMCPConnections(w http.ResponseWriter, r *http.Request) {
	entries := s.MCP.List()
	var approvals []workerApprovalView
	focus := r.URL.Query().Get("worker_approval")
	if store := s.Auth.WorkerApprovals(); store != nil {
		if focus != "" {
			// Show exactly the request the link points at; the full list
			// stays available at /mcp/connections.
			app, ok := store.GetPending(focus)
			if !ok {
				http.Error(w, "This worker approval is no longer pending. Ask the agent to request it again.", http.StatusNotFound)
				return
			}
			approvals = []workerApprovalView{newWorkerApprovalView(app, true)}
			entries = nil
		} else {
			for _, app := range store.ListPending() {
				approvals = append(approvals, newWorkerApprovalView(app, false))
			}
		}
	} else if focus != "" {
		http.Error(w, "This worker approval is no longer pending. Ask the agent to request it again.", http.StatusNotFound)
		return
	}
	if id := r.URL.Query().Get("request"); id != "" {
		// A focused device link shows only that device, never worker approvals.
		approvals = nil
		for _, entry := range entries {
			if entry.RequestID == id && !entry.Approved {
				entries = []mcpaccess.Entry{entry}
				id = ""
				break
			}
		}
		if id != "" {
			http.Error(w, "This device request is no longer pending. Return to the installer for its status.", http.StatusNotFound)
			return
		}
	}
	page := struct {
		Entries   []mcpaccess.Entry
		Approvals []workerApprovalView
		Focused   bool
		CSRF      string
	}{Entries: entries, Approvals: approvals, Focused: focus != ""}
	if s.GitHubAuth != nil {
		page.CSRF = s.GitHubAuth.Status(r).CSRF
	}
	// A no-referrer policy can give a native form POST a null Origin.
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = mcpConnectionsPage.Execute(w, page)
}

type workerApprovalView struct {
	ID, Code, Device, PoolID, Repository, Workflow string
	Public, Focus                                  bool
	Requested, Expires                             string
}

func newWorkerApprovalView(app auth.WorkerApproval, focus bool) workerApprovalView {
	return workerApprovalView{
		ID: app.ID, Code: app.Code, Device: app.Device, PoolID: app.PoolID,
		Repository: app.Repository, Workflow: app.Workflow, Public: app.Public, Focus: focus,
		Requested: app.Created.UTC().Format("2006-01-02 15:04:05 MST"),
		Expires:   fmt.Sprintf("%s (%s left)", app.Expires.UTC().Format("15:04:05 MST"), time.Until(app.Expires).Round(time.Second)),
	}
}

func (s *Service) decideWorkerApprovalForm(w http.ResponseWriter, r *http.Request, id, action string) {
	store := s.Auth.WorkerApprovals()
	if store == nil || (action != "approve" && action != "deny") {
		http.Error(w, "invalid action", http.StatusBadRequest)
		return
	}
	if _, err := store.Decide(id, action); err != nil {
		http.Error(w, "unknown or expired worker approval", http.StatusNotFound)
		return
	}
	http.Redirect(w, r, "/mcp/connections", http.StatusSeeOther)
}

func validMCPRequestID(id string) bool {
	return len(id) == 32 && strings.Trim(id, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-") == ""
}

func mcpSameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	site := r.Header.Get("Sec-Fetch-Site")
	if site != "" && site != "same-origin" {
		return false
	}
	return origin == "https://"+r.Host || origin == "http://"+r.Host
}

var mcpConnectionsPage = template.Must(template.New("connections").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width">
<title>RunnerHub MCP connections</title>
<style>
:root {color-scheme:dark;font:15px/1.5 system-ui,sans-serif;background:#101923;color:#e6edf5}
body{max-width:950px;margin:5vh auto;padding:20px}
main{background:#172434;border:1px solid #34475b;border-radius:12px;padding:24px}
a{color:#9fd3ed} table{width:100%;border-collapse:collapse}
td,th{text-align:left;padding:12px;border-bottom:1px solid #34475b;vertical-align:top}
button{background:#263c53;color:inherit;border:1px solid #49617a;border-radius:7px;padding:7px 11px;cursor:pointer}
button:hover{background:#355675}form{display:inline-block;margin:3px}
.warning{color:#ffcb9a}.small{font-size:13px;color:#bcc8d8}
</style></head><body><main>
<p><a href="/">Back to RunnerHub</a></p><h1>MCP connections</h1>
<p>Approve a local MCP client to inspect RunnerHub. Viewer access is read-only.
Operator access additionally allows requesting <strong>one worker</strong> in an existing pool.
Other administrative API operations remain blocked. Approvals persist until revoked.</p>
<p class="warning">Only approve clients you recognize. On an unencrypted LAN, client tokens can be intercepted; prefer HTTPS.</p>
{{if .Approvals}}<h2>Worker start approvals</h2>
<p class="warning">An approval lets the named device start <strong>one worker</strong> with exactly the values below. It expires shortly and works once. Match the code with the one the agent showed you.</p>
<table><thead><tr><th>Request</th><th>Details</th><th>Action</th></tr></thead><tbody>
{{range .Approvals}}<tr{{if .Focus}} style="outline:2px solid #9fd3ed"{{end}}><td>Code <strong>{{.Code}}</strong><br><span class="small">Requested {{.Requested}}<br>Expires {{.Expires}}</span></td>
<td>Device: <strong>{{.Device}}</strong><br>Pool: {{.PoolID}}<br>Repository: {{if .Repository}}{{.Repository}}{{else}}<span class="small">(not specified)</span>{{end}}<br>Workflow: {{if .Workflow}}{{.Workflow}}{{else}}<span class="small">(not specified)</span>{{end}}<br>Public repository: {{if .Public}}<span class="warning">yes</span>{{else}}no{{end}}</td>
<td><form action="/mcp/connections" method="post"><input type="hidden" name="id" value="{{.ID}}">{{if $.CSRF}}<input type="hidden" name="csrf" value="{{$.CSRF}}">{{end}}
<button type="submit" name="action" value="worker-approve">Approve worker start</button>
<button type="submit" name="action" value="worker-deny">Deny</button></form></td></tr>{{end}}</tbody></table>
{{end}}
{{if not .Focused}}<h2>Devices</h2>
<table><thead><tr><th>Client</th><th>Requested</th><th>Access</th><th>Action</th></tr></thead>
<tbody>{{range .Entries}}<tr><td>{{.Name}}{{if not .Approved}}<br><span class="small">Device code <strong>{{.Code}}</strong></span>{{end}}</td><td>{{.Created.Format "2006-01-02 15:04 MST"}}</td>
<td>{{if .Approved}}{{.Scope}}{{else}}Pending (10 min expiry){{end}}</td><td>
{{if .Approved}}
<form action="/mcp/connections" method="post"><input type="hidden" name="id" value="{{.RequestID}}">{{if $.CSRF}}<input type="hidden" name="csrf" value="{{$.CSRF}}">{{end}}
<button type="submit" name="action" value="revoke">Revoke</button></form>
{{else}}
<form action="/mcp/connections" method="post"><input type="hidden" name="id" value="{{.RequestID}}">{{if $.CSRF}}<input type="hidden" name="csrf" value="{{$.CSRF}}">{{end}}
<button type="submit" name="action" value="approve-viewer">Allow read-only access</button>
<button type="submit" name="action" value="approve-operator">Approve operator</button>
<button type="submit" name="action" value="deny">Deny</button></form>
{{end}}
</td></tr>{{else}}<tr><td colspan="4" class="small">No MCP connections</td></tr>{{end}}</tbody>
</table>{{end}}</main></body></html>`))
