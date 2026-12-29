package cmd

import (
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/delivery"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/machine"
	"github.com/devdimensionlab/plybuild/internal/publication"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

func newDeliveryCommand(d taskwork.Dependencies, q machineQueue) *cobra.Command {
	c := &cobra.Command{
		Use:   "delivery",
		Short: "Deliver an approved Epic to its target branch, revert it, list deliveries and show the delivery queue",
		Long: "A delivery carries one Epic repository binding to the branch checked out in the repository's own checkout, as one operation, and keeps one PlyDelivery@1 record per delivery in <project wrapper>/data/deliveries/.\n" +
			"The repository's " + delivery.RecipeFile + " (" + delivery.RecipeKind + ") gives install, installed_commit and check as argv lists run from the repository root, with PLY_DELIVERY_ID, PLY_DELIVERY_BASIS and PLY_DELIVERY_COMMIT in the environment. installed_commit prints the commit that actually runs. check runs in the Epic worktree before the Epic is integrated, at most check_timeout (a duration such as 20m) when that is given; the delivery goes on only when it exits 0. accept holds a place among the machine's heavy jobs while check runs, so check must not ask for a place itself (ply machine run): two deliveries to different repositories can hold both regular places, their checks then wait for each other, and without check_timeout that wait has no end. ply delivery revert takes no place among the heavy jobs: it waits until a running accept to the same repository has ended. Without the file a delivery only integrates and pushes.",
	}
	c.AddCommand(newDeliveryAcceptCommand(d, q), newDeliveryRevertCommand(d), newDeliveryListCommand(d), newDeliveryQueueCommand(d, q))
	return c
}

func newDeliveryAcceptCommand(d taskwork.Dependencies, q machineQueue) *cobra.Command {
	var repo, approval, message, actor, format string
	var mandate, keepWorktree bool
	var c *cobra.Command
	c = &cobra.Command{
		Use:   "accept <epic-id> --repo <repo-id> (--approval <question-id> | --mandate)",
		Short: "Squash-integrate, install and push an approved Epic",
		Long: "After validating its arguments, accept waits for its turn: it takes a place among the heavy jobs of this machine (ply machine queue) as a job of kind " + deliveryJobKind + " for the repository's own checkout, so one delivery to a repository runs at a time and the others wait in the order they came; ply delivery queue shows them. accept holds the place until it ends, so it is not run under ply machine run.\n" +
			"The target is the default branch of the repository's registered remote, which the repository's own checkout must have checked out. With --approval the question must have the answer godta from the last 48 hours and its review package the Epic's commit: the current one, or the commit under the clean merges of the target on top of it (a merge whose second parent is on the target branch and whose tree is the automatic merge of its parents). Any other commit after the approval needs a new card. --mandate records basis mandate, which Ply does not check; it covers the Epic commit accept starts with, and a commit added to the Epic while accept waits for its turn stops it (delivery_state).\n" +
			"The repository's checkout must be at the tip of the remote's target branch (delivery_target_moved otherwise). When the target has commits the Epic lacks, accept merges the target into the Epic branch in the Epic worktree (a merge commit, never a rebase) before the check. A merge with a conflict stops accept with delivery_conflict and nothing changed: merge the target into the Epic, resolve the conflict and propose the Epic again.\n" +
			"Then the recipe's check runs once in the Epic worktree with its output in <project wrapper>/data/deliveries/checks/<delivery-id>.log. A check that fails (delivery_check_failed) or runs past check_timeout (delivery_check_timeout) stops accept with the path of that output; the target is untouched and the Epic worktree stays, with the merge on its branch, and accept again on the same card continues from there. A check that exits 0 but leaves the Epic worktree with changes Git sees, or with another commit checked out, counts as failed: it did not check the commit that would be delivered. After a failed check the target branch's own check runs too, in a temporary worktree of the target commit that is removed afterwards, and the error says whether the target alone is green, is red (output in <delivery-id>.main.log) or has no check; a check that needs local setup a new worktree lacks is red there, and so is one that exits 0 but changes what Git sees in that worktree. SIGINT, SIGQUIT, SIGTERM or SIGHUP to accept while the check runs is passed on to the check, which is then stopped with its whole process group as at check_timeout (SIGTERM, and SIGKILL to what is left after " + machine.TimeoutKillAfter.String() + "); only then does accept end, with delivery_check_interrupted, and free its place. SIGKILL on accept frees the place while the check keeps running. Nothing is run again by itself. Each accept that reaches the check adds one line to data/deliveries/checks/<UTC day>.jsonl. The record's approved_oid is the commit the approval or mandate covered, and checked_oid the commit that was checked and delivered.\n" +
			"Then the Epic is squashed onto the target with --message (default: the Epic title), the recipe installs it in the repository's checkout, installed_commit must report the integrated commit, and the target branch is pushed to the registered remote; only then is the delivery recorded as installed. A failed install is recorded as install_failed and nothing is pushed; an install counts only when it exits 0 and installed_commit then reports the commit. accept again continues an interrupted or failed delivery; it checks the current answer on the supplied card. If the original card is missing after install_failed, the recorded approval for that commit applies. A new godta card after a stopped install is passed to the recipe as PLY_DELIVERY_REAPPROVED=1. After a delivery the Epic worktree and branch are retired as with epic retire, unless --keep-worktree is given.\n" +
			"Each Epic can be delivered once per repository. After a completed delivery, accept returns the stored record if the Epic branch is unchanged, retired, or has the same content as the delivered squash or the target branch. To deliver new changes, create a new Epic from the target branch and bring the new commits into it. To retry a failed install, the Epic branch must point to the checked commit; the card may be the first one or a new godta card for the checked commit.\n" +
			"After the push, accept adds a note by ply:delivery naming the Epic and delivered commit to each linked open backlog item. An item stays open while another active Epic naming it has no completed delivery. An item also stays open when a note from outside the work came after an Epic of the Project, active or archived, first named it and after the item's agent last assessed it (ply backlog assess): a note in the second the Epic named it or later, and after the second of that assessment, whose author is not the item's agent, not an agent in the Project that the item's agent started (started_by_agent in ply agent list on this machine) and not ply:<name> or loop:<job>; a note without an author is from outside. The note on the item then says which note and author held it open, and so do held_open in the delivery record and a line held open <item>: note <n> by <author> came after the work started in the output. The delivery record lists the linked items.",
		Example: "  ply delivery accept b2-delivery --repo ply --approval hiq_0123\n  ply delivery accept b2-delivery --repo ply --mandate --message 'Fix the backlog list order'",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateWorkFormat(format); err != nil {
				return err
			}
			if approval != "" && !humaninput.ValidQuestionID(approval) {
				return workspace.WorkError(workspace.ErrorApprovalMissing, fmt.Sprintf("cannot read approval %q: %s: expected one exact hiq_ question ID", approval, humaninput.CodeInvalidArguments), nil)
			}
			target, err := taskwork.LocateEpicDelivery(d, taskwork.EpicID(args[0]), workspace.RepoID(repo))
			if err != nil {
				return err
			}
			dir, err := target.Project.Data().Deliveries()
			if err != nil {
				return err
			}
			ports, err := deliveryPorts(d, target.Project, target.Repo, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			epic := taskwork.EpicID(args[0])
			ports.Turn = func() (func(), error) { return deliveryTurn(q, target, cmd.ErrOrStderr()) }
			ports.PendingBacklogItems = func() (map[string]bool, error) {
				return pendingDeliveryBacklogItems(dir, target.Work, epic)
			}
			ports.BacklogWorkStarted = func() (map[string]time.Time, error) { return taskwork.BacklogWorkStarted(target.Work) }
			ports.StartedAgents = func(agent string) (map[string]bool, error) {
				return agentsStartedBy(systemAgentRegisterDependencies(), string(target.Project.ID), agent)
			}
			ports.Integrate = func(ref, targetOID, epicOID, message string) (string, error) {
				in := taskwork.EpicIntegrateInput{EpicID: epic, RepoID: target.Repo.ID, TargetRef: ref, ExpectedTargetOID: targetOID, ExpectedEpicOID: epicOID, Squash: true, Message: &message, Apply: true}
				result, err := taskwork.IntegrateEpic(d, in)
				if err == nil && !result.Applied {
					err = &delivery.Error{Class: delivery.ClassState, Detail: "the Epic was not integrated: " + result.Effect}
				}
				if err != nil {
					return "", err
				}
				return result.TargetOID, nil
			}
			ports.Journal = func(ref, base, epicOID, squash string) error {
				in := taskwork.EpicIntegrateInput{EpicID: epic, RepoID: target.Repo.ID, TargetRef: ref, ExpectedTargetOID: base}
				result := taskwork.EpicIntegrateResult{EpicID: epic, RepoID: target.Repo.ID, EpicOID: epicOID, SquashOID: squash, TargetRef: ref, TargetOID: squash, Applied: true, Effect: "squashed"}
				return recordEpicIntegration(d, in, result, namedActor(actor))
			}
			if !c.Flags().Changed("message") {
				message = target.Title
			}
			ports.Squashes = func() ([]delivery.Squash, error) {
				current, err := taskwork.LocateEpicDelivery(d, epic, target.Repo.ID)
				if err != nil {
					return nil, err
				}
				squashes := []delivery.Squash{}
				for _, s := range current.Binding.SquashIntegrations {
					squashes = append(squashes, delivery.Squash{EpicOID: s.EpicOID, SquashOID: s.SquashOID, TargetRef: s.TargetRef})
				}
				return squashes, nil
			}
			rec, err := delivery.Accept(delivery.AcceptInput{Dir: dir, ProjectID: string(target.Project.ID), RepoID: string(target.Repo.ID), EpicID: args[0], Title: target.Title, EpicWorktree: target.Binding.Worktree.Locator, EpicRef: target.Binding.Worktree.Ref, Target: target.Repo.Locator, Remote: target.Repo.Remote, BacklogItems: target.BacklogItems, Approval: approval, Mandate: mandate, Message: message}, ports)
			if err != nil {
				return err
			}
			if !keepWorktree {
				retireEpicAfterIntegration(cmd.ErrOrStderr(), d, taskwork.EpicIntegrateInput{EpicID: epic, RepoID: target.Repo.ID, TargetRef: rec.TargetRef}, plyActor(actor))
			}
			return writeDelivery(cmd.OutOrStdout(), format, rec)
		},
	}
	c.Flags().StringVar(&repo, "repo", "", "registered repository ID of the Epic binding (required)")
	c.Flags().StringVar(&approval, "approval", "", "question ID whose godta answer approves the Epic's current commit")
	c.Flags().BoolVar(&mandate, "mandate", false, "deliver under the caller's standing mandate instead of an approval")
	c.Flags().StringVar(&message, "message", "", "commit message of the squash commit (default: the Epic title)")
	c.Flags().StringVar(&actor, "actor", "", "who delivers, recorded in the Task journals and the Epic lifecycle (default: PLY_ACTOR)")
	c.Flags().BoolVar(&keepWorktree, "keep-worktree", false, "keep the Epic worktree and branch after the delivery")
	c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	_ = c.MarkFlagRequired("repo")
	c.MarkFlagsMutuallyExclusive("approval", "mandate")
	c.MarkFlagsOneRequired("approval", "mandate")
	setWorkFlagErrors(c)
	return c
}

func pendingDeliveryBacklogItems(dir string, work workspace.ProjectWork, current taskwork.EpicID) (map[string]bool, error) {
	records, err := delivery.List(dir)
	if err != nil {
		return nil, err
	}
	excluded := map[taskwork.EpicID]bool{current: true}
	for _, record := range records {
		if record.Status == delivery.StatusInstalled || record.Status == delivery.StatusIntegrated && record.PushedOID != nil {
			excluded[taskwork.EpicID(record.EpicID)] = true
		}
	}
	return taskwork.ActiveEpicBacklogItemsExcept(work, excluded)
}

func newDeliveryRevertCommand(d taskwork.Dependencies) *cobra.Command {
	var project, format string
	c := &cobra.Command{
		Use:   "revert <delivery-id>",
		Short: "Revert a delivery with a revert commit, install and push",
		Long: "Add a revert commit of the delivered commit on the target branch in the repository's checkout (never a reset), install it with the recipe, require installed_commit to report the revert commit, and push the target branch over the remote tip observed before the revert; only then is the delivery recorded as reverted. The revert records its intent first; revert again continues with its own commit. A delivery that added " + delivery.RecipeFile + " after something was installed cannot be reverted by Ply, since the revert removes the install.\n" +
			"After the push, revert reopens active backlog items still closed by this delivery, with a note naming the Epic and revert commit. Revert reports any backlog items it could not reopen on stderr.",
		Example: "  ply delivery revert b2-delivery.ply",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateWorkFormat(format); err != nil {
				return err
			}
			resolved, err := resolveAssignmentProject(d.Dependencies, project)
			if err != nil {
				return err
			}
			dir, err := resolved.Data().Deliveries()
			if err != nil {
				return err
			}
			rec, err := delivery.Load(dir, args[0])
			if err != nil {
				return err
			}
			repo, err := taskwork.LocateProjectRepo(d, resolved.ID, workspace.RepoID(rec.RepoID))
			if err != nil {
				return err
			}
			ports, err := deliveryPorts(d, resolved, repo, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			rec, err = delivery.Revert(delivery.RevertInput{Dir: dir, ID: args[0], Target: repo.Locator, Remote: repo.Remote}, ports)
			if err != nil {
				return err
			}
			return writeDelivery(cmd.OutOrStdout(), format, rec)
		},
	}
	c.Flags().StringVar(&project, "project", "", "Project ID (default: the Project whose wrapper contains the current directory)")
	c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	return c
}

func newDeliveryListCommand(d taskwork.Dependencies) *cobra.Command {
	var project, format string
	var repos []string
	c := &cobra.Command{
		Use:     "list",
		Short:   "List the Project's deliveries, oldest first",
		Long:    "JSON is " + delivery.ListKind + " (schemas/ply-delivery-list-v1). Repeat --repo to select deliveries for several repositories. title is the Epic title recorded at delivery, or null when unavailable. publications lists the existing review packages linked directly or through a card that names a delivery backlog item. publication_key identifies the directly linked review run, including reviews published after delivery. status is integrated, installed, install_failed or reverted. installed_commit is what installed_commit reported, the commit that runs.",
		Example: "  ply delivery list --project ply --repo plyapp-pwa --repo plyapp-server --format json",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateWorkFormat(format); err != nil {
				return err
			}
			resolved, root, err := workspace.ResolveDefinedProjectWithRoot(d.Dependencies, workspace.ProjectID(project))
			if err != nil {
				return assignmentProjectError(project, err)
			}
			dir, err := resolved.Data().Deliveries()
			if err != nil {
				return err
			}
			records, err := delivery.List(dir)
			if err != nil {
				return err
			}
			if len(repos) != 0 {
				records = slices.DeleteFunc(records, func(rec delivery.Record) bool { return !slices.Contains(repos, rec.RepoID) })
			}
			var titles map[string]string
			if len(records) != 0 && (format == "json" || slices.ContainsFunc(records, func(rec delivery.Record) bool { return rec.PublicationKey == nil })) {
				publications, err := resolved.Data().Publications()
				if err != nil {
					return err
				}
				keys, reviewTitles, err := publication.Open(publications).ReviewLinks(string(resolved.ID))
				if err != nil {
					return err
				}
				titles = reviewTitles
				for i := range records {
					if key, linked := keys[records[i].ID]; linked && records[i].PublicationKey == nil {
						records[i].PublicationKey = &key
					}
				}
			}
			if format == "json" {
				deliveries, err := deliveryListEntries(resolved, root, records, titles)
				if err != nil {
					return err
				}
				return writeAssignmentJSON(cmd.OutOrStdout(), struct {
					Kind          string              `json:"kind"`
					SchemaVersion int                 `json:"schema_version"`
					ProjectID     string              `json:"project_id"`
					Deliveries    []deliveryListEntry `json:"deliveries"`
				}{delivery.ListKind, 1, string(resolved.ID), deliveries})
			}
			for _, rec := range records {
				if err := writeDelivery(cmd.OutOrStdout(), "text", rec); err != nil {
					return err
				}
				if rec.InstalledAt != nil {
					if _, err := fmt.Fprintln(cmd.OutOrStdout(), "  installed_at:", *rec.InstalledAt); err != nil {
						return err
					}
				}
				if rec.PublicationKey != nil {
					if _, err := fmt.Fprintln(cmd.OutOrStdout(), "  publication_key:", *rec.PublicationKey); err != nil {
						return err
					}
				}
			}
			return nil
		},
	}
	c.Flags().StringVar(&project, "project", "", "Project ID (default: the Project whose wrapper contains the current directory)")
	c.Flags().StringArrayVar(&repos, "repo", nil, "repository ID to include (repeatable)")
	c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	return c
}

// deliveryPorts gives a delivery the question, review package and push of
// the workspace; accept adds the Epic integration.
func deliveryPorts(d taskwork.Dependencies, project workspace.ProjectRecord, repo workspace.RepoRecord, log io.Writer) (delivery.Ports, error) {
	observed, err := workspace.ObserveContaining(d.Dependencies)
	if err != nil {
		return delivery.Ports{}, err
	}
	publications, err := project.Data().Publications()
	if err != nil {
		return delivery.Ports{}, err
	}
	return delivery.Ports{
		Question: func(id string) (humaninput.Question, error) {
			return humaninput.Show(humaninput.Dependencies{Workspace: d}, observed.Root, id)
		},
		ReviewHasChange: func(key, repoID, oid string) (bool, error) {
			return publication.Open(publications).ReviewHasChange(string(project.ID), key, repoID, oid)
		},
		Push: func(ref, expected, result string) (string, error) {
			return d.WorkGit.PushIntegratedRef(repo, ref, expected, result)
		},
		Backlog: func() (backlog.Store, error) {
			dir, err := project.Data().Backlog()
			return backlog.Open(dir), err
		},
		ArchivedBacklogItem: func(id string) (backlog.ArchivedItem, error) {
			dir, err := project.Data().BacklogArchive()
			if err != nil {
				return backlog.ArchivedItem{}, err
			}
			item, _, err := backlog.OpenArchive(dir, project.Wrapper).FindItem(id)
			return item, err
		},
		Now:   time.Now,
		After: time.After,
		Log:   log,
	}, nil
}

// agentsStartedBy reads the names of the agents in project that agent
// started, as the register of this machine has them.
func agentsStartedBy(d agentRegisterDependencies, project, agent string) (map[string]bool, error) {
	store, err := d.store()
	if err != nil {
		return nil, err
	}
	records, _, err := store.List()
	if err != nil {
		return nil, err
	}
	started := map[string]bool{}
	for _, r := range records {
		if r.Project == project && r.StartedByAgent != nil && *r.StartedByAgent == agent {
			started[r.Name] = true
		}
	}
	return started, nil
}

func writeDelivery(out io.Writer, format string, rec delivery.Record) error {
	if format == "json" {
		return writeAssignmentJSON(out, struct {
			Kind          string `json:"kind"`
			SchemaVersion int    `json:"schema_version"`
			delivery.Record
		}{delivery.RecordKind, 1, rec})
	}
	commit := rec.IntegratedOID
	if rec.RevertOID != nil {
		commit = *rec.RevertOID
	}
	if _, err := fmt.Fprintf(out, "%s %s %s %s at %s\n", rec.ID, rec.Status, rec.Basis, rec.TargetRef, commit); err != nil {
		return err
	}
	for _, held := range rec.HeldOpen {
		if _, err := fmt.Fprintf(out, "held open %s: note %d by %s came after the work started\n", held.Item, held.Note, held.AuthorName()); err != nil {
			return err
		}
	}
	return nil
}

func init() {
	RootCmd.AddCommand(newDeliveryCommand(systemWorktreeDependencies(), systemMachineQueue()))
}
