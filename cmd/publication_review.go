package cmd

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/delivery"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/publication"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func withQuestionReview(project workspace.ProjectRecord, key string, options []string, fn func() error) error {
	directory, err := project.Data().Publications()
	if err != nil {
		return err
	}
	err = publication.Open(directory).WithReview(string(project.ID), key, func(review publication.View) error {
		if err := review.CheckOptionSlides(options); err != nil {
			return err
		}
		return fn()
	})
	if e, ok := errors.AsType[*publication.Error](err); ok {
		switch e.Class {
		case publication.ClassNotFound:
			return &humaninput.Error{Code: humaninput.CodeNotFound, Detail: e.Detail}
		case publication.ClassInvalidArguments:
			return &humaninput.Error{Code: humaninput.CodeInvalidArguments, Detail: e.Detail}
		}
	}
	return err
}

func openProjectPublications(project workspace.ProjectRecord, root string, now func() time.Time) (publication.Store, error) {
	directory, err := project.Data().Publications()
	if err != nil {
		return publication.Store{}, err
	}
	return publication.Open(directory).
		WithPlanDone(publicationPlanDone(project)).
		WithApprovedDeliveries(func() (map[string][]string, error) { return approvedDeliveriesByKey(project) }).
		WithReviewRemoval(func(review publication.View, remove func() error) error {
			work, err := project.Work(root)
			if err != nil {
				return err
			}
			return humaninput.WithStoreLock(work, func() error {
				q, err := humaninput.PublicationQuestion(work, publication.ReviewKey(review.Run))
				if err != nil || q.State == humaninput.StateWaiting || q.State == humaninput.StateAnswered {
					return err
				}
				if q.Answer != nil && q.Answer.OptionID != nil && *q.Answer.OptionID == delivery.ApprovalOptionID && q.Answer.WithinApprovalWindow(now()) {
					if needed, err := review.HasDeliveryChanges(); err != nil || needed {
						return err
					}
				}
				return remove()
			})
		}), nil
}

func pruneClosedQuestionReview(q humaninput.Question, now func() time.Time) error {
	if _, ok := reviewPublicationKey(q.PublicationKey); !ok {
		return nil
	}
	project, err := workspace.ResolveDefinedProject(workspace.SystemDependenciesAt(q.Workspace), workspace.ProjectID(q.Scope.ProjectID))
	if err != nil {
		return err
	}
	if now == nil {
		now = time.Now
	}
	s, err := openProjectPublications(project, q.Workspace, now)
	if err != nil {
		return err
	}
	return s.PruneReview(q.Scope.ProjectID, q.PublicationKey)
}

type publicationQuestion struct {
	root  string
	draft humaninput.QuestionDraft
}

// preparePublicationQuestion checks, before anything is stored, the question
// that the question flags named in given ask.
func preparePublicationQuestion(d humaninput.Dependencies, r publication.Request, flags questionDraftFlags, given []string) (publicationQuestion, error) {
	if !flags.complete() {
		names := make([]string, len(given))
		for i, name := range given {
			names[i] = "--" + name
		}
		listed, verb := names[0], "belongs"
		if len(names) > 1 {
			listed, verb = strings.Join(names[:len(names)-1], ", ")+" and "+names[len(names)-1], "belong"
		}
		return publicationQuestion{}, inputInvalid(listed + " " + verb + " to a question, which requires --activity-id, --activity-title, --text and --reason; to publish without a question, leave out " + listed)
	}
	if len(flags.ids) == 0 && len(flags.labels) == 0 && len(flags.consequences) == 0 {
		flags.ids = []string{delivery.ApprovalOptionID, humaninput.RejectOptionID}
		flags.labels = []string{"Godta (anbefalt)", "Avvis"}
		flags.consequences = []string{"Pakken godkjennes.", "Pakken avvises."}
	}
	draft, err := flags.prepare(false)
	if err != nil {
		return publicationQuestion{}, err
	}
	root, origin, err := inputWorkspace(d, "")
	if err != nil {
		return publicationQuestion{}, err
	}
	draft.ProjectID, draft.OriginCWD = r.Project, origin
	if r.Repo != "" {
		draft.RepoID = &r.Repo
	}
	if r.Plan != "" {
		draft.Plans = []string{r.Plan}
	}
	// The actual run key is assigned by Publish. Validate the shape and
	// scope with a key in the same namespace before writing either result.
	draft.PublicationKey = publication.ReviewKey("pending")
	if err := humaninput.CheckDraft(d, root, draft); err != nil {
		return publicationQuestion{}, err
	}
	return publicationQuestion{root: root, draft: draft}, nil
}

func (q publicationQuestion) ask(d humaninput.Dependencies, run string) (string, error) {
	q.draft.PublicationKey = publication.ReviewKey(run)
	result, err := humaninput.AskDraft(d, q.root, q.draft)
	if err != nil {
		return "", fmt.Errorf("%w\nrun %s was stored; complete its question with:\n%s", err, run, q.recoveryCommand())
	}
	return result.QuestionID, nil
}

// firstSlideOption is the choice that opens the first slide when the review
// does not link choices to slides itself: Godta of a Godta/Avvis question.
func (q publicationQuestion) firstSlideOption() string {
	ids := make([]string, len(q.draft.Options))
	for i, option := range q.draft.Options {
		ids[i] = option.ID
	}
	slices.Sort(ids)
	if slices.Equal(ids, []string{humaninput.RejectOptionID, delivery.ApprovalOptionID}) {
		return delivery.ApprovalOptionID
	}
	return ""
}

func (q publicationQuestion) recoveryCommand() string {
	var command strings.Builder
	command.WriteString("ply workflow input ask")
	add := func(flag, value string) {
		fmt.Fprintf(&command, " --%s='%s'", flag, strings.ReplaceAll(value, "'", "'\"'\"'"))
	}
	add("workspace", q.root)
	add("project", q.draft.ProjectID)
	if q.draft.RepoID != nil {
		add("repo", *q.draft.RepoID)
	}
	add("publication", q.draft.PublicationKey)
	add("activity-id", q.draft.ActivityID)
	add("activity-title", q.draft.ActivityTitle)
	add("text", q.draft.Text)
	add("reason", q.draft.Reason)
	for _, option := range q.draft.Options {
		add("option", option.ID)
		add("label", option.Label)
		add("consequence", option.Consequence)
	}
	for _, item := range q.draft.BacklogItems {
		add("backlog-item", item)
	}
	for _, plan := range q.draft.Plans {
		add("plan", plan)
	}
	return command.String()
}

func publicationEpicChanges(d taskwork.Dependencies, project, id string) ([]publication.ReviewChange, error) {
	epic, err := taskwork.ShowEpic(d, taskwork.EpicID(id))
	if err != nil {
		return nil, err
	}
	if epic.Epic.ID == "" {
		return nil, publicationInvalidArguments("--epic must name a registered Epic")
	}
	if string(epic.Epic.ProjectID) != project {
		return nil, publicationInvalidArguments("--epic must belong to project " + project)
	}
	_, repos, err := d.Projects.Snapshot(epic.Workspace)
	if err != nil {
		return nil, err
	}
	changes := make([]publication.ReviewChange, 0, len(epic.Epic.RepoBindings))
	// ShowEpic returns the observed worktree and freshness in binding order.
	for i, binding := range epic.Epic.RepoBindings {
		worktree := epic.Observed[i]
		fresh := epic.Freshness[i]
		if worktree.OID == nil || fresh.Ref != "fresh" || fresh.GitCommonDir != "fresh" || fresh.Locator != "fresh" || fresh.InventoryMatch != "fresh" {
			return nil, publicationInvalidArguments(fmt.Sprintf("cannot observe the worktree at %s for Epic %s in repo %s", binding.Worktree.Ref, id, binding.RepoID))
		}
		repo := slices.IndexFunc(repos, func(repo workspace.RepoRecord) bool { return repo.ID == binding.RepoID })
		if repo < 0 || repos[repo].GitCommonDir != binding.GitCommonDir {
			return nil, publicationInvalidArguments(fmt.Sprintf("repo %s no longer matches its binding in Epic %s", binding.RepoID, id))
		}
		head := *worktree.OID
		base, files, err := delivery.ReviewDiff(repos[repo].Locator, repos[repo].Remote, head)
		if err != nil {
			return nil, fmt.Errorf("Epic %s repo %s: %w", id, binding.RepoID, err)
		}
		changes = append(changes, publication.ReviewChange{Repo: string(binding.RepoID), Branch: binding.Worktree.Ref, Base: base, Head: head, Files: files})
	}
	return changes, nil
}
