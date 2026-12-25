package workspace

import (
	"encoding/json"
	"sort"

	"github.com/devdimensionlab/plybuild/internal/githubrepo"
)

const (
	ProjectListReadbackKind = "WorkspaceProjectListReadback@1"
	ProjectReadbackKind     = "WorkspaceProjectReadback@1"
	CoreReadSchemaVersion   = 1
)

type CoreReadWorkspace struct {
	Root string `json:"root"`
}
type projectReadScope struct {
	ProjectID *ProjectID `json:"project_id"`
}
type projectReadRecord struct {
	ID         ProjectID          `json:"project_id"`
	Name       string             `json:"name"`
	Wrapper    string             `json:"wrapper"`
	RepoCount  int                `json:"repo_count"`
	Companions []ProjectCompanion `json:"companions"`
}
type repositoryReadRecord struct {
	ID           RepoID           `json:"repo_id"`
	Status       string           `json:"status"`
	Diagnostic   *string          `json:"diagnostic"`
	Locator      string           `json:"locator"`
	GitCommonDir *string          `json:"git_common_dir"`
	Wrapper      *string          `json:"wrapper"`
	Remote       *string          `json:"remote"`
	GitHubURL    *string          `json:"github_url"`
	Category     *string          `json:"category"`
	Parts        []partReadRecord `json:"parts"`
}

type partReadRecord struct {
	Path     string `json:"path"`
	Category string `json:"category"`
}

// nodeReadRecord is a repository, or its part Path; Path is null for the
// repository itself.
type nodeReadRecord struct {
	Repo RepoID  `json:"repo"`
	Path *string `json:"path"`
}

type relationReadRecord struct {
	Type string         `json:"type"`
	From nodeReadRecord `json:"from"`
	To   nodeReadRecord `json:"to"`
}

// relationsRead is relations as project show gives them; never nil.
func relationsRead(relations []ProjectRelation) []relationReadRecord {
	node := func(n ProjectNode) nodeReadRecord {
		if n.Path == "" {
			return nodeReadRecord{Repo: n.Repo}
		}
		return nodeReadRecord{n.Repo, &n.Path}
	}
	out := make([]relationReadRecord, 0, len(relations))
	for _, r := range relations {
		out = append(out, relationReadRecord{r.Type, node(r.From), node(r.To)})
	}
	return out
}

// repositoryPresent is the status of a resolved member in a Project readback;
// an unavailable member has its RepoAvailability, a diagnostic and no Git
// common directory.
const repositoryPresent = "present"

func projectRead(p ProjectRecord) projectReadRecord {
	return projectReadRecord{p.ID, p.Name, p.Wrapper, len(p.RepoIDs), sortedCompanions(p.Companions)}
}

func MarshalProjectList(result ProjectListResult) ([]byte, error) {
	projects := make([]projectReadRecord, 0, len(result.Projects))
	for _, p := range result.Projects {
		projects = append(projects, projectRead(p))
	}
	sort.Slice(projects, func(i, j int) bool { return projects[i].ID < projects[j].ID })
	return json.Marshal(struct {
		Kind           string              `json:"kind"`
		SchemaVersion  int                 `json:"schema_version"`
		Workspace      CoreReadWorkspace   `json:"workspace"`
		Scope          projectReadScope    `json:"scope"`
		RegistrySHA256 *string             `json:"registry_sha256"`
		Projects       []projectReadRecord `json:"projects"`
	}{ProjectListReadbackKind, CoreReadSchemaVersion, CoreReadWorkspace{result.Workspace}, projectReadScope{}, result.RegistrySHA256, projects})
}

func MarshalProject(result ProjectResult) ([]byte, error) {
	return json.Marshal(projectReadback(result))
}

// MarshalProjectMetadataMutation is project show with whether the change
// changed ply-workspace.json.
func MarshalProjectMetadataMutation(result ProjectMetadataMutation) ([]byte, error) {
	return json.Marshal(struct {
		projectReadbackRecord
		Changed bool `json:"changed"`
	}{projectReadback(result.ProjectResult), result.Changed})
}

// MarshalProjectPartRemoval is MarshalProjectMetadataMutation with the
// relations the removal took with it, as project show gives relations.
func MarshalProjectPartRemoval(result ProjectPartRemoval) ([]byte, error) {
	return json.Marshal(struct {
		projectReadbackRecord
		Changed bool                 `json:"changed"`
		Removed []relationReadRecord `json:"removed_relations"`
	}{projectReadback(result.ProjectResult), result.Changed, relationsRead(result.Relations)})
}

type projectReadbackRecord struct {
	Kind          string                 `json:"kind"`
	SchemaVersion int                    `json:"schema_version"`
	Workspace     CoreReadWorkspace      `json:"workspace"`
	Scope         projectReadScope       `json:"scope"`
	Project       projectReadRecord      `json:"project"`
	Repositories  []repositoryReadRecord `json:"repositories"`
	Relations     []relationReadRecord   `json:"relations"`
}

func projectReadback(result ProjectResult) projectReadbackRecord {
	repos := make([]repositoryReadRecord, 0, len(result.Repos))
	for _, r := range result.Repos {
		var remote, githubURL *string
		if r.Remote != "" {
			remote = &r.Remote
		}
		if owner, name, ok := githubrepo.FromRemote(r.Remote); ok {
			url := "https://github.com/" + owner + "/" + name
			githubURL = &url
		}
		var wrapper *string
		if r.Wrapper != "" {
			wrapper = &r.Wrapper
		}
		status, diagnostic, commonDir := repositoryPresent, (*string)(nil), &r.GitCommonDir
		if r.Unavailable != "" {
			status, diagnostic, commonDir = string(r.Unavailable), &r.Diagnostic, nil
		}
		var category *string
		if r.Category != "" {
			category = &r.Category
		}
		parts := make([]partReadRecord, 0, len(r.Parts))
		for _, part := range r.Parts {
			parts = append(parts, partReadRecord(part))
		}
		repos = append(repos, repositoryReadRecord{r.ID, status, diagnostic, r.Locator, commonDir, wrapper, remote, githubURL, category, parts})
	}
	sort.Slice(repos, func(i, j int) bool { return repos[i].ID < repos[j].ID })
	return projectReadbackRecord{ProjectReadbackKind, CoreReadSchemaVersion, CoreReadWorkspace{result.Workspace}, projectReadScope{&result.Project.ID}, projectRead(result.Project), repos, relationsRead(result.Project.Relations)}
}
