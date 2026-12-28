package engine

import (
	"os"
	"os/exec"
	"runtime"
	"syscall"
)

// sysProcAttr makes the kernel kill the engine if this process dies.
func sysProcAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL} }

// startProcess starts cmd from a thread that lives as long as the process does.
// Pdeathsig fires when the starting thread exits, and Go may retire threads.
func startProcess(cmd *exec.Cmd) error {
	errc := make(chan error, 1)
	starts <- func() { errc <- cmd.Start() }
	return <-errc
}

var starts = make(chan func())

func init() {
	go func() {
		runtime.LockOSThread()
		for f := range starts {
			f()
		}
	}()
}

func interrupt(p *os.Process) { _ = p.Signal(syscall.SIGTERM) }
