//go:build windows

package exec

import (
	"os/exec"
	"unsafe"

	"golang.org/x/sys/windows"
)

type processGroup struct {
	job windows.Handle
}

func startProcessGroup(cmd *exec.Cmd) (processGroup, error) {
	job, jobErr := createKillableJobObject()
	if err := cmd.Start(); err != nil {
		if jobErr == nil && job != 0 {
			_ = windows.CloseHandle(job)
		}
		return processGroup{}, err
	}
	if jobErr != nil || cmd.Process == nil {
		return processGroup{}, nil
	}
	assignProcessAndChildren(job, uint32(cmd.Process.Pid))
	return processGroup{job: job}, nil
}

func createKillableJobObject() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

func assignProcessByPID(job windows.Handle, pid uint32) {
	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		return
	}
	defer func() { _ = windows.CloseHandle(proc) }()
	_ = windows.AssignProcessToJobObject(job, proc)
}

func assignProcessAndChildren(job windows.Handle, rootPID uint32) {
	assignProcessByPID(job, rootPID)
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return
	}
	defer func() { _ = windows.CloseHandle(snap) }()

	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	if err := windows.Process32First(snap, &entry); err != nil {
		return
	}
	for {
		if entry.ParentProcessID == rootPID {
			assignProcessByPID(job, entry.ProcessID)
		}
		if err := windows.Process32Next(snap, &entry); err != nil {
			break
		}
	}
}

func (pg processGroup) close() {
	if pg.job != 0 {
		_ = windows.CloseHandle(pg.job)
	}
}

func (pg processGroup) kill(cmd *exec.Cmd) {
	if pg.job != 0 {
		_ = windows.TerminateJobObject(pg.job, 1)
	}
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
