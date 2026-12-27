package core

import "testing"

// refusedOutput has lines of a real worker's log from 2026-12-26.
const refusedOutput = `Docker is ready.
[RUNNER 2026-12-26 06:19:12Z INFO Listener] Version: 2.337.0
[RUNNER 2026-12-26 06:19:14Z INFO Runner] Deleting Runner Session...
[RUNNER 2026-12-26 06:19:14Z ERR  Terminal] WRITE ERROR: An error occurred: Runner version v2.337.0 is deprecated and cannot receive messages.
An error occurred: Runner version v2.337.0 is deprecated and cannot receive messages.
[RUNNER 2026-12-26 06:19:14Z ERR  Listener] GitHub.DistributedTask.WebApi.AccessDeniedException: Runner version v2.337.0 is deprecated and cannot receive messages.
`

func TestDetectDeprecatedRunner(t *testing.T) {
	for name, tc := range map[string]struct{ output, want string }{
		"refused":              {refusedOutput, "2.337.0"},
		"other case, no v":     {"RUNNER VERSION 2.330.1 IS DEPRECATED", "2.330.1"},
		"healthy":              {"Current runner version: '2.337.0'\nListening for Jobs\n", ""},
		"no version":           {"Runner version is deprecated", ""},
		"other deprecation":    {"Node version v20.1.0 is deprecated", ""},
		"printed by a job":     {"Listening for Jobs\n2026-12-26 08:00:01Z: Running job: build\n" + refusedOutput, ""},
		"non-ASCII before job": {"\u0130\u0130 Running job: build\n" + refusedOutput, ""},
	} {
		t.Run(name, func(t *testing.T) {
			if got, ok := DetectDeprecatedRunner(tc.output); got != tc.want || ok != (tc.want != "") {
				t.Fatalf("got %q %t, want %q", got, ok, tc.want)
			}
		})
	}
}

func TestDeprecatedRunnerDetailRoundTrip(t *testing.T) {
	detail := DeprecatedRunnerDetail("2.337.0")
	if got, ok := DeprecatedRunnerVersion(detail); !ok || got != "2.337.0" {
		t.Fatalf("got %q %t", got, ok)
	}
	for _, other := range []string{"", "container exited", detail + " and more", refusedOutput} {
		if got, ok := DeprecatedRunnerVersion(other); ok {
			t.Fatalf("%q was read as version %q", other, got)
		}
	}
}
