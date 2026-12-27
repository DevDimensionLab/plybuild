package gitrepo

import (
	"bytes"
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/adapter/process"
)

// WorkspaceGit is the Git state of the workspace repository as Git knows it
// locally: nothing is fetched and nothing is written.
type WorkspaceGit struct {
	// Name is the repository name of origin, or the directory name.
	Name      string
	OriginURL *string
	// Branch is nil on a detached HEAD.
	Branch *string
	// Changes counts the changed, new and deleted files Git tracks or does
	// not ignore, one line each of git status --porcelain
	// --untracked-files=all: each new file counts, also in a new directory.
	Changes int
	// Ahead and Behind count commits against the upstream as the last fetch
	// knows it; nil without an upstream.
	Ahead, Behind *int
	// LastCommitAt is the committer time of HEAD, nil without a commit.
	LastCommitAt *time.Time
}

// ReadWorkspace reads the Git state of the repository whose root is dir,
// with read-only Git commands that take no optional locks and fetch nothing
// (see readLocal). Git may still freshen the time of a split index's shared
// index file while it reads it.
func ReadWorkspace(ctx context.Context, runner process.Runner, dir string) (WorkspaceGit, error) {
	repo, err := Observe(ctx, runner, dir)
	if err != nil {
		return WorkspaceGit{}, err
	}
	if repo.State != Root {
		return WorkspaceGit{}, fail(ErrConflict, "workspace must be a Git repository root")
	}
	status, stderr, code, err := readLocal(ctx, runner, dir, "status", "--porcelain=v2", "--branch", "--ahead-behind", "--untracked-files=all", "-z")
	if err != nil {
		if missingObjects(stderr) && partialClone(ctx, runner, dir) {
			return WorkspaceGit{}, fail(ErrConflict, "the workspace repository is a partial clone and git status needs objects that are not local; Ply does not fetch them")
		}
		if detail := strings.TrimSpace(stderr); detail != "" && ctx.Err() == nil {
			return WorkspaceGit{}, fail(ErrUnknown, "git status: exit %d: %s", code, detail)
		}
		return WorkspaceGit{}, failed(ctx, "git status", code)
	}
	result := WorkspaceGit{Name: filepath.Base(dir)}
	initial := parseWorkspaceStatus(status, &result)
	// The URL Git itself uses for origin; exit 2 says there is no origin.
	origin, _, code, err := readLocal(ctx, runner, dir, "remote", "get-url", "origin")
	switch {
	case err == nil:
		url := strings.TrimSpace(string(origin))
		result.OriginURL = &url
		if name := repositoryName(url); name != "" {
			result.Name = name
		}
	case code != 2 || ctx.Err() != nil:
		return WorkspaceGit{}, failed(ctx, "git remote get-url origin", code)
	}
	if initial {
		return result, nil
	}
	at, _, code, err := readLocal(ctx, runner, dir, "log", "-1", "--format=%cI", "HEAD")
	if err != nil {
		return WorkspaceGit{}, failed(ctx, "git log", code)
	}
	committed, err := time.Parse(time.RFC3339, strings.TrimSpace(string(at)))
	if err != nil {
		return WorkspaceGit{}, fail(ErrUnknown, "read commit time %q", strings.TrimSpace(string(at)))
	}
	committed = committed.UTC()
	result.LastCommitAt = &committed
	return result, nil
}

// CleanWorktreeHead reads HEAD of a known worktree root when its branch is
// checked out and the index and worktree have no tracked or unignored changes.
func CleanWorktreeHead(ctx context.Context, runner process.Runner, root string) (ref, oid string, clean bool) {
	status, _, _, err := readLocal(ctx, runner, root, "status", "--porcelain=v2", "--branch", "--no-ahead-behind", "--untracked-files=all", "--ignore-submodules=none", "-z")
	if err != nil {
		return "", "", false
	}
	var state WorkspaceGit
	if parseWorkspaceStatus(status, &state) || state.Changes != 0 || state.Branch == nil {
		return "", "", false
	}
	first, _, _ := bytes.Cut(status, []byte{0})
	head, ok := strings.CutPrefix(string(first), "# branch.oid ")
	return "refs/heads/" + *state.Branch, head, ok
}

// HasCommitsOutsideRef reports whether any commit at head is unreachable
// from target as resolved locally now.
func HasCommitsOutsideRef(ctx context.Context, runner process.Runner, root, head, target string) bool {
	out, _, _, err := readLocal(ctx, runner, root, "rev-list", "--max-count=1", "--end-of-options", target+".."+head, "--")
	return err == nil && len(out) != 0
}

// LocalOriginHead returns the local branch ref named by origin/HEAD when
// origin matches the URL registered for this repository. It contacts no remote.
func LocalOriginHead(ctx context.Context, runner process.Runner, dir, registeredURL string) string {
	if registeredURL == "" {
		return ""
	}
	url, _, _, err := readLocal(ctx, runner, dir, "config", "--get", "remote.origin.url")
	if value, ok := SingleLine(url); err != nil || !ok || value != registeredURL {
		return ""
	}
	head, _, _, err := readLocal(ctx, runner, dir, "symbolic-ref", "--quiet", "--no-recurse", "refs/remotes/origin/HEAD")
	value, ok := SingleLine(head)
	branch, tracking := strings.CutPrefix(value, "refs/remotes/origin/")
	if err != nil || !ok || !tracking || branch == "" || branch == "HEAD" {
		return ""
	}
	return "refs/heads/" + branch
}

// readLocal is Read that also keeps Git to what is local: no lazy fetch of
// missing objects in a partial clone, and no automatic maintenance or gc.
func readLocal(ctx context.Context, runner process.Runner, dir string, args ...string) ([]byte, string, int, error) {
	return runEnv(ctx, runner, dir, []string{"GIT_OPTIONAL_LOCKS=0", "GIT_NO_LAZY_FETCH=1"},
		append([]string{"-c", "core.fsmonitor=false", "-c", "maintenance.auto=false", "-c", "gc.auto=0"}, args...)...)
}

// missingObjects reports whether Git's error says that objects are missing,
// as git status says without a lazy fetch in a partial clone.
func missingObjects(stderr string) bool {
	stderr = strings.ToLower(stderr)
	for _, sign := range []string{"bad object", "bad tree object", "missing", "promisor", "lazy fetch"} {
		if strings.Contains(stderr, sign) {
			return true
		}
	}
	return false
}

// partialClone reports whether the repository at dir has a promisor remote
// or extensions.partialClone, the marks of a partial clone.
func partialClone(ctx context.Context, runner process.Runner, dir string) bool {
	out, _, _, err := readLocal(ctx, runner, dir, "config", "--get-regexp", `^(remote\..*\.promisor|extensions\.partialclone)$`)
	if err != nil {
		return false
	}
	for line := range strings.Lines(string(out)) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		if strings.HasPrefix(key, "extensions.") || value == "true" {
			return true
		}
	}
	return false
}

// parseWorkspaceStatus fills in the branch, the counts against the upstream
// and the changes from git status --porcelain=v2 --branch -z, and reports
// whether HEAD has no commit yet.
func parseWorkspaceStatus(status []byte, result *WorkspaceGit) (initial bool) {
	fields := bytes.Split(status, []byte{0})
	for i := 0; i < len(fields); i++ {
		field := string(fields[i])
		switch {
		case field == "":
		case strings.HasPrefix(field, "# branch.oid "):
			initial = field == "# branch.oid (initial)"
		case strings.HasPrefix(field, "# branch.head "):
			if head := strings.TrimPrefix(field, "# branch.head "); head != "(detached)" {
				result.Branch = &head
			}
		case strings.HasPrefix(field, "# branch.ab "):
			var ahead, behind int
			for _, count := range strings.Fields(strings.TrimPrefix(field, "# branch.ab ")) {
				n, err := strconv.Atoi(count[1:])
				if err != nil {
					continue
				}
				if count[0] == '+' {
					ahead = n
				} else {
					behind = n
				}
			}
			result.Ahead, result.Behind = &ahead, &behind
		case strings.HasPrefix(field, "#"):
		default:
			result.Changes++
			// A rename or copy is followed by the path it came from.
			if strings.HasPrefix(field, "2 ") {
				i++
			}
		}
	}
	return initial
}

// repositoryName is the last path element of a remote URL without .git, as
// in git@host:org/name.git, https://host/org/name or /path/name.git.
func repositoryName(url string) string {
	url = strings.TrimRight(url, "/")
	if i := strings.LastIndexAny(url, "/:"); i >= 0 {
		url = url[i+1:]
	}
	return strings.TrimSuffix(url, ".git")
}
