package api

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestJSONRequestBody(t *testing.T) {
	h := (&Service{}).Handler()
	atLimit := "{}" + strings.Repeat(" ", (1<<20)-2)
	for _, tc := range []struct {
		name, body string
		status     int
		detail     string
	}{
		{"exact limit", atLimit, 200, ""},
		{"over limit", atLimit + " ", 413, "1 MiB"},
		{"large object", "{" + atLimit[2:] + " }", 413, "1 MiB"},
		{"empty", "", 400, "required"},
		{"null", "null", 400, "required"},
		{"two values", "{} {}", 400, "exactly one"},
		{"wrong type", "[]", 400, "wrong type"},
		{"wrong field type", `{"cpuMillis":"two"}`, 400, "cpuMillis"},
		{"unfinished", "{", 400, "JSON"},
		{"unknown field", `{"unexpected":true}`, 400, "unknown field"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "/api/v1/cost/estimate", strings.NewReader(tc.body))
			r.ContentLength = -1
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatalf("status = %d, want %d", w.Code, tc.status)
			}
			if tc.detail != "" {
				var result struct{ Detail string }
				if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || !strings.Contains(result.Detail, tc.detail) {
					t.Fatalf("want detail containing %q, got %s", tc.detail, w.Body)
				}
			}
		})
	}
}

func TestUpdateAgentRequestBody(t *testing.T) {
	h := newAgentUpdateHarness(t, "")
	atLimit := "{}" + strings.Repeat(" ", 4094)
	// A valid body reaches the lookup of the missing host.
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"graceful", "", 404},
		{"exact limit", atLimit, 404},
		{"over limit", atLimit + " ", 413},
		{"null", "null", 400},
		{"two values", "{} {}", 400},
		{"trailing text", "{} extra", 400},
		{"unknown field", `{"unexpected":true}`, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := h.do("POST", "/api/v1/hosts/missing/update-agent", tc.body)
			if w.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", w.Code, tc.status, w.Body)
			}
			if tc.status == 413 && !strings.Contains(w.Body.String(), "4 KiB") {
				t.Errorf("missing size limit: %s", w.Body)
			}
		})
	}
}

func TestWrongTypeNamesTheFieldThatWasSent(t *testing.T) {
	var in connectRepositoryRequest
	for body, want := range map[string]string{
		`{"minIdle":"x"}`:                 `the field "minIdle" has`,
		`{"resources":{"cpuMillis":"x"}}`: `the field "resources.cpuMillis" has`,
	} {
		w := httptest.NewRecorder()
		if decode(w, httptest.NewRequest("POST", "/", strings.NewReader(body)), &in) {
			t.Fatalf("accepted %s", body)
		}
		var result struct{ Detail string }
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || !strings.Contains(result.Detail, want) {
			t.Errorf("%s: got %s, want %s", body, w.Body, want)
		}
	}
}
