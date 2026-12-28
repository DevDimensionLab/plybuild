package delivery

import (
	"bytes"
	"os/exec"
	"strings"
)

func git(dir string, args ...string) (string, error) {
	var out, errOut bytes.Buffer
	c := exec.Command("git", append([]string{"-C", dir}, args...)...)
	c.Stdout, c.Stderr = &out, &errOut
	if err := c.Run(); err != nil {
		detail := strings.TrimSpace(errOut.String())
		if detail == "" {
			detail = err.Error()
		}
		return "", fail(ClassGit, "git %s in %s: %s", strings.Join(args, " "), dir, detail)
	}
	return strings.TrimSpace(out.String()), nil
}

// checkout is a clean worktree with a branch checked out.
type checkout struct{ ref, oid string }

func cleanCheckout(dir string) (checkout, error) {
	ref, err := git(dir, "symbolic-ref", "-q", "HEAD")
	if err != nil {
		return checkout{}, fail(ClassState, "%s has no branch checked out", dir)
	}
	oid, err := git(dir, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return checkout{}, err
	}
	status, err := git(dir, "status", "--porcelain")
	if err != nil {
		return checkout{}, err
	}
	if status != "" {
		return checkout{}, fail(ClassState, "%s has uncommitted or untracked files", dir)
	}
	return checkout{ref: ref, oid: oid}, nil
}

func branchHead(dir, ref string) (string, error) {
	return git(dir, "branch", "--list", "--format=%(objectname)", "--", strings.TrimPrefix(ref, "refs/heads/"))
}

func isAncestor(dir, ancestor, of string) (bool, error) {
	c := exec.Command("git", "-C", dir, "merge-base", "--is-ancestor", ancestor, of)
	err := c.Run()
	if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == 1 {
		return false, nil
	}
	if err != nil {
		return false, fail(ClassGit, "git merge-base --is-ancestor %s %s in %s: %v", ancestor, of, dir, err)
	}
	return true, nil
}

func parent(dir, oid string) (string, error) {
	return git(dir, "rev-parse", "--verify", oid+"^1")
}

func mergedUnder(dir, head, target string) ([]string, error) {
	candidates := []string{}
	for {
		line, err := git(dir, "rev-list", "--parents", "-n", "1", head)
		if err != nil {
			return nil, err
		}
		commits := strings.Fields(line)
		if len(commits) != 3 {
			return candidates, nil
		}
		ours, theirs := commits[1], commits[2]
		if inTarget, err := isAncestor(dir, theirs, target); err != nil || !inTarget {
			return candidates, err
		}
		automatic, clean, err := mergeCommits(dir, ours, theirs)
		if err != nil || !clean {
			return candidates, err
		}
		tree, err := git(dir, "rev-parse", "--verify", head+"^{tree}")
		if err != nil || tree != automatic {
			return candidates, err
		}
		candidates, head = append(candidates, ours), ours
	}
}

// TargetRef is the branch the remote's HEAD names, such as refs/heads/master.
func TargetRef(dir, remote string) (string, error) {
	ref, _, err := TargetHead(dir, remote)
	return ref, err
}

func TargetHead(dir, remote string) (ref, tip string, err error) {
	if remote == "" {
		return "", "", fail(ClassState, "the repository at %s has no registered remote, so it has no target branch", dir)
	}
	out, err := git(dir, "ls-remote", "--symref", "--", remote, "HEAD")
	if err != nil {
		return "", "", err
	}
	for line := range strings.SplitSeq(out, "\n") {
		value, ok := strings.CutSuffix(line, "\tHEAD")
		if !ok {
			continue
		}
		if branch, symbolic := strings.CutPrefix(value, "ref: "); symbolic {
			ref = branch
		} else {
			tip = value
		}
	}
	if !strings.HasPrefix(ref, "refs/heads/") || tip == "" {
		return "", "", fail(ClassState, "the remote %s names no default branch with a commit", remote)
	}
	return ref, tip, nil
}

// ReviewDiff compares an Epic commit with the local branch that Accept targets.
func ReviewDiff(dir, remote, head string) (base string, files int, err error) {
	targetRef, err := TargetRef(dir, remote)
	if err != nil {
		return "", 0, err
	}
	base, err = git(dir, "merge-base", targetRef, head)
	if err != nil {
		return "", 0, err
	}
	paths, err := git(dir, "diff-tree", "-r", "-z", "--no-commit-id", "--name-only", base, head, "--")
	if err != nil {
		return "", 0, err
	}
	return base, strings.Count(paths, "\x00"), nil
}

// mergeTree merges ours and theirs over base without a worktree: the tree,
// or clean false on a conflict.
func mergeTree(dir, base, ours, theirs string) (string, bool, error) {
	return writeMergeTree(dir, "--merge-base="+base, ours, theirs)
}

func mergeCommits(dir, ours, theirs string) (string, bool, error) {
	return writeMergeTree(dir, ours, theirs)
}

func writeMergeTree(dir string, args ...string) (string, bool, error) {
	var out bytes.Buffer
	c := exec.Command("git", append([]string{"-C", dir, "merge-tree", "--write-tree", "--no-messages"}, args...)...)
	c.Stdout = &out
	err := c.Run()
	if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == 1 {
		return "", false, nil
	}
	if err != nil {
		return "", false, fail(ClassGit, "git merge-tree %s in %s: %v", strings.Join(args, " "), dir, err)
	}
	return strings.TrimSpace(out.String()), true, nil
}

// remoteTip is the commit ref has on the remote.
func remoteTip(dir, remote, ref string) (string, error) {
	if remote == "" {
		return "", fail(ClassState, "the repository at %s has no registered remote", dir)
	}
	out, err := git(dir, "ls-remote", "--refs", "--", remote, ref)
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(out, "\n") {
		if oid, name, _ := strings.Cut(line, "\t"); name == ref {
			return oid, nil
		}
	}
	return "", fail(ClassState, "the remote %s has no %s", remote, ref)
}
