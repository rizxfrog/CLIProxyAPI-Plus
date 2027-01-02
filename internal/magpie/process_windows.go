package magpie

import (
	"errors"
	"os/exec"
	"unsafe"

	"golang.org/x/sys/windows"
)

func startGroup(cmd *exec.Cmd) (func(), error) {
	if !bunPlatformSupported {
		return nil, errors.New("unsupported Bun platform")
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, err
	}
	closeJob := func() { _ = windows.CloseHandle(job) }
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, errSet := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); errSet != nil {
		closeJob()
		return nil, errSet
	}
	if errStart := cmd.Start(); errStart != nil {
		closeJob()
		return nil, errStart
	}
	// Only the trusted supervisor is running at this point. It cannot load
	// any package until the parent has acquired the job and sent a request.
	if errHandle := cmd.Process.WithHandle(func(handle uintptr) {
		err = windows.AssignProcessToJobObject(job, windows.Handle(handle))
	}); errHandle != nil {
		err = errHandle
	}
	if err != nil {
		closeJob()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, err
	}
	return closeJob, nil
}
