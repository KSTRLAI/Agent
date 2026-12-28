package cli

import (
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestWrapper(t *testing.T) {
	var b strings.Builder
	o := &wrapper{w: &b, width: 20}
	for _, r := range "the quick brown fox jumps over\n\nthe lazy dog " + strings.Repeat("x", 45) + " 牛牛牛牛牛牛牛牛牛牛牛牛" {
		o.write(string(r))
	}
	o.flush()
	for _, l := range strings.Split(b.String(), "\n") {
		n := 0
		for _, r := range l {
			n += runeWidth(r)
		}
		if n > 20 {
			t.Errorf("line of %d columns: %q", n, l)
		}
	}
	if s := strings.Join(strings.Fields(b.String()), " "); !strings.HasPrefix(s, "the quick brown fox jumps over the lazy dog x") {
		t.Errorf("text changed: %q", s)
	}
}

func TestParse(t *testing.T) {
	fs := flag.NewFlagSet("x", flag.ContinueOnError)
	v := fs.Bool("verbose", false, "")
	n := fs.Int("n", 0, "")
	pos, err := parse(fs, []string{"model", "--verbose", "hello", "-n", "3", "--", "-raw"})
	if err != nil || !*v || *n != 3 || !reflect.DeepEqual(pos, []string{"model", "hello", "-raw"}) {
		t.Error(pos, *v, *n, err)
	}
}

func TestAttach(t *testing.T) {
	p := filepath.Join(t.TempDir(), "my cow.png")
	if err := os.WriteFile(p, []byte("png"), 0o600); err != nil {
		t.Fatal(err)
	}
	text, images, err := attach("what is '" + p + "' and logo.png?")
	if err != nil || len(images) != 1 || text != "what is  and logo.png?" {
		t.Errorf("%q %d %v", text, len(images), err)
	}
}
