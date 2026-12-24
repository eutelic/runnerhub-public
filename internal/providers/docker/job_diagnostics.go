package docker

import (
	"archive/tar"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
)

// Job diagnostics keep only the runner's own Runner_*.log and Worker_*.log.
// Container stdout is never read on this path: the official image sets
// ACTIONS_RUNNER_PRINT_LOG_TO_STDOUT, which copies unfiltered runner logs there
// beside any other process output. The runner keeps step output in _diag/pages
// and _diag/blocks, and reading stops before them.
const (
	runnerDiagDir = "/home/runner/_diag"
	// The agent renews a command's one-minute lease while it works. Before a
	// delete the limit is short enough to fit in the lease without a renewal.
	jobDiagnosticsTimeout       = 20 * time.Second
	deleteJobDiagnosticsTimeout = 5 * time.Second
	// deleteLookFile keeps what was known about a worker before its first
	// delete attempt. It is in the worker's state directory, which the worker
	// cannot reach and which a finished delete removes.
	deleteLookFile         = "job-diagnostics-before-delete"
	maxJobLogStreamBytes   = 64 << 20
	maxJobLogRawTailBytes  = 256 << 10
	runnerLogPageBytes     = 8 << 20 // The runner starts a new file after this.
	maxJobLogLineBytes     = 600
	jobLogTruncationMarker = "[truncated]\n"
)

var (
	jobLogFilePattern = regexp.MustCompile(`^_diag/(Runner|Worker)_(\d{8}-\d{6})-utc\.log$`)

	errJobLogTooLarge = errors.New("runner diagnostic logs exceed the read limit")
	errStopStream     = errors.New("stop reading")
)

// streamFunc runs a command and hands its stdout to read. An errStopStream
// from read ends the command early without an error.
type streamFunc func(ctx context.Context, name string, args []string, read func(io.Reader) error) error

func streamCommand(ctx context.Context, name string, args []string, read func(io.Reader) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	if err := read(out); err != nil {
		cancel()
		_ = cmd.Wait()
		if errors.Is(err, errStopStream) {
			return nil
		}
		return err
	}
	return cmd.Wait()
}

// CollectJobDiagnostics returns exit metadata and redacted runner log tails
// when a worker ended abnormally after its runner started a job process. It
// returns nil for a normal end and for a worker that never got a job. Errors
// never reach the caller's lifecycle work; at worst the logs are dropped.
//
// observed is nil just before a delete. Only the first such call judges the
// worker: a delete that stopped halfway leaves a killed runner or a missing
// sidecar, which say nothing about the job.
func (p *Provider) CollectJobDiagnostics(ctx context.Context, h provider.WorkerHandle, observed *provider.WorkerState) (result *core.JobDiagnostics) {
	if !detachedContainerIDPattern.MatchString(h.ProviderID) {
		return nil
	}
	limit := jobDiagnosticsTimeout
	if observed == nil {
		limit = deleteJobDiagnosticsTimeout
	}
	command := ctx
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()

	var d *core.JobDiagnostics
	defer func() {
		if r := recover(); r != nil {
			// The panic value can quote log text, so do not print it.
			log.Printf("docker: job diagnostics capture panicked; logs dropped")
			result = nil
			if d != nil && d.Trigger != "" {
				d.Drop(core.JobDiagnosticsRedactionFailed)
				result = d
			}
		}
	}()

	_, stateWorker := p.workerIdentityForHandle(ctx, h.ProviderID)
	d, judged := p.readDeleteLook(stateWorker, h.ProviderID)
	if judged && d.Trigger == "" {
		return nil
	}
	var logs runnerLogs
	var err error
	if judged {
		logs, err = p.readRunnerLogs(ctx, h.ProviderID, d.Runner.StartedAt)
	} else {
		d, logs, err = p.judgeWorker(ctx, h.ProviderID, observed)
		if observed == nil && command.Err() == nil {
			look := deleteLook{ProviderID: h.ProviderID}
			if d != nil {
				look.Diagnostics = *d
			}
			if err != nil && look.Diagnostics.Trigger == "" && !isNoSuchContainer(err) {
				look.Skipped = deleteLookCheckFailed
				log.Printf("docker: job diagnostics: %s before deleting worker %s; nothing will be captured for it", look.Skipped, stateWorker)
			}
			p.writeDeleteLook(stateWorker, look)
		}
	}
	if d == nil || d.Trigger == "" {
		return nil
	}
	return p.attachJobLogs(stateWorker, d, logs, err)
}

// judgeWorker decides from the containers and the runner's own log whether the
// worker failed during a job. An empty trigger means that it did not.
func (p *Provider) judgeWorker(ctx context.Context, id string, observed *provider.WorkerState) (*core.JobDiagnostics, runnerLogs, error) {
	runner, err := p.inspectContainerExit(ctx, id)
	if err != nil {
		return nil, runnerLogs{}, err // Nothing is left to read, or Docker is unavailable.
	}
	d := &core.JobDiagnostics{Runner: runner}
	d.Trigger = p.jobFailureTrigger(ctx, id, d, observed)
	logs, err := p.readRunnerLogs(ctx, id, runner.StartedAt)
	d.JobProcessSeen = err == nil && logs.worker.found
	switch {
	case err != nil:
	case !logs.worker.found:
		d.Trigger = "" // The runner never started a job.
	case d.Trigger == "":
		d.Trigger = listenerFailureTrigger(logs.runner, runner.Status == "exited")
	}
	return d, logs, err
}

func (p *Provider) attachJobLogs(stateWorker string, d *core.JobDiagnostics, logs runnerLogs, readErr error) *core.JobDiagnostics {
	if readErr != nil {
		reason := core.JobDiagnosticsLogsUnreadable
		if errors.Is(readErr, errJobLogTooLarge) {
			reason = core.JobDiagnosticsLogsTooLarge
		}
		d.Drop(reason)
		return d
	}
	if !logs.worker.found {
		return nil
	}
	d.JobProcessSeen = true
	if logs.worker.linked || logs.runner.linked {
		d.Drop(core.JobDiagnosticsLogsUnreadable)
		return d
	}
	known, err := p.knownWorkerSecrets(stateWorker)
	if err != nil {
		log.Printf("docker: job diagnostics dropped: cannot load the JIT configuration to redact")
		d.Drop(core.JobDiagnosticsRedactionFailed)
		return d
	}
	runnerLog, runnerCut, runnerErr := p.redactJobLog(logs.runner.text, known)
	workerLog, workerCut, workerErr := p.redactJobLog(logs.worker.text, known)
	if runnerErr != nil || workerErr != nil {
		log.Printf("docker: job diagnostics dropped: redaction failed")
		d.Drop(core.JobDiagnosticsRedactionFailed)
		return d
	}
	d.RunnerLog, d.WorkerLog = runnerLog, workerLog
	d.Truncated = logs.runner.cut || logs.worker.cut || runnerCut || workerCut
	return d
}

// Why the worker was not judged before its first delete attempt. A retry then
// captures nothing, because it cannot tell the job from the delete.
const (
	deleteLookCheckFailed = "check-failed"
	deleteLookNotChecked  = "not-checked"
)

// deleteLook is the verdict from before the first delete attempt. It holds
// exit metadata and never log text.
type deleteLook struct {
	ProviderID  string              `json:"providerId"`
	Skipped     string              `json:"skipped,omitempty"`
	Diagnostics core.JobDiagnostics `json:"diagnostics"`
}

// MarkJobDiagnosticsDelete records that a delete is about to start without a
// CollectJobDiagnostics call. It keeps an earlier verdict.
func (p *Provider) MarkJobDiagnosticsDelete(ctx context.Context, h provider.WorkerHandle) {
	if !detachedContainerIDPattern.MatchString(h.ProviderID) {
		return
	}
	command := ctx
	ctx, cancel := context.WithTimeout(ctx, deleteJobDiagnosticsTimeout)
	defer cancel()
	_, stateWorker := p.workerIdentityForHandle(ctx, h.ProviderID)
	if _, judged := p.readDeleteLook(stateWorker, h.ProviderID); !judged && command.Err() == nil {
		p.writeDeleteLook(stateWorker, deleteLook{ProviderID: h.ProviderID, Skipped: deleteLookNotChecked})
	}
}

func (p *Provider) readDeleteLook(stateWorker, id string) (*core.JobDiagnostics, bool) {
	if stateWorker == "" {
		return nil, false
	}
	raw, err := os.ReadFile(filepath.Join(p.workerStateDir(stateWorker), deleteLookFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false
	}
	var look deleteLook
	if err != nil || json.Unmarshal(raw, &look) != nil {
		// A delete was attempted, but what was seen before it is unknown.
		return &core.JobDiagnostics{}, true
	}
	if look.ProviderID != id {
		return nil, false
	}
	return &look.Diagnostics, true
}

func (p *Provider) writeDeleteLook(stateWorker string, look deleteLook) {
	if stateWorker == "" {
		return
	}
	dir := p.workerStateDir(stateWorker)
	raw, err := json.Marshal(look)
	if err == nil {
		err = os.MkdirAll(dir, 0o700)
	}
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, deleteLookFile), raw, 0o600)
	}
	if err != nil {
		log.Printf("docker: cannot record job diagnostics before delete: %s", sanitize(err.Error()))
	}
}

func (p *Provider) inspectContainerExit(ctx context.Context, id string) (core.ContainerExit, error) {
	out, err := p.run.Run(ctx, p.cfg.DockerBinary, "inspect", id, "--format", "{{json .State}}")
	if err != nil {
		return core.ContainerExit{}, err
	}
	var state struct {
		containerState
		StartedAt  time.Time `json:"StartedAt"`
		FinishedAt time.Time `json:"FinishedAt"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &state); err != nil {
		return core.ContainerExit{}, err
	}
	exit := core.ContainerExit{Status: state.Status, OOMKilled: state.OOMKilled, StartedAt: state.StartedAt, FinishedAt: state.FinishedAt}
	if state.Status == "exited" || state.Status == "dead" {
		exit.ExitCode = &state.ExitCode
	}
	return exit, nil
}

// jobFailureTrigger classifies a failure that the containers themselves show.
// It also records the sidecar's exit metadata.
func (p *Provider) jobFailureTrigger(ctx context.Context, id string, d *core.JobDiagnostics, observed *provider.WorkerState) string {
	dindGone := false
	if sidecar, err := p.findSidecarByParent(ctx, id); err == nil {
		if sidecar == "" {
			dindGone = p.handleUsesDinD(id)
		} else if exit, err := p.inspectContainerExit(ctx, sidecar); err == nil {
			d.DinD = &exit
			dindGone = exit.ExitCode != nil
		}
	}
	// Deleting a worker removes its sidecar first. A lost sidecar is a failure
	// only when an inspection finds the runner still running without it.
	dindGone = dindGone && observed != nil && d.Runner.Status == "running"
	switch {
	case d.Runner.OOMKilled, observed != nil && observed.OOMKilled, dindGone && d.DinD != nil && d.DinD.OOMKilled:
		return core.JobDiagnosticsOOMKilled
	case d.Runner.ExitCode != nil && *d.Runner.ExitCode != 0:
		return core.JobDiagnosticsNonZeroExit
	case dindGone:
		return core.JobDiagnosticsDinDExited
	}
	return ""
}

var (
	jobProcessCrashPattern = regexp.MustCompile(`(?m)^\[[^\]\n]* JobDispatcher\] Return code -?\d+ indicate worker encounter an unhandled exception or app crash`)
	jobAbandonedPattern    = regexp.MustCompile(`(?m)^\[[^\]\n]* JobDispatcher\] finish job request for job \S+ with result: Abandoned`)
	listenerDonePattern    = regexp.MustCompile(`(?m)^\[[^\]\n]* Listener\] Runner execution has finished with return code 0\s*$`)
)

// listenerFailureTrigger finds failures the container's exit code hides. The
// runner's start script exits 0 after most listener failures, including a
// listener that was killed, and the listener itself ends normally after its job
// process crashed.
func listenerFailureTrigger(listener runnerLog, exited bool) string {
	switch {
	case jobProcessCrashPattern.MatchString(listener.text):
		return core.JobDiagnosticsWorkerCrashed
	case jobAbandonedPattern.MatchString(listener.text):
		return core.JobDiagnosticsRunnerLost
	case exited && listener.found && !listener.linked && !listenerDonePattern.MatchString(listener.text):
		return core.JobDiagnosticsRunnerLost
	}
	return ""
}

type runnerLog struct {
	text       string
	found, cut bool
	// linked means that the job gave the file a second name. Docker then sends
	// a link in place of the file, and its text is not used.
	linked bool
	// continues means that the runner itself moved on to another file.
	continues bool
}

type runnerLogs struct{ runner, worker runnerLog }

// readRunnerLogs copies the listener and job-process logs out of the container.
// "docker cp" also works after the container exited, returns symbolic links as
// links, and cannot run anything in the container.
//
// A job can add files to this directory. The runner names its files after the
// time it creates them, so its own are the first ones since the container
// started. A later file counts only when the runner filled the one before it or
// its start script restarted the listener.
func (p *Provider) readRunnerLogs(ctx context.Context, id string, started time.Time) (runnerLogs, error) {
	var logs runnerLogs
	err := p.stream(ctx, p.cfg.DockerBinary, []string{"cp", id + ":" + runnerDiagDir, "-"}, func(r io.Reader) error {
		limited := &io.LimitedReader{R: r, N: maxJobLogStreamBytes}
		archive := tar.NewReader(limited)
		for {
			entry, err := archive.Next()
			if errors.Is(err, io.EOF) {
				// Let docker finish writing the archive's padding.
				_, err = io.Copy(io.Discard, limited)
				return err
			}
			if err != nil {
				return jobLogReadError(err, limited)
			}
			name := strings.TrimPrefix(entry.Name, "./")
			if strings.HasPrefix(name, "_diag/pages") || strings.HasPrefix(name, "_diag/blocks") {
				// Docker sends names in order, so the logs came first and only
				// step output follows.
				return errStopStream
			}
			current := logs.slot(name, started)
			if current == nil || entry.Typeflag != tar.TypeReg && entry.Typeflag != tar.TypeLink {
				continue
			}
			next := runnerLog{found: true, linked: entry.Typeflag == tar.TypeLink}
			if !next.linked {
				text, cut, err := readTail(archive, maxJobLogRawTailBytes)
				if err != nil {
					return jobLogReadError(err, limited)
				}
				next.continues = entry.Size >= runnerLogPageBytes || current == &logs.runner && listenerRestarts(text)
				joined, joinedCut, _ := readTail(strings.NewReader(current.text+text), maxJobLogRawTailBytes)
				next.text, next.cut = joined, cut || joinedCut || current.cut
			}
			*current = next
		}
	})
	return logs, err
}

// slot returns the log that the named file belongs to, or nil if the runner did
// not write the file or an earlier file already is that log.
func (l *runnerLogs) slot(name string, started time.Time) *runnerLog {
	match := jobLogFilePattern.FindStringSubmatch(name)
	if match == nil {
		return nil
	}
	created, err := time.Parse("20060102-150405", match[2])
	if err != nil || created.Before(started.Truncate(time.Second)) {
		return nil
	}
	current := &l.runner
	if match[1] == "Worker" {
		current = &l.worker
	}
	if current.found && !current.continues {
		return nil
	}
	return current
}

var (
	listenerRecordPattern  = regexp.MustCompile(`(?m)^\[[^\]\n]* (INFO|ERR ) Listener\] (.*)$`)
	listenerRestartPattern = regexp.MustCompile(`^Runner execution has finished with return code [234]\s*$`)
	listenerStopPattern    = regexp.MustCompile(`(?m)^\[[^\]\n]* ERR  Listener\] .*\b(?:AccessDenied|RunnerNotFound|NonRetryable)Exception\b`)
)

// listenerRestarts reports whether a listener log ends the way that makes the
// runner's start script start the listener again. The listener logs its return
// code, except after an unhandled error: that is code 2, and the log ends with
// the error. Three kinds of error stop the runner instead.
func listenerRestarts(text string) bool {
	records := listenerRecordPattern.FindAllStringSubmatch(text, -1)
	if len(records) == 0 {
		return false
	}
	last := records[len(records)-1]
	if last[1] == "INFO" {
		return listenerRestartPattern.MatchString(last[2])
	}
	return !listenerStopPattern.MatchString(text)
}

func jobLogReadError(err error, limited *io.LimitedReader) error {
	if limited.N <= 0 {
		return errJobLogTooLarge
	}
	return err
}

// readTail returns the last whole lines of r within limit.
func readTail(r io.Reader, limit int) (string, bool, error) {
	var tail []byte
	chunk := make([]byte, 32<<10)
	cut := false
	for {
		n, err := r.Read(chunk)
		tail = append(tail, chunk[:n]...)
		if len(tail) > 2*limit {
			tail = append(tail[:0], tail[len(tail)-limit:]...)
			cut = true
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", false, err
		}
	}
	if len(tail) > limit {
		tail, cut = tail[len(tail)-limit:], true
	}
	text := string(tail)
	if cut {
		// A secret cut in half could no longer be recognized.
		_, text, _ = strings.Cut(text, "\n")
	}
	return text, cut, nil
}

// knownWorkerSecrets returns the worker's exact JIT configuration and its
// parts. Without them the logs cannot be redacted safely.
func (p *Provider) knownWorkerSecrets(stateWorker string) ([]string, error) {
	if stateWorker == "" {
		return nil, errors.New("worker state is unknown")
	}
	raw, err := os.ReadFile(filepath.Join(p.workerStateDir(stateWorker), "jitconfig"))
	if err != nil {
		return nil, err
	}
	jit := strings.TrimSpace(string(raw))
	if jit == "" {
		return nil, errors.New("JIT configuration is empty")
	}
	known := []string{jit}
	if decoded, err := base64.StdEncoding.DecodeString(jit); err == nil {
		parts := map[string]string{}
		if json.Unmarshal(decoded, &parts) == nil {
			for _, part := range parts {
				if len(part) >= 16 {
					known = append(known, part)
				}
			}
		}
	}
	return known, nil
}

var (
	jobLogLinePattern = regexp.MustCompile(`^\[\d{4}-\d\d-\d\d \d\d:\d\d:\d\dZ (CRIT|ERR |WARN|INFO) ([A-Za-z0-9_.]+)\] ?(.*)$`)
	stackFramePattern = regexp.MustCompile(`^\s+at [A-Za-z_][\w.<>` + "`" + `\[\],+]*\([^()'"=:]*\)( in [^\s'"=]+:line \d+)?\s*$`)
	exceptionPattern  = regexp.MustCompile(`\b(?:[A-Za-z_]\w*\.)+[A-Za-z_]\w*Exception\b`)
	runStepPattern    = regexp.MustCompile(`\bRun \S.*`)
	// actionStepPattern matches only a whole step name that is an action
	// reference, such as "Run actions/checkout@v4".
	actionStepPattern  = regexp.MustCompile(`^Processing step: DisplayName='(?:(?:Pre|Post) )*Run [\w.-]+/[\w.-]+(?:/[\w.-]+)*@[\w./-]+'$`)
	jobLogArgsPattern  = regexp.MustCompile(`^\s*Arguments:`)
	stepsRunnerPattern = regexp.MustCompile(`^(Processing step:|Starting the step\.|Step result:|Current state:|Cancel current running step\.|Skipping step due to condition evaluation\.|Update job result with|No need for updating job result)`)

	// jobLogComponents are the runner components whose messages describe the
	// runner itself. Others print environment values, action inputs or
	// evaluated expressions, so their messages are never kept.
	jobLogComponents = map[string]bool{
		"Listener": true, "Runner": true, "MessageListener": true, "BrokerMessageListener": true,
		"JobDispatcher": true, "JobNotification": true, "ProcessInvokerWrapper": true, "ProcessChannel": true,
		"Worker": true, "JobRunner": true, "JobServerQueue": true, "StepsRunner": true,
	}
)

// filterJobLog keeps the runner's own log records. Patterns cannot recognize
// every secret, so lines known to carry job data are left out altogether. That
// covers continuation lines, where the runner prints the whole job message.
func filterJobLog(raw string) string {
	var out strings.Builder
	omitted := 0
	flush := func() {
		if omitted > 0 {
			fmt.Fprintf(&out, "[%d lines omitted]\n", omitted)
			omitted = 0
		}
	}
	for line := range strings.Lines(raw) {
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			continue
		}
		if kept := filterJobLogLine(line); kept != "" {
			flush()
			out.WriteString(kept + "\n")
		} else {
			omitted++
		}
	}
	flush()
	return out.String()
}

// filterJobLogLine returns the part of a line that may be kept, if any.
func filterJobLogLine(line string) string {
	match := jobLogLinePattern.FindStringSubmatch(line)
	if match == nil {
		if stackFramePattern.MatchString(line) {
			return line
		}
		return ""
	}
	level, component, message := match[1], match[2], match[3]
	head := strings.TrimSuffix(line, message)
	switch {
	case !jobLogComponents[component] && level == "INFO", jobLogArgsPattern.MatchString(message):
		return ""
	case !jobLogComponents[component]:
		if exception := exceptionPattern.FindString(message); exception != "" {
			head += exception + ": "
		}
		return head + "[message omitted]"
	case component == "StepsRunner" && level == "INFO" && !stepsRunnerPattern.MatchString(message):
		return ""
	}
	if component == "StepsRunner" && actionStepPattern.MatchString(message) {
		return line
	}
	// The runner names a step without a name after the first line of its script.
	return head + runStepPattern.ReplaceAllString(message, "Run [script omitted]")
}

// jobLogSecretPatterns run before diagnosticSecretPatterns, which they widen
// for logs written while a job had access to repository secrets.
var jobLogSecretPatterns = []secretPattern{
	{regexp.MustCompile(`(?i)-----BEGIN .*`), "[REDACTED-KEY]"},
	{regexp.MustCompile(`(?i)(authorization["']?\s*[:=]\s*).+`), "$1[REDACTED]"},
	{regexp.MustCompile(`(?i)\b((?:bearer|basic|token|remoteauth)\s+)[A-Za-z0-9._~+/=-]{16,}`), "$1[REDACTED]"},
	{regexp.MustCompile(`(?i)(?:github(?:_|%(?:25)*5f)pat|gh[pousr])(?:_|%(?:25)*5f)[A-Za-z0-9_.%-]{8,}`), "[REDACTED]"},
	{regexp.MustCompile(`\b(npm_|glpat-|sk-|[rs]k_live_|xox[a-z]-|hf_|dckr_pat_|pypi-|AIza|AKIA|ASIA)[A-Za-z0-9_-]{12,}`), "$1[REDACTED]"},
	{regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^\s'"]*@`), "$1[REDACTED]@"},
	{regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://[^/\s'"?#]+)[/?#][^\s'"]*`), "$1/[path omitted]"},
	{regexp.MustCompile(`(?i)([\w.-]*(?:token|secret|passw(?:or)?d|pwd|passphrase|credential|cookie|api[_-]?key|access[_-]?key|private[_-]?key|jitconfig)[\w.-]*["']?\s*[=:]\s*).+`), "$1[REDACTED]"},
	{regexp.MustCompile(`(?i)((?:^|[^A-Za-z])(?:sig|signature|auth|session(?:_?id)?)["']?[ \t]*[=:][ \t]*).+`), "$1[REDACTED]"},
	{regexp.MustCompile(`(?i)([\w-]*(?:passw(?:or)?d|pwd|passphrase)["']?[ \t]+).+`), "$1[REDACTED]"},
	{regexp.MustCompile(`(?i)([ \t]--?[\w-]*(?:token|secret|credential|key|pass)[\w-]*[ \t]+).+`), "$1[REDACTED]"},
	{regexp.MustCompile(`[A-Za-z0-9+/_=-]{72,}`), "[REDACTED-LONG-TOKEN]"},
}

// jobLogLeakPattern matches secret shapes that must not survive redaction.
var jobLogLeakPattern = regexp.MustCompile(`(?i:(?:github(?:_|%(?:25)*5f)pat|gh[pousr])(?:_|%(?:25)*5f))[A-Za-z0-9_.%-]{8}|\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}|-----BEGIN |[A-Za-z0-9+/_=-]{72}`)

var (
	opaqueRunPattern   = regexp.MustCompile(`(?:sha256:)?[A-Za-z0-9+/_=%~-]{32,}`)
	imageDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	shortFlagPattern   = regexp.MustCompile(`[ \t]-p[ \t]?[^\s-].*`)
	portMappingPattern = regexp.MustCompile(`^[ \t]-p[ \t]\d{1,5}:\d{1,5}(?:/tcp|/udp)?(?:[ \t]|$)`)
	encodedRunPattern  = regexp.MustCompile(`[A-Za-z0-9+/_-]{12,}`)
	decodedTokenPrefix = regexp.MustCompile(`(?:github_pat|gh[pousr])_[A-Za-z0-9_]{4}`)
	base64URLAlphabet  = strings.NewReplacer("-", "+", "_", "/")
)

// isOpaque reports whether a long run mixes characters the way generated
// values do. A long .NET type name or a ruler of dashes does not.
func isOpaque(run string) bool {
	if imageDigestPattern.MatchString(run) {
		return false
	}
	upper, lower, other := 0, 0, 0
	for _, r := range run {
		switch {
		case unicode.IsUpper(r):
			upper++
		case unicode.IsLower(r):
			lower++
		case r != '-' && r != '_' && r != '~':
			other++
		}
	}
	return upper+lower > 0 && other > 0 || lower > 0 && upper*3 > len(run)
}

// redactShortFlag hides everything from the value of a "-p" flag to the end of
// the line, unless the value is a port mapping.
func redactShortFlag(text string) string {
	if port := portMappingPattern.FindString(text); port != "" {
		port = strings.TrimRight(port, " \t")
		return port + shortFlagPattern.ReplaceAllStringFunc(text[len(port):], redactShortFlag)
	}
	return " -p [REDACTED]"
}

// hidesGitHubToken reports whether run is base64 that contains a GitHub token,
// at any alignment.
func hidesGitHubToken(run string) bool {
	run = base64URLAlphabet.Replace(run)
	for offset := range 4 {
		part := run[offset:]
		decoded, err := base64.StdEncoding.DecodeString(part[:len(part)/4*4])
		if err == nil && decodedTokenPrefix.Match(decoded) {
			return true
		}
	}
	return false
}

func replaceIf(text string, pattern *regexp.Regexp, secret func(string) bool, repl string) string {
	return pattern.ReplaceAllStringFunc(text, func(run string) string {
		if secret(run) {
			return repl
		}
		return run
	})
}

// redactJobLog filters and redacts one log and returns its last lines. It
// fails closed: an error means that no part of the log may be used.
func redactJobLog(raw string, known []string) (string, bool, error) {
	// Control characters could split a secret so that no pattern matches it.
	text := strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r)) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(raw, ""))
	text = filterJobLog(text)
	for _, secret := range known {
		text = strings.ReplaceAll(text, secret, "[REDACTED]")
	}
	text = replaceIf(text, encodedRunPattern, hidesGitHubToken, "[REDACTED]")
	text = redactSecrets(text, jobLogSecretPatterns)
	text = shortFlagPattern.ReplaceAllStringFunc(text, redactShortFlag)
	text = redactSecrets(text, diagnosticSecretPatterns)
	text = replaceIf(text, opaqueRunPattern, isOpaque, "[REDACTED-LONG-TOKEN]")
	if err := checkJobLogRedacted(text, known); err != nil {
		return "", false, err
	}
	text, cut := boundJobLog(text)
	return text, cut, nil
}

func checkJobLogRedacted(text string, known []string) error {
	for _, secret := range known {
		if strings.Contains(text, secret) {
			return errors.New("a known secret survived redaction")
		}
	}
	if jobLogLeakPattern.MatchString(text) || slices.ContainsFunc(opaqueRunPattern.FindAllString(text, -1), isOpaque) ||
		slices.ContainsFunc(encodedRunPattern.FindAllString(text, -1), hidesGitHubToken) {
		return errors.New("a secret-shaped value survived redaction")
	}
	return nil
}

// boundJobLog runs after redaction, so shortening cannot hide a secret from it.
func boundJobLog(text string) (string, bool) {
	cut := false
	lines := strings.Split(strings.TrimSpace(text), "\n")
	size, first := 0, len(lines)
	for first > 0 {
		line := lines[first-1]
		if len(line) > maxJobLogLineBytes {
			line = strings.ToValidUTF8(line[:maxJobLogLineBytes], "") + "..."
			cut = true
		}
		if size+len(line)+1 > core.MaxJobDiagnosticsLogBytes-len(jobLogTruncationMarker) {
			break
		}
		first--
		lines[first] = line
		size += len(line) + 1
	}
	text = strings.Join(lines[first:], "\n")
	if first > 0 {
		return jobLogTruncationMarker + text, true
	}
	return text, cut
}
