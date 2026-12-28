// Package gguftest builds tiny GGUF headers for tests.
package gguftest

import (
	"bytes"
	"encoding/binary"
)

// Model returns a header for a chat model: one 32x8 tensor and enough metadata
// to be recognised. A template mentioning "tools" gains tool support.
func Model(name, template string) []byte {
	var b bytes.Buffer
	le := func(v any) { _ = binary.Write(&b, binary.LittleEndian, v) }
	str := func(s string) { le(uint64(len(s))); b.WriteString(s) }
	b.WriteString("GGUF")
	le(uint32(3))
	le(uint64(1)) // tensors
	texts := [][2]string{{"general.architecture", "llama"}, {"general.name", name}, {"tokenizer.chat_template", template}}
	nums := map[string]uint32{"llama.context_length": 4096, "llama.block_count": 2, "llama.embedding_length": 32,
		"llama.attention.head_count": 4, "llama.attention.head_count_kv": 2, "general.file_type": 15}
	le(uint64(len(texts) + len(nums)))
	for _, kv := range texts {
		str(kv[0])
		le(uint32(8))
		str(kv[1])
	}
	for k, v := range nums {
		str(k)
		le(uint32(4))
		le(v)
	}
	str("token_embd.weight")
	le(uint32(2))
	le(uint64(32))
	le(uint64(8))
	le(uint32(0))
	le(uint64(0))
	return b.Bytes()
}
