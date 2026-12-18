package cmd

import (
	"fmt"

	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/publication"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func checkEpicApproval(d taskwork.Dependencies, root string, project workspace.ProjectRecord, in taskwork.EpicIntegrateInput) error {
	q, err := humaninput.Show(humaninput.Dependencies{Workspace: d}, root, in.Approval)
	if err != nil {
		return workspace.WorkError(workspace.ErrorApprovalMissing, fmt.Sprintf("cannot read approval %q: %v", in.Approval, err), err)
	}
	if q.Answer == nil {
		return workspace.WorkError(workspace.ErrorApprovalMissing, "question "+q.QuestionID+" has no recorded answer", nil)
	}
	if q.Answer.OptionID == nil || *q.Answer.OptionID != "godta" {
		return workspace.WorkError(workspace.ErrorApprovalNotGodta, "the recorded answer to "+q.QuestionID+" is not godta", nil)
	}
	if q.Scope.ProjectID != string(project.ID) {
		return workspace.WorkError(workspace.ErrorApprovalPackageMissing, "question "+q.QuestionID+" belongs to another Project", nil)
	}
	dir, err := project.Data().Publications()
	if err != nil {
		return err
	}
	match, err := publication.Open(dir).ReviewHasChange(string(project.ID), q.PublicationKey, string(in.RepoID), in.ExpectedEpicOID)
	if err != nil {
		return workspace.WorkError(workspace.ErrorApprovalPackageMissing, err.Error(), err)
	}
	if !match {
		return workspace.WorkError(workspace.ErrorApprovalChangeMismatch, fmt.Sprintf("review %s contains no change for %s at %s", q.PublicationKey, in.RepoID, in.ExpectedEpicOID), nil)
	}
	return nil
}
