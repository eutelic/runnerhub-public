package core

import (
	"encoding/json"
	"maps"
	"testing"
)

func TestRepositoryIDs(t *testing.T) {
	// Pools saved by an older version, also after a rollback, have no IDs.
	var p RunnerPool
	if err := json.Unmarshal([]byte(`{"id":"p","scope":{"kind":"repository","owner":"Acme","repository":"App"}}`), &p); err != nil || p.RepositoryID("acme/app") != 0 {
		t.Fatalf("pool=%+v err=%v", p, err)
	}
	p.SetRepositoryID("Acme/App", 5)
	before := p
	if p.RepositoryID(" acme/APP") != 5 {
		t.Fatalf("IDs depend on letter case: %v", p.GitHubRepositoryIDs)
	}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var again RunnerPool
	if err := json.Unmarshal(b, &again); err != nil || !maps.Equal(again.GitHubRepositoryIDs, p.GitHubRepositoryIDs) {
		t.Fatalf("round trip: %s %v", b, err)
	}

	p.Scope.Repository = "new"
	if p.RepositoryID("acme/new") != 0 {
		t.Fatal("the ID of the old name applies to another one")
	}
	p.SetRepositoryID("acme/new", 6)
	if !maps.Equal(p.GitHubRepositoryIDs, map[string]int64{"acme/new": 6}) || before.RepositoryID("acme/app") != 5 {
		t.Fatalf("ids=%v copy=%v", p.GitHubRepositoryIDs, before.GitHubRepositoryIDs)
	}
	if p.SetRepositoryID("acme/new", 0); p.GitHubRepositoryIDs != nil {
		t.Fatalf("ids=%v", p.GitHubRepositoryIDs)
	}
}
