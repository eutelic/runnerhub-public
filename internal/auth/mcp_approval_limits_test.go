package auth

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestWorkerApprovalPerDeviceCapDoesNotBlockOthers(t *testing.T) {
	s := NewWorkerApprovalStore()
	for i := 0; i < maxPendingWorkerApprovalsPerDevice; i++ {
		if _, err := s.Request("id-mcp:noisy", "mcp:noisy", "pool-a", fmt.Sprintf("org/repo%d", i), "", false); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	if _, err := s.Request("id-mcp:noisy", "mcp:noisy", "pool-a", "org/extra", "", false); !errors.Is(err, ErrWorkerApprovalDeviceLimit) {
		t.Fatalf("per-device cap not enforced: %v", err)
	}
	if _, err := s.Request("id-mcp:other", "mcp:other", "pool-a", "org/repo0", "", false); err != nil {
		t.Fatalf("one device blocked another: %v", err)
	}
}

func TestWorkerApprovalGlobalCapAndDedupe(t *testing.T) {
	s := NewWorkerApprovalStore()
	for i := 0; i < maxPendingWorkerApprovals; i++ {
		if _, err := s.Request(fmt.Sprintf("id-d%d", i), fmt.Sprintf("mcp:d%d", i), "pool-a", "org/repo", "", false); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	if _, err := s.Request("id-mcp:late", "mcp:late", "pool-a", "org/repo", "", false); !errors.Is(err, ErrWorkerApprovalLimit) {
		t.Fatalf("global cap not enforced: %v", err)
	}
	// An identical repeat from a device that already has it reuses the entry.
	first, err := s.Request("id-d0", "mcp:d0", "pool-a", "org/repo", "", false)
	if err != nil || len(s.ListPending()) != maxPendingWorkerApprovals {
		t.Fatalf("duplicate consumed a slot: %v", err)
	}
	again, _ := s.Request("id-d0", "mcp:d0", "pool-a", "org/repo", "", false)
	if first.ID != again.ID {
		t.Fatal("identical pending request was not reused")
	}
}

func TestWorkerApprovalGetPendingAndList(t *testing.T) {
	s := NewWorkerApprovalStore()
	app, _ := s.Request("id-mcp:d", "mcp:d", "pool-a", "org/repo", "ci.yml", true)
	got, ok := s.GetPending(app.ID)
	if !ok || got.Repository != "org/repo" || got.Workflow != "ci.yml" || !got.Public {
		t.Fatalf("GetPending = %+v %v", got, ok)
	}
	if _, err := s.Decide(app.ID, "approve"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.GetPending(app.ID); ok {
		t.Fatal("decided approval still pending")
	}
	if len(s.ListPending()) != 0 {
		t.Fatal("decided approval listed as pending")
	}
}

func TestWorkerApprovalRequestBoundsAndValidation(t *testing.T) {
	s := NewWorkerApprovalStore()
	tooLong := strings.Repeat("a", 257)
	for _, tc := range []struct {
		name, pool, repo, workflow string
	}{
		{"long pool", tooLong, "org/repo", "ci.yml"},
		{"long repo", "pool-a", tooLong, "ci.yml"},
		{"long workflow", "pool-a", "org/repo", tooLong},
		{"pool slash", "pool/a", "org/repo", "ci.yml"},
		{"pool control char", "pool\na", "org/repo", "ci.yml"},
		{"repo control char", "pool-a", "org/repo\x00", "ci.yml"},
		{"workflow control char", "pool-a", "org/repo", "ci\ryml"},
		{"invalid utf8", "pool-a", "org/\xffrepo", "ci.yml"},
	} {
		if _, err := s.Request("id-mcp:d", "mcp:d", tc.pool, tc.repo, tc.workflow, false); err == nil {
			t.Errorf("%s: expected validation error", tc.name)
		}
	}
	maxLen := strings.Repeat("a", 256)
	app, err := s.Request("id-mcp:d", "mcp:d", maxLen, maxLen, maxLen, false)
	if err != nil {
		t.Fatalf("256-byte fields rejected: %v", err)
	}
	if !ValidWorkerApprovalID(app.ID) {
		t.Fatalf("generated approval ID %q failed ValidWorkerApprovalID", app.ID)
	}
	for _, badID := range []string{"", "short", "../evil", "https://evil.test", strings.Repeat("a", 26), strings.Repeat("A", 25) + "!"} {
		if ValidWorkerApprovalID(badID) {
			t.Errorf("ValidWorkerApprovalID accepted %q", badID)
		}
	}
}

func TestWorkerApprovalOwnerIsUniqueIdentityNotDisplayName(t *testing.T) {
	s := NewWorkerApprovalStore()
	a, err := s.Request("grant-a", "mcp:same", "pool-a", "org/repo", "", false)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Request("grant-b", "mcp:same", "pool-a", "org/repo", "", false)
	if err != nil || a.ID == b.ID {
		t.Fatalf("same-named grants shared an approval: %v", err)
	}
	if _, _, ok := s.GetForOwner(a.ID, "grant-b"); ok {
		t.Fatal("grant-b read grant-a approval")
	}
	for i := 0; i < maxPendingWorkerApprovalsPerDevice-1; i++ {
		if _, err := s.Request("grant-a", "mcp:same", "pool-a", fmt.Sprintf("org/r%d", i), "", false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Request("grant-a", "mcp:same", "pool-a", "org/over", "", false); !errors.Is(err, ErrWorkerApprovalDeviceLimit) {
		t.Fatalf("cap = %v", err)
	}
	if _, err := s.Request("grant-b", "mcp:same", "pool-a", "org/ok", "", false); err != nil {
		t.Fatalf("grant-b shares grant-a's cap: %v", err)
	}
	if _, err := s.Request("", "mcp:same", "pool-a", "org/repo", "", false); err == nil {
		t.Fatal("empty owner accepted")
	}
	tok, err := s.IssueApproved("grant-a", "mcp:same", "pool-a", "org/consume", "", false)
	if err != nil {
		// grant-a is at its cap; use a fresh owner instead.
		tok, err = s.IssueApproved("grant-c", "mcp:same", "pool-a", "org/consume", "", false)
		if err != nil {
			t.Fatal(err)
		}
	}
	digest := WorkerStartRequestDigest("pool-a", "org/consume", "", false)
	if s.Consume(tok, "grant-b", "pool-a", digest) {
		t.Fatal("wrong grant consumed token")
	}
	if s.Consume(tok, "", "pool-a", digest) {
		t.Fatal("empty owner consumed token")
	}
}
