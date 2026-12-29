package loop

import (
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

type processGroup struct{ handle windows.Handle }

func startProcess(command *exec.Cmd) (processGroup, error) {
	handle, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return processGroup{}, err
	}
	group := processGroup{handle: handle}
	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(handle, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		group.close()
		return processGroup{}, err
	}

	// Stop the initial thread from spawning children before joining the job.
	command.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED}
	if err := command.Start(); err != nil {
		group.close()
		return processGroup{}, err
	}
	if err := joinJob(group, uint32(command.Process.Pid)); err != nil {
		group.close()
		_ = command.Process.Kill()
		_ = command.Wait()
		return processGroup{}, err
	}
	return group, nil
}

func joinJob(group processGroup, pid uint32) error {
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(process)
	if err := windows.AssignProcessToJobObject(group.handle, process); err != nil {
		return err
	}
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snapshot)
	thread := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	for err := windows.Thread32First(snapshot, &thread); err == nil; err = windows.Thread32Next(snapshot, &thread) {
		if thread.OwnerProcessID == pid {
			handle, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, thread.ThreadID)
			if err != nil {
				return err
			}
			defer windows.CloseHandle(handle)
			_, err = windows.ResumeThread(handle)
			return err
		}
	}
	return windows.ERROR_NOT_FOUND
}

func (group processGroup) kill()  { _ = windows.TerminateJobObject(group.handle, 1) }
func (group processGroup) close() { _ = windows.CloseHandle(group.handle) }

func processGroupGone(run Run) bool {
	return processGone(run.PID) && processGone(run.processGroup)
}

func processGone(pid int) bool {
	if pid <= 1 {
		return false
	}
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return err == windows.ERROR_INVALID_PARAMETER
	}
	defer windows.CloseHandle(handle)
	state, err := windows.WaitForSingleObject(handle, 0)
	return err == nil && state == windows.WAIT_OBJECT_0
}
