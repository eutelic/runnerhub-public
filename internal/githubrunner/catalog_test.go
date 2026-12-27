package githubrunner

import (
	"context"
	"fmt"
	"github.com/eutelic/runnerhub/internal/core"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestCatalogPaginatesInstallationRepositories(t *testing.T) {
	pages := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pages++
		if r.URL.Query().Get("page") == "1" {
			fmt.Fprint(w, `{"total_count":101,"repositories":[`)
			for i := 0; i < 100; i++ {
				if i > 0 {
					fmt.Fprint(w, ",")
				}
				fmt.Fprintf(w, `{"id":%d,"full_name":"o/r%d","private":true,"visibility":"private","default_branch":"main"}`, i+1, i+1)
			}
			fmt.Fprint(w, `]}`)
			return
		}
		fmt.Fprint(w, `{"total_count":101,"repositories":[{"id":101,"full_name":"o/r101","private":true,"visibility":"private","default_branch":"main"}]}`)
	}))
	defer s.Close()
	c, err := NewHTTPCatalog(s.Client(), staticTokenSource("token"), s.URL)
	if err != nil {
		t.Fatal(err)
	}
	repos, err := c.ListRepositories(context.Background(), core.GitHubScope{Kind: core.ScopeRepository, Owner: "o", Repository: "r"})
	if err != nil {
		t.Fatal(err)
	}
	if len(repos) != 101 || pages != 2 {
		t.Fatalf("repos=%d pages=%d", len(repos), pages)
	}
}

func TestRepositoryListsKeepWhatGitHubSaidBeforeAnError(t *testing.T) {
	const (
		private  = `{"id":1,"full_name":"acme/app","private":true,"visibility":"private"}`
		public   = `{"id":2,"full_name":"acme/open","private":false,"visibility":"public"}`
		internal = `{"id":3,"full_name":"acme/shared","private":true,"visibility":"internal"}`
	)
	for name, tc := range map[string]struct {
		total int
		repos []string
		want  int
	}{
		"internal repository first": {3, []string{internal, private, public}, 2},
		"second page fails":         {101, slices.Repeat([]string{public}, 100), 100},
	} {
		t.Run(name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("page") != "1" {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				_, _ = fmt.Fprintf(w, `{"total_count":%d,"repositories":[%s]}`, tc.total, strings.Join(tc.repos, ","))
			}))
			defer s.Close()
			c, err := NewHTTPCatalog(s.Client(), staticTokenSource("token"), s.URL)
			if err != nil {
				t.Fatal(err)
			}
			installed, err := c.ListRepositories(t.Context(), core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"})
			if err == nil || len(installed) != tc.want {
				t.Fatalf("%d repositories, %v", len(installed), err)
			}
			group, err := c.ListRunnerGroupRepositories(t.Context(), "acme", 9)
			if err == nil || len(group) != tc.want {
				t.Fatalf("%d repositories, %v", len(group), err)
			}
		})
	}
}
