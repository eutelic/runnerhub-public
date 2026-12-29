package api

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/publicerr"
	"io"
	"net/http"
	"os"
	"strings"
)

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	defer r.Body.Close()
	d := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		bodyProblem(w, err)
		return false
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		if err == nil {
			err = errors.New("request body must contain exactly one JSON value")
		}
		bodyProblem(w, err)
		return false
	}
	return true
}

// bodyProblem answers a request whose body could not be read. The server's
// ReadTimeout cuts off one that does not arrive in time.
func bodyProblem(w http.ResponseWriter, err error) {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		problem(w, http.StatusRequestTimeout, publicerr.New("Your request took longer than a minute to arrive. Check your connection and try again.", nil))
		return
	}
	problem(w, http.StatusBadRequest, err)
}
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// problem answers with err. Viewers can call most endpoints, so an internal
// error is replaced by a fixed reason and goes to the server log. The text of a
// refusal (4xx) can quote the request's own addresses and paths, so there only
// the kind of error counts. Known secrets are redacted from every answer.
func problem(w http.ResponseWriter, status int, err error) {
	detail := publicerr.Redact(err.Error())
	if status >= http.StatusInternalServerError || publicerr.Internal(err) {
		detail = publicerr.Reason(fmt.Sprintf("api: HTTP %d", status), err)
	}
	writeJSON(w, status, map[string]any{"error": http.StatusText(status), "detail": truncate(detail)})
}

// problemForRequester answers an admin with the error of a setup step that they
// started with their own address or key, redacting only secrets. It does not log
// the error, which can echo the request.
func problemForRequester(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]any{"error": http.StatusText(status), "detail": truncate(publicerr.Redact(err.Error()))})
}
func bearer(r *http.Request) string {
	v := r.Header.Get("Authorization")
	if strings.HasPrefix(v, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(v, "Bearer "))
	}
	return ""
}
func randomID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
func truncate(v string) string {
	if len(v) > 512 {
		return v[:512]
	}
	return v
}
func actor(ctx context.Context) string {
	p := auth.PrincipalFrom(ctx)
	if p.Name != "" {
		return p.Name
	}
	return "api"
}
func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'")
		if r.TLS != nil {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000")
		}
		next.ServeHTTP(w, r)
	})
}
