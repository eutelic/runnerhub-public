package main

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/actions/scaleset"
)

func TestOrganizationListenerPinsGroupAndRequiresVerifiedConfig(t *testing.T) {
	remote := managedConfig{
		PoolID: "pool-one", Name: "ci", RegistrationURL: "https://github.com/acme",
		AppInstallationID: 7, RunnerGroupID: 42, RunnerGroup: "default", AllowedRepositories: []string{"ACME/App"},
	}
	c := configFromManaged(config{PAT: "unused"}, remote)
	allowed, err := c.organizationRepositories()
	if err != nil || !allowed["acme/app"] || c.RunnerGroupID != 42 || c.PAT != "" {
		t.Fatalf("unexpected organization listener group=%d allowed=%v err=%v", c.RunnerGroupID, allowed, err)
	}
	if id, err := c.listenerGroupID(t.Context(), nil); err != nil || id != 42 {
		t.Fatalf("group resolved to %d, err=%v", id, err)
	}
	s := &scaler{allowedRepositories: allowed, hub: runnerHubClient{poolID: c.PoolID}}
	if got := s.runnerName(1); got != "runnerhub-pool-one.1-0" {
		t.Fatalf("runner name %q", got)
	}
	renamed := remote
	renamed.RunnerGroup = "new group"
	if renamed.scaleSetIdentity() != remote.scaleSetIdentity() {
		t.Fatal("renaming the group allowed a second session")
	}
	for _, change := range []func(*config){
		func(c *config) { c.AllowedRepositories = nil },
		func(c *config) { c.AllowedRepositories = []string{"other/app"} },
		func(c *config) { c.RunnerGroupID = 0 },
		func(c *config) { c.AppInstallationID = 0 },
	} {
		bad := c
		change(&bad)
		if _, err := bad.organizationRepositories(); err == nil {
			t.Fatal("unsafe organization listener configured")
		}
	}
}

func TestOrganizationListenerChecksEntireDeliveryBeforeAcquisition(t *testing.T) {
	good := scaleset.JobMessageBase{RunnerRequestID: 23, OwnerName: "ACME", RepositoryName: "App"}
	for _, tc := range []struct {
		owner, repo string
		allowed     bool
	}{
		{"acme", "app", true}, {"acme", "other", false}, {"other", "app", false}, {"", "", false},
	} {
		jobs := &recordingJobAcquirer{}
		s := &scaler{allowedRepositories: map[string]bool{"acme/app": true}, jobs: jobs}
		second := scaleset.JobMessageBase{RunnerRequestID: 23, OwnerName: tc.owner, RepositoryName: tc.repo}
		msg := &scaleset.RunnerScaleSetMessage{
			JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: good}, {JobMessageBase: second}},
		}
		err := s.Scale(t.Context(), msg)
		if (err == nil) != tc.allowed || (jobs.calls > 0) != tc.allowed {
			t.Errorf("%s/%s: acquired=%d err=%v", tc.owner, tc.repo, jobs.calls, err)
		}
		msg.JobAvailableMessages = nil
		msg.JobAssignedMessages = []*scaleset.JobAssigned{{JobMessageBase: second}}
		if err := s.Scale(t.Context(), msg); (err == nil) != tc.allowed {
			t.Errorf("assignment %s/%s err=%v", tc.owner, tc.repo, err)
		}
	}
}

func TestOrganizationListenerReportsButKeepsUnexpectedRunnerLifecycleMessages(t *testing.T) {
	var logs strings.Builder
	s := &scaler{allowedRepositories: map[string]bool{"acme/app": true},
		logger: slog.New(slog.NewTextHandler(&logs, nil))}
	other := scaleset.JobMessageBase{OwnerName: "acme", RepositoryName: "other", JobID: "j1"}
	msg := &scaleset.RunnerScaleSetMessage{
		JobStartedMessages:   []*scaleset.JobStarted{{RunnerName: "r1", JobMessageBase: other}},
		JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: "r1", JobMessageBase: other}},
	}
	if err := s.checkOrganizationJobs(msg); err != nil {
		t.Fatalf("lifecycle messages for existing runners must not wedge the session: %v", err)
	}
	if got := strings.Count(logs.String(), "outside the organization repository allowlist"); got != 2 {
		t.Fatalf("logged %d allowlist warnings, want 2:\n%s", got, logs.String())
	}
}
