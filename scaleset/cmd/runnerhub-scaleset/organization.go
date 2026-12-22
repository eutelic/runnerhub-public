package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/actions/scaleset"
)

// Organization listeners need the controller's verified, numeric group and
// repository policy. Never fall back to a name lookup, PAT or group 1.
func (c config) organizationRepositories() (map[string]bool, error) {
	u, err := url.Parse(c.RegistrationURL)
	if err != nil {
		return nil, errors.New("invalid GitHub registration URL")
	}
	owner := strings.Trim(u.Path, "/")
	if strings.Contains(owner, "/") && c.RunnerGroupID == 0 && len(c.AllowedRepositories) == 0 {
		return nil, nil // Repository listener.
	}
	if owner == "" || strings.Contains(owner, "/") || c.RunnerGroupID <= 0 || c.AppInstallationID <= 0 || len(c.AllowedRepositories) == 0 {
		return nil, errors.New("organization listeners require a managed runner group, installation and repository allowlist")
	}
	allowed := make(map[string]bool, len(c.AllowedRepositories))
	for _, name := range c.AllowedRepositories {
		org, repo, _ := strings.Cut(name, "/")
		if !strings.EqualFold(org, owner) || repo == "" || strings.Contains(repo, "/") {
			return nil, errors.New("invalid organization listener repository allowlist")
		}
		allowed[strings.ToLower(name)] = true
	}
	return allowed, nil
}

// Check all offers before acquiring any of them, including duplicate IDs.
// Counts alone carry no job identity. The verified GitHub group is also
// required for warm capacity and assignments after registration.
func (s *scaler) checkOrganizationJobs(msg *scaleset.RunnerScaleSetMessage) error {
	if s.allowedRepositories == nil {
		return nil
	}
	allowed := func(job scaleset.JobMessageBase) bool {
		return s.allowedRepositories[strings.ToLower(job.OwnerName+"/"+job.RepositoryName)]
	}
	for _, job := range msg.JobAvailableMessages {
		if job == nil || !allowed(job.JobMessageBase) {
			return errors.New("offered job has no allowlisted organization repository")
		}
	}
	for _, job := range msg.JobAssignedMessages {
		if job == nil || !allowed(job.JobMessageBase) {
			return errors.New("assigned job has no allowlisted organization repository")
		}
	}
	// Started and completed messages describe runners that already exist.
	// Rejecting them would wedge the session and skip cleanup, so surface
	// them for the operator instead.
	for _, job := range msg.JobStartedMessages {
		if job != nil && !allowed(job.JobMessageBase) {
			s.logger.Error("started job is outside the organization repository allowlist",
				"pool", s.hub.poolID, "runner", job.RunnerName, "repository", job.OwnerName+"/"+job.RepositoryName, "jobID", job.JobID)
		}
	}
	for _, job := range msg.JobCompletedMessages {
		if job != nil && !allowed(job.JobMessageBase) {
			s.logger.Error("completed job is outside the organization repository allowlist",
				"pool", s.hub.poolID, "runner", job.RunnerName, "repository", job.OwnerName+"/"+job.RepositoryName, "jobID", job.JobID)
		}
	}
	return nil
}

func (s *scaler) runnerName(nanos int64) string {
	prefix := "runnerhub-"
	if s.allowedRepositories != nil {
		prefix += s.hub.poolID + "."
	}
	return fmt.Sprintf("%s%d-%d", prefix, nanos, s.count())
}

// Do not resolve a verified group by its mutable name, even if that
// name is the SDK's special "default" alias for group 1.
func (c config) listenerGroupID(ctx context.Context, gh *scaleset.Client) (int, error) {
	if c.RunnerGroupID > 0 {
		return c.RunnerGroupID, nil
	}
	if c.RunnerGroup == scaleset.DefaultRunnerGroup {
		return 1, nil
	}
	group, err := gh.GetRunnerGroupByName(ctx, c.RunnerGroup)
	if err != nil {
		return 0, err
	}
	if group == nil || group.ID <= 0 {
		return 0, errors.New("GitHub did not return a runner group ID")
	}
	return group.ID, nil
}
