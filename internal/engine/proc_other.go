//go:build !linux && !windows

package engine

import (
	"os"
	"os/exec"
	"syscall"
)

func sysProcAttr() *syscall.SysProcAttr { return nil }
func startProcess(cmd *exec.Cmd) error  { return cmd.Start() }
func interrupt(p *os.Process)           { _ = p.Signal(syscall.SIGTERM) }
