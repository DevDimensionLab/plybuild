package workflownotification

import (
	"os"
	"path/filepath"
)

const defaultRouteName = "ply-log"
const localTransport = "local"

type resolvedRoute struct {
	Route
	path, sha string
}

func notificationHome() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", localError(err)
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil || !validPath(home) {
		return "", invalid()
	}
	return home, nil
}

func notificationConfigDir(home string) string {
	return filepath.Join(home, ".config", "ply", "notifications", defaultRouteName)
}

func notificationStateRoot(home string) string {
	return filepath.Join(home, ".local", "state", "ply", "agent-notifications", defaultRouteName)
}

func resolveStore() (resolvedRoute, *database, error) {
	var resolved resolvedRoute
	home, err := notificationHome()
	if err != nil {
		return resolved, nil, err
	}
	resolved.path = filepath.Join(notificationConfigDir(home), "route.json")
	resolved.Route = Route{Kind: "ply.workflow.notification-route", SchemaVersion: 1, Name: defaultRouteName, Transport: localTransport,
		StateRoot: notificationStateRoot(home)}
	resolved.sha = digestValue(resolved.Route)
	db, err := loadDatabase(resolved.Route)
	if err != nil {
		return resolved, nil, err
	}
	if db != nil {
		if db.RouteSHA == resolved.sha {
			return resolved, db, nil
		}
		for _, record := range db.Records {
			if record.Route.StateRoot == resolved.StateRoot {
				resolved.Route, resolved.sha = record.Route, db.RouteSHA
				return resolved, db, nil
			}
		}
		return resolved, nil, conflict("state_changed", "The notification store binding could not be read.")
	}
	legacy, err := readRoute(resolved.path)
	if err == nil && legacy.Name == defaultRouteName && legacy.StateRoot == resolved.StateRoot {
		return legacy, nil, nil
	}
	return resolved, nil, nil
}

func readRoute(path string) (resolvedRoute, error) {
	raw, err := readFile(path, 16<<10, false)
	if err != nil {
		return resolvedRoute{}, err
	}
	route, err := parseRoute(raw, "")
	return resolvedRoute{Route: route, path: path, sha: Digest(raw)}, err
}

func (r Route) view(sha string) RouteView {
	verification := "claimed"
	if r.Transport == localTransport {
		verification = "not_configured"
	}
	return RouteView{r.Name, r.ChannelLabel, verification, sha}
}

// An unconfigured installation can lack the entire default directory tree.
// Preview and readers only inspect it. Apply creates missing physical parents.
func (r Route) openState() (*os.File, error) {
	dir, err := walkDirectory(filepath.Dir(r.StateRoot), false)
	if err != nil {
		return nil, err
	}
	if err := dir.Close(); err != nil {
		return nil, err
	}
	return stateDirectory(r.StateRoot, false)
}
