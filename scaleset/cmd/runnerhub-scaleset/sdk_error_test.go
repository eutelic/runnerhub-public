package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

// The listener logs the scale-set SDK's errors. For a valid JSON body the SDK
// leaves the token or JIT configuration out, and an upgrade must not change
// that. Other bodies, such as text/plain or broken JSON, are not covered: the
// SDK quotes those.
func TestSDKErrorsOmitSecretsFromUnexpectedSuccess(t *testing.T) {
	const secret = "must-never-appear"
	for name, broken := range map[string]string{"registration token": "registration", "JIT configuration": "jit"} {
		t.Run(name, func(t *testing.T) {
			mux := http.NewServeMux()
			server := httptest.NewServer(mux)
			defer server.Close()
			reply := func(pattern string, status int, body string) {
				mux.HandleFunc(pattern, func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(status)
					_, _ = fmt.Fprint(w, body)
				})
			}
			// The SDK wants 201 for the registration token and 200 for a JIT
			// configuration; the broken one answers with the other.
			registration, jit := http.StatusCreated, http.StatusOK
			token := "registration"
			if broken == "registration" {
				registration, token = http.StatusOK, secret
			} else {
				jit = http.StatusCreated
			}
			reply("POST /api/v3/repos/example/project/actions/runners/registration-token", registration, `{"token":"`+token+`"}`)
			claims := base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, `{"exp":%d}`, time.Now().Add(time.Hour).Unix()))
			reply("POST /api/v3/actions/runner-registration", http.StatusOK, fmt.Sprintf(`{"url":%q,"token":"eyJhbGciOiJIUzI1NiJ9.%s.sig"}`, server.URL, claims))
			reply("POST /_apis/runtime/runnerscalesets/1/generatejitconfig", jit, `{"encodedJITConfig":"`+secret+`"}`)

			gh, err := config{RegistrationURL: server.URL + "/example/project", PAT: "test"}.client()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			_, err = gh.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{Name: "r"}, 1)
			if err == nil || !strings.Contains(err.Error(), "status=") || strings.Contains(err.Error(), secret) {
				t.Fatalf("err=%v", err)
			}
		})
	}
}
