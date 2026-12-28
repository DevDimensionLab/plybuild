package delivery

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/machine"
)

const (
	CheckGreen       = "green"
	CheckRed         = "red"
	CheckTimeout     = "timeout"
	CheckInterrupted = "interrupted"
	CheckNone        = "none"
	CheckConflict    = "conflict"
)

type CheckRun struct {
	RepoID       string  `json:"repo_id"`
	EpicID       string  `json:"epic_id"`
	BaseOID      string  `json:"base_oid"`
	CandidateOID string  `json:"candidate_oid"`
	QueuedAt     string  `json:"queued_at"`
	StartedAt    string  `json:"started_at"`
	EndedAt      string  `json:"ended_at"`
	Result       string  `json:"result"`
	MainResult   *string `json:"main_result"`
}

func checkOutput(dir, id string) string { return filepath.Join(dir, "checks", id+".log") }

func runCheck(dir string, recipe Recipe, env []string, output string, p Ports) (string, error) {
	if len(recipe.Check) == 0 {
		return CheckNone, nil
	}
	if err := os.MkdirAll(filepath.Dir(output), 0o700); err != nil {
		return "", fail(ClassIO, "create the check directory: %v", err)
	}
	out, err := os.OpenFile(output, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", fail(ClassIO, "create the check output: %v", err)
	}
	end, runErr := machine.RunCommand(machine.QueuedRun{Name: "ply delivery accept", Command: recipe.Check, WorkDir: dir, Env: append(os.Environ(), env...),
		Stdout: out, Stderr: out, Notice: p.Log, Timeout: recipe.checkTimeout(), After: p.After, KillAfter: machine.TimeoutKillAfter, StopOnSignal: true})
	if runErr != nil {
		fmt.Fprintln(out, runErr)
	}
	if err := out.Close(); err != nil {
		return "", fail(ClassIO, "write the check output: %v", err)
	}
	switch {
	case runErr != nil:
		return CheckRed, nil
	case end.Signalled:
		return CheckInterrupted, nil
	case end.TimedOut:
		return CheckTimeout, nil
	case end.Code != 0:
		return CheckRed, nil
	}
	return CheckGreen, nil
}

func checkCandidate(in AcceptInput, p Ports, rec Record, run CheckRun) error {
	recipe, err := readRecipe(in.EpicWorktree)
	if err != nil {
		return err
	}
	output := checkOutput(in.Dir, rec.ID)
	run.Result, err = runCheck(in.EpicWorktree, recipe, recipeEnv(rec, "accept", run.CandidateOID, false), output, p)
	if err != nil {
		return err
	}
	run.EndedAt = stamp(p.Now())
	changed, target := "", ""
	switch run.Result {
	case CheckGreen:
		if changed, err = worktreeChange(in.EpicWorktree, run.CandidateOID); err != nil {
			return err
		}
		if changed != "" {
			run.Result = CheckRed
		}
	case CheckRed:
		result, says, err := checkTarget(in, p, rec, run.BaseOID)
		if err != nil {
			target = fmt.Sprintf("the check of %s at %s alone could not run: %v", rec.TargetRef, run.BaseOID, err)
		} else {
			run.MainResult, target = &result, says
		}
	}
	if err := logCheckRun(in.Dir, run); err != nil {
		return err
	}
	switch {
	case changed != "":
		return fail(ClassCheckFailed, "the check of %s on %s exited 0 but changed the Epic worktree (%s), so it did not check the commit that would be delivered; output: %s", run.CandidateOID, run.BaseOID, changed, output)
	case run.Result == CheckRed:
		return fail(ClassCheckFailed, "the check of %s on %s failed; output: %s; %s", run.CandidateOID, run.BaseOID, output, target)
	case run.Result == CheckTimeout:
		return fail(ClassCheckTimeout, "the check of %s on %s ran past check_timeout %s; output: %s", run.CandidateOID, run.BaseOID, recipe.CheckTimeout, output)
	case run.Result == CheckInterrupted:
		return fail(ClassCheckInterrupted, "the check of %s on %s was interrupted by a signal; output: %s", run.CandidateOID, run.BaseOID, output)
	case run.Result == CheckGreen:
		if err := os.Remove(output); err != nil {
			return fail(ClassIO, "remove the check output: %v", err)
		}
	}
	return nil
}

func worktreeChange(dir, candidate string) (string, error) {
	head, err := git(dir, "log", "-1", "--format=%H %s")
	if err != nil {
		return "", err
	}
	if oid, subject, _ := strings.Cut(head, " "); oid != candidate {
		return fmt.Sprintf("HEAD moved to %s %q", oid, subject), nil
	}
	status, err := git(dir, "status", "--porcelain")
	if err != nil || status == "" {
		return "", err
	}
	return "Git sees " + strings.ReplaceAll(status, "\n", ", "), nil
}

func checkTarget(in AcceptInput, p Ports, rec Record, base string) (result, says string, err error) {
	dir, err := os.MkdirTemp("", "ply-delivery-target-check-")
	if err != nil {
		return "", "", fail(ClassIO, "create a directory for the target's check: %v", err)
	}
	if _, err := git(in.Target, "worktree", "add", "--detach", dir, base); err != nil {
		_ = os.Remove(dir)
		return "", "", err
	}
	result, says, err = runTargetCheck(in, p, rec, base, dir)
	if _, removeErr := git(in.Target, "worktree", "remove", "--force", dir); removeErr != nil && err == nil {
		says += fmt.Sprintf("; the temporary worktree %s was not removed: %v", dir, removeErr)
	}
	return result, says, err
}

func runTargetCheck(in AcceptInput, p Ports, rec Record, base, dir string) (result, says string, err error) {
	recipe, err := readRecipe(dir)
	if err != nil {
		return "", "", err
	}
	output := checkOutput(in.Dir, rec.ID+".main")
	if result, err = runCheck(dir, recipe, recipeEnv(rec, "accept", base, false), output, p); err != nil {
		return "", "", err
	}
	target := fmt.Sprintf("%s at %s alone, in a new worktree of it,", rec.TargetRef, base)
	switch result {
	case CheckNone:
		says = fmt.Sprintf("%s at %s has no check of its own", rec.TargetRef, base)
	case CheckGreen:
		changed, err := worktreeChange(dir, base)
		if err != nil {
			return "", "", err
		}
		if changed != "" {
			return CheckRed, fmt.Sprintf("%s exited 0 but changed that worktree (%s); output: %s", target, changed, output), nil
		}
		if err := os.Remove(output); err != nil {
			return "", "", fail(ClassIO, "remove the check output: %v", err)
		}
		says = target + " is green"
	case CheckRed:
		says = target + " is red too; output: " + output
	case CheckTimeout:
		says = fmt.Sprintf("%s ran past check_timeout %s; output: %s", target, recipe.CheckTimeout, output)
	case CheckInterrupted:
		says = target + " was interrupted by a signal; output: " + output
	}
	return result, says, nil
}

func mergeTarget(in AcceptInput, p Ports, target, epic checkout, run CheckRun) (string, error) {
	contained, err := isAncestor(in.Target, target.oid, epic.oid)
	if err != nil || contained {
		return epic.oid, err
	}
	tree, clean, err := mergeCommits(in.Target, epic.oid, target.oid)
	if err != nil {
		return "", err
	}
	if !clean {
		run.Result, run.EndedAt = CheckConflict, stamp(p.Now())
		if err := logCheckRun(in.Dir, run); err != nil {
			return "", err
		}
		return "", fail(ClassConflict, "%s at %s conflicts with the Epic at %s; nothing was changed. Merge %s into the Epic, resolve the conflict and propose the Epic again", target.ref, target.oid, epic.oid, target.ref)
	}
	message := fmt.Sprintf("Merge %s into %s", strings.TrimPrefix(target.ref, "refs/heads/"), strings.TrimPrefix(in.EpicRef, "refs/heads/"))
	merged, err := git(in.Target, "commit-tree", tree, "-p", epic.oid, "-p", target.oid, "-m", message)
	if err != nil {
		return "", err
	}
	if _, err := git(in.EpicWorktree, "merge", "--ff-only", merged); err != nil {
		return "", err
	}
	return merged, nil
}

func checkedBefore(dir, repo, epic, base, candidate string) (bool, error) {
	logs, err := filepath.Glob(filepath.Join(dir, "checks", "*.jsonl"))
	if err != nil {
		return false, fail(ClassIO, "list the check logs: %v", err)
	}
	slices.Sort(logs)
	latest := ""
	for _, log := range logs {
		data, err := os.ReadFile(log)
		if err != nil {
			return false, fail(ClassIO, "read the check log: %v", err)
		}
		for line := range strings.Lines(string(data)) {
			var run CheckRun
			if err := json.Unmarshal([]byte(line), &run); err != nil {
				return false, fail(ClassIO, "the check log %s has a line that is not a check run", log)
			}
			if run.RepoID == repo && run.EpicID == epic && run.BaseOID == base && run.CandidateOID == candidate {
				latest = run.Result
			}
		}
	}
	return latest == CheckGreen || latest == CheckNone, nil
}

func logCheckRun(dir string, run CheckRun) error {
	line, err := json.Marshal(run)
	if err != nil {
		return fail(ClassIO, "encode the check run: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "checks"), 0o700); err != nil {
		return fail(ClassIO, "create the check directory: %v", err)
	}
	log, err := os.OpenFile(filepath.Join(dir, "checks", run.EndedAt[:len("2006-01-02")]+".jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fail(ClassIO, "open the check log: %v", err)
	}
	if _, err := log.Write(append(line, '\n')); err != nil {
		_ = log.Close()
		return fail(ClassIO, "write the check log: %v", err)
	}
	if err := log.Close(); err != nil {
		return fail(ClassIO, "write the check log: %v", err)
	}
	return nil
}
