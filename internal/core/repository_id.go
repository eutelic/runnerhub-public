package core

import (
	"maps"
	"strings"
)

// Repositories lists the owner/name of every repository the pool serves.
func (p RunnerPool) Repositories() []string {
	if p.Scope.Kind == ScopeOrganization {
		return p.AllowedRepositories
	}
	return []string{p.Scope.Owner + "/" + p.Scope.Repository}
}

func repositoryKey(name string) string { return strings.ToLower(strings.TrimSpace(name)) }

// RepositoryID returns GitHub's ID of a repository of this pool, or 0 if it was
// never recorded.
func (p RunnerPool) RepositoryID(name string) int64 {
	return p.GitHubRepositoryIDs[repositoryKey(name)]
}

// SetRepositoryID records an ID and drops those of names the pool no longer
// serves. It never changes the map in place, because copies of a pool share it.
func (p *RunnerPool) SetRepositoryID(name string, id int64) {
	served := map[string]bool{}
	for _, repository := range p.Repositories() {
		served[repositoryKey(repository)] = true
	}
	ids := maps.Clone(p.GitHubRepositoryIDs)
	if ids == nil {
		ids = map[string]int64{}
	}
	ids[repositoryKey(name)] = id
	maps.DeleteFunc(ids, func(key string, id int64) bool { return id == 0 || !served[key] })
	if len(ids) == 0 {
		ids = nil
	}
	p.GitHubRepositoryIDs = ids
}
