package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentlaunch"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/plan"
	"github.com/devdimensionlab/plybuild/internal/publication"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

// publisherConversation uses the running session, independently of the free-form
// publication actor and agent labels.
func publisherConversation() string {
	provider, session, err := agentSession()
	if err != nil {
		return ""
	}
	actor := provider + ":" + session
	deps := systemAgentRegisterDependencies()
	store, err := deps.store()
	if err != nil {
		return ""
	}
	records, _, err := store.List()
	if err != nil || !slices.ContainsFunc(records, func(r agentregister.Record) bool { return r.Actor == actor }) {
		return ""
	}
	agents, err := deps.herdr.List()
	if err != nil {
		return ""
	}
	observed := (&agentHerdrReading{agents: agents, listed: true}).register()
	for _, row := range agentregister.Merge(records, observed, nil, nil) {
		if row.Actor == actor {
			return row.ConversationID
		}
	}
	return ""
}

func newPublicationCommand(d workspace.Dependencies) *cobra.Command {
	return newPublicationCommandWith(d, systemAbsoluteStateDirectory, systemFolderTrustConfig, agentlaunch.Start, systemShareWorkspace, systemAgentRegisterDependencies().displayQuestion)
}

func newPublicationCommandWith(d workspace.Dependencies, state stateDirectory, config folderTrustConfig, start func(context.Context, agentlaunch.Request) (agentlaunch.Result, error), find shareWorkspaceFinder, display questionDisplay) *cobra.Command {
	command := &cobra.Command{
		Use:   "publication",
		Short: "Publish, list, show and withdraw runs that other applications deliver through Ply",
		Long: "A run is a finished result of an application, such as a code map or a workflow view, stored unchanged with publication.json written by Ply.\n" +
			"Runs live in <project wrapper>/data/publications/,\n" +
			"as <repo-id or _project>/<category>/[<agent>/]<run>/. A published run is never changed; Ply keeps review runs linked with --delivery or --commit, every run with --plan whose plan is not done and the newest two other runs per path.\n" +
			"--module <path> (with --repo) selects a module of the repo, such as a directory with pom.xml; its runs stand beside the repo's own and are listed only with --module or --modules.\n" +
			"Withdraw hides the runs of a path from list until the next publish; it removes nothing.\n" +
			"Without --project the single Project whose wrapper contains the current directory is used.",
		Example: "  ply publication publish --project ply --repo ply-code-map --category code-map --dir out --entry index.html --title 'Kodekart'\n" +
			"  ply publication publish --project ply --category workflow --agent ply-epic --plan PLAN-49 --dir out --entry index.html --title 'PLAN-49'\n" +
			"  ply publication list --project ply --plan PLAN-49 --format json\n" +
			"  ply publication show --project ply --repo ply-code-map --category code-map --format json\n" +
			"  ply publication withdraw --project ply --repo ply-planning --category code-health",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return publicationInvalidArguments("unknown publication command")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	// Flag errors from pflag repeat the raw input, so the detail names only the flag.
	command.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return publicationInvalidArguments(flagErrorDetail(err))
	})

	var project, format string
	var request publication.Request
	var filter publication.Filter
	var run string
	var epic string
	var commitLinks []string
	var questionFlags questionDraftFlags
	addFlags := func(c *cobra.Command) *cobra.Command {
		if c.Flags().Lookup("project") == nil {
			c.Flags().StringVar(&project, "project", "", "Project ID (default: the Project whose wrapper contains the current directory)")
		}
		c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
		c.Args = func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 {
				return publicationInvalidArguments("expected no positional arguments")
			}
			if format != "text" && format != "json" {
				return publicationInvalidArguments("--format must be text or json")
			}
			// The store reads an empty module as none, so the flag must say something.
			if module := cmd.Flags().Lookup("module"); module != nil && module.Changed && module.Value.String() == "" {
				return publicationInvalidArguments("--module must not be empty")
			}
			return nil
		}
		command.AddCommand(c)
		return c
	}
	var resolved workspace.ProjectRecord
	open := func() (publication.Store, error) {
		var root string
		var err error
		if resolved, root, err = resolvePublicationProject(d, project); err != nil {
			return publication.Store{}, err
		}
		return openProjectPublications(resolved, root, time.Now)
	}
	readback := func(cmd *cobra.Command, v publication.View) error {
		if format == "json" {
			return writeAssignmentJSON(cmd.OutOrStdout(), v)
		}
		_, err := io.WriteString(cmd.OutOrStdout(), publicationText(v))
		return err
	}

	publishCommand := addFlags(&cobra.Command{
		Use:   "publish --category <category> --dir <dir> --entry <file> --title <title>",
		Short: "Store the files of a directory as a new run",
		Long: "Copy every regular file under --dir as a new run of the repo (--repo) or the whole Project (no --repo), the category and optionally the agent.\n" +
			"--entry names the file to open; --plan links the run to a plan of the Project, which must exist; --source is a short producer ID such as a commit.\n" +
			"--category review requires review.json with format_version 2 and a non-empty title. Optional images must list .png or .svg files at the root of --dir and include every inline image in a Markdown entry. Optional video and poster must name files at the root of --dir. A video must be a readable mp4 of at least 6 seconds; optional video_steps (a positive integer, requires video) raises that to 6 seconds per step. Optional image_density maps a listed .png file name to 1, 2 or 3 (pixels per displayed point; unlisted images have 1).\n" +
			"Optional option_slides in review.json maps a choice ID to a non-empty ordered list of slide numbers counted from 1, such as {\"a\":[3,2]}; the first is opened when the choice is pressed. A slide belongs to at most one choice, and choices and slides may stay unlinked. Slides are the parts of slides.md, or of --entry without it, between lines that are exactly --- outside code blocks at the top level of the CommonMark document, leaving out blank parts. Ply stores the slides as slide_lines next to option_slides: the first and last line with content of each slide, counted from 1, in the stored file; review.json must omit slide_lines. Every number must name a slide, and with a question every ID must be one of its choices, Annet included. A question with only Godta and Avvis, also as explicit --option godta and avvis, stores {\"godta\":[1]} when review.json omits option_slides and the package has a slide.\n" +
			"With --category review, --epic fills changes in the stored review.json from every repository bound to that Epic. The source review.json must omit changes.\n" +
			"With --category review, --text, --reason, --activity-id and --activity-title ask a question scoped to the publication's Project and repository with the key review/<run>. Repeat --option, --label and --consequence for 2–5 custom choices, or omit them for Godta and Avvis. Ply adds Annet as the last choice. Repeat --backlog-item for up to 32 distinct backlog items in the Project. The run lists the items, and a question makes them wait on the answer. With --plan the question also waits on that plan, so ply plan show lists it until it is answered. The question requires CLAUDE_CODE_SESSION_ID or CODEX_THREAD_ID and adds question_id to the result.\n" +
			"With --category review, repeat --delivery <epic>.<repo> to link existing deliveries in the Project. With --delivery and no question flags, --backlog-item links an active or archived Project backlog item to the run without asking a question.\n" +
			"With --category review, repeat --commit <repo>@<oid> to link commits pushed to the target branch of the repo's registered remote. Ply fetches the remote tip if it is missing locally. --commit excludes question flags. --backlog-item links an active or archived Project backlog item without asking a question.\n" +
			"Symlinks, publication.json at the top, and more than 1000 files are refused before anything is stored. The actor is --actor or PLY_ACTOR.\n" +
			"The stored run is recorded as material on the ply loop run it belongs to (see ply loop runs --help).",
		RunE: func(cmd *cobra.Command, args []string) error {
			asked := slices.DeleteFunc(slices.Clone(questionFlagNames), func(name string) bool { return !cmd.Flags().Changed(name) })
			hasCommits := len(commitLinks) != 0
			if (hasCommits || len(request.Deliveries) != 0) && len(asked) == 1 && asked[0] == "backlog-item" {
				asked = nil
			}
			ask := len(asked) != 0
			request.BacklogItems = questionFlags.draft.BacklogItems
			useEpic := cmd.Flags().Changed("epic")
			if (ask || useEpic || hasCommits || len(request.Deliveries) != 0) && request.Category != publication.ReviewCategory {
				return publicationInvalidArguments("--epic, --delivery, --commit and question flags require --category review")
			}
			if hasCommits && ask {
				return publicationInvalidArguments("--commit excludes question flags")
			}
			s, err := open()
			if err != nil {
				return err
			}
			request.Project = string(resolved.ID)
			if request.Repo != "" && !slices.Contains(resolved.RepoIDs, workspace.RepoID(request.Repo)) {
				return publicationInvalidArguments("--repo must be a repo ID of project " + request.Project)
			}
			if request.Plan != "" {
				if err := checkPublicationPlan(resolved, request.Plan); err != nil {
					return err
				}
			}
			if !ask {
				if err := checkPublicationBacklogItems(resolved, request.BacklogItems); err != nil {
					return err
				}
			}
			request.Commits, err = resolvePublicationCommits(cmd.Context(), d, resolved, commitLinks)
			if err != nil {
				return err
			}
			deps := humaninput.SystemDependencies()
			deps.Workspace.Dependencies = d
			var question publicationQuestion
			if ask {
				question, err = preparePublicationQuestion(deps, request, questionFlags, asked)
				if err != nil {
					return err
				}
				request.QuestionOptions = humaninput.StoredOptionIDs(question.draft)
				request.FirstSlideOption = question.firstSlideOption()
			}
			if useEpic {
				request.ReviewChanges, err = publicationEpicChanges(deps.Workspace, request.Project, epic)
				if err != nil {
					return err
				}
			}
			if request.Actor == "" {
				request.Actor = os.Getenv("PLY_ACTOR")
			}
			request.ConversationID = publisherConversation()
			var questionID string
			var askErr error
			var createdQuestion humaninput.Question
			if ask {
				deps.WaitingChanged = func(q humaninput.Question) { createdQuestion = q }
				s = s.WithReviewStored(func(v publication.View) {
					questionID, askErr = question.ask(deps, v.Run)
				})
			}
			var v publication.View
			if len(request.Deliveries) != 0 {
				slices.Sort(request.Deliveries)
				v, err = publishWithDeliveries(s, resolved, request)
			} else {
				v, err = s.Publish(request)
			}
			if v.Run == "" {
				return err
			}
			recordLoopMaterial(d, cmd.ErrOrStderr(), loop.Material{Effect: loop.Created, Kind: loop.PublicationMaterial, Project: v.Project, Repo: v.Repo, Module: v.Publication.Module, Agent: v.Agent, Category: v.Category, Run: v.Run})
			if createdQuestion.QuestionID != "" {
				display(cmd.ErrOrStderr(), question.root, createdQuestion)
			}
			err = errors.Join(err, askErr)
			if writeErr := writePublicationPublish(cmd.OutOrStdout(), format, v, questionID); writeErr != nil && err == nil {
				err = &publication.Error{Class: publication.ClassIOError, Detail: fmt.Sprintf("run %s was stored; writing its readback failed", v.Run)}
			}
			return err
		},
	})
	publishCommand.Flags().StringVar(&request.Repo, "repo", "", "repo ID of the Project (default: the whole Project)")
	publishCommand.Flags().StringVar(&request.Module, "module", "", "module path in the repo, such as dom/app (default: the repo itself)")
	publishCommand.Flags().StringVar(&request.Category, "category", "", "category such as code-map or workflow (required)")
	publishCommand.Flags().StringVar(&request.Agent, "agent", "", "agent that performed the work")
	publishCommand.Flags().StringVar(&request.Plan, "plan", "", "PLAN-<n> of the Project the run belongs to")
	publishCommand.Flags().StringVar(&request.Dir, "dir", "", "directory with the files to publish (required)")
	publishCommand.Flags().StringVar(&request.Entry, "entry", "", "file to open, relative to --dir (required)")
	publishCommand.Flags().StringVar(&request.Title, "title", "", "one line (required)")
	publishCommand.Flags().StringVar(&request.Source, "source", "", "short producer ID such as a commit")
	publishCommand.Flags().StringVar(&request.Actor, "actor", "", "who publishes (default: PLY_ACTOR)")
	publishCommand.Flags().StringVar(&epic, "epic", "", "Epic whose repository changes fill the stored review.json")
	publishCommand.Flags().StringArrayVar(&request.Deliveries, "delivery", nil, "link a delivery ID <epic>.<repo> to the review (repeatable)")
	publishCommand.Flags().StringArrayVar(&commitLinks, "commit", nil, "link a target branch commit <repo>@<oid> to the review (repeatable)")
	questionFlags.bind(publishCommand)

	var projects []string
	listCommand := &cobra.Command{
		Use:   "list",
		Short: "List the newest run of every path, newest first",
		Long: "Filters select runs before the newest of each path is taken; --all lists every kept run.\n" +
			"Runs whose publication.json cannot be read are listed under invalid. Review runs show linked deliveries and backlog items when present. JSON includes linked commits as commits: [{repo, oid, committed_at}]. Use ply delivery list for delivery status and installation time.\n" +
			"Repeat --project to list several Projects in the given order. JSON has projects instead of project a project_outcomes result for each Project, and project_id on every item and invalid entry. Text lines start with the Project ID.",
		RunE: func(cmd *cobra.Command, args []string) error {
			if problem := repeatedFlagProblem("project", projects); problem != "" {
				return publicationInvalidArguments(problem)
			}
			if len(projects) > 1 {
				return listPublicationsOfProjects(cmd.OutOrStdout(), d, projects, filter, format)
			}
			project = strings.Join(projects, "")
			s, err := open()
			if err != nil {
				return err
			}
			result, err := listProjectPublications(s, resolved, filter)
			if err != nil {
				return err
			}
			if format == "json" {
				return writeAssignmentJSON(cmd.OutOrStdout(), struct {
					Kind          string              `json:"kind"`
					SchemaVersion int                 `json:"schema_version"`
					Project       workspace.ProjectID `json:"project"`
					publication.ListResult
				}{publication.ListKind, publication.SchemaVersion, resolved.ID, result})
			}
			_, err = io.WriteString(cmd.OutOrStdout(), publicationListText(result))
			return err
		},
	}
	listCommand.Flags().StringArrayVar(&projects, "project", nil, "Project ID, repeatable (default: the Project whose wrapper contains the current directory)")
	addFlags(listCommand)
	listCommand.Flags().StringVar(&filter.Repo, "repo", "", "only runs of this repo ID")
	listCommand.Flags().StringVar(&filter.Module, "module", "", "only runs of this module of --repo, not its descendants")
	listCommand.Flags().BoolVar(&filter.Modules, "modules", false, "also runs of every module of the selected repos")
	listCommand.Flags().StringVar(&filter.Category, "category", "", "only runs of this category")
	listCommand.Flags().StringVar(&filter.Agent, "agent", "", "only runs of this agent")
	listCommand.Flags().StringVar(&filter.Plan, "plan", "", "only runs of this plan")
	listCommand.Flags().BoolVar(&filter.All, "all", false, "every kept run, not only the newest per path")

	var showRepo, showModule, showCategory, showAgent string
	showCommand := addFlags(&cobra.Command{
		Use:   "show --category <category> [--run <run>]",
		Short: "Show one run with the absolute path of its directory",
		Long:  "Without --repo the run of the whole Project is shown; without --run the newest run of the path. Review runs show linked deliveries and backlog items when present. JSON includes linked commits as commits: [{repo, oid, committed_at}].",
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := open()
			if err != nil {
				return err
			}
			v, err := s.Show(showRepo, showModule, showCategory, showAgent, run)
			if err != nil {
				if missing, ok := errors.AsType[*publication.Error](err); ok &&
					missing.Class == publication.ClassNotFound && format == "text" && showRepo == "" && run != "" {
					var hints strings.Builder
					for _, match := range s.FindRepoRuns(showCategory, showAgent, run) {
						fmt.Fprintf(&hints, "\nfound under repo %s: %s", match.Repo, publicationShowCommand(match))
					}
					return &publication.Error{Class: missing.Class, Detail: missing.Detail + hints.String()}
				}
				return err
			}
			views := []publication.View{v}
			if err := addApprovedDeliveries(resolved, views); err != nil {
				return err
			}
			return readback(cmd, views[0])
		},
	})
	showCommand.Flags().StringVar(&showRepo, "repo", "", "repo ID (default: the whole Project)")
	showCommand.Flags().StringVar(&showModule, "module", "", "module path in the repo (default: the repo itself)")
	showCommand.Flags().StringVar(&showCategory, "category", "", "category (required)")
	showCommand.Flags().StringVar(&showAgent, "agent", "", "agent")
	showCommand.Flags().StringVar(&run, "run", "", "run ID (default: the newest)")

	var withdrawRepo, withdrawModule, withdrawCategory, withdrawAgent, withdrawActor string
	withdrawCommand := addFlags(&cobra.Command{
		Use:   "withdraw --category <category>",
		Short: "Hide the runs of a path from list and show until the next publish",
		Long: "Store withdrawn.json in the path with its newest run: list and show without --run leave out that run and every older one, and a later publish is shown again.\n" +
			"No run is removed and show --run still reads a withdrawn run. Without --repo the path of the whole Project is withdrawn; without --agent only the path without agent.\n" +
			"Withdrawing a path whose newest run is already withdrawn returns the stored withdrawal unchanged. The actor is --actor or PLY_ACTOR.",
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := open()
			if err != nil {
				return err
			}
			if withdrawRepo != "" && !slices.Contains(resolved.RepoIDs, workspace.RepoID(withdrawRepo)) {
				return publicationInvalidArguments("--repo must be a repo ID of project " + string(resolved.ID))
			}
			if withdrawActor == "" {
				withdrawActor = os.Getenv("PLY_ACTOR")
			}
			w, err := s.Withdraw(string(resolved.ID), withdrawRepo, withdrawModule, withdrawCategory, withdrawAgent, withdrawActor)
			if err != nil {
				return err
			}
			if format == "json" {
				return writeAssignmentJSON(cmd.OutOrStdout(), struct {
					publication.Withdrawal
					Module string `json:"module"`
				}{w, publication.DisplayModule(w.Module)})
			}
			_, err = io.WriteString(cmd.OutOrStdout(), withdrawalText(w))
			return err
		},
	})
	withdrawCommand.Flags().StringVar(&withdrawRepo, "repo", "", "repo ID of the Project (default: the whole Project)")
	withdrawCommand.Flags().StringVar(&withdrawModule, "module", "", "module path in the repo (default: the repo itself)")
	withdrawCommand.Flags().StringVar(&withdrawCategory, "category", "", "category (required)")
	withdrawCommand.Flags().StringVar(&withdrawAgent, "agent", "", "agent")
	withdrawCommand.Flags().StringVar(&withdrawActor, "actor", "", "who withdraws (default: PLY_ACTOR)")
	addShareCommands(command, addFlags, open, func() workspace.ProjectRecord { return resolved }, d, state, config, start, find, &format)
	return command
}

func writePublicationPublish(out io.Writer, format string, v publication.View, questionID string) error {
	if format == "json" {
		return writeAssignmentJSON(out, struct {
			publication.View
			QuestionID string `json:"question_id,omitempty"`
		}{v, questionID})
	}
	body := publicationText(v) + "read: " + publicationShowCommand(v) + "\n"
	if questionID != "" {
		body += "question_id " + questionID + "\n"
	}
	_, err := io.WriteString(out, body)
	return err
}

func publicationShowCommand(v publication.View) string {
	var command strings.Builder
	command.WriteString("ply publication show")
	add := func(flag, value string) {
		if value != "" {
			fmt.Fprintf(&command, " --%s='%s'", flag, strings.ReplaceAll(value, "'", "'\"'\"'"))
		}
	}
	add("project", v.Project)
	add("repo", v.Repo)
	add("module", v.Publication.Module)
	add("category", v.Category)
	add("agent", v.Agent)
	add("run", v.Run)
	return command.String()
}

// resolvePublicationProject maps Project lookup failures to fixed details
// without paths, as resolvePlanProject does.
func listProjectPublications(s publication.Store, project workspace.ProjectRecord, filter publication.Filter) (publication.ListResult, error) {
	result, err := s.List(filter)
	if err != nil {
		return result, err
	}
	return result, addApprovedDeliveries(project, result.Items)
}

func listPublicationsOfProjects(out io.Writer, d workspace.Dependencies, projects []string, filter publication.Filter, format string) error {
	records, root, err := workspace.ResolveDefinedProjectsWithRoot(d, projects)
	if err != nil {
		return err
	}
	type item struct {
		ProjectID workspace.ProjectID `json:"project_id"`
		publication.View
	}
	type invalid struct {
		ProjectID workspace.ProjectID `json:"project_id"`
		publication.InvalidRun
	}
	items, invalidEntries := []item{}, []invalid{}
	var output strings.Builder
	outcomes := make([]workspace.ProjectOutcome, 0, len(records))
	for _, record := range records {
		s, err := openProjectPublications(record, root, time.Now)
		var result publication.ListResult
		if err == nil {
			result, err = listProjectPublications(s, record, filter)
		}
		var code string
		if typed, ok := errors.AsType[*publication.Error](err); ok {
			code = typed.Class
		}
		outcomes = append(outcomes, workspace.NewProjectOutcome(record.ID, code, err))
		if err != nil {
			var invalidArguments *publication.Error
			if errors.As(err, &invalidArguments) && invalidArguments.Class == publication.ClassInvalidArguments {
				return err
			}
			result = publication.ListResult{Invalid: []publication.InvalidRun{{Error: err.Error()}}}
		}
		for _, v := range result.Items {
			items = append(items, item{record.ID, v})
		}
		for _, entry := range result.Invalid {
			invalidEntries = append(invalidEntries, invalid{record.ID, entry})
		}
		if format == "text" {
			writeProjectListText(&output, record.ID, publicationListText(result))
		}
	}
	if format == "json" {
		return writeAssignmentJSON(out, struct {
			Kind            string                     `json:"kind"`
			SchemaVersion   int                        `json:"schema_version"`
			Projects        []string                   `json:"projects"`
			ProjectOutcomes []workspace.ProjectOutcome `json:"project_outcomes"`
			Items           []item                     `json:"items"`
			Invalid         []invalid                  `json:"invalid"`
		}{publication.ListKind, publication.SchemaVersion, projects, outcomes, items, invalidEntries})
	}
	_, err = io.WriteString(out, output.String())
	return err
}

func writeProjectListText(out *strings.Builder, project workspace.ProjectID, listing string) {
	for line := range strings.SplitSeq(strings.TrimSuffix(listing, "\n"), "\n") {
		fmt.Fprintf(out, "%s %s\n", project, line)
	}
}

func resolvePublicationProject(d workspace.Dependencies, value string) (workspace.ProjectRecord, string, error) {
	project, root, err := workspace.ResolveDefinedProjectWithRoot(d, workspace.ProjectID(value))
	if err != nil {
		err = assignmentProjectError(value, err)
	}
	var projectError *workspace.ProjectError
	if err != nil && !errors.As(err, &projectError) {
		return workspace.ProjectRecord{}, "", &publication.Error{Class: publication.ClassIOError, Detail: "could not resolve the project"}
	}
	return project, root, err
}

// publicationPlanDone reports whether a plan of project has status done; a
// plan that cannot be read is not done, so its runs are kept.
func publicationPlanDone(project workspace.ProjectRecord) func(string) bool {
	return func(id string) bool {
		directory, err := project.Data().Plans()
		if err != nil {
			return false
		}
		v, err := plan.Open(directory).Show(id, 0)
		return err == nil && v.Plan.Status == plan.StatusDone
	}
}

func checkPublicationPlan(project workspace.ProjectRecord, id string) error {
	directory, err := project.Data().Plans()
	if err != nil {
		return err
	}
	_, err = plan.Open(directory).Show(id, 0)
	var planError *plan.Error
	switch {
	case errors.As(err, &planError) && (planError.Class == plan.ClassNotFound || planError.Class == plan.ClassInvalidArguments):
		return publicationInvalidArguments("--plan " + id + " is not a plan of project " + string(project.ID))
	case err != nil:
		return &publication.Error{Class: publication.ClassIOError, Detail: "could not read plan " + id}
	}
	return nil
}

func publicationPathSubject(p publication.Path) string {
	module := p.Module
	if module == publication.RootModule {
		module = ""
	}
	return publicationSubject(publication.View{Publication: publication.Publication{Repo: p.Repo, Module: module, Category: p.Category, Agent: p.Agent}})
}

func publicationSubject(v publication.View) string {
	subject := v.Repo
	if subject == "" {
		subject = publication.ProjectSegment
	}
	if v.Publication.Module != "" {
		subject += "/" + v.Publication.Module
	}
	subject += "/" + v.Category
	if v.Agent != "" {
		subject += "/" + v.Agent
	}
	return subject
}

func publicationText(v publication.View) string {
	var out strings.Builder
	fmt.Fprintf(&out, "%s %s %s\n", publicationSubject(v), v.Run, v.Title)
	fmt.Fprintf(&out, "published: %s", v.PublishedAt)
	if v.Actor != "" {
		fmt.Fprintf(&out, " by %s", v.Actor)
	}
	out.WriteString("\n")
	writeField(&out, "", "plan", v.Plan)
	writeField(&out, "", "source", v.Source)
	writePublicationLinks(&out, v)
	fmt.Fprintf(&out, "entry: %s (%d files)\npath: %s\n", v.Entry, len(v.Files), v.Path)
	return out.String()
}

func withdrawalText(w publication.Withdrawal) string {
	subject := publicationSubject(publication.View{Publication: publication.Publication{Repo: w.Repo, Module: w.Module, Category: w.Category, Agent: w.Agent}})
	text := fmt.Sprintf("%s withdrawn through %s at %s", subject, w.Through, w.WithdrawnAt)
	if w.Actor != "" {
		text += " by " + w.Actor
	}
	return text + "\n"
}

func publicationListText(result publication.ListResult) string {
	var out strings.Builder
	if len(result.Items) == 0 {
		out.WriteString("no publications\n")
	}
	for _, v := range result.Items {
		fmt.Fprintf(&out, "%s %s %s\n", publicationSubject(v), v.Run, v.Title)
		writePublicationLinks(&out, v)
	}
	for _, invalid := range result.Invalid {
		fmt.Fprintf(&out, "warning: invalid run %s: %s\n", invalid.Run, invalid.Error)
	}
	return out.String()
}

func publicationInvalidArguments(detail string) error {
	return &publication.Error{Class: publication.ClassInvalidArguments, Detail: detail}
}

func init() {
	RootCmd.AddCommand(newPublicationCommand(workspace.SystemDependencies()))
}
