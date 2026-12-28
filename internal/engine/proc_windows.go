package engine

import (
	"os"
	"os/exec"
	"syscall"
)

func sysProcAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{HideWindow: true} }
func startProcess(cmd *exec.Cmd) error  { return cmd.Start() }
func interrupt(p *os.Process)           { _ = p.Kill() }
