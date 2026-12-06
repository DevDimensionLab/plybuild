package workspaceview

import (
	"sort"

	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"golang.org/x/mod/modfile"
)

const GoCheckKind = "PlyGoCheck@1"

// Statuses of a Go check and of one go.mod in it.
const (
	GoCheckOK            = "ok"
	GoCheckDeviations    = "deviations"
	GoCheckTargetMissing = "target_missing"

	GoModOK               = "ok"
	GoModToolchainMissing = "toolchain_missing"
	GoModDiffers          = "differs"
	GoModTargetMissing    = "target_missing"
	GoModUnparsable       = "unparsable"
)

// GoMod is one go.mod of a commit. Go is shown and never compared.
type GoMod struct {
	Path      string  `json:"path"`
	Go        *string `json:"go"`
	Toolchain *string `json:"toolchain"`
	Status    string  `json:"status"`
}

type GoCheckRepo struct {
	Repo   string  `json:"repo"`
	Reason *string `json:"reason"`
	GoMods []GoMod `json:"gomods"`
}

type GoCheckResult struct {
	Kind          string        `json:"kind"`
	SchemaVersion int           `json:"schema_version"`
	Project       string        `json:"project"`
	Target        *string       `json:"target"`
	Status        string        `json:"status"`
	Repos         []GoCheckRepo `json:"repos"`
}

// Failed reports whether the check found anything to act on.
func (r GoCheckResult) Failed() bool {
	return r.Status != GoCheckOK
}

// CheckGo compares the toolchain line of every go.mod in each selected repo
// with the Go version target of the Project. It reads commits like
// ListModules, never the work tree, and stores nothing. With a target, a
// go.mod that is not ok and a repo with a reason both give status deviations.
func CheckGo(d taskwork.Dependencies, o ModuleOptions) (GoCheckResult, error) {
	out := GoCheckResult{Kind: GoCheckKind, SchemaVersion: 1, Project: o.ProjectID, Status: GoCheckTargetMissing, Repos: []GoCheckRepo{}}
	project, trees, err := readRepoTrees(d, o)
	if err != nil {
		return out, err
	}
	if project.GoToolchain != "" {
		out.Target, out.Status = &project.GoToolchain, GoCheckOK
	}
	for _, t := range trees {
		row := GoCheckRepo{Repo: string(t.ID), GoMods: []GoMod{}}
		reason := t.Tree.Reason
		files := moduleFiles(t.Tree.Entries, "go.mod")
		sort.Strings(files)
		for _, file := range files {
			raw, err := taskwork.ReadRegisteredCommitBlob(d, t.Repo, t.Tree.OID, file)
			if err != nil {
				reason, row.GoMods = taskwork.CommitTreeGitFailed, []GoMod{}
				break
			}
			m := goModRow(file, raw, project.GoToolchain)
			if out.Target != nil && m.Status != GoModOK {
				out.Status = GoCheckDeviations
			}
			row.GoMods = append(row.GoMods, m)
		}
		if reason != "" {
			row.Reason = &reason
			if out.Target != nil {
				out.Status = GoCheckDeviations
			}
		}
		out.Repos = append(out.Repos, row)
	}
	return out, nil
}

// goModRow is the row of the go.mod at file with content raw against target,
// which is empty when the Project has none. Unparsable is what modfile
// rejects, and a go.mod without a module line.
func goModRow(file string, raw []byte, target string) GoMod {
	row := GoMod{Path: file, Status: GoModUnparsable}
	f, err := modfile.Parse(file, raw, nil)
	if err != nil || f.Module == nil {
		return row
	}
	if f.Go != nil {
		row.Go = &f.Go.Version
	}
	if f.Toolchain == nil {
		row.Status = GoModToolchainMissing
		return row
	}
	row.Toolchain = &f.Toolchain.Name
	switch {
	case target == "":
		row.Status = GoModTargetMissing
	case f.Toolchain.Name == target:
		row.Status = GoModOK
	default:
		row.Status = GoModDiffers
	}
	return row
}
