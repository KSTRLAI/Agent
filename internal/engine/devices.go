package engine

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Device is a GPU the engine can use. Sizes are in bytes.
type Device struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Total int64  `json:"total"`
	Free  int64  `json:"free"`
}

var (
	devMu   sync.Mutex
	devAt   time.Time
	devLast []Device
	devRE   = regexp.MustCompile(`(?m)^\s+(\S+): (.*) \((\d+) MiB, (\d+) MiB free\)`)
)

// Devices lists GPUs, cached briefly because probing starts a process.
func Devices() []Device {
	devMu.Lock()
	defer devMu.Unlock()
	if time.Since(devAt) < 5*time.Second {
		return devLast
	}
	bin, err := Find()
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--list-devices")
	cmd.Env = libEnv(bin)
	out, _ := cmd.Output()
	devLast = []Device{}
	for _, m := range devRE.FindAllStringSubmatch(string(out), -1) {
		t, _ := strconv.ParseInt(m[3], 10, 64)
		f, _ := strconv.ParseInt(m[4], 10, 64)
		devLast = append(devLast, Device{m[1], m[2], t << 20, f << 20})
	}
	devAt = time.Now()
	return devLast
}

// GPUMemory sums total and free memory over all GPUs.
func GPUMemory() (total, free int64) {
	for _, d := range Devices() {
		total += d.Total
		free += d.Free
	}
	return
}

// SystemMemory reports total and available RAM, or zeros when unknown.
func SystemMemory() (total, free int64) {
	switch runtime.GOOS {
	case "linux":
		f, err := os.Open("/proc/meminfo")
		if err != nil {
			return
		}
		defer f.Close()
		for sc := bufio.NewScanner(f); sc.Scan(); {
			p := strings.Fields(sc.Text())
			if len(p) < 2 {
				continue
			}
			n, _ := strconv.ParseInt(p[1], 10, 64)
			switch p[0] {
			case "MemTotal:":
				total = n << 10
			case "MemAvailable:":
				free = n << 10
			}
		}
	case "darwin":
		if out, err := exec.Command("sysctl", "-n", "hw.memsize").Output(); err == nil {
			total, _ = strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
		}
	}
	return
}
