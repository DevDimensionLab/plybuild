package publication

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"strconv"
)

// reviewVideoSecondsPerStep is the owner's rule from the ply-review-package
// skill: every step of a review video is shown for at least 6 seconds.
const reviewVideoSecondsPerStep = 6

var errNotMP4 = errors.New("not a readable mp4 file")

// mp4Seconds returns the duration in the mvhd box inside the top-level moov
// box of the mp4 file at name.
func mp4Seconds(name string) (float64, error) {
	f, err := os.Open(name)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }() // The file was opened for reading.
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	moov, ok, err := findBox(f, 0, info.Size(), "moov")
	if err != nil || !ok {
		return 0, errNotMP4
	}
	mvhd, ok, err := findBox(f, moov.start, moov.end, "mvhd")
	if err != nil || !ok {
		return 0, errNotMP4
	}
	var head [32]byte
	if _, err := f.ReadAt(head[:4], mvhd.start); err != nil {
		return 0, errNotMP4
	}
	var timescale uint32
	var duration uint64
	switch head[0] {
	case 0:
		if _, err := f.ReadAt(head[:20], mvhd.start); err != nil {
			return 0, errNotMP4
		}
		timescale = binary.BigEndian.Uint32(head[12:])
		duration = uint64(binary.BigEndian.Uint32(head[16:]))
	case 1:
		if _, err := f.ReadAt(head[:32], mvhd.start); err != nil {
			return 0, errNotMP4
		}
		timescale = binary.BigEndian.Uint32(head[20:])
		duration = binary.BigEndian.Uint64(head[24:])
	default:
		return 0, errNotMP4
	}
	if timescale == 0 {
		return 0, errNotMP4
	}
	return float64(duration) / float64(timescale), nil
}

type boxSpan struct{ start, end int64 }

// findBox scans the sibling boxes in [from, to) for kind and returns the span
// of its payload.
func findBox(r io.ReaderAt, from, to int64, kind string) (boxSpan, bool, error) {
	for from+8 <= to {
		var h [16]byte
		if _, err := r.ReadAt(h[:8], from); err != nil {
			return boxSpan{}, false, err
		}
		size, hdr := int64(binary.BigEndian.Uint32(h[:4])), int64(8)
		switch size {
		case 0:
			size = to - from
		case 1:
			if _, err := r.ReadAt(h[8:16], from+8); err != nil {
				return boxSpan{}, false, err
			}
			big := binary.BigEndian.Uint64(h[8:])
			if big > math.MaxInt64 {
				return boxSpan{}, false, errNotMP4
			}
			size, hdr = int64(big), 16
		}
		if size < hdr || from+size > to {
			return boxSpan{}, false, errNotMP4
		}
		if string(h[4:8]) == kind {
			return boxSpan{from + hdr, from + size}, true, nil
		}
		from += size
	}
	return boxSpan{}, false, nil
}

func formatSeconds(s float64) string {
	return strconv.FormatFloat(math.Round(s*10)/10, 'f', -1, 64)
}
