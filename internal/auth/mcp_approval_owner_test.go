package auth

import "testing"

func TestValidWorkerApprovalOwnerRejectsPaddedIDs(t *testing.T) {
	for _, bad := range []string{"", " ", "  ", " id", "id ", "\tid"} {
		if validWorkerApprovalOwner(bad) {
			t.Fatalf("accepted %q", bad)
		}
	}
	if !validWorkerApprovalOwner("id-mcp:dev1") {
		t.Fatal("rejected valid id")
	}
}
