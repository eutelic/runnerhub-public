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
	"regexp"
	"strings"
)

const (
	maxJSONBytes   = 1 << 20
	maxUpdateBytes = 4096
)

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	defer r.Body.Close()
	if err := decodeObject(http.MaxBytesReader(w, r.Body, maxJSONBytes), v, false); err != nil {
		bodyProblem(w, err)
		return false
	}
	return true
}

func decodeObject(body io.Reader, v any, optional bool) error {
	d := json.NewDecoder(body)
	d.DisallowUnknownFields()
	// Decode through the interface so null clears it instead of silently
	// leaving the caller's struct at its zero value.
	err := d.Decode(&v)
	if err == io.EOF && optional {
		return nil
	}
	if err == io.EOF || (err == nil && v == nil) {
		return errors.New("a JSON object is required; send one object in the request body")
	}
	if err != nil {
		return err
	}
	var extra json.RawMessage
	if err := d.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("send exactly one JSON object in the request body")
		}
		return err
	}
	return nil
}

// embeddedRequest is the Go name of an embedded struct, which encoding/json puts
// before the name that the caller sent.
var embeddedRequest = regexp.MustCompile(`^[a-z][A-Za-z]*Request\.`)

// bodyProblem answers a request whose body could not be read. The server's
// ReadTimeout cuts off one that does not arrive in time.
func bodyProblem(w http.ResponseWriter, err error) {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		problem(w, http.StatusRequestTimeout, publicerr.New("Your request took longer than a minute to arrive. Check your connection and try again.", nil))
		return
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		limit := "1 MiB"
		if tooLarge.Limit == maxUpdateBytes {
			limit = "4 KiB"
		}
		problem(w, http.StatusRequestEntityTooLarge, fmt.Errorf("the request is too large; reduce it to %s or less and try again", limit))
		return
	}
	var syntax *json.SyntaxError
	var wrongType *json.UnmarshalTypeError
	switch {
	case errors.Is(err, io.ErrUnexpectedEOF), errors.As(err, &syntax):
		err = errors.New("the request contains invalid JSON; check the format and try again")
	case errors.As(err, &wrongType):
		if wrongType.Field == "" {
			err = errors.New("the request has the wrong type; send one JSON object")
		} else {
			err = fmt.Errorf("the field %q has the wrong type; correct it and try again", embeddedRequest.ReplaceAllString(wrongType.Field, ""))
		}
	case strings.HasPrefix(err.Error(), "json: unknown field "):
		err = fmt.Errorf("remove the unknown field %s and try again", strings.TrimPrefix(err.Error(), "json: unknown field "))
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
