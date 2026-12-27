package api

import (
	"strconv"
	"testing"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
)

func TestScaleJITRunnerGroupCheckMirrorsListenerScope(t *testing.T) {
	repo := core.RunnerPool{RunnerGroupID: 7, Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}}
	org := core.RunnerPool{ID: "pool-org", RunnerGroupID: 9, Scope: core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"}}
	untrusted := org
	untrusted.TrustClass = core.TrustUntrusted
	for _, tc := range []struct {
		name   string
		pool   core.RunnerPool
		url    string
		group  int64
		wantOK bool
	}{
		{"repo default group differs from stored", repo, "https://github.com/acme/app", 1, true},
		{"repo matching group", repo, "https://github.com/acme/app", 7, true},
		{"org matching group", org, "https://github.com/acme", 9, true},
		{"org other group rejected", org, "https://github.com/acme", 1, false},
		{"untrusted other group rejected", untrusted, "https://github.com/acme", 1, false},
		{"untrusted matching group", untrusted, "https://github.com/acme", 9, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Organization runner names must carry the pool prefix.
			name := "runnerhub-pool-org.1"
			jit := encodeTestScaleJITConfig(t, 300, name, tc.group, tc.url)
			err := validateScaleWorkerJITConfig(tc.pool, createScaleWorkerRequest{RunnerName: name, JITConfig: jit, GitHubRunnerID: 300})
			if (err == nil) != tc.wantOK {
				t.Fatalf("err=%v wantOK=%t", err, tc.wantOK)
			}
		})
	}
}

// githubScaleSetRunner is the .runner file GitHub returned for a real scale-set
// registration (runner 2.337.0), with URLs replaced. It has no gitHubUrl.
func githubScaleSetRunner(scaleSet string, group int) map[string]any {
	return map[string]any{
		"AgentId": "17913", "AgentName": "runnerhub-pool-org.1", "DisableUpdate": "True", "Ephemeral": "True",
		"PoolId": strconv.Itoa(group), "PoolName": nil, "RunnerScaleSetId": "1", "RunnerScaleSetName": scaleSet,
		"ServerUrl": "https://pipelines.example.test/tenant/", "ServerUrlV2": "https://broker.example.test/",
		"UseV2Flow": "true", "WorkFolder": "_work",
	}
}

func TestScaleJITAcceptsRealGitHubPayload(t *testing.T) {
	repo := core.RunnerPool{ID: "pool-repo", RunnerGroupID: 1, Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}}
	publisher := repo
	publisher.ScaleSetName = "runnerhub-publisher"
	org := core.RunnerPool{ID: "pool-org", RunnerGroupID: 9, ScaleSetName: "shared", Scope: core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"}}
	with := func(p map[string]any, key string, value any) map[string]any { p[key] = value; return p }
	for _, tc := range []struct {
		name    string
		pool    core.RunnerPool
		payload map[string]any
		wantOK  bool
	}{
		{"repository with default name", repo, githubScaleSetRunner("runnerhub", 1), true},
		{"repository without a recorded name", repo, githubScaleSetRunner("custom", 1), true},
		{"repository with own name", publisher, githubScaleSetRunner("runnerhub-publisher", 1), true},
		{"organization", org, githubScaleSetRunner("shared", 9), true},
		{"another scale set", publisher, githubScaleSetRunner("runnerhub", 1), false},
		{"another organization scale set", org, githubScaleSetRunner("other", 9), false},
		{"another group", org, githubScaleSetRunner("shared", 1), false},
		{"no scale set or URL", repo, githubScaleSetRunner("", 1), false},
		{"URL still checked when present", repo, with(githubScaleSetRunner("runnerhub", 1), "GitHubUrl", "https://github.com/evil/repo"), false},
		{"repository on Enterprise Server", repo, with(githubScaleSetRunner("runnerhub", 1), "GitHubUrl", "https://github.example.com/acme/app"), true},
		{"another repository on Enterprise Server", repo, with(githubScaleSetRunner("runnerhub", 1), "GitHubUrl", "https://github.example.com/evil/app"), false},
		{"another runner", repo, with(githubScaleSetRunner("runnerhub", 1), "AgentId", "17914"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateScaleWorkerJITConfig(tc.pool, createScaleWorkerRequest{
				RunnerName: "runnerhub-pool-org.1", GitHubRunnerID: 17913, Warm: true, JITConfig: encodeTestJITPayload(t, tc.payload),
			})
			if (err == nil) != tc.wantOK {
				t.Fatalf("err=%v wantOK=%t", err, tc.wantOK)
			}
		})
	}
}

func TestHostUserTagsRejectsWhitespaceIsolationAndReservedVariants(t *testing.T) {
	for _, key := range []string{" isolation.microvm", "isolation.microvm ", "ISOLATION.container-dind", " Workload.Untrusted-Only", "workload.untrusted-only "} {
		if _, status, err := hostUserTags(auth.RoleAdmin, core.Host{}, map[string]string{key: "true"}); err == nil || status != 400 {
			t.Fatalf("key %q: status=%d err=%v", key, status, err)
		}
	}
}

func TestDeleteUntrustedDedicatedTagRemovesVariants(t *testing.T) {
	tags := map[string]string{core.UntrustedDedicatedTag: "true", " Workload.Untrusted-Only ": "true", "WORKLOAD.UNTRUSTED-ONLY": "true", "gpu": "true", "isolation.microvm": "true"}
	core.DeleteUntrustedDedicatedTag(tags)
	if len(tags) != 2 || tags["gpu"] != "true" || tags["isolation.microvm"] != "true" {
		t.Fatalf("tags=%v", tags)
	}
}

func TestHostTagWriteDropsSystemTagDedicationVariants(t *testing.T) {
	svc, st := dedicationService(t)
	h, _ := st.GetHost(t.Context(), "h")
	h.SystemTags = map[string]string{" Workload.Untrusted-Only ": "true", "isolation.microvm": "true"}
	h.Tags = h.SystemTags
	if err := st.UpsertHost(t.Context(), h); err != nil {
		t.Fatal(err)
	}
	if rr := hostPatch(svc, "h", "admin-secret", `{"tags":{"gpu":"true"}}`); rr.Code != 200 {
		t.Fatalf("patch: %d %s", rr.Code, rr.Body)
	}
	got, _ := st.GetHost(t.Context(), "h")
	for _, tags := range []map[string]string{got.SystemTags, got.Tags} {
		for k := range tags {
			if core.ReservedControlPlaneTag(k) {
				t.Fatalf("variant survived: %v", tags)
			}
		}
	}
	if core.UntrustedDedicatedHost(got) || got.SystemTags["isolation.microvm"] != "true" {
		t.Fatalf("unexpected host: %+v", got)
	}
}
