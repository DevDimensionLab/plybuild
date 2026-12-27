package cmd

import (
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workflownotification"
	"github.com/spf13/cobra"
)

func newWorkflowCommand() *cobra.Command {
	command := &cobra.Command{
		Use:               "workflow",
		Args:              cobra.NoArgs,
		RunE:              func(c *cobra.Command, args []string) error { return c.Help() },
		Short:             "Manage agent workflows",
		Long:              "Read registered workspace workflow status, trace one Task's recorded history, start an explicitly assigned agent, and manage notifications.",
		Example:           "  ply workflow status\n  ply workflow status --all --json\n  ply workflow trace task-id --format json",
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error { return nil },
	}
	command.AddCommand(newWorkflowGoalStartCommand(taskwork.SystemDependencies(), systemAgentQuotaReaders(), systemAbsoluteStateDirectory, systemFolderTrustConfig))
	command.AddCommand(newWorkflowStatusCommand(taskwork.SystemDependencies()))
	command.AddCommand(newWorkflowTraceCommand(taskwork.SystemDependencies()))
	notifications := workflownotification.SystemDependencies()
	notifications.Sender = notificationSender
	notifications.HerdrLabels = notificationHerdrLabels
	notifications.HiddenInput = notificationHiddenInput
	command.AddCommand(NewWorkflowNotificationCommand(notifications))
	command.AddCommand(newWorkflowInputCommand(humaninput.SystemDependencies(), systemAgentRegisterDependencies().displayQuestion, systemAgentMessageDependencies().messageAsker))
	return command
}

func init() {
	RootCmd.AddCommand(newWorkflowCommand())
	RootCmd.Example += "  ply workflow status --json\n  ply workflow trace task-id --format json"
}
