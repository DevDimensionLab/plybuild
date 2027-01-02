package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/adapter/filesystem"
	"github.com/devdimensionlab/plybuild/internal/adapter/process"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentstatus"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/delivery"
	"github.com/devdimensionlab/plybuild/internal/engagement"
	"github.com/devdimensionlab/plybuild/internal/gitrepo"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/machine"
	"github.com/devdimensionlab/plybuild/internal/origin"
	"github.com/devdimensionlab/plybuild/internal/plan"
	"github.com/devdimensionlab/plybuild/internal/projectdata"
	"github.com/devdimensionlab/plybuild/internal/publication"
	"github.com/devdimensionlab/plybuild/internal/taskactor"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workmeasure"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
	"github.com/spf13/cobra"
)

// backlogStdinLimit reads one byte past the store's 64 KiB text limit so the
// store, not the CLI, rejects oversized text.
const backlogStdinLimit = 64*1024 + 1

func backlogItemCanRequestWake(item backlog.Item) bool {
	return item.Status == backlog.StatusOpen && item.Agent != ""
}

type pipelineReaders struct {
	agentsWithContext func(workspace.ProjectRecord) (pipelineAgents, error)
	now               func() time.Time
	agents            func(workspace.ProjectRecord) (pipelineAgents, error)
	jobs              func() (machine.Queue, error)
	completedJobs     func() (machine.CompletedJobs, error)
	sessions          workmeasure.Sessions
}

type pipelineAgents struct {
	all      []agentregister.Agent
	workers  []agentregister.Agent
	planners []agentregister.Agent
	observed []agentregister.Agent
}

type pipelineWorker struct {
	Name           string   `json:"name"`
	Actor          string   `json:"actor"`
	Role           string   `json:"role"`
	StartedByAgent string   `json:"started_by_agent"`
	Epic           string   `json:"epic"`
	Items          []string `json:"items"`
}

type pipelinePlanner struct {
	Agent    string              `json:"agent"`
	Plan     *agentregister.Plan `json:"plan"`
	Title    *string             `json:"title"`
	Since    string              `json:"since"`
	observed pipelineAgentObservation
}

func systemPipelineReaders() pipelineReaders {
	return pipelineReaders{
		agentsWithContext: func(project workspace.ProjectRecord) (pipelineAgents, error) {
			return readPipelineAgentsObserved(systemAgentRegisterDependencies(), project, true)
		},
		agents: func(project workspace.ProjectRecord) (pipelineAgents, error) {
			return readPipelineAgents(systemAgentRegisterDependencies(), project)
		},
		jobs: func() (machine.Queue, error) {
			dir, err := machine.DefaultQueueDir(os.Getenv, machine.AccountHome)
			if err != nil {
				return machine.Queue{}, err
			}
			return machine.ReadQueue(dir, time.Now())
		},
		completedJobs: func() (machine.CompletedJobs, error) {
			dir, err := machine.DefaultQueueDir(os.Getenv, machine.AccountHome)
			if err != nil {
				return machine.CompletedJobs{}, err
			}
			return machine.ReadCompletedJobs(dir)
		},
		sessions: workmeasure.SystemSessions(os.Getenv),
	}
}

func newBacklogCommand(dependencies workspace.Dependencies) *cobra.Command {
	return newBacklogCommandReading(dependencies, systemPipelineReaders())
}

func newBacklogCommandReading(dependencies workspace.Dependencies, readers pipelineReaders) *cobra.Command {
	var root string
	resolveWorkspace := func() (workspace.Dependencies, error) {
		if root == "" {
			return dependencies, nil
		}
		d, err := workspace.AtRoot(dependencies, root)
		if err != nil {
			return workspace.Dependencies{}, backlogInvalidArguments("workspace must be its physical root")
		}
		return d, nil
	}
	command := newBacklogCommandWithDirectory(dependencies.Files, func(project string) (backlogPaths, error) {
		d, err := resolveWorkspace()
		if err != nil {
			return backlogPaths{}, err
		}
		paths, err := backlogDirectory(func(id workspace.ProjectID) (workspace.ProjectResult, error) {
			return workspace.ShowProject(d, id)
		}, readers)(project)
		paths.origin = func() *origin.Origin { return writeOrigin(d, systemAbsoluteStateDirectory) }
		paths.material = func(warnings io.Writer, material loop.Material) { recordLoopMaterial(d, warnings, material) }
		return paths, err
	})
	addBacklogRecordingCommands(command, resolveWorkspace, readers)
	command.PersistentFlags().StringVar(&root, "workspace", "", "physical workspace root (default: the workspace containing the current directory)")
	return command
}

// backlogPaths are the directories and repo IDs of one project's backlog.
// waitingOnOwner reads the IDs of the backlog items named by a question of the
// project that waits for an answer, inWork those named by an active Epic of
// the project.
type backlogPaths struct {
	directory, archive, directions, wrapper, workspace string
	members                                            []workspace.RepoID
	repos                                              []workspace.RepoRecord
	work                                               func() (workspace.ProjectWork, error)
	waitingOnOwner, inWork                             func() (map[string]bool, error)
	// deliveries reads the project's delivery records.
	deliveries func() ([]delivery.Record, error)
	agents     func() (pipelineAgents, error)
	// taken reads the taken Assignments of the project.
	taken   func() ([]assignment.ViewItem, error)
	wakeJob func(project, id string) (loop.Job, error)
	plan    func(agentregister.Plan) (plan.View, error)
	// jobs reads the heavy jobs that run or wait on this machine, and
	// completedJobs those that completed.
	jobs          func() (machine.Queue, error)
	completedJobs func() (machine.CompletedJobs, error)
	// questions reads the project's questions that wait for an answer,
	// review the review package a publication key names, assignment one
	// Assignment of the project, wakeJobs its wake jobs and lastRun the latest
	// run of one of them.
	questions  func() ([]humaninput.Question, error)
	review     func(key string) (*publication.View, error)
	assignment func(id string) (assignment.Assignment, assignment.Lifecycle, error)
	wakeJobs   func() ([]loop.Job, error)
	lastRun    func(job string) (*loop.Run, error)
	now        func() time.Time
	// projects opens the active backlog of another Project in the same workspace.
	projects     func(string) (backlog.Store, error)
	measurements func() (string, error)
	assignments  workmeasure.Assignments
	bindings     workmeasure.Bindings
	// origin is who writes now, stored as created_by by add; nil stores none.
	origin func() *origin.Origin
	// material records an item written on the ply loop run it belongs to.
	material func(io.Writer, loop.Material)
}

// newBacklogCommandWithDirectory builds `ply backlog`; resolve maps a project ID
// to its backlog and archive directories, its wrapper and its repo IDs.
func newBacklogCommandWithDirectory(files workspace.FileSystem, resolve func(string) (backlogPaths, error)) *cobra.Command {
	backlogCommand := &cobra.Command{
		Use:     "backlog",
		Short:   "Read, append to and set status in a project backlog",
		Long:    "Read, append to and set the status (open or done) of items in the backlog of a project registered in the containing Ply workspace.\nItems live as one JSON file each in <project wrapper>/data/backlog/. Item and note text is read from stdin. add requires --agent with a name from ply agent definition list --project <project>, and either --repo with a repo ID of the project (repeatable) or --no-repo for an item that concerns no repo. add --topic sets topics at creation. add stores who created the item as created_by, with the fields Ply can find and the rest left out: agent (the session's name in the agent register), actor (<provider>:<session>), project (the Project of that post), loop_job and loop_run (a running ply loop run from PLY_LOOP_RUN_ID) and assignments (the Assignments the session holds in project; without project there are none); add --created-by-owner stores owner: true alone instead, whatever session or loop run the process is in, and an item added without the flag outside a session has no created_by; later writes and archive keep it. Each write records the item as material on the ply loop run it belongs to (see ply loop runs --help). search finds items containing every search word in the title or text. agent changes that name on an existing item. note --author records who wrote it, and tags replaces the item's repo and topic lists. status records each change with its time in the item's status_changes. archive moves a done item into a named group in <project wrapper>/data/backlog-archive/ and keeps its status changes and assessments; groups and group read them. add --file instead stores a copy of that file and leaves the text empty. attach adds copies of one or more files to an existing item in argument order without changing it; it stops at the first failure, keeps the files attached before it and reports how many. attachments lists them and show includes them. archive deletes the item's image attachments (.jpg, .jpeg, .png, .gif, .webp, .heic) after the archived entry is written and refuses an item with any other attachment; the file of add --file is the item's text and is archived with it. type sets or clears the item type; add --type sets it on creation and list --type filters by exact type. assess appends an assessment with its outcome (" + backlog.OutcomeValues + ") and reason to the item's assessment log, which only grows. automation is derived from the latest assessment, yes for ready and no for every other outcome, and list --automation filters by it.\nexport reads all active items and archive groups for one project. JSON includes active items as in show, archive groups as in group, and invalid files as in list and groups.\nlist, show and export compute the item's phase; it is never stored, and list --phase filters by it. The first rule that holds decides: done when the status is done; waiting_on_owner when a question of the project that waits for an answer names the item (ply human-input ask with backlog_items); in_work when an active Epic of the project names the item (ply workspace epic create --backlog-item or epic backlog-items), so it falls back when the Epic is integrated or discarded; when the Epics cannot be read, a warning on stderr says so and no item is in_work; waiting_on_item when the item set by ply backlog wait is open, also an item in another project (an item there that cannot be read is not open); new when the item has no assessment, someone other than the author of the latest assessment wrote a note after it, or the latest assessment is other_owner by another agent than the item's, as after ply backlog agent moved it; otherwise the outcome of the latest assessment. The author of an assessment is its agent; a note by a loop job (author loop:<job>) never counts, and a note by anyone else, also without an author, counts when its time is later than the assessment's.\nqueue reads and edits the owner's queue of the project, the order the plan agents take items in (see ply backlog queue --help).\ndirection reads and edits the project's directions, the development goals the plan agents prioritize by, and directions replaces the directions an item serves; list --direction filters by one (see ply backlog direction --help).\nAfter writing an open item with an agent and releasing the backlog lock, Ply requests that agent’s wake job in this project when one exists. A request failure prints a warning on stderr and leaves the item written.\n--workspace selects a workspace by its physical root instead of the current directory.",
		Example: "  ply backlog list --project ply\n  ply backlog export --project ply --format json\n  echo 'Text' | ply backlog add --project ply --agent plybuild-plan --repo ply --title 'Title' --type feil\n  ply backlog type --project ply 20261104-47530e79 funksjon\n  ply backlog list --project ply --type funksjon\n  ply backlog assess --project ply 20261104-47530e79 --outcome ready --why 'Small fix in one function' --agent plybuild-plan --next 'Add a regression test'\n  ply backlog list --project ply --phase ready\n  ply backlog list --project ply --automation yes\n  ply backlog --workspace ~/ws add --project ply --agent plybuild-plan --no-repo --title 'Spec' --file 'my spec.md'\n  ply backlog attach --project ply 20261104-47530e79 trace.png 'my log.txt'\n  ply backlog attachments --project ply --format json 20261104-47530e79\n  echo 'Note' | ply backlog note --project ply 20261104-47530e79\n  ply backlog status --project ply --value done 20261104-47530e79\n  ply backlog tags --project ply --repo ply --topic 'Web app' 20261104-47530e79\n  ply backlog list --project ply --repo ply --topic 'web app'\n  ply backlog archive --project ply --group backlog-kjerne --new-group 20261104-47530e79\n  ply backlog groups --project ply\n  ply backlog group --project ply backlog-kjerne",
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			return nil
		},
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return backlogInvalidArguments("unknown backlog command")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	// Flag errors from pflag repeat the raw input, so the detail names only the flag.
	backlogCommand.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return backlogInvalidArguments(flagErrorDetail(err))
	})

	var project, format, title, value, filter, searchStatus, file, author, repoFilter, topicFilter string
	var agent, agentFilter, priority, priorityFilter, itemType, typeFilter string
	var automationFilter, phaseFilter, outcome, removedValue, why, job, checked, next, directionFilter string
	var repos, topics []string
	var clearTags, clearPriority, clearType, noRepo, createdByOwner bool
	var noteNumber, limit int
	addFlags := func(command *cobra.Command) *cobra.Command {
		command.Flags().StringVar(&project, "project", "", "project ID")
		command.Flags().StringVar(&format, "format", "text", "output format (text or json)")
		return command
	}
	validate := func(positional int) cobra.PositionalArgs {
		return func(cmd *cobra.Command, args []string) error {
			if len(args) != positional {
				return backlogInvalidArguments(fmt.Sprintf("expected %d positional arguments, got %d", positional, len(args)))
			}
			if project == "" {
				return backlogInvalidArguments("--project is required")
			}
			if format != "text" && format != "json" {
				return backlogInvalidArguments("--format must be text or json")
			}
			return nil
		}
	}
	var members []workspace.RepoID
	var paths backlogPaths
	open := func() (backlog.Store, error) {
		var err error
		if paths, err = resolve(project); err != nil {
			return backlog.Store{}, err
		}
		members = paths.members
		return backlog.Open(paths.directory).WithProjects(paths.projects), nil
	}
	var itemWritten bool
	openForWrite := func(cmd *cobra.Command) (backlog.Store, error) {
		store, err := open()
		if err != nil {
			return store, err
		}
		return store.WithItemWritten(func(item backlog.Item) {
			itemWritten = true
			if !backlogItemCanRequestWake(item) {
				return
			}
			jobs, err := loop.Open(project, projectdata.For(project, paths.wrapper))
			if err == nil {
				err = jobs.RequestWake(item.Agent)
			}
			warnWakeRequest(cmd.ErrOrStderr(), project, err)
		}), nil
	}
	agentListCommand := func() string {
		return "ply agent definition list --project " + project
	}
	checkProjectAgent := func(name string) error {
		defs, err := readAgentDefinitions(paths.workspace)
		if err != nil {
			return &backlog.Error{Class: backlog.ClassIOError, Detail: "could not read agent definitions for project " + project}
		}
		p, err := selectAgentProject(defs, project)
		if err != nil {
			return err
		}
		if len(p.Agents) == 0 {
			return backlogInvalidArguments("no agent definitions in project " + project + ". Run " + agentListCommand())
		}
		names := make([]string, 0, len(p.Agents))
		for _, definition := range p.Agents {
			if definition.Name == name {
				return nil
			}
			names = append(names, definition.Name)
		}
		slices.Sort(names)
		return backlogInvalidArguments(fmt.Sprintf("unknown agent %q in project %s. Valid names are %s", name, project, strings.Join(names, ", ")))
	}
	checkMembers := func() error {
		for _, repo := range repos {
			if !slices.Contains(members, workspace.RepoID(strings.TrimSpace(repo))) {
				return backlogInvalidArguments("--repo must be a repo ID of project " + project)
			}
		}
		return nil
	}
	readText := func(cmd *cobra.Command) (string, error) {
		text, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), backlogStdinLimit))
		if err != nil {
			return "", &backlog.Error{Class: backlog.ClassIOError, Detail: "read stdin"}
		}
		return string(text), nil
	}
	// Read the project's question inventory only when computing phases.
	waitingOnOwner := func() (map[string]bool, error) {
		if paths.waitingOnOwner != nil {
			if waiting, err := paths.waitingOnOwner(); err == nil {
				return waiting, nil
			}
		}
		return nil, &backlog.Error{Class: backlog.ClassIOError, Detail: "could not read the questions of project " + project}
	}
	// inWork reads the items an active Epic of the project names. When the
	// Epics cannot be read, no item is in_work and a warning on stderr says so.
	inWork := func(cmd *cobra.Command) map[string]bool {
		if paths.inWork == nil {
			return nil
		}
		items, err := paths.inWork()
		if err != nil {
			fmt.Fprintln(cmd.ErrOrStderr(), "warning: the Epics of project "+project+" could not be read; no item is shown in phase in_work")
			return nil
		}
		return items
	}
	wrote := func(cmd *cobra.Command, effect loop.Effect, id string) {
		if paths.material != nil {
			paths.material(cmd.ErrOrStderr(), loop.Material{Effect: effect, Kind: loop.BacklogItemMaterial, Project: project, ID: id})
		}
	}
	changedItem := func(cmd *cobra.Command, id string) {
		if itemWritten {
			wrote(cmd, loop.Changed, id)
		}
	}
	renderItem := func(cmd *cobra.Command, store backlog.Store, item backlog.Item) error {
		if format == "json" {
			return writeBacklogJSON(cmd.OutOrStdout(), newBacklogItemView(item, ""))
		}
		return writeBacklogItemText(cmd.OutOrStdout(), store, item, "", nil)
	}
	// renderAttached prints the item with its attachments; show passes the phase, attach none.
	renderAttached := func(cmd *cobra.Command, store backlog.Store, item backlog.Item, phase backlog.Phase, attachments []backlog.Attachment) error {
		if format != "json" {
			return writeBacklogItemText(cmd.OutOrStdout(), store, item, phase, attachments)
		}
		view, err := newBacklogAttachedItemView(store, item, phase, attachments)
		if err != nil {
			return err
		}
		return writeBacklogJSON(cmd.OutOrStdout(), view)
	}

	renderList := func(cmd *cobra.Command, status string, result backlog.ListResult) error {
		if format == "json" {
			return writeBacklogJSON(cmd.OutOrStdout(), struct {
				Project string `json:"project"`
				backlog.ListResult
			}{project, result})
		}
		return writeBacklogListText(cmd.OutOrStdout(), project, status, result)
	}

	listCommand := addFlags(&cobra.Command{
		Use:   "list",
		Short: "List backlog items, optionally filtering by status, repo, topic, agent, priority, type, phase, automation or direction",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := validate(0)(cmd, args); err != nil {
				return err
			}
			if cmd.Flags().Changed("status") && !validBacklogStatus(filter) {
				return backlogInvalidArguments("--status must be open or done")
			}
			if err := backlog.ValidateAgent(agentFilter); err != nil {
				return err
			}
			if cmd.Flags().Changed("phase") && !backlog.ValidPhase(backlog.Phase(phaseFilter)) {
				return backlogInvalidArguments("--phase must be one of " + backlog.PhaseValues)
			}
			if cmd.Flags().Changed("direction") && !backlog.ValidID(directionFilter) {
				return backlogInvalidArguments("--direction must be a direction id")
			}
			return backlog.Priority(priorityFilter).ValidateStored()
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := open()
			if err != nil {
				return err
			}
			result, err := store.List()
			if err != nil {
				return err
			}
			waiting, err := waitingOnOwner()
			if err != nil {
				return err
			}
			result.SetPhases(waiting, inWork(cmd))
			var matchAgent *string
			if cmd.Flags().Changed("agent") {
				matchAgent = &agentFilter
			}
			var matchPriority *backlog.Priority
			if cmd.Flags().Changed("priority") {
				p := backlog.Priority(priorityFilter)
				matchPriority = &p
			}
			var matchType *backlog.Type
			if cmd.Flags().Changed("type") {
				value := backlog.Type(typeFilter)
				matchType = &value
			}
			var matchAutomation *backlog.Automation
			if cmd.Flags().Changed("automation") {
				value := backlog.Automation(automationFilter)
				matchAutomation = &value
			}
			result.Items = filterBacklogItems(result.Items, backlog.Status(filter), repoFilter, topicFilter, matchAgent, matchPriority, matchType, matchAutomation)
			if cmd.Flags().Changed("phase") {
				result.Items = slices.DeleteFunc(result.Items, func(item backlog.Summary) bool { return item.Phase != backlog.Phase(phaseFilter) })
			}
			if cmd.Flags().Changed("direction") {
				result.Items = slices.DeleteFunc(result.Items, func(item backlog.Summary) bool { return !slices.Contains(item.Directions, directionFilter) })
			}
			return renderList(cmd, filter, result)
		},
	})
	listCommand.Flags().StringVar(&filter, "status", "", "only items with this status (open or done)")
	listCommand.Flags().StringVar(&repoFilter, "repo", "", "only items tagged with this repo ID")
	listCommand.Flags().StringVar(&topicFilter, "topic", "", "only items tagged with this topic, ignoring case")
	listCommand.Flags().StringVar(&agentFilter, "agent", "", "only items with this exact agent name")
	listCommand.Flags().StringVar(&priorityFilter, "priority", "", "only items with this exact priority (1 to 10)")
	listCommand.Flags().StringVar(&typeFilter, "type", "", `only items with this exact type (use --type "" for items without a type)`)
	listCommand.Flags().StringVar(&phaseFilter, "phase", "", "only items in this phase ("+backlog.PhaseValues+")")
	listCommand.Flags().StringVar(&directionFilter, "direction", "", "only items that name this direction")
	listCommand.Flags().StringVar(&automationFilter, "automation", "", `only items whose latest assessment gives this automation value: yes for the outcome ready, no for every other outcome (use --automation "" for items without an assessment)`)
	searchCommand := addFlags(&cobra.Command{
		Use:   "search <word>...",
		Short: "Search backlog titles and text",
		Long:  "List backlog items whose title or text contains every search word, ignoring case. By default, search includes both open and done items. Output uses the same format as backlog list.",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 || slices.ContainsFunc(args, func(word string) bool { return strings.TrimSpace(word) == "" }) {
				return backlogInvalidArguments("provide one or more non-blank search words")
			}
			if searchStatus != "all" && !validBacklogStatus(searchStatus) {
				return backlogInvalidArguments("--status must be open, done or all")
			}
			return validate(len(args))(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := open()
			if err != nil {
				return err
			}
			waiting, err := waitingOnOwner()
			if err != nil {
				return err
			}
			result, err := store.ListMatching(args, waiting, inWork(cmd))
			if err != nil {
				return err
			}
			if searchStatus == "all" {
				return renderList(cmd, "", result)
			}
			result.Items = slices.DeleteFunc(result.Items, func(item backlog.Summary) bool {
				return item.Status != backlog.Status(searchStatus)
			})
			return renderList(cmd, searchStatus, result)
		},
	})
	searchCommand.Flags().StringVar(&searchStatus, "status", "all", "which item statuses to search (open, done or all)")
	showCommand := addFlags(&cobra.Command{
		Use:   "show <item-id>",
		Short: "Show one active or archived backlog item",
		Args:  validate(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := open()
			if err != nil {
				return err
			}
			item, err := store.Read(args[0])
			if err != nil {
				if failure, ok := errors.AsType[*backlog.Error](err); !ok || failure.Class != backlog.ClassItemNotFound {
					return err
				}
				archive := backlog.OpenArchive(paths.archive, paths.wrapper)
				archived, group, err := archive.FindItem(args[0])
				if err != nil {
					return err
				}
				if format == "json" {
					var file *backlogFileView
					if archived.File != nil {
						path, state, err := archive.FileState(archived)
						if err != nil {
							return err
						}
						file = &backlogFileView{archived.File.Name, archived.File.Size, path, state}
					}
					return writeBacklogJSON(cmd.OutOrStdout(), struct {
						backlog.ArchivedItem
						Phase backlog.Phase    `json:"phase"`
						File  *backlogFileView `json:"file,omitempty"`
						Group string           `json:"group"`
					}{archived, backlog.PhaseDone, file, group})
				}
				return writeBacklogArchivedItemsText(cmd.OutOrStdout(), archive, []backlog.ArchivedItem{archived}, group)
			}
			attachments, err := store.ItemAttachments(item)
			if err != nil {
				return err
			}
			waiting, err := waitingOnOwner()
			if err != nil {
				return err
			}
			dependencyOpen, err := store.DependencyOpen(item.WaitsOn)
			if err != nil {
				return err
			}
			return renderAttached(cmd, store, item, item.PhaseWithDependency(waiting[item.ID], inWork(cmd)[item.ID], dependencyOpen), attachments)
		},
	})
	attachCommand := addFlags(&cobra.Command{
		Use:   "attach <item-id> <file>...",
		Short: "Add copies of files to an existing backlog item, in argument order",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) < 2 {
				return backlogInvalidArguments("expected an item ID and at least one file")
			}
			return validate(len(args))(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := open()
			if err != nil {
				return err
			}
			var attachments []backlog.Attachment
			for i, file := range args[1:] {
				source, err := filesystem.Abs(files.Getwd, file)
				if err != nil {
					err = backlogInvalidArguments("could not resolve a file")
				} else {
					attachments, err = store.Attach(args[0], source)
				}
				if err != nil && i > 0 {
					wrote(cmd, loop.Changed, args[0])
				}
				var failure *backlog.Error
				if errors.As(err, &failure) {
					return &backlog.Error{Class: failure.Class, Detail: fmt.Sprintf("attached %d of %d files before: %s", i, len(args)-1, failure.Detail)}
				} else if err != nil {
					return err
				}
			}
			wrote(cmd, loop.Changed, args[0])
			if format == "json" {
				return writeBacklogAttachmentsJSON(cmd.OutOrStdout(), store, args[0], attachments)
			}
			item, err := store.Read(args[0])
			if err != nil {
				return err
			}
			return renderAttached(cmd, store, item, "", attachments)
		},
	})
	attachmentsCommand := addFlags(&cobra.Command{
		Use:   "attachments <item-id>",
		Short: "List the attachments of a backlog item",
		Args:  validate(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := open()
			if err != nil {
				return err
			}
			attachments, err := store.Attachments(args[0])
			if err != nil {
				return err
			}
			if format == "json" {
				return writeBacklogAttachmentsJSON(cmd.OutOrStdout(), store, args[0], attachments)
			}
			return writeBacklogAttachmentsText(cmd.OutOrStdout(), store, args[0], attachments)
		},
	})
	addCommand := addFlags(&cobra.Command{
		Use:   "add --agent <name> (--repo <id>... | --no-repo)",
		Short: "Add a backlog item with text from stdin or a copy of --file",
		Long:  "Add a backlog item with text from stdin or a copy of --file. Repeat --topic to set the item's topics when it is created.",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := validate(0)(cmd, args); err != nil {
				return err
			}
			if agent == "" {
				return backlogInvalidArguments("--agent <name> is required. Run " + agentListCommand() + " to find names")
			}
			if err := backlog.ValidateAgent(agent); err != nil {
				return err
			}
			if err := backlog.Priority(priority).Validate(); err != nil {
				return err
			}
			if err := backlog.Type(itemType).Validate(); err != nil {
				return err
			}
			if noRepo && len(repos) > 0 {
				return backlogInvalidArguments("give --repo or --no-repo, not both")
			}
			if !noRepo && len(repos) == 0 {
				return backlogInvalidArguments("give --repo <id> (repeatable) with a repo ID of project " + project + ", or --no-repo for an item without a repo")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("file") && file == "" {
				return backlogInvalidArguments("--file must not be empty")
			}
			store, err := openForWrite(cmd)
			if err != nil {
				return err
			}
			if err := checkProjectAgent(agent); err != nil {
				return err
			}
			if err := checkMembers(); err != nil {
				return err
			}
			// Who writes is read just before the write, after stdin.
			creator := func() *origin.Origin {
				if createdByOwner {
					return &origin.Origin{Owner: true}
				}
				if paths.origin == nil {
					return nil
				}
				return paths.origin()
			}
			if file != "" {
				source, err := filesystem.Abs(files.Getwd, file)
				if err != nil {
					return backlogInvalidArguments("could not resolve --file")
				}
				item, err := store.WithCreator(creator()).AddFileWithAgentAndPriority(title, source, agent, backlog.Priority(priority), backlog.Type(itemType), repos, topics)
				if err != nil {
					return err
				}
				wrote(cmd, loop.Created, item.ID)
				return renderItem(cmd, store, item)
			}
			text, err := readText(cmd)
			if err != nil {
				return err
			}
			item, err := store.WithCreator(creator()).AddWithAgentAndPriority(title, text, agent, backlog.Priority(priority), backlog.Type(itemType), repos, topics)
			if err != nil {
				return err
			}
			wrote(cmd, loop.Created, item.ID)
			return renderItem(cmd, store, item)
		},
	})
	addCommand.Flags().StringVar(&title, "title", "", "one-line item title")
	addCommand.Flags().StringVar(&file, "file", "", "store a copy of this file instead of reading stdin")
	addCommand.Flags().StringVar(&agent, "agent", "", "required name from ply agent definition list --project <project>")
	addCommand.Flags().StringVar(&priority, "priority", "", "item priority (1 to 10, 10 the most important)")
	addCommand.Flags().StringVar(&itemType, "type", "", "item type ("+backlog.TypeValues+")")
	addCommand.Flags().StringArrayVar(&repos, "repo", nil, "repo ID of the project the item concerns (repeatable; required unless --no-repo)")
	addCommand.Flags().StringArrayVar(&topics, "topic", nil, "topic label (repeatable)")
	addCommand.Flags().BoolVar(&noRepo, "no-repo", false, "the item concerns no repo of the project")
	addCommand.Flags().BoolVar(&createdByOwner, "created-by-owner", false, "the owner created the item: created_by is owner alone, whatever session or loop run the process is in")
	noteCommand := addFlags(&cobra.Command{
		Use:   "note <item-id>",
		Short: "Append a note from stdin to a backlog item",
		Args:  validate(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := openForWrite(cmd)
			if err != nil {
				return err
			}
			if err := checkMembers(); err != nil {
				return err
			}
			text, err := readText(cmd)
			if err != nil {
				return err
			}
			item, err := store.AddNoteTagged(args[0], text, author, repos, topics)
			if err != nil {
				return err
			}
			changedItem(cmd, item.ID)
			return renderItem(cmd, store, item)
		},
	})
	noteCommand.Flags().StringVar(&author, "author", "", "who wrote the note (shown as given, not verified)")
	noteCommand.Flags().StringArrayVar(&repos, "repo", nil, "repo ID of the project (repeatable)")
	noteCommand.Flags().StringArrayVar(&topics, "topic", nil, "topic (repeatable)")
	tagsCommand := addFlags(&cobra.Command{
		Use:   "tags <item-id>",
		Short: "Replace the repo IDs and topics of a backlog item or, with --note N, of its Nth note; --clear removes both",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := validate(1)(cmd, args); err != nil {
				return err
			}
			if clearTags == (len(repos)+len(topics) > 0) {
				return backlogInvalidArguments("give --repo or --topic, or --clear alone")
			}
			if cmd.Flags().Changed("note") && noteNumber < 1 {
				return backlogInvalidArguments("--note must be a note number from 1")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := openForWrite(cmd)
			if err != nil {
				return err
			}
			if err := checkMembers(); err != nil {
				return err
			}
			var item backlog.Item
			if cmd.Flags().Changed("note") {
				item, err = store.SetNoteTags(args[0], noteNumber-1, repos, topics)
			} else {
				item, err = store.SetTags(args[0], repos, topics)
			}
			if err != nil {
				return err
			}
			changedItem(cmd, item.ID)
			return renderItem(cmd, store, item)
		},
	})
	tagsCommand.Flags().StringArrayVar(&repos, "repo", nil, "repo ID of the project (repeatable)")
	tagsCommand.Flags().StringArrayVar(&topics, "topic", nil, "topic (repeatable)")
	tagsCommand.Flags().BoolVar(&clearTags, "clear", false, "remove all repo IDs and topics")
	tagsCommand.Flags().IntVar(&noteNumber, "note", 0, "tag the note with this number as shown (1 is the first) instead of the item")
	agentCommand := addFlags(&cobra.Command{
		Use:   "agent <item-id> <name>",
		Short: "Set a backlog item's responsible agent to a name defined in the project",
		Long:  "Set a backlog item's responsible agent to a name defined in the project. An item whose latest assessment is other_owner by its former agent is then in phase new, so the wake job of the new agent counts it.",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := validate(2)(cmd, args); err != nil {
				return err
			}
			if args[1] == "" {
				return backlogInvalidArguments("agent name is required. Run " + agentListCommand() + " to find names")
			}
			return backlog.ValidateAgent(args[1])
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := openForWrite(cmd)
			if err != nil {
				return err
			}
			if err := checkProjectAgent(args[1]); err != nil {
				return err
			}
			item, err := store.SetAgent(args[0], args[1])
			if err != nil {
				return err
			}
			changedItem(cmd, item.ID)
			return renderItem(cmd, store, item)
		},
	})
	priorityCommand := addFlags(&cobra.Command{
		Use:   "priority <item-id> <1-10|--clear>",
		Short: "Set or clear the priority of a backlog item, 1 to 10 with 10 the most important",
		Args: func(cmd *cobra.Command, args []string) error {
			if clearPriority {
				return validate(1)(cmd, args)
			}
			if err := validate(2)(cmd, args); err != nil {
				return err
			}
			if args[1] == "" {
				return backlogInvalidArguments("priority must be 1 to 10")
			}
			return backlog.Priority(args[1]).Validate()
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := openForWrite(cmd)
			if err != nil {
				return err
			}
			var p backlog.Priority
			if !clearPriority {
				p = backlog.Priority(args[1])
			}
			item, err := store.SetPriority(args[0], p)
			if err != nil {
				return err
			}
			changedItem(cmd, item.ID)
			return renderItem(cmd, store, item)
		},
	})
	priorityCommand.Flags().BoolVar(&clearPriority, "clear", false, "remove the priority")
	typeCommand := addFlags(&cobra.Command{
		Use:   "type <item-id> <type|--clear>",
		Short: "Set or clear the type of a backlog item",
		Long:  "Set or clear the type of a backlog item. Types: " + backlog.TypeValues + ".",
		Args: func(cmd *cobra.Command, args []string) error {
			if clearType {
				return validate(1)(cmd, args)
			}
			if err := validate(2)(cmd, args); err != nil {
				return err
			}
			if args[1] == "" {
				return backlogInvalidArguments("type must be one of " + backlog.TypeValues)
			}
			return backlog.Type(args[1]).Validate()
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := openForWrite(cmd)
			if err != nil {
				return err
			}
			var value backlog.Type
			if !clearType {
				value = backlog.Type(args[1])
			}
			item, err := store.SetType(args[0], value)
			if err != nil {
				return err
			}
			changedItem(cmd, item.ID)
			return renderItem(cmd, store, item)
		},
	})
	typeCommand.Flags().BoolVar(&clearType, "clear", false, "remove the type")
	assessCommand := addFlags(&cobra.Command{
		Use:     "assess <item-id> --outcome <outcome> --why <reason> --agent <name>",
		Short:   "Append an assessment of a backlog item, with its outcome, to the item's assessment log",
		Long:    "Append one assessment to the item's assessment log: what it concluded (--outcome), the reason in one line of at most 240 characters (--why) and who assessed it (--agent). --job names the job that ran the assessment and --checked the code it was checked against, as <repo>@<commit>.\nOutcomes: ready (the item can be done without the owner), owner_choice (the owner must choose first), unknown_cause (the cause is not found), other_owner (the item belongs to another agent or project) and close (the item is already fixed or obsolete). Use --next for optional text a later assessment needs, at most 1000 characters, with any outcome. assess does not read stdin.\nThe log only grows: an assessment is never changed or removed. show gives the whole log as assessments, and list gives it too. The latest assessment decides the item's phase unless the item is done, waits on the owner or is new again (see ply backlog --help), and its automation value: yes for ready, no for every other outcome, as automation with automation_why in list and show.",
		Example: "  ply backlog assess --project ply 20261104-47530e79 --outcome ready --why 'Small fix in one function' --agent plybuild-plan --checked ply@e799e03a\n  ply backlog assess --project ply 20261104-47530e79 --outcome owner_choice --why 'Needs the owner' --agent plybuild-plan --job backlog-assess --next 'Ask the owner to choose A or B'",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := validate(1)(cmd, args); err != nil {
				return err
			}
			if cmd.Flags().Changed("value") {
				return backlogInvalidArguments("--value is removed. Use --outcome with one of " + backlog.OutcomeValues)
			}
			if backlog.Outcome(outcome).Validate() != nil {
				return backlogInvalidArguments("--outcome must be one of " + backlog.OutcomeValues)
			}
			if strings.TrimSpace(why) == "" {
				return backlogInvalidArguments("--why <reason> is required")
			}
			if agent == "" {
				return backlogInvalidArguments("--agent <name> is required")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if stdin, ok := cmd.InOrStdin().(*os.File); ok {
				// Some systems report buffered pipe bytes as the file size.
				info, err := stdin.Stat()
				if err == nil && info.Size() > 0 && (info.Mode().IsRegular() || info.Mode()&os.ModeNamedPipe != 0) {
					return backlogInvalidArguments("assessment text on stdin is unsupported. Use --next <text>")
				}
			}
			store, err := openForWrite(cmd)
			if err != nil {
				return err
			}
			assessment := backlog.Assessment{Outcome: backlog.Outcome(outcome), Why: why, Agent: agent, Job: job, Checked: checked, Next: next}
			item, err := store.Assess(args[0], assessment)
			if err != nil {
				return err
			}
			changedItem(cmd, item.ID)
			return renderItem(cmd, store, item)
		},
	})
	assessCommand.Flags().StringVar(&outcome, "outcome", "", "what the assessment concluded ("+backlog.OutcomeValues+")")
	assessCommand.Flags().StringVar(&why, "why", "", "the reason, one line of at most 240 characters")
	assessCommand.Flags().StringVar(&agent, "agent", "", "name of the agent that assessed the item")
	assessCommand.Flags().StringVar(&job, "job", "", "job that ran the assessment")
	assessCommand.Flags().StringVar(&checked, "checked", "", "code the assessment was checked against, as <repo>@<commit>")
	assessCommand.Flags().StringVar(&next, "next", "", "optional text a later assessment needs, at most 1000 characters")
	// The removed flag keeps only its name, so an old call gets the pointer to --outcome.
	assessCommand.Flags().StringVar(&removedValue, "value", "", "removed; use --outcome")
	_ = assessCommand.Flags().MarkHidden("value")
	// The removed command keeps only its name, so every old call gets the pointer to assess.
	automationCommand := &cobra.Command{
		Use:                "automation",
		Hidden:             true,
		DisableFlagParsing: true,
		Args: func(cmd *cobra.Command, args []string) error {
			return backlogInvalidArguments("ply backlog automation is removed. Use ply backlog assess <item-id> --outcome <outcome> --why <reason> --agent <name>")
		},
		RunE: func(cmd *cobra.Command, args []string) error { return nil },
	}
	statusCommand := addFlags(&cobra.Command{
		Use:     "status <item-id>",
		Short:   "Set the status of a backlog item to open or done, recording the change with its time",
		Example: "  ply backlog status --project ply --value done 20261104-47530e79",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := validate(1)(cmd, args); err != nil {
				return err
			}
			if !validBacklogStatus(value) {
				return backlogInvalidArguments("--value must be open or done")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := openForWrite(cmd)
			if err != nil {
				return err
			}
			item, err := store.SetStatus(args[0], backlog.Status(value))
			if err != nil {
				return err
			}
			changedItem(cmd, item.ID)
			return renderItem(cmd, store, item)
		},
	})
	statusCommand.Flags().StringVar(&value, "value", "", "status (open or done)")
	var target string
	var clearWait bool
	waitCommand := addFlags(&cobra.Command{
		Use:   "wait <item-id> (--on <other-item-id> | --on <project>:<other-item-id> | --clear)",
		Short: "Set or clear the open backlog item this item waits on",
		Long:  "Set or clear the open backlog item this item waits on, in the same project or, as <project>:<other-item-id>, in another project registered in the same workspace. The other project's backlog is only read. While that item is open, list, search, show, export and the backlog wake give this item the phase waiting_on_item; an item that cannot be read, also because its project is gone, is not open. history records no periods for an item in another project.",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := validate(1)(cmd, args); err != nil {
				return err
			}
			if (target != "") == clearWait || cmd.Flags().Changed("on") && target == "" {
				return backlogInvalidArguments("specify --on <other-item-id>, --on <project>:<other-item-id> or --clear")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := openForWrite(cmd)
			if err != nil {
				return err
			}
			id, otherProject := target, ""
			if before, after, found := strings.Cut(target, ":"); found {
				if before == "" {
					return backlogInvalidArguments("invalid project ID")
				}
				if after == "" {
					return backlogInvalidArguments("invalid item id")
				}
				id = after
				if before != project {
					otherProject = before
				}
			}
			item, err := store.SetWait(args[0], otherProject, id)
			if err != nil {
				return err
			}
			changedItem(cmd, item.ID)
			return renderItem(cmd, store, item)
		},
	})
	waitCommand.Flags().StringVar(&target, "on", "", "open item to wait on: <item-id> in the same project or <project>:<item-id> in another project of the workspace")
	waitCommand.Flags().BoolVar(&clearWait, "clear", false, "clear the dependency")
	moveToOpenCommand := addFlags(&cobra.Command{
		Use:   "move-to-open <item-id>",
		Short: "Mark an open backlog item as moved out of the owner's new items",
		Long:  "Mark an open backlog item as moved out of the owner's new items, as moved_to_open_at (RFC3339 UTC) in show and list. The item stays open, and its phase and queue place do not change. An item already marked keeps its first time. A done item is refused. No command removes the mark.",
		Args:  validate(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := openForWrite(cmd)
			if err != nil {
				return err
			}
			item, err := store.MoveToOpen(args[0])
			if err != nil {
				return err
			}
			changedItem(cmd, item.ID)
			return renderItem(cmd, store, item)
		},
	})
	var group string
	var newGroup bool
	openArchive := func() (backlog.Store, backlog.Archive, error) {
		store, err := open()
		return store, backlog.OpenArchive(paths.archive, paths.wrapper), err
	}
	exportCommand := addFlags(&cobra.Command{
		Use:   "export",
		Short: "Export all active items and archive groups for a project",
		Args:  validate(0),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, archive, err := openArchive()
			if err != nil {
				return err
			}
			items, invalid, err := store.ReadAll()
			if err != nil {
				return err
			}
			groups, invalidGroups, err := archive.ReadAllGroupFiles()
			if err != nil {
				return err
			}
			invalid = append(invalid, invalidGroups...)
			if format != "json" {
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "%d backlog items, %d archive groups, %d invalid files.\n", len(items), len(groups), len(invalid))
				return err
			}
			waiting, err := waitingOnOwner()
			if err != nil {
				return err
			}
			working := inWork(cmd)
			openItems := make(map[string]bool, len(items))
			waits := make([]*backlog.Wait, 0, len(items))
			for _, item := range items {
				openItems[item.ID] = item.Status == backlog.StatusOpen
				waits = append(waits, item.WaitsOn)
			}
			elsewhere := store.OpenElsewhere(waits)
			views := make([]backlogAttachedItemView, 0, len(items))
			for _, item := range items {
				attachments, err := store.ItemAttachments(item)
				if err != nil {
					return fmt.Errorf("item %s: %w", item.ID, err)
				}
				view, err := newBacklogAttachedItemView(store, item, item.PhaseWithDependency(waiting[item.ID], working[item.ID], item.WaitsOn.Open(openItems, elsewhere)), attachments)
				if err != nil {
					return fmt.Errorf("item %s: %w", item.ID, err)
				}
				views = append(views, view)
			}
			return writeBacklogJSON(cmd.OutOrStdout(), struct {
				Kind          string                    `json:"kind"`
				SchemaVersion int                       `json:"schema_version"`
				Items         []backlogAttachedItemView `json:"items"`
				Archive       []json.RawMessage         `json:"archive"`
				Invalid       []backlog.InvalidFile     `json:"invalid"`
			}{backlog.ExportKind, 1, views, groups, invalid})
		},
	})
	readHistory := func(now time.Time) (backlog.HistoryResult, error) {
		store, archive, err := openArchive()
		if err != nil {
			return backlog.HistoryResult{}, err
		}
		work, err := paths.work()
		if err != nil {
			return backlog.HistoryResult{}, err
		}
		waiting, err := humaninput.BacklogQuestionPeriods(work)
		if err != nil {
			return backlog.HistoryResult{}, &backlog.Error{Class: backlog.ClassIOError, Detail: "could not read the questions of project " + project}
		}
		inWork, err := taskwork.EpicBacklogPeriods(work)
		if err != nil {
			return backlog.HistoryResult{}, &backlog.Error{Class: backlog.ClassIOError, Detail: "could not read the Epics of project " + project}
		}
		return store.History(archive, waiting, inWork, now)
	}
	historyCommand := addFlags(&cobra.Command{
		Use:     "history",
		Short:   "Show phase changes for active and archived backlog items",
		Long:    "Show phase changes since " + backlog.HistoryFrom + " or item creation, whichever is later, with today's repos and agent. In JSON, a phase without at has an unknown start time. This occurs for items closed before status changes were recorded and for active Epic bindings without a recorded start. An item that waits on an item in another project gets no waiting_on_item periods for it.",
		Example: "  ply backlog history --project ply --format json",
		Args:    validate(0),
		RunE: func(cmd *cobra.Command, args []string) error {
			history, err := readHistory(time.Now())
			if err != nil {
				return err
			}
			if format == "json" {
				return writeBacklogJSON(cmd.OutOrStdout(), struct {
					Project string `json:"project"`
					backlog.HistoryResult
				}{project, history})
			}
			for _, item := range history.Items {
				for _, change := range item.Phases {
					if _, err := fmt.Fprintln(cmd.OutOrStdout(), item.ID, change.Phase, change.At); err != nil {
						return err
					}
				}
			}
			for _, invalid := range history.Invalid {
				if _, err := fmt.Fprintln(cmd.ErrOrStderr(), invalid.File, invalid.Error); err != nil {
					return err
				}
			}
			return nil
		},
	})
	var measurementsFormat string
	measurementsCommand := &cobra.Command{
		Use:     "measurements",
		Short:   "Read time in design, development, review and test for every backlog item of a Project",
		Long:    measurementsLong,
		Example: "  ply backlog measurements --project ply --format json",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 {
				return backlogInvalidArguments(fmt.Sprintf("expected 0 positional arguments, got %d", len(args)))
			}
			if project == "" {
				return backlogInvalidArguments("--project is required")
			}
			if measurementsFormat != "json" {
				return backlogInvalidArguments("--format must be json")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			now := time.Now()
			history, err := readHistory(now)
			if err != nil {
				return err
			}
			unreadable := &backlog.Error{Class: backlog.ClassIOError, Detail: "could not read the measurements of project " + project}
			dir, err := paths.measurements()
			if err != nil {
				return unreadable
			}
			tokens, err := workmeasure.Open(dir).ReadTokens()
			if err != nil {
				return unreadable
			}
			measured, err := workmeasure.Open(dir).Read()
			if err != nil {
				return unreadable
			}
			return writeBacklogJSON(cmd.OutOrStdout(), workmeasure.NewReport(project, history, measured, tokens, now))
		},
	}
	measurementsCommand.Flags().StringVar(&project, "project", "", "project ID")
	measurementsCommand.Flags().StringVar(&measurementsFormat, "format", "json", "output format (json)")
	const backlogInWorkHelp = "An item is in work when an active Epic of the project names it and no question to the owner that names it is waiting for an answer."
	pipelineCommand := addFlags(&cobra.Command{
		Use:     "pipeline",
		Short:   "Show where the project's items stand in the pipeline",
		Long:    "Show the pipeline phase (" + backlog.PipelinePhaseValues + ") of the project's items. The phase is computed at every read and never stored; list's phase stays as it is. " + backlogInWorkHelp + " An engagement is a live agent (registered in the project, not gone in Herdr, no done status post) that works on it: the agent holds a taken Assignment of the project whose refs name the item as <id> or <project>:<id> with this project's ID and that is not a message (no to or from) or is a message with a ref loop:<project>/<job> to a ply loop job of type wake whose owner is the agent's name, or the agent stands in a working copy of an active Epic or a Task under it that names the item. An agent stands where ply agent list says, Herdr's foreground_cwd before its registered cwd. Only an open item of the project's backlog has engagements; a ref that names no open item is ignored. The first rule that holds decides: a done item is prod when a completed delivery names it (ply delivery list: status installed, or integrated and pushed for a repository without install), and otherwise outside the pipeline; an item in work is test while a heavy job of ply machine run (any --kind) runs on this machine in that Epic's own working copy, while HEAD has commits unreachable from the current local tip of the target branch and the working copy has no uncommitted tracked or unignored changes; otherwise an item in work is review while an agent with role reviewer has an engagement on it, design while the item's agent's definition has design true (ply agent define), and development otherwise; every other open item is queue. Waiting on another item does not move an item. review shows reviewer agents, as ply agent assignment --choice registers them for a review choice, not the owner's own review. When the conditions for test or review no longer hold, the next phase rule applies.\nPlanning comes first: a live planner with an unexpired working or waiting_background status is in planning unless it has an engagement of its own. Each JSON item lists its own repository tags in item_repos, in stored order (an empty array for an untagged item). The repos array uses those tags when present and otherwise lists repositories from active Epics that name the item. The JSON planning array has agent, plan (project and id), title and since (the time the status was reported). The agent register supplies the plan. The title is the title of its only active step, or of the plan when it has zero or more than one active step. Both plan and title are null when the registered plan is absent, finished or unreadable. A plan in an unknown project is unreadable. When no planner qualifies, planning is empty. Text shows planning rows first.\nThe JSON waiting array has one row for each live planner (role planner, registered in the project, not gone in Herdr; a done status post counts) by name, in name order, that has no engagement of its own, no item with it as agent in design, development, review or test that has an engagement, and a status post or a ply loop job of type wake whose owner is its name. A planner with several sessions is read from the session with the latest status post. Each row has agent, kind and since (RFC 3339, or null when unknown). The first rule that holds gives kind: card when a question of the project that waits for an answer was asked by the planner (agent_name of its source, or one of its sessions), the oldest, with since the time it was asked, question_id and publication, the review package its publication key names with project, repo, agent and run as ply publication list gives them (agent is the package's own field), or null; delegate when an unexpired waiting_background status post has as ref an Assignment of the project Ply started an agent for, taken or not, background for another unexpired waiting_background post, and working for an unexpired working post, each with ref and since the time the post was reported, and working also with title, the title of the Assignment, the plan PLAN-n of the project or the open item the ref names, or null; otherwise round_skipped when the latest run of its wake job was skipped, with reason the code of that run's error as Ply writes it (such as owner_not_idle, machine_busy or wake_off), and round when not. Of several wake jobs of the planner the enabled one with the earliest next run counts, and a disabled one when none is enabled. Both have next_run_at, the next whole minute while a run of the wake job is requested and otherwise the first whole minute after now its schedule matches in local time, where a time skipped by a clock change becomes the first time after it and a repeated time counts once, as in plyloop; it is null without a wake job and for a disabled one, and since, when the planner became free: the reported_at of its status post, the expires_at of an expired working or waiting_background post, or null without a post. waiting is computed at every read, never stored, and read only for --format json; ply backlog pipeline record does not read it. Only the review packages the cards name and the latest run of the wake jobs the rule reaches are read. A source that cannot be read leaves out only what rests on it: without the questions there are no cards, a card whose review package cannot be read has publication null, a status post whose Assignment cannot be read is background or has title null, and a planner whose wake jobs or latest run cannot be read has no round row. The waiting source is then unavailable.\ncounts.planning counts planners. The other counts count every item in each phase. items lists the --limit first of queue by priority (10 first, without a priority last, the oldest first among equals), every item in design, development, review and test, and the --limit latest of prod. since is when the item came to the phase: the delivery's installed_at, or integrated_at without install, for prod; for design and development, the start of the continuous period in which an active Epic names the item; the earliest started_at of its qualifying jobs for test; the earliest start of its reviewers' engagements for review, where an engagement starts at the Assignment's taken_at or the agent's registered_at for a working copy; and for queue the latest of creation, reopening and the end of the latest Epic period. An item in review, design or development that came back from a later phase has since when it left it, when that is later: the latest ended_at of a completed job of ply machine run (ply machine queue --completed) in the Epic's own working copy with clean true and a HEAD at start with commits unreachable from the target branch, and for design and development also the latest reported_at of the done status post of a reviewer that stands in that working copy. since is null when that time is not recorded. agent is empty for an item without an agent.\nFor Test, the target branch is the Epic's recorded parent ref. An adopted Epic with no parent ref uses the branch named by the registered remote's local symbolic HEAD.\nIn JSON, each item has its backlog type in type, or null when no type is set. waits_on is the dependency ID for an item in backlog phase waiting_on_item and null otherwise. Dependencies in another project use project:id. waits lists every such item with its item ID, agent and waits_on, including items beyond --limit. Text shows those dependencies after the item rows. In JSON, workers lists each agent registered in the project with started_by_agent set and bound to a live Herdr pane and tab, using the same binding as the delegate start limit. Each entry gives name, actor, role, started_by_agent, epic (the active Epic whose working copy the agent stands in, empty outside one) and items (the IDs of the items of the agent's engagements, sorted, empty without one). When the agents source is unavailable, workers is empty.\nsources lists epics, deliveries, agents (the register, Herdr and the project's status posts; an agent stands where ply agent list says, Herdr's foreground_cwd before its registered cwd, and only agents registered in the project count), assignments (the project's taken Assignments and the loop jobs of the Projects their loop:<project>/<job> refs name), machine-queue, questions and waiting. When one cannot be read, also when a post, status post, Assignment file or live job file of it cannot be read, its status is unavailable and the items fall back: no item is prod, design, development, review or test as that source would have made it. The plans source is always present. It reports unavailable when a plan lookup fails. The questions source is read when a question could move an item to queue or hide an otherwise eligible dependency. If questions cannot be read, item phases and waits are computed without them. When the backlog or workspace definitions cannot be read, the command fails.",
		Example: "  ply backlog pipeline --project ply\n  ply backlog pipeline --project ply --limit 5 --format json",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := validate(0)(cmd, args); err != nil {
				return err
			}
			if limit < 0 {
				return backlogInvalidArguments("--limit must be 0 or more")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			paths, err := resolve(project)
			if err != nil {
				return err
			}
			read, err := readBacklogPipeline(cmd.Context(), paths, project, limit, false)
			if err != nil {
				return err
			}
			pipeline, planning, workers, sources, invalid := read.pipeline, read.planning, read.workers, read.sources, read.invalid
			if format == "json" {
				waiting, failure := pipelineWaiting(paths, project, read.wait, read.active)
				sources = append(sources, agentSource("waiting", failure))
				return writeBacklogJSON(cmd.OutOrStdout(), struct {
					Kind          string                 `json:"kind"`
					SchemaVersion int                    `json:"schema_version"`
					Project       string                 `json:"project"`
					ObservedAt    string                 `json:"observed_at"`
					Limit         int                    `json:"limit"`
					Counts        backlog.PipelineCounts `json:"counts"`
					Planning      []pipelinePlanner      `json:"planning"`
					Waiting       []engagement.Wait      `json:"waiting"`
					Items         []backlog.PipelineItem `json:"items"`
					Waits         []backlog.PipelineWait `json:"waits"`
					Workers       []pipelineWorker       `json:"workers"`
					Sources       []agentListSource      `json:"sources"`
					Invalid       []backlog.InvalidFile  `json:"invalid"`
				}{backlog.PipelineKind, 1, project, time.Now().UTC().Format(time.RFC3339), limit, pipeline.Counts, planning, waiting, pipeline.Items, pipeline.Waits, workers, sources, invalid})
			}
			return writeBacklogPipelineText(cmd.OutOrStdout(), pipeline, planning, sources, invalid)
		},
	})
	pipelineCommand.Flags().IntVar(&limit, "limit", 10, "how many of the next in queue and of the latest in prod to list")
	archiveCommand := addFlags(&cobra.Command{
		Use:   "archive <item-id>",
		Short: "Move a done backlog item into an archive group; --new-group creates the group",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := validate(1)(cmd, args); err != nil {
				return err
			}
			if group == "" {
				return backlogInvalidArguments("--group is required")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			store, archive, err := openArchive()
			if err != nil {
				return err
			}
			item, err := store.Archive(args[0], archive, group, newGroup)
			if err != nil {
				return err
			}
			wrote(cmd, loop.Removed, item.ID)
			if format == "json" {
				return writeBacklogJSON(cmd.OutOrStdout(), backlogArchivedItemView{item, group})
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Archived %s to %s.\n", item.ID, group)
			return err
		},
	})
	archiveCommand.Flags().StringVar(&group, "group", "", "archive group (lowercase letters, digits and -)")
	archiveCommand.Flags().BoolVar(&newGroup, "new-group", false, "create the group; it must not exist")
	groupsCommand := addFlags(&cobra.Command{
		Use:   "groups",
		Short: "List archive groups",
		Args:  validate(0),
		RunE: func(cmd *cobra.Command, args []string) error {
			_, archive, err := openArchive()
			if err != nil {
				return err
			}
			result, err := archive.ListGroups()
			if err != nil {
				return err
			}
			if format == "json" {
				return writeBacklogJSON(cmd.OutOrStdout(), struct {
					Project string `json:"project"`
					backlog.GroupListResult
				}{project, result})
			}
			return writeBacklogGroupsText(cmd.OutOrStdout(), project, result)
		},
	})
	groupCommand := addFlags(&cobra.Command{
		Use:   "group <group>",
		Short: "Show the archived items of one group",
		Args:  validate(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			_, archive, err := openArchive()
			if err != nil {
				return err
			}
			read, stored, err := archive.ReadGroupFile(args[0])
			if err != nil {
				return err
			}
			if format == "json" {
				_, err := cmd.OutOrStdout().Write(stored)
				return err
			}
			return writeBacklogArchivedItemsText(cmd.OutOrStdout(), archive, read.Items, "")
		},
	})
	var before, after string
	queueCommand := &cobra.Command{
		Use:     "queue",
		Short:   "Read and edit the owner's queue: the order the plan agents take backlog items in",
		Long:    "Read and edit the owner's queue of a project: the open backlog items the owner has given a place, in the owner's order. Each plan agent takes its own first item in the queue, and may have up to two queued items in work; items outside the queue are not taken.\nadd puts an open item last; an item that has a place keeps it. remove takes an item out. move puts a queued item directly before or directly after another queued item, named because the reader may not show every item. An edit that no longer fits the queue is refused with backlog_queue_conflict and changes nothing: add of a done item, and move when the item or the named neighbour is not in the queue. add, remove and move print the item as show does.\nlist gives the queue in the owner's order, as JSON with kind " + backlog.QueueKind + ", project, items, in_work and invalid (unreadable item files, as in ply backlog list). " + backlogInWorkHelp + " Items in work appear in in_work with id and agent in the owner's order and keep their place in the queue. Each item has id, agent (the item's responsible agent), startable and next. An agent can have " + fmt.Sprint(backlog.QueueItemsInWork) + " items of the queue in work. An item is free when it has an agent and waits neither on the owner nor on another item. With no item in work, the agent's first free item is startable; with one in work, every free item of the agent is, so the agent picks the one that fits with the one in work; with two, none is. next is true on the agent's first startable item. An item that waits on the owner's answer keeps its place and is neither next nor startable, also when an active Epic names it; it is then listed and not in work. An item that waits on another open item keeps its place and is neither next nor startable. An item moved to another agent with ply backlog agent keeps its place. An item set to done leaves the queue, and a reopened item is outside it until it is added again. list fails when the questions or the Epics of the project cannot be read. An unreadable item file is in invalid. While such a file may hold a queued item of an agent, because it is open with a place or cannot be read at all, no item of that agent is next or startable, and the wake and ply workspace epic create --from-queue fail for that agent with the file's name; a file that cannot be read at all has that effect for every agent, and a done item or an item without a place for none.\nThe place is stored on the item as queue_rank, which show and export print; read the order from list.",
		Example: "  ply backlog queue list --project ply --format json\n  ply backlog queue add --project ply 20261104-47530e79\n  ply backlog queue move --project ply 20261104-47530e79 --before 20261105-0a1b2c3d\n  ply backlog queue remove --project ply 20261104-47530e79",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return backlogInvalidArguments("unknown backlog queue command")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error { return cmd.Help() },
	}
	queueEdit := func(use, short string, args cobra.PositionalArgs, edit func(backlog.Store, string) (backlog.Item, error)) *cobra.Command {
		return addFlags(&cobra.Command{
			Use:   use,
			Short: short,
			Args:  args,
			RunE: func(cmd *cobra.Command, args []string) error {
				store, err := openForWrite(cmd)
				if err != nil {
					return err
				}
				item, err := edit(store, args[0])
				if err != nil {
					return err
				}
				changedItem(cmd, item.ID)
				return renderItem(cmd, store, item)
			},
		})
	}
	queueMoveCommand := queueEdit("move <item-id> (--before <other-item-id> | --after <other-item-id>)", "Put a queued item directly before or after another queued item", func(cmd *cobra.Command, args []string) error {
		if err := validate(1)(cmd, args); err != nil {
			return err
		}
		if (before == "") == (after == "") {
			return backlogInvalidArguments("give --before <other-item-id> or --after <other-item-id>")
		}
		return nil
	}, func(store backlog.Store, id string) (backlog.Item, error) {
		return store.QueueMove(id, before+after, after != "")
	})
	queueMoveCommand.Flags().StringVar(&before, "before", "", "queued item to stand directly before")
	queueMoveCommand.Flags().StringVar(&after, "after", "", "queued item to stand directly after")
	queueCommand.AddCommand(
		addFlags(&cobra.Command{
			Use:   "list",
			Short: "List the owner's queue in the owner's order, with the items each agent can start",
			Long:  "List the owner's queue in the owner's order. " + backlogInWorkHelp + " Items in work appear in in_work and other queued items appear in items.",
			Args:  validate(0),
			RunE: func(cmd *cobra.Command, args []string) error {
				store, err := open()
				if err != nil {
					return err
				}
				queue, err := store.Queue(func() (waiting, working map[string]bool, err error) {
					if waiting, err = waitingOnOwner(); err != nil {
						return nil, nil, err
					}
					if paths.inWork != nil {
						if working, err = paths.inWork(); err != nil {
							return nil, nil, &backlog.Error{Class: backlog.ClassIOError, Detail: "could not read the Epics of project " + project}
						}
					}
					return waiting, working, nil
				})
				if err != nil {
					return err
				}
				if format == "json" {
					return writeBacklogJSON(cmd.OutOrStdout(), struct {
						Kind    string `json:"kind"`
						Project string `json:"project"`
						backlog.Queue
					}{backlog.QueueKind, project, queue})
				}
				return writeBacklogQueueText(cmd.OutOrStdout(), project, queue)
			},
		}),
		queueEdit("add <item-id>", "Put an open item last in the owner's queue", validate(1), backlog.Store.QueueAdd),
		queueEdit("remove <item-id>", "Take an item out of the owner's queue", validate(1), backlog.Store.QueueRemove),
		queueMoveCommand,
	)
	directionCommand, directionsCommand := newBacklogDirectionCommands(backlogDirectionContext{
		addFlags: addFlags, validate: validate, readText: readText, project: &project, format: &format,
		open: func() (backlog.Store, error) {
			store, err := open()
			if err != nil || paths.origin == nil {
				return store, err
			}
			return store.WithCreator(paths.origin()), nil
		},
		openForWrite: openForWrite, directory: func() string { return paths.directions },
		changedItem: changedItem, renderItem: renderItem,
	})
	backlogCommand.AddCommand(listCommand, searchCommand, exportCommand, historyCommand, measurementsCommand, pipelineCommand, showCommand, addCommand, attachCommand, attachmentsCommand, noteCommand, statusCommand, waitCommand, moveToOpenCommand, tagsCommand, agentCommand, priorityCommand, typeCommand, assessCommand, automationCommand, archiveCommand, groupsCommand, groupCommand, queueCommand, directionCommand, directionsCommand)
	return backlogCommand
}

type backlogPipelineRead struct {
	pipeline backlog.Pipeline
	planning []pipelinePlanner
	workers  []pipelineWorker
	sources  []agentListSource
	invalid  []backlog.InvalidFile
	folders  taskwork.EpicFolders
	wait     engagement.WaitFacts
	active   []backlog.Summary
}

func readBacklogPipeline(ctx context.Context, paths backlogPaths, project string, limit int, allProd bool) (backlogPipelineRead, error) {
	active, err := backlog.Open(paths.directory).WithProjects(paths.projects).ListMatching(nil, nil, nil)
	if err != nil {
		return backlogPipelineRead{}, err
	}
	open := make(map[string]bool, len(active.Items))
	for _, item := range active.Items {
		open[item.ID] = item.Status != backlog.StatusDone
	}
	facts, workers, planners, waitFacts, sources, folders, err := pipelineFacts(ctx, paths, project, backlog.PipelineWorkFrom(active.Items), open)
	if err != nil {
		return backlogPipelineRead{}, err
	}
	items, invalid, err := backlog.PipelineItems(active, backlog.OpenArchive(paths.archive, paths.wrapper), facts, func() map[string]bool {
		var waiting map[string]bool
		failure := "could not read the questions of project " + project
		if paths.waitingOnOwner != nil {
			if result, err := paths.waitingOnOwner(); err == nil {
				waiting, failure = result, ""
			}
		}
		sources = append(sources, agentSource("questions", failure))
		return waiting
	})
	if err != nil {
		return backlogPipelineRead{}, err
	}
	prodLimit := limit
	if allProd {
		prodLimit = len(items)
	}
	pipeline := backlog.NewPipelineWithLimits(items, facts, limit, prodLimit)
	engagedItems := map[string]bool{}
	for _, engagement := range facts.Engagements {
		engagedItems[engagement.Item] = true
	}
	for _, item := range pipeline.Items {
		if !engagedItems[item.ID] {
			continue
		}
		switch item.Phase {
		case backlog.PipelineDesign, backlog.PipelineDevelopment, backlog.PipelineReview, backlog.PipelineTest:
			waitFacts.InWork[item.Agent] = true
		}
	}
	planning, unreadablePlan := pipelinePlanning(planners, paths.plan)
	planFailure := ""
	if unreadablePlan {
		planFailure = "could not read one or more registered plans"
	}
	sources = append(sources, agentSource("plans", planFailure))
	pipeline.Counts.Planning = len(planning)
	return backlogPipelineRead{pipeline, planning, workers, sources, invalid, folders, waitFacts, active.Items}, nil
}

// pipelineWaiting gives what each planner without an item in work waits on.
// A source that cannot be read leaves out only what rests on it, and failure
// then says that something could not be read.
func pipelineWaiting(paths backlogPaths, project string, f engagement.WaitFacts, active []backlog.Summary) ([]engagement.Wait, string) {
	failure := "could not read all of what the planners of project " + project + " wait on"
	if paths.questions == nil || paths.review == nil || paths.assignment == nil || paths.wakeJobs == nil || paths.lastRun == nil {
		return []engagement.Wait{}, failure
	}
	questions, questionsErr := paths.questions()
	f.Cards = pipelineCards(questions)
	f.Now = time.Now()
	if paths.now != nil {
		f.Now = paths.now()
	}
	f.Publication = func(key string) (*engagement.Publication, error) {
		if !strings.HasPrefix(key, publication.ReviewCategory+"/") {
			return nil, nil
		}
		review, err := paths.review(key)
		if err != nil || review == nil {
			return nil, err
		}
		return &engagement.Publication{Project: review.Project, Repo: review.Repo, Agent: review.Agent, Run: review.Run}, nil
	}
	lookup := func(ref string) (*assignment.Assignment, *assignment.Lifecycle, error) {
		if !strings.HasPrefix(ref, "ASSIGNMENT-") {
			return nil, nil, nil
		}
		a, l, err := paths.assignment(ref)
		var failed *assignment.Error
		if errors.As(err, &failed) && failed.Class == assignment.ClassNotFound {
			return nil, nil, nil
		}
		if err != nil {
			return nil, nil, err
		}
		return &a, &l, nil
	}
	f.Delegated = func(ref string) (bool, error) {
		_, l, err := lookup(ref)
		return l != nil && l.StartedAgent != nil, err
	}
	f.Title = func(ref string) (*string, error) {
		a, _, err := lookup(ref)
		switch {
		case err != nil:
			return nil, err
		case a != nil:
			return &a.Title, nil
		}
		if strings.HasPrefix(ref, "PLAN-") && paths.plan != nil {
			if view, err := paths.plan(agentregister.Plan{Project: project, ID: ref}); err == nil {
				return &view.Plan.Title, nil
			}
			return nil, nil
		}
		for _, item := range active {
			if item.ID == ref && item.Status != backlog.StatusDone {
				return &item.Title, nil
			}
		}
		return nil, nil
	}
	f.Rounds, f.LastRun = paths.wakeJobs, paths.lastRun
	waiting, err := engagement.Waiting(f)
	if err == nil && questionsErr == nil {
		failure = ""
	}
	return waiting, failure
}

// pipelineCards gives each question its asker and publication key.
func pipelineCards(questions []humaninput.Question) []engagement.Card {
	cards := []engagement.Card{}
	for _, q := range questions {
		asked, _ := time.Parse(time.RFC3339Nano, q.CreatedAtUTC)
		card := engagement.Card{QuestionID: q.QuestionID, Agent: q.Source.AgentName, Asked: asked, PublicationKey: q.PublicationKey}
		if q.Source.SessionID != nil {
			card.Actor = q.Source.Provider + ":" + *q.Source.SessionID
		}
		cards = append(cards, card)
	}
	return cards
}

// pipelineFacts reads what ply backlog pipeline needs besides the items, and
// the status of the Epics, deliveries, agents, Assignments and machine queue;
// one of them that cannot be read gives no facts. Epic periods that end
// before from are left out. open tells which active items are open. The
// planners are the sessions without engagements. The agent definitions are in the
// workspace definitions the Project was resolved from, so a failure to read
// them fails the call.
func pipelineFacts(ctx context.Context, paths backlogPaths, project string, from time.Time, open map[string]bool) (backlog.PipelineFacts, []pipelineWorker, []agentregister.Agent, engagement.WaitFacts, []agentListSource, taskwork.EpicFolders, error) {
	var facts backlog.PipelineFacts
	wait := engagement.WaitFacts{InWork: map[string]bool{}}
	workers := []pipelineWorker{}
	var planners []agentregister.Agent
	failure := "could not read the Epics of project " + project
	var folders taskwork.EpicFolders
	if paths.work != nil {
		if work, err := paths.work(); err == nil {
			if facts.Work, folders, err = taskwork.PipelineEpicBacklogWork(work, from); err == nil {
				facts.EpicRepos = folders.BacklogRepos()
				failure = ""
			}
		}
	}
	sources := []agentListSource{agentSource("epics", failure)}
	failure = "could not read the deliveries of project " + project
	if paths.deliveries != nil {
		if records, err := paths.deliveries(); err == nil {
			facts.Delivered, failure = completedDeliveries(records), ""
		}
	}
	sources = append(sources, agentSource("deliveries", failure))
	var taken []assignment.ViewItem
	failure = "could not read the Assignments of project " + project
	if paths.taken != nil {
		if items, err := paths.taken(); err == nil {
			taken, failure = items, ""
		}
	}
	wakeJobs, err := pipelineWakeJobs(paths, taken)
	if err != nil {
		taken, failure = nil, "could not read the wake jobs the Assignments of project "+project+" name"
	}
	assignments := agentSource("assignments", failure)
	failure = "could not read the agents"
	if paths.agents != nil {
		if agents, err := paths.agents(); err == nil {
			failure = ""
			engagements := engagement.List(engagement.Facts{Project: project, Agents: agents.all, Assignments: taken, Folders: folders, Items: open, WakeJobs: wakeJobs})
			facts.ReviewEnded = pipelineReviewEnded(agents.all, folders, open)
			wait.Agents = agents.all
			busy := map[string]bool{}
			for _, e := range engagements {
				busy[e.Actor] = true
				wait.InWork[e.Agent] = true
				facts.Engagements = append(facts.Engagements, backlog.PipelineEngagement{Item: e.Item, Reviewer: e.Role == taskactor.RoleReviewer, Start: e.Start})
			}
			for _, planner := range agents.planners {
				if !busy[planner.Actor] {
					planners = append(planners, planner)
				}
			}
			for _, worker := range agents.workers {
				epic, _ := folders.Epic(engagement.Dir(worker))
				items := []string{}
				for _, e := range engagements {
					if e.Actor == worker.Actor && !slices.Contains(items, e.Item) {
						items = append(items, e.Item)
					}
				}
				workers = append(workers, pipelineWorker{
					Name: worker.Name, Actor: worker.Actor, Role: worker.Role, StartedByAgent: *worker.StartedByAgent,
					Epic: string(epic.ID), Items: items,
				})
			}
		}
	}
	sources = append(sources, agentSource("agents", failure), assignments)
	failure = "could not read the machine queue"
	if paths.jobs != nil {
		// A live job whose file cannot be read may be in a working copy.
		queue, err := paths.jobs()
		completed := machine.CompletedJobs{}
		if err == nil && paths.completedJobs != nil {
			completed, err = paths.completedJobs()
		}
		if err == nil && len(queue.Unreadable) == 0 {
			facts.Test, failure = pipelineTestJobs(ctx, folders, queue.Running, paths.repos), ""
			facts.TestEnded = pipelineTestEnded(ctx, folders, completed.Jobs, paths.repos)
		}
	}
	sources = append(sources, agentSource("machine-queue", failure))
	defs, err := readAgentDefinitions(paths.workspace)
	var p *workspacedef.Project
	if err == nil {
		p, err = selectAgentProject(defs, project)
	}
	if err != nil {
		return facts, nil, nil, wait, nil, folders, &backlog.Error{Class: backlog.ClassIOError, Detail: "could not read the agent definitions of project " + project}
	}
	facts.Design = map[string]bool{}
	for _, agent := range p.Agents {
		if agent.Design {
			facts.Design[agent.Name] = true
		}
	}
	return facts, workers, planners, wait, sources, folders, nil
}

func pipelineWakeJobs(paths backlogPaths, taken []assignment.ViewItem) (map[string]string, error) {
	owners := map[string]string{}
	for _, item := range taken {
		for _, ref := range item.Refs {
			project, id, found := strings.Cut(strings.TrimPrefix(ref, "loop:"), "/")
			if _, read := owners[ref]; !strings.HasPrefix(ref, "loop:") || !found || read {
				continue
			}
			if paths.wakeJob == nil {
				return nil, errors.New("wake jobs cannot be read")
			}
			job, err := paths.wakeJob(project, id)
			if loop.IsJobNotFound(err) {
				owners[ref] = ""
				continue
			}
			if err != nil {
				return nil, err
			}
			if job.Type == loop.WakeJob {
				owners[ref] = job.Owner
			} else {
				owners[ref] = ""
			}
		}
	}
	return owners, nil
}

func pipelinePlanning(planners []agentregister.Agent, readPlan func(agentregister.Plan) (plan.View, error)) ([]pipelinePlanner, bool) {
	planning := []pipelinePlanner{}
	if len(planners) == 0 {
		return planning, false
	}
	byName := map[string]agentregister.Agent{}
	for _, planner := range planners {
		if previous, found := byName[planner.Name]; !found || planner.Status.ReportedAt > previous.Status.ReportedAt {
			byName[planner.Name] = planner
		}
	}
	unreadablePlan := false
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		planner := byName[name]
		entry := pipelinePlanner{Agent: name, Since: planner.Status.ReportedAt, observed: recordingAgentObservation(planner)}
		if planner.Plan != nil {
			view, err := readPlan(*planner.Plan)
			switch {
			case err != nil:
				unreadablePlan = true
			case view.Plan.Status != plan.StatusDone:
				entry.Plan = planner.Plan
				entry.Title = new(pipelinePlanTitle(view))
			}
		}
		planning = append(planning, entry)
	}
	return planning, unreadablePlan
}

func pipelinePlanTitle(view plan.View) string {
	if view.Progress.Active == 1 {
		for _, step := range view.Plan.Steps {
			if step.Status == plan.StatusActive {
				return step.Title
			}
		}
	}
	return view.Plan.Title
}

// pipelineTestJobs uses the running job's Git root to distinguish a regular
// subdirectory of an Epic from another repository nested inside it.
func pipelineTestJobs(ctx context.Context, folders taskwork.EpicFolders, jobs []machine.QueueJob, repos []workspace.RepoRecord) map[string]time.Time {
	runner := process.SystemRunner().Runner
	times := map[string]time.Time{}
	for _, job := range jobs {
		if job.Cwd == nil || job.StartedAt == nil {
			continue
		}
		candidates := folders.EpicWorktrees(*job.Cwd)
		if len(candidates) == 0 {
			continue
		}
		identity, err := gitrepo.Identify(ctx, runner, *job.Cwd)
		if err != nil || !identity.Worktree {
			continue
		}
		candidates = slices.DeleteFunc(candidates, func(epic taskwork.ActiveEpic) bool {
			worktree := epic.Worktree
			return len(epic.BacklogItems) == 0 || worktree.Locator != identity.Toplevel || worktree.GitCommonDir != identity.CommonDir
		})
		if len(candidates) == 0 {
			continue
		}
		ref, head, clean := gitrepo.CleanWorktreeHead(ctx, runner, identity.Toplevel)
		if !clean {
			continue
		}
		started, _ := time.Parse(time.RFC3339, *job.StartedAt)
		candidates = slices.DeleteFunc(candidates, func(epic taskwork.ActiveEpic) bool { return epic.Worktree.Ref != ref })
		for _, epic := range pipelineEpicsBeyondTarget(ctx, runner, candidates, identity.Toplevel, head, repos) {
			for _, id := range epic.BacklogItems {
				backlog.KeepEarliest(times, id, started)
			}
		}
	}
	return times
}

// pipelineTestEnded gives the items of the active Epics whose working copy a
// completed job ran in the way pipelineTestJobs asks of a running job, as far
// as the job recorded it, with the latest time one of them ended.
func pipelineTestEnded(ctx context.Context, folders taskwork.EpicFolders, jobs []machine.CompletedJob, repos []workspace.RepoRecord) map[string]time.Time {
	runner := process.SystemRunner().Runner
	times := map[string]time.Time{}
	for _, job := range jobs {
		if job.Cwd == nil || job.Repo == nil || job.Commit == nil || !job.Clean {
			continue
		}
		candidates := slices.DeleteFunc(folders.EpicWorktrees(*job.Cwd), func(epic taskwork.ActiveEpic) bool {
			return len(epic.BacklogItems) == 0 || epic.Worktree.Locator != *job.Repo
		})
		for _, epic := range pipelineEpicsBeyondTarget(ctx, runner, candidates, *job.Repo, *job.Commit, repos) {
			for _, id := range epic.BacklogItems {
				if job.EndedAt.After(times[id]) {
					times[id] = job.EndedAt
				}
			}
		}
	}
	return times
}

// pipelineEpicsBeyondTarget gives the Epics of epics whose target has no
// commit of head, read in root.
func pipelineEpicsBeyondTarget(ctx context.Context, runner process.Runner, epics []taskwork.ActiveEpic, root, head string, repos []workspace.RepoRecord) []taskwork.ActiveEpic {
	var beyond []taskwork.ActiveEpic
	for _, epic := range epics {
		target := epic.ParentRef
		if target == "" && epic.Worktree.Origin == "adopted" {
			index := slices.IndexFunc(repos, func(repo workspace.RepoRecord) bool { return repo.ID == epic.RepoID })
			if index >= 0 {
				target = gitrepo.LocalOriginHead(ctx, runner, root, repos[index].Remote)
			}
		}
		if target != "" && gitrepo.HasCommitsOutsideRef(ctx, runner, root, head, target) {
			beyond = append(beyond, epic)
		}
	}
	return beyond
}

// pipelineReviewEnded gives the open items of the active Epics whose working
// copy a reviewer that reported done stands in, with the latest time one of
// them reported it.
func pipelineReviewEnded(agents []agentregister.Agent, folders taskwork.EpicFolders, open map[string]bool) map[string]time.Time {
	times := map[string]time.Time{}
	for _, agent := range agents {
		if agent.Role != taskactor.RoleReviewer || agent.Status == nil || agent.Status.State != agentstatus.StateDone {
			continue
		}
		done, err := time.Parse(time.RFC3339Nano, agent.Status.ReportedAt)
		epic, _ := folders.Epic(engagement.Dir(agent))
		for _, id := range epic.BacklogItems {
			if err == nil && open[id] && done.After(times[id]) {
				times[id] = done
			}
		}
	}
	return times
}

func readPipelineAgents(d agentRegisterDependencies, project workspace.ProjectRecord) (pipelineAgents, error) {
	return readPipelineAgentsObserved(d, project, false)
}

func readPipelineAgentsObserved(d agentRegisterDependencies, project workspace.ProjectRecord, withContext bool) (pipelineAgents, error) {
	var live pipelineAgents
	store, err := d.store()
	if err != nil {
		return live, err
	}
	records, unreadable, err := store.List()
	if err != nil {
		return live, err
	}
	if len(unreadable) != 0 {
		return live, fmt.Errorf("%d posts of the agent register cannot be read", len(unreadable))
	}
	herdr := d.readHerdr()
	if herdr.err != "" {
		return live, errors.New(herdr.err)
	}
	posts, invalid, err := agentStatusPosts(project)
	if err != nil {
		return live, err
	}
	if len(invalid) != 0 {
		return live, fmt.Errorf("%d status posts of project %s cannot be read", len(invalid), project.ID)
	}
	workers := liveDelegateActors(records, herdr.agents)
	observed := herdr.register()
	if withContext {
		bound := agentregister.Bind(records, observed.Agents)
		contextReads := agentHerdrReading{}
		for _, record := range records {
			if record.Project == string(project.ID) {
				for _, index := range bound[record.Actor].Indexes {
					contextReads.agents = append(contextReads.agents, herdr.agents[index])
				}
			}
		}
		contextReads.readContexts(d.herdr)
		herdr.context = contextReads.context
		observed = herdr.registerWithClaudeContext(store, records, d.now())
	}
	for _, agent := range agentregister.Merge(records, observed, agentStatuses(records, posts), nil) {
		if agent.Project != string(project.ID) {
			continue
		}
		live.all = append(live.all, agent)
		if workers[agent.Actor] {
			live.workers = append(live.workers, agent)
		}
		if slices.Contains(agent.Deviations, agentregister.DeviationGone) {
			continue
		}
		live.observed = append(live.observed, agent)
		if agent.Role == agentregister.RolePlanner && agent.Status != nil && !agent.Status.Expired &&
			(agent.Status.State == agentstatus.StateWorking || agent.Status.State == agentstatus.StateWaitingBackground) {
			live.planners = append(live.planners, agent)
		}
	}
	return live, nil
}

// completedDeliveries gives each item a completed delivery names the time the
// latest of them completed: installed_at when it was installed, integrated_at
// when it was pushed without install. A failed install and a revert do not
// count. A time that cannot be read is zero.
func completedDeliveries(records []delivery.Record) map[string]time.Time {
	delivered := map[string]time.Time{}
	for _, record := range records {
		var at string
		switch {
		case record.Status == delivery.StatusInstalled && record.InstalledAt != nil:
			at = *record.InstalledAt
		case record.Status == delivery.StatusInstalled:
		case record.Status == delivery.StatusIntegrated && record.PushedOID != nil:
			at = record.IntegratedAt
		default:
			continue
		}
		completed, _ := time.Parse(time.RFC3339, at)
		for _, id := range record.BacklogItems {
			if previous, ok := delivered[id]; !ok || completed.After(previous) {
				delivered[id] = completed
			}
		}
	}
	return delivered
}

// backlogDirectory resolves a project ID to its backlog data path. Workspace
// error details carry absolute paths, so only their class is kept; data path
// errors carry none and are kept whole.
func backlogDirectory(show func(workspace.ProjectID) (workspace.ProjectResult, error), readers pipelineReaders) func(string) (backlogPaths, error) {
	return func(value string) (backlogPaths, error) {
		id, err := workspace.ParseProjectID(value)
		if err != nil {
			return backlogPaths{}, backlogInvalidArguments("invalid project ID")
		}
		result, err := show(id)
		if err == nil {
			paths := backlogPaths{wrapper: result.Project.Wrapper, members: result.Project.RepoIDs, repos: result.Repos, workspace: result.Workspace, projects: backlogStores(show)}
			if paths.directory, err = result.Project.Data().Backlog(); err != nil {
				return backlogPaths{}, err
			}
			paths.work = func() (workspace.ProjectWork, error) {
				work, err := result.Project.Data().Work()
				return workspace.ProjectWork{Workspace: result.Workspace, Project: id, Dir: work}, err
			}
			paths.waitingOnOwner = func() (map[string]bool, error) {
				work, err := paths.work()
				if err != nil {
					return nil, err
				}
				return humaninput.WaitingBacklogItems(work)
			}
			paths.inWork = func() (map[string]bool, error) {
				work, err := paths.work()
				if err != nil {
					return nil, err
				}
				return taskwork.ActiveEpicBacklogItems(work)
			}
			paths.deliveries = func() ([]delivery.Record, error) {
				dir, err := result.Project.Data().Deliveries()
				if err != nil {
					return nil, err
				}
				return delivery.List(dir)
			}
			if readers.agents != nil {
				paths.agents = func() (pipelineAgents, error) { return readers.agents(result.Project) }
			}
			paths.taken = func() ([]assignment.ViewItem, error) {
				dir, err := result.Project.Data().Assignments()
				if err != nil {
					return nil, err
				}
				taken, err := assignment.Open(dir).ListOpen(assignment.Filter{View: assignment.ViewTaken})
				if err == nil && len(taken.Invalid) != 0 {
					err = fmt.Errorf("%d Assignment files cannot be read", len(taken.Invalid))
				}
				return taken.Items, err
			}
			paths.wakeJob = func(project, id string) (loop.Job, error) {
				owner, err := show(workspace.ProjectID(project))
				if err != nil {
					return loop.Job{}, err
				}
				store, err := loop.Open(project, owner.Project.Data())
				if err != nil {
					return loop.Job{}, err
				}
				return store.Show(id)
			}
			paths.plan = func(ref agentregister.Plan) (plan.View, error) {
				owner := result
				if ref.Project != string(id) {
					var err error
					owner, err = show(workspace.ProjectID(ref.Project))
					if err != nil {
						return plan.View{}, err
					}
				}
				dir, err := owner.Project.Data().Plans()
				if err != nil {
					return plan.View{}, err
				}
				return plan.Open(dir).Show(ref.ID, 0)
			}
			paths.jobs = readers.jobs
			paths.completedJobs = readers.completedJobs
			paths.now = readers.now
			paths.questions = func() ([]humaninput.Question, error) {
				work, err := paths.work()
				if err != nil {
					return nil, err
				}
				return humaninput.WaitingQuestions(work)
			}
			paths.review = func(key string) (*publication.View, error) {
				dir, err := result.Project.Data().Publications()
				if err != nil {
					return nil, err
				}
				return publication.Open(dir).ReviewRun(string(id), key)
			}
			paths.assignment = func(ref string) (assignment.Assignment, assignment.Lifecycle, error) {
				dir, err := result.Project.Data().Assignments()
				if err != nil {
					return assignment.Assignment{}, assignment.Lifecycle{}, err
				}
				store := assignment.Open(dir)
				a, err := store.Read(ref)
				if err != nil {
					return a, assignment.Lifecycle{}, err
				}
				l, err := store.Lifecycle(ref)
				return a, l, err
			}
			wakeStore := func() (loop.Store, error) { return loop.Open(string(id), result.Project.Data()) }
			paths.wakeJobs = func() ([]loop.Job, error) {
				store, err := wakeStore()
				if err != nil {
					return nil, err
				}
				return store.WakeJobs()
			}
			paths.lastRun = func(job string) (*loop.Run, error) {
				store, err := wakeStore()
				if err != nil {
					return nil, err
				}
				return store.LastRun(job)
			}
			paths.measurements = result.Project.Data().BacklogMeasurements
			paths.assignments = startedAssignments{log: result.Project.Data().AgentChoice, assignments: result.Project.Data().Assignments}
			paths.bindings = startBindings{register: agentRegisterDependencies{state: systemAbsoluteStateDirectory, now: time.Now}.store}
			if paths.archive, err = result.Project.Data().BacklogArchive(); err != nil {
				return backlogPaths{}, err
			}
			paths.directions, err = result.Project.Data().BacklogDirections()
			return paths, err
		}
		return backlogPaths{}, backlogProjectError(value, err)
	}
}

func backlogProjectError(value string, err error) error {
	var projectError *workspace.ProjectError
	switch {
	case errors.As(err, &projectError) && projectError.Class == workspace.ErrorProjectNotFound:
		return &workspace.ProjectError{Class: workspace.ErrorProjectNotFound, Detail: "project " + value + " is not registered"}
	case errors.As(err, &projectError):
		return &workspace.ProjectError{Class: projectError.Class, Detail: "could not resolve project " + value}
	}
	return &backlog.Error{Class: backlog.ClassIOError, Detail: "could not resolve project " + value}
}

func validBacklogStatus(value string) bool {
	switch backlog.Status(value) {
	case backlog.StatusOpen, backlog.StatusDone:
		return true
	}
	return false
}

// filterBacklogItems matches status, repo, agent, priority, type, automation and case-insensitive topic.
func filterBacklogItems(items []backlog.Summary, status backlog.Status, repo, topic string, agent *string, priority *backlog.Priority, itemType *backlog.Type, automation *backlog.Automation) []backlog.Summary {
	filtered := []backlog.Summary{}
	for _, item := range items {
		if (status == "" || item.Status == status) && (repo == "" || slices.Contains(item.Repos, repo)) &&
			(agent == nil || item.Agent == *agent) && (priority == nil || item.Priority == *priority) &&
			(itemType == nil || item.Type == *itemType) && (automation == nil || item.Automation == *automation) &&
			(topic == "" || slices.ContainsFunc(item.Topics, func(t string) bool { return strings.EqualFold(t, topic) })) {
			filtered = append(filtered, item)
		}
	}
	return filtered
}

// backlogStores opens the active backlog of a Project through show and
// resolves no other data path of it.
func backlogStores(show func(workspace.ProjectID) (workspace.ProjectResult, error)) func(string) (backlog.Store, error) {
	return func(value string) (backlog.Store, error) {
		id, err := workspace.ParseProjectID(value)
		if err != nil {
			return backlog.Store{}, backlogInvalidArguments("invalid project ID")
		}
		result, err := show(id)
		if err != nil {
			return backlog.Store{}, backlogProjectError(value, err)
		}
		directory, err := result.Project.Data().Backlog()
		if err != nil {
			return backlog.Store{}, err
		}
		return backlog.Open(directory), nil
	}
}

func backlogInvalidArguments(detail string) error {
	return &backlog.Error{Class: backlog.ClassInvalidArguments, Detail: detail}
}

// writeBacklogJSON uses the same encoding as the item files.
func writeBacklogJSON(out io.Writer, value any) error {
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

func writeBacklogListText(out io.Writer, project, filter string, result backlog.ListResult) error {
	var b strings.Builder
	if len(result.Items) == 0 && len(result.Invalid) == 0 {
		if filter != "" {
			fmt.Fprintf(&b, "No %s backlog items in project %s.\n", filter, project)
		} else {
			fmt.Fprintf(&b, "No backlog items in project %s.\n", project)
		}
	}
	for _, item := range result.Items {
		fmt.Fprintf(&b, "%s  %s  %d notes  %s  %s%s", item.ID, item.UpdatedAt, item.NoteCount, item.Status, item.Title, backlogTagsText("  repos: ", "  topics: ", "", item.Repos, item.Topics))
		if item.Agent != "" {
			fmt.Fprintf(&b, "  agent: %s", item.Agent)
		}
		if item.Priority != "" {
			fmt.Fprintf(&b, "  priority: %s", item.Priority)
		}
		if item.Type != "" {
			fmt.Fprintf(&b, "  type: %s", item.Type)
		}
		fmt.Fprintf(&b, "  phase: %s\n", item.Phase)
	}
	for _, invalid := range result.Invalid {
		fmt.Fprintf(&b, "invalid: %s: %s\n", invalid.File, invalid.Error)
	}
	_, err := io.WriteString(out, b.String())
	return err
}

func writeBacklogQueueText(out io.Writer, project string, queue backlog.Queue) error {
	var b strings.Builder
	if len(queue.Items) == 0 && len(queue.InWork) == 0 && len(queue.Invalid) == 0 {
		fmt.Fprintf(&b, "No backlog items in the queue of project %s.\n", project)
	}
	for i, item := range queue.Items {
		fmt.Fprintf(&b, "%d. %s %s", i+1, item.ID, item.Agent)
		switch {
		case item.Next:
			b.WriteString(" next")
		case item.Startable:
			b.WriteString(" startable")
		}
		b.WriteString("\n")
	}
	for _, item := range queue.InWork {
		fmt.Fprintf(&b, "in work: %s %s\n", item.ID, item.Agent)
	}
	for _, invalid := range queue.Invalid {
		fmt.Fprintf(&b, "invalid: %s: %s\n", invalid.File, invalid.Error)
	}
	_, err := io.WriteString(out, b.String())
	return err
}

func writeBacklogPipelineText(out io.Writer, pipeline backlog.Pipeline, planning []pipelinePlanner, sources []agentListSource, invalid []backlog.InvalidFile) error {
	var b strings.Builder
	for _, planner := range planning {
		id, title := "-", "-"
		if planner.Plan != nil {
			id = planner.Plan.String()
		}
		if planner.Title != nil {
			title = *planner.Title
		}
		fmt.Fprintf(&b, "%s  %s  %s  %s  agent: %s\n", id, backlog.PipelinePlanning, planner.Since, title, planner.Agent)
	}
	for _, item := range pipeline.Items {
		since := "-"
		if item.Since != nil {
			since = *item.Since
		}
		fmt.Fprintf(&b, "%s  %s  %s  %s%s", item.ID, item.Phase, since, item.Title, backlogTagsText("  repos: ", "", "", item.Repos, nil))
		if item.Agent != "" {
			fmt.Fprintf(&b, "  agent: %s", item.Agent)
		}
		b.WriteString("\n")
	}
	for _, wait := range pipeline.Waits {
		fmt.Fprintf(&b, "%s  waits on %s\n", wait.Item, wait.WaitsOn)
	}
	c := pipeline.Counts
	fmt.Fprintf(&b, "planning %d, queue %d, design %d, development %d, review %d, test %d, prod %d\n", c.Planning, c.Queue, c.Design, c.Development, c.Review, c.Test, c.Prod)
	for _, source := range sources {
		if source.Status != "ok" {
			fmt.Fprintf(&b, "%s: %s: %s\n", source.Source, source.Status, source.Error)
		}
	}
	for _, invalid := range invalid {
		fmt.Fprintf(&b, "invalid: %s: %s\n", invalid.File, invalid.Error)
	}
	_, err := io.WriteString(out, b.String())
	return err
}

// backlogItemView is an item as the commands print it in JSON: the stored
// item with the automation value and reason derived from its latest
// assessment. Read commands that compute phase include it.
type backlogItemView struct {
	backlog.Item
	Phase         backlog.Phase      `json:"phase,omitempty"`
	Automation    backlog.Automation `json:"automation,omitempty"`
	AutomationWhy string             `json:"automation_why,omitempty"`
	Directions    []string           `json:"directions"`
}

func newBacklogItemView(item backlog.Item, phase backlog.Phase) backlogItemView {
	view := backlogItemView{Item: item, Phase: phase, Directions: item.Directions}
	if view.Directions == nil {
		view.Directions = []string{}
	}
	if latest, ok := item.LatestAssessment(); ok {
		view.Automation, view.AutomationWhy = latest.Automation(), latest.Why
	}
	return view
}

type backlogAttachedItemView struct {
	backlogItemView
	File        *backlogFileView        `json:"file,omitempty"`
	Attachments []backlogAttachmentView `json:"attachments,omitempty"`
}

func newBacklogAttachedItemView(store backlog.Store, item backlog.Item, phase backlog.Phase, attachments []backlog.Attachment) (backlogAttachedItemView, error) {
	views, err := backlogAttachmentViews(store, item.ID, attachments)
	if err != nil {
		return backlogAttachedItemView{}, err
	}
	view := backlogAttachedItemView{backlogItemView: newBacklogItemView(item, phase), Attachments: views}
	if item.File != nil {
		path, state, err := store.FileState(item)
		if err != nil {
			return backlogAttachedItemView{}, err
		}
		view.File = &backlogFileView{item.File.Name, item.File.Size, path, state}
	}
	return view, nil
}

type backlogAttachments struct {
	ID          string                  `json:"id"`
	Attachments []backlogAttachmentView `json:"attachments"`
}

// backlogAttachmentView is an attachment with the absolute path of Ply's
// copy, so readers never derive the backlog directory themselves.
type backlogAttachmentView struct {
	backlog.Attachment
	Path string `json:"path"`
}

// backlogFileView is the file of an item added with --file, with the absolute
// path of Ply's copy and what is there, as show prints in text.
type backlogFileView struct {
	Name  string            `json:"name"`
	Size  int64             `json:"size"`
	Path  string            `json:"path"`
	State backlog.FileState `json:"state"`
}

func backlogAttachmentViews(store backlog.Store, id string, attachments []backlog.Attachment) ([]backlogAttachmentView, error) {
	views := make([]backlogAttachmentView, 0, len(attachments))
	for _, attachment := range attachments {
		path, _, err := store.AttachmentState(id, attachment)
		if err != nil {
			return nil, err
		}
		views = append(views, backlogAttachmentView{attachment, path})
	}
	return views, nil
}

func writeBacklogAttachmentsJSON(out io.Writer, store backlog.Store, id string, attachments []backlog.Attachment) error {
	views, err := backlogAttachmentViews(store, id, attachments)
	if err != nil {
		return err
	}
	return writeBacklogJSON(out, backlogAttachments{id, views})
}

func writeBacklogAttachmentsText(out io.Writer, store backlog.Store, id string, attachments []backlog.Attachment) error {
	var b strings.Builder
	if len(attachments) == 0 {
		fmt.Fprintf(&b, "No attachments on item %s.\n", id)
	}
	for _, attachment := range attachments {
		path, state, err := store.AttachmentState(id, attachment)
		if err != nil {
			return err
		}
		fmt.Fprintf(&b, "%s  %d bytes  %s  %s  %s\n", attachment.Name, attachment.Size, attachment.AddedAt, state, path)
	}
	_, err := io.WriteString(out, b.String())
	return err
}

// writeBacklogItemText prints the item; an empty phase is not printed.
func writeBacklogItemText(out io.Writer, store backlog.Store, item backlog.Item, phase backlog.Phase, attachments []backlog.Attachment) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%s  %s\nCreated: %s\nStatus: %s\n%s", item.ID, item.Title, item.CreatedAt, item.Status, backlogTagsText("Repos: ", "Topics: ", "\n", item.Repos, item.Topics))
	if item.Agent != "" {
		fmt.Fprintf(&b, "agent: %s\n", item.Agent)
	}
	if item.Priority != "" {
		fmt.Fprintf(&b, "priority: %s\n", item.Priority)
	}
	if item.Type != "" {
		fmt.Fprintf(&b, "type: %s\n", item.Type)
	}
	if phase != "" {
		fmt.Fprintf(&b, "phase: %s\n", phase)
	}
	if item.WaitsOn != nil {
		fmt.Fprintf(&b, "waits on: %s\n", item.WaitsOn)
	}
	if item.MovedToOpenAt != "" {
		fmt.Fprintf(&b, "moved to open: %s\n", item.MovedToOpenAt)
	}
	if len(item.Directions) > 0 {
		fmt.Fprintf(&b, "directions: %s\n", strings.Join(item.Directions, ", "))
	}
	if item.File != nil {
		path, state, err := store.FileState(item)
		if err != nil {
			return err
		}
		fmt.Fprintf(&b, "File: %s (%d bytes, %s)\nPath: %s\n", item.File.Name, item.File.Size, state, path)
	}
	for _, attachment := range attachments {
		path, state, err := store.AttachmentState(item.ID, attachment)
		if err != nil {
			return err
		}
		fmt.Fprintf(&b, "Attachment: %s (%d bytes, %s)\nPath: %s\n", attachment.Name, attachment.Size, state, path)
	}
	fmt.Fprintf(&b, "\n%s", withNewline(item.Text))
	for i, note := range item.Notes {
		by := ""
		if note.Author != "" {
			by = " by " + note.Author
		}
		fmt.Fprintf(&b, "\nNote %d %s%s:\n%s%s", i+1, note.At, by, backlogTagsText("Repos: ", "Topics: ", "\n", note.Repos, note.Topics), withNewline(note.Text))
	}
	for i, assessment := range item.Assessments {
		writeBacklogAssessmentText(&b, i, assessment)
	}
	_, err := io.WriteString(out, b.String())
	return err
}

// writeBacklogAssessmentText prints entry i of an assessment log, active or archived.
func writeBacklogAssessmentText(b *strings.Builder, i int, assessment backlog.Assessment) {
	job := ""
	if assessment.Job != "" {
		job = " (job " + assessment.Job + ")"
	}
	fmt.Fprintf(b, "\nAssessment %d %s by %s%s: %s\nWhy: %s\n", i+1, assessment.At, assessment.Agent, job, assessment.Outcome, assessment.Why)
	if assessment.Checked != "" {
		fmt.Fprintf(b, "Checked: %s\n", assessment.Checked)
	}
	if assessment.Next != "" {
		fmt.Fprintf(b, "Next: %s\n", assessment.Next)
	}
}

func writeBacklogGroupsText(out io.Writer, project string, result backlog.GroupListResult) error {
	var b strings.Builder
	if len(result.Groups) == 0 && len(result.Invalid) == 0 {
		fmt.Fprintf(&b, "No archive groups in project %s.\n", project)
	}
	for _, group := range result.Groups {
		fmt.Fprintf(&b, "%s  %d items  %s\n", group.Group, group.ItemCount, group.LastArchivedAt)
	}
	for _, invalid := range result.Invalid {
		fmt.Fprintf(&b, "invalid: %s: %s\n", invalid.File, invalid.Error)
	}
	_, err := io.WriteString(out, b.String())
	return err
}

type backlogArchivedItemView struct {
	backlog.ArchivedItem
	Group string `json:"group"`
}

func writeBacklogArchivedItemsText(out io.Writer, archive backlog.Archive, items []backlog.ArchivedItem, group string) error {
	var b strings.Builder
	for i, item := range items {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "%s  %s\nCreated: %s\nArchived: %s", item.ID, item.Title, item.CreatedAt, item.ArchivedAt)
		if group != "" {
			fmt.Fprintf(&b, " (group: %s)", group)
		}
		b.WriteByte('\n')
		b.WriteString(backlogTagsText("Repos: ", "Topics: ", "\n", item.Repos, item.Topics))
		if item.Type != "" {
			fmt.Fprintf(&b, "type: %s\n", item.Type)
		}
		if item.File != nil {
			path, state, err := archive.FileState(item)
			if err != nil {
				return err
			}
			fmt.Fprintf(&b, "File: %s (%d bytes, %s)\nPath: %s\n", item.File.Name, item.File.Size, state, path)
		}
		fmt.Fprintf(&b, "\n%s", withNewline(item.Text))
		for j, note := range item.Notes {
			by := ""
			if note.Author != "" {
				by = " by " + note.Author
			}
			fmt.Fprintf(&b, "\nNote %d %s%s:\n%s%s", j+1, note.At, by, backlogTagsText("Repos: ", "Topics: ", "\n", note.Repos, note.Topics), withNewline(note.Text))
		}
		for j, assessment := range item.Assessments {
			writeBacklogAssessmentText(&b, j, backlog.Assessment(assessment))
		}
	}
	_, err := io.WriteString(out, b.String())
	return err
}

// backlogTagsText writes each non-empty list after its label and before end.
func backlogTagsText(reposLabel, topicsLabel, end string, repos, topics []string) string {
	var b strings.Builder
	if len(repos) > 0 {
		b.WriteString(reposLabel + strings.Join(repos, ", ") + end)
	}
	if len(topics) > 0 {
		b.WriteString(topicsLabel + strings.Join(topics, ", ") + end)
	}
	return b.String()
}

func withNewline(text string) string {
	if strings.HasSuffix(text, "\n") {
		return text
	}
	return text + "\n"
}

func init() {
	RootCmd.AddCommand(newBacklogCommand(workspace.SystemDependencies()))
}
