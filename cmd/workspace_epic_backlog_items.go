package cmd

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

func newWorkspaceEpicBacklogItemsCommand(d taskwork.Dependencies) *cobra.Command {
	var set []string
	var clear bool
	var format string
	c := &cobra.Command{Use: "backlog-items <epic-id>", Short: "Set or clear the backlog items an Epic works on", Long: "Replace the backlog items an Epic names with the --set IDs, or name none with --clear. Every ID must name an item in the backlog of the Epic's Project; an Epic names at most 32. While the Epic is active, the items it names are in phase in_work in ply backlog list and show.", Example: "  ply workspace epic backlog-items ply-agentic-workflow-support --set 20261218-9f916047 --set 20261219-0a1b2c3d\n  ply workspace epic backlog-items ply-agentic-workflow-support --clear", Args: func(c *cobra.Command, args []string) error {
		if len(args) != 1 {
			return workspace.WorkInvalidArguments(fmt.Sprintf("expected exactly one Epic ID, got %d arguments", len(args)))
		}
		if _, err := taskwork.ParseEpicID(args[0]); err != nil {
			return err
		}
		if clear == c.Flags().Changed("set") {
			return workspace.WorkInvalidArguments("give either --set with backlog item IDs or --clear")
		}
		return validateWorkFormat(format)
	}, RunE: func(c *cobra.Command, args []string) error {
		id, err := taskwork.ParseEpicID(args[0])
		if err != nil {
			return err
		}
		epic, err := taskwork.SetEpicBacklogItems(d, id, set)
		if err != nil {
			return err
		}
		if format == "json" {
			return json.NewEncoder(c.OutOrStdout()).Encode(struct {
				EpicID       taskwork.EpicID `json:"epic_id"`
				BacklogItems []string        `json:"backlog_items"`
			}{epic.ID, append([]string{}, epic.BacklogItems...)})
		}
		_, err = fmt.Fprintf(c.OutOrStdout(), "Epic %s backlog items: %s\n", epic.ID, epicBacklogItemsText(epic.BacklogItems))
		return err
	}}
	c.Flags().StringArrayVar(&set, "set", nil, "ID of a backlog item in the Epic's Project (repeatable, at most 32)")
	c.Flags().BoolVar(&clear, "clear", false, "name no backlog items")
	c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	setWorkFlagErrors(c)
	return c
}

func epicBacklogItemsText(ids []string) string {
	if len(ids) == 0 {
		return "none"
	}
	return strings.Join(ids, ", ")
}

// epicBacklogItemsSuffix is the end of an Epic list row: the backlog items
// when the Epic names any.
func epicBacklogItemsSuffix(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	return "; backlog items: " + strings.Join(ids, ", ")
}
