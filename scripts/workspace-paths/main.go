package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/clirelease"
	"github.com/devdimensionlab/plybuild/internal/privatestore"
	"github.com/devdimensionlab/plybuild/internal/taskjournal"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"gopkg.in/yaml.v3"
)

type migration struct {
	root, old, candidate, id string
	changedTaskState         map[string]bool
	referencedNative         map[nativeTarget]bool
	retained                 map[string]retainedJournal
	files                    []change
	ids                      []string
	blockers                 []string
	counts                   map[string][2]int
}

func hash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func digest(v any) (string, error) {
	b, err := taskjournal.Canonical(v)
	return hash(b), err
}

func physical(path string) (string, error) {
	p, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	actual, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	if actual != p {
		return "", fmt.Errorf("%s is not physical", p)
	}
	return p, nil
}

func (m *migration) readCLI(binary string, value any, args ...string) error {
	cmd := exec.Command(binary, append(args, "--format", "json")...)
	cmd.Dir = m.root
	cmd.Env = append(os.Environ(), "PLY_WORKSPACE_CEILING="+m.root)
	b, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return fmt.Errorf("%s %s: %w: %s", binary, strings.Join(args, " "), err, strings.TrimSpace(string(exit.Stderr)))
		}
		return fmt.Errorf("%s %s: %w", binary, strings.Join(args, " "), err)
	}
	return json.Unmarshal(b, value)
}

func entries(dir string) ([]os.DirEntry, error) {
	root, err := privatestore.OpenPhysicalDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer root.Close()
	return fs.ReadDir(root.FS(), ".")
}

func (m *migration) inspect(kind, name string, check func() error) {
	before := len(m.blockers)
	if err := check(); err != nil {
		m.blockers = append(m.blockers, fmt.Sprintf("%s %s: %v", kind, name, err))
	}
	if m.counts == nil {
		m.counts = make(map[string][2]int)
	}
	count := m.counts[kind]
	if len(m.blockers) > before {
		count[1]++
	} else {
		count[0]++
	}
	m.counts[kind] = count
}

func (m *migration) scan(includeJournals bool) error {
	var inventory struct {
		Tasks []struct {
			ID      string `json:"task_id"`
			Project string `json:"project_id"`
		}
	}
	// The format 11 reader validates both the active and archived registries
	// and their immutable evidence, even for a Project with no Tasks.
	if err := m.readCLI(m.old, &inventory, "workspace", "task", "list", "--all"); err != nil {
		return err
	}
	marker, err := load(workspace.MarkerPath(m.root))
	if err != nil {
		return err
	}
	var original struct {
		Format int    `yaml:"format_version"`
		Root   string `yaml:"root"`
	}
	dec := yaml.NewDecoder(bytes.NewReader(marker.Before))
	dec.KnownFields(true)
	if err := dec.Decode(&original); err != nil {
		return err
	}
	if original.Format != 1 || original.Root != m.root || dec.Decode(new(any)) != io.EOF {
		return errors.New("expected the original format 1 marker at its registered root")
	}
	id, err := digest([]string{m.root, "sha256:" + hash(marker.Before)})
	if err != nil {
		return err
	}
	m.id = "ws_" + id
	m.ids = append(m.ids, "workspace "+m.id)
	marker.After, err = yaml.Marshal(workspace.Marker{FormatVersion: workspace.FormatVersion, ID: m.id})
	if err != nil {
		return err
	}
	works, err := workspace.DefinedWork(m.root)
	if err != nil {
		return err
	}
	for _, work := range works {
		if err := m.registries(work); err != nil {
			return err
		}
		if err := m.questions(work); err != nil {
			return err
		}
		if !includeJournals {
			continue
		}
		known := map[string]bool{}
		for _, t := range inventory.Tasks {
			if t.Project != string(work.Project) {
				continue
			}
			known[t.ID] = true
			m.ids = append(m.ids, "task "+t.Project+"/"+t.ID)
			dir := filepath.Join(taskjournal.JournalDir(work), t.ID)
			if _, err := os.Lstat(dir); !os.IsNotExist(err) {
				m.inspect("journal", t.ID, func() error { return m.journal(work, t.ID) })
			}
		}
		dirs, err := entries(taskjournal.JournalDir(work))
		if err != nil {
			return err
		}
		for _, dir := range dirs {
			if !known[dir.Name()] {
				m.blockers = append(m.blockers, fmt.Sprintf("journal for unregistered Task %s under %s", dir.Name(), work.Dir))
			}
		}
	}
	m.files = append(m.files, marker)
	sort.Strings(m.ids)
	return nil
}

func (m *migration) checkBlockers() error {
	for _, msg := range m.blockers {
		fmt.Fprintln(os.Stderr, msg)
	}
	if len(m.blockers) > 0 {
		return fmt.Errorf("conversion blocked by %d findings", len(m.blockers))
	}
	return nil
}

func installedCandidate(candidate string) (string, error) {
	receipt, err := clirelease.ReadRegular(candidate+".install.json", 64<<10)
	if err != nil {
		return "", err
	}
	var r clirelease.Receipt
	if err := clirelease.DecodeStrict(receipt, &r); err != nil {
		return "", err
	}
	if r.Kind != "PlyInstallReceipt@1" || r.SchemaVersion != 1 || r.State != "installed" || r.Destination != candidate {
		return "", fmt.Errorf("installed receipt does not identify %s as its active destination", candidate)
	}
	binary, err := load(r.Destination)
	if err != nil {
		return "", err
	}
	if clirelease.Digest(binary.Before) != r.Manifest.SHA256 {
		return "", fmt.Errorf("installed binary differs from receipt for %s", r.Destination)
	}
	return r.Destination, nil
}

func run() error {
	var root, old, candidate, backup, restore string
	var apply bool
	flag.StringVar(&root, "workspace", "", "physical workspace root")
	flag.StringVar(&old, "old-ply", "", "format 11 Ply executable")
	flag.StringVar(&candidate, "candidate", "", "format 12 Ply executable")
	flag.StringVar(&backup, "backup-parent", "", "existing physical directory for the verified backup")
	flag.BoolVar(&apply, "apply", false, "write the conversion after verifying the backup")
	flag.StringVar(&restore, "restore", "", "restore workspace data from the verified backup directory")
	flag.Parse()
	if restore != "" {
		if flag.NFlag() != 1 || flag.NArg() != 0 {
			return errors.New("use --restore BACKUP without conversion flags")
		}
		return restoreBackup(restore)
	}
	if root == "" || old == "" || candidate == "" || flag.NArg() != 0 || apply != (backup != "") {
		return errors.New("use --workspace ROOT --old-ply BIN --candidate BIN [--apply --backup-parent DIR]")
	}
	root, err := physical(root)
	if err != nil {
		return err
	}
	old, err = filepath.Abs(old)
	if err != nil {
		return err
	}
	candidate, err = filepath.Abs(candidate)
	if err != nil {
		return err
	}
	m := migration{changedTaskState: map[string]bool{}, root: root, old: old, candidate: candidate}
	for _, ex := range []struct {
		bin    string
		format int
	}{{old, 11}, {candidate, 12}} {
		var version struct {
			Formats []int `json:"registry_formats"`
		}
		if err := m.readCLI(ex.bin, &version, "version"); err != nil {
			return err
		}
		if !slices.Equal(version.Formats, []int{ex.format}) {
			return fmt.Errorf("%s must declare registry format %d", ex.bin, ex.format)
		}
	}
	if apply {
		installed, err := installedCandidate(candidate)
		if err != nil {
			return err
		}
		m.candidate = installed
		backup, err = physical(backup)
		if err != nil {
			return err
		}
		if err := drained(m.candidate); err != nil {
			return err
		}
		preflight := migration{root: root, old: old, changedTaskState: map[string]bool{}}
		if err := preflight.scan(false); err != nil {
			return err
		}
		if err := preflight.checkBlockers(); err != nil {
			return err
		}
		unlock, err := m.lockStores()
		if err != nil {
			return err
		}
		defer unlock()
	}
	if err := m.scan(true); err != nil {
		return err
	}
	for _, kind := range []string{"registry", "question", "journal"} {
		n := m.counts[kind]
		if kind == "journal" {
			fmt.Printf("journal: %d eligible, %d blocked, %d retained unchanged\n", n[0]-len(m.retained), n[1], len(m.retained))
		} else {
			fmt.Printf("%s: %d eligible, %d blocked\n", kind, n[0], n[1])
		}
	}
	var retained []string
	for id, r := range m.retained {
		retained = append(retained, fmt.Sprintf("retained journal %s: %s", id, r.reason))
	}
	sort.Strings(retained)
	for _, line := range retained {
		fmt.Println(line)
	}
	for _, id := range m.ids {
		fmt.Println("before", id)
	}
	if err := m.checkBlockers(); err != nil {
		return err
	}
	if !apply {
		fmt.Printf("preview: %d files, workspace %s\n", len(m.files), m.id)
		return nil
	}
	return m.apply(backup)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
