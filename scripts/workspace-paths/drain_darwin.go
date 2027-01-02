//go:build darwin && cgo

package main

/*
#include <libproc.h>
*/
import "C"

import (
	"bytes"
	"debug/buildinfo"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

type textImage struct {
	dev, ino uint64
}

func ownTextImages(uid string) (map[int][]textImage, error) {
	b, err := exec.Command("/usr/sbin/lsof", "-nP", "-a", "-u", uid, "-d", "txt", "-F0pDi").Output()
	if err != nil {
		return nil, fmt.Errorf("read mapped executables: %w", err)
	}
	out := map[int][]textImage{}
	var pid int
	var img textImage
	for _, raw := range strings.Split(string(b), "\x00") {
		raw = strings.TrimLeft(raw, "\n")
		if raw == "" {
			continue
		}
		switch raw[0] {
		case 'p':
			pid, err = strconv.Atoi(raw[1:])
		case 'D':
			img.dev, err = strconv.ParseUint(raw[1:], 0, 64)
		case 'i':
			img.ino, err = strconv.ParseUint(raw[1:], 10, 64)
			out[pid] = append(out[pid], img)
			img = textImage{}
		}
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func machineRunProcess(pid int) bool {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(raw) < 4 {
		return false
	}
	defer clear(raw)
	argc := binary.NativeEndian.Uint32(raw[:4])
	if argc < 3 {
		return false
	}
	_, args, ok := bytes.Cut(raw[4:], []byte{0})
	if !ok {
		return false
	}
	args = bytes.TrimLeft(args, "\x00")
	for i := 0; i < 3; i++ {
		arg, rest, ok := bytes.Cut(args, []byte{0})
		if !ok || i == 1 && !bytes.Equal(arg, []byte("machine")) || i == 2 && !bytes.Equal(arg, []byte("run")) {
			return false
		}
		args = rest
	}
	return true
}

func drained(candidate string) error {
	uid := strconv.Itoa(os.Geteuid())
	fmt.Println("Checking loaded executable identities for effective UID", uid)
	expected, err := os.Stat(candidate)
	if err != nil {
		return err
	}
	wanted := expected.Sys().(*syscall.Stat_t)
	list, err := exec.Command("/bin/ps", "-axo", "pid=,uid=,state=").Output()
	if err != nil {
		return err
	}
	images, err := ownTextImages(uid)
	if err != nil {
		return err
	}
	type program struct {
		ply      bool
		dev, ino uint64
	}
	cache := map[string]program{}
	var blockers []int
	for _, line := range strings.Split(strings.TrimSpace(string(list)), "\n") {
		parts := strings.Fields(line)
		if len(parts) != 3 {
			return fmt.Errorf("invalid process observation")
		}
		if parts[1] != uid {
			continue
		}
		pid, err := strconv.Atoi(parts[0])
		if err != nil {
			return err
		}
		if strings.HasPrefix(parts[2], "Z") {
			continue
		}
		var path [C.PROC_PIDPATHINFO_MAXSIZE]byte
		n, lookup := C.proc_pidpath(C.int(pid), unsafe.Pointer(&path[0]), C.uint32_t(len(path)))
		if n <= 0 {
			if lookup == syscall.ESRCH || syscall.Kill(pid, 0) == syscall.ESRCH {
				continue
			}
			return fmt.Errorf("cannot identify PID %d: %w", pid, lookup)
		}
		name := C.GoString((*C.char)(unsafe.Pointer(&path[0])))
		p, ok := cache[name]
		if !ok {
			f, err := os.Open(name)
			if err != nil {
				return fmt.Errorf("unresolved executable for PID %d: %w", pid, err)
			}
			st, err := f.Stat()
			if err != nil {
				f.Close()
				return err
			}
			info, readErr := buildinfo.Read(f)
			f.Close()
			const module = "github.com/devdimensionlab/plybuild"
			p.ply = readErr == nil && (info.Path == module || info.Path == module+"/cmd/ply")
			stat := st.Sys().(*syscall.Stat_t)
			p.dev, p.ino = uint64(stat.Dev), stat.Ino
			cache[name] = p
		}
		match := false
		for _, img := range images[pid] {
			if img.dev == p.dev && img.ino == p.ino {
				match = true
				break
			}
		}
		if !match {
			if syscall.Kill(pid, 0) != syscall.ESRCH {
				blockers = append(blockers, pid)
			}
			continue
		}
		if p.ply && (p.dev != uint64(wanted.Dev) || p.ino != wanted.Ino) {
			if machineRunProcess(pid) {
				fmt.Println("Exempt machine run wrapper PID", pid)
				continue
			}
			blockers = append(blockers, pid)
		}
	}
	if len(blockers) != 0 {
		return fmt.Errorf("another Ply executable or unresolved loaded executable, PID %v", blockers)
	}
	return nil
}
