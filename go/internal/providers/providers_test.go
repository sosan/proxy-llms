package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"proxy-llms-go/internal/apierror"
	"proxy-llms-go/internal/config"
	"proxy-llms-go/internal/ratelimit"
	"proxy-llms-go/internal/types"
)

func providerErr(t *testing.T, err error) *apierror.Error {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	pe, ok := apierror.As(err)
	if !ok {
		t.Fatalf("expected *apierror.Error, got %T: %v", err, err)
	}
	return pe
}

func genericConfig() types.ProviderConfig {
	return types.ProviderConfig{
		Models:     map[string]string{"foo": "vendor/foo"},
		ModelOrder: []string{"foo"},
	}
}

// ---------------------------------------------------------------------------
// transformRequest
// ---------------------------------------------------------------------------

func TestTransformRequestAliasDefaultsCapAndPassthrough(t *testing.T) {
	p := NewLocalProvider("lmstudio", "http://localhost:1234/v1")
	payload := types.Payload{
		"model":       "nvidia/z-ai/glm-5.1",
		"messages":    []any{map[string]any{"role": "user", "content": "hi"}},
		"max_tokens":  99999, // capped at the model's 32768 limit
		"temperature": 0.3,
		"tools":       []any{map[string]any{"type": "function"}},
		"tool_choice": "auto",
		//nolint:revive // string literal used verbatim as an OpenAI field name
		"response_format": map[string]any{"type": "json_object"},
		"stream_options":  map[string]any{"include_usage": true},
		"stop":            []any{"END"},
		"undefined_field": nil, // must be skipped
		"content":         "ignored when messages is an array",
	}

	out, err := p.TransformRequest(payload, config.ProviderConfigs["nvidia"])
	if err != nil {
		t.Fatalf("TransformRequest: %v", err)
	}
	if got := out.Model(); got != "z-ai/glm-5.1" {
		t.Fatalf("model = %q, want z-ai/glm-5.1", got)
	}
	if got, _ := asFloat64(out["max_tokens"]); got != 32768 {
		t.Fatalf("max_tokens = %v, want 32768", got)
	}
	if got, _ := asFloat64(out["temperature"]); got != 0.3 {
		t.Fatalf("temperature = %v, want 0.3", got)
	}
	if got, _ := asFloat64(out["top_p"]); got != 0.95 {
		t.Fatalf("top_p = %v, want model default 0.95", got)
	}
	if got, ok := out["stream"].(bool); !ok || !got {
		t.Fatalf("stream = %v, want true from model defaults", got)
	}
	if _, ok := out["tools"]; !ok {
		t.Fatal("tools passthrough lost")
	}
	if _, ok := out["tool_choice"]; !ok {
		t.Fatal("tool_choice passthrough lost")
	}
	if _, ok := out["response_format"]; !ok {
		t.Fatal("response_format passthrough lost")
	}
	if _, ok := out["stream_options"]; !ok {
		t.Fatal("stream_options passthrough lost")
	}
	if _, ok := out["stop"]; !ok {
		t.Fatal("stop passthrough lost")
	}
	if _, ok := out["undefined_field"]; ok {
		t.Fatal("nil (JS undefined) field must be skipped")
	}
	if _, ok := out["content"]; ok {
		t.Fatal("content must be in skipKeys")
	}
	extra, ok := out["chat_template_kwargs"].(map[string]any)
	if !ok || extra["enable_thinking"] != true {
		t.Fatalf("model default extra lost: %v", out["chat_template_kwargs"])
	}
}

func TestTransformRequestGenericDefaults(t *testing.T) {
	p := NewLocalProvider("lmstudio", "http://localhost:1234/v1")
	out, err := p.TransformRequest(types.Payload{
		"model":  "custom/foo",
		"stream": false,
	}, genericConfig())
	if err != nil {
		t.Fatalf("TransformRequest: %v", err)
	}
	if got := out.Model(); got != "vendor/foo" {
		t.Fatalf("model = %q, want vendor/foo", got)
	}
	if got, _ := asFloat64(out["max_tokens"]); got != 32768 {
		t.Fatalf("max_tokens = %v, want generic 32768", got)
	}
	if got, _ := asFloat64(out["temperature"]); got != 1 {
		t.Fatalf("temperature = %v, want generic 1", got)
	}
	if got, _ := asFloat64(out["top_p"]); got != 1 {
		t.Fatalf("top_p = %v, want generic 1", got)
	}
	if got, ok := out["stream"].(bool); !ok || got {
		t.Fatalf("stream = %v, want explicit false", got)
	}
	msgs, ok := out["messages"].([]any)
	if !ok || len(msgs) != 0 {
		t.Fatalf("messages = %v, want empty array", out["messages"])
	}
}

func TestTransformRequestMessageFallbacks(t *testing.T) {
	p := NewLocalProvider("lmstudio", "http://localhost:1234/v1")

	cases := []struct {
		name    string
		payload types.Payload
		want    string
	}{
		{
			name:    "content string",
			payload: types.Payload{"model": "custom/foo", "content": "hello"},
			want:    "hello",
		},
		{
			name:    "content array",
			payload: types.Payload{"model": "custom/foo", "content": []any{map[string]any{"type": "text"}}},
		},
		{
			name:    "provider default message",
			payload: types.Payload{"model": "custom/foo", "provider": "nvidia"},
			want:    "Default message for nvidia provider.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := p.TransformRequest(tc.payload, genericConfig())
			if err != nil {
				t.Fatalf("TransformRequest: %v", err)
			}
			msgs, ok := out["messages"].([]any)
			if !ok || len(msgs) != 1 {
				t.Fatalf("messages = %v, want exactly one message", out["messages"])
			}
			msg, ok := msgs[0].(map[string]any)
			if !ok || msg["role"] != "user" {
				t.Fatalf("message = %v, want user role", msgs[0])
			}
			if tc.want != "" && msg["content"] != tc.want {
				t.Fatalf("content = %v, want %q", msg["content"], tc.want)
			}
		})
	}
}

func TestTransformRequestRequiresModel(t *testing.T) {
	p := NewLocalProvider("lmstudio", "http://localhost:1234/v1")
	_, err := p.TransformRequest(types.Payload{"content": "hi"}, genericConfig())
	pe := providerErr(t, err)
	if pe.Status != 400 || pe.Code != "model_not_specified" {
		t.Fatalf("unexpected error: status=%d code=%s", pe.Status, pe.Code)
	}
}

// ---------------------------------------------------------------------------
// resolveModel
// ---------------------------------------------------------------------------

func TestResolveModel(t *testing.T) {
	cfg := config.ProviderConfigs["nvidia"]
	cases := []struct {
		input string
		want  string
	}{
		{"nvidia/deepseek/deepseek-v4-pro", "deepseek-ai/deepseek-v4-pro"},
		{"nvidia/z-ai/glm4.7", "z-ai/glm4.7"},
		{"nvidia/z-ai/glm5.1", "z-ai/glm-5.1"},
		{"nvidia", "z-ai/glm-5.1"}, // no provider prefix -> first configured model
	}
	for _, tc := range cases {
		got, err := config.ResolveModel(cfg, tc.input)
		if err != nil {
			t.Fatalf("ResolveModel(%q): %v", tc.input, err)
		}
		if got != tc.want {
			t.Fatalf("ResolveModel(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
	if _, err := config.ResolveModel(cfg, "nvidia/not-a-model"); err == nil {
		t.Fatal("expected unsupported alias error")
	}
}

// ---------------------------------------------------------------------------
// retry helpers
// ---------------------------------------------------------------------------

func TestGetRetryDelay(t *testing.T) {
	if d := GetRetryDelay(1, 0, 0); d < 1000 || d >= 1500 {
		t.Fatalf("getRetryDelay(1) = %v", d)
	}
	if d := GetRetryDelay(1, 503, 0); d < 5000 || d >= 5500 {
		t.Fatalf("getRetryDelay(1, 503) = %v", d)
	}
	if d := GetRetryDelay(3, 0, 0); d < 4000 || d >= 4500 {
		t.Fatalf("getRetryDelay(3) = %v", d)
	}
	if d := GetRetryDelay(1, 429, 2500); d != 2500 {
		t.Fatalf("minRetryDelayMs not applied: %v", d)
	}
}

func TestGetRetryDelayWithConfig(t *testing.T) {
	if d := GetRetryDelayWithConfig(1, nil, 502); d < 5000 || d >= 5500 {
		t.Fatalf("gateway base delay = %v", d)
	}
	if d := GetRetryDelayWithConfig(1, &types.RateLimitConfig{MinRetryDelayMs: 2500}, 429); d < 2500 || d >= 3000 {
		t.Fatalf("429 min delay = %v", d)
	}
	if d := GetRetryDelayWithConfig(1, &types.RateLimitConfig{MaxRetryDelayMs: 100}, 502); d != 100 {
		t.Fatalf("maxRetryDelayMs = %v, want 100", d)
	}
}

func TestIsNetworkError(t *testing.T) {
	for _, msg := range []string{"fetch failed", "connection lost", "ECONNRESET", "socket hang up", "DNS lookup failed"} {
		if !IsNetworkError(errors.New(msg)) {
			t.Fatalf("IsNetworkError(%q) = false", msg)
		}
	}
	if IsNetworkError(errors.New("validation failed")) {
		t.Fatal("non-network error classified as network error")
	}
}

func TestExecuteWithRetryNonRetryableAndCancelled(t *testing.T) {
	calls := 0
	_, err := ExecuteWithRetry(context.Background(), "test", func() (int, error) {
		calls++
		return 0, apierror.New("bad request", 400, "upstream_error", "", nil)
	}, func(e *apierror.Error) bool { return e.Status >= 500 }, nil)
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
	if providerErr(t, err).Status != 400 {
		t.Fatalf("error = %v, want status 400", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls = 0
	_, err = ExecuteWithRetry(ctx, "test", func() (int, error) {
		calls++
		return 0, apierror.New("gateway", 503, "upstream_error", "", nil)
	}, func(e *apierror.Error) bool { return e.Status == 503 }, nil)
	if calls != 1 || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled retry: calls=%d err=%v", calls, err)
	}
}

// ---------------------------------------------------------------------------
// error mapping / rate-limit headers
// ---------------------------------------------------------------------------

func errorResponse(status int, headers map[string]string, body string) *http.Response {
	h := make(http.Header)
	for k, v := range headers {
		h.Set(k, v)
	}
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestMistralLargeTransformPayload(t *testing.T) {
	p := NewNvidiaProvider("key", "https://example.test/v1", nil)
	out, err := p.TransformRequest(types.Payload{
		"model":            "nvidia/mistralai/mistral-large-4-1t-a52b",
		"messages":         []any{map[string]any{"role": "user", "content": "hi"}},
		"temperature":      1,      // forced back to 0 for deterministic code output
		"top_p":            0.7,    // forced back to 1
		"reasoning_effort": "none", // forced back to high
	}, config.ProviderConfigs["nvidia"])
	if err != nil {
		t.Fatalf("TransformRequest: %v", err)
	}
	if got, _ := asFloat64(out["temperature"]); got != 0 {
		t.Fatalf("temperature=%v want 0", got)
	}
	if got, _ := asFloat64(out["top_p"]); got != 1 {
		t.Fatalf("top_p=%v want 1", got)
	}
	if got, _ := asFloat64(out["max_tokens"]); got != 16384 {
		t.Fatalf("max_tokens=%v want 16384", got)
	}
	if got := out["reasoning_effort"]; got != "high" {
		t.Fatalf("reasoning_effort=%v want high", got)
	}
	if _, ok := out["chat_template_kwargs"]; ok {
		t.Fatal("chat_template_kwargs.enable_thinking is ignored by this model")
	}
}

func TestCreateUpstreamError(t *testing.T) {
	p := NewNvidiaProvider("key", "https://example.test/v1", nil)

	locked := p.CreateUpstreamError(errorResponse(429, map[string]string{"Retry-After": "120"}, `{"error":{"message":"slow down"}}`),
		map[string]any{"error": map[string]any{"message": "slow down"}}, "nvidia")
	_ = WithRateLimitHeaders(locked, "nvidia")
	if locked.Status != 429 || locked.Code != "upstream_rate_limited" {
		t.Fatalf("429 error = %+v", locked)
	}
	for _, key := range []string{
		"Retry-After", "RateLimit-Reset", "X-RateLimit-Remaining",
		"X-RateLimit-Reset", "X-RateLimit-Delay-Ms", "X-RateLimit-Limit",
	} {
		if locked.ResponseHeaders[key] == "" {
			t.Fatalf("missing header %s: %v", key, locked.ResponseHeaders)
		}
	}
	if locked.ResponseHeaders["Retry-After"] != "120" {
		t.Fatalf("Retry-After = %q, want 120", locked.ResponseHeaders["Retry-After"])
	}
	if locked.ResponseHeaders["X-RateLimit-Limit"] != "32" {
		t.Fatalf("X-RateLimit-Limit = %q", locked.ResponseHeaders["X-RateLimit-Limit"])
	}

	long := p.CreateUpstreamError(errorResponse(400, nil, ""),
		map[string]any{"error": map[string]any{"message": "input is longer than the model's context length"}}, "nvidia")
	if !strings.HasPrefix(long.PublicMessage, "Request too long:") {
		t.Fatalf("long-context public message = %q", long.PublicMessage)
	}

	boom := p.CreateUpstreamError(errorResponse(500, nil, ""), map[string]any{"message": "boom"}, "nvidia")
	if !strings.Contains(boom.PublicMessage, "boom") || boom.Code != "upstream_error" {
		t.Fatalf("500 error = %+v", boom)
	}
	if boom.ResponseHeaders["Retry-After"] != "60" {
		t.Fatalf("default Retry-After = %q", boom.ResponseHeaders["Retry-After"])
	}
}

func TestNormalizeRetryAfterSeconds(t *testing.T) {
	if got := NormalizeRetryAfterSeconds("120", "nvidia"); got != "120" {
		t.Fatalf("numeric retry-after = %q", got)
	}
	if got := NormalizeRetryAfterSeconds("", "nvidia"); got != "600" {
		t.Fatalf("fallback retry-after = %q, want 600", got)
	}
	if got := NormalizeRetryAfterSeconds("not-a-date", "nvidia"); got != "not-a-date" {
		t.Fatalf("invalid retry-after = %q", got)
	}
}

func TestReadErrorBody(t *testing.T) {
	p := NewLocalProvider("lmstudio", "http://localhost")
	if got := p.ReadErrorBody(errorResponse(500, nil, `{"message":"boom"}`)); got == nil {
		t.Fatal("expected parsed body")
	}
	if got := p.ReadErrorBody(errorResponse(500, nil, "plain text")); got != "plain text" {
		t.Fatalf("text body = %v", got)
	}
	if got := p.ReadErrorBody(errorResponse(500, nil, "")); got != "<empty>" {
		t.Fatalf("empty body = %v", got)
	}
}

// ---------------------------------------------------------------------------
// NVIDIA helpers and HTTP behaviour
// ---------------------------------------------------------------------------

func TestSanitizeAndLeakedReasoning(t *testing.T) {
	in := types.Payload{
		"model": "x", "seed": 42, "logprobs": true, "top_logprobs": 3,
		"frequency_penalty": 0.1, "presence_penalty": 0.2, "tools": []any{},
	}
	out := SanitizeNvidiaPayload(in)
	for _, key := range []string{"seed", "logprobs", "top_logprobs", "frequency_penalty", "presence_penalty"} {
		if _, ok := out[key]; ok {
			t.Fatalf("sanitize did not remove %s", key)
		}
	}
	if _, ok := out["tools"]; !ok {
		t.Fatal("sanitize dropped a legitimate field")
	}
	if _, ok := in["seed"]; !ok {
		t.Fatal("sanitize must not mutate the caller's payload")
	}
	for _, content := range []string{"<think>secret", "<Thinking>x", "### thinking x", "Reasoning: x", "ok"} {
		want := content != "ok"
		if got := HasLeakedReasoning(content); got != want {
			t.Fatalf("HasLeakedReasoning(%q) = %v, want %v", content, got, want)
		}
	}
}

func TestValidateOpenAIResponse(t *testing.T) {
	valid := map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": "ok"}}}}
	if err := ValidateOpenAIResponse(valid); err != nil {
		t.Fatalf("valid response rejected: %v", err)
	}
	for _, bad := range []any{
		nil,
		map[string]any{"choices": []any{}},
		map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": nil}}}},
	} {
		pe := providerErr(t, ValidateOpenAIResponse(bad))
		if pe.Status != 422 || pe.Code != "upstream_malformed_response" {
			t.Fatalf("bad response error = %+v", pe)
		}
	}
}

func TestNvidiaMakeRequestSuccessAndSanitization(t *testing.T) {
	var seen map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q", got)
		}
		if err := json.NewDecoder(r.Body).Decode(&seen); err != nil {
			t.Errorf("decode: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer server.Close()

	p := NewNvidiaProvider("test-key", server.URL, nil)
	result, err := p.MakeRequest(context.Background(), "/chat/completions", types.Payload{
		"model": "z-ai/glm-5.1", "seed": 7, "frequency_penalty": 1, "messages": []any{},
	}, "openai")
	if err != nil {
		t.Fatalf("MakeRequest: %v", err)
	}
	for _, key := range []string{"seed", "frequency_penalty"} {
		if _, ok := seen[key]; ok {
			t.Fatalf("upstream received forbidden parameter %s", key)
		}
	}
	if _, ok := result.(map[string]any); !ok {
		t.Fatalf("result = %T, want map", result)
	}
}

func TestNvidiaMakeRequestMalformedAndLeaked(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"no choices", `{"choices":[]}`},
		{"null content", `{"choices":[{"message":{"content":null}}]}`},
		{"leaked reasoning", `{"choices":[{"message":{"content":"<think>secret"}}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			p := NewNvidiaProvider("key", server.URL, nil)
			_, err := p.MakeRequest(context.Background(), "/chat/completions", types.Payload{"model": "m"}, "openai")
			pe := providerErr(t, err)
			if pe.Status != 422 || pe.Code != "upstream_malformed_response" {
				t.Fatalf("error = %+v", pe)
			}
		})
	}
}

func TestNvidia429UpstreamHeaders(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "90")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"message":"rate limited"}}`)
	}))
	defer server.Close()

	p := NewNvidiaProvider("key", server.URL, nil)
	_, err := p.MakeRequest(context.Background(), "/chat/completions", types.Payload{"model": "m"}, "openai")
	pe := providerErr(t, err)
	if pe.Status != 429 {
		t.Fatalf("status = %d", pe.Status)
	}
	if pe.ResponseHeaders["Retry-After"] != "90" || pe.ResponseHeaders["RateLimit-Reset"] == "" {
		t.Fatalf("headers = %v", pe.ResponseHeaders)
	}
}

func TestNvidia429AdvertisesCircuitCooldown(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"status":429,"title":"Too Many Requests"}`)
	}))
	defer server.Close()

	l := ratelimit.New(types.Config{NIMCircuitTTLms: 90_000})
	p := NewNvidiaProvider("key", server.URL, l)
	_, err := p.MakeRequest(context.Background(), "/chat/completions", types.Payload{"model": "m"}, "openai")
	pe := providerErr(t, err)
	if got := pe.ResponseHeaders["Retry-After"]; got != "90" {
		t.Fatalf("Retry-After=%q want the 90s circuit TTL", got)
	}
	if !strings.Contains(pe.PublicMessage, "cooldown for 90 seconds") {
		t.Fatalf("client message does not state the cooldown: %q", pe.PublicMessage)
	}
	if !l.Status("nvidia").CircuitBreaker.Open {
		t.Fatal("429 must open the local circuit")
	}
}

func TestNvidiaMakeStreamRequest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer key" {
			t.Errorf("Authorization = %q", got)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "data: {\"choices\":[]}\n\n")
		w.(http.Flusher).Flush()
	}))
	defer server.Close()

	p := NewNvidiaProvider("key", server.URL, nil)
	resp, err := p.MakeStreamRequest(context.Background(), "/chat/completions", types.Payload{
		"model": "m", "seed": 1, "messages": []any{},
	})
	if err != nil {
		t.Fatalf("MakeStreamRequest: %v", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read stream: %v", err)
	}
	if !strings.Contains(string(data), "data:") {
		t.Fatalf("stream body = %q", data)
	}
}

// ---------------------------------------------------------------------------
// OpenRouter and local providers
// ---------------------------------------------------------------------------

func TestOpenRouterHeadersAndRequest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); !strings.HasPrefix(got, "Bearer") {
			t.Errorf("Authorization = %q, want Bearer prefix", got)
		}
		for key, want := range map[string]string{
			"HTTP-Referer":      "https://proxy-llms.local",
			"X-Title":           "Proxy LLMs",
			"anthropic-version": "2023-06-01",
		} {
			if got := r.Header.Get(key); got != want {
				t.Errorf("%s = %q, want %q", key, got, want)
			}
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer server.Close()

	p := NewOpenRouterProvider("", server.URL)
	result, err := p.MakeRequest(context.Background(), "/chat/completions", types.Payload{"model": "m"}, "openai")
	if err != nil {
		t.Fatalf("MakeRequest: %v", err)
	}
	if _, ok := result.(map[string]any); !ok {
		t.Fatalf("result = %T", result)
	}
}

func TestOpenRouterStream(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	p := NewOpenRouterProvider("key", server.URL)
	resp, err := p.MakeStreamRequest(context.Background(), "/chat/completions", types.Payload{"model": "m"})
	if err != nil {
		t.Fatalf("MakeStreamRequest: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "[DONE]") {
		t.Fatalf("stream body = %q", body)
	}
}

func TestLocalProviders(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("local provider must not send Authorization, got %q", got)
		}
		if r.URL.Path == "/chat/completions/missing" {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"message":"not found"}`)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"local ok"}}]}`)
	}))
	defer server.Close()

	for _, name := range []string{"lmstudio", "llamacpp", "ollama"} {
		t.Run(name, func(t *testing.T) {
			p := NewLocalProvider(name, server.URL)
			result, err := p.MakeRequest(context.Background(), "/chat/completions", types.Payload{"model": "m"}, "openai")
			if err != nil {
				t.Fatalf("MakeRequest: %v", err)
			}
			if _, ok := result.(map[string]any); !ok {
				t.Fatalf("result = %T", result)
			}
			resp, err := p.MakeStreamRequest(context.Background(), "/chat/completions", types.Payload{"model": "m"})
			if err != nil {
				t.Fatalf("MakeStreamRequest: %v", err)
			}
			resp.Body.Close()

			_, err = p.MakeRequest(context.Background(), "/chat/completions/missing", types.Payload{"model": "m"}, "openai")
			pe := providerErr(t, err)
			if pe.Status != 404 || pe.Code != "upstream_error" || !strings.Contains(pe.PublicMessage, "not found") {
				t.Fatalf("error = %+v", pe)
			}
		})
	}
}

func TestLocalProviderNetworkError(t *testing.T) {
	p := NewLocalProvider("lmstudio", "http://127.0.0.1:1/v1")
	_, err := p.MakeRequest(context.Background(), "/chat/completions", types.Payload{"model": "m"}, "openai")
	pe := providerErr(t, err)
	if pe.Status != 502 || pe.Code != "upstream_network_error" {
		t.Fatalf("error = %+v", pe)
	}
}

// ---------------------------------------------------------------------------
// factory
// ---------------------------------------------------------------------------

func TestFactory(t *testing.T) {
	cfg := types.Config{
		NVIDIAAPIKey: "nv", OpenRouterAPIKey: "or",
		NVIDIABaseURL: "https://nv.example/v1", OpenRouterBaseURL: "https://or.example/v1",
		LMStudioBaseURL: "http://localhost:1/v1", LlamaCppBaseURL: "http://localhost:2/v1",
		OllamaBaseURL: "http://localhost:3/v1",
	}
	cases := []struct {
		name    string
		wantTyp any
		wantURL string
	}{
		{"nvidia", &NvidiaProvider{}, "https://nv.example/v1"},
		{"openrouter", &OpenRouterProvider{}, "https://or.example/v1"},
		{"lmstudio", &LocalProvider{}, "http://localhost:1/v1"},
		{"llamacpp", &LocalProvider{}, "http://localhost:2/v1"},
		{"ollama", &LocalProvider{}, "http://localhost:3/v1"},
	}
	for _, tc := range cases {
		p, err := GetProviderByName(cfg, tc.name, nil)
		if err != nil {
			t.Fatalf("GetProviderByName(%q): %v", tc.name, err)
		}
		if fmt.Sprintf("%T", p) != fmt.Sprintf("%T", tc.wantTyp) {
			t.Fatalf("%s type = %T, want %T", tc.name, p, tc.wantTyp)
		}
		if p.Name() != tc.name {
			t.Fatalf("%s Name() = %q", tc.name, p.Name())
		}
		if got := p.(interface{ BaseURL() string }).BaseURL(); got != tc.wantURL {
			t.Fatalf("%s baseURL = %q, want %q", tc.name, got, tc.wantURL)
		}
		if !IsValidProviderType(tc.name) {
			t.Fatalf("IsValidProviderType(%q) = false", tc.name)
		}
	}
	if IsValidProviderType("claude") || IsValidProviderType("google") {
		t.Fatal("claude/google must not be valid provider types")
	}
	if _, err := GetProviderByName(cfg, "unknown", nil); err == nil {
		t.Fatal("expected error for unknown provider")
	}

	empty := types.Config{}
	for name, want := range map[string]string{
		"nvidia":     DefaultNvidiaBaseURL,
		"openrouter": DefaultOpenRouterBaseURL,
		"lmstudio":   DefaultLMStudioBaseURL,
		"llamacpp":   DefaultLlamaCppBaseURL,
		"ollama":     DefaultOllamaBaseURL,
	} {
		p, err := GetProviderByName(empty, name, nil)
		if err != nil {
			t.Fatalf("defaults for %s: %v", name, err)
		}
		if got := p.(interface{ BaseURL() string }).BaseURL(); got != want {
			t.Fatalf("%s default baseURL = %q, want %q", name, got, want)
		}
	}
}

func TestAcquireSlotWaitsInsteadOfDenying(t *testing.T) {
	now := int64(1700000000000)
	l := ratelimit.New(types.Config{NVMaxRequestsPerMinute: "1", NIMMaxQueueDelayMs: 60_000})
	l.SetClockForTest(func() int64 { return now })
	p := NewNvidiaProvider("key", "https://example.test/v1", l)
	ctx := context.Background()
	noSleep := func(context.Context, float64) error { return nil }

	first, err := p.acquireSlotWithWait(ctx, "req-1", 1, noSleep)
	if err != nil || !first.Allowed {
		t.Fatalf("first slot: %+v err=%v", first, err)
	}
	waited := 0.0
	res, err := p.acquireSlotWithWait(ctx, "req-2", 1, func(_ context.Context, ms float64) error {
		waited += ms
		now += int64(ms) // fake sleep advances the limiter clock
		return nil
	})
	if err != nil || !res.Allowed {
		t.Fatalf("second slot should be granted after waiting: %+v err=%v", res, err)
	}
	if waited <= 0 {
		t.Fatal("expected the request to wait for the slot to free")
	}
}

func TestAcquireSlotWaitsForScheduledSlot(t *testing.T) {
	now := int64(1700000000000)
	l := ratelimit.New(types.Config{
		NVMaxRequestsPerMinute: "32",
		NIMSlotDelayMs:         2500,
		NIMMaxQueueDelayMs:     60_000,
	})
	l.SetClockForTest(func() int64 { return now })
	p := NewNvidiaProvider("key", "https://example.test/v1", l)

	// The first slot is scheduled for now: no wait is needed.
	firstWaits := 0.0
	if _, err := p.ensureCooldownWithCost(context.Background(), "req-1", 1, func(_ context.Context, ms float64) error {
		firstWaits += ms
		return nil
	}); err != nil {
		t.Fatalf("first slot: %v", err)
	}
	// Only the configured jitter (<300ms) may apply to the first slot.
	if firstWaits >= 300 {
		t.Fatalf("first slot should not wait beyond jitter, waited %.0fms", firstWaits)
	}

	// The next slot is scheduled 2500ms later. The wait must happen before the
	// request is handed to TryDispatch, otherwise a burst leaves at once and
	// NVIDIA answers with a punitive 429.
	secondWaits := 0.0
	_, err := p.ensureCooldownWithCost(context.Background(), "req-2", 1, func(_ context.Context, ms float64) error {
		secondWaits += ms
		now += int64(ms)
		return nil
	})
	if err != nil {
		t.Fatalf("second slot: %v", err)
	}
	if secondWaits < 2000 {
		t.Fatalf("scheduled slot delay not honoured: waited %.0fms", secondWaits)
	}
}

func TestAcquireSlotReleasesLeaseWhenScheduledWaitCancelled(t *testing.T) {
	now := int64(1700000000000)
	l := ratelimit.New(types.Config{
		NVMaxRequestsPerMinute: "32",
		NIMSlotDelayMs:         2500,
		NIMMaxQueueDelayMs:     60_000,
	})
	l.SetClockForTest(func() int64 { return now })
	p := NewNvidiaProvider("key", "https://example.test/v1", l)
	if _, err := p.ensureCooldownWithCost(context.Background(), "req-1", 1, func(context.Context, float64) error { return nil }); err != nil {
		t.Fatalf("first slot: %v", err)
	}
	if got := l.DebugSnapshot("nvidia").Inflight; got != 1 {
		t.Fatalf("inflight after first slot=%d want 1", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := p.ensureCooldownWithCost(ctx, "req-2", 1, func(ctx context.Context, ms float64) error {
		cancel()
		return ctx.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation error, got %v", err)
	}
	if got := l.DebugSnapshot("nvidia").Inflight; got != 1 {
		t.Fatalf("lease leaked after cancelled wait: inflight=%d want 1", got)
	}
	if got := l.DebugSnapshot("nvidia").Used; got != 1 {
		t.Fatalf("slots not refunded after cancelled wait: used=%d want 1", got)
	}
}

func TestAcquireSlotDoesNotWaitOnCircuitOpen(t *testing.T) {
	l := ratelimit.New(types.Config{NIMMaxQueueDelayMs: 60_000})
	p := NewNvidiaProvider("key", "https://example.test/v1", l)
	l.OpenCircuit("nvidia", 2_400_000)
	slept := false
	res, err := p.acquireSlotWithWait(context.Background(), "req-3", 1, func(context.Context, float64) error {
		slept = true
		return nil
	})
	if err != nil || res.Allowed || res.Reason != ratelimit.ReasonCircuitOpen {
		t.Fatalf("circuit-open denial expected: %+v err=%v", res, err)
	}
	if slept {
		t.Fatal("must not wait 40 min for an upstream 429 penalty")
	}
}

func TestDispatchWithWaitHonoursCeiling(t *testing.T) {
	now := int64(1700000000000)
	l := ratelimit.New(types.Config{NVMaxRequestsPerMinute: "1", NIMMaxQueueDelayMs: 60_000})
	l.SetClockForTest(func() int64 { return now })
	p := NewNvidiaProvider("key", "https://example.test/v1", l)
	if ok, _, _ := l.TryDispatch("nvidia"); !ok {
		t.Fatal("first dispatch should be allowed")
	}
	waited := 0.0
	ok, delayMs, reason, err := p.dispatchWithWait(context.Background(), "req-4", func(_ context.Context, ms float64) error {
		waited += ms
		now += int64(ms)
		return nil
	})
	if err != nil || !ok || reason != "" {
		t.Fatalf("second dispatch should be granted after waiting: ok=%v delay=%.0f reason=%q err=%v", ok, delayMs, reason, err)
	}
	if waited <= 0 {
		t.Fatal("expected a wait for the dispatch ceiling")
	}
}
