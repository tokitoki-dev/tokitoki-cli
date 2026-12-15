package recap

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/buildinfo"
)

// The model a recap is written with: the user's own, over the API they
// choose. Two wire formats cover nearly every provider: Anthropic's
// Messages API, and the OpenAI-compatible chat completions API that
// OpenAI, DeepSeek, Sakura AI Engine, OpenRouter, Ollama, vLLM and most
// others speak.
//
// Configured from the environment, each overridable by a flag:
//
//	TOKITOKI_WRAP_API_KEY    the key (else ANTHROPIC_API_KEY or OPENAI_API_KEY, by provider)
//	TOKITOKI_WRAP_BASE_URL   the API's base URL
//	TOKITOKI_WRAP_MODEL      the model id
//	TOKITOKI_WRAP_PROVIDER   anthropic or openai; worked out from the URL and model when unset
//	TOKITOKI_WRAP_MAX_TOKENS the longest answer (the page is one answer)
//	TOKITOKI_WRAP_EXTRA_BODY JSON merged into each request body (OpenAI-compatible)

const (
	ProviderAnthropic = "anthropic"
	ProviderOpenAI    = "openai"

	DefaultAnthropicModel = "claude-opus-5-5"
	defaultAnthropicURL   = "https://api.anthropic.com"
	defaultOpenAIURL      = "https://api.openai.com/v1"
	sakuraHost            = "api.ai.sakura.ad.jp"
)

// ModelConfig is the model to write with.
type ModelConfig struct {
	Provider  string
	BaseURL   string
	Model     string
	APIKey    string
	MaxTokens int
	// ExtraBody is merged into each OpenAI-compatible request.
	ExtraBody map[string]any
}

// ModelFromEnv reads the configuration, with flag values (non-empty)
// taking precedence, and fills in what can be worked out.
func ModelFromEnv(provider, baseURL, model string) (ModelConfig, error) {
	c := ModelConfig{
		Provider: first(provider, os.Getenv("TOKITOKI_WRAP_PROVIDER")),
		BaseURL:  first(baseURL, os.Getenv("TOKITOKI_WRAP_BASE_URL")),
		Model:    first(model, os.Getenv("TOKITOKI_WRAP_MODEL")),
		APIKey:   os.Getenv("TOKITOKI_WRAP_API_KEY"),
	}
	c.Provider = strings.ToLower(strings.TrimSpace(c.Provider))
	if c.Provider == "" {
		switch {
		case strings.Contains(strings.ToLower(c.BaseURL), "anthropic"):
			c.Provider = ProviderAnthropic
		case c.BaseURL == "" && (c.Model == "" || strings.HasPrefix(strings.ToLower(c.Model), "claude")) &&
			(c.APIKey != "" || os.Getenv("ANTHROPIC_API_KEY") != ""):
			c.Provider = ProviderAnthropic
		default:
			c.Provider = ProviderOpenAI
		}
	}
	switch c.Provider {
	case ProviderAnthropic:
		c.BaseURL = first(c.BaseURL, defaultAnthropicURL)
		c.Model = first(c.Model, DefaultAnthropicModel)
		c.APIKey = first(c.APIKey, os.Getenv("ANTHROPIC_API_KEY"))
		c.MaxTokens = 64000
	case ProviderOpenAI:
		c.BaseURL = first(c.BaseURL, defaultOpenAIURL)
		c.APIKey = first(c.APIKey, os.Getenv("OPENAI_API_KEY"))
		c.MaxTokens = 32000
		if c.Model == "" {
			return c, errors.New("no model: set TOKITOKI_WRAP_MODEL or pass --model")
		}
	default:
		return c, fmt.Errorf("unknown provider %q: anthropic or openai", c.Provider)
	}
	if v := os.Getenv("TOKITOKI_WRAP_MAX_TOKENS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1000 {
			return c, fmt.Errorf("TOKITOKI_WRAP_MAX_TOKENS must be a number of tokens, at least 1000")
		}
		c.MaxTokens = n
	}
	if v := os.Getenv("TOKITOKI_WRAP_EXTRA_BODY"); v != "" {
		if err := json.Unmarshal([]byte(v), &c.ExtraBody); err != nil {
			return c, fmt.Errorf("TOKITOKI_WRAP_EXTRA_BODY is not a JSON object: %w", err)
		}
	} else if c.Provider == ProviderOpenAI && isSakura(c.BaseURL) {
		// Sakura AI Engine's reasoning models think by default, and the
		// thinking counts against the answer's length: the page would not
		// fit. Off, as the web app turns it off (lib/recap/sakura.ts).
		lower := strings.ToLower(c.Model)
		if strings.Contains(lower, "deepseek") {
			c.ExtraBody = map[string]any{"chat_template_kwargs": map[string]any{"thinking": false}}
		} else if strings.Contains(lower, "qwen3") {
			c.ExtraBody = map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": false}}
		}
	}
	c.BaseURL = strings.TrimRight(c.BaseURL, "/")
	if _, err := url.ParseRequestURI(c.BaseURL); err != nil {
		return c, fmt.Errorf("base URL %q is not a URL", c.BaseURL)
	}
	if c.APIKey == "" && !isLocal(c.BaseURL) {
		return c, errors.New("no API key: set TOKITOKI_WRAP_API_KEY")
	}
	return c, nil
}

func first(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

func isSakura(base string) bool {
	u, err := url.Parse(base)
	return err == nil && u.Hostname() == sakuraHost
}

// isLocal is a server on this machine (Ollama, LM Studio), which wants no key.
func isLocal(base string) bool {
	u, err := url.Parse(base)
	if err != nil {
		return false
	}
	h := u.Hostname()
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

// APIError is an answer the API refused with: retrying the same request
// will not change it.
type APIError struct {
	Status int
	Body   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("the model API answered %d: %s", e.Status, e.Body)
}

// Complete answers one turn, retrying what can be retried: a rate limit, a
// server error, a dropped connection.
func (c ModelConfig) Complete(ctx context.Context, req Completion) (Turn, error) {
	delays := []time.Duration{2 * time.Second, 6 * time.Second, 15 * time.Second}
	var last error
	for attempt := 0; ; attempt++ {
		turn, err := c.once(ctx, req)
		if err == nil {
			return turn, nil
		}
		last = err
		var apiErr *APIError
		retryable := !errors.As(err, &apiErr) || apiErr.Status == 429 || apiErr.Status >= 500
		if !retryable || attempt >= len(delays) || ctx.Err() != nil {
			return Turn{}, last
		}
		select {
		case <-ctx.Done():
			return Turn{}, ctx.Err()
		case <-time.After(delays[attempt]):
		}
	}
}

func (c ModelConfig) once(ctx context.Context, req Completion) (Turn, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	var body map[string]any
	var endpoint string
	if c.Provider == ProviderAnthropic {
		endpoint = c.BaseURL + "/v1/messages"
		if strings.HasSuffix(c.BaseURL, "/v1") {
			endpoint = c.BaseURL + "/messages"
		}
		body = map[string]any{
			"model":      c.Model,
			"max_tokens": c.MaxTokens,
			"system":     []map[string]any{{"type": "text", "text": req.System, "cache_control": map[string]string{"type": "ephemeral"}}},
			"messages":   req.Messages,
			"stream":     true,
		}
	} else {
		endpoint = c.BaseURL + "/chat/completions"
		messages := append([]Message{{Role: "system", Content: req.System}}, req.Messages...)
		body = map[string]any{
			"model":          c.Model,
			"messages":       messages,
			"max_tokens":     c.MaxTokens,
			"stream":         true,
			"stream_options": map[string]any{"include_usage": true},
		}
		for k, v := range c.ExtraBody {
			body[k] = v
		}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return Turn{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return Turn{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("User-Agent", buildinfo.UserAgent())
	if c.Provider == ProviderAnthropic {
		httpReq.Header.Set("x-api-key", c.APIKey)
		httpReq.Header.Set("anthropic-version", "2023-06-01")
	} else if c.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	res, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		return Turn{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 2000))
		return Turn{}, &APIError{Status: res.StatusCode, Body: strings.TrimSpace(string(msg))}
	}
	if c.Provider == ProviderAnthropic {
		return readAnthropic(res.Body, c.Model)
	}
	return readOpenAI(res.Body, c.Model)
}

// events yields each server-sent event's data.
func events(r io.Reader, fn func(event, data string) error) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	event := ""
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case line == "":
			event = ""
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(line[6:])
		case strings.HasPrefix(line, "data:"):
			if err := fn(event, strings.TrimSpace(line[5:])); err != nil {
				return err
			}
		}
	}
	return scanner.Err()
}

func readOpenAI(r io.Reader, model string) (Turn, error) {
	turn := Turn{Model: model}
	var text strings.Builder
	done := false
	err := events(r, func(_, data string) error {
		if data == "[DONE]" {
			done = true
			return nil
		}
		var chunk struct {
			Model   string `json:"model"`
			Choices []struct {
				Delta struct {
					Content *string `json:"content"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens     int `json:"prompt_tokens"`
				CompletionTokens int `json:"completion_tokens"`
			} `json:"usage"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return nil
		}
		if chunk.Error != nil {
			return &APIError{Status: 500, Body: chunk.Error.Message}
		}
		if chunk.Model != "" {
			turn.Model = chunk.Model
		}
		for _, choice := range chunk.Choices {
			if choice.Delta.Content != nil {
				text.WriteString(*choice.Delta.Content)
			}
			if choice.FinishReason != nil && *choice.FinishReason != "" {
				turn.Finish = *choice.FinishReason
			}
		}
		if chunk.Usage != nil {
			turn.InputTokens = chunk.Usage.PromptTokens
			turn.OutputTokens = chunk.Usage.CompletionTokens
		}
		return nil
	})
	if err != nil {
		return Turn{}, err
	}
	if turn.Finish == "" && !done {
		return Turn{}, errors.New("the answer was cut off before it finished")
	}
	if turn.Finish == "content_filter" {
		return Turn{}, &APIError{Status: 400, Body: "the model declined to write this recap"}
	}
	turn.Text = text.String()
	return turn, nil
}

func readAnthropic(r io.Reader, model string) (Turn, error) {
	turn := Turn{Model: model}
	var text strings.Builder
	stopped := false
	err := events(r, func(event, data string) error {
		var msg struct {
			Type    string `json:"type"`
			Message struct {
				Model string `json:"model"`
				Usage struct {
					InputTokens              int `json:"input_tokens"`
					CacheReadInputTokens     int `json:"cache_read_input_tokens"`
					CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
				} `json:"usage"`
			} `json:"message"`
			Delta struct {
				Type       string `json:"type"`
				Text       string `json:"text"`
				StopReason string `json:"stop_reason"`
			} `json:"delta"`
			Usage struct {
				OutputTokens int `json:"output_tokens"`
			} `json:"usage"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &msg); err != nil {
			return nil
		}
		switch msg.Type {
		case "message_start":
			if msg.Message.Model != "" {
				turn.Model = msg.Message.Model
			}
			u := msg.Message.Usage
			turn.InputTokens = u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
		case "content_block_delta":
			if msg.Delta.Type == "text_delta" {
				text.WriteString(msg.Delta.Text)
			}
		case "message_delta":
			switch msg.Delta.StopReason {
			case "max_tokens":
				turn.Finish = "length"
			case "refusal":
				return &APIError{Status: 400, Body: "the model declined to write this recap"}
			case "":
			default:
				turn.Finish = "stop"
			}
			turn.OutputTokens = msg.Usage.OutputTokens
		case "message_stop":
			stopped = true
		case "error":
			status := 500
			if msg.Error.Type == "overloaded_error" {
				status = 529
			}
			return &APIError{Status: status, Body: msg.Error.Message}
		}
		return nil
	})
	if err != nil {
		return Turn{}, err
	}
	if !stopped {
		return Turn{}, errors.New("the answer was cut off before it finished")
	}
	turn.Text = text.String()
	return turn, nil
}
