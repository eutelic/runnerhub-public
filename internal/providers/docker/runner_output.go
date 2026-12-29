package docker

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"regexp"
	"strings"

	"github.com/eutelic/runnerhub/internal/provider"
)

var errOutputTooLong = errors.New("output is too long")

// boundedBuffer fails the first write past its limit. The command then loses
// its pipe and ends, so a huge log is neither kept nor read to its end.
type boundedBuffer struct {
	buf   bytes.Buffer // not embedded: io.Copy would use its ReadFrom instead of Write
	limit int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.limit {
		return 0, errOutputTooLong
	}
	return b.buf.Write(p)
}

type boundedRunner interface {
	RunBounded(ctx context.Context, limit int, name string, args ...string) (string, error)
}

func (execRunner) RunBounded(ctx context.Context, limit int, name string, args ...string) (string, error) {
	out := &boundedBuffer{limit: limit}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout, cmd.Stderr = out, out
	err := cmd.Run()
	return out.buf.String(), err
}

// runnerOutput returns the container's whole log, or "" if it cannot be read or
// is longer than provider.MaxRunnerOutput. It is unredacted and must not leave
// the provider.
func (p *Provider) runnerOutput(ctx context.Context, id string) string {
	if strings.TrimSpace(id) == "" {
		return ""
	}
	var out string
	var err error
	if run, ok := p.run.(boundedRunner); ok {
		out, err = run.RunBounded(ctx, provider.MaxRunnerOutput, p.cfg.DockerBinary, "logs", id)
	} else {
		out, err = p.run.Run(ctx, p.cfg.DockerBinary, "logs", id)
	}
	if err != nil || len(out) > provider.MaxRunnerOutput {
		return ""
	}
	return out
}

var registrationExpired = regexp.MustCompile(`(?i)\b(?:registration|jit|just-in-time) (?:token|credentials?) (?:(?:has|have|is|are) )?expired\b`)

// Only an entire log from before the runner began listening can identify a
// registration failure. A job can print any of these lines.
func runnerStartupFailure(output string) string {
	lower := strings.ToLower(output)
	if strings.Contains(lower, "listening for jobs") || strings.Contains(lower, "running job:") ||
		strings.Contains(lower, "runner.worker") || strings.Contains(lower, "job execution started") {
		return ""
	}
	switch {
	case registrationExpired.MatchString(lower):
		return provider.RegistrationTokenExpired
	case strings.Contains(lower, "invalid jit configuration"), strings.Contains(lower, "invalid jitconfig"),
		strings.Contains(lower, "not configured. run config.sh to configure the runner"):
		return provider.RunnerConfigurationInvalid
	case strings.Contains(lower, "runnerhub dind readiness failed in runner process"):
		return provider.DinDReadinessFailed
	}
	return ""
}
