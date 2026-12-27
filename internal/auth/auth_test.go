package auth

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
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

func TestLoopbackAdminRefusesBrowserAndProxyRequests(t *testing.T) {
	m := New(Config{})
	for name, tc := range map[string]struct {
		host   string
		header map[string]string
		want   bool
	}{
		"command line":                     {host: "127.0.0.1:8080", want: true},
		"localhost":                        {host: "localhost:8080", want: true},
		"IPv6":                             {host: "[::1]:8080", want: true},
		"dashboard":                        {host: "localhost:8080", header: map[string]string{"Origin": "http://localhost:8080", "Sec-Fetch-Site": "same-origin"}, want: true},
		"typed address":                    {host: "localhost:8080", header: map[string]string{"Sec-Fetch-Site": "none"}, want: true},
		"another site":                     {host: "127.0.0.1:8080", header: map[string]string{"Origin": "https://evil.example"}},
		"another site, no Origin":          {host: "127.0.0.1:8080", header: map[string]string{"Sec-Fetch-Site": "cross-site"}},
		"another local port":               {host: "localhost:8080", header: map[string]string{"Origin": "http://localhost:3000", "Sec-Fetch-Site": "same-site"}},
		"sandboxed page":                   {host: "localhost:8080", header: map[string]string{"Origin": "null"}},
		"name made to resolve to loopback": {host: "evil.example:8080", header: map[string]string{"Origin": "http://evil.example:8080", "Sec-Fetch-Site": "same-origin"}},
		"reverse proxy":                    {host: "runnerhub.example"},
		"proxy that rewrites Host":         {host: "127.0.0.1:8080", header: map[string]string{"X-Forwarded-For": "192.0.2.1"}},
		"forged Host through a proxy":      {host: "localhost", header: map[string]string{"x-forwarded-proto": "https"}},
		"proxy with Forwarded":             {host: "localhost", header: map[string]string{"Forwarded": "for=192.0.2.1"}},
		// Documented: nothing shows that these came through a proxy.
		"proxy that adds no header": {host: "127.0.0.1:8080", want: true},
	} {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/hosts/drain", nil)
		r.RemoteAddr, r.Host = "127.0.0.1:1234", tc.host
		for k, v := range tc.header {
			r.Header.Set(k, v)
		}
		if _, err := m.Authenticate(r); (err == nil) != tc.want {
			t.Errorf("%s: err = %v, want admitted %v", name, err, tc.want)
		}
	}
}

// A browser adds a session cookie or a proxy sign-in by itself, so a change it
// was made to send by another website must be refused.
func TestMiddlewareRefusesCrossSiteChanges(t *testing.T) {
	const (
		direct    = "https://runnerhub.example"
		rewritten = "127.0.0.1:8080"
	)
	browser := func(origin, site string) map[string]string {
		h := map[string]string{"X-RunnerHub-User": "alice", "X-RunnerHub-Role": "admin", "Cookie": "session=1"}
		if origin != "" {
			h["Origin"] = origin
		}
		if site != "" {
			h["Sec-Fetch-Site"] = site
		}
		return h
	}
	key := func(key string) map[string]string {
		h := browser("https://evil.example", "cross-site")
		h["Authorization"] = "bearer " + key
		return h
	}
	for name, tc := range map[string]struct {
		method, path, host string // POST /api/v1/maintenance/pause at runnerhub.example by default
		publicURL          string
		header             map[string]string
		want               int // 204 by default
	}{
		"another website":                    {header: browser("https://evil.example", "cross-site"), want: 403},
		"another website, public URL set":    {publicURL: direct, header: browser("https://evil.example", "cross-site"), want: 403},
		"sibling subdomain":                  {publicURL: direct, header: browser("https://blog.example", "same-site"), want: 403},
		"no Origin":                          {header: browser("", "cross-site"), want: 403},
		"older browser":                      {header: browser("https://evil.example", ""), want: 403},
		"sandboxed page in an older browser": {header: browser("null", ""), want: 403},
		"proxy that sends an empty Host":     {host: "-", header: browser("null", ""), want: 403},
		"PUT":                                {method: "PUT", path: "/api/v1/cache", header: browser("https://evil.example", "cross-site"), want: 403},
		"PATCH":                              {method: "PATCH", path: "/api/v1/hosts/h", header: browser("https://evil.example", "cross-site"), want: 403},
		"DELETE":                             {method: "DELETE", path: "/api/v1/access-grants/g", header: browser("https://evil.example", "cross-site"), want: 403},
		"basic credentials are ambient too": {header: func() map[string]string {
			h := browser("https://evil.example", "cross-site")
			h["Authorization"] = "Basic YTpi"
			return h
		}(), want: 403},

		"command line": {header: browser("", "")},
		"dashboard":    {header: browser(direct, "same-origin")},
		"read":         {method: "GET", path: "/api/v1/hosts", header: browser("https://evil.example", "cross-site")},
		// A proxy that rewrites Host.
		"rewritten Host, HTTPS":                          {host: rewritten, header: browser(direct, "same-origin")},
		"rewritten Host, HTTP, public URL set":           {host: rewritten, publicURL: "http://RunnerHub.example:80/", header: browser("http://runnerhub.example", "")},
		"rewritten Host, HTTPS with an older browser":    {host: rewritten, publicURL: "https://runnerhub.example:443", header: browser(direct, "")},
		"rewritten Host, HTTP, no public URL":            {host: rewritten, header: browser("http://runnerhub.example", ""), want: 403},
		"rewritten Host, HTTP, unusable public URL":      {host: rewritten, publicURL: "runnerhub.example:80", header: browser("http://runnerhub.example", ""), want: 403},
		"rewritten Host, HTTP, public URL is elsewhere":  {host: rewritten, publicURL: "http://other.example", header: browser("http://runnerhub.example", ""), want: 403},
		"rewritten Host, HTTP, public URL's other port":  {host: rewritten, publicURL: "http://runnerhub.example:8787", header: browser("http://runnerhub.example:3000", ""), want: 403},
		"rewritten Host, HTTP, public URL with its port": {host: rewritten, publicURL: "http://runnerhub.example:8787", header: browser("http://runnerhub.example:8787", "")},

		// Bearer keys, and paths with their own credentials.
		"API key":              {header: key("admin")},
		"MCP device":           {path: "/api/v1/mcp/worker-approvals", header: key("mcp")},
		"scaler":               {path: "/api/v1/scale-events", header: key("scaler")},
		"unknown key":          {header: key("wrong"), want: 401},
		"MCP pairing":          {path: "/api/v1/mcp/pair/request", header: browser("https://evil.example", "cross-site")},
		"agent enrollment":     {path: "/api/v1/agent/enroll", header: browser("https://evil.example", "cross-site")},
		"GitHub sign-in":       {method: "GET", path: "/auth/github/callback", header: browser("", "cross-site")},
		"owner confirmation":   {path: "/auth/github/confirm", header: browser(direct, "same-origin")},
		"GitHub App setup":     {path: "/setup/github-app", header: browser(direct, "same-origin")},
		"App setup's callback": {method: "GET", path: "/setup/github-app/callback", header: browser("", "cross-site")},
	} {
		t.Run(name, func(t *testing.T) {
			m := New(Config{
				APIKeys:          map[string]Principal{"admin": {Name: "a", Role: RoleAdmin}, "scaler": {Name: "s", Role: RoleScaler}},
				TrustOIDCHeaders: true, PublicURL: tc.publicURL,
				PairedAuthenticator: func(token string) (Principal, bool) {
					return Principal{Name: "mcp:x", ID: "x", Role: RoleOperator, MCP: true}, token == "mcp"
				},
			})
			method, path := tc.method, tc.path
			if method == "" {
				method = "POST"
			}
			if path == "" {
				path = "/api/v1/maintenance/pause"
			}
			r := httptest.NewRequest(method, path, nil)
			r.Host = "runnerhub.example"
			if tc.host != "" {
				r.Host = strings.TrimPrefix(tc.host, "-")
			}
			for k, v := range tc.header {
				r.Header.Set(k, v)
			}
			want := tc.want
			if want == 0 {
				want = http.StatusNoContent
			}
			rec := httptest.NewRecorder()
			m.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })).
				ServeHTTP(rec, r.WithContext(WithTrustedOIDCProxy(r.Context())))
			if rec.Code != want {
				t.Fatalf("%s %s = %d %s, want %d", method, path, rec.Code, rec.Body, want)
			}
			if want == 403 && (!strings.Contains(rec.Body.String(), "set RUNNERHUB_PUBLIC_URL") || !strings.Contains(rec.Body.String(), "Host header")) {
				t.Errorf("the refusal does not say what to configure: %s", rec.Body)
			}
		})
	}
}

func TestIdentifySaysHow(t *testing.T) {
	paired := func(token string) (Principal, bool) {
		return Principal{Name: "mcp:x", Role: RoleViewer, MCP: true}, token == "mcp"
	}
	session := func(r *http.Request) (Principal, bool) {
		return Principal{Name: "github:boss", Role: RoleAdmin}, r.Header.Get("Cookie") != ""
	}
	full := New(Config{APIKeys: map[string]Principal{"k": {Name: "ci", Role: RoleOperator}}, TrustOIDCHeaders: true,
		PairedAuthenticator: paired, SessionAuthenticator: session})
	for name, tc := range map[string]struct {
		m      *Manager
		header map[string]string
		via    Method
		who    string
	}{
		"API key":                {full, map[string]string{"Authorization": "Bearer k", "Cookie": "s", "X-RunnerHub-User": "alice"}, MethodKey, "ci"},
		"MCP device":             {full, map[string]string{"Authorization": "Bearer mcp"}, MethodDevice, "mcp:x"},
		"wrong key with session": {full, map[string]string{"Authorization": "Bearer no", "Cookie": "s"}, "", ""},
		"proxy before session":   {full, map[string]string{"Cookie": "s", "X-RunnerHub-User": "alice"}, MethodProxy, "alice"},
		"session":                {full, map[string]string{"Cookie": "s"}, MethodGitHub, "github:boss"},
		"nobody":                 {full, nil, "", ""},
		"keyless":                {New(Config{}), nil, MethodLocal, "local"},
	} {
		r := httptest.NewRequest("GET", "http://localhost/api/v1/hosts", nil)
		r.RemoteAddr = "127.0.0.1:1"
		for k, v := range tc.header {
			r.Header.Set(k, v)
		}
		p, via, err := tc.m.Identify(r.WithContext(WithTrustedOIDCProxy(r.Context())))
		if via != tc.via || p.Name != tc.who || (err == nil) != (tc.via != "") {
			t.Errorf("%s = %+v %q %v", name, p, via, err)
		}
	}
}

// Only the log says that no sign-in is configured: a visitor who learned it
// could try to pass for a local program.
func TestKeylessRefusalsAreExplainedInTheLogOnly(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	keyed := New(Config{APIKeys: map[string]Principal{"k": {Name: "k", Role: RoleAdmin}}})
	ask := func(m *Manager, method, remote, host string, header map[string]string) (int, string) {
		r := httptest.NewRequest(method, "/api/v1/maintenance/pause", nil)
		r.RemoteAddr, r.Host = remote, host
		for k, v := range header {
			r.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		m.Middleware(http.NotFoundHandler()).ServeHTTP(rec, r)
		return rec.Code, rec.Body.String()
	}
	const local = "127.0.0.1:1"
	for name, tc := range map[string]struct {
		method, remote, host string
		header               map[string]string
		code                 int
		logged               string
	}{
		"machine name":              {"GET", local, "my-laptop:8080", nil, 401, `addressed to "my-laptop"`},
		"hostile name":              {"GET", local, "a\nb" + strings.Repeat("x", 500), nil, 401, `"a\nbxxx`},
		"proxy with a header":       {"GET", local, "localhost", map[string]string{"X-Forwarded-For": "192.0.2.1"}, 401, "a reverse proxy forwarded it"},
		"another machine":           {"GET", "192.0.2.1:1", "localhost", nil, 401, "came from another machine"},
		"change, Host replaced":     {"POST", local, "127.0.0.1:8080", map[string]string{"Origin": "http://rh.example"}, 403, "a proxy replaced the host name"},
		"read from another website": {"GET", local, "localhost", map[string]string{"Sec-Fetch-Site": "cross-site"}, 401, "from another web address"},
	} {
		out.Reset()
		m := New(Config{})
		code, body := ask(m, tc.method, tc.remote, tc.host, tc.header)
		if code != tc.code || !strings.Contains(out.String(), tc.logged) || !strings.Contains(out.String(), "set RUNNERHUB_API_KEYS") || len(out.String()) > 700 {
			t.Errorf("%s = %d, log %q", name, code, out.String())
		}
		if _, other := ask(keyed, tc.method, tc.remote, tc.host, tc.header); other != body {
			t.Errorf("%s: the answer shows keyless mode: %q, with a key %q", name, body, other)
		}
		if !strings.Contains(body, "If you") {
			t.Errorf("%s: no advice in %q", name, body)
		}
		logged := out.Len()
		if ask(m, tc.method, tc.remote, tc.host, tc.header); out.Len() != logged {
			t.Errorf("%s: logged twice within a minute", name)
		}
	}
	// Constant requests of one kind must not hide another reason, and no
	// number of requests may log more than the fixed reasons.
	m := New(Config{})
	out.Reset()
	for i := range 50 {
		ask(m, "GET", "192.0.2.1:1", fmt.Sprintf("host%d", i), nil)
		ask(m, "GET", local, "localhost", map[string]string{"X-Forwarded-For": fmt.Sprint(i)})
	}
	ask(m, "GET", local, "my-laptop:8080", nil)
	for i := range 50 {
		ask(m, "GET", local, fmt.Sprintf("host%d", i), nil)
		ask(m, "POST", local, "localhost", map[string]string{"Origin": fmt.Sprintf("http://host%d", i)})
	}
	if lines := strings.Count(out.String(), "\n"); lines != int(refusals)-1 || !strings.Contains(out.String(), `"my-laptop"`) {
		t.Errorf("logged %d lines: %s", lines, out.String())
	}
	// The dashboard's own advice must not lead into a RunnerHub that cannot start.
	if !strings.Contains(crossSiteRefusal, "set RUNNERHUB_API_KEYS first") {
		t.Error("the cross-site refusal does not help in keyless mode")
	}
}

func TestUnusablePublicURLIsLogged(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	for raw, want := range map[string]string{
		"":                               "",
		"https://RH.example:443/path?q":  "https://rh.example",
		"https://rh.example:":            "https://rh.example",
		"http://rh.example:80":           "http://rh.example",
		"http://rh.example:443":          "http://rh.example:443",
		" http://nas_1:8787/ ":           "http://nas_1:8787",
		"http://192.0.2.1:8787":          "http://192.0.2.1:8787",
		"http://[2001:DB8:0:0:0:0:0:1]:": "http://[2001:db8::1]",
		"https://xn--bcher-kva.example":  "https://xn--bcher-kva.example",
		"https://b\u00fccher.example":    "-",
		"https://*.example":              "-",
		"https://a.example,b.example":    "-",
		"https://:443":                   "-",
		"rh.example:8787":                "-",
		"ftp://rh.example":               "-",
	} {
		out.Reset()
		m := New(Config{TrustOIDCHeaders: true, PublicURL: raw})
		if want == "" || want == "-" {
			if got := OriginOf(raw); got != "" || (out.Len() > 0) != (want == "-") {
				t.Errorf("%q = %q, log %q", raw, got, out.String())
			}
			continue
		}
		r := httptest.NewRequest("POST", "http://127.0.0.1:8080/", nil)
		r.Header.Set("Origin", want)
		if out.Len() > 0 || m.fromAnotherSite(r) {
			t.Errorf("%q = %q, want %q trusted; log %q", raw, OriginOf(raw), want, out.String())
		}
	}
}
