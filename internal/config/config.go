// Package config resolves settings. Precedence is environment variable, then
// the settings file written by the web UI, then the built-in default.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Version is overridden at build time with -ldflags "-X ...config.Version=v1".
var Version = "0.1.0"

const DefaultPort = "11435"

// Settings is the user-editable state shown on the Settings page.
type Settings struct {
	Expose        bool   `json:"expose"`
	ModelsDir     string `json:"models_dir"`
	ContextLength int    `json:"context_length"` // 0 = automatic
	KeepAlive     string `json:"keep_alive"`
	NumParallel   int    `json:"num_parallel"`
	Offline       bool   `json:"offline"` // disables web search, fetch and catalog lookups

	// SearchProvider is "", "searxng", "brave" or "ollama".
	SearchProvider string `json:"search_provider"`
	SearchURL      string `json:"search_url"`
	SearchKey      string `json:"search_key"`

	// ClaudeModel answers requests for claude-* names that are not installed.
	ClaudeModel string `json:"claude_model"`

	SelectedModel string `json:"selected_model"`
	Think         string `json:"think"` // "", "true", "false", "low", "medium", "high"
	WebSearch     bool   `json:"web_search"`
	SystemPrompt  string `json:"system_prompt"`
}

func env(name string) string { return strings.TrimSpace(os.Getenv("CORRAL_" + name)) }

func envBool(name string) bool {
	v := env(name)
	if v == "" {
		return false
	}
	b, err := strconv.ParseBool(v)
	return err != nil || b
}

func envInt(name string) (int, bool) {
	n, err := strconv.Atoi(env(name))
	return n, err == nil
}

// Home is the directory for settings, chats, the engine and, by default, models.
func Home() string {
	if v := env("HOME"); v != "" {
		return v
	}
	h, err := os.UserHomeDir()
	if err != nil {
		h = "."
	}
	return filepath.Join(h, ".corral")
}

var (
	mu     sync.Mutex
	cached *Settings
)

func settingsPath() string { return filepath.Join(Home(), "settings.json") }

// Load returns the current settings.
func Load() Settings {
	mu.Lock()
	defer mu.Unlock()
	if cached == nil {
		s := Settings{}
		if b, err := os.ReadFile(settingsPath()); err == nil {
			_ = json.Unmarshal(b, &s)
		}
		cached = &s
	}
	return *cached
}

// Save validates and persists settings.
func Save(s Settings) error {
	if s.ContextLength < 0 || s.NumParallel < 0 {
		return errors.New("context length and parallel requests cannot be negative")
	}
	if s.KeepAlive != "" {
		if _, err := ParseKeepAlive(s.KeepAlive); err != nil {
			return err
		}
	}
	switch s.SearchProvider {
	case "", "searxng", "brave", "ollama":
	default:
		return fmt.Errorf("unknown search provider %q", s.SearchProvider)
	}
	if s.SearchProvider == "searxng" {
		if u, err := url.Parse(s.SearchURL); err != nil || u.Host == "" {
			return errors.New("SearXNG needs a full URL, such as http://localhost:8080")
		}
	}
	if s.ModelsDir != "" {
		if !filepath.IsAbs(s.ModelsDir) {
			return errors.New("model location must be an absolute path")
		}
		if err := os.MkdirAll(s.ModelsDir, 0o755); err != nil {
			return err
		}
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	mu.Lock()
	defer mu.Unlock()
	// 0600: the file can hold a search API key.
	if err := WriteFileAtomic(settingsPath(), b, 0o600); err != nil {
		return err
	}
	cached = &s
	return nil
}

// WriteFileAtomic writes through a temporary file so readers never see a
// partial write.
func WriteFileAtomic(path string, b []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err == nil {
		err = f.Chmod(mode)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// ModelsDir is where manifests and blobs live. The layout matches Ollama's, so
// it can be pointed at an existing ~/.ollama/models.
func ModelsDir() string {
	if v := env("MODELS"); v != "" {
		return v
	}
	if v := Load().ModelsDir; v != "" {
		return v
	}
	return filepath.Join(Home(), "models")
}

func splitHost(v string) (scheme, host, port string) {
	scheme, port = "http", DefaultPort
	if s, rest, ok := strings.Cut(v, "://"); ok {
		scheme, v = s, rest
		if s == "https" {
			port = "443"
		}
	}
	v, _, _ = strings.Cut(v, "/")
	if h, p, err := net.SplitHostPort(v); err == nil {
		host = h
		if p != "" {
			port = p
		}
	} else {
		host = strings.Trim(v, "[]")
	}
	return
}

// ListenAddr is the address the server binds.
func ListenAddr() string {
	if v := env("HOST"); v != "" {
		_, h, p := splitHost(v)
		return net.JoinHostPort(h, p)
	}
	if Load().Expose {
		return net.JoinHostPort("0.0.0.0", DefaultPort)
	}
	return net.JoinHostPort("127.0.0.1", DefaultPort)
}

// ClientURL is the base URL clients use to reach the server.
func ClientURL() string {
	scheme, h, p := splitHost(env("HOST"))
	if h == "" || h == "0.0.0.0" || h == "::" {
		h = "127.0.0.1"
	}
	return scheme + "://" + net.JoinHostPort(h, p)
}

// HostFromEnv reports whether the environment pins the bind address.
func HostFromEnv() bool { return env("HOST") != "" }

// ContextLength is the configured default context, or 0 for automatic.
func ContextLength() int {
	if n, ok := envInt("CONTEXT_LENGTH"); ok && n > 0 {
		return n
	}
	return Load().ContextLength
}

// NumParallel is how many requests one model serves at once.
func NumParallel() int {
	if n, ok := envInt("NUM_PARALLEL"); ok && n > 0 {
		return n
	}
	return max(1, Load().NumParallel)
}

// MaxLoadedModels bounds how many models stay in memory together.
func MaxLoadedModels() int {
	if n, ok := envInt("MAX_LOADED_MODELS"); ok && n > 0 {
		return n
	}
	return 3
}

// MaxQueue bounds requests in flight or waiting before the server answers 503.
func MaxQueue() int {
	if n, ok := envInt("MAX_QUEUE"); ok && n > 0 {
		return n
	}
	return 512
}

// ParseKeepAlive accepts Go durations and bare seconds. Negative means forever.
func ParseKeepAlive(s string) (time.Duration, error) {
	if n, err := strconv.ParseFloat(s, 64); err == nil {
		return time.Duration(n * float64(time.Second)), nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid keep-alive %q: use a duration such as 5m, seconds, or -1 for forever", s)
	}
	return d, nil
}

// KeepAlive is how long an idle model stays loaded.
func KeepAlive() time.Duration {
	for _, v := range []string{env("KEEP_ALIVE"), Load().KeepAlive} {
		if v != "" {
			if d, err := ParseKeepAlive(v); err == nil {
				return d
			}
		}
	}
	return 5 * time.Minute
}

// LoadTimeout bounds how long a model may take to load.
func LoadTimeout() time.Duration {
	if d, err := time.ParseDuration(env("LOAD_TIMEOUT")); err == nil && d > 0 {
		return d
	}
	return 10 * time.Minute
}

func Debug() bool          { return envBool("DEBUG") }
func NoHistory() bool      { return envBool("NOHISTORY") }
func UIRemote() bool       { return envBool("UI_REMOTE") }
func APIKey() string       { return env("API_KEY") }
func EnginePath() string   { return env("ENGINE") }
func EngineFlavor() string { return env("ENGINE_FLAVOR") }
func KVCacheType() string  { return env("KV_CACHE_TYPE") }
func FlashAttention() string {
	if env("FLASH_ATTENTION") == "" {
		return ""
	}
	if envBool("FLASH_ATTENTION") {
		return "on"
	}
	return "off"
}

// Origins are extra browser origins allowed to call the API.
func Origins() []string {
	var out []string
	for _, o := range strings.Split(env("ORIGINS"), ",") {
		if o = strings.TrimSpace(o); o != "" {
			out = append(out, o)
		}
	}
	return out
}

// EnvHelp documents the environment variables for `corral serve --help`.
const EnvHelp = `Environment variables:
  CORRAL_HOST               Address to bind and to connect to (default 127.0.0.1:11435)
  CORRAL_MODELS             Model directory; can point at an existing ~/.ollama/models
  CORRAL_HOME               Settings, chats and engine directory (default ~/.corral)
  CORRAL_CONTEXT_LENGTH     Default context length (default: chosen from GPU memory)
  CORRAL_KEEP_ALIVE         How long idle models stay loaded (default 5m, -1 = forever)
  CORRAL_NUM_PARALLEL       Parallel requests per model (default 1)
  CORRAL_MAX_LOADED_MODELS  Models kept in memory at once (default 3)
  CORRAL_MAX_QUEUE          Requests accepted before returning 503 (default 512)
  CORRAL_LOAD_TIMEOUT       Time allowed for a model to load (default 10m)
  CORRAL_FLASH_ATTENTION    1 or 0 to force flash attention on or off
  CORRAL_KV_CACHE_TYPE      KV cache type: f16, q8_0 or q4_0
  CORRAL_ORIGINS            Extra allowed browser origins, comma separated
  CORRAL_API_KEY            Require this key from non-local clients
  CORRAL_UI_REMOTE          1 to allow the web UI from other machines
  CORRAL_ENGINE             Path to a llama-server binary to use
  CORRAL_ENGINE_FLAVOR      Engine build to install: cpu, vulkan, cuda12, cuda13 or metal
  CORRAL_NOHISTORY          Do not save prompt history
  CORRAL_DEBUG              Verbose logging`
