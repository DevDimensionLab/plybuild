package delivery

import (
	"github.com/devdimensionlab/plybuild/internal/deliveryid"
	"os/exec"
	"strings"
)

// RevertInput names a recorded delivery, the repository's own checkout,
// whose branch must be the delivery's target, and its registered remote.
type RevertInput struct {
	Dir    string
	ID     string
	Target string
	Remote string
}

// RevertIntent is what a revert binds to before it makes its commit: the
// target commit it reverts on, and the remote tip it will push over.
type RevertIntent struct {
	ParentOID string `json:"parent_oid"`
	RemoteOID string `json:"remote_oid"`
}

// Revert adds a revert commit of the integrated commit on the target branch
// (never a reset), installs it with the recipe, checks what runs and pushes
// over the remote tip observed before the revert; only then is the record
// reverted. The intent is recorded first, so a revert that stopped continues
// with its own commit on the next call.
func Revert(in RevertInput, p Ports) (Record, error) {
	if !deliveryid.Valid(in.ID) {
		return Record{}, fail(ClassInvalidArguments, "%q is not a delivery ID (<epic>.<repo>)", in.ID)
	}
	_, repo, _ := strings.Cut(in.ID, ".")
	unlock, err := lock(in.Dir, repo)
	if err != nil {
		return Record{}, err
	}
	defer unlock()
	rec, err := Load(in.Dir, in.ID)
	if err != nil {
		return Record{}, err
	}
	if rec.Status == StatusReverted {
		return rec, fail(ClassState, "delivery %s is already reverted", rec.ID)
	}
	if rec.RevertIntent == nil {
		target, err := targetCheckout(in.Target, rec)
		if err != nil {
			return rec, err
		}
		if rec.Status == StatusInstallFailed && rec.InstalledCommit == nil {
			return rec, fail(ClassState, "delivery %s stopped in an install that may have replaced what runs without confirmation; check the installation and revert by hand; nothing changed", rec.ID)
		}
		if rec.InstalledCommit != nil && addsRecipe(in.Target, rec.IntegratedOID) {
			return rec, fail(ClassState, "delivery %s added %s; its revert removes the install, so Ply cannot install the earlier version; nothing changed", rec.ID, RecipeFile)
		}
		if _, err := revertTree(in.Target, rec.IntegratedOID, target.oid); err != nil {
			return rec, err
		}
		remote, err := remoteTip(in.Target, in.Remote, rec.TargetRef)
		if err != nil {
			return rec, err
		}
		if err := onlyOwnUnpushed(in.Target, rec, remote, target.oid); err != nil {
			return rec, err
		}
		rec.RevertIntent = &RevertIntent{ParentOID: target.oid, RemoteOID: remote}
		if err := save(in.Dir, &rec, p.Now()); err != nil {
			return rec, err
		}
	}
	if rec.RevertOID == nil {
		oid, err := revertCommit(in.Target, rec)
		if err != nil {
			return rec, err
		}
		rec.RevertOID = &oid
	}
	return complete(in.Dir, in.Target, &rec, rec.RevertIntent.RemoteOID, StatusReverted, false, p)
}

// onlyOwnUnpushed stops unless the local target is the remote tip plus at
// most the delivery's own squash, so the push publishes nothing foreign.
func onlyOwnUnpushed(dir string, rec Record, remote, local string) error {
	contained, err := isAncestor(dir, remote, local)
	if err != nil || !contained {
		return fail(ClassState, "the local %s at %s does not contain the remote's %s; update the checkout before reverting %s; nothing changed", rec.TargetRef, local, remote, rec.ID)
	}
	unpushed, err := git(dir, "rev-list", remote+".."+local)
	if err != nil {
		return err
	}
	if unpushed != "" && unpushed != rec.IntegratedOID {
		return fail(ClassState, "the local %s has commits the remote lacks besides delivery %s; push or remove them before reverting; nothing changed", rec.TargetRef, rec.ID)
	}
	return nil
}

func targetCheckout(dir string, rec Record) (checkout, error) {
	target, err := cleanCheckout(dir)
	if err == nil && target.ref != rec.TargetRef {
		err = fail(ClassState, "%s has %s checked out, not the delivery target %s", dir, target.ref, rec.TargetRef)
	}
	return target, err
}

// revertTree is the tree of commit reverted on top of parent.
func revertTree(dir, commit, parent string) (string, error) {
	tree, clean, err := mergeTree(dir, commit, parent, commit+"^")
	if err == nil && !clean {
		err = fail(ClassConflict, "%s does not revert cleanly on %s; nothing changed", commit, parent)
	}
	return tree, err
}

// revertCommit is the commit on the intent's parent with the revert tree:
// the one an earlier call made, else a new one the target moves to.
func revertCommit(dir string, rec Record) (string, error) {
	target, err := targetCheckout(dir, rec)
	if err != nil {
		return "", err
	}
	parent := rec.RevertIntent.ParentOID
	tree, err := revertTree(dir, rec.IntegratedOID, parent)
	if err != nil {
		return "", err
	}
	if target.oid != parent {
		on, err := isAncestor(dir, parent, target.oid)
		if err != nil {
			return "", err
		}
		first := ""
		if on {
			if first, err = git(dir, "rev-list", "--first-parent", "--reverse", parent+".."+target.oid); err != nil {
				return "", err
			}
			first = strings.Fields(first + " ")[0]
		}
		if first != "" {
			if mine, err := git(dir, "rev-parse", first+"^1", first+"^{tree}"); err == nil && mine == parent+"\n"+tree {
				return first, nil
			}
		}
		return "", fail(ClassState, "%s moved from %s without this revert on top; inspect it before reverting %s", rec.TargetRef, parent, rec.ID)
	}
	subject, err := git(dir, "log", "-1", "--format=%s", rec.IntegratedOID)
	if err != nil {
		return "", err
	}
	oid, err := git(dir, "commit-tree", tree, "-p", parent, "-m", "Revert \""+subject+"\"", "-m", "This reverts commit "+rec.IntegratedOID+".")
	if err != nil {
		return "", err
	}
	if _, err := git(dir, "merge", "--ff-only", oid); err != nil {
		return "", err
	}
	return oid, nil
}

// addsRecipe tells whether commit adds the recipe file its parent lacks.
func addsRecipe(dir, commit string) bool {
	exists := func(rev string) bool {
		return exec.Command("git", "-C", dir, "cat-file", "-e", rev+":"+RecipeFile).Run() == nil
	}
	return exists(commit) && !exists(commit+"^")
}
