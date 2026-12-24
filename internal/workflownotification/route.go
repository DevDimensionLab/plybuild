package workflownotification

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/devdimensionlab/plybuild/internal/adapter/filesystem"
)

const defaultRouteName = "ply-log"
const localTransport = "local"

type resolvedRoute struct {
	Route
	path, sha string
	raw       []byte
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

func resolveRoute(d Dependencies, requested string) (resolvedRoute, error) {
	var resolved resolvedRoute
	var home string
	var err error
	if requested == "" {
		home, err = notificationHome()
		resolved.path = filepath.Join(notificationConfigDir(home), "route.json")
	} else {
		resolved.path, err = filesystem.Abs(d.Getwd, requested)
	}
	if err != nil {
		return resolved, invalid()
	}
	raw, err := readFile(resolved.path, 16<<10, false)
	if requested == "" && errors.Is(err, os.ErrNotExist) {
		resolved.Route = Route{Kind: "ply.workflow.notification-route", SchemaVersion: 1, Name: defaultRouteName, Transport: localTransport,
			StateRoot: notificationStateRoot(home)}
		resolved.sha = digestValue(resolved.Route)
		return resolved, nil
	}
	if err != nil {
		return resolved, sourceError(err, false, false)
	}
	resolved.raw = raw
	resolved.Route, err = parseRoute(raw, "")
	resolved.sha = Digest(raw)
	return resolved, err
}

func (r resolvedRoute) validateCredential(secret string) error {
	if !credential(secret) {
		return fail(2, "invalid_credential", "The named webhook credential is missing or invalid.")
	}
	_, err := parseRoute(r.raw, secret)
	return err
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
func (r Route) openState(create bool) (*os.File, error) {
	if r.Transport == localTransport {
		dir, err := walkDirectory(filepath.Dir(r.StateRoot), create)
		if err != nil {
			return nil, err
		}
		if err := dir.Close(); err != nil {
			return nil, err
		}
	}
	return stateDirectory(r.StateRoot, create)
}
