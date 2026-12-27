package cireconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/ciaudit/dockergraph"
	"github.com/eutelic/runnerhub/internal/ciaudit/godeps"
	"github.com/eutelic/runnerhub/internal/ciaudit/nxdeps"
	"github.com/eutelic/runnerhub/internal/ciaudit/workflowparser"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

var ociDigest = regexp.MustCompile("^sha256:[0-9a-f]{64}$")

// Only operator-verified evidence belongs in this directory. In particular,
// the analyzer never reads a receipt directly from a workflow or its artifacts.
type optimizerReceipt struct {
	Version     int                            `json:"version"`
	HeadSHA     string                         `json:"headSha"`
	Replaceable bool                           `json:"replaceable"`
	Dependency  *dependencyReceipt             `json:"dependency"`
	Artifact    *ciaudit.ArtifactBuildEvidence `json:"artifact"`
}

type dependencyReceipt struct {
	Kind          string   `json:"kind"`
	Target        string   `json:"target"`
	BaseSHA       string   `json:"baseSha"`
	ChangedPaths  []string `json:"changedPaths"`
	SharedInputs  []string `json:"sharedInputs"`
	GraphComplete bool     `json:"graphComplete"`
	ModuleRoot    string   `json:"moduleRoot"`
	BaseGraph     string   `json:"baseGraph"`
	HeadGraph     string   `json:"headGraph"`
}

func readOptimizerReceipt(root *os.Root, job ciaudit.JobExecution, run store.CIWorkflowRun) optimizerReceipt {
	repository := normalizeRepository(job.Repository)
	jobID, err := strconv.ParseInt(job.GitHubJobID, 10, 64)
	if !localEvidenceRepository(repository) || err != nil || jobID <= 0 || !gitObjectID.MatchString(run.HeadSHA) {
		return optimizerReceipt{}
	}
	name := fmt.Sprintf("%s/jobs/%d/%d/%d.json", repository, run.RunID, run.Attempt, jobID)
	data, err := readEvidenceFile(root, name, 8<<20)
	if err != nil {
		return optimizerReceipt{}
	}
	var receipt optimizerReceipt
	if json.Unmarshal(data, &receipt) != nil || receipt.Version != 1 || receipt.HeadSHA != run.HeadSHA {
		return optimizerReceipt{}
	}
	return receipt
}

func dependencyAnalysis(job ciaudit.JobExecution, run store.CIWorkflowRun, evidence *dependencyReceipt) (ciaudit.Finding, core.CIOptimizerCoverage) {
	if evidence == nil || !evidence.GraphComplete || strings.TrimSpace(evidence.Target) == "" ||
		!gitObjectID.MatchString(evidence.BaseSHA) || evidence.BaseSHA == run.HeadSHA || evidence.ChangedPaths == nil {
		return ciaudit.Finding{}, 0
	}
	for _, paths := range [][]string{evidence.ChangedPaths, evidence.SharedInputs} {
		for _, name := range paths {
			if !fs.ValidPath(name) || name == "." || strings.TrimSpace(name) != name || strings.Contains(name, "\\") {
				return ciaudit.Finding{}, 0
			}
		}
	}

	baseAffected, kind := dependencyGraphImpact(evidence, evidence.BaseGraph)
	headAffected, headKind := dependencyGraphImpact(evidence, evidence.HeadGraph)
	if kind == 0 || headKind != kind {
		return ciaudit.Finding{}, 0
	}
	if baseAffected || headAffected || sharedInputChanged(run.Path, evidence) ||
		(kind == core.CIOptimizerDocker && evidence.BaseGraph != evidence.HeadGraph) {
		return ciaudit.Finding{}, kind
	}

	changed := slices.Clone(evidence.ChangedPaths)
	slices.Sort(changed)
	changed = slices.Compact(changed)
	proof := fmt.Sprintf("%s graphs at %s and %s exclude the target across all %d changed paths",
		evidence.Kind, evidence.BaseSHA, run.HeadSHA, len(changed))
	finding, _ := ciaudit.DependencyUnaffectedFinding(job, evidence.Target, changed, proof)
	return finding, kind
}

func dependencyGraphImpact(evidence *dependencyReceipt, raw string) (bool, core.CIOptimizerCoverage) {
	switch evidence.Kind {
	case "go":
		graph, err := godeps.ParseTarget(evidence.ModuleRoot, evidence.Target, strings.NewReader(raw))
		if err == nil {
			return graph.Affected(evidence.ChangedPaths)[evidence.Target], core.CIOptimizerGo
		}
	case "nx":
		graph, err := nxdeps.Parse([]byte(raw))
		if err == nil && graph.HasProject(evidence.Target) {
			affected, unknown := graph.AffectedProjects(evidence.ChangedPaths)
			if len(unknown) == 0 {
				return slices.Contains(affected, evidence.Target), core.CIOptimizerNx
			}
		}
	case "docker":
		graph, err := dockergraph.ParseRestricted(raw)
		if err == nil {
			affected, err := graph.AffectedTargets(evidence.ChangedPaths, evidence.Target)
			if err == nil {
				return affected[evidence.Target], core.CIOptimizerDocker
			}
		}
	}
	return false, 0
}

func sharedInputChanged(workflowPath string, evidence *dependencyReceipt) bool {
	for _, changed := range evidence.ChangedPaths {
		if changed == workflowPath || strings.HasPrefix(changed, ".github/") {
			return true
		}
		switch path.Base(changed) {
		case "go.mod", "go.sum", "go.work", "go.work.sum", "nx.json", ".dockerignore":
			return true
		case "package.json", "package-lock.json", "npm-shrinkwrap.json", "yarn.lock",
			"pnpm-lock.yaml", "pnpm-workspace.yaml", "bun.lock", "bun.lockb",
			".npmrc", ".yarnrc.yml", ".nxignore", "workspace.json", "angular.json",
			"project.json", "tsconfig.base.json", "tsconfig.json":
			// Nx workspace inputs can affect projects outside the owning
			// project's reverse dependency graph, even in nested workspaces.
			if evidence.Kind == "nx" {
				return true
			}
		}
		for _, input := range evidence.SharedInputs {
			if changed == input || strings.HasPrefix(changed, input+"/") {
				return true
			}
		}
	}
	return false
}

type priorArtifact struct {
	jobID string
	build ciaudit.ArtifactBuildEvidence
}

func artifactAnalysis(job ciaudit.JobExecution, artifact *ciaudit.ArtifactBuildEvidence, prior map[string]priorArtifact) (ciaudit.Finding, core.CIOptimizerCoverage) {
	if artifact == nil || !ociDigest.MatchString(artifact.ArtifactDigest) {
		return ciaudit.Finding{}, 0
	}
	key, err := artifact.Key()
	if err != nil {
		return ciaudit.Finding{}, 0
	}
	lookup := normalizeRepository(job.Repository) + ":" + key + ":" + artifact.ArtifactDigest
	current := *artifact
	current.CompletedAt = job.CompletedAt
	previous, exists := prior[lookup]
	if !exists {
		prior[lookup] = priorArtifact{jobID: job.GitHubJobID, build: current}
	}
	if !exists || previous.jobID == job.GitHubJobID {
		return ciaudit.Finding{}, core.CIOptimizerArtifact
	}
	finding, ok := ciaudit.DuplicateArtifactBuildFinding(job, current, previous.build)
	if !ok {
		return ciaudit.Finding{}, core.CIOptimizerArtifact
	}
	finding.Evidence = append(finding.Evidence, "matched digest and build identity against one earlier verified execution (GitHub job "+previous.jobID+")")
	return finding, core.CIOptimizerArtifact
}

func persistOptimizerFindings(ctx context.Context, root *os.Root, metadata store.CIMetadataStore, findings store.CIFindingStore,
	workers []core.Worker, runs map[string]store.CIWorkflowRun, classifications map[string]workflowparser.WorkflowClassification) error {
	// Workers arrive in completion order, so the first artifact for a given
	// semantic key and digest offers the longest available comparison history.
	prior := map[string]priorArtifact{}
	updated := map[string]bool{}
	// Persist the actual decision, never infer safety from an identity exclusion.
	for key, c := range classifications {
		run := runs[key]
		if run.ClassificationVersion == ciaudit.AnalyzerVersion && reflect.DeepEqual(run.Classification, &c) {
			continue
		}
		run.Classification = &c
		run.ClassificationVersion = ciaudit.AnalyzerVersion
		runs[key] = run
		updated[key] = true
	}
	var errs []error
	for _, worker := range workers {
		key := runIdentityKey(worker.Repository, worker.WorkflowRunID, worker.WorkflowRunAttempt)
		run, ok := runs[key]
		c := classifications[key]
		if !ok || root == nil || !core.ExplicitSuccess(worker.JobResult) {
			continue
		}
		job, ok := ciaudit.ExecutionFromWorker(worker)
		if !ok {
			continue
		}
		receipt := readOptimizerReceipt(root, job, run)
		if !receipt.Replaceable || !c.EligibleForSavings() || worker.StartedAtEstimated {
			// A job that must run, such as an image publication, or whose
			// runtime is only estimated can still be the earlier build that a
			// later replaceable job duplicates.
			artifactAnalysis(job, receipt.Artifact, prior)
			continue
		}
		dependency, dependencyCoverage := dependencyAnalysis(job, run, receipt.Dependency)
		artifact, artifactCoverage := artifactAnalysis(job, receipt.Artifact, prior)
		coverage := dependencyCoverage | artifactCoverage
		if err := persistOptimizerJobFindings(ctx, findings, run.Repository, dependency, artifact); err != nil {
			errs = append(errs, err)
			continue
		}
		if coverage == 0 || run.OptimizerCoverage[job.ID]&coverage == coverage {
			continue
		}
		if run.OptimizerCoverage == nil {
			run.OptimizerCoverage = make(map[string]core.CIOptimizerCoverage)
		}
		run.OptimizerCoverage[job.ID] |= coverage
		runs[key] = run
		updated[key] = true
	}
	for key := range updated {
		if err := metadata.UpsertCIWorkflowRun(ctx, runs[key]); err != nil {
			errs = append(errs, fmt.Errorf("persist optimizer coverage for %s: %w", key, err))
		}
	}
	return errors.Join(errs...)
}

func persistOptimizerJobFindings(ctx context.Context, store store.CIFindingStore, repository string, findings ...ciaudit.Finding) error {
	var errs []error
	for _, finding := range findings {
		if finding.DetectorID != "" {
			errs = append(errs, store.UpsertCIFinding(ctx, repository, finding))
		}
	}
	return errors.Join(errs...)
}
