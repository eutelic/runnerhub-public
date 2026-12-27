package cireconcile

import (
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestReconcilerStoresPatchOnlyForTheReportedBlob(t *testing.T) {
	const source = "on: pull_request\njobs:\n  test:\n    runs-on: runnerhub\n    steps:\n" +
		"      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1\n      - run: go test ./...\n"
	file := snapshotWorkflowFile([]byte(source))
	for _, tc := range []struct {
		name, sha string
		want      bool
	}{{"same blob", file.SHA, true}, {"other blob", "0123456789012345678901234567890123456789", false}} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			now := time.Now().UTC()
			run := store.CIWorkflowRun{Repository: "acme/app", RunID: 1, Attempt: 1, Event: "pull_request", HeadSHA: "head",
				Path: ".github/workflows/ci.yml", CreatedAt: now.Add(-time.Hour)}
			runs := map[string]store.CIWorkflowRun{runIdentityKey(run.Repository, 1, 1): run}
			files := map[string]githubrunner.RepositoryFile{"acme/app:head:" + run.Path: {SHA: tc.sha, Content: []byte(source)}}
			if err := persistWorkflowStructures(t.Context(), st, runs, files); err != nil {
				t.Fatal(err)
			}
			stored, err := st.ListCIWorkflowRuns(t.Context(), run.Repository, now.Add(-2*time.Hour), now)
			if err != nil || len(stored) != 1 || stored[0].WorkflowStructure == nil || len(stored[0].WorkflowStructure.Advisories) != 1 {
				t.Fatalf("stored = %+v, %v", stored, err)
			}
			advisory := stored[0].WorkflowStructure.Advisories[0]
			if (advisory.Patch != nil) != tc.want || (advisory.PatchUnavailable == "") != tc.want {
				t.Fatalf("advisory = %+v", advisory)
			}
		})
	}
}
