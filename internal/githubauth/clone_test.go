package githubauth

import (
	"encoding/json"
	"testing"
)

// The dashboard lists are sent to the browser as these clones.
func TestEmptyDiscoveryListsAreSentAsArrays(t *testing.T) {
	for _, list := range []any{cloneInstallations(nil), cloneRepositories(nil)} {
		if body, err := json.Marshal(list); err != nil || string(body) != "[]" {
			t.Fatalf("body=%s err=%v", body, err)
		}
	}
}
