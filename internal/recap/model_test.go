package recap

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestModelFromEnv(t *testing.T) {
	for _, key := range []string{"TOKITOKI_WRAP_PROVIDER", "TOKITOKI_WRAP_BASE_URL", "TOKITOKI_WRAP_MODEL",
		"TOKITOKI_WRAP_API_KEY", "TOKITOKI_WRAP_MAX_TOKENS", "TOKITOKI_WRAP_EXTRA_BODY", "ANTHROPIC_API_KEY", "OPENAI_API_KEY"} {
		t.Setenv(key, "")
	}
	t.Setenv("TOKITOKI_WRAP_API_KEY", "k")

	c, err := ModelFromEnv("", "", "")
	if err != nil || c.Provider != ProviderAnthropic || c.Model != DefaultAnthropicModel || c.MaxTokens != 64000 {
		t.Fatalf("default: %+v %v", c, err)
	}
	c, err = ModelFromEnv("", "https://api.ai.sakura.ad.jp/v1/", "preview/DeepSeek-V4.1-Flash-1017")
	if err != nil || c.Provider != ProviderOpenAI || c.BaseURL != "https://api.ai.sakura.ad.jp/v1" || c.MaxTokens != 32000 {
		t.Fatalf("sakura: %+v %v", c, err)
	}
	if kw, _ := c.ExtraBody["chat_template_kwargs"].(map[string]any); kw["thinking"] != false {
		t.Fatalf("sakura deepseek thinks: %+v", c.ExtraBody)
	}
	if _, err := ModelFromEnv("openai", "", ""); err == nil {
		t.Fatal("an OpenAI-compatible API with no model was accepted")
	}
	t.Setenv("TOKITOKI_WRAP_MODEL", "from-env")
	if c, _ := ModelFromEnv("", "https://x.example/v1", "from-flag"); c.Model != "from-flag" {
		t.Fatalf("the flag did not win: %q", c.Model)
	}
	t.Setenv("TOKITOKI_WRAP_API_KEY", "")
	if _, err := ModelFromEnv("", "http://localhost:11434/v1", "qwen3"); err != nil {
		t.Fatalf("a local server wanted a key: %v", err)
	}
	if _, err := ModelFromEnv("", "https://x.example/v1", "m"); err == nil {
		t.Fatal("a remote API with no key was accepted")
	}
	t.Setenv("TOKITOKI_WRAP_EXTRA_BODY", `{"temperature":0.2}`)
	t.Setenv("TOKITOKI_WRAP_MAX_TOKENS", "8000")
	if c, err := ModelFromEnv("", "http://localhost:1/v1", "m"); err != nil || c.ExtraBody["temperature"] != 0.2 || c.MaxTokens != 8000 {
		t.Fatalf("overrides: %+v %v", c, err)
	}
}

func sse(w http.ResponseWriter, lines ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, l := range lines {
		fmt.Fprintf(w, "%s\n\n", l)
	}
}

func TestOpenAICompatibleStream(t *testing.T) {
	var calls atomic.Int32
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer k" {
			http.Error(w, "wrong request", http.StatusBadRequest)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &body)
		sse(w,
			`data: {"model":"m-1","choices":[{"delta":{"content":"<sec"}}]}`,
			`data: {"choices":[{"delta":{"content":"tion>"},"finish_reason":"stop"}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":12,"completion_tokens":3}}`,
			`data: [DONE]`)
	}))
	defer srv.Close()
	c := ModelConfig{Provider: ProviderOpenAI, BaseURL: srv.URL + "/v1", Model: "m", APIKey: "k", MaxTokens: 100,
		ExtraBody: map[string]any{"chat_template_kwargs": map[string]any{"thinking": false}}}
	turn, err := c.Complete(context.Background(), Completion{System: "sys", Messages: []Message{{Role: "user", Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	if turn.Text != "<section>" || turn.Model != "m-1" || turn.InputTokens != 12 || turn.OutputTokens != 3 || turn.Finish != "stop" {
		t.Fatalf("turn: %+v", turn)
	}
	msgs, _ := body["messages"].([]any)
	if len(msgs) != 2 || msgs[0].(map[string]any)["role"] != "system" || body["chat_template_kwargs"] == nil {
		t.Fatalf("request body: %v", body)
	}
}

func TestAnthropicStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != "k" {
			http.Error(w, "wrong request", http.StatusBadRequest)
			return
		}
		sse(w,
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-x\",\"usage\":{\"input_tokens\":5,\"cache_read_input_tokens\":7}}}",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"page\"}}",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"max_tokens\"},\"usage\":{\"output_tokens\":9}}",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}")
	}))
	defer srv.Close()
	c := ModelConfig{Provider: ProviderAnthropic, BaseURL: srv.URL, Model: "claude-x", APIKey: "k", MaxTokens: 100}
	turn, err := c.Complete(context.Background(), Completion{System: "s", Messages: []Message{{Role: "user", Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	if turn.Text != "page" || turn.InputTokens != 12 || turn.OutputTokens != 9 || turn.Finish != "length" {
		t.Fatalf("turn: %+v", turn)
	}
}

func TestAPIErrorIsNotRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, `{"error":"model not found"}`, http.StatusNotFound)
	}))
	defer srv.Close()
	c := ModelConfig{Provider: ProviderOpenAI, BaseURL: srv.URL, Model: "m", APIKey: "k", MaxTokens: 100}
	_, err := c.Complete(context.Background(), Completion{})
	if err == nil || !strings.Contains(err.Error(), "404") || calls.Load() != 1 {
		t.Fatalf("err %v after %d calls", err, calls.Load())
	}
}
