package controllers

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"proxy-llms-go/internal/types"
)

// TestGinapseLiveGoServeIntegration runs the full flow against a real
// `ginapse serve` (go-serve REST surface): seed a memory, send a chat request
// through the proxy with X-Ginapse-* headers, and assert the memory is
// injected into the payload that reaches the LLM upstream.
//
// Skipped unless PROXY_LLMS_GINAPSE_LIVE_URL is set, e.g.:
//
//	PROXY_LLMS_GINAPSE_LIVE_URL=http://127.0.0.1:7437 \
//	PROXY_LLMS_GINAPSE_LIVE_TOKEN=livetest \
//	go test ./internal/controllers/ -run TestGinapseLiveGoServeIntegration -v
func TestGinapseLiveGoServeIntegration(t *testing.T) {
	liveURL := strings.TrimRight(os.Getenv("PROXY_LLMS_GINAPSE_LIVE_URL"), "/")
	if liveURL == "" {
		t.Skip("set PROXY_LLMS_GINAPSE_LIVE_URL (and optionally PROXY_LLMS_GINAPSE_LIVE_TOKEN) to run against a live ginapse serve")
	}
	token := os.Getenv("PROXY_LLMS_GINAPSE_LIVE_TOKEN")

	randBytes := make([]byte, 6)
	if _, err := rand.Read(randBytes); err != nil {
		t.Fatal(err)
	}
	suffix := hex.EncodeToString(randBytes)
	project := "live-test-" + suffix
	sessionID := "sess-" + suffix
	marker := "LIVE-MARKER-" + suffix

	bearer := func(req *http.Request) {
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}

	// 1. Seed a memory directly in ginapse (REST /api/save, bearer auth).
	saveBody, _ := json.Marshal(map[string]any{
		"title": marker + " inyectar en system", "type": "learning",
		"content": "contenido de prueba live", "project": project,
		"session_id": sessionID, "scope": "project", "privacy": "public",
	})
	req, _ := http.NewRequest(http.MethodPost, liveURL+"/api/save", bytes.NewReader(saveBody))
	req.Header.Set("Content-Type", "application/json")
	bearer(req)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("ginapse save: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ginapse save: status=%d (token correcto?)", resp.StatusCode)
	}

	// 2. The context endpoint must return the seeded observation.
	req, _ = http.NewRequest(http.MethodGet, liveURL+"/api/context/"+project, nil)
	bearer(req)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("ginapse context: %v", err)
	}
	ctxBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(ctxBody), marker) {
		t.Fatalf("context status=%d body=%s", resp.StatusCode, ctxBody)
	}

	// 3. Bearer auth must actually be enforced when a token is configured.
	if token != "" {
		req, _ = http.NewRequest(http.MethodGet, liveURL+"/api/context/"+project, nil)
		resp, err = http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("ginapse no-auth context: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("sin token: status=%d, want 401", resp.StatusCode)
		}
	}

	// 4. Through the proxy: the memory must be injected into the upstream payload.
	seen := make(chan types.Payload, 1)
	upstream := capturingUpstream(t, seen)
	defer upstream.Close()

	cfg := types.Config{
		NVIDIABaseURL:   upstream.URL,
		GinapseEnabled:  true,
		GinapseLocalURL: liveURL,
		GinapseMode:     "go-serve",
		GinapseToken:    token,
	}
	h := New(cfg).Handler()

	chatBody := `{"model":"nvidia/moonshotai/kimi-k3","messages":[{"role":"user","content":"hola"}],"stream":false}`
	rec := doJSONWithHeaders(t, h, http.MethodPost, "/tok/v1/chat/completions", chatBody, map[string]string{
		"X-Ginapse-Project":       project,
		"X-Ginapse-Session":       sessionID,
		"X-Ginapse-Session-Start": "true",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("chat con session-start: status=%d body=%s", rec.Code, rec.Body.String())
	}

	select {
	case payload := <-seen:
		msgs, _ := payload["messages"].([]any)
		found := false
		for _, m := range msgs {
			obj, _ := m.(map[string]any)
			if role, _ := obj["role"].(string); role == "system" {
				if text, _ := obj["content"].(string); strings.Contains(text, marker) {
					found = true
				}
			}
		}
		if !found {
			t.Fatalf("memoria %q no inyectada en el payload upstream: %v", marker, msgs)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("el upstream no recibió la petición")
	}

	// 5. Session end must be accepted (fire-and-forget hacia ginapse).
	rec = doJSONWithHeaders(t, h, http.MethodPost, "/tok/v1/chat/completions", chatBody, map[string]string{
		"X-Ginapse-Project":     project,
		"X-Ginapse-Session":     sessionID,
		"X-Ginapse-Session-End": "true",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("chat con session-end: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Drain the upstream payload of the session-end request (it also carried
	// the project header, so it was injected too) before the no-header check.
	select {
	case <-seen:
	case <-time.After(5 * time.Second):
		t.Fatal("el upstream no recibió la petición de session-end")
	}

	// 6. Sin header X-Ginapse-Project no debe haber inyección ni llamadas a ginapse.
	rec = doJSONWithHeaders(t, h, http.MethodPost, "/tok/v1/chat/completions", chatBody, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("chat sin headers ginapse: status=%d", rec.Code)
	}
	select {
	case payload := <-seen:
		msgs, _ := payload["messages"].([]any)
		for _, m := range msgs {
			obj, _ := m.(map[string]any)
			if role, _ := obj["role"].(string); role == "system" {
				if text, _ := obj["content"].(string); strings.Contains(text, "Ginapse Memory") {
					t.Fatalf("sin X-Ginapse-Project no debe inyectarse memoria: %q", text)
				}
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("el upstream no recibió la petición sin headers")
	}
}
