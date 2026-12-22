package deployer

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const registryTestImage = "ghcr.io/eutelic/sample-ingest:latest"
const registryTestDigest = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"

func TestGHCRDigestResolverAuthenticatesOnlySameRegistry(t *testing.T) {
	var authRequests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			authRequests++
			if r.URL.Query().Get("scope") != "repository:eutelic/sample-ingest:pull" ||
				r.URL.Query().Get("service") != "ghcr.io" {
				t.Errorf("unexpected GHCR token request: %s", r.URL.String())
			}
			fmt.Fprint(w, `{"token":"test-pull-token"}`)
			return
		}
		if r.URL.Path != "/v2/eutelic/sample-ingest/manifests/latest" ||
			r.Method != http.MethodHead || !strings.Contains(r.Header.Get("Accept"), "application/vnd.oci.image.index.v1+json") {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			http.Error(w, "unexpected", http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer test-pull-token" {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="ghcr.io",scope="repository:eutelic/sample-ingest:pull"`, "http://"+r.Host))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Docker-Content-Digest", registryTestDigest)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	resolver := GHCRDigestResolver{BaseURL: server.URL, Client: server.Client()}
	got, err := resolver.Digest(context.Background(), registryTestImage)
	if err != nil || got != registryTestDigest || authRequests != 1 {
		t.Fatalf("got=%q tokenRequests=%d err=%v", got, authRequests, err)
	}
}

func TestGHCRDigestResolverRejectsUntrustedChallenge(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="https://attacker.invalid/token",service="ghcr.io",scope="repository:eutelic/sample-ingest:pull"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	resolver := GHCRDigestResolver{BaseURL: server.URL, Client: server.Client()}
	if _, err := resolver.Digest(context.Background(), registryTestImage); err == nil {
		t.Fatal("accepted credential-fetch redirect to another registry")
	}
}

func TestGHCRDigestResolverRequiresValidManifestDigest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Docker-Content-Digest", "sha256:deadbeef")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	resolver := GHCRDigestResolver{BaseURL: server.URL, Client: server.Client()}
	if _, err := resolver.Digest(context.Background(), registryTestImage); err == nil {
		t.Fatal("accepted truncated OCI image digest")
	}
	for _, image := range []string{
		"https://attacker.invalid/latest",
		"ghcr.io/eutelic/sample-ingest:evil",
		"ghcr.io/eutelic/../sample-ingest:latest",
		"ghcr.io/eutelic/sample-ingest:sha-deadbeef",
	} {
		if _, err := resolver.Digest(context.Background(), image); err == nil {
			t.Fatalf("unsafe GHCR reference accepted: %s", image)
		}
	}
}

func TestGHCRDigestResolverSendsConfiguredPullCredentialToTokenService(t *testing.T) {
	digest := "sha256:" + strings.Repeat("c", 64)
	for _, tc := range []struct {
		name, user, token string
		wantErr           string
	}{
		{"credential", "runnerhub-bot", "read-packages-token", ""},
		{"anonymous private", "", "", "make the package public or configure RUNNERHUB_GHCR_USERNAME"},
		{"bad credential", "runnerhub-bot", "wrong", "rejected the configured pull credential"},
		{"missing token", "runnerhub-bot", "", "must be set together"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/token" {
					user, pass, ok := r.BasicAuth()
					if !ok || user != "runnerhub-bot" || pass != "read-packages-token" {
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					fmt.Fprint(w, `{"token":"private-pull-token"}`)
					return
				}
				if r.Header.Get("Authorization") != "Bearer private-pull-token" {
					w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="ghcr.io",scope="repository:eutelic/runnerhub-control:pull"`, "http://"+r.Host))
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.Header().Set("Docker-Content-Digest", digest)
			}))
			defer server.Close()
			r := GHCRDigestResolver{Client: server.Client(), BaseURL: server.URL, Username: tc.user, Token: tc.token}
			got, err := r.Digest(context.Background(), "ghcr.io/eutelic/runnerhub-control:latest")
			if tc.wantErr == "" {
				if err != nil || got != digest {
					t.Fatalf("got=%q err=%v", got, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestGHCRDigestResolverDoesNotFollowTokenRedirects(t *testing.T) {
	redirectFollowed := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			http.Redirect(w, r, "/redirected-token", http.StatusFound)
		case "/redirected-token":
			redirectFollowed = true
			fmt.Fprint(w, `{"token":"leaked-token"}`)
		default:
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="ghcr.io",scope="repository:eutelic/runnerhub-control:pull"`, "http://"+r.Host))
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer server.Close()

	r := GHCRDigestResolver{
		Client:   server.Client(),
		BaseURL:  server.URL,
		Username: "runnerhub-bot",
		Token:    "read-packages-token",
	}
	if _, err := r.Digest(context.Background(), "ghcr.io/eutelic/runnerhub-control:latest"); err == nil {
		t.Fatal("expected error when token exchange redirects")
	}
	if redirectFollowed {
		t.Fatal("authenticated token exchange followed HTTP redirect")
	}
}
