package cmd

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/machine"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

const (
	deliveryJobKind   = "delivery"
	deliveryQueueKind = "PlyDeliveryQueue@1"
)

type deliveryQueueJob struct {
	EpicID        *string `json:"epic_id"`
	Agent         *string `json:"agent"`
	PID           int     `json:"pid"`
	QueuedAt      string  `json:"queued_at"`
	StartedAt     *string `json:"started_at"`
	WaitedSeconds int64   `json:"waited_seconds"`
}

type deliveryQueueRepo struct {
	RepoID  string             `json:"repo_id"`
	Running []deliveryQueueJob `json:"running"`
	Waiting []deliveryQueueJob `json:"waiting"`
}

type deliveryQueue struct {
	Kind          string              `json:"kind"`
	SchemaVersion int                 `json:"schema_version"`
	ProjectID     string              `json:"project_id"`
	ObservedAt    string              `json:"observed_at"`
	Repos         []deliveryQueueRepo `json:"repos"`
}

func physicalPath(path string) string {
	if physical, err := filepath.EvalSymlinks(path); err == nil {
		return physical
	}
	return path
}

func deliveryTurn(q machineQueue, target taskwork.EpicDeliveryTarget, notice io.Writer) (func(), error) {
	dir, err := q.checkedDir()
	if err != nil {
		return nil, err
	}
	job := machine.JobRequest{Kind: deliveryJobKind, Agent: q.actor(), Cwd: physicalPath(target.Binding.Worktree.Locator), Repo: physicalPath(target.Repo.Locator), PID: os.Getpid()}
	place, err := machine.AwaitPlace(machine.QueuedRun{Name: "ply delivery accept", Dir: dir, Job: job, Notice: notice, Now: q.now, Poll: q.poll})
	if err != nil {
		return nil, err
	}
	return func() {
		if err := place.Leave(); err != nil {
			fmt.Fprintf(notice, "ply delivery accept: the queue entry was not removed: %v\n", err)
		}
	}, nil
}

func newDeliveryQueueCommand(d taskwork.Dependencies, q machineQueue) *cobra.Command {
	var project, repo, format string
	c := &cobra.Command{
		Use:     "queue [--repo <repo-id>]",
		Short:   "Show the deliveries that run and wait for each repository of the Project",
		Long:    "Show the ply delivery accept runs on this machine for the Project's repositories: the one that runs for a repository, and those that wait for it in the order they came. JSON is " + deliveryQueueKind + ": repos lists each repository with a delivery, or the repository of --repo also when it has none, with running and waiting. Each delivery has epic_id (null when the job's working copy is no registered Epic worktree of the repository), agent (PLY_ACTOR of the accept, null when not set), pid, queued_at, started_at (null while it waits) and waited_seconds, as ply machine queue gives them. Only reads; macOS and Linux.",
		Example: "  ply delivery queue --project ply --format json\n  ply delivery queue --repo plyapp-pwa",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateWorkFormat(format); err != nil {
				return err
			}
			resolved, err := resolveAssignmentProject(d.Dependencies, project)
			if err != nil {
				return err
			}
			repoIDs := resolved.RepoIDs
			if repo != "" {
				repoIDs = []workspace.RepoID{workspace.RepoID(repo)}
			}
			dir, err := q.checkedDir()
			if err != nil {
				return err
			}
			epics, err := taskwork.ListEpics(d, false)
			if err != nil {
				return err
			}
			queue, err := machine.ReadQueue(dir, q.now())
			if err != nil {
				return err
			}
			view := deliveryQueue{Kind: deliveryQueueKind, SchemaVersion: 1, ProjectID: string(resolved.ID), ObservedAt: queue.ObservedAt, Repos: []deliveryQueueRepo{}}
			for _, id := range repoIDs {
				record, err := taskwork.LocateProjectRepo(d, resolved.ID, id)
				if err != nil {
					return err
				}
				worktrees := map[string]string{}
				for _, epic := range epics.Epics {
					for _, binding := range epic.RepoBindings {
						if epic.ProjectID == resolved.ID && binding.RepoID == id {
							worktrees[physicalPath(binding.Worktree.Locator)] = string(epic.ID)
						}
					}
				}
				path := physicalPath(record.Locator)
				entry := deliveryQueueRepo{RepoID: string(id), Running: deliveryJobs(queue.Running, path, worktrees), Waiting: deliveryJobs(queue.Waiting, path, worktrees)}
				if repo != "" || len(entry.Running)+len(entry.Waiting) > 0 {
					view.Repos = append(view.Repos, entry)
				}
			}
			if format == "json" {
				return writeAssignmentJSON(cmd.OutOrStdout(), view)
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), view.text())
			return err
		},
	}
	c.Flags().StringVar(&project, "project", "", "Project ID (default: the Project whose wrapper contains the current directory)")
	c.Flags().StringVar(&repo, "repo", "", "registered repository ID; shown also when no delivery runs or waits for it")
	c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	setWorkFlagErrors(c)
	return c
}

func deliveryJobs(jobs []machine.QueueJob, repo string, worktrees map[string]string) []deliveryQueueJob {
	out := []deliveryQueueJob{}
	for _, job := range jobs {
		if job.Kind != deliveryJobKind || job.Repo == nil || *job.Repo != repo {
			continue
		}
		entry := deliveryQueueJob{Agent: job.Agent, PID: job.PID, QueuedAt: job.QueuedAt, StartedAt: job.StartedAt, WaitedSeconds: job.WaitedSeconds}
		if job.Cwd != nil {
			if epic, ok := worktrees[*job.Cwd]; ok {
				entry.EpicID = &epic
			}
		}
		out = append(out, entry)
	}
	return out
}

func (v deliveryQueue) text() string {
	lines := []string{}
	for _, repo := range v.Repos {
		lines = append(lines, fmt.Sprintf("%s: %d running, %d waiting", repo.RepoID, len(repo.Running), len(repo.Waiting)))
		for _, job := range repo.Running {
			lines = append(lines, job.line("running", *job.StartedAt))
		}
		for _, job := range repo.Waiting {
			lines = append(lines, job.line("waiting", job.QueuedAt))
		}
	}
	if len(lines) == 0 {
		return "No deliveries are running or waiting"
	}
	return strings.Join(lines, "\n")
}

func (j deliveryQueueJob) line(state, since string) string {
	epic := "(no registered Epic worktree)"
	if j.EpicID != nil {
		epic = *j.EpicID
	}
	agent := ""
	if j.Agent != nil {
		agent = "  agent " + *j.Agent
	}
	return fmt.Sprintf("  %s  %s%s  pid %d  since %s  waited %s", state, epic, agent, j.PID, since, time.Duration(j.WaitedSeconds)*time.Second)
}
