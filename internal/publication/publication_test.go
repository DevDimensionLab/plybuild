package publication

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/filelock"
)

func reviewSource(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"diagram.svg", "shot.PNG", "clip.mp4", "poster.png", "picture.jpg", "sub/nested.svg"} {
		target := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestPublishRejectsInvalidReviewBeforeCreatingStore(t *testing.T) {
	const manifest = `{"format_version":2,"title":"Review"}`
	tests := []struct {
		name, manifest, slides, detail string
	}{
		{name: "missing manifest", detail: "review.json is required for --category review"},
		{name: "invalid JSON", manifest: `{"title":`, detail: "review.json must contain a valid JSON object"},
		{name: "null manifest", manifest: "null", detail: "review.json must contain a valid JSON object"},
		{name: "blank title", manifest: `{"format_version":2,"title":"  "}`, detail: "review.json title must be a non-empty string"},
		{name: "missing version", manifest: `{"title":"Review"}`, detail: "review.json format_version must be the number 2"},
		{name: "wrong version", manifest: `{"format_version":1,"title":"Review"}`, detail: "review.json format_version must be the number 2"},
		{name: "quoted version", manifest: `{"format_version":"2","title":"Review"}`, detail: "review.json format_version must be the number 2"},
		{name: "images object", manifest: `{"format_version":2,"title":"Review","images":{}}`, detail: "review.json images must be a list of strings"},
		{name: "null images", manifest: `{"format_version":2,"title":"Review","images":null}`, detail: "review.json images must be a list of strings"},
		{name: "null image", manifest: `{"format_version":2,"title":"Review","images":[null]}`, detail: "review.json images must be a list of strings"},
		{name: "number image", manifest: `{"format_version":2,"title":"Review","images":[2]}`, detail: "review.json images must be a list of strings"},
		{name: "missing image", manifest: `{"format_version":2,"title":"Review","images":["absent.svg"]}`, detail: `review.json image names "absent.svg", which must be a file at the root of the package`},
		{name: "nested image", manifest: `{"format_version":2,"title":"Review","images":["sub/nested.svg"]}`, detail: `review.json image names "sub/nested.svg", which must be a file at the root of the package`},
		{name: "unsupported image", manifest: `{"format_version":2,"title":"Review","images":["picture.jpg"]}`, detail: `review.json image names "picture.jpg", which must have a .png or .svg extension`},
		{name: "missing video", manifest: `{"format_version":2,"title":"Review","video":"absent.mp4"}`, detail: `review.json video names "absent.mp4", which must be a file at the root of the package`},
		{name: "missing poster", manifest: `{"format_version":2,"title":"Review","poster":"absent.png"}`, detail: `review.json poster names "absent.png", which must be a file at the root of the package`},
		{name: "invalid poster", manifest: `{"format_version":2,"title":"Review","poster":true}`, detail: "review.json poster must be a file name"},
		{name: "density list", manifest: `{"format_version":2,"title":"Review","images":["shot.PNG"],"image_density":[3]}`, detail: "review.json image_density must be an object from image file name to 1, 2 or 3"},
		{name: "density null", manifest: `{"format_version":2,"title":"Review","images":["shot.PNG"],"image_density":null}`, detail: "review.json image_density must be an object from image file name to 1, 2 or 3"},
		{name: "density unlisted image", manifest: `{"format_version":2,"title":"Review","images":["shot.PNG"],"image_density":{"poster.png":2}}`, detail: `review.json image_density names "poster.png", which is not listed in images`},
		{name: "density svg", manifest: `{"format_version":2,"title":"Review","images":["diagram.svg"],"image_density":{"diagram.svg":2}}`, detail: `review.json image_density names "diagram.svg", which is an .svg and has no density`},
		{name: "density zero", manifest: `{"format_version":2,"title":"Review","images":["shot.PNG"],"image_density":{"shot.PNG":0}}`, detail: `review.json image_density for "shot.PNG" must be the integer 1, 2 or 3`},
		{name: "density four", manifest: `{"format_version":2,"title":"Review","images":["shot.PNG"],"image_density":{"shot.PNG":4}}`, detail: `review.json image_density for "shot.PNG" must be the integer 1, 2 or 3`},
		{name: "density fractional", manifest: `{"format_version":2,"title":"Review","images":["shot.PNG"],"image_density":{"shot.PNG":2.5}}`, detail: `review.json image_density for "shot.PNG" must be the integer 1, 2 or 3`},
		{name: "density string", manifest: `{"format_version":2,"title":"Review","images":["shot.PNG"],"image_density":{"shot.PNG":"2"}}`, detail: `review.json image_density for "shot.PNG" must be the integer 1, 2 or 3`},
		{name: "unlisted slide image", manifest: manifest, slides: "![Diagram](diagram.svg)", detail: `"slides.md" references image "diagram.svg", which is not listed in review.json images`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := reviewSource(t)
			if err := os.WriteFile(filepath.Join(dir, "slides.md"), []byte(tt.slides), 0o644); err != nil {
				t.Fatal(err)
			}
			if tt.manifest != "" {
				if err := os.WriteFile(filepath.Join(dir, "review.json"), []byte(tt.manifest), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			root := filepath.Join(t.TempDir(), "publications")
			run, err := Open(root).Publish(Request{Project: "a", Category: "review", Dir: dir, Entry: "slides.md", Title: "Review"})
			if err == nil || err.Error() != ClassInvalidArguments+": "+tt.detail || run.Run != "" {
				t.Errorf("publish run = %q, error = %v, want %q", run.Run, err, tt.detail)
			}
			if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("refusal created the publication store or it cannot be checked: %v", err)
			}
		})
	}
}

func TestReviewIsProtectedByThePublicationLockWhileLinkingAQuestion(t *testing.T) {
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "review.json"), []byte(`{"format_version":2,"title":"Review"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	checkLock := func() {
		t.Helper()
		lock, err := filelock.Acquire(filepath.Join(root, lockName), filelock.Options{Nonblocking: true})
		if err == nil {
			_ = lock.Release()
		}
		if !errors.Is(err, filelock.ErrBusy) {
			t.Fatalf("publication lock while linking review: got %v, want busy", err)
		}
	}
	var linkedRun string
	store := Open(root).WithReviewStored(func(review View) {
		if _, err := os.Stat(filepath.Join(review.Path, "review.json")); err != nil {
			t.Fatal(err)
		}
		checkLock()
		linkedRun = review.Run
	})
	run, err := store.Publish(Request{Project: "a", Category: ReviewCategory, Dir: source, Entry: "review.json", Title: "Review"})
	if err != nil || linkedRun == "" || linkedRun != run.Run {
		t.Fatalf("published %q, linked %q: %v", run.Run, linkedRun, err)
	}
	called := false
	err = store.WithReview("a", ReviewKey(run.Run), func(View) error {
		checkLock()
		called = true
		return nil
	})
	if err != nil || !called {
		t.Fatalf("link existing review: called %t, %v", called, err)
	}
}

func TestPublishStoresReviewWithMedia(t *testing.T) {
	dir := reviewSource(t)
	files := map[string]string{
		"slides.md":   "# Review\n\n![Diagram](diagram.svg)\n\n![Shot](shot.PNG)\n\n```md\n![Example](unlisted.svg)\n```\n\n![Reference][ref]\n\n[ref]: unlisted.svg\n",
		"review.json": `{"format_version":2,"title":"Review","images":["diagram.svg","shot.PNG"],"video":"clip.mp4","poster":"poster.png"}`,
	}
	files["clip.mp4"] = string(mp4Header(0, 1000, 6000))
	for name, contents := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := Open(filepath.Join(t.TempDir(), "publications"))
	run, err := s.Publish(Request{Project: "a", Category: "review", Dir: dir, Entry: "slides.md", Title: "Review"})
	if err != nil || run.Run == "" {
		t.Fatalf("publish run = %q, error = %v", run.Run, err)
	}
	for _, name := range []string{"slides.md", "review.json", "diagram.svg", "shot.PNG", "clip.mp4", "poster.png"} {
		want, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(run.Path, name))
		if err != nil || string(got) != string(want) {
			t.Errorf("stored %s = %q, %v, want %q", name, got, err, want)
		}
	}
}

func TestPublishRejectsEpicChangesWhenReviewAlreadyNamesChanges(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "review.json"), []byte(`{"format_version":2,"title":"Review","changes":null}`), 0o600); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "publications")
	run, err := Open(root).Publish(Request{
		Project: "a", Category: ReviewCategory, Dir: dir, Entry: "review.json", Title: "Review",
		ReviewChanges: []ReviewChange{{Repo: "a-app"}},
	})
	if err == nil || err.Error() != ClassInvalidArguments+": review.json changes cannot be combined with --epic" || run.Run != "" {
		t.Fatalf("publish run = %q, error = %v", run.Run, err)
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refusal created the publication store or it cannot be checked: %v", err)
	}
}

func TestPublishStoresOtherCategoryWithoutReviewManifest(t *testing.T) {
	dir := t.TempDir()
	const contents = "![Diagram](diagram.svg)"
	if err := os.WriteFile(filepath.Join(dir, "entry.md"), []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	s := Open(filepath.Join(t.TempDir(), "publications"))
	run, err := s.Publish(Request{Project: "a", Category: "code-map", Dir: dir, Entry: "entry.md", Title: "Map"})
	if err != nil || run.Run == "" {
		t.Fatalf("publish run = %q, error = %v", run.Run, err)
	}
	got, err := os.ReadFile(filepath.Join(run.Path, "entry.md"))
	if err != nil || string(got) != contents {
		t.Errorf("stored entry = %q, %v, want %q", got, err, contents)
	}
}

func TestPublishStoresReviewImageDensityUnchanged(t *testing.T) {
	dir := reviewSource(t)
	manifest := `{"format_version":2,"title":"Review","images":["diagram.svg","shot.PNG","poster.png"],"image_density":{"shot.PNG":3,"poster.png":2}}`
	for name, contents := range map[string]string{"slides.md": "# Review", "review.json": manifest} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run, err := Open(filepath.Join(t.TempDir(), "publications")).Publish(Request{Project: "a", Category: "review", Dir: dir, Entry: "slides.md", Title: "Review"})
	if err != nil || run.Run == "" {
		t.Fatalf("publish run = %q, error = %v", run.Run, err)
	}
	got, err := os.ReadFile(filepath.Join(run.Path, "review.json"))
	if err != nil || string(got) != manifest {
		t.Errorf("stored review.json = %q, %v, want %q", got, err, manifest)
	}
}

func TestReviewRunReadsOnlyThePackageItsKeyNames(t *testing.T) {
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "review.json"), []byte(`{"format_version":2,"title":"Review"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	store := Open(t.TempDir())
	wanted, err := store.Publish(Request{Project: "a", Repo: "code", Category: ReviewCategory, Dir: source, Entry: "review.json", Title: "Review"})
	if err != nil {
		t.Fatal(err)
	}
	broken, err := store.Publish(Request{Project: "a", Category: ReviewCategory, Agent: "plan", Dir: source, Entry: "review.json", Title: "Review"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(broken.Path, metadataName), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := store.ReviewRun("a", ReviewKey(wanted.Run))
	if err != nil || got == nil || got.Run != wanted.Run || got.Repo != "code" || got.Agent != "" || got.Project != "a" {
		t.Fatalf("ReviewRun = %+v, %v; want %s", got, err, wanted.Run)
	}
	if got, err := store.ReviewRun("other", ReviewKey(wanted.Run)); err != nil || got != nil {
		t.Fatalf("ReviewRun in another project = %+v, %v", got, err)
	}
	if got, err := store.ReviewRun("a", "review/20991231t000000000z-00000000"); err != nil || got != nil {
		t.Fatalf("ReviewRun of an absent package = %+v, %v", got, err)
	}
	if got, err := store.ReviewRun("a", ReviewKey(broken.Run)); err == nil {
		t.Fatalf("ReviewRun of a broken package = %+v", got)
	}
}
