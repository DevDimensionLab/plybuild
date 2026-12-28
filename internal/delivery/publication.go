package delivery

import (
	"slices"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/deliveryid"
)

func WithUnlinkedDeliveries(dir, project string, ids []string, publish func() error) error {
	seen := make(map[string]bool, len(ids))
	repos := make(map[string]bool)
	for _, id := range ids {
		if !deliveryid.Valid(id) {
			return fail(ClassInvalidArguments, "%q is not a delivery ID (<epic>.<repo>)", id)
		}
		if seen[id] {
			return fail(ClassInvalidArguments, "delivery %s was given more than once", id)
		}
		seen[id] = true
		_, repo, _ := strings.Cut(id, ".")
		repos[repo] = true
	}
	var sortedRepos []string
	for repo := range repos {
		sortedRepos = append(sortedRepos, repo)
	}
	slices.Sort(sortedRepos)
	for _, repo := range sortedRepos {
		unlock, err := lock(dir, repo)
		if err != nil {
			return err
		}
		defer unlock()
	}
	for _, id := range ids {
		rec, err := Load(dir, id)
		if err != nil {
			return err
		}
		if rec.ProjectID != project {
			return fail(ClassNotFound, "delivery %s is not recorded in project %s", id, project)
		}
		if rec.PublicationKey != nil {
			return PublicationConflict(id, *rec.PublicationKey)
		}
		if rec.Status == StatusInstallFailed {
			return fail(ClassState, "delivery %s has a failed installation; complete the delivery before publishing its review", id)
		}
	}
	return publish()
}

func PublicationConflict(id, key string) error {
	return fail(ClassConflict, "delivery %s is already linked to %s", id, key)
}
