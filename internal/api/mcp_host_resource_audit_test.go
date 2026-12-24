package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/mcpserver"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPHostResourceAuditReadsAuthenticatedHeartbeats(t *testing.T) {
	ctx := t.Context()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const enrollmentToken = "test-enroll-token"
	hub, err := agenthub.New(st, enrollmentToken, "test-credentials-0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	enrolled, err := hub.Enroll(ctx, enrollmentToken, agent.EnrollRequest{Name: "TrueNAS Docker & NAS", Provider: "docker"})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	audit := &core.HostResourceAudit{
		CollectedAt: now,
		DanglingVolumes: core.AuditDanglingVolumes{
			AuditResourceNames: core.AuditResourceNames{Count: 1, Names: []string{"test-volume"}},
		},
	}
	for _, host := range []core.Host{
		{ID: "clean", Name: "clean", Provider: "docker", State: core.HostOnline, LastSeenAt: now, ResourceAudit: &core.HostResourceAudit{CollectedAt: now}},
		{ID: "stale", Name: "stale", Provider: "docker", State: core.HostOnline, LastSeenAt: now, ResourceAudit: &core.HostResourceAudit{CollectedAt: now.Add(-11 * time.Minute)}},
		{ID: "offline", Name: "offline", Provider: "docker", State: core.HostOffline, LastSeenAt: now, ResourceAudit: audit},
		{ID: "missing", Name: "old agent", Provider: "docker", State: core.HostOnline, LastSeenAt: now},
		{ID: "archived", Name: "TrueNAS Docker & NAS", Provider: "docker", State: core.HostArchived, LastSeenAt: now, ResourceAudit: audit},
		{ID: "partial", Name: "partial", Provider: "docker", State: core.HostOnline, LastSeenAt: now, ResourceAudit: &core.HostResourceAudit{CollectedAt: now, UnavailableChecks: []string{core.AuditCheckNetworks}}},
		{ID: "process", Name: "process", Provider: "process", State: core.HostOnline, LastSeenAt: now},
	} {
		if err := st.UpsertHost(ctx, host); err != nil {
			t.Fatal(err)
		}
	}

	var approved atomic.Bool
	approved.Store(true)
	manager := auth.New(auth.Config{PairedAuthenticator: func(token string) (auth.Principal, bool) {
		return auth.Principal{ID: "id-test-device", Name: "test-device", Role: auth.RoleViewer, MCP: true}, token == "paired-token" && approved.Load()
	}})
	handler := (&Service{Store: st, Hub: hub, Auth: manager}).Handler()
	sendAudit := func(token string, audit *core.HostResourceAudit) *httptest.ResponseRecorder {
		t.Helper()
		payload, err := json.Marshal(agent.Heartbeat{HostID: enrolled.HostID, ResourceAudit: audit})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/heartbeat", bytes.NewReader(payload))
		req.Header.Set("Authorization", "Bearer "+token)
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		return res
	}
	if res := sendAudit("paired-token", audit); res.Code != http.StatusUnauthorized {
		t.Fatalf("viewer could post audit: %d %s", res.Code, res.Body)
	}
	if res := sendAudit(enrolled.AgentToken, audit); res.Code != http.StatusNoContent || res.Header().Get(agent.ResourceAuditHeader) != "1" || res.Header().Get(agent.RegistryMirrorAuditHeader) != "1" {
		t.Fatalf("authenticated audit failed: %d %s", res.Code, res.Body)
	}
	malformed := *audit
	malformed.CollectedAt = now.Add(time.Second)
	malformed.UnavailableChecks = []string{"private daemon error"}
	if res := sendAudit(enrolled.AgentToken, &malformed); res.Code != http.StatusNoContent {
		t.Fatalf("invalid audit prevented heartbeat: %d %s", res.Code, res.Body)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/hosts", nil)
	req.Header.Set("Authorization", "Bearer paired-token")
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"resourceAuditVerdict":"leaks suspected"`) ||
		!strings.Contains(res.Body.String(), `"resourceAudit":`) || strings.Contains(res.Body.String(), "private daemon error") {
		t.Fatalf("host API audit: %d %s", res.Code, res.Body)
	}

	apiServer := httptest.NewServer(handler)
	defer apiServer.Close()
	adapter, err := mcpserver.New(mcpserver.Config{BaseURL: apiServer.URL, Token: "paired-token", Client: apiServer.Client()})
	if err != nil {
		t.Fatal(err)
	}
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	server, err := adapter.MCP().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	client, err := mcp.NewClient(&mcp.Implementation{Name: "test-client"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	tools, err := client.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	const toolName = "runnerhub_host_resource_audit"
	var tool *mcp.Tool
	for _, item := range tools.Tools {
		if item.Name == toolName {
			tool = item
		}
	}
	if tool == nil || tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
		t.Fatalf("audit tool not advertised as read-only: %+v", tool)
	}
	call := func(selector string, wantError bool) []mcpHostResourceAuditView {
		t.Helper()
		args := map[string]any{}
		if selector != "" {
			args["host"] = selector
		}
		res, err := client.CallTool(ctx, &mcp.CallToolParams{Name: toolName, Arguments: args})
		if err != nil || res.IsError != wantError {
			t.Fatalf("MCP result = %+v, %v", res, err)
		}
		if wantError {
			return nil
		}
		data, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		var reply struct{ Hosts []mcpHostResourceAuditView }
		if err := json.Unmarshal(data, &reply); err != nil {
			t.Fatal(err)
		}
		return reply.Hosts
	}
	for _, selector := range []string{enrolled.HostID, "   truenas docker & nas   "} {
		hosts := call(selector, false)
		if len(hosts) != 1 || hosts[0].HostID != enrolled.HostID || hosts[0].Verdict != core.ResourceAuditLeaks ||
			!strings.Contains(hosts[0].Reason, "unattributed") || hosts[0].Audit.DanglingVolumes.Names[0] != "test-volume" {
			t.Fatalf("filtered audit %+v", hosts)
		}
	}
	want := map[string]string{
		enrolled.HostID: core.ResourceAuditLeaks, "clean": core.ResourceAuditClean,
		"stale": core.ResourceAuditUnavailable, "missing": core.ResourceAuditUnavailable,
		"offline": core.ResourceAuditUnavailable, "partial": core.ResourceAuditUnavailable,
		"process": core.ResourceAuditUnavailable,
	}
	hosts := call("", false)
	if len(hosts) != len(want) {
		t.Fatalf("unexpected fleet audit length %d", len(hosts))
	}
	for _, host := range hosts {
		if host.Verdict != want[host.HostID] || host.Reason == "" {
			t.Errorf("unexpected audit verdict %+v", host)
		}
	}
	call("unknown", true)
	approved.Store(false)
	call("", true)
}
