package cmd

import (
	"errors"
	"slices"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/delivery"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/publication"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func publishWithDeliveries(s publication.Store, project workspace.ProjectRecord, request publication.Request) (publication.View, error) {
	dir, err := project.Data().Deliveries()
	if err != nil {
		return publication.View{}, err
	}
	return s.PublishWithCommit(request, func(commit func() error) error {
		keys, _, err := s.ReviewLinks(request.Project)
		if err != nil {
			return err
		}
		for _, id := range request.Deliveries {
			if key, linked := keys[id]; linked {
				return delivery.PublicationConflict(id, key)
			}
		}
		return delivery.WithUnlinkedDeliveries(dir, request.Project, request.Deliveries, commit)
	})
}

func checkPublicationBacklogItems(project workspace.ProjectRecord, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	if err := humaninput.CheckBacklogItemIDs(ids); err != nil {
		return err
	}
	dir, err := project.Data().Backlog()
	if err != nil {
		return err
	}
	archive, err := project.Data().BacklogArchive()
	if err != nil {
		return err
	}
	items := backlog.Open(dir)
	archived := backlog.OpenArchive(archive, project.Wrapper)
	for _, id := range ids {
		_, err := items.Read(id)
		if e, ok := errors.AsType[*backlog.Error](err); ok && e.Class == backlog.ClassItemNotFound {
			_, _, err = archived.FindItem(id)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func addApprovedDeliveries(project workspace.ProjectRecord, views []publication.View) error {
	if !slices.ContainsFunc(views, func(v publication.View) bool { return v.Category == publication.ReviewCategory }) {
		return nil
	}
	idsByKey, err := approvedDeliveriesByKey(project)
	if err != nil {
		return err
	}
	for i := range views {
		v := &views[i]
		if v.Category == publication.ReviewCategory {
			v.Deliveries = append(v.Deliveries, idsByKey[publication.ReviewKey(v.Run)]...)
			slices.Sort(v.Deliveries)
			v.Deliveries = slices.Compact(v.Deliveries)
		}
	}
	return nil
}

func approvedDeliveriesByKey(project workspace.ProjectRecord) (map[string][]string, error) {
	dir, err := project.Data().Deliveries()
	if err != nil {
		return nil, err
	}
	records, err := delivery.List(dir)
	if err != nil {
		return nil, err
	}
	idsByKey := make(map[string][]string)
	for _, rec := range records {
		if rec.ProjectID == string(project.ID) && rec.PublicationKey != nil {
			idsByKey[*rec.PublicationKey] = append(idsByKey[*rec.PublicationKey], rec.ID)
		}
	}
	return idsByKey, nil
}

func writePublicationLinks(out *strings.Builder, v publication.View) {
	writeField(out, "", "deliveries", strings.Join(v.Deliveries, ", "))
	writeField(out, "", "backlog_items", strings.Join(v.BacklogItems, ", "))
}
