package cmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/filelock"
)

const pipelineRecordingKind = "PlyPipelineRecording@1"

type recordingFrame struct {
	At    time.Time `json:"at"`
	Map   string    `json:"map"`
	State string    `json:"state"`
}

type pipelineRecording struct {
	Kind          string                     `json:"kind"`
	SchemaVersion int                        `json:"schema_version"`
	Project       string                     `json:"project"`
	Date          string                     `json:"date"`
	Frames        []recordingFrame           `json:"frames"`
	Maps          map[string]json.RawMessage `json:"maps"`
	States        map[string]json.RawMessage `json:"states"`
}

type pipelineRecordingStore string

func recordingRef(raw []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

func recordingStore(physicalWorkspace string) (pipelineRecordingStore, error) {
	dir, err := stateDirectory(systemAbsoluteStateDirectory).plyDir()
	if err != nil {
		return "", err
	}
	return pipelineRecordingStore(filepath.Join(dir, "pipeline-recording", "v1", recordingRef([]byte(physicalWorkspace)))), nil
}

func (s pipelineRecordingStore) locked(run func() error) (err error) {
	if err := os.MkdirAll(string(s), 0o700); err != nil {
		return err
	}
	lock, err := filelock.Acquire(filepath.Join(string(s), "data.lock"), filelock.Options{})
	if err != nil {
		return err
	}
	defer func() {
		if e := lock.Release(); e != nil {
			err = errors.Join(err, e)
		}
	}()
	return run()
}

func (s pipelineRecordingStore) prune(date string) error {
	entries, err := os.ReadDir(string(s))
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || name >= date {
			continue
		}
		if _, err := time.Parse(time.DateOnly, name); err != nil {
			continue
		}
		if err := os.RemoveAll(filepath.Join(string(s), name)); err != nil {
			return err
		}
	}
	return nil
}

func (s pipelineRecordingStore) rollOver(now func() time.Time) error {
	return s.locked(func() error { return s.prune(now().Format(time.DateOnly)) })
}

func (s pipelineRecordingStore) append(project string, at time.Time, now func() time.Time, drawing, state json.RawMessage) error {
	return s.locked(func() error {
		date := now().Format(time.DateOnly)
		if err := s.prune(date); err != nil {
			return err
		}
		if at.Format(time.DateOnly) != date {
			return nil
		}
		dir := filepath.Join(string(s), date, project)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		path := filepath.Join(dir, "frames.jsonl")
		raw, err := completedRecordingLines(path)
		if err != nil {
			return err
		}
		if len(raw) > 0 {
			var last recordingFrame
			line := raw[bytes.LastIndexByte(raw[:len(raw)-1], '\n')+1:]
			if err := json.Unmarshal(line, &last); err != nil {
				return fmt.Errorf("read last recording frame: %w", err)
			}
			if !at.After(last.At) {
				return nil
			}
		}
		frame := recordingFrame{at.UTC(), recordingRef(drawing), recordingRef(state)}
		if err := saveRecordingBlob(dir, frame.Map, drawing); err != nil {
			return err
		}
		if err := saveRecordingBlob(dir, frame.State, state); err != nil {
			return err
		}
		line, err := json.Marshal(frame)
		if err != nil {
			return err
		}
		return appendRecordingLine(path, int64(len(raw)), append(line, '\n'))
	})
}

func completedRecordingLines(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return raw[:bytes.LastIndexByte(raw, '\n')+1], nil
}

func appendRecordingLine(path string, offset int64, line []byte) (err error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	// Only lines ending in a newline commit a frame. Remove a partial tail.
	if err := file.Truncate(offset); err != nil {
		return err
	}
	if _, err := file.WriteAt(line, offset); err != nil {
		return err
	}
	return file.Sync()
}

func saveRecordingBlob(dir, ref string, value json.RawMessage) error {
	path := filepath.Join(dir, ref+".json")
	_, err := os.Stat(path)
	if err == nil {
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return atomicfile.Replace(path, value, 0o600)
}

func (s pipelineRecordingStore) read(project string, now func() time.Time) (pipelineRecording, error) {
	out := pipelineRecording{
		Kind: pipelineRecordingKind, SchemaVersion: 1, Project: project, Date: now().Format(time.DateOnly),
		Frames: []recordingFrame{}, Maps: map[string]json.RawMessage{}, States: map[string]json.RawMessage{},
	}
	if _, err := os.Stat(string(s)); errors.Is(err, fs.ErrNotExist) {
		return out, nil
	} else if err != nil {
		return out, err
	}
	err := s.locked(func() error {
		out.Date = now().Format(time.DateOnly)
		dir := filepath.Join(string(s), out.Date, project)
		raw, err := completedRecordingLines(filepath.Join(dir, "frames.jsonl"))
		if err != nil {
			return err
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		for {
			var frame recordingFrame
			if err := decoder.Decode(&frame); errors.Is(err, io.EOF) {
				return nil
			} else if err != nil {
				return fmt.Errorf("read recording frame: %w", err)
			}
			if err := loadRecordingBlob(dir, frame.Map, out.Maps); err != nil {
				return err
			}
			if err := loadRecordingBlob(dir, frame.State, out.States); err != nil {
				return err
			}
			out.Frames = append(out.Frames, frame)
		}
	})
	return out, err
}

func loadRecordingBlob(dir, ref string, values map[string]json.RawMessage) error {
	if _, ok := values[ref]; ok {
		return nil
	}
	if _, err := hex.DecodeString(ref); len(ref) != sha256.Size*2 || err != nil {
		return errors.New("invalid recording reference")
	}
	raw, err := os.ReadFile(filepath.Join(dir, ref+".json"))
	if err != nil {
		return err
	}
	if recordingRef(raw) != ref || !json.Valid(raw) {
		return errors.New("invalid recording content")
	}
	values[ref] = raw
	return nil
}
