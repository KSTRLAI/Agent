package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	DefaultHost      = "registry.ollama.ai"
	DefaultNamespace = "library"
	DefaultTag       = "latest"
)

// Name is a fully qualified model reference: host/namespace/model:tag.
type Name struct{ Host, Namespace, Model, Tag string }

// Parts must start with a word character, which also rules out "." and "..".
var (
	partRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	hostRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.:-]{0,349}$`)
)

// ErrBadName means a string cannot name a model.
var ErrBadName = errors.New("invalid model name")

// ParseName fills in defaults: "qwen3" becomes
// registry.ollama.ai/library/qwen3:latest.
func ParseName(s string) (Name, error) {
	bad := fmt.Errorf("%w %q", ErrBadName, s)
	s = strings.TrimSpace(s)
	if _, rest, ok := strings.Cut(s, "://"); ok {
		s = rest
	}
	n := Name{Host: DefaultHost, Namespace: DefaultNamespace, Tag: DefaultTag}
	if i := strings.LastIndex(s, ":"); i > strings.LastIndex(s, "/") {
		s, n.Tag = s[:i], s[i+1:]
	}
	switch p := strings.Split(s, "/"); len(p) {
	case 1:
		n.Model = p[0]
	case 2:
		n.Namespace, n.Model = p[0], p[1]
	case 3:
		n.Host, n.Namespace, n.Model = p[0], p[1], p[2]
	default:
		return Name{}, bad
	}
	if h := strings.ToLower(n.Host); h == "huggingface.co" || h == "hf.co" {
		n.Host = "hf.co"
	}
	if !hostRE.MatchString(n.Host) || !partRE.MatchString(n.Namespace) || !partRE.MatchString(n.Model) || !partRE.MatchString(n.Tag) {
		return Name{}, bad
	}
	return n, nil
}

// String is the shortest unambiguous form, always with a tag.
func (n Name) String() string {
	s := n.Model + ":" + n.Tag
	if n.Namespace != DefaultNamespace || n.Host != DefaultHost {
		s = n.Namespace + "/" + s
	}
	if n.Host != DefaultHost {
		s = n.Host + "/" + s
	}
	return s
}

func (n Name) path() string {
	// Colons in host:port are not valid in Windows paths.
	return filepath.Join(strings.ReplaceAll(n.Host, ":", "+"), n.Namespace, n.Model, n.Tag)
}

func (n Name) equalFold(o Name) bool {
	return strings.EqualFold(n.Host, o.Host) && strings.EqualFold(n.Namespace, o.Namespace) &&
		strings.EqualFold(n.Model, o.Model) && strings.EqualFold(n.Tag, o.Tag)
}
