package taskwork

import (
	"fmt"
	"os"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// remoteRef reads the exact branch from the registered remote URL.
// Git's ref patterns can also match a suffix, so compare the returned name.
func (git *systemWorkItemGit) remoteRef(repo workspace.RepoRecord, ref string) (string, error) {
	out := git.read(repo.Locator, "ls-remote", "--refs", "--", repo.Remote, ref)
	if out.Err != nil {
		return "", workspace.WorkError(workspace.ErrorWorkGitObservation, fmt.Sprintf("read remote %s: git ls-remote exited %d", ref, out.Exit), out.Err)
	}
	for line := range strings.SplitSeq(string(out.Stdout), "\n") {
		oid, name, _ := strings.Cut(line, "\t")
		if name == ref {
			if !validOIDText(oid) {
				return "", workspace.WorkError(workspace.ErrorWorkGitObservation, "invalid remote OID for "+ref, nil)
			}
			return oid, nil
		}
	}
	return "", nil
}

func (git *systemWorkItemGit) PushIntegratedRef(repo workspace.RepoRecord, ref, expected, result string) (string, error) {
	if repo.Remote == "" {
		return "", workspace.WorkError(workspace.ErrorWorkGitEffect, "no registered remote URL for "+string(repo.ID), nil)
	}
	remote, err := git.remoteRef(repo, ref)
	if err != nil {
		return "", err
	}
	if remote == result {
		return "already_pushed", nil
	}
	if remote != expected {
		return "", remoteMoved(ref, expected, remote)
	}
	// A lease checks the old OID atomically with the update. Prove the
	// update is a fast-forward before using it: a lease alone can rewrite history.
	// Local replacement objects and grafts do not describe the remote's history.
	ancestry := git.run([]string{"--no-replace-objects", "-C", repo.Locator, "merge-base", "--is-ancestor", expected, result}, []string{"GIT_GRAFT_FILE=" + os.DevNull, "GIT_OPTIONAL_LOCKS=0"})
	if ancestry.Exit == 1 {
		return "", workspace.WorkError(workspace.ErrorWorkRefConflict, "pushing the integrated result would not fast-forward "+ref, nil)
	}
	if ancestry.Err != nil {
		return "", gitObservationError("check push ancestry", repo.Locator, ancestry)
	}
	out := git.read(repo.Locator, "push", "--porcelain", "--force-with-lease="+ref+":"+expected, "--no-follow-tags", "--recurse-submodules=no", "--", repo.Remote, result+":"+ref)
	if out.Err != nil {
		remote, err = git.remoteRef(repo, ref)
		if err != nil {
			return "", err
		}
		if remote == result {
			return "already_pushed", nil
		}
		if remote != expected {
			return "", remoteMoved(ref, expected, remote)
		}
		return "", workspace.WorkError(workspace.ErrorWorkGitEffect, fmt.Sprintf("target %s is integrated locally at %s; git push exited %d", ref, result, out.Exit), out.Err)
	}
	for line := range strings.SplitSeq(string(out.Stdout), "\n") {
		if strings.HasPrefix(line, "=\t") {
			return "already_pushed", nil
		}
	}
	return "pushed", nil
}

func remoteMoved(ref, expected, actual string) error {
	if actual == "" {
		actual = "absent"
	}
	return workspace.WorkError(workspace.ErrorPushRemoteMoved, fmt.Sprintf("remote %s is %s, expected %s; the local integration stands", ref, actual, expected), nil)
}
