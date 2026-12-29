package api

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	cachepkg "github.com/eutelic/runnerhub/internal/cache"
)

func TestRequestThatArrivesTooSlowly(t *testing.T) {
	const limit = 200 * time.Millisecond
	s := &Service{Auth: auth.New(auth.Config{APIKeys: auth.ParseKeys("admin-key:admin:ops")}), Cache: &cachepkg.Store{Root: t.TempDir(), MaxBytes: 1 << 20}}
	srv := httptest.NewUnstartedServer(s.Handler())
	srv.Config.ReadTimeout = limit // runnerhubd sets one minute.
	srv.Start()
	t.Cleanup(srv.Close) // After the connections below are closed, or it would wait for them.
	send := func(request string) net.Conn {
		t.Helper()
		c, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		_, _ = io.WriteString(c, request)
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		return c
	}
	const headers = " HTTP/1.1\r\nHost: test\r\nAuthorization: Bearer admin-key\r\nConnection: close\r\nContent-Length: "
	for _, target := range []string{"POST /api/v1/pools", "POST /api/v1/agent/enroll"} {
		answer, err := io.ReadAll(send(target + headers + "10\r\n\r\n{"))
		if err != nil || !strings.HasPrefix(string(answer), "HTTP/1.1 408 ") || !strings.Contains(string(answer), "took longer than a minute to arrive. Check your connection and try again.") {
			t.Errorf("%s: answer %q, %v", target, answer, err)
		}
	}

	// A large upload to the cache may take longer, once authenticated.
	c := send("PUT /api/v1/cache" + headers + "4\r\n\r\n12")
	time.Sleep(2 * limit)
	_, _ = io.WriteString(c, "34")
	if answer, err := io.ReadAll(c); err != nil || !strings.HasPrefix(string(answer), "HTTP/1.1 201 ") {
		t.Errorf("slow cache upload: answer %q, %v; want %d", answer, err, http.StatusCreated)
	}
}
