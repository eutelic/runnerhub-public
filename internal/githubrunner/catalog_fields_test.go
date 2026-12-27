package githubrunner

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRunnerGroupSnakeCaseSecurityFields(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":7,"name":"secure","visibility":"selected","default":false,"inherited":false,"allows_public_repositories":true,"restricted_to_workflows":true,"selected_workflows":["acme/app/.github/workflows/build.yml@main"]}`)
	}))
	defer s.Close()
	c, err := NewHTTPCatalog(s.Client(), staticTokenSource("token"), s.URL)
	if err != nil {
		t.Fatal(err)
	}
	g, err := c.GetRunnerGroup(context.Background(), "acme", 7)
	if err != nil {
		t.Fatal(err)
	}
	if !g.AllowsPublicRepositories || !g.RestrictedToWorkflows || len(g.SelectedWorkflows) != 1 {
		t.Fatalf("security fields not decoded: %+v", g)
	}
}

// Without the workflow limit, a restricted group would look unrestricted.
func TestRunnerGroupRejectsIncompleteWorkflowLimit(t *testing.T) {
	for limit, ok := range map[string]bool{
		``:                                false,
		`,"restricted_to_workflows":null`: false,
		`,"restricted_to_workflows":true`: false,
		`,"restricted_to_workflows":true,"selected_workflows":null`: false,
		`,"restricted_to_workflows":true,"selected_workflows":[]`:   true,
		`,"restricted_to_workflows":false`:                          true,
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, `{"id":7,"name":"ci","visibility":"selected","default":false,"inherited":false,"allows_public_repositories":false`+limit+`}`)
		}))
		c, err := NewHTTPCatalog(s.Client(), staticTokenSource("token"), s.URL)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.GetRunnerGroup(t.Context(), "acme", 7); (err == nil) != ok {
			t.Errorf("%q: err=%v", limit, err)
		}
		s.Close()
	}
}
