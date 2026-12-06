package workspaceview

import (
	"path"
	"sort"
	"strings"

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

// GoMod is one go.mod of a commit. Go is shown and never compared. Detail
// says why a row that comes from go.work is unparsable.
type GoMod struct {
	Path      string  `json:"path"`
	Go        *string `json:"go"`
	Toolchain *string `json:"toolchain"`
	Status    string  `json:"status"`
	Detail    string  `json:"detail,omitempty"`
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

// CheckGo compares the toolchain line of the go.mod of each selected repo
// with the Go version target of the Project: the go.mod in the root of the
// commit and those of the modules go.work in the root lists with use. Other
// nested go.mod are not read. It reads commits like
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
		rows, err := goModRows(t.Tree.Entries, project.GoToolchain, func(file string) ([]byte, error) {
			return taskwork.ReadRegisteredCommitBlob(d, t.Repo, t.Tree.OID, file)
		})
		if err != nil {
			reason = taskwork.CommitTreeGitFailed
		} else {
			row.GoMods = rows
		}
		for _, m := range row.GoMods {
			if out.Target != nil && m.Status != GoModOK {
				out.Status = GoCheckDeviations
			}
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

// goModRows is the rows of one commit with the tree entries given, sorted by
// path and never nil: the go.mod in the root and the go.mod of every module
// go.work in the root lists with use. A go.work that modfile rejects, and a
// use path without a regular go.mod in the commit, give an unparsable row
// with a detail. read returns the content of a file of the commit.
func goModRows(entries []taskwork.CommitTreeEntry, target string, read func(file string) ([]byte, error)) ([]GoMod, error) {
	regular := map[string]bool{}
	for _, e := range entries {
		regular[e.Path] = e.Mode == "100644" || e.Mode == "100755"
	}
	rows := []GoMod{}
	seen := map[string]bool{}
	add := func(file string) error {
		if seen[file] {
			return nil
		}
		seen[file] = true
		raw, err := read(file)
		if err != nil {
			return err
		}
		rows = append(rows, goModRow(file, raw, target))
		return nil
	}
	if regular["go.mod"] {
		if err := add("go.mod"); err != nil {
			return nil, err
		}
	}
	if regular["go.work"] {
		raw, err := read("go.work")
		if err != nil {
			return nil, err
		}
		work, err := modfile.ParseWork("go.work", raw, nil)
		if err != nil {
			detail, _, _ := strings.Cut(err.Error(), "\n")
			rows = append(rows, GoMod{Path: "go.work", Status: GoModUnparsable, Detail: detail})
		} else {
			for _, use := range work.Use {
				file := path.Join(use.Path, "go.mod")
				if regular[file] {
					if err := add(file); err != nil {
						return nil, err
					}
				} else if !seen[file] {
					seen[file] = true
					rows = append(rows, GoMod{Path: file, Status: GoModUnparsable, Detail: "go.work lists use " + use.Path + ", and the commit has no regular file " + file})
				}
			}
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Path < rows[j].Path })
	return rows, nil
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
