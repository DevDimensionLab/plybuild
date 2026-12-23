package machine

// CPUTime reads the kernel's CPU counters on Apple silicon only; Ply is
// released for darwin/arm64.
func (system) CPUTime() (CPUTime, error) { return CPUTime{}, ErrUnsupportedOS }
