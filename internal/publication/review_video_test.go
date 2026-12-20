package publication

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// mp4Header builds a minimal ftyp + moov(mvhd) file whose movie header
// carries the given timescale and duration, in mvhd version 0 or 1.
func mp4Header(version byte, timescale uint32, duration uint64) []byte {
	box := func(kind string, body []byte) []byte {
		out := binary.BigEndian.AppendUint32(nil, uint32(8+len(body)))
		return append(append(out, kind...), body...)
	}
	mvhd := []byte{version, 0, 0, 0}
	if version == 1 {
		mvhd = append(mvhd, make([]byte, 16)...)
		mvhd = binary.BigEndian.AppendUint32(mvhd, timescale)
		mvhd = binary.BigEndian.AppendUint64(mvhd, duration)
	} else {
		mvhd = append(mvhd, make([]byte, 8)...)
		mvhd = binary.BigEndian.AppendUint32(mvhd, timescale)
		mvhd = binary.BigEndian.AppendUint32(mvhd, uint32(duration))
	}
	return append(box("ftyp", []byte("isom\x00\x00\x02\x00")), box("moov", box("mvhd", mvhd))...)
}

func TestPublishReviewVideoLength(t *testing.T) {
	const prefix = "review.json video "
	tests := []struct {
		name   string
		video  []byte
		extra  string
		detail string
	}{
		{name: "too short without steps", video: mp4Header(0, 1000, 4200), detail: prefix + `"clip.mp4" lasts 4.2 s, which is less than the 6 s required`},
		{name: "too short for steps", video: mp4Header(0, 1000, 29000), extra: `,"video_steps":5`, detail: prefix + `"clip.mp4" lasts 29 s, which is less than the 30 s required for 5 steps`},
		{name: "too short version 1", video: mp4Header(1, 600, 600*5), extra: `,"video_steps":2`, detail: prefix + `"clip.mp4" lasts 5 s, which is less than the 12 s required for 2 steps`},
		{name: "long enough without steps", video: mp4Header(0, 1000, 6000)},
		{name: "long enough for steps", video: mp4Header(0, 1000, 30000), extra: `,"video_steps":5`},
		{name: "long enough version 1", video: mp4Header(1, 90000, 90000*12), extra: `,"video_steps":2`},
		{name: "steps without video", extra: `,"video_steps":3`, detail: "review.json video_steps requires video"},
		{name: "zero steps", video: mp4Header(0, 1000, 6000), extra: `,"video_steps":0`, detail: "review.json video_steps must be a positive integer"},
		{name: "fractional steps", video: mp4Header(0, 1000, 6000), extra: `,"video_steps":1.5`, detail: "review.json video_steps must be a positive integer"},
		{name: "string steps", video: mp4Header(0, 1000, 6000), extra: `,"video_steps":"3"`, detail: "review.json video_steps must be a positive integer"},
		{name: "not an mp4", video: []byte("clip.mp4"), detail: prefix + `"clip.mp4" is not a readable mp4 file`},
		{name: "truncated header", video: mp4Header(0, 1000, 6000)[:30], detail: prefix + `"clip.mp4" is not a readable mp4 file`},
		{name: "zero timescale", video: mp4Header(0, 0, 6000), detail: prefix + `"clip.mp4" is not a readable mp4 file`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := reviewSource(t)
			manifest := `{"format_version":2,"title":"Review"`
			if tt.video != nil {
				manifest += `,"video":"clip.mp4"`
				if err := os.WriteFile(filepath.Join(dir, "clip.mp4"), tt.video, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			manifest += tt.extra + "}"
			if err := os.WriteFile(filepath.Join(dir, "review.json"), []byte(manifest), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "slides.md"), []byte("# Review"), 0o644); err != nil {
				t.Fatal(err)
			}
			run, err := Open(filepath.Join(t.TempDir(), "publications")).Publish(Request{Project: "a", Category: "review", Dir: dir, Entry: "slides.md", Title: "Review"})
			if tt.detail == "" {
				if err != nil || run.Run == "" {
					t.Fatalf("publish run = %q, error = %v, want success", run.Run, err)
				}
				return
			}
			if err == nil || err.Error() != ClassInvalidArguments+": "+tt.detail {
				t.Errorf("publish error = %v, want %q", err, tt.detail)
			}
		})
	}
}
