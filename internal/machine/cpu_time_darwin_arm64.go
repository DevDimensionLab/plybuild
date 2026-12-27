package machine

import (
	"fmt"
	"io"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Ply is built without cgo, so the Mach calls go through trampolines into
// libSystem as golang.org/x/sys/unix does for libc.

//go:linkname syscall_syscall syscall.syscall
func syscall_syscall(fn, a1, a2, a3 uintptr) (r1, r2 uintptr, err syscall.Errno)

//go:linkname syscall_syscall6 syscall.syscall6
func syscall_syscall6(fn, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err syscall.Errno)

var (
	libc_mach_host_self_trampoline_addr       uintptr
	libc_task_self_trap_trampoline_addr       uintptr
	libc_host_processor_info_trampoline_addr  uintptr
	libc_vm_deallocate_trampoline_addr        uintptr
	libc_mach_port_deallocate_trampoline_addr uintptr
)

//go:cgo_import_dynamic libc_mach_host_self mach_host_self "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_task_self_trap task_self_trap "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_host_processor_info host_processor_info "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_vm_deallocate vm_deallocate "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_mach_port_deallocate mach_port_deallocate "/usr/lib/libSystem.B.dylib"

// processorCPULoadInfo is PROCESSOR_CPU_LOAD_INFO: per core the ticks in
// user, system, idle and nice.
const processorCPULoadInfo = 2

var deallocateMachResource = syscall_syscall

// CPUTime sums the busy ticks of all cores (host_processor_info) and turns
// them into seconds with the kernel's clock rate.
func (system) CPUTime(warnings io.Writer) (CPUTime, error) {
	clock, err := unix.SysctlClockinfo("kern.clockrate")
	if err != nil || clock.Hz <= 0 {
		return CPUTime{}, fmt.Errorf("kern.clockrate: %v", err)
	}
	task, _, _ := syscall_syscall(libc_task_self_trap_trampoline_addr, 0, 0, 0)
	host, _, _ := syscall_syscall(libc_mach_host_self_trampoline_addr, 0, 0, 0)
	var failures []string
	defer func() {
		if len(failures) != 0 {
			fmt.Fprintf(warnings, "warning: could not release Mach CPU sampling resources: %s\n", strings.Join(failures, ", "))
		}
	}()
	release := func(name string, fn, resource, size uintptr) {
		status, _, _ := deallocateMachResource(fn, task, resource, size)
		if int32(status) != 0 {
			failures = append(failures, fmt.Sprintf("%s: kern_return %d", name, int32(status)))
		}
	}
	defer release("mach_port_deallocate task", libc_mach_port_deallocate_trampoline_addr, task, 0)
	defer release("mach_port_deallocate host", libc_mach_port_deallocate_trampoline_addr, host, 0)
	var cores, count uint32
	var info *uint32
	if r, _, _ := syscall_syscall6(libc_host_processor_info_trampoline_addr, host, processorCPULoadInfo,
		uintptr(unsafe.Pointer(&cores)), uintptr(unsafe.Pointer(&info)), uintptr(unsafe.Pointer(&count)), 0); int32(r) != 0 {
		return CPUTime{}, fmt.Errorf("host_processor_info: kern_return %d", int32(r))
	}
	defer release("vm_deallocate", libc_vm_deallocate_trampoline_addr, uintptr(unsafe.Pointer(info)), uintptr(count)*4)
	if count < cores*4 {
		return CPUTime{}, fmt.Errorf("host_processor_info: %d values for %d cores", count, cores)
	}
	values := unsafe.Slice(info, count)
	var busy uint64
	for core := range int(cores) {
		user, sys, nice := uint64(values[core*4]), uint64(values[core*4+1]), uint64(values[core*4+3])
		busy += user + sys + nice
	}
	return CPUTime{BusySeconds: float64(busy) / float64(clock.Hz)}, nil
}
