package ciaudit

// WorkflowPatch is a change to one workflow file for a person to review.
// RunnerHub never applies it.
type WorkflowPatch struct {
	// BlobSHA is the git blob ID of the exact file that was analyzed and that
	// the diff applies to.
	BlobSHA string `json:"blobSha"`
	// StartLine and EndLine are the lines of that file that the diff covers.
	StartLine int    `json:"startLine"`
	EndLine   int    `json:"endLine"`
	Diff      string `json:"diff"`
}
