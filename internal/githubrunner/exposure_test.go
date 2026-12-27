package githubrunner

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestForkWorkflowSettingFromGitHub(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   ForkWorkflows
	}{
		{"allowed", 200, `{"run_workflows_from_fork_pull_requests":true}`, ForkWorkflowsAllowed},
		{"blocked", 200, `{"run_workflows_from_fork_pull_requests":false}`, ForkWorkflowsBlocked},
		{"incomplete", 200, `{}`, ForkWorkflowsNotChecked},
		{"no permission", 403, `{"message":"Resource not accessible by integration"}`, ForkWorkflowsNotChecked},
		{"not found", 404, `{}`, ForkWorkflowsNotChecked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/repos/acme/app/actions/permissions/fork-pr-workflows-private-repos" {
					t.Errorf("%s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer s.Close()
			c, err := NewHTTPCatalog(s.Client(), staticTokenSource("token"), s.URL)
			if err != nil {
				t.Fatal(err)
			}
			if got := CheckForkWorkflows(t.Context(), c, "acme", "app"); got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}
