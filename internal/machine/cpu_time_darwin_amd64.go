package machine

import "io"

// CPUTime reads the kernel's CPU counters on Apple silicon only; Ply is
// released for darwin/arm64.
func (system) CPUTime(io.Writer) (CPUTime, error) { return CPUTime{}, ErrUnsupportedOS }
