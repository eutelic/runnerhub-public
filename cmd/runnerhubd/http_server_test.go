package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestServerLimitsHowLongARequestMayTakeToArrive(t *testing.T) {
	server := newHTTPServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		select {
		case <-r.Context().Done():
			t.Error("the limit cancelled a handler whose request had arrived")
		case <-time.After(3 * r.Context().Value(http.ServerContextKey).(*http.Server).ReadTimeout):
		}
	}))
	if server.ReadTimeout != time.Minute || server.ReadHeaderTimeout != 5*time.Second {
		t.Fatalf("limits are %s and %s", server.ReadTimeout, server.ReadHeaderTimeout)
	}
	server.ReadTimeout = 200 * time.Millisecond
	srv := httptest.NewUnstartedServer(nil)
	srv.Config = server
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	// A handler may outlast the limit, over HTTP/1.1 and HTTP/2.
	for proto, client := range map[string]*http.Client{"HTTP/2.0": srv.Client(), "HTTP/1.1": {Transport: http1(srv)}} {
		res, err := client.Post(srv.URL, "text/plain", strings.NewReader("body"))
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.Proto != proto || res.StatusCode != http.StatusOK {
			t.Errorf("%s: %s", res.Proto, res.Status)
		}
	}
}

func http1(srv *httptest.Server) http.RoundTripper {
	transport := srv.Client().Transport.(*http.Transport).Clone()
	transport.ForceAttemptHTTP2 = false
	transport.TLSClientConfig.NextProtos = []string{"http/1.1"}
	return transport
}

// A client needs no credential to announce a body, and the server waits for it
// even if the handler does not.
func TestServerClosesConnectionsThatNeverSendTheirBody(t *testing.T) {
	server := newHTTPServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	server.ReadTimeout = min(server.ReadTimeout, 200*time.Millisecond)
	srv := httptest.NewUnstartedServer(nil)
	srv.Config = server
	srv.Start()
	t.Cleanup(srv.Close)
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() }) // Before srv.Close, which would wait for it.
	_, _ = io.WriteString(c, "POST / HTTP/1.1\r\nHost: test\r\nContent-Length: 10\r\n\r\n{")
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	if answer, err := io.ReadAll(c); err != nil || !strings.HasPrefix(string(answer), "HTTP/1.1 401 ") {
		t.Fatalf("answer %q, %v; want 401 and a closed connection", answer, err)
	}
}
