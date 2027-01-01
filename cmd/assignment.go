package cmd

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/knowledge"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/origin"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

// assignmentStdinLimit reads one byte past the store's 64 KiB text limit so
// the store, not the CLI, rejects oversized text.
const assignmentStdinLimit = 64*1024 + 1

func newAssignmentCommand(register agentRegisterDependencies) *cobra.Command {
	d, now := register.workspace, register.now
	command := &cobra.Command{
		Use:   "assignment",
		Short: "Add, show, list, take, release, finish and mark the Assignments of a Project",
		Long: "An Assignment is a short work description stored in a Project of the containing Ply workspace: ASSIGNMENT-<n>, a title, text read from stdin, one or more repo IDs of the Project and optional topics. It is never changed after add.\n" +
			"Assignments live as one JSON file each in <project wrapper>/data/assignments/.\n" +
			"Without --project the single Project whose wrapper contains the current directory is used.\n" +
			"--workspace selects a workspace by its physical root instead of the current directory, for an agent working outside it.\n" +
			"An agent takes an Assignment before working on it and marks it done when finished; done moves its file to data/assignments/archive/ and puts it in the archive view of list. The original file is never changed: the lifecycle is kept in data/assignments/.lifecycle/.\n" +
			"A done Assignment is kept for 48 hours and while its started agent has a register post; after that ply workspace clean deletes it, and its number is never given again: add numbers from data/assignments/.counter.\n" +
			"An Assignment added with --approval is an order that rests on the owner's answer to a question; show includes the recorded answer.\n" +
			"An agent session starts on one with the ply-assignment skill: /ply-assignment ASSIGNMENT-<n>.\n" +
			"A message between agents (ply agent message send) is an Assignment with to and from; show and list show them.\n" +
			"An Assignment may carry refs: free-text references to other work, such as ASSIGNMENT-7, plyapp:ASSIGNMENT-12 or PLAN-352 c3. Ply stores, shows and filters them (list --ref) and never resolves them.",
		Example: "  printf '%s\\n' 'Vis repo-tags i backlog list.' | ply assignment add --title 'Vis repo-tags' --repo ply --topic backlog\n" +
			"  ply assignment show ASSIGNMENT-7 --format json\n" +
			"  ply assignment take ASSIGNMENT-7 --revision 0 --as claude:<session-id>\n" +
			"  ply assignment done ASSIGNMENT-7\n" +
			"  ply assignment mark ASSIGNMENT-8 --read\n" +
			"  ply assignment list --project ply --view archive",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return assignmentInvalidArguments("unknown assignment command")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	// Flag errors from pflag repeat the raw input, so the detail names only the flag.
	command.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return assignmentInvalidArguments(flagErrorDetail(err))
	})

	var root, project, format, title, actor, claim, reason, approval string
	var since string
	var to, from, views []string
	var repos, topics, refs, projects []string
	var revision int
	var revoke, undelivered bool
	command.PersistentFlags().StringVar(&root, "workspace", "", "physical workspace root (default: the workspace containing the current directory)")
	addFlags := func(c *cobra.Command) *cobra.Command {
		c.Flags().StringVar(&project, "project", "", "Project ID (default: the Project whose wrapper contains the current directory)")
		c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
		command.AddCommand(c)
		return c
	}
	validate := func(positional int) cobra.PositionalArgs {
		return func(cmd *cobra.Command, args []string) error {
			if len(args) != positional {
				return assignmentInvalidArguments(fmt.Sprintf("expected %d positional arguments, got %d", positional, len(args)))
			}
			if format != "text" && format != "json" {
				return assignmentInvalidArguments("--format must be text or json")
			}
			return nil
		}
	}
	var resolved workspace.ProjectRecord
	var directory string
	// rooted is d at --workspace, once open has run.
	rooted := d
	rootedAt := func() (workspace.Dependencies, error) {
		if root == "" {
			return d, nil
		}
		at, err := workspace.AtRoot(d, root)
		if err != nil {
			return at, assignmentInvalidArguments("workspace must be its physical root")
		}
		return at, nil
	}
	open := func() (assignment.Store, error) {
		var err error
		if rooted, err = rootedAt(); err != nil {
			return assignment.Store{}, err
		}
		if resolved, err = resolveAssignmentProject(rooted, project); err != nil {
			return assignment.Store{}, err
		}
		if directory, err = resolved.Data().Assignments(); err != nil {
			return assignment.Store{}, err
		}
		return assignment.Open(directory), nil
	}
	render := func(cmd *cobra.Command, a assignment.Assignment, text func(io.Writer, assignment.Assignment) error) error {
		if format == "json" {
			return writeAssignmentJSON(cmd.OutOrStdout(), struct {
				Project    workspace.ProjectID   `json:"project"`
				Assignment assignment.Assignment `json:"assignment"`
			}{resolved.ID, a})
		}
		return text(cmd.OutOrStdout(), a)
	}

	addCommand := addFlags(&cobra.Command{
		Use:   "add --title <title> --repo <repo-id>... [--topic <topic>]... [--ref <ref>]... [--approval <hiq_id>=<option-id>]",
		Short: "Add an Assignment with text from stdin",
		Long: "Add an Assignment with the text read byte for byte from stdin (non-blank UTF-8, at most 64 KiB). Each --repo must be a repo ID of the Project. It prints the new ID.\n" +
			"Each --ref is one free-text reference, kept in the order given: at most 32 distinct refs, each one line of at most 200 characters without control characters.\n" +
			"--approval makes the Assignment an order that rests on the owner's answer to a question: the question ID and the option that is the yes, such as hiq_…=godta. Ply reads the question and refuses with " + classApprovalNotAccepted + ", storing nothing, unless the owner chose that option within the last 48 hours.\n" +
			"If the answer is lost, or add fails after the file may have been written, run list and look up the title before trying again.",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := validate(0)(cmd, args); err != nil {
				return err
			}
			if strings.TrimSpace(title) == "" {
				return assignmentInvalidArguments("--title is required")
			}
			if len(repos) == 0 {
				return assignmentInvalidArguments("--repo is required")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := open()
			if err != nil {
				return err
			}
			for _, repo := range repos {
				if !slices.Contains(resolved.RepoIDs, workspace.RepoID(strings.TrimSpace(repo))) {
					return assignmentInvalidArguments("--repo must be a repo ID of project " + string(resolved.ID))
				}
			}
			var order *assignment.Approval
			if cmd.Flags().Changed("approval") {
				if order, err = parseApproval(approval); err != nil {
					return err
				}
				if err := requireAccepted(rooted, order, now); err != nil {
					return err
				}
			}
			text, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), assignmentStdinLimit))
			if err != nil {
				return &assignment.Error{Class: assignment.ClassIOError, Detail: "read stdin"}
			}
			added, err := store.WithApproval(order).Add(title, string(text), repos, topics, refs...)
			if err != nil {
				return err
			}
			return render(cmd, added, func(out io.Writer, a assignment.Assignment) error {
				_, err := fmt.Fprintln(out, a.ID)
				return err
			})
		},
	})
	addCommand.Flags().StringVar(&title, "title", "", "one-line title")
	addCommand.Flags().StringArrayVar(&repos, "repo", nil, "repo ID of the Project the Assignment concerns (repeatable, at least one)")
	addCommand.Flags().StringArrayVar(&topics, "topic", nil, "topic (repeatable)")
	addCommand.Flags().StringArrayVar(&refs, "ref", nil, "free-text reference to other work (repeatable)")
	addCommand.Flags().StringVar(&approval, "approval", "", "the owner's answer the order rests on: <hiq_id>=<option-id>")

	addFlags(&cobra.Command{
		Use:   "show <ASSIGNMENT-n>",
		Short: "Show one Assignment with its text",
		Long: "Show one Assignment with its text, refs and lifecycle, including read_at (RFC3339 or null in JSON). A message also has to and from and, under delivery, every delivery attempt: at, session, pane, state, outcome and reason. Readers must accept outcomes and reasons they do not know.\n" +
			"The lifecycle has started_agent when ply agent assignment started an agent for the Assignment: name and project of the agent in the register, actor (<provider>:<session>) and by, the name of the registered agent that started it, left out when the starter was not registered. A later start replaces it; done keeps it. It is left out when no agent was started. Text has started_agent: <name> actor <actor> project <project> [by <by>].\n" +
			"An order shows its approval: the question, the accepted option, the time of the answer, and the owner’s comment as recorded when the order was created. Readers must accept statuses they do not know. Text has approval: <question> <option> <status> [<answered_at>] and, when the owner wrote one, approval comment: <text>.",
		Args: validate(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := open()
			if err != nil {
				return err
			}
			a, err := store.Read(args[0])
			if err != nil {
				return err
			}
			lifecycle, err := store.Lifecycle(args[0])
			if err != nil {
				return err
			}
			var attempts []agentmessage.Attempt
			if a.To != "" {
				if attempts, err = agentmessage.Log(directory, a.ID); err != nil {
					return err
				}
			}
			var order *shownApproval
			if a.Approval != nil {
				approval := a.Approval
				order = &shownApproval{QuestionID: approval.QuestionID, OptionID: approval.OptionID, Status: approvalAccepted, AnsweredOptionID: &approval.OptionID, AnsweredAt: &approval.AnsweredAt, Comment: approval.Comment}
			}
			shared := sharedExperience(resolved, strings.Join(append([]string{a.Title, a.Text}, a.Topics...), "\n"), a.Repos...)
			if format == "json" {

				a.Approval = nil
				return writeAssignmentJSON(cmd.OutOrStdout(), struct {
					Project    workspace.ProjectID    `json:"project"`
					Assignment assignment.Assignment  `json:"assignment"`
					Lifecycle  assignment.Lifecycle   `json:"lifecycle"`
					Approval   *shownApproval         `json:"approval,omitempty"`
					Delivery   []agentmessage.Attempt `json:"delivery,omitempty"`
					Knowledge  []knowledge.Item       `json:"knowledge,omitempty"`
				}{resolved.ID, a, lifecycle, order, attempts, shared})
			}
			return writeAssignmentText(cmd.OutOrStdout(), a, lifecycle, order, attempts, shared)
		},
	})

	// transition runs one lifecycle change and prints "<id> <event> revision <n>".
	transition := func(cmd *cobra.Command, id string, change func(assignment.Store) (assignment.Lifecycle, error)) error {
		store, err := open()
		if err != nil {
			return err
		}
		lifecycle, err := change(store)
		if err != nil {
			return err
		}
		if format == "json" {
			return writeAssignmentLifecycleJSON(cmd.OutOrStdout(), resolved.ID, id, lifecycle)
		}
		last := lifecycle.Events[len(lifecycle.Events)-1]
		var out string
		if last.Kind == assignment.EventTaken {
			out = fmt.Sprintf("%s taken claim %s revision %d\n", id, last.Claim, lifecycle.Revision)
		} else {
			out = fmt.Sprintf("%s %s revision %d\n", id, last.Kind, lifecycle.Revision)
		}
		_, err = io.WriteString(cmd.OutOrStdout(), out)
		return err
	}
	required := func(cmd *cobra.Command, names ...string) error {
		for _, name := range names {
			if !cmd.Flags().Changed(name) {
				return assignmentInvalidArguments("--" + name + " is required")
			}
		}
		return nil
	}

	takeCommand := addFlags(&cobra.Command{
		Use:   "take <ASSIGNMENT-n> --revision <r> [--as <actor>]",
		Short: "Take an available Assignment before working on it",
		Long: "Take an available Assignment for one agent. --revision is the lifecycle revision just read with show; a take with an older revision is refused, so of two simultaneous takes exactly one succeeds. --as is a one-line display label of at most 100 characters, such as claude:<session-id>.\n" +
			"It prints the new claim, which release and done need. If the answer is lost, run show: the holder label says whether the take succeeded.\n" +
			"A message from a wake job (refs loop:<project>/<job> and loop-run:<id>) is noted on that run with the actor and the time, so the session's writes become its material (see ply loop runs --help).",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := validate(1)(cmd, args); err != nil {
				return err
			}
			if err := required(cmd, "revision"); err != nil {
				return err
			}
			return sessionFlag(cmd, "as", &actor, assignmentInvalidArguments)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return transition(cmd, args[0], func(store assignment.Store) (assignment.Lifecycle, error) {
				lifecycle, err := store.Take(args[0], revision, actor)
				if err != nil {
					return lifecycle, err
				}
				if read, err := store.Read(args[0]); err == nil {
					noteLoopTake(rooted, cmd.ErrOrStderr(), string(resolved.ID), args[0], read.Refs, actor, now())
				} else {
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: the ply loop run of %s could not be noted: %v\n", args[0], err)
				}
				return lifecycle, nil
			})
		},
	})
	takeCommand.Flags().IntVar(&revision, "revision", 0, "lifecycle revision shown by show (required)")
	takeCommand.Flags().StringVar(&actor, "as", "", "display label of the agent taking it (default: this provider:session)")

	releaseCommand := addFlags(&cobra.Command{
		Use:   "release <ASSIGNMENT-n> (--claim <claim> | --revoke --revision <r> --as <actor> --reason <text>)",
		Short: "Give a taken Assignment back unfinished",
		Long: "With --claim the holder gives the Assignment back; it becomes available again. Repeating it right after it succeeded changes nothing.\n" +
			"With --revoke a human recovers an Assignment whose holder is gone: --revision is the revision shown by show, and --reason is one line of at most 200 characters. Agents do not revoke.",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := validate(1)(cmd, args); err != nil {
				return err
			}
			if cmd.Flags().Changed("claim") == revoke {
				return assignmentInvalidArguments("exactly one of --claim and --revoke is required")
			}
			if !revoke {
				for _, name := range []string{"revision", "as", "reason"} {
					if cmd.Flags().Changed(name) {
						return assignmentInvalidArguments("--revision, --as and --reason require --revoke")
					}
				}
				return nil
			}
			return required(cmd, "revision", "as", "reason")
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return transition(cmd, args[0], func(store assignment.Store) (assignment.Lifecycle, error) {
				if revoke {
					return store.Revoke(args[0], revision, actor, reason)
				}
				return store.Release(args[0], claim)
			})
		},
	})
	releaseCommand.Flags().StringVar(&claim, "claim", "", "claim printed by take")
	releaseCommand.Flags().BoolVar(&revoke, "revoke", false, "revoke the current claim (human recovery)")
	releaseCommand.Flags().IntVar(&revision, "revision", 0, "lifecycle revision shown by show (with --revoke)")
	releaseCommand.Flags().StringVar(&actor, "as", "", "display label of who revokes (with --revoke)")
	releaseCommand.Flags().StringVar(&reason, "reason", "", "why the claim is revoked (with --revoke)")

	doneCommand := addFlags(&cobra.Command{
		Use:   "done <ASSIGNMENT-n> [--claim <claim>]",
		Short: "Mark an Assignment done; it moves to the archive view",
		Long: "The holder or the agent that started the delegate marks the work done. In the same atomic write the Assignment leaves the available and taken views and appears in list --view archive. Done of an Assignment that started a delegate or reviewer still in its tab starts its close, as its own done post does (see ply agent close --when-idle). A closed delegate is retired when its starting Assignment is done and no open message to its name remains. Done is final; a follow-up is a new Assignment.\n" +
			"Without --claim, the session in CLAUDE_CODE_SESSION_ID or CODEX_THREAD_ID must hold the Assignment or be registered in its Project as the agent that started its delegate. With --claim the claim printed by take decides, whoever runs the command.\n" +
			"Repeating it changes nothing. On an uncertain result (result unknown, run show) run show before anything else.",
		Args: validate(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			holder := ""
			if !cmd.Flags().Changed("claim") {
				provider, session, err := optionalAgentSession()
				if err != nil {
					return assignmentInvalidArguments("both CLAUDE_CODE_SESSION_ID and CODEX_THREAD_ID are set; pass --claim")
				}
				if session == "" {
					return assignmentInvalidArguments("--claim is required outside an agent session")
				}
				holder = provider + ":" + session
			}
			return transition(cmd, args[0], func(store assignment.Store) (assignment.Lifecycle, error) {
				var lifecycle assignment.Lifecycle
				var err error
				if holder != "" {
					lifecycle, err = store.DoneBySession(args[0], holder, func() (string, error) {
						agents, err := register.store()
						if err != nil {
							return "", err
						}
						writer, err := origin.Find(origin.Surroundings{
							Actor: holder,
							Post: func(actor string) (origin.Agent, bool, error) {
								post, found, err := agents.Find(actor)
								return origin.Agent{Name: post.Name, Actor: post.Actor, Project: post.Project}, found, err
							},
						})
						if writer.Project != string(resolved.ID) {
							return "", err
						}
						return writer.Agent, err
					})
				} else {
					lifecycle, err = store.Done(args[0], claim)
				}
				if err == nil {
					register.workspace = rooted
					register.retireAfterDone(store, resolved.ID, args[0], cmd.ErrOrStderr())
					register.closeStartedAgent(store, resolved, args[0], cmd.ErrOrStderr())
				}
				return lifecycle, err
			})
		},
	})
	doneCommand.Flags().StringVar(&claim, "claim", "", "claim printed by take (default: the holder or the agent that started the delegate)")

	var read, unread bool
	markCommand := addFlags(&cobra.Command{
		Use:   "mark <ASSIGNMENT-n> (--read | --unread)",
		Short: "Mark a message to owner read or unread",
		Long:  "Set the read mark on a message to owner from outside an agent session. The Assignment can be available, taken or done. A changed mark updates updated_at for list --since.",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := validate(1)(cmd, args); err != nil {
				return err
			}
			if read == unread {
				return assignmentInvalidArguments("exactly one of --read and --unread is required")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, session, err := optionalAgentSession(); err != nil || session != "" || os.Getenv(loop.RunIDEnv) != "" {
				return assignmentInvalidArguments("mark must run outside an agent session")
			}
			store, err := open()
			if err != nil {
				return err
			}
			id := args[0]
			lifecycle, err := store.MarkRead(id, agentregister.OwnerName, read)
			if err != nil {
				return err
			}
			if format == "json" {
				return writeAssignmentLifecycleJSON(cmd.OutOrStdout(), resolved.ID, id, lifecycle)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s read_at:%s\n", id, assignmentReadAtText(lifecycle.ReadAt))
			return err
		},
	})
	markCommand.Flags().BoolVar(&read, "read", false, "mark as read")
	markCommand.Flags().BoolVar(&unread, "unread", false, "mark as unread")

	listCommand := &cobra.Command{
		Use:   "list [--view available|taken|archive|all]... [--ref <ref>]... [--to <name>]... [--from <name>]... [--since <RFC3339>] [--undelivered]",
		Short: "List Assignments by number, and files that cannot be read",
		Long: "List Assignments by view: available (default) are not taken and not done, taken are being worked on, archive are done, all is every view.\n" +
			"Repeat --view, --from or --to to match any value within that filter. A list with multiple views has views instead of view in JSON. Each Assignment appears once.\n" +
			"invalid lists the files the list read and could not use. A list reads only what it needs: the available and taken views read only open Assignments, and --to and --ref leave out an Assignment before its lifecycle is read. A lifecycle or delivery file whose Assignment is gone is ignored.\n" +
			"Text lines are <id> <created_at> <repos> <title>; other views than available add <state> <taken_at|done_at|-> before the title. A message has to:<name> from:<name> right before the title, an Assignment with refs has refs:<ref>,<ref> right before the title, and an Assignment Ply started an agent for has started_agent:<name> after refs, right before the title.\n" +
			"JSON items have read_at (RFC3339 or null) and, when Ply started an agent for the Assignment, started_agent as show gives it, also in the archive. Text lists show read_at for messages to owner. --since keeps items whose updated_at is after the timestamp. updated_at is the latest of the lifecycle change, the read mark and, for a message, its last logged delivery attempt (delivery.at); a run that only moves last_checked_at does not change it.\n" +
			"JSON items have delivery, null unless the item is a message: outcome and reason of the last delivery attempt, at, last_checked_at (the last time Ply tried with the same result), attempts and retry, true when Ply tries again by itself. outcome is delivered, not_delivered, unknown, stored_for_owner, stored_for_ply, none (no attempt logged) or log_unreadable. Readers must accept outcomes and reasons they do not know.\n" +
			"--from <name> keeps the messages from name and the Assignments whose started_agent has by name, the agent that started an agent for them with ply agent assignment.\n" +
			"--undelivered keeps the available messages that have not reached their recipient's terminal: outcome is not delivered or stored_for_owner. Their text lines have delivery:<outcome>[:<reason>] before to:. With --from <name> it is what a sender still waits to get delivered; --view taken --from <name> is what was taken and is not done.\n" +
			"With --ref only Assignments that carry that ref are listed, compared exactly; repeated, all must be present. An Assignment whose own ID is the ref also matches, so --ref ASSIGNMENT-7 lists ASSIGNMENT-7 and everything that refers to it. A ref is one line of at most 200 characters without control characters.\n" +
			"With --project repeated, the Assignments of every Project are listed in the order given, each as its own list would show it, and the filters apply to all: JSON has projects instead of project, project_outcomes lists each Project result, and every item and invalid entry has project_id. A Project whose Assignments cannot be read has one invalid entry with an empty file. Text lines start with the Project ID.",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := validate(0)(cmd, args); err != nil {
				return err
			}
			for _, flag := range []struct {
				name   string
				values []string
			}{{"project", projects}, {"view", views}, {"to", to}, {"from", from}} {
				if problem := repeatedFlagProblem(flag.name, flag.values); problem != "" {
					return assignmentInvalidArguments(problem)
				}
			}
			for _, view := range views {
				if !slices.Contains(assignment.Views, assignment.View(view)) {
					return assignmentInvalidArguments("--view must be available, taken, archive or all")
				}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			list := assignmentListing{filter: assignment.Filter{View: assignment.ViewAvailable, Refs: refs}, undelivered: undelivered}
			if len(views) == 1 {
				list.filter.View = assignment.View(views[0])
			} else if len(views) > 1 {
				list.filter.View = assignment.ViewAll
				for _, view := range views {
					list.filter.SelectedViews = append(list.filter.SelectedViews, assignment.View(view))
				}
			}
			if len(to) == 1 {
				list.filter.To = to[0]
			} else {
				list.filter.Recipients = to
			}
			if len(from) == 1 {
				list.filter.From = from[0]
			} else {
				list.filter.Senders = from
			}
			if cmd.Flags().Changed("since") {
				var err error
				if list.since, err = time.Parse(time.RFC3339, since); err != nil {
					return assignmentInvalidArguments("--since must be an RFC3339 timestamp")
				}
				list.bySince = true
			}
			if len(projects) > 1 {
				return listAssignmentsOfProjects(cmd.OutOrStdout(), rootedAt, projects, list, format)
			}
			project = strings.Join(projects, "")
			if _, err := open(); err != nil {
				return err
			}
			result, items, err := list.of(directory)
			if err != nil {
				return err
			}
			if format == "json" {
				return writeAssignmentJSON(cmd.OutOrStdout(), struct {
					Project workspace.ProjectID `json:"project"`
					assignmentListViews
					Items   []listedAssignment       `json:"items"`
					Invalid []assignment.InvalidFile `json:"invalid"`
				}{resolved.ID, list.views(), items, result.Invalid})
			}
			var out strings.Builder
			writeAssignmentListText(&out, "", result.View, items, result.Invalid)
			_, err = io.WriteString(cmd.OutOrStdout(), out.String())
			return err
		},
	}
	listCommand.Flags().StringArrayVar(&projects, "project", nil, "Project ID, repeatable (default: the Project whose wrapper contains the current directory)")
	listCommand.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	command.AddCommand(listCommand)
	listCommand.Flags().StringArrayVar(&to, "to", nil, "only messages to these recipients (repeatable)")
	listCommand.Flags().StringArrayVar(&from, "from", nil, "only messages from these senders and Assignments they started an agent for (repeatable)")
	listCommand.Flags().StringVar(&since, "since", "", "only Assignments updated after this RFC3339 timestamp")
	listCommand.Flags().BoolVar(&undelivered, "undelivered", false, "only available messages that have not reached their recipient's terminal")
	listCommand.Flags().StringArrayVar(&views, "view", nil, "available (default), taken, archive or all (repeatable)")
	listCommand.Flags().StringArrayVar(&refs, "ref", nil, "only Assignments that carry this ref or have it as ID (repeatable: all must be present)")
	return command
}

func repeatedFlagProblem(name string, values []string) string {
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			return "--" + name + " must not contain an empty value"
		}
		if seen[value] {
			return fmt.Sprintf("--%s repeats %q", name, value)
		}
		seen[value] = true
	}
	return ""
}

// assignmentListing is what list keeps of one Project's Assignments.
type assignmentListing struct {
	filter      assignment.Filter
	since       time.Time
	bySince     bool
	undelivered bool
}

type assignmentListViews struct {
	View  assignment.View   `json:"view,omitempty"`
	Views []assignment.View `json:"views,omitempty"`
}

func (l assignmentListing) views() assignmentListViews {
	if len(l.filter.SelectedViews) > 0 {
		return assignmentListViews{Views: l.filter.SelectedViews}
	}
	return assignmentListViews{View: l.filter.View}
}

func (l assignmentListing) of(directory string) (assignment.ViewResult, []listedAssignment, error) {
	store := assignment.Open(directory)
	var result assignment.ViewResult
	var err error
	if l.filter.View == assignment.ViewAvailable || l.filter.View == assignment.ViewTaken ||
		len(l.filter.SelectedViews) > 0 && !slices.Contains(l.filter.SelectedViews, assignment.ViewArchive) &&
			!slices.Contains(l.filter.SelectedViews, assignment.ViewAll) {
		result, err = store.ListOpen(l.filter)
	} else {
		result, err = store.ListAll(l.filter)
	}
	if err != nil {
		return result, nil, err
	}
	items := []listedAssignment{}
	for _, item := range result.Items {
		listed, updated, stored := listedWithDelivery(directory, item)
		if !stored || l.bySince && !updated.After(l.since) {
			continue
		}
		if !l.undelivered || listed.undelivered() {
			items = append(items, listed)
		}
	}
	return result, items, nil
}

// projectListedAssignment and projectInvalidFile are the rows of a list of
// several Projects.
type projectListedAssignment struct {
	ProjectID workspace.ProjectID `json:"project_id"`
	listedAssignment
}

type projectInvalidFile struct {
	ProjectID workspace.ProjectID `json:"project_id"`
	assignment.InvalidFile
}

func listAssignmentsOfProjects(stdout io.Writer, rootedAt func() (workspace.Dependencies, error), projects []string, list assignmentListing, format string) error {
	d, err := rootedAt()
	if err != nil {
		return err
	}
	records, _, err := workspace.ResolveDefinedProjectsWithRoot(d, projects)
	if err != nil {
		return err
	}

	ids := []workspace.ProjectID{}
	items := []projectListedAssignment{}
	invalid := []projectInvalidFile{}
	var out strings.Builder
	outcomes := make([]workspace.ProjectOutcome, 0, len(records))
	for _, record := range records {
		ids = append(ids, record.ID)
		result, listed, err := listProjectAssignments(record, list)
		var code string
		if typed, ok := errors.AsType[*assignment.Error](err); ok {
			code = typed.Class
		}
		outcomes = append(outcomes, workspace.NewProjectOutcome(record.ID, code, err))
		var refused *assignment.Error
		if errors.As(err, &refused) && refused.Class == assignment.ClassInvalidArguments {
			return err
		}
		if err != nil {
			result.Invalid, listed = []assignment.InvalidFile{{Error: err.Error()}}, nil
		}
		for _, item := range listed {
			items = append(items, projectListedAssignment{record.ID, item})
		}
		for _, file := range result.Invalid {
			invalid = append(invalid, projectInvalidFile{record.ID, file})
		}
		writeAssignmentListText(&out, string(record.ID)+" ", list.filter.View, listed, result.Invalid)
	}
	if format == "json" {
		return writeAssignmentJSON(stdout, struct {
			Projects        []workspace.ProjectID      `json:"projects"`
			ProjectOutcomes []workspace.ProjectOutcome `json:"project_outcomes"`
			assignmentListViews
			Items   []projectListedAssignment `json:"items"`
			Invalid []projectInvalidFile      `json:"invalid"`
		}{ids, outcomes, list.views(), items, invalid})
	}
	_, err = io.WriteString(stdout, out.String())
	return err
}

func listProjectAssignments(record workspace.ProjectRecord, list assignmentListing) (assignment.ViewResult, []listedAssignment, error) {
	directory, err := record.Data().Assignments()
	if err != nil {
		return assignment.ViewResult{}, nil, err
	}
	return list.of(directory)
}

func writeAssignmentListText(out *strings.Builder, prefix string, view assignment.View, items []listedAssignment, invalid []assignment.InvalidFile) {
	for _, listed := range items {
		item := listed.ViewItem
		title := item.Title
		if item.StartedAgent != nil {
			title = "started_agent:" + item.StartedAgent.Name + " " + title
		}
		if len(item.Refs) > 0 {
			title = "refs:" + strings.Join(item.Refs, ",") + " " + title
		}
		if item.To != "" {
			title = "to:" + item.To + " from:" + item.From + " " + title
		}
		if listed.undelivered() {
			delivery := "delivery:" + listed.Delivery.Outcome
			if listed.Delivery.Reason != "" {
				delivery += ":" + listed.Delivery.Reason
			}
			title = delivery + " " + title
		}
		if item.To == agentregister.OwnerName {
			title = "read_at:" + assignmentReadAtText(item.ReadAt) + " " + title
		}
		if view == assignment.ViewAvailable {
			fmt.Fprintf(out, "%s%s %s %s %s\n", prefix, item.ID, item.CreatedAt, strings.Join(item.Repos, ","), title)
			continue
		}
		at := cmp.Or(item.DoneAt, item.TakenAt, "-")
		fmt.Fprintf(out, "%s%s %s %s %s %s %s\n", prefix, item.ID, item.CreatedAt, strings.Join(item.Repos, ","), item.State, at, title)
	}
	for _, file := range invalid {
		fmt.Fprintf(out, "%sinvalid: %s: %s\n", prefix, file.File, file.Error)
	}
}

// listedAssignment is one item of list: the Assignment with its state and,
// for a message, its delivery.
type listedAssignment struct {
	assignment.ViewItem
	Delivery *agentmessage.Status `json:"delivery"`
}

func listedWithDelivery(directory string, item assignment.ViewItem) (listed listedAssignment, updated time.Time, stored bool) {
	listed = listedAssignment{ViewItem: item}
	updated, _ = time.Parse(time.RFC3339, item.UpdatedAt) // validated store timestamp
	if item.To == "" {
		return listed, updated, true
	}
	status, err := agentmessage.StatusOf(directory, item)
	var removed *assignment.Error
	if errors.As(err, &removed) && removed.Class == assignment.ClassNotFound {
		return listedAssignment{}, time.Time{}, false
	}
	if err != nil {
		// One unreadable log does not stop the listing; show says why.
		status = agentmessage.Status{Outcome: agentmessage.OutcomeLogUnreadable}
	}
	listed.Delivery = &status
	// A delivery attempt changes the message as a reader sees it.
	if at, err := time.Parse(time.RFC3339, status.At); err == nil && at.After(updated) {
		updated = at
		listed.UpdatedAt = at.Format(time.RFC3339Nano)
	}
	return listed, updated, true
}

func (l listedAssignment) undelivered() bool {
	return l.Delivery != nil && l.Delivery.Undelivered(l.State)
}

func writeAssignmentLifecycleJSON(out io.Writer, project workspace.ProjectID, id string, lifecycle assignment.Lifecycle) error {
	return writeAssignmentJSON(out, struct {
		Project   workspace.ProjectID  `json:"project"`
		ID        string               `json:"id"`
		Lifecycle assignment.Lifecycle `json:"lifecycle"`
	}{project, id, lifecycle})
}

func assignmentReadAtText(at *time.Time) string {
	if at == nil {
		return "-"
	}
	return at.Format(time.RFC3339Nano)
}

// resolveAssignmentProject maps Project lookup failures to fixed details
// without paths, as the backlog command does.
func resolveAssignmentProject(d workspace.Dependencies, value string) (workspace.ProjectRecord, error) {
	project, err := workspace.ResolveDefinedProject(d, workspace.ProjectID(value))
	if err == nil {
		return project, nil
	}
	return workspace.ProjectRecord{}, assignmentProjectError(value, err)
}

func assignmentProjectError(value string, err error) error {
	subject := "project " + value
	if value == "" {
		subject = "the project of the current directory"
	}
	var projectError *workspace.ProjectError
	switch {
	case errors.As(err, &projectError) && projectError.Class == workspace.ErrorProjectNotFound:
		return &workspace.ProjectError{Class: workspace.ErrorProjectNotFound, Detail: subject + " is not registered"}
	case errors.As(err, &projectError) && projectError.Class == workspace.ErrorProjectInvalidArguments && value == "":
		// The selection detail only counts Projects; it carries no path.
		return &workspace.ProjectError{Class: projectError.Class, Detail: projectError.Detail}
	case errors.As(err, &projectError):
		return &workspace.ProjectError{Class: projectError.Class, Detail: "could not resolve " + subject}
	}
	return &assignment.Error{Class: assignment.ClassIOError, Detail: "could not resolve " + subject}
}

// writeAssignmentText writes a with its text and, after a blank line, any
// shared experience. A message also has its recipient, sender and attempts,
// and an order its approval.
func writeAssignmentText(out io.Writer, a assignment.Assignment, l assignment.Lifecycle, order *shownApproval, attempts []agentmessage.Attempt, shared []knowledge.Item) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s\nrepos: %s\ntopics: %s\n", a.ID, a.Title, strings.Join(a.Repos, ", "), strings.Join(a.Topics, ", "))
	if a.To != "" {
		fmt.Fprintf(&b, "to: %s\nfrom: %s\n", a.To, a.From)
	}
	if a.To == agentregister.OwnerName {
		fmt.Fprintf(&b, "read_at: %s\n", assignmentReadAtText(l.ReadAt))
	}
	if len(a.Refs) > 0 {
		fmt.Fprintf(&b, "refs: %s\n", strings.Join(a.Refs, ", "))
	}
	if order != nil {
		fmt.Fprintf(&b, "approval: %s\n", approvalText(*order))
		if order.Comment != nil {
			fmt.Fprintf(&b, "approval comment: %s\n", *order.Comment)
		}
	}
	fmt.Fprintf(&b, "created: %s\nstate: %s\n", a.CreatedAt, lifecycleText(l))
	if started := l.StartedAgent; started != nil {
		fmt.Fprintf(&b, "started_agent: %s actor %s project %s", started.Name, started.Actor, started.Project)
		if started.By != "" {
			fmt.Fprintf(&b, " by %s", started.By)
		}
		b.WriteString("\n")
	}
	for _, attempt := range attempts {
		fmt.Fprintf(&b, "delivery: %s %s\n", attempt.At, deliveryText(attempt))
	}
	fmt.Fprintf(&b, "\n%s", a.Text)
	if len(shared) > 0 {
		if !strings.HasSuffix(a.Text, "\n") {
			b.WriteString("\n")
		}
		b.WriteString("\n")
		writeSharedExperience(&b, shared)
	}
	_, err := io.WriteString(out, b.String())
	return err
}

func lifecycleText(l assignment.Lifecycle) string {
	switch {
	case l.Holder != nil:
		return fmt.Sprintf("taken by %s since %s (revision %d, claim %s)", l.Holder.Actor, l.Holder.TakenAt, l.Revision, l.Holder.Claim)
	case l.Done != nil:
		return fmt.Sprintf("done by %s at %s (revision %d)", l.Done.Actor, l.Done.At, l.Revision)
	}
	return fmt.Sprintf("%s (revision %d)", l.State, l.Revision)
}

func assignmentInvalidArguments(detail string) error {
	return &assignment.Error{Class: assignment.ClassInvalidArguments, Detail: detail}
}

func writeAssignmentJSON(out io.Writer, value any) error {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return err
	}
	_, err := out.Write(buffer.Bytes())
	return err
}

func init() {
	RootCmd.AddCommand(newAssignmentCommand(systemAgentRegisterDependencies()))
}
