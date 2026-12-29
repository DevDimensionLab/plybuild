package storechange

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
)

const name = ".change"
const tokenBytes = 16

func Read(dir string) (string, error) {
	path := filepath.Join(dir, name)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "0", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() != tokenBytes*2 {
		return "", errors.New("invalid change marker file")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var token [tokenBytes * 2]byte
	if _, err := io.ReadFull(f, token[:]); err != nil {
		return "", err
	}
	var raw [tokenBytes]byte
	if _, err := hex.Decode(raw[:], token[:]); err != nil {
		return "", err
	}
	return string(token[:]), nil
}

func Mark(dir string) error {
	var raw [tokenBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return err
	}
	var token [tokenBytes * 2]byte
	hex.Encode(token[:], raw[:])
	return atomicfile.Replace(filepath.Join(dir, name), token[:], 0o600)
}

func After(dir string, dataErr error) error {
	markerErr := Mark(dir)
	if dataErr == nil {
		return markerErr
	}
	if markerErr == nil {
		return dataErr
	}
	return errors.Join(dataErr, markerErr)
}

func AfterReplace(dir string, err error) error {
	var failed *atomicfile.Error
	if err == nil || errors.As(err, &failed) && (failed.Replaced || failed.Op == "replace") {
		return After(dir, err)
	}
	return err
}
