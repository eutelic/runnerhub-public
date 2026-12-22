package githubrunner

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestLatestPublicationRunUsesConfiguredWorkflowAndBranch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/eutelic/sample-ingest/actions/workflows/publish-images.yml/runs" ||
			r.URL.Query().Get("branch") != "main" || r.URL.Query().Get("per_page") != "1" {
			t.Errorf("unexpected publication request: %s", r.URL.String())
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"workflow_runs":[{"id":123,"run_attempt":1,"name":"publish","path":".github/workflows/publish-images.yml@main","event":"workflow_dispatch","status":"completed","conclusion":"success","head_branch":"main","head_sha":"0123456789abcdef0123456789abcdef01234567"}]}`)
	}))
	defer server.Close()
	backend, err := NewHTTPBackendWithBaseURL(server.Client(), staticTokenSource("token"), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: "eutelic", Repository: "sample-ingest"}
	run, ok, err := backend.LatestPublicationRun(context.Background(), scope, "publish-images.yml", "main")
	if err != nil || !ok || run.ID != 123 || run.Status != "completed" || run.Conclusion != "success" {
		t.Fatalf("publication=%+v found=%t err=%v", run, ok, err)
	}
	if _, _, err := backend.LatestPublicationRun(context.Background(), scope, "../ci.yml", "main"); err == nil {
		t.Fatal("accepted path traversal")
	}
	if _, _, err := backend.LatestPublicationRun(context.Background(), scope, "publish-images.yml", "feature"); err == nil {
		t.Fatal("accepted unsupported branch")
	}
}

func TestListPublicationWorkflowsKeepsActiveTopLevelFiles(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/eutelic/sample-app/actions/workflows" {
			t.Errorf("unexpected request: %s", r.URL.String())
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"workflows":[
			{"path":".github/workflows/ci.yml","state":"active"},
			{"path":".github/workflows/publish-image.yml","state":"active"},
			{"path":".github/workflows/old-publish-images.yml","state":"disabled_manually"},
			{"path":"dynamic/pages/pages-build-deployment","state":"active"}]}`)
	}))
	defer server.Close()
	backend, err := NewHTTPBackendWithBaseURL(server.Client(), staticTokenSource("token"), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: "eutelic", Repository: "sample-app"}
	names, err := backend.ListPublicationWorkflows(context.Background(), scope)
	if err != nil || len(names) != 2 || names[0] != "ci.yml" || names[1] != "publish-image.yml" {
		t.Fatalf("names=%v err=%v", names, err)
	}
}

func TestImagePublishingWorkflowsAcceptsSingularAndPlural(t *testing.T) {
	got := ImagePublishingWorkflows([]string{"ci.yml", "publish-image.yml", "publish-images.yml",
		"publish_container_image.yaml", "android-release.yml", "image-publish.yml"})
	want := []string{"publish-image.yml", "publish-images.yml", "publish_container_image.yaml", "image-publish.yml"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestListPublicationWorkflowsReadsEveryPage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			fmt.Fprint(w, `{"total_count":101,"workflows":[{"path":".github/workflows/publish-image.yml","state":"active"}]}`)
			return
		}
		var entries []string
		for i := 0; i < 100; i++ {
			entries = append(entries, fmt.Sprintf(`{"path":".github/workflows/w%d.yml","state":"active"}`, i))
		}
		fmt.Fprint(w, `{"total_count":101,"workflows":[`+strings.Join(entries, ",")+`]}`)
	}))
	defer server.Close()
	backend, err := NewHTTPBackendWithBaseURL(server.Client(), staticTokenSource("token"), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: "eutelic", Repository: "many"}
	names, err := backend.ListPublicationWorkflows(context.Background(), scope)
	if err != nil || len(names) != 101 || names[100] != "publish-image.yml" {
		t.Fatalf("len=%d err=%v", len(names), err)
	}
}

func TestSwapImagePlural(t *testing.T) {
	for in, want := range map[string]string{
		"publish-images.yml": "publish-image.yml", "publish-image.yml": "publish-images.yml",
		"Publish-Image.yaml": "Publish-Images.yaml", "Publish-IMAGE.yml": "Publish-IMAGES.yml",
		"PUBLISH_IMAGES.yml": "PUBLISH_IMAGE.yml", "image.yml": "images.yml",
		"publish-image-images.yml": "publish-image-image.yml", "images-image.yml": "images-images.yml",
	} {
		if got, ok := SwapImagePlural(in); !ok || got != want {
			t.Fatalf("%s: got %q", in, got)
		}
	}
	for _, name := range []string{"release.yml", "publish-imagesets.yml", "publish-imageset.yml", "publishimage.yml"} {
		if got, ok := SwapImagePlural(name); ok {
			t.Fatalf("%s: swapped a name without a standalone image token: %q", name, got)
		}
	}
}

func TestListPublicationWorkflowsCapsAtTenPages(t *testing.T) {
	for _, tc := range []struct {
		total   int
		wantErr bool
	}{{total: 1000}, {total: 1001, wantErr: true}} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var entries []string
			for i := 0; i < 100; i++ {
				entries = append(entries, fmt.Sprintf(`{"path":".github/workflows/p%s-%d.yml","state":"active"}`, r.URL.Query().Get("page"), i))
			}
			fmt.Fprintf(w, `{"total_count":%d,"workflows":[%s]}`, tc.total, strings.Join(entries, ","))
		}))
		backend, err := NewHTTPBackendWithBaseURL(server.Client(), staticTokenSource("token"), server.URL)
		if err != nil {
			t.Fatal(err)
		}
		scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: "eutelic", Repository: "huge"}
		names, err := backend.ListPublicationWorkflows(context.Background(), scope)
		server.Close()
		if tc.wantErr != (err != nil) || (!tc.wantErr && len(names) != 1000) {
			t.Fatalf("total=%d len=%d err=%v", tc.total, len(names), err)
		}
	}
}
