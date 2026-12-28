package engine

import (
	"strings"
	"testing"
)

func TestMemoryFromLog(t *testing.T) {
	r := &Runner{mem: map[string]float64{}}
	r.readLog(strings.NewReader(`load_tensors:        CUDA0 model buffer size =   900.00 MiB
load_tensors: offloaded 20/25 layers to GPU
load_tensors:          AMX model buffer size =   200.00 MiB
load_tensors:   CPU_Mapped model buffer size =   100.00 MiB
load_tensors:        CUDA0 model buffer size =   300.00 MiB
llama_kv_cache:      CUDA0 KV buffer size =    24.00 MiB
sched_reserve:  CUDA_Host compute buffer size =    16.00 MiB
`))
	// The first line belongs to a trial load and must not count.
	if total, vram := r.Memory(); total != 640<<20 || vram != 324<<20 {
		t.Errorf("total %d MiB, GPU %d MiB", total>>20, vram>>20)
	}
}
