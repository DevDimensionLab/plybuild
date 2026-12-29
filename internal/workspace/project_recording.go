package workspace

import (
	"cmp"
	"encoding/json"
	"path/filepath"
	"slices"
)

// MarshalPipelineMap projects the fields used by the Pipeline drawing.
func MarshalPipelineMap(result ProjectResult) (json.RawMessage, error) {
	type repository struct {
		ID                RepoID           `json:"repo_id"`
		Unwrapped         bool             `json:"unwrapped"`
		Category          *string          `json:"category"`
		Parts             []partReadRecord `json:"parts"`
		UnderConstruction bool             `json:"under_construction"`
	}
	type companion struct {
		Role   CompanionRole `json:"role"`
		RepoID *RepoID       `json:"repo_id"`
		Repos  []RepoID      `json:"repos"`
	}
	// The live drawing flattens wrappers ordered by name and path, then
	// appends the unwrapped repositories. Within each, Project show orders by ID.
	ordered := slices.Clone(result.Repos)
	slices.SortStableFunc(ordered, func(a, b RepoRecord) int {
		if a.Wrapper == b.Wrapper {
			return cmp.Compare(a.ID, b.ID)
		}
		if a.Wrapper == "" {
			return 1
		}
		if b.Wrapper == "" {
			return -1
		}
		return cmp.Or(
			cmp.Compare(filepath.Base(a.Wrapper), filepath.Base(b.Wrapper)),
			cmp.Compare(a.Wrapper, b.Wrapper),
		)
	})
	repos := make([]repository, 0, len(ordered))
	for _, repo := range ordered {
		repos = append(repos, repository{repo.ID, repo.Wrapper == "", optional(repo.Category), partsRead(repo.Parts), repo.UnderConstruction})
	}
	p := result.Project
	companions := make([]companion, 0, len(p.Companions))
	for _, c := range sortedCompanions(p.Companions) {
		companions = append(companions, companion{c.Role, c.RepoID, c.Repos})
	}
	return json.Marshal(struct {
		ProjectID    ProjectID            `json:"project_id"`
		Name         string               `json:"name"`
		Repositories []repository         `json:"repositories"`
		Companions   []companion          `json:"companions"`
		Relations    []relationReadRecord `json:"relations"`
		Groups       []groupReadRecord    `json:"groups"`
		Externals    []externalReadRecord `json:"externals"`
	}{p.ID, p.Name, repos, companions, relationsRead(p.Relations), groupsRead(p.Groups), externalsRead(p.Externals)})
}
