package cli

import "syscall"

func detached() *syscall.SysProcAttr {
	const createNewProcessGroup, detachedProcess = 0x200, 0x8
	return &syscall.SysProcAttr{CreationFlags: createNewProcessGroup | detachedProcess, HideWindow: true}
}
