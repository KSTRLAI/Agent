package gguf_test

import (
	"bytes"
	"testing"

	"github.com/kstrlai/agent/internal/gguf"
	"github.com/kstrlai/agent/internal/gguf/gguftest"
)

func TestParse(t *testing.T) {
	b := gguftest.Model("tiny", "{{ messages }}")
	g, err := gguf.Parse(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if g.Arch() != "llama" || g.ContextLength() != 4096 || g.Parameters != 256 || g.Quantization() != "Q4_K_M" {
		t.Fatalf("got %s %d %d %s", g.Arch(), g.ContextLength(), g.Parameters, g.Quantization())
	}
	// 2 layers, 2 KV heads of 8 dimensions, keys and values in 16 bits.
	if n := g.KVBytesPerToken(); n != 2*2*8*2*2 {
		t.Errorf("KV bytes per token = %d", n)
	}
}

func TestParseRejectsDamage(t *testing.T) {
	b := gguftest.Model("tiny", "x")
	for n := range len(b) {
		if _, err := gguf.Parse(bytes.NewReader(b[:n])); err == nil {
			t.Fatalf("accepted a file cut at %d of %d bytes", n, len(b))
		}
	}
	huge := bytes.Clone(b)
	for i := 16; i < 24; i++ {
		huge[i] = 0xff // metadata count
	}
	if _, err := gguf.Parse(bytes.NewReader(huge)); err == nil {
		t.Error("accepted an absurd metadata count")
	}
}
