package docker

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
)

func TestRunBoundedReadsBothStreamsAndStops(t *testing.T) {
	run := func(limit int, script string) (string, error) {
		return execRunner{}.RunBounded(t.Context(), limit, "sh", "-c", script)
	}
	if out, err := run(100, "echo out; echo err >&2"); err != nil || !strings.Contains(out, "out") || !strings.Contains(out, "err") {
		t.Fatalf("out=%q err=%v", out, err)
	}
	// An endless log must not be read to its end.
	out, err := run(1000, "while :; do echo noise; done")
	if exit := (*exec.ExitError)(nil); err == nil || len(out) > 1000 || !errors.Is(err, errOutputTooLong) && !errors.As(err, &exit) {
		t.Fatalf("%d bytes, err=%v", len(out), err)
	}
}

type longLogRunner struct{ fakeRunner }

func (longLogRunner) RunBounded(context.Context, int, string, ...string) (string, error) {
	return "Runner version v2.337.0 is deprecated", errOutputTooLong
}

// A job that prints a lot and then the message: the line that shows where the
// job began is far back.
func TestLongJobOutputIsNoRefusal(t *testing.T) {
	inspect := func(_ string, a ...string) (string, error) {
		switch joined := strings.Join(a, " "); {
		case strings.HasPrefix(joined, "inspect runner123 --format"):
			return `{"Running":false,"ExitCode":0,"Status":"exited"}`, nil
		case joined == "logs runner123":
			return "Running job: build\n" + strings.Repeat("noise\n", 100) + "Runner version v2.337.0 is deprecated\n", nil
		case strings.HasPrefix(joined, "logs"):
			return "Runner version v2.337.0 is deprecated\n", nil
		}
		return "", nil
	}
	for name, run := range map[string]CommandRunner{"whole log": &fakeRunner{fn: inspect}, "log too long": &longLogRunner{fakeRunner{fn: inspect}}} {
		p, err := newWithRunner(Config{StateDir: t.TempDir(), AllowedImages: []string{"img"}}, run)
		if err != nil {
			t.Fatal(err)
		}
		if st, err := p.Inspect(t.Context(), provider.WorkerHandle{ProviderID: "runner123"}); err != nil || st.State != core.WorkerCompleted {
			t.Errorf("%s: state=%+v err=%v", name, st, err)
		}
	}
}

func TestInspectExplainsRegistrationFailureWithoutSavingOutput(t *testing.T) {
	for _, tc := range []struct {
		name, output, exit, want string
	}{
		{"expired", "The registration token has expired.", "1", "registration token expired"},
		{"clean exit", "An error occurred: The registration token is expired.", "0", "registration token expired"},
		{"jit expired", "JIT token expired", "0", "registration token expired"},
		{"invalid configuration", "An error occurred: Invalid JIT configuration.", "1", "runner configuration"},
		{"not configured", "An error occurred: Not configured. Run config.sh to configure the runner.", "0", "runner configuration"},
		{"socket", "RunnerHub DinD readiness failed in runner process", "1", "Docker-in-Docker"},
		{"other token", "A package token expired.", "0", ""},
		{"job text", "Running job: build\nThe registration token has expired.", "0", ""},
		{"registered", "Listening for Jobs\nThe registration token has expired.", "0", ""},
		{"incomplete", strings.Repeat("x", provider.MaxRunnerOutput) + "The registration token has expired.", "0", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeRunner{fn: func(_ string, a ...string) (string, error) {
				switch joined := strings.Join(a, " "); {
				case strings.HasPrefix(joined, "inspect runner123 --format"):
					return `{"Running":false,"ExitCode":` + tc.exit + `,"Status":"exited"}`, nil
				case strings.HasPrefix(joined, "logs "):
					return "private-output\n" + tc.output, nil
				}
				return "", nil
			}}
			p, err := newWithRunner(Config{StateDir: t.TempDir()}, f)
			if err != nil {
				t.Fatal(err)
			}
			st, err := p.Inspect(t.Context(), provider.WorkerHandle{ProviderID: "runner123"})
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if st.State != core.WorkerCompleted {
					t.Errorf("unexpected state %+v", st)
				}
			} else if st.State != core.WorkerFailed || !strings.Contains(st.SafeDetail, tc.want) || !strings.Contains(st.SafeDetail, "Check") || strings.Contains(st.SafeDetail, "private-output") || st.Diagnostics != "" {
				t.Errorf("state=%+v, want a fixed reason containing %q and next step", st, tc.want)
			}
		})
	}
}
