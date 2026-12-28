package delivery

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	RecipeFile = "ply-delivery.json"
	RecipeKind = "PlyDeliveryRecipe@1"
)

// Recipe is the repository's ply-delivery.json: argv lists run from the
// repository root. Without the file a delivery only integrates and pushes.
type Recipe struct {
	Kind            string   `json:"kind"`
	Install         []string `json:"install,omitempty"`
	InstalledCommit []string `json:"installed_commit,omitempty"`
	Check           []string `json:"check,omitempty"`
	CheckTimeout    string   `json:"check_timeout,omitempty"`
}

func (r Recipe) checkTimeout() time.Duration {
	limit, _ := time.ParseDuration(r.CheckTimeout)
	return limit
}

func readRecipe(dir string) (Recipe, error) {
	data, err := os.ReadFile(filepath.Join(dir, RecipeFile))
	if errors.Is(err, fs.ErrNotExist) {
		return Recipe{}, nil
	}
	if err != nil {
		return Recipe{}, fail(ClassRecipe, "read %s: %v", RecipeFile, err)
	}
	var r Recipe
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&r); err != nil {
		return Recipe{}, fail(ClassRecipe, "%s: %v", RecipeFile, err)
	}
	if r.Kind != RecipeKind {
		return Recipe{}, fail(ClassRecipe, "%s kind must be %s", RecipeFile, RecipeKind)
	}
	for name, argv := range map[string][]string{"install": r.Install, "installed_commit": r.InstalledCommit, "check": r.Check} {
		for _, arg := range argv {
			if arg == "" {
				return Recipe{}, fail(ClassRecipe, "%s %s has an empty argument", RecipeFile, name)
			}
		}
	}
	if (len(r.Install) == 0) != (len(r.InstalledCommit) == 0) {
		return Recipe{}, fail(ClassRecipe, "%s needs install and installed_commit together", RecipeFile)
	}
	if r.CheckTimeout != "" {
		if len(r.Check) == 0 {
			return Recipe{}, fail(ClassRecipe, "%s has check_timeout without check", RecipeFile)
		}
		if limit, err := time.ParseDuration(r.CheckTimeout); err != nil || limit < time.Second {
			return Recipe{}, fail(ClassRecipe, "%s check_timeout must be a duration of at least one second, such as 20m", RecipeFile)
		}
	}
	return r, nil
}

// step runs one recipe command in dir with the delivery's environment. Its
// output goes to log; installed_commit's stdout is returned instead.
type step struct {
	dir string
	env []string
	log io.Writer
}

func (s step) run(argv []string) error {
	c := exec.Command(argv[0], argv[1:]...)
	c.Dir, c.Env, c.Stdout, c.Stderr = s.dir, append(os.Environ(), s.env...), s.log, s.log
	return c.Run()
}

func (s step) output(argv []string) (string, error) {
	var out bytes.Buffer
	c := exec.Command(argv[0], argv[1:]...)
	c.Dir, c.Env, c.Stdout, c.Stderr = s.dir, append(os.Environ(), s.env...), &out, s.log
	err := c.Run()
	return strings.TrimSpace(out.String()), err
}
