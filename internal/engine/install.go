// Package engine finds or installs llama.cpp and runs its llama-server as a
// supervised subprocess, one per loaded model.
package engine

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kstrlai/agent/internal/config"
)

// Release is the llama.cpp build this version is tested with.
const Release = "b13665"

type asset struct {
	file, sha string
	size      int64
}

// builds maps os/arch/flavor to official release archives. The digests are
// pinned, so a changed upstream file is refused rather than run.
var builds = map[string][]asset{
	"linux/amd64/cpu":    {{"llama-b13665-bin-ubuntu-x64.tar.gz", "d1e44bf679332f12a788d4bd10206e906450feccfdfdfe1c046895f321b47b40", 24810187}},
	"linux/arm64/cpu":    {{"llama-b13665-bin-ubuntu-arm64.tar.gz", "aa9e7530260006892eace86dabbd4b881f402108525eebbd0729190b499edba7", 20240839}},
	"linux/amd64/vulkan": {{"llama-b13665-bin-ubuntu-vulkan-x64.tar.gz", "dfc8faf7ad3012a9581e442bfd2ec9c890e0038b8425d03b6dfe49b72a27b2cb", 29495018}},
	"linux/arm64/vulkan": {{"llama-b13665-bin-ubuntu-vulkan-arm64.tar.gz", "891b9b13a6c25fae33ffcfcdaf9db59d5dd46a530b85446e9bfbf71d51bf8eb0", 24924477}},
	"linux/amd64/cuda12": {
		{"llama-b13665-bin-ubuntu-cuda-12.8-x64.tar.gz", "5f9818eed194044349fd0e690f27b42ad8a9f0b3a733b974d6a6cd821c6868f8", 255003801},
		{"cudart-llama-b13665-bin-ubuntu-cuda-12.8-x64.tar.gz", "dfbcf94559b6da452126784e9657755798267d4326c07ade1d9efe7121bbc901", 594379772},
	},
	"linux/amd64/cuda13": {
		{"llama-b13665-bin-ubuntu-cuda-13.5-x64.tar.gz", "7fc89e817ce71d809fbde54d94afe786e293014bbe40eb527ab352dc8d0cff57", 238987872},
		{"cudart-llama-b13665-bin-ubuntu-cuda-13.5-x64.tar.gz", "2c941b649a340ed88babd24230835c479d45935b8f98085f1c16805c1e93bddb", 444080167},
	},
	"darwin/arm64/metal":   {{"llama-b13665-bin-macos-arm64.tar.gz", "14bbc8c4fb70ce519b6c3b6483284b8b55bf2faafe376ef278155960573b4fb7", 17904872}},
	"windows/amd64/cpu":    {{"llama-b13665-bin-win-cpu-x64.zip", "9a0ff002897762f7b34addbd3db21062c21d794197024d5fc8156325374348be", 27763191}},
	"windows/arm64/cpu":    {{"llama-b13665-bin-win-cpu-arm64.zip", "dbda1b549eb108faabc6aef170dc53f518c5723a5fb234c82358341b2d0838f6", 15585902}},
	"windows/amd64/vulkan": {{"llama-b13665-bin-win-vulkan-x64.zip", "c34fe372c6ff1917e379fdc6a6a1577e1fd833064efb4731f43ce807aa79ebd0", 31157494}},
	"windows/amd64/cuda12": {
		{"llama-b13665-bin-win-cuda-12.4-x64.zip", "a154b602997dab54e2965456a836c2d85f0b2c6e687019fd12e14ba3aebd7a9b", 409743924},
		{"cudart-llama-bin-win-cuda-12.4-x64.zip", "8c79a9b226de4b3cacfd1f83d24f962d0773be79f1e7b75c6af4ded7e32ae1d6", 391443627},
	},
	"windows/amd64/cuda13": {
		{"llama-b13665-bin-win-cuda-13.5-x64.zip", "41102be790b0ea5c574b076d26a7ae59d4277e9ea25c43042842c22e00178c00", 241011812},
		{"cudart-llama-bin-win-cuda-13.5-x64.zip", "c2bf4cc202bfbaaa7a0b75f5082457c3811326947bb216059b72839d844e9cba", 426314199},
	},
}

func exe(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

func installDir() string { return filepath.Join(config.Home(), "engine", Release) }

// Find locates llama-server: CORRAL_ENGINE, the managed install, next to the
// corral binary, then PATH.
func Find() (string, error) {
	isFile := func(p string) bool { fi, err := os.Stat(p); return err == nil && !fi.IsDir() }
	if p := config.EnginePath(); p != "" {
		if !isFile(p) {
			return "", fmt.Errorf("CORRAL_ENGINE points to %s, which is not a file", p)
		}
		return p, nil
	}
	dirs := []string{installDir()}
	if self, err := os.Executable(); err == nil {
		dirs = append(dirs, filepath.Join(filepath.Dir(self), "engine"), filepath.Join(filepath.Dir(self), "..", "lib", "corral"))
	}
	for _, d := range dirs {
		if p := filepath.Join(d, exe("llama-server")); isFile(p) {
			return p, nil
		}
	}
	if p, err := exec.LookPath("llama-server"); err == nil {
		return p, nil
	}
	return "", ErrNotInstalled
}

// ErrNotInstalled means no llama-server could be found.
var ErrNotInstalled = errors.New("the inference engine is not installed: run \"corral engine install\"")

var cudaRE = regexp.MustCompile(`CUDA(?: UMD)? Version\s*:\s*(\d+)`)

// DetectFlavor picks the build for this machine's GPU.
func DetectFlavor() string {
	if f := config.EngineFlavor(); f != "" && f != "cuda" {
		return f
	}
	if runtime.GOOS == "darwin" {
		return "metal"
	}
	if smi, err := exec.LookPath("nvidia-smi"); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if out, err := exec.CommandContext(ctx, smi).Output(); err == nil {
			if m := cudaRE.FindSubmatch(out); m != nil {
				if v, _ := strconv.Atoi(string(m[1])); v >= 13 {
					return "cuda13"
				} else if v == 12 {
					return "cuda12"
				}
			}
		}
	}
	if config.EngineFlavor() == "cuda" {
		return "cuda12"
	}
	if runtime.GOOS == "windows" {
		// The Vulkan loader ships with GPU drivers.
		if _, err := os.Stat(filepath.Join(os.Getenv("SystemRoot"), "System32", "vulkan-1.dll")); err == nil && runtime.GOARCH == "amd64" {
			return "vulkan"
		}
		return "cpu"
	}
	if nodes, _ := filepath.Glob("/dev/dri/renderD*"); len(nodes) > 0 {
		for _, g := range []string{"/usr/lib/*/libvulkan.so.1", "/usr/lib*/libvulkan.so.1"} {
			if l, _ := filepath.Glob(g); len(l) > 0 {
				return "vulkan"
			}
		}
	}
	return "cpu"
}

var installMu sync.Mutex

// Install downloads the pinned build, unless one is already present.
func Install(ctx context.Context, flavor string, force bool, progress func(status string, done, total int64)) error {
	installMu.Lock()
	defer installMu.Unlock()
	if !force {
		if _, err := Find(); err == nil {
			return nil
		}
	}
	if flavor == "" {
		flavor = DetectFlavor()
	}
	if flavor == "cuda" {
		flavor = "cuda12"
	}
	key := runtime.GOOS + "/" + runtime.GOARCH + "/" + flavor
	assets, ok := builds[key]
	if !ok {
		return fmt.Errorf("no prebuilt engine for %s: build llama.cpp %s yourself (scripts/build-engine.sh) and set CORRAL_ENGINE to its llama-server", key, Release)
	}
	root := filepath.Join(config.Home(), "engine")
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(root, "install-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	out := filepath.Join(tmp, "out")
	for _, a := range assets {
		arc := filepath.Join(tmp, a.file)
		if err := download(ctx, a, arc, progress); err != nil {
			return err
		}
		progress("unpacking "+a.file, 0, 0)
		if strings.HasSuffix(a.file, ".zip") {
			err = unzip(arc, out)
		} else {
			err = untar(arc, out)
		}
		if err != nil {
			return fmt.Errorf("unpacking %s: %w", a.file, err)
		}
		os.Remove(arc)
	}
	if _, err := os.Stat(filepath.Join(out, exe("llama-server"))); err != nil {
		return fmt.Errorf("the engine archive has no llama-server: %w", err)
	}
	if err := os.WriteFile(filepath.Join(out, "FLAVOR"), []byte(flavor), 0o644); err != nil {
		return err
	}
	if err := os.RemoveAll(installDir()); err != nil {
		return err
	}
	return os.Rename(out, installDir())
}

// InstalledFlavor names the managed install's build, or "external".
func InstalledFlavor() string {
	if b, err := os.ReadFile(filepath.Join(installDir(), "FLAVOR")); err == nil {
		return string(b)
	}
	return "external"
}

func download(ctx context.Context, a asset, dst string, progress func(string, int64, int64)) error {
	url := "https://github.com/ggml-org/llama.cpp/releases/download/" + Release + "/" + a.file
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("downloading the engine: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("downloading the engine: GitHub replied %s for %s", resp.Status, a.file)
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 1<<20)
	var n int64
	for {
		k, rerr := resp.Body.Read(buf)
		n += int64(k)
		h.Write(buf[:k])
		if _, err := f.Write(buf[:k]); err != nil {
			return err
		}
		progress("downloading "+a.file, n, a.size)
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	if hex.EncodeToString(h.Sum(nil)) != a.sha {
		return fmt.Errorf("%s failed its checksum and was discarded", a.file)
	}
	return f.Close()
}

// entryPath flattens an archive path to its base name; the archives are a
// single directory of files, so this also rules out path traversal.
func entryPath(dir, name string) string {
	return filepath.Join(dir, filepath.Base(filepath.Clean("/"+filepath.ToSlash(name))))
}

func untar(src, dir string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for tr := tar.NewReader(gz); ; {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		p := entryPath(dir, h.Name)
		switch h.Typeflag {
		case tar.TypeReg:
			err = writeFile(p, tr, h.FileInfo().Mode())
		case tar.TypeSymlink:
			if h.Linkname != filepath.Base(h.Linkname) {
				return fmt.Errorf("refusing link %s to %s", h.Name, h.Linkname)
			}
			os.Remove(p)
			err = os.Symlink(h.Linkname, p)
		}
		if err != nil {
			return err
		}
	}
}

func unzip(src, dir string) error {
	z, err := zip.OpenReader(src)
	if err != nil {
		return err
	}
	defer z.Close()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, e := range z.File {
		if !e.Mode().IsRegular() {
			continue
		}
		r, err := e.Open()
		if err != nil {
			return err
		}
		err = writeFile(entryPath(dir, e.Name), r, 0o755)
		r.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func writeFile(p string, r io.Reader, mode os.FileMode) error {
	os.Remove(p)
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode.Perm()|0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Quantize runs llama-quantize from the same install.
func Quantize(src, dst, level string) error {
	bin, err := Find()
	if err != nil {
		return err
	}
	q := filepath.Join(filepath.Dir(bin), exe("llama-quantize"))
	if !regexp.MustCompile(`^[A-Za-z0-9_]+$`).MatchString(level) {
		return fmt.Errorf("invalid quantization level %q", level)
	}
	cmd := exec.Command(q, src, dst, strings.ToUpper(level))
	cmd.Env = libEnv(bin)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("quantizing failed: %w: %s", err, lastLines(string(out), 3))
	}
	return nil
}

func lastLines(s string, n int) string {
	l := strings.Split(strings.TrimSpace(s), "\n")
	return strings.Join(l[max(0, len(l)-n):], "\n")
}
