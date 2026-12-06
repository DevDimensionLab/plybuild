package cmd

import (
	"errors"
	"fmt"

	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspaceview"
	"github.com/spf13/cobra"
)

const goVersionSetKind = "PlyGoVersionSet@1"

type goVersionSetResult struct {
	Kind          string                      `json:"kind"`
	SchemaVersion int                         `json:"schema_version"`
	Project       string                      `json:"project"`
	GoToolchain   string                      `json:"go_toolchain"`
	Changed       bool                        `json:"changed"`
	Check         workspaceview.GoCheckResult `json:"check"`
}

func newWorkspaceGoCommand(d taskwork.Dependencies) *cobra.Command {
	parent := &cobra.Command{Use: "go", Short: "Check the Go version of a Project's repositories", Long: "A Project has one Go version target, the field go_toolchain of the Project in ply-workspace.json, such as go1.27.4. The check compares it with the toolchain line of every go.mod in the Project's registered repositories. The toolchain line is a minimum, not a lock: a newer local Go still runs the repository."}
	check := &cobra.Command{Use: "check", Short: "Compare the toolchain line of the root go.mod and the go.work modules with the Project's target", Long: "Read go.mod from HEAD of each registered checkout, or from --commit for one repository; the work tree is never read and nothing is stored. The check reads the go.mod in the root of the commit and, when the root has a go.work, the go.mod of each module it lists with use. Other nested go.mod are not read. Each go.mod has status ok (toolchain equals the target), toolchain_missing (no toolchain line), differs or unparsable; the go line is shown and not compared. A go.work that cannot be parsed, and a use path without a go.mod in the commit, give an unparsable row with a detail that says why. Without a target the top status is target_missing, the lines are still shown, and the status of a go.mod with a toolchain line is target_missing. A repository that cannot be read gets a reason (repo_unavailable, no_commit, commit_unknown or git_failed) on its row, gives the top status deviations and does not stop the others. The command exits 1, with the full result on stdout, when the status is deviations or target_missing. Without --project the single Project whose wrapper contains the current directory is used.", Example: "  ply workspace go check --project ply --format json\n  ply workspace go check --project ply --repo ply --commit origin/master", Args: viewNoArgs}
	check.RunE = func(c *cobra.Command, args []string) error {
		project := viewString(c, "project")
		if project == "" {
			resolved, err := workspace.ResolveDefinedProject(d.Dependencies, "")
			if err != nil {
				return err
			}
			project = string(resolved.ID)
		}
		r, err := workspaceview.CheckGo(d, workspaceview.ModuleOptions{ProjectID: project, RepoID: viewString(c, "repo"), Commit: viewString(c, "commit")})
		if err != nil {
			return err
		}
		if err := writeView(c, r, goCheckHeading(r), goCheckRows(r)); err != nil {
			return err
		}
		if r.Failed() {
			return errors.New("Go check of Project " + r.Project + ": " + r.Status)
		}
		return nil
	}
	addViewFormat(check)
	check.Flags().String("project", "", "Project ID (default: the Project whose wrapper contains the current directory)")
	check.Flags().String("repo", "", "only this repository ID")
	check.Flags().String("commit", "", "commit to read instead of HEAD (requires --repo)")

	version := &cobra.Command{Use: "version", Short: "Manage the Go version target of a Project"}
	set := &cobra.Command{Use: "set <goX.Y.Z>", Short: "Set the Go version target of a Project", Long: "Store the Go version, such as go1.27.4, as go_toolchain of the Project in ply-workspace.json. An older ply cannot read the file once the field is set, so update ply on every machine before the file is shared. The answer holds the result of 'ply workspace go check' against the new target. The command exits 0 when the target is stored, also when repositories deviate.", Example: "  ply workspace go version set go1.27.4 --project ply", Args: func(c *cobra.Command, args []string) error {
		if len(args) != 1 {
			return workspace.WorkInvalidArguments("expected exactly one Go version")
		}
		if viewString(c, "project") == "" {
			return workspace.WorkInvalidArguments("--project is required")
		}
		return validateWorkFormat(viewFormat(c))
	}}
	set.RunE = func(c *cobra.Command, args []string) error {
		project := viewString(c, "project")
		changed, err := workspace.SetProjectGoToolchain(d.Dependencies, workspace.ProjectID(project), args[0])
		if err != nil {
			return err
		}
		r, err := workspaceview.CheckGo(d, workspaceview.ModuleOptions{ProjectID: project})
		if err != nil {
			return err
		}
		heading := fmt.Sprintf("Go version target of Project %s set to %s. %s", project, args[0], goCheckHeading(r))
		if !changed {
			heading = fmt.Sprintf("Go version target of Project %s is already %s. %s", project, args[0], goCheckHeading(r))
		}
		return writeView(c, goVersionSetResult{Kind: goVersionSetKind, SchemaVersion: 1, Project: project, GoToolchain: args[0], Changed: changed, Check: r}, heading, goCheckRows(r))
	}
	addViewFormat(set)
	set.Flags().String("project", "", "Project ID (required)")
	version.AddCommand(set)
	parent.AddCommand(check, version)
	return parent
}

func goCheckHeading(r workspaceview.GoCheckResult) string {
	if r.Target == nil {
		return "go.mod in Project " + r.Project + " (no Go version target):"
	}
	return "go.mod in Project " + r.Project + " against " + *r.Target + ":"
}

func goCheckRows(r workspaceview.GoCheckResult) []string {
	rows := []string{}
	for _, repo := range r.Repos {
		if repo.Reason != nil {
			rows = append(rows, repo.Repo+": "+*repo.Reason)
		}
		for _, m := range repo.GoMods {
			row := repo.Repo + ": " + m.Path
			if m.Go != nil {
				row += " go " + *m.Go
			}
			if m.Toolchain != nil {
				row += " toolchain " + *m.Toolchain
			}
			row += " " + m.Status
			if m.Detail != "" {
				row += ": " + m.Detail
			}
			rows = append(rows, row)
		}
	}
	return rows
}
