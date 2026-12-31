package cmd

import (
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

// backlogDirectionContext is what the direction commands share with the
// other backlog commands: the flags, the store of the resolved project and
// the item rendering.
type backlogDirectionContext struct {
	addFlags        func(*cobra.Command) *cobra.Command
	validate        func(int) cobra.PositionalArgs
	readText        func(*cobra.Command) (string, error)
	project, format *string
	// open resolves the project and gives its store with the writer as creator.
	open         func() (backlog.Store, error)
	openForWrite func(*cobra.Command) (backlog.Store, error)
	directory    func() string
	changedItem  func(*cobra.Command, string)
	renderItem   func(*cobra.Command, backlog.Store, backlog.Item) error
}

func newBacklogDirectionCommands(c backlogDirectionContext) (*cobra.Command, *cobra.Command) {
	openDirections := func() (backlog.Directions, error) {
		store, err := c.open()
		return store.Directions(c.directory()), err
	}
	render := func(cmd *cobra.Command, direction backlog.Direction) error {
		if *c.format == "json" {
			return writeBacklogJSON(cmd.OutOrStdout(), direction)
		}
		return writeBacklogDirectionText(cmd.OutOrStdout(), direction)
	}
	var name string
	var examples []string
	var clearExamples, clearDescription, activeOnly, clearDirections bool
	directionCommand := &cobra.Command{
		Use:     "direction",
		Short:   "Read and edit the project's directions: the development goals the plan agents prioritize by",
		Long:    "Read and edit the directions of a project: the development goals the owner sets, which backlog items name with ply backlog directions and the plan agents prioritize by. Each direction lives as one JSON file in <project wrapper>/data/backlog-directions/<id>.json, with an ID of the same form as a backlog item's, and every write holds the backlog lock.\nA direction has id, name (one line), description (text from stdin; empty when stdin is a terminal, empty or blank), examples (short one-line texts, an empty list when none), active, and log: one entry {at, by, active} for each activation and deactivation, the first when the direction was added. by is who wrote the change, with the fields of created_by on an item (see ply backlog --help), and is left out when Ply cannot find them. A direction is never deleted.\nadd creates an active direction and logs its activation; the description is read from stdin. edit replaces the name with --name, the examples with --example (repeatable) or --clear-examples, and the description with the text on stdin when stdin is not a terminal and holds text, or removes it with --clear-description. activate and deactivate log the change; a direction already in that state is refused. list gives every direction, the earliest added first by the time of its first log entry (RFC 3339 with fractional seconds), or with --active only the active ones, as JSON with kind " + backlog.DirectionsKind + ", project, items and invalid (unreadable direction files, as in ply backlog list). show, add, edit, activate and deactivate print the direction as stored.\nThe startup prompt of a plan agent and the backlog round message name each active direction with its name and the first line of its description, or its name alone without a description.",
		Example: "  echo 'Agents finish work without the owner' | ply backlog direction add --project ply --name 'Fewer manual steps' --example 'Deliver without asking'\n  ply backlog direction list --project ply --active --format json\n  ply backlog direction show --project ply 20261231-0a1b2c3d\n  echo 'New description' | ply backlog direction edit --project ply 20261231-0a1b2c3d --name 'New name'\n  ply backlog direction deactivate --project ply 20261231-0a1b2c3d",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return backlogInvalidArguments("unknown backlog direction command")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error { return cmd.Help() },
	}
	addCommand := c.addFlags(&cobra.Command{
		Use:   "add --name <name> [--example <text>]...",
		Short: "Add an active direction with its description from stdin",
		Args:  c.validate(0),
		RunE: func(cmd *cobra.Command, args []string) error {
			directions, err := openDirections()
			if err != nil {
				return err
			}
			text := ""
			if !stdinIsTerminal(cmd.InOrStdin()) {
				if text, err = c.readText(cmd); err != nil {
					return err
				}
			}
			direction, err := directions.Add(name, text, examples)
			if err != nil {
				return err
			}
			return render(cmd, direction)
		},
	})
	addCommand.Flags().StringVar(&name, "name", "", "one-line name of the direction")
	addCommand.Flags().StringArrayVar(&examples, "example", nil, "short one-line example (repeatable)")
	editCommand := c.addFlags(&cobra.Command{
		Use:   "edit <direction-id> [--name <name>] [--example <text>]... [--clear-examples] [--clear-description]",
		Short: "Replace the name, the examples or, with text on stdin, the description of a direction",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := c.validate(1)(cmd, args); err != nil {
				return err
			}
			if clearExamples && len(examples) > 0 {
				return backlogInvalidArguments("give --example or --clear-examples, not both")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			directions, err := openDirections()
			if err != nil {
				return err
			}
			var edit backlog.DirectionEdit
			if cmd.Flags().Changed("name") {
				edit.Name = &name
			}
			if clearExamples || len(examples) > 0 {
				replaced := append([]string{}, examples...)
				edit.Examples = &replaced
			}
			if !stdinIsTerminal(cmd.InOrStdin()) {
				text, err := c.readText(cmd)
				if err != nil {
					return err
				}
				if strings.TrimSpace(text) != "" {
					if clearDescription {
						return backlogInvalidArguments("give a description on stdin or --clear-description, not both")
					}
					edit.Description = &text
				}
			}
			if clearDescription {
				empty := ""
				edit.Description = &empty
			}
			direction, err := directions.Edit(args[0], edit)
			if err != nil {
				return err
			}
			return render(cmd, direction)
		},
	})
	editCommand.Flags().StringVar(&name, "name", "", "new one-line name")
	editCommand.Flags().StringArrayVar(&examples, "example", nil, "replace the examples with these (repeatable)")
	editCommand.Flags().BoolVar(&clearExamples, "clear-examples", false, "remove all examples")
	editCommand.Flags().BoolVar(&clearDescription, "clear-description", false, "remove the description")
	activeCommand := func(use, short string, active bool) *cobra.Command {
		return c.addFlags(&cobra.Command{
			Use:   use,
			Short: short,
			Args:  c.validate(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				directions, err := openDirections()
				if err != nil {
					return err
				}
				direction, err := directions.SetActive(args[0], active)
				if err != nil {
					return err
				}
				return render(cmd, direction)
			},
		})
	}
	listCommand := c.addFlags(&cobra.Command{
		Use:   "list [--active]",
		Short: "List the project's directions, the earliest added first",
		Args:  c.validate(0),
		RunE: func(cmd *cobra.Command, args []string) error {
			directions, err := openDirections()
			if err != nil {
				return err
			}
			list, err := directions.List()
			if err != nil {
				return err
			}
			if activeOnly {
				list.Items = slices.DeleteFunc(list.Items, func(direction backlog.Direction) bool { return !direction.Active })
			}
			if *c.format == "json" {
				return writeBacklogJSON(cmd.OutOrStdout(), struct {
					Kind    string `json:"kind"`
					Project string `json:"project"`
					backlog.DirectionList
				}{backlog.DirectionsKind, *c.project, list})
			}
			return writeBacklogDirectionListText(cmd.OutOrStdout(), *c.project, list)
		},
	})
	listCommand.Flags().BoolVar(&activeOnly, "active", false, "only active directions")
	showCommand := c.addFlags(&cobra.Command{
		Use:   "show <direction-id>",
		Short: "Show one direction",
		Args:  c.validate(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			directions, err := openDirections()
			if err != nil {
				return err
			}
			direction, err := directions.Read(args[0])
			if err != nil {
				return err
			}
			return render(cmd, direction)
		},
	})
	directionCommand.AddCommand(addCommand, editCommand,
		activeCommand("activate <direction-id>", "Activate an inactive direction and log the change", true),
		activeCommand("deactivate <direction-id>", "Deactivate an active direction and log the change", false),
		listCommand, showCommand)

	directionsCommand := c.addFlags(&cobra.Command{
		Use:   "directions <item-id> (<direction-id>... | --clear)",
		Short: "Replace the directions a backlog item serves; --clear removes them",
		Long:  "Replace the item's directions: the list of direction IDs that show, list, search and export give as directions, an empty list when none. Only existing directions can be named, each once (see ply backlog direction --help), and an inactive one only when the item already has it: a direction deactivated later stays on the item until a replacement leaves it out. list --direction <direction-id> gives the items that name it.",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := c.validate(max(len(args), 1))(cmd, args); err != nil {
				return err
			}
			if clearDirections == (len(args) > 1) {
				return backlogInvalidArguments("give one or more direction IDs, or --clear alone")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := c.openForWrite(cmd)
			if err != nil {
				return err
			}
			item, err := store.Directions(c.directory()).SetItemDirections(args[0], args[1:])
			if err != nil {
				return err
			}
			c.changedItem(cmd, item.ID)
			return c.renderItem(cmd, store, item)
		},
	})
	directionsCommand.Flags().BoolVar(&clearDirections, "clear", false, "remove all directions")
	return directionCommand, directionsCommand
}

func stdinIsTerminal(stdin io.Reader) bool {
	file, ok := stdin.(*os.File)
	if !ok {
		return false
	}
	info, err := file.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func writeBacklogDirectionText(out io.Writer, direction backlog.Direction) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%s  %s\nStatus: %s\n", direction.ID, direction.Name, backlog.DirectionState(direction.Active))
	if len(direction.Examples) > 0 {
		b.WriteString("Examples:\n")
		for _, example := range direction.Examples {
			fmt.Fprintf(&b, "  %s\n", example)
		}
	}
	b.WriteString("Log:\n")
	for _, change := range direction.Log {
		state := "deactivated"
		if change.Active {
			state = "activated"
		}
		fmt.Fprintf(&b, "  %s %s\n", change.At, state)
	}
	fmt.Fprintf(&b, "\n%s", withNewline(direction.Description))
	_, err := io.WriteString(out, b.String())
	return err
}

func writeBacklogDirectionListText(out io.Writer, project string, list backlog.DirectionList) error {
	var b strings.Builder
	if len(list.Items) == 0 && len(list.Invalid) == 0 {
		fmt.Fprintf(&b, "No backlog directions in project %s.\n", project)
	}
	for _, direction := range list.Items {
		fmt.Fprintf(&b, "%s  %s  %s\n", direction.ID, backlog.DirectionState(direction.Active), direction.Name)
	}
	for _, invalid := range list.Invalid {
		fmt.Fprintf(&b, "invalid: %s: %s\n", invalid.File, invalid.Error)
	}
	_, err := io.WriteString(out, b.String())
	return err
}

// activeDirectionLines gives one line per active direction of project: its
// name and the first line of its description.
func activeDirectionLines(d workspace.Dependencies, project string) (string, error) {
	record, err := workspace.ResolveDefinedProject(d, workspace.ProjectID(project))
	if err != nil {
		return "", err
	}
	backlogDir, err := record.Data().Backlog()
	if err != nil {
		return "", err
	}
	directionsDir, err := record.Data().BacklogDirections()
	if err != nil {
		return "", err
	}
	list, err := backlog.Open(backlogDir).Directions(directionsDir).List()
	if err != nil {
		return "", err
	}
	if len(list.Invalid) > 0 {
		return "", &backlog.Error{Class: backlog.ClassItemInvalid, Detail: "direction file " + list.Invalid[0].File + " of project " + project + ": " + list.Invalid[0].Error}
	}
	var lines strings.Builder
	for _, direction := range list.Items {
		if direction.Active {
			first, _, _ := strings.Cut(strings.TrimSpace(direction.Description), "\n")
			if first = strings.TrimSpace(first); first == "" {
				fmt.Fprintf(&lines, "\n- %s", direction.Name)
			} else {
				fmt.Fprintf(&lines, "\n- %s: %s", direction.Name, first)
			}
		}
	}
	return lines.String(), nil
}

// backlogRoundText is the backlog round message for item, with the active
// directions of project.
func backlogRoundText(d workspace.Dependencies, project, item string) (string, error) {
	lines, err := activeDirectionLines(d, project)
	if err != nil {
		return "", err
	}
	text := fmt.Sprintf(wakeMessageText, item)
	if lines != "" {
		text += "\nPrioriter etter prosjektets aktive utviklingsmål:" + lines
	}
	return text, nil
}
