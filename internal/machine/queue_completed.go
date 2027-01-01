package machine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/adapter/process"
	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/gitrepo"
)

const (
	CompletedJobLimit = 100
	completedJobsFile = ".completed"
)

type CompletedJob struct {
	Kind      string    `json:"kind"`
	Command   []string  `json:"command"`
	Cwd       *string   `json:"cwd"`
	Repo      *string   `json:"repo"`
	Commit    *string   `json:"commit"`
	Clean     bool      `json:"clean"`
	ExitCode  int       `json:"exit_code"`
	StartedAt time.Time `json:"started_at"`
	EndedAt   time.Time `json:"ended_at"`
	Agent     *string   `json:"agent"`
}

type CompletedJobs struct {
	Kind          string         `json:"kind"`
	SchemaVersion int            `json:"schema_version"`
	Jobs          []CompletedJob `json:"jobs"`
}

func ReadCompletedJobs(dir string) (CompletedJobs, error) {
	if err := queueSupported(); err != nil {
		return CompletedJobs{}, err
	}
	jobs, err := readCompletedJobs(filepath.Join(dir, completedJobsFile))
	if err != nil {
		return CompletedJobs{}, fmt.Errorf("%s: %w", ReasonReadFailed, err)
	}
	return CompletedJobs{Kind: "MachineCompletedJobs@1", SchemaVersion: 1, Jobs: jobs}, nil
}

func readCompletedJobs(path string) ([]CompletedJob, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return []CompletedJob{}, nil
	}
	if err != nil {
		return nil, err
	}
	var jobs []CompletedJob
	if err := json.Unmarshal(data, &jobs); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return jobs, nil
}

func recordCompletedJob(dir string, job CompletedJob) error {
	return underQueueLock(dir, func() error {
		path := filepath.Join(dir, completedJobsFile)
		jobs, err := readCompletedJobs(path)
		if err != nil {
			return err
		}
		jobs = slices.Insert(jobs, 0, job)
		slices.SortStableFunc(jobs, func(a, b CompletedJob) int { return b.EndedAt.Compare(a.EndedAt) })
		data, err := json.Marshal(jobs[:min(len(jobs), CompletedJobLimit)])
		if err != nil {
			return err
		}
		return atomicfile.Replace(path, append(data, '\n'), 0o600)
	})
}

func completedJobGit(cwd string) (repo, commit *string, clean bool) {
	if cwd == "" {
		return nil, nil, false
	}
	ctx, runner := context.Background(), process.SystemRunner().Runner
	identity, err := gitrepo.IdentifyWithin(ctx, runner, cwd, os.Getenv("GIT_CEILING_DIRECTORIES"))
	if err != nil {
		return nil, nil, false
	}
	root := identity.Toplevel
	if !identity.Worktree {
		out, _, _, err := gitrepo.ReadLocal(ctx, runner, cwd, "rev-parse", "--is-bare-repository", "--absolute-git-dir")
		bare, dir, _ := strings.Cut(string(out), "\n")
		var ok bool
		if root, ok = gitrepo.SingleLine([]byte(dir)); err != nil || bare != "true" || !ok {
			return nil, nil, false
		}
	} else {
		_, _, clean = gitrepo.CleanWorktreeHead(ctx, runner, root)
	}
	out, _, _, err := gitrepo.ReadLocal(ctx, runner, root, "rev-parse", "--verify", "HEAD")
	if head, ok := gitrepo.SingleLine(out); err == nil && ok {
		return &root, &head, clean
	}
	return &root, nil, false
}

func (r CompletedJobs) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Completed heavy jobs: %d", len(r.Jobs))
	for _, job := range r.Jobs {
		fmt.Fprintf(&b, "\n  %s  exit %d  started %s  ended %s", job.Kind, job.ExitCode,
			job.StartedAt.Format(time.RFC3339Nano), job.EndedAt.Format(time.RFC3339Nano))
		if job.Agent != nil {
			fmt.Fprintf(&b, "  agent %q", *job.Agent)
		}
		if job.Cwd != nil {
			fmt.Fprintf(&b, "\n    cwd %q", *job.Cwd)
		}
		if job.Repo != nil {
			fmt.Fprintf(&b, "  repo %q", *job.Repo)
		}
		if job.Commit != nil {
			fmt.Fprintf(&b, "  commit %s", *job.Commit)
		}
		if job.Clean {
			b.WriteString("  clean")
		}
		b.WriteString("\n    command")
		for _, arg := range job.Command {
			fmt.Fprintf(&b, " %q", arg)
		}
	}
	return b.String()
}
