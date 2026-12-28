// Package api defines the wire types of the native, Ollama-compatible API and a
// small client for it.
package api

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/kstrlai/agent/internal/config"
)

// Duration accepts "5m", seconds as a number, or a negative value for forever.
type Duration struct{ time.Duration }

func (d *Duration) UnmarshalJSON(b []byte) error {
	v, err := config.ParseKeepAlive(strings.Trim(string(b), `"`))
	d.Duration = v
	return err
}

func (d Duration) MarshalJSON() ([]byte, error) {
	if d.Duration < 0 {
		return []byte("-1"), nil
	}
	return json.Marshal(d.Duration.String())
}

// Think is true, false or a level name.
type Think struct {
	Set   bool
	On    bool
	Level string
}

func (t *Think) UnmarshalJSON(b []byte) error {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	switch v := v.(type) {
	case nil:
		*t = Think{}
	case bool:
		*t = Think{Set: true, On: v}
	case string:
		p, err := ParseThink(v)
		*t = p
		return err
	default:
		return fmt.Errorf("think must be a boolean or a level")
	}
	return nil
}

func (t Think) MarshalJSON() ([]byte, error) {
	switch {
	case !t.Set:
		return []byte("null"), nil
	case t.Level != "":
		return json.Marshal(t.Level)
	}
	return json.Marshal(t.On)
}

// ParseThink reads the CLI and UI spelling of a think value.
func ParseThink(s string) (Think, error) {
	switch s = strings.ToLower(strings.TrimSpace(s)); s {
	case "":
		return Think{}, nil
	case "true", "on":
		return Think{Set: true, On: true}, nil
	case "false", "off", "none":
		return Think{Set: true}, nil
	case "minimal", "low", "medium", "high", "xhigh", "max":
		return Think{Set: true, On: true, Level: s}, nil
	}
	return Think{}, fmt.Errorf("invalid think value %q: use true, false, low, medium or high", s)
}

type ToolCallFunction struct {
	Index     int             `json:"index,omitempty"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type ToolCall struct {
	ID       string           `json:"id,omitempty"`
	Function ToolCallFunction `json:"function"`
}

type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	Thinking   string     `json:"thinking,omitempty"`
	Images     [][]byte   `json:"images,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolName   string     `json:"tool_name,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

// Metrics reports what a request cost. Durations are in nanoseconds.
type Metrics struct {
	TotalDuration         time.Duration `json:"total_duration,omitempty"`
	LoadDuration          time.Duration `json:"load_duration,omitempty"`
	PromptEvalCount       int           `json:"prompt_eval_count,omitempty"`
	PromptEvalCachedCount *int          `json:"prompt_eval_cached_count,omitempty"`
	PromptEvalDuration    time.Duration `json:"prompt_eval_duration,omitempty"`
	EvalCount             int           `json:"eval_count,omitempty"`
	EvalDuration          time.Duration `json:"eval_duration,omitempty"`
}

// Rate returns tokens per second, or 0 when it cannot be computed.
func Rate(n int, d time.Duration) float64 {
	if n <= 0 || d <= 0 {
		return 0
	}
	return float64(n) / d.Seconds()
}

// Cached returns the prompt tokens reused from the cache.
func (m Metrics) Cached() int {
	if m.PromptEvalCachedCount == nil {
		return 0
	}
	return *m.PromptEvalCachedCount
}

// PromptRate is the speed of the prompt tokens actually evaluated.
func (m Metrics) PromptRate() float64 {
	return Rate(m.PromptEvalCount-m.Cached(), m.PromptEvalDuration)
}

// EvalRate is generated tokens per second.
func (m Metrics) EvalRate() float64 { return Rate(m.EvalCount, m.EvalDuration) }

// Live is progress within a streamed reply, sent to clients that ask for it
// with the X-Corral-Live header.
type Live struct {
	PromptDone  int     `json:"prompt_done,omitempty"`
	PromptTotal int     `json:"prompt_total,omitempty"`
	Tokens      int     `json:"tokens,omitempty"`
	TPS         float64 `json:"tps,omitempty"`
	TPSNow      float64 `json:"tps_now,omitempty"`
}

type ChatRequest struct {
	Model           string            `json:"model"`
	Messages        []Message         `json:"messages"`
	Stream          *bool             `json:"stream,omitempty"`
	Format          json.RawMessage   `json:"format,omitempty"`
	KeepAlive       *Duration         `json:"keep_alive,omitempty"`
	Tools           []json.RawMessage `json:"tools,omitempty"`
	Options         map[string]any    `json:"options,omitempty"`
	Think           Think             `json:"think,omitzero"`
	Truncate        *bool             `json:"truncate,omitempty"`
	Shift           *bool             `json:"shift,omitempty"`
	Logprobs        bool              `json:"logprobs,omitempty"`
	TopLogprobs     int               `json:"top_logprobs,omitempty"`
	DebugRenderOnly bool              `json:"_debug_render_only,omitempty"`
}

type TokenLogprob struct {
	Token   string  `json:"token"`
	Logprob float64 `json:"logprob"`
	Bytes   []int   `json:"bytes,omitempty"`
}

type Logprob struct {
	TokenLogprob
	TopLogprobs []TokenLogprob `json:"top_logprobs,omitempty"`
}

type ChatResponse struct {
	Model      string         `json:"model"`
	CreatedAt  time.Time      `json:"created_at"`
	Message    Message        `json:"message"`
	Done       bool           `json:"done"`
	DoneReason string         `json:"done_reason,omitempty"`
	Logprobs   []Logprob      `json:"logprobs,omitempty"`
	DebugInfo  map[string]any `json:"_debug_info,omitempty"`
	Live       *Live          `json:"live,omitempty"`
	Metrics
}

type GenerateRequest struct {
	Model           string          `json:"model"`
	Prompt          string          `json:"prompt"`
	Suffix          string          `json:"suffix,omitempty"`
	System          string          `json:"system,omitempty"`
	Template        string          `json:"template,omitempty"`
	Context         []int           `json:"context,omitempty"`
	Stream          *bool           `json:"stream,omitempty"`
	Raw             bool            `json:"raw,omitempty"`
	Format          json.RawMessage `json:"format,omitempty"`
	KeepAlive       *Duration       `json:"keep_alive,omitempty"`
	Images          [][]byte        `json:"images,omitempty"`
	Options         map[string]any  `json:"options,omitempty"`
	Think           Think           `json:"think,omitzero"`
	Truncate        *bool           `json:"truncate,omitempty"`
	Shift           *bool           `json:"shift,omitempty"`
	Logprobs        bool            `json:"logprobs,omitempty"`
	TopLogprobs     int             `json:"top_logprobs,omitempty"`
	DebugRenderOnly bool            `json:"_debug_render_only,omitempty"`
}

type GenerateResponse struct {
	Model      string         `json:"model"`
	CreatedAt  time.Time      `json:"created_at"`
	Response   string         `json:"response"`
	Thinking   string         `json:"thinking,omitempty"`
	Done       bool           `json:"done"`
	DoneReason string         `json:"done_reason,omitempty"`
	Context    []int          `json:"context,omitempty"`
	Logprobs   []Logprob      `json:"logprobs,omitempty"`
	DebugInfo  map[string]any `json:"_debug_info,omitempty"`
	Live       *Live          `json:"live,omitempty"`
	Metrics
}

type EmbedRequest struct {
	Model      string         `json:"model"`
	Input      any            `json:"input"`
	KeepAlive  *Duration      `json:"keep_alive,omitempty"`
	Truncate   *bool          `json:"truncate,omitempty"`
	Dimensions int            `json:"dimensions,omitempty"`
	Options    map[string]any `json:"options,omitempty"`
}

type EmbedResponse struct {
	Model           string        `json:"model"`
	Embeddings      [][]float32   `json:"embeddings"`
	TotalDuration   time.Duration `json:"total_duration,omitempty"`
	LoadDuration    time.Duration `json:"load_duration,omitempty"`
	PromptEvalCount int           `json:"prompt_eval_count,omitempty"`
}

type ModelDetails struct {
	ParentModel       string   `json:"parent_model"`
	Format            string   `json:"format"`
	Family            string   `json:"family"`
	Families          []string `json:"families"`
	ParameterSize     string   `json:"parameter_size"`
	QuantizationLevel string   `json:"quantization_level"`
	ContextLength     int      `json:"context_length,omitempty"`
	EmbeddingLength   int      `json:"embedding_length,omitempty"`
}

type ListModel struct {
	Name         string       `json:"name"`
	Model        string       `json:"model"`
	ModifiedAt   time.Time    `json:"modified_at"`
	Size         int64        `json:"size"`
	Digest       string       `json:"digest"`
	Details      ModelDetails `json:"details"`
	Capabilities []string     `json:"capabilities,omitempty"`
}

type ListResponse struct {
	Models []ListModel `json:"models"`
}

type ProcessModel struct {
	Name          string       `json:"name"`
	Model         string       `json:"model"`
	Size          int64        `json:"size"`
	Digest        string       `json:"digest"`
	Details       ModelDetails `json:"details"`
	ExpiresAt     time.Time    `json:"expires_at"`
	SizeVRAM      int64        `json:"size_vram"`
	ContextLength int          `json:"context_length"`
}

type ProcessResponse struct {
	Models []ProcessModel `json:"models"`
}

type ShowRequest struct {
	Model   string `json:"model"`
	Name    string `json:"name,omitempty"`
	Verbose bool   `json:"verbose,omitempty"`
}

type ShowResponse struct {
	License       string         `json:"license,omitempty"`
	Modelfile     string         `json:"modelfile,omitempty"`
	Parameters    string         `json:"parameters,omitempty"`
	Template      string         `json:"template,omitempty"`
	System        string         `json:"system,omitempty"`
	Details       ModelDetails   `json:"details"`
	Messages      []Message      `json:"messages,omitempty"`
	ModelInfo     map[string]any `json:"model_info"`
	ProjectorInfo map[string]any `json:"projector_info,omitempty"`
	Tensors       any            `json:"tensors,omitempty"`
	Capabilities  []string       `json:"capabilities,omitempty"`
	ModifiedAt    time.Time      `json:"modified_at,omitzero"`
}

type CreateRequest struct {
	Model      string            `json:"model"`
	Name       string            `json:"name,omitempty"`
	From       string            `json:"from,omitempty"`
	Files      map[string]string `json:"files,omitempty"`
	Adapters   map[string]string `json:"adapters,omitempty"`
	Template   string            `json:"template,omitempty"`
	System     string            `json:"system,omitempty"`
	License    any               `json:"license,omitempty"`
	Parameters map[string]any    `json:"parameters,omitempty"`
	Messages   []Message         `json:"messages,omitempty"`
	Quantize   string            `json:"quantize,omitempty"`
	Stream     *bool             `json:"stream,omitempty"`
}

type PullRequest struct {
	Model    string `json:"model"`
	Name     string `json:"name,omitempty"`
	Insecure bool   `json:"insecure,omitempty"`
	Stream   *bool  `json:"stream,omitempty"`
}

type CopyRequest struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
}

type ProgressResponse struct {
	Status    string `json:"status"`
	Digest    string `json:"digest,omitempty"`
	Total     int64  `json:"total,omitempty"`
	Completed int64  `json:"completed,omitempty"`
	Error     string `json:"error,omitempty"`
}
