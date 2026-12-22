package cireconcile

import (
	"bytes"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"

	"github.com/eutelic/runnerhub/internal/ciaudit/workflowparser"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
)

var gitObjectID = regexp.MustCompile("^[0-9a-f]{40}$")
var repositoryPath = regexp.MustCompile("^[a-z0-9_.-]+/[a-z0-9_.-]+$")

func readEvidenceFile(root *os.Root, name string, limit int64) ([]byte, error) {
	if root == nil || !fs.ValidPath(name) {
		return nil, fs.ErrNotExist
	}
	// Inspect the file first so a FIFO or device cannot block reconciliation.
	info, err := root.Stat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errors.New("invalid or oversized CI evidence file")
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if int64(len(data)) > limit {
		return nil, errors.New("oversized CI evidence file")
	}
	return data, err
}

func localEvidenceRepository(repository string) bool {
	return fs.ValidPath(repository) && repositoryPath.MatchString(repository)
}

func localSnapshot(root *os.Root, run store.CIWorkflowRun) (*os.Root, error) {
	repository := normalizeRepository(run.Repository)
	// A pull_request run can have a head SHA different from the merge
	// commit checked out by the default checkout action.
	if root == nil || run.Event != "push" || !localEvidenceRepository(repository) || !gitObjectID.MatchString(run.HeadSHA) {
		return nil, fs.ErrNotExist
	}
	return root.OpenRoot(path.Join(repository, "commits", run.HeadSHA))
}

func classifyWithSnapshot(snapshot *os.Root, run store.CIWorkflowRun, source []byte) (workflowparser.WorkflowClassification, error) {
	local, err := readEvidenceFile(snapshot, run.Path, 1<<20)
	if err != nil || !bytes.Equal(local, source) {
		return workflowparser.ClassifyWorkflow(source)
	}
	return workflowparser.ClassifyWorkflowWithLocalActions(source, snapshotActionReader(snapshot))
}

func snapshotActionReader(snapshot *os.Root) workflowparser.LocalActionReader {
	return func(name string, limit int64) ([]byte, error) {
		return readEvidenceFile(snapshot, name, limit)
	}
}

func snapshotWorkflowFile(source []byte) githubrunner.RepositoryFile {
	// Git SHA-1 object IDs use a header containing the type and byte count.
	blob := sha1.New()
	fmt.Fprintf(blob, "blob %d\x00", len(source))
	blob.Write(source)
	return githubrunner.RepositoryFile{SHA: fmt.Sprintf("%x", blob.Sum(nil)), Content: source}
}
