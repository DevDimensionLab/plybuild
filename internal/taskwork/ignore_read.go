package taskwork

import "github.com/devdimensionlab/plybuild/internal/workspace"

type IgnoreGit interface {
	CheckIgnored(locator, path string) (bool, error)
}

// ReadIgnored reports whether Git ignores path in the work tree at locator,
// as git check-ignore decides it: .gitignore files, info/exclude and
// core.excludesFile.
func ReadIgnored(d Dependencies, locator, path string) (bool, error) {
	reader, ok := d.IntegrationGit.(IgnoreGit)
	if !ok {
		return false, workspace.WorkError(workspace.ErrorWorkGitObservation, "ignore rules cannot be read", nil)
	}
	return reader.CheckIgnored(locator, path)
}

func (g *systemTaskIntegrationGit) CheckIgnored(locator, path string) (bool, error) {
	read := g.inventoryRead(locator, "check-ignore", "-q", "--", path)
	if read.Err == nil {
		return true, nil
	}
	// check-ignore exits 1 when the path is not ignored.
	if read.Exit == 1 {
		return false, nil
	}
	return false, gitObservationError("check ignore of "+path, locator, read)
}
