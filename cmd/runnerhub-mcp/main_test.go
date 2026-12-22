package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/api"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/mcpaccess"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPStdioSubprocess(t *testing.T) {
	if os.Getenv("RUNNERHUB_MCP_TEST_STDIO") != "true" {
		return
	}
	if err := run(context.Background(), nil); err != nil {
		_, _ = os.Stderr.WriteString(err.Error())
		os.Exit(1)
	}
	os.Exit(0)
}

func TestLoginApprovesRunningStdioServerWithoutRefresh(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("RUNNERHUB_MCP_CREDENTIALS_FILE", filepath.Join(dir, "credentials.json"))
	t.Setenv("RUNNERHUB_MCP_NO_BROWSER", "true")
	t.Setenv("RUNNERHUB_API_TOKEN", "")
	t.Setenv("RUNNERHUB_MCP_PAIR", "true")
	registry, err := mcpaccess.New(filepath.Join(dir, "grants.json"))
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	manager := auth.New(auth.Config{
		APIKeys: auth.ParseKeys("test-admin:admin"),
		PairedAuthenticator: func(token string) (auth.Principal, bool) {
			id, name, _, ok := registry.LookupGrant(token)
			if !ok {
				return auth.Principal{}, false
			}
			return auth.Principal{ID: id, Name: "mcp:" + id, DisplayName: name, Role: auth.RoleViewer, MCP: true}, true
		},
	})
	hub := httptest.NewServer((&api.Service{Store: st, MCP: registry, Auth: manager}).Handler())
	defer hub.Close()
	t.Setenv("RUNNERHUB_URL", hub.URL)

	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMCPStdioSubprocess$")
	command.Env = append(os.Environ(), "RUNNERHUB_MCP_TEST_STDIO=true")
	command.Stderr = os.Stderr
	session, err := mcp.NewClient(&mcp.Implementation{Name: "stdio-test"}, nil).Connect(ctx, &mcp.CommandTransport{Command: command}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	checkHosts := func(wantError bool) {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "runnerhub_list_hosts"})
		if err != nil || result.IsError != wantError {
			t.Fatalf("hosts tool = %+v, %v", result, err)
		}
	}
	checkHosts(true)

	loginDone := make(chan error, 1)
	go func() { loginDone <- run(ctx, []string{"login"}) }()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	var pending mcpaccess.Entry
	for pending.RequestID == "" {
		select {
		case <-ctx.Done():
			t.Fatal("login did not create a device request")
		case <-ticker.C:
			if entries := registry.List(); len(entries) == 1 {
				pending = entries[0]
			}
		}
	}
	browser := *hub.Client()
	browser.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	get, _ := http.NewRequestWithContext(ctx, http.MethodGet, hub.URL+"/mcp/connections?request="+pending.RequestID, nil)
	get.Header.Set("Authorization", "Bearer test-admin")
	page, err := browser.Do(get)
	if err != nil {
		t.Fatal(err)
	}
	page.Body.Close()
	if page.StatusCode != http.StatusOK {
		t.Fatalf("approval page returned %d", page.StatusCode)
	}
	form := url.Values{"id": {pending.RequestID}, "action": {"approve-viewer"}}
	post, _ := http.NewRequestWithContext(ctx, http.MethodPost, hub.URL+"/mcp/connections", strings.NewReader(form.Encode()))
	post.Header.Set("Authorization", "Bearer test-admin")
	post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	post.Header.Set("Origin", hub.URL)
	resp, err := browser.Do(post)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("approval returned %d", resp.StatusCode)
	}
	select {
	case err := <-loginDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(errors.New("login did not detect approval"))
	}
	checkHosts(false)
	if err := registry.Decide(pending.RequestID, "revoke"); err != nil {
		t.Fatal(err)
	}
	checkHosts(true)
}
