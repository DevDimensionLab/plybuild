package taskwork

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/gitworktree"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// InventoryFactFreshness separates a Git inventory entry from observations of
// its checkout. A missing/prunable directory can still have a known entry.
type InventoryFactFreshness struct {
	Inventory     string `json:"inventory"`
	Identity      string `json:"identity"`
	Clean         string `json:"clean"`
	BaseRelation  string `json:"base_relation"`
	LastCommitUTC string `json:"last_commit_utc"`
}
type InventoryWorktreeFacts struct {
	Entry          GitWorktreeInventoryEntry
	Clean          *bool
	Ahead, Behind  *int
	MergedIntoBase *bool
	LastCommitUTC  *string
	Freshness      InventoryFactFreshness
	Reasons        []string
}
type InventoryRepositoryFacts struct {
	Worktrees []InventoryWorktreeFacts
	Freshness string
	Reasons   []string
}
type WorktreeInventoryGit interface {
	// Standard inventory may call this concurrently for different repositories.
	ReadWorktreeInventory(workspace.RepoRecord, map[string]string, bool) (InventoryRepositoryFacts, error)
}

// ReadRegisteredWorktreeInventory is intentionally separate from readiness and
// integration observers. It tolerates incomplete checkouts, never fetches, and
// compares only the explicitly supplied local base OIDs. Only inspect reads
// each work tree (git status) and compares it with its base; that is what
// costs with many checkouts of a large repository.
func ReadRegisteredWorktreeInventory(d Dependencies, repo workspace.RepoRecord, bases map[string]string, inspect bool) (InventoryRepositoryFacts, error) {
	reader, ok := d.IntegrationGit.(WorktreeInventoryGit)
	if !ok {
		return InventoryRepositoryFacts{}, workspace.WorkError(workspace.ErrorWorkGitObservation, "read-only inventory observer is unavailable", nil)
	}
	return reader.ReadWorktreeInventory(repo, bases, inspect)
}

func (g *systemTaskIntegrationGit) inventoryRead(path string, args ...string) GitCommandOutcome {
	prefix := []string{"-c", "core.hooksPath=" + os.DevNull, "-c", "gc.auto=0", "-c", "maintenance.auto=false"}
	prefix = append(prefix, integrationGitPrefix(path)...)
	return g.run(append(prefix, args...), []string{"GIT_OPTIONAL_LOCKS=0"})
}
func (g *systemTaskIntegrationGit) ReadWorktreeInventory(repo workspace.RepoRecord, bases map[string]string, inspect bool) (InventoryRepositoryFacts, error) {
	out := InventoryRepositoryFacts{Worktrees: []InventoryWorktreeFacts{}, Freshness: "fresh", Reasons: []string{}}
	common, err := integrationLine(g.inventoryRead(repo.Locator, "rev-parse", "--path-format=absolute", "--git-common-dir"), "observe inventory repository")
	if err != nil {
		return out, err
	}
	actual, err := workspace.CanonicalDirectory(g.files, "", common, "inventory Git directory")
	if err != nil {
		return out, workspace.WorkError(workspace.ErrorWorkIdentityConflict, "registered repository Git identity differs", err)
	}
	// A repository without Epic or Task history has no recorded identity to
	// conflict with; the checkout its definition names supplies it.
	if repo.GitCommonDir == "" {
		repo.GitCommonDir = actual
	}
	if actual != repo.GitCommonDir {
		return out, workspace.WorkError(workspace.ErrorWorkIdentityConflict, "registered repository Git identity differs", nil)
	}
	before := g.inventoryRead(repo.Locator, "worktree", "list", "--porcelain", "-z")
	if before.Err != nil {
		return out, gitObservationError("read worktree inventory", repo.Locator, before)
	}
	entries, err := parseReadInventory(before.Stdout)
	if err != nil {
		return out, err
	}
	oids := make([]string, 0, len(entries))
	for _, entry := range entries {
		oids = append(oids, entry.OID)
	}
	times := g.inventoryCommitTimes(repo, oids)
	for _, entry := range entries {
		out.Worktrees = append(out.Worktrees, g.inventoryWorktree(repo, entry, bases[entry.Locator], inspect, times))
	}
	after := g.inventoryRead(repo.Locator, "worktree", "list", "--porcelain", "-z")
	if after.Err != nil || !bytes.Equal(before.Stdout, after.Stdout) {
		out.Freshness = "stale"
		out.Reasons = append(out.Reasons, "worktree_inventory_changed_during_read")
		for i := range out.Worktrees {
			out.Worktrees[i].Freshness.Inventory = "stale"
			out.Worktrees[i].Freshness.Identity = "stale"
			out.Worktrees[i].Freshness.Clean = "stale"
			out.Worktrees[i].Freshness.BaseRelation = "stale"
			out.Worktrees[i].Reasons = append(out.Worktrees[i].Reasons, "worktree_inventory_changed_during_read")
		}
	}
	return out, nil
}

func (g *systemTaskIntegrationGit) inventoryWorktree(repo workspace.RepoRecord, entry GitWorktreeInventoryEntry, base string, inspect bool, times map[string]string) InventoryWorktreeFacts {
	out := InventoryWorktreeFacts{Entry: entry, Freshness: InventoryFactFreshness{"fresh", "unknown", "unknown", "unknown", "unknown"}, Reasons: []string{}}
	physical, err := workspace.CanonicalDirectory(g.files, "", entry.Locator, "inventory worktree")
	if err != nil || physical != entry.Locator || entry.Bare {
		out.Reasons = append(out.Reasons, "worktree_checkout_unavailable")
	} else {
		identity := g.inventoryRead(entry.Locator, "rev-parse", "--path-format=absolute", "--git-common-dir", "--show-toplevel", "HEAD")
		parts := strings.Split(strings.TrimSuffix(string(identity.Stdout), "\n"), "\n")
		if identity.Err != nil || len(parts) != 3 || parts[0] != repo.GitCommonDir || parts[1] != entry.Locator || parts[2] != entry.OID {
			out.Reasons = append(out.Reasons, "worktree_identity_differs")
		} else {
			out.Freshness.Identity = "fresh"
		}
		if out.Freshness.Identity == "fresh" && inspect {
			status := g.inventoryRead(entry.Locator, "status", "--porcelain=v1", "-z", "--untracked-files=normal")
			if status.Err != nil {
				out.Reasons = append(out.Reasons, "worktree_status_unavailable")
			} else {
				clean := len(status.Stdout) == 0
				out.Clean = &clean
				out.Freshness.Clean = "fresh"
			}
		}
	}
	if validOIDText(entry.OID) {
		if value, ok := times[entry.OID]; ok {
			out.LastCommitUTC = &value
			out.Freshness.LastCommitUTC = "fresh"
		} else {
			out.Reasons = append(out.Reasons, "commit_time_unavailable")
		}
	}
	if inspect && base != "" && validOIDText(base) && validOIDText(entry.OID) {
		relation := g.inventoryRead(repo.Locator, "rev-list", "--left-right", "--count", "--end-of-options", base+"..."+entry.OID, "--")
		parts := strings.Fields(string(relation.Stdout))
		if relation.Err == nil && len(parts) == 2 {
			behind, e1 := strconv.Atoi(parts[0])
			ahead, e2 := strconv.Atoi(parts[1])
			if e1 == nil && e2 == nil && ahead >= 0 && behind >= 0 {
				merged := ahead == 0
				out.Ahead = &ahead
				out.Behind = &behind
				out.MergedIntoBase = &merged
				out.Freshness.BaseRelation = "fresh"
			}
		}
		if out.Ahead == nil {
			out.Reasons = append(out.Reasons, "base_relation_unavailable")
		}
	}
	return out
}

// Unlike the effect-oriented parser, this preserves a missing/prunable path;
// it makes no claim that the reported checkout exists or is a physical root.
func parseReadInventory(b []byte) ([]GitWorktreeInventoryEntry, error) {
	entries, err := gitworktree.ParseInventory(b)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if !filepath.IsAbs(entry.Locator) || filepath.Clean(entry.Locator) != entry.Locator || (!entry.Bare && !validOIDText(entry.OID)) || (!entry.Bare && !entry.Detached && !validFullBranchRef(entry.Ref)) {
			return nil, fmt.Errorf("invalid Git inventory record")
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Locator < entries[j].Locator })
	return entries, nil
}

// inventoryCommitTimes reads the commit time of every OID in one git log; a
// missing commit is skipped and leaves only its own row without a time.
func (g *systemTaskIntegrationGit) inventoryCommitTimes(repo workspace.RepoRecord, oids []string) map[string]string {
	times := map[string]string{}
	args := []string{"log", "--no-walk", "--ignore-missing", "--format=%H %cI"}
	seen := map[string]bool{}
	for _, oid := range oids {
		if validOIDText(oid) && !seen[oid] {
			seen[oid] = true
			args = append(args, oid)
		}
	}
	if len(seen) == 0 {
		return times
	}
	out := g.inventoryRead(repo.Locator, append(args, "--")...)
	if out.Err != nil {
		return times
	}
	for _, line := range strings.Split(string(out.Stdout), "\n") {
		oid, at, ok := strings.Cut(line, " ")
		if t, e := time.Parse(time.RFC3339, at); ok && seen[oid] && e == nil {
			times[oid] = t.UTC().Format(time.RFC3339)
		}
	}
	return times
}
