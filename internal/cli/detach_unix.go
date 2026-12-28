//go:build !windows

package cli

import "syscall"

// detached keeps a server alive after the terminal that started it closes.
func detached() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setsid: true} }
