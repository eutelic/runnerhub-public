package githubrunner

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCatalogClassifiesRateLimitedResponses(t *testing.T) {
	for _, tt := range []struct {
		name      string
		status    int
		header    map[string]string
		body      string
		throttled bool
	}{
		{"primary limit header", 403, map[string]string{"X-RateLimit-Remaining": "0"}, `{"message":"API rate limit exceeded"}`, true},
		{"retry after", 403, map[string]string{"Retry-After": "60"}, `{}`, true},
		{"secondary limit message only", 403, map[string]string{"X-RateLimit-Remaining": "4000"},
			`{"message":"You have exceeded a secondary rate limit. Please wait a few minutes before you try again."}`, true},
		{"too many requests", 429, nil, ``, true},
		{"missing permission", 403, map[string]string{"X-RateLimit-Remaining": "4000"},
			`{"message":"Resource not accessible by integration"}`, false},
		{"not found", 404, nil, `{"message":"Not Found"}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				for k, v := range tt.header {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer s.Close()
			c, err := NewHTTPCatalog(s.Client(), staticTokenSource("token"), s.URL)
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.ListRunnerGroups(context.Background(), "acme")
			var status *CatalogStatusError
			if !errors.As(err, &status) || status.Status != tt.status || status.RateLimited != tt.throttled {
				t.Fatalf("err = %#v", err)
			}
			if strings.Contains(err.Error(), "token") || strings.Contains(err.Error(), "secondary") {
				t.Fatalf("error carries response or credential text: %q", err.Error())
			}
		})
	}
}
