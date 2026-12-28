// Package system binds repoestablish to Git, gh and the Ply workspace. It
// reads no working directory and no environment variable of its own: every
// workspace operation runs with the explicit workspace as its working
// directory.
package system

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/adapter/process"
	"github.com/devdimensionlab/plybuild/internal/githubrepo"
	"github.com/devdimensionlab/plybuild/internal/gitrepo"
	"github.com/devdimensionlab/plybuild/internal/repoestablish"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
	"github.com/devdimensionlab/plybuild/internal/wrapperplan"
)

// PlanTemplate is the planning repository template below the user's home.
const PlanTemplate = ".agents/ply/templates/plan-repo"

// readmeMessage is the subject of the first commit of a new repository.
const readmeMessage = "Add README"

const (
	gitTimeout    = 30 * time.Second
	githubTimeout = 60 * time.Second
	defaultsLimit = 64 << 10
)

var (
	invalidClasses  = map[string]bool{string(workspace.ErrorProjectInvalidArguments): true, string(workspace.ErrorProjectNotFound): true, string(workspace.ErrorWorkInvalidArguments): true}
	defineConflicts = map[string]bool{string(workspace.ErrorProjectConflict): true, string(workspace.ErrorProjectStoreConflict): true, string(workspace.ErrorWorkIdentityConflict): true, string(workspace.ErrorWorkProjectConflict): true}
)

// hooks is a private, per-call test seam; production has none but the date.
type hooks struct {
	today func() string
}

// New returns the production dependencies of repoestablish.Run; planTemplate
// is the absolute planning repository template.
func New(runner process.Runner, planTemplate string) repoestablish.Dependencies {
	return newDependencies(runner, planTemplate, hooks{today: func() string { return time.Now().Format(time.DateOnly) }})
}

func newDependencies(runner process.Runner, planTemplate string, h hooks) repoestablish.Dependencies {
	plan := func(r repoestablish.Resolved) wrapperplan.Request {
		return planRequest(planTemplate, r.Wrapper, r.RepoName, r.Project, h.today())
	}
	return repoestablish.Dependencies{
		Prepare:  prepare,
		Covering: covering,
		Check: func(ctx context.Context, r repoestablish.Resolved) error {
			if err := check(ctx, r); err != nil || r.PlannedBy != "" {
				return err
			}
			return capability(wrapperplan.Check(plan(r)), wrapperplan.ErrInvalid, wrapperplan.ErrConflict)
		},
		Observe: func(ctx context.Context, dir string) (gitrepo.Repo, error) {
			ctx, cancel := context.WithTimeout(ctx, gitTimeout)
			defer cancel()
			repo, err := gitrepo.Observe(ctx, runner, dir)
			return repo, capability(err, gitrepo.ErrInvalid, gitrepo.ErrConflict)
		},
		Init: func(ctx context.Context, dir, branch string) (bool, error) {
			ctx, cancel := context.WithTimeout(ctx, gitTimeout)
			defer cancel()
			_, changed, err := gitrepo.EnsureInit(ctx, runner, dir, branch)
			return changed, capability(err, gitrepo.ErrInvalid, gitrepo.ErrConflict)
		},
		Commit: func(ctx context.Context, r repoestablish.Resolved) (bool, error) {
			ctx, cancel := context.WithTimeout(ctx, gitTimeout)
			defer cancel()
			return firstCommit(ctx, runner, r)
		},
		Plan: func(ctx context.Context, r repoestablish.Resolved) (bool, error) {
			return ensurePlan(ctx, runner, plan(r))
		},
		GitHub: func(ctx context.Context, owner, name string) (string, bool, error) {
			ctx, cancel := context.WithTimeout(ctx, githubTimeout)
			defer cancel()
			repo, changed, err := githubrepo.EnsurePrivate(ctx, runner, owner, name)
			return repo.SSHURL, changed, capability(err, githubrepo.ErrInvalid, githubrepo.ErrConflict)
		},
		Remote: func(ctx context.Context, dir, name, url string) (bool, error) {
			ctx, cancel := context.WithTimeout(ctx, gitTimeout)
			defer cancel()
			changed, err := gitrepo.EnsureRemote(ctx, runner, dir, name, url)
			return changed, capability(err, gitrepo.ErrInvalid, gitrepo.ErrConflict)
		},
		Define: func(ctx context.Context, r repoestablish.Resolved) (bool, error) {
			return define(ctx, runner, r)
		},
		SetWrapper: setWrapper,
		Companion:  addCompanion,
	}
}

// EnsurePlan creates or verifies the planning repository of repo in wrapper
// from planTemplate, filled in for project, as the plan step of ply repo create does.
func EnsurePlan(ctx context.Context, runner process.Runner, planTemplate, wrapper, repo, project string) (bool, error) {
	return ensurePlan(ctx, runner, planRequest(planTemplate, wrapper, repo, project, time.Now().Format(time.DateOnly)))
}

// VerifyPlanRoot requires the registered planning repository dir to be a
// directory, not a symlink, that is the root of a Git work tree.
func VerifyPlanRoot(ctx context.Context, runner process.Runner, dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return fail(repoestablish.ErrInvalid, "registered planning repository %s: %v", dir, err)
	}
	if !info.IsDir() {
		return fail(repoestablish.ErrInvalid, "%s is not the root of a Git work tree", dir)
	}
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	repo, err := gitrepo.Observe(ctx, runner, dir)
	if err != nil {
		return capability(err, gitrepo.ErrInvalid, gitrepo.ErrConflict)
	}
	if repo.State != gitrepo.Root {
		return fail(repoestablish.ErrInvalid, "%s is not the root of a Git work tree", dir)
	}
	return nil
}

func planRequest(planTemplate, wrapper, repo, project, date string) wrapperplan.Request {
	return wrapperplan.Request{Template: planTemplate, Wrapper: wrapper, Repo: repo, Project: project, Date: date, Branch: wrapperplan.DefaultBranch}
}

func ensurePlan(ctx context.Context, runner process.Runner, req wrapperplan.Request) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	changed, err := wrapperplan.Ensure(ctx, runner, req)
	return changed, capability(err, wrapperplan.ErrInvalid, wrapperplan.ErrConflict)
}

func firstCommit(ctx context.Context, runner process.Runner, r repoestablish.Resolved) (bool, error) {
	committed, err := gitrepo.HasCommit(ctx, runner, r.RepoDir)
	if err != nil || committed {
		return false, capability(err, gitrepo.ErrInvalid, gitrepo.ErrConflict)
	}
	files := []struct{ name, contents string }{
		{"README.md", "# " + r.RepoName + "\n"},
		{".gitignore", ".build/\n"},
	}
	names := make([]string, 0, len(files))
	for _, entry := range files {
		path := filepath.Join(r.RepoDir, entry.name)
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			_, err = file.WriteString(entry.contents)
			if closeErr := file.Close(); err == nil {
				err = closeErr
			}
		} else if errors.Is(err, os.ErrExist) {
			err = nil
		}
		if err != nil {
			return false, fail(repoestablish.ErrUnknown, "write %s: %v", path, err)
		}
		names = append(names, entry.name)
	}
	changed, err := gitrepo.EnsureInitialCommit(ctx, runner, r.RepoDir, r.Branch, readmeMessage, names)
	return changed, capability(err, gitrepo.ErrInvalid, gitrepo.ErrConflict)
}

// classified carries one repoestablish sentinel and the original error.
type classified struct{ kind, err error }

func (c classified) Error() string {
	if message := c.err.Error(); strings.HasPrefix(message, c.kind.Error()+":") {
		return message
	}
	return c.kind.Error() + ": " + c.err.Error()
}
func (c classified) Unwrap() []error { return []error{c.kind, c.err} }

func fail(kind error, format string, args ...interface{}) error {
	return fmt.Errorf("%w: %s", kind, fmt.Sprintf(format, args...))
}

// capability keeps a capability's invalid and conflict sentinels, which it
// returns only before its effect or after a readback showing none; anything
// else is unknown.
func capability(err, invalid, conflict error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, invalid):
		return classified{repoestablish.ErrInvalid, err}
	case errors.Is(err, conflict):
		return classified{repoestablish.ErrConflict, err}
	}
	return classified{repoestablish.ErrUnknown, err}
}

// classify maps the class of a workspace error: invalid classes and the given
// conflict classes arise only before writing; any other error is otherwise.
func classify(err error, conflicts map[string]bool, otherwise error) error {
	if err == nil {
		return nil
	}
	class := ""
	var project *workspace.ProjectError
	var work *workspace.WorkItemError
	if errors.As(err, &project) {
		class = string(project.Class)
	} else if errors.As(err, &work) {
		class = string(work.Class)
	}
	switch {
	case invalidClasses[class]:
		return classified{repoestablish.ErrInvalid, err}
	case conflicts[class]:
		return classified{repoestablish.ErrConflict, err}
	}
	return classified{otherwise, err}
}

// fixedCwdFiles answers Getwd with the explicit workspace, so that workspace
// operations never see the process working directory.
type fixedCwdFiles struct {
	workspace.FileSystem
	cwd string
}

func (f fixedCwdFiles) Getwd() (string, error) { return f.cwd, nil }

func fixedDependencies(root string) workspace.Dependencies {
	d := taskwork.SystemDependencies().Dependencies
	d.Files = fixedCwdFiles{d.Files, root}
	return d
}

// projectRoots resolves each defined Project's wrapper against the workspace
// root like the definitions reader does.
func projectRoots(root string) (map[string]string, error) {
	defs, _, err := workspacedef.Read(root)
	switch {
	case err != nil:
		return nil, fail(repoestablish.ErrInvalid, "read %s: %v", filepath.Join(root, workspacedef.File), err)
	case defs == nil:
		return nil, fail(repoestablish.ErrInvalid, "%s does not exist", filepath.Join(root, workspacedef.File))
	}
	roots := map[string]string{}
	for _, p := range defs.Projects {
		path := filepath.FromSlash(p.Wrapper)
		if !filepath.IsAbs(path) {
			path = filepath.Join(root, path)
		}
		roots[p.ID] = filepath.Clean(path)
	}
	return roots, nil
}

// ProjectAtRoot returns the one Project whose root is the physical cwd. No
// match and several matches are errors that ask for --project.
func ProjectAtRoot(workspaceRoot, cwd string) (string, error) {
	roots, err := projectRoots(workspaceRoot)
	if err != nil {
		return "", err
	}
	matches := []string{}
	for id, root := range roots {
		if root == cwd {
			matches = append(matches, id)
		}
	}
	if len(matches) != 1 {
		return "", fail(repoestablish.ErrInvalid, "%d defined Projects have root %s; run from a Project root or use --project", len(matches), cwd)
	}
	return matches[0], nil
}

func prepare(ctx context.Context, req repoestablish.Request) (repoestablish.ProjectSetup, error) {
	roots, err := projectRoots(req.Workspace)
	if err != nil {
		return repoestablish.ProjectSetup{}, err
	}
	root, ok := roots[req.Project]
	if !ok {
		return repoestablish.ProjectSetup{}, fail(repoestablish.ErrInvalid, "Project %s is not defined in %s", req.Project, workspacedef.File)
	}
	if physical, err := filepath.EvalSymlinks(root); err != nil || physical != root {
		return repoestablish.ProjectSetup{}, fail(repoestablish.ErrInvalid, "Project root %s must be an existing physical directory", root)
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return repoestablish.ProjectSetup{}, fail(repoestablish.ErrInvalid, "Project root %s must be a directory", root)
	}
	return readDefaults(root)
}

// PrepareProject resolves the physical root of a defined Project and reads
// its defaults exactly as repo create does.
func PrepareProject(workspaceRoot, project string) (repoestablish.ProjectSetup, error) {
	return prepare(context.Background(), repoestablish.Request{Workspace: workspaceRoot, Project: project})
}

// readDefaults reads the optional defaults file strictly: absent is empty
// defaults; anything present but not valid is invalid, never a fallback.
func readDefaults(root string) (repoestablish.ProjectSetup, error) {
	setup := repoestablish.ProjectSetup{Root: root}
	path := filepath.Join(root, repoestablish.DefaultsFile)
	invalid := func(reason string) (repoestablish.ProjectSetup, error) {
		return repoestablish.ProjectSetup{}, fail(repoestablish.ErrInvalid, "Project defaults %s %s", path, reason)
	}
	info, err := os.Lstat(path)
	switch {
	case os.IsNotExist(err):
		return setup, nil
	case err != nil:
		return invalid(fmt.Sprintf("cannot be inspected: %v", err))
	case !info.Mode().IsRegular():
		return invalid("must be a regular file, not a symlink")
	}
	file, err := os.Open(path)
	if err != nil {
		return invalid(fmt.Sprintf("cannot be read: %v", err))
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return invalid("changed while it was opened")
	}
	raw, err := io.ReadAll(io.LimitReader(file, defaultsLimit+1))
	switch {
	case err != nil:
		return invalid(fmt.Sprintf("cannot be read: %v", err))
	case len(raw) > defaultsLimit:
		return invalid("exceeds 64 KiB")
	}
	// Raw string fields keep an explicit null apart from an omitted key.
	var defaults struct {
		FormatVersion *int            `json:"format_version"`
		GitHubOwner   json.RawMessage `json:"github_owner"`
		Leaf          json.RawMessage `json:"leaf"`
		Branch        json.RawMessage `json:"branch"`
		Remote        json.RawMessage `json:"remote"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&defaults); err != nil {
		return invalid(fmt.Sprintf("is not valid: %v", err))
	}
	if err := decoder.Decode(&json.RawMessage{}); err != io.EOF {
		return invalid("must contain exactly one JSON value")
	}
	if defaults.FormatVersion == nil || *defaults.FormatVersion != 1 {
		return invalid("must have format_version 1")
	}
	for _, field := range []struct {
		name   string
		raw    json.RawMessage
		target *string
	}{{"github_owner", defaults.GitHubOwner, &setup.GitHubOwner}, {"leaf", defaults.Leaf, &setup.Leaf},
		{"branch", defaults.Branch, &setup.Branch}, {"remote", defaults.Remote, &setup.Remote}} {
		if len(field.raw) == 0 {
			continue
		}
		var value *string
		if err := json.Unmarshal(field.raw, &value); err != nil || value == nil || *value == "" {
			return invalid(field.name + " must be a nonempty string when present")
		}
		*field.target = *value
	}
	return setup, nil
}

// storedPath is the repository path as the definitions store it.
func storedPath(r repoestablish.Resolved) (string, error) {
	relative, err := filepath.Rel(r.Workspace, r.RepoDir)
	if err != nil {
		return "", fail(repoestablish.ErrInvalid, "repository %s is not inside workspace %s", r.RepoDir, r.Workspace)
	}
	return filepath.ToSlash(relative), nil
}

// covering is the sorted planning companions of r.Project that plan for
// r.RepoName: those registered for it and those registered for the whole
// Project.
func covering(ctx context.Context, r repoestablish.Resolved) ([]string, error) {
	defs, _, err := workspacedef.Read(r.Workspace)
	if err != nil || defs == nil {
		return nil, fail(repoestablish.ErrInvalid, "read %s: %v", workspacedef.File, err)
	}
	if r.PlannedByRepo != "" {
		companion, err := workspace.DefinitionPlanningCompanion(r.Workspace, defs, r.Project, r.PlannedByRepo)
		if err != nil {
			return nil, classify(err, defineConflicts, repoestablish.ErrInvalid)
		}
		return []string{workspace.ResolveDefinitionPath(r.Workspace, companion.Path)}, nil
	}
	var paths []string
	for _, p := range defs.Projects {
		for _, c := range p.Companions {
			if p.ID == r.Project && c.Role == string(workspace.CompanionPlanning) && c.Covers(r.RepoName) {
				paths = append(paths, workspace.ResolveDefinitionPath(r.Workspace, c.Path))
			}
		}
	}
	slices.Sort(paths)
	return paths, nil
}

// check reads tools, identifiers and definitions, with the wrapper of the
// repository and of its planning repository, without effect. A repository
// that is planned for by another companion has no planning repository to check.
func check(ctx context.Context, r repoestablish.Resolved) error {
	for _, tool := range []string{"git", "gh"} {
		if _, err := exec.LookPath(tool); err != nil {
			return fail(repoestablish.ErrInvalid, "%s is not available: %v", tool, err)
		}
	}
	d := fixedDependencies(r.Workspace)
	if _, err := workspace.ObserveRoot(d, r.Workspace); err != nil {
		return classify(err, defineConflicts, repoestablish.ErrInvalid)
	}
	if _, err := workspace.ParseProjectID(r.Project); err != nil {
		return classified{repoestablish.ErrInvalid, err}
	}
	if !gitrepo.ValidRemoteName(r.Remote) {
		return fail(repoestablish.ErrInvalid, "%q is not a valid remote name", r.Remote)
	}
	defs, _, err := workspacedef.Read(r.Workspace)
	if err != nil || defs == nil {
		return fail(repoestablish.ErrInvalid, "read %s: %v", workspacedef.File, err)
	}
	members := []repoestablish.Resolved{r}
	if r.PlannedBy == "" {
		members = append(members, repoestablish.PlanRepo(r))
	}
	required := []workspace.RepoID{}
	for _, member := range members {
		if err := checkMember(defs, member); err != nil {
			return err
		}
		required = append(required, workspace.RepoID(member.RepoName))
	}
	// A repository of this command that is already defined must be readable:
	// a rerun must not make a new repository on the path one has moved from.
	if err := workspace.CheckDefinitions(d, r.Workspace, required...); err != nil {
		return classify(err, defineConflicts, repoestablish.ErrInvalid)
	}
	// Another member without a readable directory keeps its registered path.
	_, repos, err := d.Projects.Snapshot(r.Workspace)
	if err != nil {
		return classify(err, defineConflicts, repoestablish.ErrInvalid)
	}
	for _, member := range members {
		if other, found := workspace.UnavailableMemberOnPath(d.Files, repos, member.RepoDir); found {
			return fail(repoestablish.ErrConflict, "%s overlaps the registered path %s of repository %s, which is %s", member.RepoDir, other.Locator, other.ID, other.Unavailable)
		}
	}
	for _, member := range members {
		for _, p := range defs.Projects {
			for _, repo := range p.Repos {
				if repo.ID == member.RepoName && repo.Wrapper != "" && workspace.ResolveDefinitionPath(r.Workspace, repo.Wrapper) != r.Wrapper {
					return fail(repoestablish.ErrConflict, "repository %s already has wrapper %s, not %s", member.RepoName, workspace.ResolveDefinitionPath(r.Workspace, repo.Wrapper), r.Wrapper)
				}
			}
		}
	}
	return nil
}

// checkMember checks the identifiers of repository r and adds it to defs as
// the define step would, to find a conflicting definition.
func checkMember(defs *workspacedef.Definitions, r repoestablish.Resolved) error {
	if _, err := workspace.ParseRepoID(r.RepoName); err != nil {
		return classified{repoestablish.ErrInvalid, err}
	}
	if !githubrepo.Valid(r.GitHubOwner, r.RepoName) {
		return fail(repoestablish.ErrInvalid, "%s/%s is not a valid GitHub owner and repository name", r.GitHubOwner, r.RepoName)
	}
	input := workspace.ProjectMetadataInput{Operation: workspace.ProjectRepoWrapperSet, ProjectID: workspace.ProjectID(r.Project),
		RepoID: workspace.RepoID(r.RepoName), Locator: r.Wrapper}
	if err := input.Validate(); err != nil {
		return classified{repoestablish.ErrInvalid, err}
	}
	stored, err := storedPath(r)
	if err != nil {
		return err
	}
	var defined *workspacedef.Error
	if _, err := workspacedef.AddRepo(defs, r.Project, r.RepoName, stored, "", r.Category); errors.As(err, &defined) && defined.Kind == workspacedef.KindConflict {
		return classified{repoestablish.ErrConflict, err}
	} else if err != nil {
		return classified{repoestablish.ErrInvalid, err}
	}
	return nil
}

// notStarted reports a context that ended before a workspace call; once
// started, such a call runs to completion.
func notStarted(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return classified{repoestablish.ErrInvalid, err}
	}
	return nil
}

func define(ctx context.Context, runner process.Runner, r repoestablish.Resolved) (bool, error) {
	if err := notStarted(ctx); err != nil {
		return false, err
	}
	stored, err := storedPath(r)
	if err != nil {
		return false, err
	}
	// The remote step has set the remote; its URL is recorded for ply repo clone.
	readCtx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	url, _, code, err := gitrepo.Read(readCtx, runner, r.RepoDir, "remote", "get-url", "--", r.Remote)
	if err != nil {
		return false, fail(repoestablish.ErrUnknown, "read remote %s of %s: exit %d: %v", r.Remote, r.RepoDir, code, err)
	}
	result, err := workspace.AddDefinitionRepo(fixedDependencies(r.Workspace), r.Project, r.RepoName, stored, strings.TrimSpace(string(url)), r.Category, r.PlannedByRepo)
	return result.Changed, classify(err, defineConflicts, repoestablish.ErrUnknown)
}

// addCompanion registers the planning repository r as the planning companion
// of repository repo of its Project; one that already covers repo is no change.
func addCompanion(ctx context.Context, r repoestablish.Resolved, repo string) (bool, error) {
	if err := notStarted(ctx); err != nil {
		return false, err
	}
	changed, err := workspace.AddPlanningCompanionAt(fixedDependencies(r.Workspace), r.Workspace, r.Project, r.RepoDir, repo)
	return changed, classify(err, defineConflicts, repoestablish.ErrUnknown)
}

// setWrapper sets the wrapper of the repository in the definitions only when
// it has none; another wrapper is a conflict.
func setWrapper(ctx context.Context, r repoestablish.Resolved) (bool, error) {
	if err := notStarted(ctx); err != nil {
		return false, err
	}
	changed, err := workspace.SetRepositoryWrapperAt(fixedDependencies(r.Workspace), r.Workspace, r.Project, r.RepoName, r.Wrapper)
	return changed, classify(err, defineConflicts, repoestablish.ErrUnknown)
}
