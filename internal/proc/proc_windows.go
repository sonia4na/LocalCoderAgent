//go:build windows

// Package proc supervises child processes so the engine can never outlive lca.
package proc

import (
	"os/exec"
	"strconv"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Configure hides the console window of a child process.
func Configure(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
}

// Background runs the provider without keeping the launching terminal open.
func Background(cmd *exec.Cmd) { Configure(cmd) }

// ContainSelf puts the current process into a kill-on-close job object. Every process started afterwards
// (the engine, tools run by the agent) inherits the job and is terminated when lca exits for any reason,
// including a crash or the terminal window being closed.
func ContainSelf() error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return err
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(job)
		return err
	}
	if err := windows.AssignProcessToJobObject(job, windows.CurrentProcess()); err != nil {
		windows.CloseHandle(job)
		return err
	}
	// The handle is intentionally left open for the life of the process; closing it (at exit) kills the job.
	return nil
}

// Kill terminates a process and its children.
func Kill(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	kill := exec.Command("taskkill", "/PID", strconv.Itoa(cmd.Process.Pid), "/T", "/F")
	Configure(kill)
	_ = kill.Run()
	_ = cmd.Process.Kill()
}
