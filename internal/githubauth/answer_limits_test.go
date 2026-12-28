package githubauth

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestCallbackRefusesALongCodeFirst(t *testing.T) {
	m, _ := newOwnershipManager(t, Config{})
	state, binding := beginLogin(t, m)
	callback := func(code string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, testOrigin+"/auth/github/callback?code="+url.QueryEscape(code)+"&state="+url.QueryEscape(state), nil)
		req.AddCookie(binding)
		rec := httptest.NewRecorder()
		m.Callback(rec, req)
		return rec
	}
	if rec := callback(strings.Repeat("a", maxLoginCodeBytes+1)); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "does not recognize") || len(rec.Result().Cookies()) != 0 {
		t.Fatalf("long code: %d %s", rec.Code, rec.Body)
	}
	// The sign-in itself is untouched, so the real code still works.
	if rec := callback(strings.Repeat("a", maxLoginCodeBytes)); rec.Code == http.StatusBadRequest {
		t.Fatalf("code at the limit: %d %s", rec.Code, rec.Body)
	}
}

func TestLongGitHubAnswersAreRefused(t *testing.T) {
	var body io.Reader
	m := &Manager{http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Request: r, Body: io.NopCloser(body)}, nil
	})}}
	m.apiURL, _ = url.Parse("https://api.github.com")
	exchange := func(padding int) error {
		body = strings.NewReader(`{"access_token":"fixture","pad":"` + strings.Repeat("x", padding) + `"}`)
		req := httptest.NewRequest(http.MethodPost, "https://github.com/login/oauth/access_token", nil)
		req.RequestURI = ""
		_, err := m.doOAuthTokenRequest(req, "exchange")
		return err
	}
	if err := exchange(1000); err != nil {
		t.Fatal(err)
	}
	if err := exchange(maxTokenAnswerBytes); err == nil || !strings.Contains(err.Error(), "longer than") {
		t.Fatalf("long token answer: %v", err)
	}
	var out map[string]any
	body = io.MultiReader(strings.NewReader(`{"login":"`), io.LimitReader(xs{}, maxAPIAnswerBytes), strings.NewReader(`"}`))
	if err := m.apiGETCtx(t.Context(), "token", "/user", &out); err == nil || !strings.Contains(err.Error(), "longer than") {
		t.Fatalf("long API answer: %v", err)
	}
}

type xs struct{}

func (xs) Read(p []byte) (int, error) {
	for n := range p {
		p[n] = 'x'
	}
	return len(p), nil
}
