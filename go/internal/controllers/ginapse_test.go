package controllers

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"proxy-llms-go/internal/types"
)

func sha256hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func hmacHex(secret, message string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(message))
	return hex.EncodeToString(mac.Sum(nil))
}

func capturingUpstream(t *testing.T, seen chan<- types.Payload) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload types.Payload
		_ = json.NewDecoder(r.Body).Decode(&payload)
		select {
		case seen <- payload:
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c","model":"m","choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
	}))
}

func waitSignal(t *testing.T, ch <-chan string) string {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ginapse call")
		return ""
	}
}

func waitForCall(t *testing.T, ch <-chan string, substr string) string {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case v := <-ch:
			if strings.Contains(v, substr) {
				return v
			}
		case <-deadline:
			t.Fatalf("timed out waiting for call containing %q", substr)
			return ""
		}
	}
}

func waitBool(t *testing.T, ch <-chan bool) bool {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ginapse call")
		return false
	}
}

func TestGinapseWorkerHMACAndContextInjection(t *testing.T) {
	const secret = "shared-secret"
	calls := make(chan string, 8)
	validSig := make(chan bool, 8)
	ginapse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls <- r.Method + " " + r.URL.Path + "?" + r.URL.Query().Encode()
		body := ""
		if r.Body != nil {
			b, _ := io.ReadAll(r.Body)
			body = string(b)
		}
		ts := r.Header.Get("X-Ginapse-Internal-Timestamp")
		sig := r.Header.Get("X-Ginapse-Internal-Signature")
		expected := hmacHex(secret, ts+"\n"+strings.ToUpper(r.Method)+"\n"+r.URL.Path+"\n"+sha256hex(body))
		if ts == "" || sig != expected {
			t.Logf("bad signature: method=%s path=%s body=%q ts=%q sig=%q expected=%q", r.Method, r.URL.Path, body, ts, sig, expected)
		}
		validSig <- ts != "" && sig == expected
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"type":"decision","room":"auth","content":"use Clerk"}]`))
	}))
	defer ginapse.Close()

	seen := make(chan types.Payload, 1)
	upstream := capturingUpstream(t, seen)
	defer upstream.Close()

	cfg := types.Config{
		NVIDIABaseURL:               upstream.URL,
		GinapseEnabled:              true,
		GinapseBindingURL:           ginapse.URL,
		GinapseInternalHMAC:         secret,
		GinapseInternalHMACPrevious: "old-secret",
	}
	h := New(cfg).Handler()
	req := httptest.NewRequest(http.MethodPost, "/tok/v1/chat/completions",
		strings.NewReader(`{"model":"nvidia/moonshotai/kimi-k3","messages":[{"role":"user","content":"hi"}],"stream":false}`))
	req.Header.Set("X-Ginapse-Project", "myapp")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	for i := 0; i < 2; i++ {
		if ok := waitBool(t, validSig); !ok {
			t.Fatal("internal RPC request was not signed correctly")
		}
	}
	call := waitForCall(t, calls, "GET /internal/mem/context?")
	if !strings.Contains(call, "limit=20") {
		t.Fatalf("unexpected context call: %s", call)
	}
	payload := <-seen
	msgs, _ := payload["messages"].([]any)
	if len(msgs) < 2 {
		t.Fatalf("memory context was not injected: %v", msgs)
	}
	system, _ := msgs[0].(map[string]any)
	if text, _ := system["content"].(string); !strings.Contains(text, "use Clerk") {
		t.Fatalf("injected context missing observation: %q", text)
	}
}

func TestGinapseGoServeRoutesAndBearer(t *testing.T) {
	calls := make(chan string, 8)
	authorized := make(chan bool, 8)
	ginapse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls <- r.Method + " " + r.URL.Path
		authorized <- r.Header.Get("Authorization") == "Bearer gtoken"
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/api/context/") {
			_, _ = w.Write([]byte(`[{"type":"bugfix","room":"ci","content":"token expired"}]`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer ginapse.Close()

	seen := make(chan types.Payload, 1)
	upstream := capturingUpstream(t, seen)
	defer upstream.Close()

	cfg := types.Config{
		NVIDIABaseURL:   upstream.URL,
		GinapseEnabled:  true,
		GinapseLocalURL: ginapse.URL,
		GinapseMode:     "go-serve",
		GinapseToken:    "gtoken",
	}
	h := New(cfg).Handler()
	req := httptest.NewRequest(http.MethodPost, "/tok/v1/chat/completions",
		strings.NewReader(`{"model":"nvidia/moonshotai/kimi-k3","messages":[{"role":"user","content":"hi"}],"stream":false}`))
	req.Header.Set("X-Ginapse-Project", "my project")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if ok := waitBool(t, authorized); !ok {
		t.Fatal("bearer token was not sent to ginapse-go")
	}
	_ = waitForCall(t, calls, "GET /api/context/my")
	_ = seen
}

func TestGinapseKeepAliveAndSessionEndAreForwarded(t *testing.T) {
	calls := make(chan string, 16)
	ginapse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls <- r.Method + " " + r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"type":"decision","room":"auth","content":"ctx"}]`))
	}))
	defer ginapse.Close()

	upstream := fakeUpstream(t)
	defer upstream.Close()
	cfg := types.Config{NVIDIABaseURL: upstream.URL, GinapseEnabled: true, GinapseBindingURL: ginapse.URL}
	h := New(cfg).Handler()

	post := func(headers map[string]string) {
		req := httptest.NewRequest(http.MethodPost, "/tok/v1/chat/completions",
			strings.NewReader(`{"model":"nvidia/moonshotai/kimi-k3","messages":[{"role":"user","content":"hi"}],"stream":false}`))
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
	}

	// Establish the session in the proxy's in-memory map.
	post(map[string]string{"X-Ginapse-Project": "p", "X-Ginapse-Session": "s1", "X-Ginapse-Session-Start": "true"})
	_ = waitSignal(t, calls)

	// Keep-alive must reach ginapse (and it refreshes its own TTL).
	post(map[string]string{"X-Ginapse-Project": "p", "X-Ginapse-Session": "s1", "X-Ginapse-Session-Keep-Alive": "true"})
	_ = waitForCall(t, calls, "/internal/mem/session/keep-alive")

	// Session end must also be forwarded (fire-and-forget on the upstream path).
	post(map[string]string{"X-Ginapse-Project": "p", "X-Ginapse-Session": "s1", "X-Ginapse-Session-End": "true"})
	_ = waitForCall(t, calls, "/internal/mem/session/end")
}

// TestGinapseGoServeUsesServerSessionID verifies that when ginapse-go answers
// /api/sessions/start with its own generated UUID, keep-alive and session end
// target that server-side ID instead of the client-provided X-Ginapse-Session.
func TestGinapseGoServeUsesServerSessionID(t *testing.T) {
	calls := make(chan string, 16)
	ginapse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := ""
		if r.Body != nil {
			b, _ := io.ReadAll(r.Body)
			body = string(b)
		}
		calls <- r.Method + " " + r.URL.Path + " " + body
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/sessions/start":
			_, _ = w.Write([]byte(`{"session_id":"srv-uuid-123","previous_context":[]}`))
		case strings.HasPrefix(r.URL.Path, "/api/context/"):
			_, _ = w.Write([]byte(`[{"type":"learning","room":"general","content":"ctx"}]`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer ginapse.Close()

	upstream := fakeUpstream(t)
	defer upstream.Close()
	cfg := types.Config{
		NVIDIABaseURL:   upstream.URL,
		GinapseEnabled:  true,
		GinapseLocalURL: ginapse.URL,
		GinapseMode:     "go-serve",
		GinapseToken:    "gtoken",
	}
	h := New(cfg).Handler()
	post := func(headers map[string]string) {
		req := httptest.NewRequest(http.MethodPost, "/tok/v1/chat/completions",
			strings.NewReader(`{"model":"nvidia/moonshotai/kimi-k3","messages":[{"role":"user","content":"hi"}],"stream":false}`))
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
	}

	post(map[string]string{"X-Ginapse-Project": "psrv", "X-Ginapse-Session": "client-s1", "X-Ginapse-Session-Start": "true"})
	_ = waitForCall(t, calls, "POST /api/sessions/start")

	// Wait until the start response has been processed and the server UUID stored.
	deadline := time.Now().Add(3 * time.Second)
	for {
		ginapseMu.Lock()
		e, ok := ginapseSessions["psrv"]
		ginapseMu.Unlock()
		if ok && e.ServerID == "srv-uuid-123" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("ServerID not stored after session/start; entry=%+v ok=%v", e, ok)
		}
		time.Sleep(10 * time.Millisecond)
	}

	post(map[string]string{"X-Ginapse-Project": "psrv", "X-Ginapse-Session": "client-s1", "X-Ginapse-Session-Keep-Alive": "true"})
	if call := waitForCall(t, calls, "/api/sessions/keep-alive"); !strings.Contains(call, "srv-uuid-123") {
		t.Fatalf("keep-alive must use the server session ID, got: %s", call)
	}

	post(map[string]string{"X-Ginapse-Project": "psrv", "X-Ginapse-Session": "client-s1", "X-Ginapse-Session-End": "true"})
	if call := waitForCall(t, calls, "/api/sessions/srv-uuid-123/end"); !strings.Contains(call, "POST /api/sessions/srv-uuid-123/end") {
		t.Fatalf("session end must POST to the server session ID, got: %s", call)
	}
}
