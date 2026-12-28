package taskwork

import (
	"fmt"

	"github.com/devdimensionlab/plybuild/internal/deliveryid"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func EpicIDDelivered(projects []workspace.ProjectRecord, id EpicID) (bool, error) {
	for _, project := range projects {
		dir, err := project.Data().Deliveries()
		if err != nil {
			return false, err
		}
		if delivered, err := deliveryid.Delivered(dir, string(id)); delivered || err != nil {
			return delivered, err
		}
	}
	return false, nil
}

func refuseDeliveredEpicID(projects []workspace.ProjectRecord, id EpicID) error {
	delivered, err := EpicIDDelivered(projects, id)
	if err != nil {
		return workspace.WorkError(workspace.ErrorWorkIO, "read the deliveries", err)
	}
	if delivered {
		return workspace.WorkError(workspace.ErrorWorkIdentityConflict, fmt.Sprintf("Epic ID %s was delivered before; select a new ID", id), nil)
	}
	return nil
}
