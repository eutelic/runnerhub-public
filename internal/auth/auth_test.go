package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestNoKeysOnlyAllowsLoopbackAdmin(t *testing.T) {
	m := New(Config{})
	local := &http.Request{RemoteAddr: "127.0.0.1:1234"}
	p, err := m.Authenticate(local)
	if err != nil || p.Role != RoleAdmin {
		t.Fatalf("local auth=%+v err=%v", p, err)
	}
	remote := &http.Request{RemoteAddr: "10.0.0.5:1234"}
	if _, err := m.Authenticate(remote); err == nil {
		t.Fatal("unauthenticated remote API access was allowed")
	}
}

func TestOIDCHeadersRequireUnixSocketOrMTLS(t *testing.T) {
	caPool, clientCert, wrongPool := testClientCert(t)
	m := New(Config{TrustOIDCHeaders: true, OIDCProxyClientCAs: caPool})

	for _, remote := range []string{"10.0.0.5:1234", "127.0.0.1:1234", "[::1]:1234"} {
		r := &http.Request{RemoteAddr: remote, Header: make(http.Header)}
		r.Header.Set("X-RunnerHub-User", "attacker")
		r.Header.Set("X-RunnerHub-Role", "admin")
		if _, err := m.Authenticate(r); err == nil {
			t.Fatalf("trusted headers from %s were accepted without Unix socket or mTLS", remote)
		}
	}

	unixReq := (&http.Request{RemoteAddr: "@", Header: make(http.Header)}).WithContext(WithTrustedOIDCProxy(context.Background()))
	unixReq.Header.Set("X-RunnerHub-User", "alice")
	unixReq.Header.Set("X-RunnerHub-Role", "admin")
	p, err := m.Authenticate(unixReq)
	if err != nil || p.Name != "alice" || p.Role != RoleAdmin {
		t.Fatalf("unix socket proxy auth=%+v err=%v", p, err)
	}

	mtlsReq := &http.Request{
		RemoteAddr: "10.0.0.5:1234",
		Header:     make(http.Header),
		TLS:        &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{clientCert}}},
	}
	mtlsReq.Header.Set("X-RunnerHub-User", "bob")
	mtlsReq.Header.Set("X-RunnerHub-Role", "operator")
	p, err = m.Authenticate(mtlsReq)
	if err != nil || p.Name != "bob" || p.Role != RoleOperator {
		t.Fatalf("mTLS proxy auth=%+v err=%v", p, err)
	}

	wrongCA := New(Config{TrustOIDCHeaders: true, OIDCProxyClientCAs: wrongPool})
	if _, err := wrongCA.Authenticate(mtlsReq); err == nil {
		t.Fatal("mTLS cert from untrusted CA was accepted")
	}
}

func testClientCert(t *testing.T) (*x509.CertPool, *x509.Certificate, *x509.CertPool) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-oidc-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	caPool := x509.NewCertPool()
	caPool.AddCert(caCert)

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "oidc-proxy"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafCert, err := x509.ParseCertificate(leafDER)
	if err != nil {
		t.Fatal(err)
	}

	otherKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	otherDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &otherKey.PublicKey, otherKey)
	if err != nil {
		t.Fatal(err)
	}
	otherCert, err := x509.ParseCertificate(otherDER)
	if err != nil {
		t.Fatal(err)
	}
	wrongPool := x509.NewCertPool()
	wrongPool.AddCert(otherCert)
	return caPool, leafCert, wrongPool
}

func TestParseKeysDropsInvalidRolesAndAcceptsScaler(t *testing.T) {
	got := ParseKeys("good:operator:ops,scale:scaler:listener,bad:not-a-role:nope")
	if len(got) != 2 || got["good"].Role != RoleOperator || got["scale"].Role != RoleScaler {
		t.Fatalf("unexpected keys: %#v", got)
	}
}

func TestScalerRoleIsRestrictedToScaleSetEndpoints(t *testing.T) {
	m := New(Config{APIKeys: ParseKeys("scale-secret:scaler:listener")})
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	h := m.Middleware(next)

	allowed := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/pools"},
		{http.MethodGet, "/api/v1/workers"},
		{http.MethodGet, "/api/v1/scalesets/configs"},
		{http.MethodGet, "/api/v1/pools/pool-docker/health"},
		{http.MethodPost, "/api/v1/scalesets/status"},
		{http.MethodPost, "/api/v1/pools/pool-docker/scale-workers"},
		{http.MethodPost, "/api/v1/pools/pool-docker/scale-admission"},
		{http.MethodPost, "/api/v1/scale-events"},
	}
	for _, tc := range allowed {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		r.Header.Set("Authorization", "Bearer scale-secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusNoContent {
			t.Fatalf("allowed %s %s returned %d", tc.method, tc.path, w.Code)
		}
	}

	denied := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/audit"},
		{http.MethodGet, "/api/v1/hosts"},
		{http.MethodGet, "/api/v1/pools/pool-docker/recommendation"},
		{http.MethodGet, "/api/v1/pools/recommendations"},
		{http.MethodPost, "/api/v1/pools"},
		{http.MethodPost, "/api/v1/hosts/drain"},
		{http.MethodDelete, "/api/v1/cache/example"},
		{http.MethodPost, "/api/v1/pools/pool-docker/workers"},
	}
	for _, tc := range denied {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		r.Header.Set("Authorization", "Bearer scale-secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Fatalf("denied %s %s returned %d", tc.method, tc.path, w.Code)
		}
	}
}

func TestPoolRecommendationsBatchMatchesPerPoolAuth(t *testing.T) {
	m := New(Config{
		APIKeys: ParseKeys("viewer-key:viewer:v,operator-key:operator:o,admin-key:admin:a,scale-key:scaler:s"),
	})
	h := m.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, tc := range []struct {
		token string
		want  int
	}{
		{"", http.StatusUnauthorized},
		{"scale-key", http.StatusForbidden},
		{"viewer-key", http.StatusNoContent},
		{"operator-key", http.StatusNoContent},
		{"admin-key", http.StatusNoContent},
	} {
		for _, path := range []string{"/api/v1/pools/pool-1/recommendation", "/api/v1/pools/recommendations"} {
			r := httptest.NewRequest(http.MethodGet, path, nil)
			r.RemoteAddr = "10.0.0.5:1234"
			if tc.token != "" {
				r.Header.Set("Authorization", "Bearer "+tc.token)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("token=%q path=%s got %d, want %d", tc.token, path, w.Code, tc.want)
			}
		}
	}
}

func TestBrowserSessionAuthenticatesRemoteAPI(t *testing.T) {
	m := New(Config{SessionAuthenticator: func(r *http.Request) (Principal, bool) {
		if r.Header.Get("X-Test-Session") != "ok" {
			return Principal{}, false
		}
		return Principal{Name: "github:octouser", Role: RoleAdmin}, true
	}})
	r := httptest.NewRequest(http.MethodGet, "http://runnerhub/api/v1/hosts", nil)
	r.RemoteAddr = "10.0.0.5:1234"
	r.Header.Set("X-Test-Session", "ok")
	p, err := m.Authenticate(r)
	if err != nil || p.Name != "github:octouser" || p.Role != RoleAdmin {
		t.Fatalf("browser auth=%+v err=%v", p, err)
	}
}

func TestRoleHierarchyTreatsScalerAsNonHierarchical(t *testing.T) {
	roles := []Role{RoleNone, RoleViewer, RoleOperator, RoleAdmin, RoleScaler, Role(99)}
	for _, r := range roles {
		if r.IsAdmin() != (r == RoleAdmin) {
			t.Fatalf("role %d IsAdmin()=%v, want %v", r, r.IsAdmin(), r == RoleAdmin)
		}
		if r.AtLeast(RoleAdmin) != (r == RoleAdmin) {
			t.Fatalf("role %d AtLeast(RoleAdmin)=%v", r, r.AtLeast(RoleAdmin))
		}
		if r.AtLeast(RoleScaler) != (r == RoleScaler) {
			t.Fatalf("role %d AtLeast(RoleScaler)=%v", r, r.AtLeast(RoleScaler))
		}
		if r.AtLeast(RoleNone) {
			t.Fatalf("role %d unexpectedly satisfied AtLeast(RoleNone)", r)
		}
	}
	for _, target := range []Role{RoleViewer, RoleOperator, RoleAdmin} {
		if RoleScaler.AtLeast(target) {
			t.Fatalf("RoleScaler unexpectedly satisfied AtLeast(%d)", target)
		}
	}
	if !RoleAdmin.AtLeast(RoleViewer) || !RoleAdmin.AtLeast(RoleOperator) || !RoleOperator.AtLeast(RoleViewer) {
		t.Fatal("hierarchical roles failed expected ordering")
	}
	if RoleViewer.AtLeast(RoleOperator) || RoleOperator.AtLeast(RoleAdmin) {
		t.Fatal("lower role passed higher role check")
	}
	if (Principal{Name: "mcp:op", Role: RoleAdmin, MCP: true}).IsAdmin() {
		t.Fatal("MCP principal unexpectedly passed Principal.IsAdmin()")
	}
	if (Principal{Name: "scaler", Role: RoleScaler}).IsAdmin() {
		t.Fatal("scaler principal unexpectedly passed Principal.IsAdmin()")
	}
}

func TestMiddlewareRejectsInvalidOrUnknownRoleInAPIKeys(t *testing.T) {
	m := New(Config{
		APIKeys: map[string]Principal{
			"invalid-role": {Name: "bad", Role: Role(99)},
			"none-role":    {Name: "none", Role: RoleNone},
		},
	})
	for _, tok := range []string{"invalid-role", "none-role"} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/pools", nil)
		req.RemoteAddr = "10.0.0.5:1234"
		req.Header.Set("Authorization", "Bearer "+tok)
		if _, err := m.Authenticate(req); err == nil {
			t.Fatalf("token %q with invalid role authenticated", tok)
		}
	}
}
