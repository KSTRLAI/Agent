package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kstrlai/agent/internal/api"
	"github.com/kstrlai/agent/internal/config"
	"github.com/kstrlai/agent/internal/gguf/gguftest"
)

// The test binary doubles as the engine, so these tests cover everything from
// the HTTP API to process supervision without a real model.
func TestMain(m *testing.M) {
	if os.Getenv("CORRAL_TEST_ENGINE") != "" && slices.Contains(os.Args, "--port") {
		fakeEngine(os.Args[slices.Index(os.Args, "--port")+1])
	}
	os.Exit(m.Run())
}

func fakeEngine(port string) {
	http.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"status":"ok"}`) })
	http.HandleFunc("/v1/chat/completions/input_tokens", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"input_tokens":7}`) })
	http.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
			Tools []any `json:"tools"`
		}
		_ = json.NewDecoder(r.Body).Decode(&q)
		last := q.Messages[len(q.Messages)-1]
		text := fmt.Sprint(last.Content)
		if len(q.Messages) > 6 {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":{"code":400,"message":"too long","type":"exceed_context_size_error","n_prompt_tokens":9000,"n_ctx":4096}}`)
			return
		}
		if text == "crash" {
			os.Exit(3)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(delta any, finish any, n int) {
			b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
				"timings": map[string]any{"cache_n": 2, "prompt_n": 5, "prompt_ms": 50, "predicted_n": n, "predicted_ms": float64(n) * 20}})
			fmt.Fprintf(w, "data: %s\n\n", b)
			w.(http.Flusher).Flush()
		}
		if len(q.Tools) > 0 && last.Role != "tool" {
			call := func(m map[string]any) any { return map[string]any{"tool_calls": []any{m}} }
			send(call(map[string]any{"index": 0, "id": "c1", "type": "function", "function": map[string]any{"name": "look", "arguments": ""}}), nil, 1)
			send(call(map[string]any{"index": 0, "function": map[string]any{"arguments": `{"at":`}}), nil, 2)
			send(call(map[string]any{"index": 0, "function": map[string]any{"arguments": `"cow"}`}}), nil, 3)
			send(map[string]any{}, "tool_calls", 4)
		} else {
			send(map[string]any{"reasoning_content": "hmm"}, nil, 1)
			words := []string{"you ", "said ", text}
			if text == "slow" {
				words = slices.Repeat([]string{"moo "}, 200)
			}
			for i, s := range words {
				time.Sleep(10 * time.Millisecond)
				send(map[string]any{"content": s}, nil, i+2)
			}
			send(map[string]any{}, "stop", 5)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	log.Fatal(http.ListenAndServe("127.0.0.1:"+port, nil))
}

func setup(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	t.Setenv("CORRAL_HOME", t.TempDir())
	t.Setenv("CORRAL_MODELS", "")
	t.Setenv("CORRAL_API_KEY", "")
	t.Setenv("CORRAL_ENGINE", os.Args[0])
	t.Setenv("CORRAL_TEST_ENGINE", "1")
	if err := config.Save(config.Settings{}); err != nil { // forget an earlier test's settings
		t.Fatal(err)
	}
	s := New()
	l, err := s.store.WriteBlob(bytes.NewReader(gguftest.Model("tiny", "{% if tools %}{% endif %}<think>{{ enable_thinking }}")), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.Create(api.CreateRequest{Model: "tiny", Files: map[string]string{"m.gguf": l.Digest}}, nil, func(string) {}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(func() { ts.Close(); s.sched.Close() })
	return s, ts
}

func post(t *testing.T, url, body string) (int, string) {
	t.Helper()
	r, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	return r.StatusCode, string(b)
}

func TestNativeChat(t *testing.T) {
	s, ts := setup(t)
	code, b := post(t, ts.URL+"/api/chat", `{"model":"tiny","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
	var r api.ChatResponse
	if err := json.Unmarshal([]byte(b), &r); err != nil || code != 200 {
		t.Fatal(code, b)
	}
	if r.Message.Content != "you said hi" || r.Message.Thinking != "hmm" || !r.Done || r.EvalCount != 5 || r.PromptEvalCount != 7 || r.Cached() != 2 {
		t.Errorf("%s", b)
	}
	if v := r.EvalRate(); v < 49 || v > 51 {
		t.Errorf("%.1f tok/s, want 50", v)
	}
	if n := len(s.sched.Loaded()); n != 1 {
		t.Errorf("%d models loaded", n)
	}
	post(t, ts.URL+"/api/chat", `{"model":"tiny","keep_alive":0}`)
	for i := 0; len(s.sched.Loaded()) > 0; i++ {
		if i == 50 {
			t.Fatal("keep_alive 0 did not unload")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if s.sched.LoadsOK.Load() != 1 {
		t.Error("loaded more than once")
	}
}

func TestErrors(t *testing.T) {
	_, ts := setup(t)
	for body, want := range map[string]int{
		`{"model":"nope","messages":[{"role":"user","content":"x"}]}`: 404, `{"model":"../../etc","messages":[]}`: 400, `{`: 400,
	} {
		if code, b := post(t, ts.URL+"/api/chat", body); code != want {
			t.Errorf("%s: %d %s, want %d", body, code, b, want)
		}
	}
	// An engine crash is reported, and the next request gets a new engine.
	if code, b := post(t, ts.URL+"/api/chat", `{"model":"tiny","stream":false,"messages":[{"role":"user","content":"crash"}]}`); code < 500 {
		t.Error(code, b)
	}
	if code, b := post(t, ts.URL+"/api/chat", `{"model":"tiny","stream":false,"messages":[{"role":"user","content":"hi"}]}`); code != 200 {
		t.Error("after a crash:", code, b)
	}
}

func TestLongConversationIsTrimmed(t *testing.T) {
	_, ts := setup(t)
	msgs := []api.Message{}
	for i := range 21 {
		msgs = append(msgs, api.Message{Role: []string{"user", "assistant"}[i%2], Content: fmt.Sprint("m", i)})
	}
	b, _ := json.Marshal(api.ChatRequest{Model: "tiny", Messages: msgs})
	if code, out := post(t, ts.URL+"/api/chat", string(b)); code != 200 || !strings.Contains(out, "m20") {
		t.Error(code, out)
	}
	no := false
	b, _ = json.Marshal(api.ChatRequest{Model: "tiny", Messages: msgs, Truncate: &no})
	if code, out := post(t, ts.URL+"/api/chat", string(b)); code != 400 {
		t.Error("truncate=false:", code, out)
	}
}

func TestAnthropic(t *testing.T) {
	_, ts := setup(t)
	// claude-* names need a configured or loaded stand-in.
	req := `{"model":"claude-sonnet","max_tokens":5,"messages":[{"role":"user","content":"x"}]}`
	code, b := post(t, ts.URL+"/v1/messages", req)
	if code != 404 || !strings.Contains(b, "not_found_error") {
		t.Error(code, b)
	}
	code, b = post(t, ts.URL+"/v1/messages", `{"model":"tiny","max_tokens":50,"stream":true,"system":[{"type":"text","text":"s"}],
		"tools":[{"name":"look","input_schema":{"type":"object","properties":{"at":{"type":"string"}}}}],"messages":[{"role":"user","content":"look"}]}`)
	if code != 200 {
		t.Fatal(code, b)
	}
	events, args := []string{}, ""
	for _, l := range strings.Split(b, "\n") {
		if e, ok := strings.CutPrefix(l, "event: "); ok && e != "ping" {
			events = append(events, e)
		}
		if d, ok := strings.CutPrefix(l, "data: "); ok {
			var v struct {
				Delta struct {
					JSON string `json:"partial_json"`
				} `json:"delta"`
			}
			_ = json.Unmarshal([]byte(d), &v)
			args += v.Delta.JSON
		}
	}
	if events = slices.Compact(events); strings.Join(events, " ") != "message_start content_block_start content_block_delta content_block_stop message_delta message_stop" {
		t.Error(events)
	}
	if args != `{"at":"cow"}` || !strings.Contains(b, `"stop_reason":"tool_use"`) {
		t.Error(args, b)
	}
	_, b = post(t, ts.URL+"/v1/messages", `{"model":"tiny","max_tokens":50,"messages":[{"role":"user","content":"look"},
		{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"look","input":{"at":"cow"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"brown"}]}]}`)
	if !strings.Contains(b, "you said brown") || !strings.Contains(b, `"end_turn"`) {
		t.Error(b)
	}
	if _, b = post(t, ts.URL+"/v1/messages/count_tokens", `{"model":"tiny","messages":[{"role":"user","content":"x"}]}`); !strings.Contains(b, `"input_tokens":7`) {
		t.Error(b)
	}
	if err := config.Save(config.Settings{ClaudeModel: "tiny"}); err != nil {
		t.Fatal(err)
	}
	if code, b = post(t, ts.URL+"/v1/messages", req); code != 200 {
		t.Error(code, b)
	}
}

func TestOpenAI(t *testing.T) {
	s, ts := setup(t)
	code, b := post(t, ts.URL+"/v1/chat/completions", `{"model":"tiny","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if code != 200 || !strings.Contains(b, `"content":"said "`) || !strings.HasSuffix(strings.TrimSpace(b), "data: [DONE]") {
		t.Error(code, b)
	}
	if r := s.hub.Snapshot(1).Recent; len(r) != 1 || r[0].Tokens != 5 || r[0].State != "done" {
		t.Errorf("not tracked: %+v", r)
	}
}

func TestLiveSpeed(t *testing.T) {
	s, ts := setup(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = http.Post(ts.URL+"/api/chat", "", strings.NewReader(`{"model":"tiny","messages":[{"role":"user","content":"slow"}]}`))
	}()
	var seen float64
	for i := 0; i < 300 && (seen < 49 || seen > 51); i++ {
		time.Sleep(10 * time.Millisecond)
		if a := s.hub.Snapshot(0).Active; len(a) == 1 {
			seen = a[0].TPSNow
		}
	}
	if seen < 49 || seen > 51 {
		t.Errorf("live speed %.1f, want 50", seen)
	}
	<-done
}

func TestUIChat(t *testing.T) {
	_, ts := setup(t)
	send := func(body string) string {
		code, b := post(t, ts.URL+"/ui/api/chats/abcd1234/send", body)
		if code != 200 {
			t.Fatal(code, b)
		}
		return b
	}
	b := send(`{"model":"tiny","content":"hi","think":null,"attachments":[{"name":"a.txt","type":"text","data":"Q09X"}]}`)
	if !strings.Contains(b, `"type":"done"`) || !strings.Contains(b, `"tps_now"`) || !strings.Contains(b, "COW") {
		t.Error(b)
	}
	send(`{"model":"tiny","content":"again"}`)
	send(`{"model":"tiny","content":"edited","index":2}`)
	c, err := readChat("abcd1234")
	if err != nil || len(c.Messages) != 4 || c.Messages[3].Content != "you said edited" || c.Messages[3].Stats.Tokens != 5 {
		t.Fatalf("%+v %v", c, err)
	}
	if code, _ := post(t, ts.URL+"/ui/api/chats/..%2F..%2Fx/send", `{"model":"tiny","content":"x"}`); code == 200 {
		t.Error("chat id escaped its directory")
	}
	if code, b := post(t, ts.URL+"/ui/api/settings", `{"search_provider":"brave","search_key":"sekrit"}`); code != 200 || strings.Contains(b, "sekrit") {
		t.Error("search key sent back:", code, b)
	}
	post(t, ts.URL+"/ui/api/settings", `{"think":"high"}`)
	if v := config.Load(); v.SearchKey != "sekrit" || v.Think != "high" {
		t.Errorf("settings were not merged: %+v", v)
	}
}

func TestGuard(t *testing.T) {
	s, _ := setup(t)
	h := s.Handler()
	call := func(remote, host string, hdr ...string) int {
		r := httptest.NewRequest("GET", "http://"+host+"/api/tags", nil)
		r.RemoteAddr = remote
		for i := 0; i < len(hdr); i += 2 {
			r.Header.Set(hdr[i], hdr[i+1])
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	const local, lan = "127.0.0.1:9", "192.168.1.9:9"
	if c := call(local, "localhost", "Origin", "https://evil.example"); c != 403 {
		t.Error("foreign origin:", c)
	}
	if c := call(local, "localhost", "Origin", "http://localhost:3000"); c != 200 {
		t.Error("local origin:", c)
	}
	t.Setenv("CORRAL_API_KEY", "k")
	if c := call(lan, "10.0.0.1"); c != 401 {
		t.Error("remote without key:", c)
	}
	if c := call(lan, "10.0.0.1", "Authorization", "Bearer k"); c != 200 {
		t.Error("remote with key:", c)
	}
	r := httptest.NewRequest("GET", "/ui/api/chats", nil)
	r.RemoteAddr = lan
	r.Header.Set("X-Api-Key", "k")
	w := httptest.NewRecorder()
	if h.ServeHTTP(w, r); w.Code != 403 {
		t.Error("remote UI:", w.Code)
	}
}

func TestWebFetchRefusesPrivateAddresses(t *testing.T) {
	setup(t)
	for _, u := range []string{"http://127.0.0.1:1/", "http://169.254.169.254/latest", "http://10.0.0.1/", "http://[::1]/", "file:///etc/passwd", "http://localhost/"} {
		if _, err := webFetch(t.Context(), u); err == nil {
			t.Errorf("fetched %s", u)
		}
	}
}

func TestThinkSplitter(t *testing.T) {
	for in, want := range map[string][2]string{
		"<think>\nab</think>\n\nhi": {"hi", "\nab"}, "plain <b": {"plain <b", ""}, "<think>open": {"", "open"}, "<thin": {"<thin", ""},
	} {
		var c, th string
		s := &thinkSplitter{}
		for _, r := range in {
			a, b := s.feed(string(r))
			c, th = c+a, th+b
		}
		a, b := s.flush()
		if c, th = c+a, th+b; c != want[0] || th != want[1] {
			t.Errorf("%q: content %q, thinking %q", in, c, th)
		}
	}
}

func TestNormalize(t *testing.T) {
	out := normalize([]api.Message{{Role: "user", Content: "a"}, {Role: "system", Content: "s"}, {Role: "user", Content: "b"}, {Role: "assistant", Content: "c"}})
	// A system message in mid-conversation stays in place, so that the prompt
	// before it can still come from the cache.
	if len(out) != 2 || out[0].Role != "user" || !strings.HasPrefix(out[0].Content, "a") || !strings.HasSuffix(out[0].Content, "b") || !strings.Contains(out[0].Content, "s") {
		t.Errorf("%+v", out)
	}
}
