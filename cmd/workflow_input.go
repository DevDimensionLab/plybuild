package cmd

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/publication"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

func inputInvalid(detail string) error {
	return fmt.Errorf("%s: %s", humaninput.CodeInvalidArguments, detail)
}

func reviewPublicationKey(key string) (string, bool) {
	run, ok := strings.CutPrefix(key, publication.ReviewKey(""))
	if !ok || run == "" || strings.Contains(run, "/") {
		return "", false
	}
	return publication.ReviewKey(run), true
}

type inputFlags struct {
	workspace, format string
}

// configureInput sets the defaults for explicit-workspace consumer commands.
func configureInput(c *cobra.Command, f *inputFlags, workspace bool) {
	c.SilenceUsage = true
	c.PersistentPreRunE = func(_ *cobra.Command, _ []string) error { return nil }
	c.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return inputInvalid(err.Error()) })
	c.Flags().StringVar(&f.format, "format", "json", "output format (json or text; both print the complete JSON contract)")
	if workspace {
		c.Flags().StringVar(&f.workspace, "workspace", "", "physical absolute Ply workspace root (required; never inferred from cwd)")
	}
}

func (f inputFlags) check(workspace bool) error {
	if f.format != "json" && f.format != "text" {
		return inputInvalid("--format must be json or text")
	}
	if workspace && f.workspace == "" {
		return inputInvalid("--workspace is required")
	}
	return nil
}

func exactArgs(n int, what string) cobra.PositionalArgs {
	return func(_ *cobra.Command, args []string) error {
		if len(args) != n {
			return inputInvalid(what)
		}
		return nil
	}
}

// writeInput prints the public result, or the semantic refusal with the
// current question when known. Argument errors print nothing on stdout.
func writeInput(c *cobra.Command, workspace string, value any, err error) error {
	var refusal *humaninput.Error
	if err != nil && errors.As(err, &refusal) && refusal.Code != humaninput.CodeInvalidArguments {
		out := humaninput.ErrorResult{Kind: humaninput.ErrorKind, SchemaVersion: humaninput.SchemaVersion, Mode: humaninput.Mode, Code: refusal.Code, Detail: refusal.Detail, Question: refusal.Question, ObservedAtUTC: time.Now().UTC().Format(time.RFC3339Nano)}
		if workspace != "" {
			out.Workspace = &workspace
		}
		if refusal.Question != nil {
			out.QuestionID = &refusal.Question.QuestionID
		}
		value = out
	} else if err != nil {
		return err
	}
	body, e := humaninput.Encode(value)
	if e != nil {
		return e
	}
	if _, e = c.OutOrStdout().Write(append(body, '\n')); e != nil {
		return e
	}
	return err
}

type questionDraftFlags struct {
	draft                     humaninput.QuestionDraft
	ids, labels, consequences []string
}

var questionFlagNames = []string{"activity-id", "activity-title", "text", "reason", "option", "label", "consequence", "backlog-item"}

func (f *questionDraftFlags) bind(c *cobra.Command) {
	c.Flags().StringVar(&f.draft.ActivityID, "activity-id", "", "stable lowercase activity ID")
	c.Flags().StringVar(&f.draft.ActivityTitle, "activity-title", "", "activity title")
	c.Flags().StringVar(&f.draft.Text, "text", "", "question text")
	c.Flags().StringVar(&f.draft.Reason, "reason", "", "why the answer is needed")
	c.Flags().StringArrayVar(&f.ids, "option", nil, "choice ID (repeatable)")
	c.Flags().StringArrayVar(&f.labels, "label", nil, "choice label in option order (repeatable)")
	c.Flags().StringArrayVar(&f.consequences, "consequence", nil, "choice consequence in option order (repeatable)")
	c.Flags().StringArrayVar(&f.draft.BacklogItems, "backlog-item", nil, "backlog item ID (repeatable)")
}

// complete says whether the flags a question requires are given.
func (f questionDraftFlags) complete() bool {
	return f.draft.ActivityID != "" && f.draft.ActivityTitle != "" && f.draft.Text != "" && f.draft.Reason != ""
}

func (f questionDraftFlags) prepare(requirePublication bool) (humaninput.QuestionDraft, error) {
	draft := f.draft
	if (requirePublication && draft.PublicationKey == "") || !f.complete() {
		if requirePublication {
			return draft, inputInvalid("--publication, --activity-id, --activity-title, --text and --reason are required")
		}
		return draft, inputInvalid("--activity-id, --activity-title, --text and --reason are required")
	}
	if len(f.ids) != len(f.labels) || len(f.ids) != len(f.consequences) {
		return draft, inputInvalid("each --option needs a corresponding --label and --consequence")
	}
	draft.Kind, draft.SchemaVersion = humaninput.DraftKind, humaninput.SchemaVersion
	draft.AnswerKind = humaninput.AnswerText
	draft.Options = make([]humaninput.Option, len(f.ids))
	for i, id := range f.ids {
		draft.AnswerKind = humaninput.AnswerChoice
		draft.Options[i] = humaninput.Option{ID: id, Label: f.labels[i], Consequence: f.consequences[i]}
	}
	provider, session, err := agentSession()
	if err != nil {
		return draft, inputInvalid("set exactly one of CLAUDE_CODE_SESSION_ID and CODEX_THREAD_ID to identify the asking session")
	}
	draft.Provider, draft.SessionID = provider, &session
	return draft, nil
}

func newWorkflowInputAskCommand(d humaninput.Dependencies, display questionDisplay) *cobra.Command {
	d.WithPublication = withQuestionReview
	var f inputFlags
	var question questionDraftFlags
	var file, task, project, repo string
	ask := &cobra.Command{
		Use:   "ask",
		Short: "Publish, or find again, one question for a review package",
		Long: "Publish a question with --publication review/<run>, --activity-id, --activity-title, --text and --reason. Use the run ID of an existing review package as publish gave it. " +
			"For a choice question, repeat --option, --label and --consequence 2–5 times each. The first ID, label and consequence form the first option, and so on. Ply adds the option annet (Annet) last; its answer carries the human's text. The ID annet and the label Annet are reserved. Omit all three for an exact text answer. " +
			"The physical working directory determines the workspace, Project, repository and origin. The provider and session come from CLAUDE_CODE_SESSION_ID or CODEX_THREAD_ID. " +
			"With --project or --repo, select the scope as with publication publish. Without --project the Project is selected by its wrapper, and without --repo the scope is the whole Project. The physical origin must belong to the selected Project. " +
			"Use --task for an existing Task and repeat --backlog-item for up to 32 existing backlog items in the Project that wait on the answer. Repeat --plan PLAN-n or --plan PLAN-n/step for up to 32 distinct plan or step references in the Project that wait on this question (plans in a JSON draft). " +
			"When the review package's review.json has option_slides, every choice ID it names must be a choice of the question, Annet included, and with slide_lines every slide number must name one of its slides; otherwise nothing is stored. A text question cannot ask about a package with option_slides. Ply adds no option_slides to a published package; write {\"godta\":[1]} in review.json before publishing to open the first slide on Godta. " +
			"Repeating the same key and content returns the original question. Changed content needs a new key. " +
			"Use --format text for one question_id line, or --format json for the full result. " +
			"An explicit --file requires --workspace and takes a schema 1 JSON draft with publication_key set to review/<run> instead of the question flags. Both output formats print the full JSON result with --file.",
		Example: "  ply workflow input ask --publication 'review/<run>' --activity-id export --activity-title 'Document export' --text 'Which section should we write?' --reason 'The format needs documentation.' --option short --label 'Short note' --consequence 'One paragraph.' --option full --label 'Full reference' --consequence 'One section.' --format text",
		Args:    exactArgs(0, "ask takes no positional arguments"),
		RunE: func(c *cobra.Command, _ []string) error {
			if e := f.check(false); e != nil {
				return e
			}
			if c.Flags().Changed("file") {
				if e := f.check(true); e != nil {
					return e
				}
				for _, name := range append([]string{"publication", "task", "plan", "project", "repo"}, questionFlagNames...) {
					if c.Flags().Changed(name) {
						return inputInvalid("--file cannot be combined with --" + name)
					}
				}
				if file == "" {
					return inputInvalid("--file must name a question draft")
				}
				fromFile, e := humaninput.ReadDraft(file)
				if e != nil {
					return writeInput(c, f.workspace, nil, e)
				}
				key, ok := reviewPublicationKey(fromFile.PublicationKey)
				if !ok {
					return writeInput(c, f.workspace, nil, &humaninput.Error{
						Code: humaninput.CodeInvalidDraft, Detail: "publication_key must be review/<run> for a review package",
					})
				}
				fromFile.PublicationKey = key
				q, e := humaninput.AskDraft(displayed(d, c, f.workspace, display), f.workspace, fromFile)
				return writeInput(c, f.workspace, q, e)
			}
			draft, e := question.prepare(true)
			if e != nil {
				return e
			}
			key, ok := reviewPublicationKey(draft.PublicationKey)
			if !ok {
				return inputInvalid("--publication must be review/<run> for a review package")
			}
			draft.PublicationKey = key
			if c.Flags().Changed("task") {
				draft.TaskID = &task
			}
			if c.Flags().Changed("workspace") && f.workspace == "" {
				return inputInvalid("--workspace must name a Ply workspace root")
			}
			root, cwd, e := inputWorkspace(d, f.workspace)
			if e != nil {
				return e
			}
			draft.OriginCWD = cwd
			var q humaninput.Question
			asking := displayed(d, c, root, display)
			if c.Flags().Changed("project") || c.Flags().Changed("repo") {
				if project == "" {
					resolved, e := workspace.ResolveDefinedProject(d.Workspace.Dependencies, "")
					if e != nil {
						return e
					}
					project = string(resolved.ID)
				}
				draft.ProjectID = project
				if repo != "" {
					draft.RepoID = &repo
				}
				q, e = humaninput.AskDraft(asking, root, draft)
			} else {
				q, e = humaninput.AskFromOrigin(asking, root, draft)
			}
			if e == nil && f.format == "text" {
				_, e = fmt.Fprintln(c.OutOrStdout(), "question_id", q.QuestionID)
				return e
			}
			return writeInput(c, root, q, e)
		},
	}
	configureInput(ask, &f, true)
	ask.Flags().Lookup("workspace").Usage = "physical absolute Ply workspace root (inferred from cwd unless using --file)"
	ask.Flags().Lookup("format").Usage = "result format (json or text; text prints question_id for flag-based questions)"
	ask.Flags().StringVar(&file, "file", "", "absolute physical regular file with the question draft (maximum 256 KiB)")
	ask.Flags().StringVar(&question.draft.PublicationKey, "publication", "", "review/<run> with the run ID publish gave")
	ask.Flags().StringVar(&project, "project", "", "Project ID for an explicitly scoped question")
	ask.Flags().StringVar(&repo, "repo", "", "repository ID of the selected Project (default: the whole Project with --project)")
	question.bind(ask)
	ask.Flags().StringVar(&task, "task", "", "existing Task ID")
	ask.Flags().StringArrayVar(&question.draft.Plans, "plan", nil, "plan or plan/step ID (repeatable)")
	return ask
}

// displayed is d with display of the workspace at root as its
// WaitingChanged, so only a question that started or stopped waiting syncs
// the display of its asker.
func displayed(d humaninput.Dependencies, c *cobra.Command, root string, display questionDisplay) humaninput.Dependencies {
	d.WaitingChanged = func(q humaninput.Question) { display(c.ErrOrStderr(), root, q) }
	return d
}

func inputWorkspace(d humaninput.Dependencies, override string) (root, cwd string, err error) {
	cwd, err = workspace.ProjectPhysicalWorkingDirectory(d.Workspace.Files)
	if err != nil {
		return "", "", inputInvalid(err.Error())
	}
	if override != "" {
		return override, cwd, nil
	}
	root, err = d.Workspace.LocateContainingWorkspace(cwd)
	if err != nil {
		return "", "", inputInvalid(err.Error())
	}
	return root, cwd, nil
}

// answerMessenger sends a newly recorded answer to the agent that asked
// and returns the agent name it was sent to, or "" with why it was not.
type answerMessenger func(stderr io.Writer, root string, question humaninput.Question) (string, error)

func newWorkflowInputCommand(d humaninput.Dependencies, display questionDisplay, messageAsker answerMessenger) *cobra.Command {
	input := &cobra.Command{
		Use:   "input",
		Short: "Publish and answer necessary human input for an ordinary cooperative agent",
		Long:  "Mode cooperative_agent_v1, schema 1. An ordinary Claude or Codex agent publishes one necessary question (2-5 fixed choices plus Ply's Annet, or one exact short text) for a named activity in a registered project, with an optional existing Task. A configured app discovers questions with list/show, previews and applies one immutable answer, and reads status after a lost reply. The agent waits, acknowledges the exact answer and reports its use. Answer apply sends a Ply message to the asking agent's name in the question's Project, using the delivery rules of ply agent message send, and can request a wake job for linked backlog items. These commands create no Task. Reads create no files or locks. The contract bundle is schemas/workflow-human-input-v1.",
		Example: "  ply workflow input ask --publication 'review/<run>' --activity-id export --activity-title 'Document export' --text 'What should the section be called?' --reason 'The section needs a name.' --format text\n" +
			"  ply workflow input list --workspace /physical/workspace --project ply\n" +
			"  ply workflow input wait QUESTION_ID --workspace /physical/workspace --timeout-seconds 300",
		PersistentPreRunE: func(_ *cobra.Command, _ []string) error { return nil },
		SilenceUsage:      true,
		Args: func(_ *cobra.Command, _ []string) error {
			return inputInvalid("choose ask, list, show, answer, wait, acknowledge, continue or withdraw")
		},
		RunE: func(_ *cobra.Command, _ []string) error { return nil },
	}
	input.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return inputInvalid(err.Error()) })

	input.AddCommand(newWorkflowInputAskCommand(d, display))

	var listFlags inputFlags
	var projects []string
	var state, changedSince, cursor string
	var limit int
	list := &cobra.Command{
		Use:   "list",
		Short: "List a project's questions in every state, one page at a time",
		Long: "Read-only discovery in immutable question-ID order. Every state is included by default: waiting_for_answer, answered, agent_received, agent_reported_continued and withdrawn. Filter by --state and/or --changed-since (inclusive). --limit is 1-20 (default 20). Pass next_cursor as --cursor with the same filters until complete is true. complete means the page scan finished successfully, not a transactional snapshot; a new poll starts from the beginning. A failed scan for one Project returns no page for that Project.\n" +
			"Repeat --project to read a page per Project. The combined JSON has projects and project_outcomes in flag order, the unchanged questions in that same order with scope.project_id on each row, and next_cursors keyed by Project for pages with more results. To continue, call list with one --project at a time, the same filters, and that Project's value from next_cursors as --cursor.",
		Example: "  ply workflow input list --workspace /physical/workspace --project ply --format json\n  ply workflow input list --workspace /physical/workspace --project ply --state waiting_for_answer --limit 20 --cursor NEXT_CURSOR",
		Args:    exactArgs(0, "list takes no positional arguments"),
		RunE: func(c *cobra.Command, _ []string) error {
			if e := listFlags.check(true); e != nil {
				return e
			}
			if len(projects) == 0 {
				return inputInvalid("--project is required")
			}
			if problem := repeatedFlagProblem("project", projects); problem != "" {
				return inputInvalid(problem)
			}
			q := humaninput.ListQuery{ProjectID: projects[0], Limit: limit}
			if c.Flags().Changed("limit") && limit == 0 {
				return inputInvalid("--limit must be between 1 and 20")
			}
			if state != "" {
				q.State = &state
			}
			if c.Flags().Changed("changed-since") {
				q.ChangedSince = &changedSince
			}
			if cursor != "" {
				q.Cursor = &cursor
			}
			if len(projects) == 1 {
				out, err := humaninput.List(d, listFlags.workspace, q)
				return writeInputOrArgs(c, listFlags.workspace, out, err)
			}
			pages, outcomes, err := humaninput.ListProjects(d, listFlags.workspace, q, projects)
			if err != nil {
				return writeInputOrArgs(c, listFlags.workspace, nil, err)
			}
			out := workflowInputCombinedList{
				Kind: "ply.workflow.human-input-multi-project-list", SchemaVersion: humaninput.SchemaVersion,
				Mode: humaninput.Mode, Workspace: listFlags.workspace, Projects: projects, ProjectOutcomes: outcomes,
				State: q.State, ChangedSince: q.ChangedSince, Limit: limit, Cursor: q.Cursor,
				Questions: []humaninput.Question{}, NextCursors: map[string]string{}, ObservedAtUTC: time.Now().UTC().Format(time.RFC3339Nano),
			}
			for _, page := range pages {
				out.Questions = append(out.Questions, page.Questions...)
				if page.NextCursor != nil {
					out.NextCursors[page.ProjectID] = *page.NextCursor
				}
				out.ObservedAtUTC = page.ObservedAtUTC
			}
			out.Complete = len(pages) == len(projects) && len(out.NextCursors) == 0
			return writeInputOrArgs(c, listFlags.workspace, out, nil)
		},
	}
	configureInput(list, &listFlags, true)
	list.Flags().StringArrayVar(&projects, "project", nil, "registered Project ID (required, repeatable)")
	list.Flags().StringVar(&state, "state", "", "optional state filter")
	list.Flags().StringVar(&changedSince, "changed-since", "", "include questions changed at or after this RFC 3339 timestamp")
	list.Flags().IntVar(&limit, "limit", humaninput.DefaultListLimit, "rows per page, 1-20")
	list.Flags().StringVar(&cursor, "cursor", "", "next_cursor from the previous page")
	input.AddCommand(list)

	var showFlags inputFlags
	show := &cobra.Command{
		Use:     "show QUESTION_ID",
		Short:   "Show one question, its answer and its next actor without effects",
		Long:    "Read-only. Shows the immutable question and digest, the current state, the recorded answer and agent-reported receipt and continuation when present, and next_action for this question only.",
		Example: "  ply workflow input show QUESTION_ID --workspace /physical/workspace --format json",
		Args:    exactArgs(1, "show requires one question ID"),
		RunE: func(c *cobra.Command, args []string) error {
			if e := showFlags.check(true); e != nil {
				return e
			}
			q, e := humaninput.Show(d, showFlags.workspace, args[0])
			return writeInputOrArgs(c, showFlags.workspace, q, e)
		},
	}
	configureInput(show, &showFlags, true)
	input.AddCommand(show)

	answer := &cobra.Command{
		Use:   "answer",
		Short: "Preview, apply and read one immutable human answer",
		Long:  "preview returns the exact request (purpose human_input_answer_v1) without effects; apply records it as the question's one winner; status reads the outcome of the same (question ID, request ID) after a lost reply. CLI data alone does not attest a physical passkey.",
		Args: func(_ *cobra.Command, _ []string) error {
			return inputInvalid("choose answer preview, apply or status")
		},
		RunE:         func(_ *cobra.Command, _ []string) error { return nil },
		SilenceUsage: true,
	}
	answer.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return inputInvalid(err.Error()) })

	var previewFlags inputFlags
	var requestID, optionID, textFile string
	var queue bool
	preview := &cobra.Command{
		Use:     "preview QUESTION_ID",
		Short:   "Prepare the exact immutable answer request without effects",
		Long:    "Read-only. Give your stable --request-id. For a choice question, give --option-id and optionally --text-file with a comment. For a text question, give only --text-file. The file must be an absolute physical file with non-blank UTF-8 of at most 4000 codepoints and 16000 bytes. Its contents are preserved exactly. With --queue, a choice other than avvis and annet also puts the question's open backlog items without a place in the queue: the request lists them in queue_items, bound into request_sha256, and apply puts exactly those last in the owner's queue. For avvis, annet and a text answer, --queue is ignored and the request stores only the answer. The result carries the complete request and request_sha256 (RFC8785). Keep those exact bytes and apply them unchanged. The request has no expiry. After an authoritative not_recorded status the same request may be applied again.",
		Example: "  ply workflow input answer preview QUESTION_ID --workspace /physical/workspace --request-id app-0001 --option-id full --text-file /absolute/comment.txt --format json\n  ply workflow input answer preview QUESTION_ID --workspace /physical/workspace --request-id app-0002 --text-file /absolute/answer.txt\n  ply workflow input answer preview QUESTION_ID --workspace /physical/workspace --request-id app-0003 --option-id godta --queue --format json",
		Args:    exactArgs(1, "preview requires one question ID"),
		RunE: func(c *cobra.Command, args []string) error {
			if e := previewFlags.check(true); e != nil {
				return e
			}
			if optionID == "" && textFile == "" {
				return inputInvalid("give --option-id for a choice or --text-file for a text answer")
			}
			if requestID == "" {
				return inputInvalid("--request-id is required")
			}
			v := humaninput.AnswerValue{AnswerKind: humaninput.AnswerText}
			if optionID != "" {
				v.AnswerKind = humaninput.AnswerChoice
				v.OptionID = &optionID
			}
			if c.Flags().Changed("text-file") {
				text, e := humaninput.ReadTextFile(textFile)
				if e != nil {
					return writeInput(c, previewFlags.workspace, nil, e)
				}
				v.Text = &text
			}
			previewAnswer := humaninput.PreviewAnswer
			if queue {
				previewAnswer = humaninput.PreviewAnswerWithQueue
			}
			p, e := previewAnswer(d, previewFlags.workspace, args[0], requestID, v)
			return writeInputOrArgs(c, previewFlags.workspace, p, e)
		},
	}
	configureInput(preview, &previewFlags, true)
	preview.Flags().StringVar(&requestID, "request-id", "", "stable consumer request ID: 8-128 ASCII letters, digits, dots, underscores or hyphens")
	preview.Flags().StringVar(&optionID, "option-id", "", "one option ID of a choice question, optionally with --text-file")
	preview.Flags().StringVar(&textFile, "text-file", "", "absolute physical file with the exact text answer or optional choice comment")
	preview.Flags().BoolVar(&queue, "queue", false, "with a choice other than avvis and annet, also put the question's open backlog items without a place last in the queue")
	answer.AddCommand(preview)

	var applyFlags inputFlags
	var applyFile string
	apply := &cobra.Command{
		Use:     "apply",
		Short:   "Record one previewed answer request as the question's one winner",
		Long:    "Apply only the complete unchanged request from answer preview. The same request again is an idempotent read of the same winner (state recorded, exit 0). Any other request, or the same request ID with other bytes, is refused without overwriting (state other_winner with winner). Refusals before any change are not_recorded with a reason. After a lost or interrupted reply, read answer status for the same request; never create a new request to retry. A request with queue_items stores the answer with queued_items, the request's items that are open at that moment, and then puts each last in the owner's queue under the backlog lock; an item with a place keeps it and a done item is skipped. The message and wake jobs follow the queue write. When the queue write fails, apply prints state recorded with queue_pending true and the reason human_input_queue_incomplete and exits nonzero; the same request applied again finishes the queue write, and once it is finished leaves the queue as it is. A nonzero exit still prints the status JSON when the request identity is known. A newly recorded answer is sent from ply:input-answer with the question ID as a ref. The session that asked identifies the recipient by agent name in the question’s Project. Delivery follows ply agent message send, including delivery to a new session of that agent, reopening a closed session or leaving a message pending under the usual rules. A newly recorded answer with backlog_items requests wake jobs for the open items’ agents in the question’s Project, except the agent the message was delivered to or waits to be delivered to again. A message that is not delivered for another reason, or whose delivery is unknown, prints a warning on stderr with its Assignment ID and outcome; a message or request failure prints a warning and leaves the answer recorded.",
		Example: "  ply workflow input answer apply --workspace /physical/workspace --file /absolute/answer-request.json --format json",
		Args:    exactArgs(0, "apply takes no positional arguments"),
		RunE: func(c *cobra.Command, _ []string) error {
			if e := applyFlags.check(true); e != nil {
				return e
			}
			if applyFile == "" {
				return inputInvalid("--file is required")
			}
			r, e := humaninput.ReadAnswerRequest(applyFile)
			if e != nil {
				return writeInput(c, applyFlags.workspace, nil, e)
			}
			deps := displayed(d, c, applyFlags.workspace, display)
			deps.AnswerRecorded = func(question humaninput.Question) {
				messaged, err := messageAsker(c.ErrOrStderr(), applyFlags.workspace, question)
				warnWakeRequest(c.ErrOrStderr(), question.Scope.ProjectID, err)
				if len(question.BacklogItems) != 0 {
					err := requestAnswerWakes(d.Workspace.Dependencies, applyFlags.workspace, question, messaged)
					warnWakeRequest(c.ErrOrStderr(), question.Scope.ProjectID, err)
				}
			}
			s, e := humaninput.Apply(deps, applyFlags.workspace, r)
			return writeStatus(c, s, e)
		},
	}
	configureInput(apply, &applyFlags, true)
	apply.Flags().StringVar(&applyFile, "file", "", "absolute physical regular file with the unchanged answer request (maximum 256 KiB)")
	answer.AddCommand(apply)

	var statusFlags inputFlags
	var statusQuestion string
	status := &cobra.Command{
		Use:     "status REQUEST_ID",
		Short:   "Read the authoritative outcome of one answer request without effects",
		Long:    "Read-only outcome of (--question-id, REQUEST_ID): recorded (this request is the answer), other_winner (another request is, see winner), not_recorded (the question is readable and has no answer from this request), unavailable (the question or workspace cannot be found) or unknown (stored state is unreadable or inconsistent). unavailable and unknown are not not_recorded and allow no new write.",
		Example: "  ply workflow input answer status app-0001 --question-id QUESTION_ID --workspace /physical/workspace --format json",
		Args:    exactArgs(1, "status requires one request ID"),
		RunE: func(c *cobra.Command, args []string) error {
			if e := statusFlags.check(true); e != nil {
				return e
			}
			if statusQuestion == "" {
				return inputInvalid("--question-id is required")
			}
			s, e := humaninput.Status(d, statusFlags.workspace, statusQuestion, args[0])
			if e != nil {
				return e
			}
			return writeStatus(c, s, nil)
		},
	}
	configureInput(status, &statusFlags, true)
	status.Flags().StringVar(&statusQuestion, "question-id", "", "the question the request answers (required)")
	answer.AddCommand(status)
	input.AddCommand(answer)

	var waitFlags inputFlags
	var timeout string
	wait := &cobra.Command{
		Use:     "wait QUESTION_ID",
		Short:   "Wait read-only for the question's answer",
		Long:    "Poll the question without a lock until it is answered or withdrawn, or until the technical --timeout-seconds (1-600) ends. outcome still_waiting after a timeout means keep waiting; it is not a human deadline, no new question is published and the assignment does not stop. Exit 0 for every outcome.",
		Example: "  ply workflow input wait QUESTION_ID --workspace /physical/workspace --timeout-seconds 300 --format json",
		Args:    exactArgs(1, "wait requires one question ID"),
		RunE: func(c *cobra.Command, args []string) error {
			if e := waitFlags.check(true); e != nil {
				return e
			}
			seconds, e := strconv.Atoi(timeout)
			if e != nil || seconds < 1 || seconds > humaninput.MaxWaitSeconds || strconv.Itoa(seconds) != timeout {
				return inputInvalid("--timeout-seconds must be an integer from 1 to 600")
			}
			w, e := humaninput.Wait(d, waitFlags.workspace, args[0], time.Duration(seconds)*time.Second)
			return writeInputOrArgs(c, waitFlags.workspace, w, e)
		},
	}
	configureInput(wait, &waitFlags, true)
	wait.Flags().StringVar(&timeout, "timeout-seconds", "", "technical wait bound in seconds, 1-600 (required)")
	input.AddCommand(wait)

	report := func(use, short, long, example string, summary bool) *cobra.Command {
		var f inputFlags
		var rid, sha, text string
		c := &cobra.Command{
			Use: use + " QUESTION_ID", Short: short, Long: long, Example: example,
			Args: exactArgs(1, use+" requires one question ID"),
			RunE: func(c *cobra.Command, args []string) error {
				if e := f.check(c.Flags().Changed("workspace")); e != nil {
					return e
				}
				if (c.Flags().Changed("request-id") || c.Flags().Changed("request-sha256")) && (rid == "" || sha == "") {
					return inputInvalid("--request-id and --request-sha256 must be supplied together and non-empty")
				}
				if summary && !c.Flags().Changed("summary") {
					return inputInvalid("--summary is required")
				}
				root := f.workspace
				if root == "" {
					var e error
					root, _, e = inputWorkspace(d, "")
					if e != nil {
						return e
					}
				}
				var q humaninput.Question
				var e error
				if summary {
					q, e = humaninput.Continue(d, root, args[0], rid, sha, text)
				} else {
					q, e = humaninput.Acknowledge(d, root, args[0], rid, sha)
				}
				if e == nil {
					e = pruneClosedQuestionReview(q, d.Now)
				}
				return writeInputOrArgs(c, root, q, e)
			},
		}
		configureInput(c, &f, true)
		c.Flags().Lookup("workspace").Usage = "physical absolute Ply workspace root (inferred from cwd when omitted)"
		c.Flags().StringVar(&rid, "request-id", "", "explicit request_id of the recorded answer (requires --request-sha256)")
		c.Flags().StringVar(&sha, "request-sha256", "", "explicit request_sha256 of the recorded answer (requires --request-id)")
		if summary {
			c.Flags().StringVar(&text, "summary", "", "what the agent did with the answer, at most 1000 codepoints")
		}
		return c
	}
	input.AddCommand(report("acknowledge", "Report that the agent received exactly the recorded answer",
		"Report receipt of the recorded answer (state agent_received, provenance reported_by_agent). By default the workspace comes from the working directory and the answer identity comes from the recorded answer. Explicit request ID and digest flags must match that answer. Repeating the same acknowledgement is idempotent.",
		"  ply workflow input acknowledge QUESTION_ID", false))
	input.AddCommand(report("continue", "Report how the agent used the answer after doing the work",
		"After continuing work with the answer, report what the agent did (state agent_reported_continued, provenance reported_by_agent). By default the workspace comes from the working directory. When the request ID and digest are omitted, use the recorded answer and acknowledge it as part of this call. Explicit request ID and digest flags must match that answer and record only the continuation. The same summary again is idempotent; another summary is refused.",
		"  ply workflow input continue QUESTION_ID --summary 'Wrote the full version into README.md.'", true))

	var withdrawFlags inputFlags
	var reason string
	withdraw := &cobra.Command{
		Use:     "withdraw QUESTION_ID",
		Short:   "Withdraw an unanswered question without deleting it",
		Long:    "The agent ends a question it no longer needs (state withdrawn, terminal). The reason is shown as agent-reported text. An answered question cannot be withdrawn. The same reason again is idempotent.",
		Example: "  ply workflow input withdraw QUESTION_ID --workspace /physical/workspace --reason 'The goal already answers this.'",
		Args:    exactArgs(1, "withdraw requires one question ID"),
		RunE: func(c *cobra.Command, args []string) error {
			if e := withdrawFlags.check(true); e != nil {
				return e
			}
			if !c.Flags().Changed("reason") {
				return inputInvalid("--reason is required")
			}
			q, e := humaninput.Withdraw(displayed(d, c, withdrawFlags.workspace, display), withdrawFlags.workspace, args[0], reason)
			if e == nil {
				e = pruneClosedQuestionReview(q, d.Now)
			}
			return writeInputOrArgs(c, withdrawFlags.workspace, q, e)
		},
	}
	configureInput(withdraw, &withdrawFlags, true)
	withdraw.Flags().StringVar(&reason, "reason", "", "why the question is no longer needed, at most 1000 codepoints")
	input.AddCommand(withdraw)
	return input
}

type workflowInputCombinedList struct {
	Kind            string                     `json:"kind"`
	SchemaVersion   int                        `json:"schema_version"`
	Mode            string                     `json:"mode"`
	Workspace       string                     `json:"workspace"`
	Projects        []string                   `json:"projects"`
	ProjectOutcomes []workspace.ProjectOutcome `json:"project_outcomes"`
	State           *string                    `json:"state"`
	ChangedSince    *string                    `json:"changed_since"`
	Limit           int                        `json:"limit"`
	Cursor          *string                    `json:"cursor"`
	Questions       []humaninput.Question      `json:"questions"`
	NextCursors     map[string]string          `json:"next_cursors"`
	Complete        bool                       `json:"complete"`
	ObservedAtUTC   string                     `json:"observed_at_utc"`
}

func isArgumentError(e error) bool {
	var x *humaninput.Error
	return errors.As(e, &x) && x.Code == humaninput.CodeInvalidArguments
}

func writeInputOrArgs(c *cobra.Command, workspace string, value any, e error) error {
	if isArgumentError(e) {
		return e
	}
	return writeInput(c, workspace, value, e)
}

func writeStatus(c *cobra.Command, s humaninput.AnswerStatus, e error) error {
	body, err := humaninput.Encode(s)
	if err != nil {
		return err
	}
	if _, err = c.OutOrStdout().Write(append(body, '\n')); err != nil {
		return err
	}
	return e
}

// answerSender is who the message with a recorded answer is from: Ply itself.
const answerSender = "ply:input-answer"

func (d agentMessageDependencies) messageAsker(stderr io.Writer, root string, question humaninput.Question) (string, error) {
	if question.Source.SessionID == nil || *question.Source.SessionID == "" {
		return "", errors.New("the question has no session to message")
	}
	actor := question.Source.Provider + ":" + *question.Source.SessionID
	at, err := workspace.AtRoot(d.register.workspace, root)
	if err != nil {
		return "", err
	}
	d.register.workspace = at
	records, err := d.records()
	if err != nil {
		return "", err
	}
	i := slices.IndexFunc(records, func(r agentregister.Record) bool {
		return r.Actor == actor && r.Project == question.Scope.ProjectID
	})
	if i < 0 {
		return "", fmt.Errorf("the session %s that asked %s is not registered in project %s", actor, question.QuestionID, question.Scope.ProjectID)
	}
	asker := records[i]
	var repos []string
	if asker.Repo != "" {
		repos = []string{asker.Repo}
	} else if question.Scope.RepoID != nil {
		repos = []string{*question.Scope.RepoID}
	}
	title, text := answerMessage(question, root)
	sent, err := d.sendMessage(stderr, []agentregister.Record{asker}, asker.Name, answerSender, title, strings.NewReader(text), repos, []string{question.QuestionID}, nil)
	if err != nil {
		return "", err
	}
	// Delivered, or waiting for Ply to deliver it again: the asker needs no wake.
	if r := sent.Delivery; r != nil && (r.Outcome == agentmessage.OutcomeDelivered || r.Outcome == agentmessage.OutcomeNotDelivered && r.Retry) {
		return asker.Name, nil
	}
	outcome := "no delivery"
	if r := sent.Delivery; r != nil {
		outcome = strings.TrimSpace(r.Outcome + " " + r.Reason)
	}
	return "", fmt.Errorf("message %s to %s: %s", sent.Assignment.ID, asker.Name, outcome)
}

// answerMessage is the title and text of the message with the recorded
// answer of question in the workspace root.
func answerMessage(question humaninput.Question, root string) (title, text string) {
	var b strings.Builder
	fmt.Fprintf(&b, "Eieren har svart på avklaringen %s «%s».\n", question.QuestionID, question.Text)
	if answer := question.Answer; answer != nil {
		if answer.OptionID != nil {
			label := ""
			if i := slices.IndexFunc(question.Options, func(o humaninput.Option) bool { return o.ID == *answer.OptionID }); i >= 0 {
				label = " (" + question.Options[i].Label + ")"
			}
			fmt.Fprintf(&b, "Valg: %s%s\n", *answer.OptionID, label)
			if answer.Text != nil {
				fmt.Fprintf(&b, "Kommentar: %s\n", *answer.Text)
			}
			if len(answer.QueuedItems) != 0 {
				fmt.Fprintf(&b, "Lagt i køen: %s\n", strings.Join(answer.QueuedItems, ", "))
			}
		} else if answer.Text != nil {
			fmt.Fprintf(&b, "Svar: %s\n", *answer.Text)
		}
	}
	fmt.Fprintf(&b, "Les svaret med ply workflow input show %s --workspace %s --format json og fortsett etter skillen ply-human-input.\n", question.QuestionID, root)
	return "Avklaringen " + question.QuestionID + " er besvart", b.String()
}

// requestAnswerWakes requests a wake job for the agent of each open backlog
// item of question, except messaged, which already got the answer.
func requestAnswerWakes(d workspace.Dependencies, root string, question humaninput.Question, messaged string) error {
	d, err := workspace.AtRoot(d, root)
	if err != nil {
		return err
	}
	project, err := resolveAssignmentProject(d, question.Scope.ProjectID)
	if err != nil {
		return err
	}
	dir, err := project.Data().Backlog()
	if err != nil {
		return err
	}
	items := backlog.Open(dir)
	jobs, err := loop.Open(string(project.ID), project.Data())
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	var failures error
	for _, id := range question.BacklogItems {
		item, err := items.Read(id)
		if err != nil {
			var failure *backlog.Error
			if !errors.As(err, &failure) || failure.Class != backlog.ClassItemNotFound {
				failures = errors.Join(failures, err)
			}
			continue
		}
		if backlogItemCanRequestWake(item) && !seen[item.Agent] && item.Agent != messaged {
			seen[item.Agent] = true
			failures = errors.Join(failures, jobs.RequestWake(item.Agent))
		}
	}
	return failures
}
