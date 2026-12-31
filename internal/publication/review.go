package publication

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gomarkdown/markdown"
	"github.com/gomarkdown/markdown/ast"
	"github.com/gomarkdown/markdown/parser"
)

const (
	ReviewCategory = "review"
	reviewManifest = "review.json"
)

// ReviewKey links a review run to a human-input question.
func ReviewKey(run string) string {
	return ReviewCategory + "/" + strings.ToLower(run)
}

type ReviewChange struct {
	Repo   string `json:"repo"`
	Branch string `json:"branch"`
	Base   string `json:"base"`
	Head   string `json:"head"`
	Files  int    `json:"files"`
}

func prepareReview(r Request, files []sourceFile) error {
	if !containsFile(files, reviewManifest) {
		return invalid(reviewManifest + " is required for --category review")
	}
	raw, err := os.ReadFile(filepath.Join(r.Dir, reviewManifest))
	if err != nil {
		return ioError("read "+reviewManifest, err)
	}
	if err := validateReview(r, files, raw); err != nil {
		return err
	}
	var manifest map[string]json.RawMessage
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return invalid(reviewManifest + " must contain a valid JSON object")
	}
	if _, found := manifest[slideLinesField]; found {
		return invalid(reviewManifest + " slide_lines is written by Ply; leave it out")
	}
	source := reviewSlideFile(r.Entry, func(name string) bool { return containsFile(files, name) })
	text, err := os.ReadFile(filepath.Join(r.Dir, filepath.FromSlash(source)))
	if err != nil {
		return ioError(fmt.Sprintf("read %q", source), err)
	}
	slides := splitSlides(text)
	links, linked := manifest[optionSlidesField]
	if !linked && r.FirstSlideOption != "" && len(slides) > 0 {
		if links, err = json.Marshal(map[string][]int{r.FirstSlideOption: {1}}); err != nil {
			return ioError("encode "+reviewManifest, err)
		}
		manifest[optionSlidesField], linked = links, true
	}
	if r.ReviewChanges != nil {
		if err := addReviewChanges(manifest, r.ReviewChanges); err != nil {
			return err
		}
	} else if !linked {
		return nil
	}
	updated, err := encodeReview(manifest, linked, slides)
	if err != nil {
		return err
	}
	if linked && source == reviewManifest {
		// The reader shows the manifest as Ply stores it.
		slides = splitSlides(updated)
		if updated, err = encodeReview(manifest, linked, slides); err != nil {
			return err
		}
	}
	if linked {
		if err := checkOptionSlides(links, source, len(slides), r.QuestionOptions, r.QuestionOptions != nil); err != nil {
			return err
		}
	}
	for i := range files {
		if files[i].name == reviewManifest {
			files[i].contents = updated
			break
		}
	}
	return nil
}

func encodeReview(manifest map[string]json.RawMessage, linked bool, slides []slideLines) ([]byte, error) {
	if linked {
		lines, err := json.Marshal(slides)
		if err != nil {
			return nil, ioError("encode "+reviewManifest, err)
		}
		manifest[slideLinesField] = lines
	}
	updated, err := json.Marshal(manifest)
	if err != nil {
		return nil, ioError("encode "+reviewManifest, err)
	}
	return append(updated, '\n'), nil
}

func addReviewChanges(manifest map[string]json.RawMessage, rows []ReviewChange) error {
	for field := range manifest {
		if strings.EqualFold(field, "changes") {
			return invalid(reviewManifest + " changes cannot be combined with --epic")
		}
	}
	changes, err := json.Marshal(rows)
	if err != nil {
		return ioError("encode review changes", err)
	}
	manifest["changes"] = changes
	return nil
}

func validateReview(r Request, files []sourceFile, raw []byte) error {
	var manifest *struct {
		Title, Images, Video, Poster json.RawMessage
		FormatVersion                json.RawMessage `json:"format_version"`
		VideoSteps                   json.RawMessage `json:"video_steps"`
		ImageDensity                 json.RawMessage `json:"image_density"`
	}
	if !utf8.Valid(raw) || json.Unmarshal(raw, &manifest) != nil || manifest == nil {
		return invalid(reviewManifest + " must contain a valid JSON object")
	}
	var title string
	if json.Unmarshal(manifest.Title, &title) != nil || strings.TrimSpace(title) == "" {
		return invalid(reviewManifest + " title must be a non-empty string")
	}
	// plyapp-server selects the format 2 renderer only for the JSON token 2.
	if string(manifest.FormatVersion) != "2" {
		return invalid(reviewManifest + " format_version must be the number 2")
	}

	checkAsset := func(field, name string) error {
		// plyapp-server serves media by a single file name at the package root.
		if !filepath.IsLocal(name) || strings.ContainsAny(name, "/\\") || strings.Contains(name, "..") ||
			strings.ContainsFunc(name, unicode.IsControl) || !containsFile(files, name) {
			return invalid(fmt.Sprintf("%s %s names %q, which must be a file at the root of the package", reviewManifest, field, name))
		}
		return nil
	}
	images := make(map[string]bool)
	if manifest.Images != nil {
		var names []*string
		if json.Unmarshal(manifest.Images, &names) != nil || names == nil {
			return invalid(reviewManifest + " images must be a list of strings")
		}
		for _, name := range names {
			if name == nil {
				return invalid(reviewManifest + " images must be a list of strings")
			}
			if err := checkAsset("image", *name); err != nil {
				return err
			}
			switch strings.ToLower(path.Ext(*name)) {
			case ".png", ".svg":
				images[*name] = true
			default:
				return invalid(fmt.Sprintf("%s image names %q, which must have a .png or .svg extension", reviewManifest, *name))
			}
		}
	}
	if manifest.ImageDensity != nil {
		var density map[string]json.RawMessage
		if json.Unmarshal(manifest.ImageDensity, &density) != nil || density == nil {
			return invalid(reviewManifest + " image_density must be an object from image file name to 1, 2 or 3")
		}
		for name, value := range density {
			if !images[name] {
				return invalid(fmt.Sprintf("%s image_density names %q, which is not listed in images", reviewManifest, name))
			}
			if strings.EqualFold(path.Ext(name), ".svg") {
				return invalid(fmt.Sprintf("%s image_density names %q, which is an .svg and has no density", reviewManifest, name))
			}
			if n := string(value); n != "1" && n != "2" && n != "3" {
				return invalid(fmt.Sprintf("%s image_density for %q must be the integer 1, 2 or 3", reviewManifest, name))
			}
		}
	}
	steps := 0
	if manifest.VideoSteps != nil {
		var n *int
		if json.Unmarshal(manifest.VideoSteps, &n) != nil || n == nil || *n < 1 {
			return invalid(reviewManifest + " video_steps must be a positive integer")
		}
		if manifest.Video == nil {
			return invalid(reviewManifest + " video_steps requires video")
		}
		steps = *n
	}
	for _, media := range []struct {
		field string
		value json.RawMessage
	}{{"video", manifest.Video}, {"poster", manifest.Poster}} {
		if media.value == nil {
			continue
		}
		var name *string
		if json.Unmarshal(media.value, &name) != nil || name == nil {
			return invalid(fmt.Sprintf("%s %s must be a file name", reviewManifest, media.field))
		}
		if err := checkAsset(media.field, *name); err != nil {
			return err
		}
		if media.field == "video" {
			if err := checkVideoLength(filepath.Join(r.Dir, *name), *name, steps); err != nil {
				return err
			}
		}
	}
	if !strings.EqualFold(path.Ext(r.Entry), ".md") {
		return nil
	}
	slides, err := os.ReadFile(filepath.Join(r.Dir, filepath.FromSlash(r.Entry)))
	if err != nil {
		return ioError(fmt.Sprintf("read %q", r.Entry), err)
	}
	inlineImages := parser.New()
	inlineImages.ReferenceOverride = func(string) (*parser.Reference, bool) { return nil, true }
	var linkError error
	ast.WalkFunc(markdown.Parse(slides, inlineImages), func(node ast.Node, entering bool) ast.WalkStatus {
		if image, ok := node.(*ast.Image); ok && entering && !images[string(image.Destination)] {
			linkError = invalid(fmt.Sprintf("%q references image %q, which is not listed in %s images", r.Entry, image.Destination, reviewManifest))
			return ast.Terminate
		}
		return ast.GoToNext
	})
	return linkError
}

func checkVideoLength(file, name string, steps int) error {
	seconds, err := mp4Seconds(file)
	if err != nil {
		if errors.Is(err, errNotMP4) {
			return invalid(fmt.Sprintf("%s video %q is not a readable mp4 file", reviewManifest, name))
		}
		return ioError(fmt.Sprintf("read %q", name), err)
	}
	required, suffix := float64(reviewVideoSecondsPerStep), ""
	if steps > 0 {
		required, suffix = float64(reviewVideoSecondsPerStep*steps), fmt.Sprintf(" for %d steps", steps)
	}
	if seconds < required {
		return invalid(fmt.Sprintf("%s video %q lasts %s s, which is less than the %s s required%s", reviewManifest, name, formatSeconds(seconds), formatSeconds(required), suffix))
	}
	return nil
}

// ReviewHasChange reads the published review named by a human-input key.
// Changes are optional at publication time. Only an exact row can approve
// integration, regardless of other fields or unrelated rows in the package.
func (s Store) ReviewHasChange(project, key, repo, head string) (bool, error) {
	run, ok := strings.CutPrefix(key, ReviewCategory+"/")
	if !ok || run == "" {
		return false, fmt.Errorf("%q is not a review publication key", key)
	}
	review, err := s.reviewByKey(project, key, false)
	if err != nil {
		return false, err
	}
	if review == nil {
		return false, fmt.Errorf("no review matches %s in Project %s", key, project)
	}
	return review.hasChange(func(changeRepo, changeHead string) bool { return changeRepo == repo && changeHead == head })
}

func (s Store) reviewByKey(project, key string, includeWithdrawn bool) (*View, error) {
	runs, err := s.list(Filter{Category: ReviewCategory, All: true, Modules: true}, includeWithdrawn)
	if err != nil {
		return nil, err
	}
	var review *View
	for _, v := range runs.Items {
		if v.Project == project && v.Category == ReviewCategory && ReviewKey(v.Run) == key {
			if review != nil {
				return nil, fmt.Errorf("more than one review matches %s in Project %s", key, project)
			}
			review = &v
		}
	}
	return review, nil
}

// ReviewRun finds the visible review package of project that key names,
// nil when there is none, reading only the metadata of runs with its name.
func (s Store) ReviewRun(project, key string) (*View, error) {
	directories, err := s.paths(Filter{Category: ReviewCategory, Modules: true}, &ListResult{})
	if err != nil {
		return nil, err
	}
	var review *View
	for _, d := range directories {
		runs, err := visibleRuns(d.directory)
		if err != nil {
			return nil, err
		}
		for _, run := range runs {
			if ReviewKey(run) != key {
				continue
			}
			p, err := readMetadata(filepath.Join(d.directory, run), d.module)
			if err != nil {
				return nil, err
			}
			if p.Project != project || p.Category != ReviewCategory {
				continue
			}
			if review != nil {
				return nil, fmt.Errorf("more than one review matches %s in Project %s", key, project)
			}
			v := newView(p, filepath.Join(d.directory, run))
			review = &v
		}
	}
	return review, nil
}

func (s Store) PruneReview(project, key string) error {
	if _, err := os.Stat(s.root); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return s.locked(func() error {
		review, err := s.reviewByKey(project, key, true)
		if err != nil || review == nil {
			return err
		}
		return s.prune(filepath.Dir(review.Path), ReviewCategory, review.Run)
	})
}

func (s Store) WithReview(project, key string, fn func(View) error) error {
	return s.locked(func() error {
		review, err := s.reviewByKey(project, key, true)
		if err != nil {
			return err
		}
		if review == nil {
			return &Error{Class: ClassNotFound, Detail: "review package " + key + " does not exist in project " + project}
		}
		return fn(*review)
	})
}

func (review View) HasDeliveryChanges() (bool, error) {
	directory := filepath.Dir(review.Path)
	withdrawal, withdrawn, err := readWithdrawal(directory)
	if err != nil || withdrawn && review.Run <= withdrawal.Through {
		return false, err
	}
	return review.hasChange(func(repo, head string) bool { return repo != "" && head != "" })
}

func (review View) hasChange(matches func(repo, head string) bool) (bool, error) {
	raw, err := os.ReadFile(filepath.Join(review.Path, reviewManifest))
	if err != nil {
		return false, ioError("read "+reviewManifest, err)
	}
	var manifest struct {
		Changes json.RawMessage `json:"changes"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return false, err
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(manifest.Changes, &rows); err != nil {
		return false, nil
	}
	for _, row := range rows {
		var change struct{ Repo, Head string }
		if json.Unmarshal(row, &change) == nil && matches(change.Repo, change.Head) {
			return true, nil
		}
	}
	return false, nil
}
