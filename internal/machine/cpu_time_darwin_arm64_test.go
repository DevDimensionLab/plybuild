package machine

import (
	"io"
	"strings"
	"syscall"
	"testing"
)

func TestCPUTimeReadsTheKernelCounters(t *testing.T) {
	first, err := system{}.CPUTime(io.Discard)
	if err != nil || first.BusySeconds <= 0 {
		t.Fatalf("%+v %v", first, err)
	}
	second, err := system{}.CPUTime(io.Discard)
	if err != nil || second.BusySeconds < first.BusySeconds {
		t.Fatalf("counters went back: %+v then %+v (%v)", first, second, err)
	}
}

func TestCPUTimeKeepsCountersWhenDeallocationFails(t *testing.T) {
	deallocate := deallocateMachResource
	t.Cleanup(func() { deallocateMachResource = deallocate })
	deallocateMachResource = func(fn, a1, a2, a3 uintptr) (uintptr, uintptr, syscall.Errno) {
		// Actually release the kernel resources, then inject a failure status.
		_, _, _ = deallocate(fn, a1, a2, a3)
		return 1, 0, 0
	}
	var warnings strings.Builder
	cpu, err := system{}.CPUTime(&warnings)
	if err != nil || cpu.BusySeconds <= 0 {
		t.Fatalf("counters %+v, %v", cpu, err)
	}
	if warning := warnings.String(); strings.Count(warning, "\n") != 1 || !strings.Contains(warning, "vm_deallocate: kern_return 1") || strings.Count(warning, "mach_port_deallocate") != 2 {
		t.Fatalf("warnings %q, want one warning for the failed deallocations", warning)
	}
}
