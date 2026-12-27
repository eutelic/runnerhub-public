// Package workflowpatch writes reviewable changes for workflow advisories. It
// gives no patch unless the change is certain to keep what the workflow does.
package workflowpatch

import (
	"crypto/sha1" // #nosec G505 -- git blob IDs are SHA-1.
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/ciaudit/workflowparser"
	"github.com/rhysd/actionlint"
	"go.yaml.in/yaml/v4"
)

const contextLines = 3

// concurrencyBlock cancels the older run of the same workflow file and pull
// request. github.workflow_ref names the file, so no other workflow shares the
// group. Runs for other events get a group of their own: nothing cancels them
// and they do not wait.
const concurrencyBlock = `concurrency:
  group: ${{ github.workflow_ref }}-${{ github.event.pull_request.number || github.run_id }}
  cancel-in-progress: ${{ github.event_name == 'pull_request' }}
`

var workflowPath = regexp.MustCompile(`^\.github/workflows/[A-Za-z0-9._-]+\.ya?ml$`)

// Attach adds a patch, or the reason why there is none, to every advisory.
// blobSHA is the blob ID that GitHub returned with the source.
func Attach(structure *ciaudit.WorkflowStructure, path string, source []byte, blobSHA string) {
	for i := range structure.Advisories {
		advisory := &structure.Advisories[i]
		err := errors.New("RunnerHub has no patch for this type of finding")
		if advisory.DetectorID == ciaudit.AdvisoryConcurrencyMissing {
			advisory.Patch, err = concurrencyPatch(*structure, path, source, blobSHA)
		}
		if err != nil {
			advisory.Patch, advisory.PatchUnavailable = nil, err.Error()
		}
	}
}

func concurrencyPatch(structure ciaudit.WorkflowStructure, path string, source []byte, blobSHA string) (*ciaudit.WorkflowPatch, error) {
	before := blobID(source)
	if before != blobSHA {
		return nil, errors.New("the workflow source does not match the blob ID that GitHub reported")
	}
	if !workflowPath.MatchString(path) {
		return nil, errors.New("the workflow path is not a plain file in .github/workflows")
	}
	if err := safeToCancel(structure, source); err != nil {
		return nil, err
	}
	line, err := jobsLine(source)
	if err != nil {
		return nil, err
	}
	lines := strings.SplitAfter(string(source), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	// Comments directly above the jobs belong to them.
	at := line - 1
	for at > 0 && strings.HasPrefix(lines[at-1], "#") {
		at--
	}
	added := strings.SplitAfter(strings.TrimSuffix(concurrencyBlock, "\n"), "\n")
	added[len(added)-1] += "\n"
	if at > 0 && strings.TrimSpace(lines[at-1]) == "" {
		added = append(added, "\n")
	}
	patched := []byte(strings.Join(lines[:at], "") + strings.Join(added, "") + strings.Join(lines[at:], ""))
	if err := onlyAddsConcurrency(source, patched); err != nil {
		return nil, err
	}
	start, end := max(0, at-contextLines), min(len(lines), at+contextLines)
	var diff strings.Builder
	fmt.Fprintf(&diff, "diff --git a/%s b/%s\nindex %s..%s 100644\n--- a/%s\n+++ b/%s\n@@ -%d,%d +%d,%d @@\n",
		path, path, before, blobID(patched), path, path, start+1, end-start, start+1, end-start+len(added))
	writeLines(&diff, " ", lines[start:at])
	writeLines(&diff, "+", added)
	writeLines(&diff, " ", lines[at:end])
	return &ciaudit.WorkflowPatch{BlobSHA: before, StartLine: start + 1, EndLine: end, Diff: diff.String()}, nil
}

func writeLines(diff *strings.Builder, prefix string, lines []string) {
	for _, line := range lines {
		diff.WriteString(prefix + line)
		if !strings.HasSuffix(line, "\n") {
			diff.WriteString("\n\\ No newline at end of file\n")
		}
	}
}

func blobID(source []byte) string {
	blob := sha1.New() // #nosec G401 -- git blob IDs are SHA-1.
	fmt.Fprintf(blob, "blob %d\x00", len(source))
	blob.Write(source)
	return fmt.Sprintf("%x", blob.Sum(nil))
}

// stoppable are the commands of a workflow that gets a patch.
//
// A cancelled command can stop at any point. That is safe for the commands below:
// they compile, check or test, a failure or a timeout already stops them half
// way, and what an image build has not finished is thrown away. Other commands,
// such as make or npm scripts, do whatever a file in the repository says, and
// that file is not read here.
var stoppable = []string{
	"go build", "go vet", "go test", "gofmt -d", "actionlint", "staticcheck", "gosec", "govulncheck", "shellcheck",
	"sh -n", "bash -n", "node --test", "pytest", "python -m pytest", "docker build", "docker buildx build",
}

// safeToCancel accepts workflows where a newer run of the same pull request
// always replaces the older one and an interrupted run leaves nothing behind.
func safeToCancel(structure ciaudit.WorkflowStructure, source []byte) error {
	if structure.Concurrency != nil {
		return errors.New("the workflow already has a concurrency setting, which can be deliberate")
	}
	for _, job := range structure.Jobs {
		if job.Concurrency != nil {
			return errors.New("a job already has a concurrency setting, which can be deliberate")
		}
	}
	for _, trigger := range structure.Triggers {
		switch trigger {
		case "pull_request", "push", "merge_group", "schedule", "workflow_dispatch":
		default:
			return fmt.Errorf("the workflow also runs for %s, where another concurrency group can be needed", trigger)
		}
	}
	workflow, problems := actionlint.Parse(source)
	if len(problems) > 0 || workflow == nil {
		return errors.New("the workflow does not parse")
	}
	for _, event := range workflow.On {
		hook, ok := event.(*actionlint.WebhookEvent)
		if !ok || hook.EventName() != "pull_request" {
			continue
		}
		for _, kind := range hook.Types {
			if kind == nil || (kind.Value != "opened" && kind.Value != "synchronize" && kind.Value != "reopened") {
				return errors.New("the workflow runs for pull request activity that does not replace an earlier run")
			}
		}
	}
	classification, err := workflowparser.ClassifyWorkflow(source)
	if err != nil {
		return errors.New("the workflow does not parse")
	}
	if !classification.EligibleForSavings() {
		return errors.New("the workflow is not known to be free of side effects, so a cancelled run could leave work half done")
	}
	for _, job := range workflow.Jobs {
		for _, step := range job.Steps {
			run, ok := step.Exec.(*actionlint.ExecRun)
			if ok && !allStoppable(run.Run.Value) {
				return errors.New("a command runs a script that RunnerHub does not read, so a cancelled run could leave work half done")
			}
		}
	}
	return nil
}

func allStoppable(script string) bool {
	for line := range strings.Lines(script) {
		words := strings.Join(strings.Fields(line), " ") + " "
		if words == " " || words[0] == '#' {
			continue
		}
		if !slices.ContainsFunc(stoppable, func(command string) bool { return strings.HasPrefix(words, command+" ") }) {
			return false
		}
	}
	return true
}

// jobsLine returns the line number of the top-level jobs key in block style.
func jobsLine(source []byte) (int, error) {
	unusual := errors.New("the workflow file is not laid out in a way that a patch can extend safely")
	if strings.Contains(string(source), "\r") {
		return 0, unusual
	}
	var document yaml.Node
	if err := yaml.Unmarshal(source, &document); err != nil || len(document.Content) != 1 {
		return 0, unusual
	}
	root := document.Content[0]
	if root.Kind != yaml.MappingNode || root.Style&yaml.FlowStyle != 0 {
		return 0, unusual
	}
	for i := 0; i < len(root.Content); i += 2 {
		if key := root.Content[i]; key.Value == "jobs" && key.Column == 1 {
			lines := strings.Split(string(source), "\n")
			if key.Line >= 1 && key.Line <= len(lines) && strings.HasPrefix(lines[key.Line-1], "jobs:") {
				return key.Line, nil
			}
		}
	}
	return 0, unusual
}

// onlyAddsConcurrency parses the patched file again and compares everything but
// the new setting with the original.
func onlyAddsConcurrency(source, patched []byte) error {
	failed := errors.New("the patched workflow did not pass the check")
	workflow, problems := actionlint.Parse(patched)
	if len(problems) > 0 || workflow == nil || workflow.Concurrency == nil {
		return failed
	}
	var before, after, want map[string]any
	if yaml.Unmarshal(source, &before) != nil || yaml.Unmarshal(patched, &after) != nil ||
		yaml.Unmarshal([]byte(concurrencyBlock), &want) != nil {
		return failed
	}
	if !reflect.DeepEqual(after["concurrency"], want["concurrency"]) {
		return failed
	}
	delete(after, "concurrency")
	if !reflect.DeepEqual(before, after) {
		return failed
	}
	return nil
}
