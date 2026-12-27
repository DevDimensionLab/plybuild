package cmd

import (
	"errors"
	"io"
	"os"

	"github.com/devdimensionlab/plybuild/internal/inbox"
	"github.com/devdimensionlab/plybuild/internal/projectdata"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

// inboxRequestLimit reads one byte past the 512 KiB request limit so the
// decoder, not the CLI, rejects oversized requests.
const inboxRequestLimit = 512*1024 + 1

func newInboxCommand(dependencies workspace.Dependencies) *cobra.Command {
	var root string
	command := &cobra.Command{
		Use:   "inbox",
		Short: "Store and read the conversations of an owner in a project (ply-inbox-v2)",
		Long: "Store and read the conversations of one owner in a project registered in the containing Ply workspace: messages in both directions,\n" +
			"their delivery events and read marks, the followed conversations, their names and one change log, in <project wrapper>/data/inbox/<owner>/v2/.\n" +
			"Nothing here starts agents, sends notifications or uses the network. The contract bundle is schemas/ply-inbox-v2.",
		Example: "  ply inbox message put --project ply --owner owner-1 --file message.json --format json\n" +
			"  ply inbox message list --project ply --owner owner-1 --limit 20\n" +
			"  ply inbox changes --project ply --owner owner-1 --from-end",
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error { return nil },
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return inboxInvalidArguments("unknown inbox command")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error { return cmd.Help() },
	}
	command.PersistentFlags().StringVar(&root, "workspace", "", "physical workspace root (default: the workspace containing the current directory)")
	// Flag errors from pflag repeat the raw input, so the detail names only the flag.
	command.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return inboxInvalidArguments(flagErrorDetail(err))
	})
	command.AddCommand(newInboxV2Commands(func(project string) (string, error) {
		d := dependencies
		if root != "" {
			var err error
			if d, err = workspace.AtRoot(dependencies, root); err != nil {
				return "", inboxInvalidArguments("workspace must be its physical root")
			}
		}
		return inboxV2Directory(d, project)
	})...)
	return command
}

// inboxProjectError keeps only the class of a workspace error, whose details
// carry absolute paths.
func inboxProjectError(value string, err error) error {
	var projectError *workspace.ProjectError
	switch {
	case errors.As(err, &projectError) && projectError.Class == workspace.ErrorProjectNotFound:
		return &workspace.ProjectError{Class: workspace.ErrorProjectNotFound, Detail: "project " + value + " is not registered"}
	case errors.As(err, &projectError):
		return &workspace.ProjectError{Class: projectError.Class, Detail: "could not resolve project " + value}
	}
	return &inbox.Error{Class: inbox.ClassIOError, Detail: "could not resolve project " + value}
}

func readInboxRequest(cmd *cobra.Command, file string) ([]byte, error) {
	if file == "-" {
		raw, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), inboxRequestLimit))
		if err != nil {
			return nil, &inbox.Error{Class: inbox.ClassIOError, Detail: "read stdin"}
		}
		return raw, nil
	}
	opened, err := os.Open(file)
	if err != nil {
		return nil, inboxInvalidArguments("cannot open --file")
	}
	defer func() { _ = opened.Close() }()
	raw, err := io.ReadAll(io.LimitReader(opened, inboxRequestLimit))
	if err != nil {
		return nil, inboxInvalidArguments("cannot read --file")
	}
	return raw, nil
}

// inboxErrorResult is the InboxError@2 of an inbox, workspace project or
// project data error.
func inboxErrorResult(err error) (inbox.ErrorResult, bool) {
	var inboxError *inbox.Error
	if errors.As(err, &inboxError) {
		return inbox.NewErrorResult(inboxError), true
	}
	var projectError *workspace.ProjectError
	if errors.As(err, &projectError) {
		return inbox.ErrorResult{Kind: inbox.ErrorKindV2, SchemaVersion: inbox.SchemaVersionV2, Class: string(projectError.Class), Detail: projectError.Detail}, true
	}
	var dataError *projectdata.Error
	if errors.As(err, &dataError) {
		return inbox.ErrorResult{Kind: inbox.ErrorKindV2, SchemaVersion: inbox.SchemaVersionV2, Class: dataError.Class, Detail: dataError.Detail}, true
	}
	return inbox.ErrorResult{}, false
}

func inboxInvalidArguments(detail string) error {
	return &inbox.Error{Class: inbox.ClassInvalidArguments, Detail: detail}
}

func readWord(read *bool) string {
	switch {
	case read == nil:
		return "unknown"
	case *read:
		return "read"
	}
	return "unread"
}

func init() {
	RootCmd.AddCommand(newInboxCommand(workspace.SystemDependencies()))
}
