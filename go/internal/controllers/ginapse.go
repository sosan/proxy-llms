package controllers

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/types"
)

const ginapseSessionTTL = 30 * time.Minute

type ginapseSession struct {
	SessionID    string
	LastActivity time.Time
}

var (
	ginapseMu       sync.Mutex
	ginapseSessions = map[string]ginapseSession{}
)

// GinapseContext is the result of the session state machine and memory lookup.
type GinapseContext struct {
	Project   string
	SessionID string
	DoStart   bool
	DoEnd     bool
}

func (a *App) ginapseBaseURL() string {
	if !a.Cfg.GinapseEnabled {
		return ""
	}
	if a.Cfg.GinapseBindingURL != "" {
		return strings.TrimRight(a.Cfg.GinapseBindingURL, "/")
	}
	return strings.TrimRight(a.Cfg.GinapseLocalURL, "/")
}

// ginapseGoServe reports whether the target is the standalone Go HTTP server
// (/api/* + bearer token) instead of the Cloudflare Worker (/internal/* + HMAC).
func (a *App) ginapseGoServe() bool {
	switch strings.ToLower(a.Cfg.GinapseMode) {
	case "go", "go-serve", "goserve", "local", "rest":
		return true
	default:
		return false
	}
}

// ginapseRequest performs a memory RPC. path may carry a query string; the
// HMAC canonical path is always the query-less path, per internal-rpc-auth.md.
func (a *App) ginapseRequest(path string, body any) (*http.Response, error) {
	base := a.ginapseBaseURL()
	if base == "" {
		return nil, nil
	}
	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = json.Marshal(body)
		if err != nil {
			return nil, err
		}
	}
	method := http.MethodGet
	var reader io.Reader
	if body != nil {
		method = http.MethodPost
		reader = bytes.NewReader(bodyBytes)
	}
	req, err := http.NewRequest(method, base+path, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	parsed, err := url.Parse(path)
	if err != nil {
		return nil, err
	}
	if a.ginapseGoServe() {
		if a.Cfg.GinapseToken != "" {
			req.Header.Set("Authorization", "Bearer "+a.Cfg.GinapseToken)
		}
	} else if a.Cfg.GinapseInternalHMAC != "" {
		a.signInternalRequest(req, parsed.Path, method, bodyBytes)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	return client.Do(req)
}

// signInternalRequest implements the HMAC-SHA256 canonical request contract:
// "{timestamp}\n{METHOD}\n{PATH}\n{SHA256_HEX(body)}", lowercase hex signature.
func (a *App) signInternalRequest(req *http.Request, path, method string, body []byte) {
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	sum := sha256.Sum256(body)
	canonical := timestamp + "\n" + strings.ToUpper(method) + "\n" + path + "\n" + hex.EncodeToString(sum[:])
	mac := hmac.New(sha256.New, []byte(a.Cfg.GinapseInternalHMAC))
	_, _ = mac.Write([]byte(canonical))
	req.Header.Set("X-Ginapse-Internal-Timestamp", timestamp)
	req.Header.Set("X-Ginapse-Internal-Signature", hex.EncodeToString(mac.Sum(nil)))
}

// Endpoint adapters for the two Ginapse HTTP surfaces.
func (a *App) ginapseContextPath(project string) string {
	if a.ginapseGoServe() {
		return "/api/context/" + url.PathEscape(project)
	}
	return "/internal/mem/context?project=" + url.QueryEscape(project) + "&limit=20"
}

func (a *App) ginapseSessionStartPath() string {
	if a.ginapseGoServe() {
		return "/api/sessions/start"
	}
	return "/internal/mem/session/start"
}

func (a *App) ginapseSessionEndPath(sessionID string) string {
	if a.ginapseGoServe() {
		return "/api/sessions/" + url.PathEscape(sessionID) + "/end"
	}
	return "/internal/mem/session/end"
}

func (a *App) ginapseKeepAlivePath() string {
	if a.ginapseGoServe() {
		return "/api/sessions/keep-alive"
	}
	return "/internal/mem/session/keep-alive"
}

func (a *App) ginapseKeepAlive(sessionID string) {
	resp, err := a.ginapseRequest(a.ginapseKeepAlivePath(), map[string]string{"session_id": sessionID})
	if err != nil {
		logger.Error("[ginapse] keep-alive failed: %v", err)
		return
	}
	if resp == nil {
		return
	}
	resp.Body.Close()
}

func (a *App) ginapseSessionEnd(sessionID string) {
	path := a.ginapseSessionEndPath(sessionID)
	var body any = map[string]string{"session_id": sessionID}
	if a.ginapseGoServe() {
		body = nil // the REST route carries the session ID in the path
	}
	resp, err := a.ginapseRequest(path, body)
	if err != nil {
		logger.Error("[ginapse] session/end failed: %v", err)
		return
	}
	if resp == nil {
		return
	}
	resp.Body.Close()
}

// extractGinapseContext mirrors extractGinapseContext in ginapse-middleware.ts.
func (a *App) extractGinapseContext(r *http.Request) *GinapseContext {
	if a.ginapseBaseURL() == "" {
		return nil
	}
	project := r.Header.Get("X-Ginapse-Project")
	if project == "" {
		return nil
	}
	headerSession := r.Header.Get("X-Ginapse-Session")
	start := r.Header.Get("X-Ginapse-Session-Start") == "true"
	end := r.Header.Get("X-Ginapse-Session-End") == "true"
	keepAlive := r.Header.Get("X-Ginapse-Session-Keep-Alive") == "true"

	now := time.Now()
	ginapseMu.Lock()
	defer ginapseMu.Unlock()
	entry, exists := ginapseSessions[project]

	ctx := &GinapseContext{Project: project}
	switch {
	case start:
		ctx.SessionID = headerSession
		if ctx.SessionID == "" {
			ctx.SessionID = uuid()
		}
		ginapseSessions[project] = ginapseSession{SessionID: ctx.SessionID, LastActivity: now}
		ctx.DoStart = true
	case end:
		ctx.SessionID = headerSession
		if ctx.SessionID == "" && exists {
			ctx.SessionID = entry.SessionID
		}
		if ctx.SessionID == "" {
			ctx.SessionID = uuid()
		}
		delete(ginapseSessions, project)
		ctx.DoEnd = true
	case keepAlive:
		if exists {
			ctx.SessionID = entry.SessionID
			if headerSession != "" {
				ctx.SessionID = headerSession
			}
			entry.LastActivity = now
			ginapseSessions[project] = entry
			// Forward the real keep-alive so ginapse refreshes the TTL in D1.
			// Its own 1-per-minute throttle rejects excessive calls harmlessly.
			go a.ginapseKeepAlive(ctx.SessionID)
		} else {
			ctx.SessionID = headerSession
			if ctx.SessionID == "" {
				ctx.SessionID = uuid()
			}
			ginapseSessions[project] = ginapseSession{SessionID: ctx.SessionID, LastActivity: now}
			ctx.DoStart = true
		}
	case exists && now.Sub(entry.LastActivity) > ginapseSessionTTL:
		ctx.SessionID = uuid()
		ginapseSessions[project] = ginapseSession{SessionID: ctx.SessionID, LastActivity: now}
		ctx.DoStart = true
		ctx.DoEnd = true
	case exists:
		ctx.SessionID = entry.SessionID
		entry.LastActivity = now
		ginapseSessions[project] = entry
	default:
		ctx.SessionID = headerSession
		if ctx.SessionID == "" {
			ctx.SessionID = uuid()
		}
		ginapseSessions[project] = ginapseSession{SessionID: ctx.SessionID, LastActivity: now}
		ctx.DoStart = true
	}
	return ctx
}

// applyGinapseContextAndGetSession injects memory context into payload.messages.
func (a *App) applyGinapseContext(r *http.Request, payload types.Payload) *GinapseContext {
	gctx := a.extractGinapseContext(r)
	if gctx == nil {
		return nil
	}
	if gctx.DoStart {
		go func() {
			body := map[string]string{
				"project": gctx.Project, "session_id": gctx.SessionID,
			}
			if a.ginapseGoServe() {
				body["agent"] = gctx.SessionID
			}
			resp, err := a.ginapseRequest(a.ginapseSessionStartPath(), body)
			if err != nil {
				logger.Error("[ginapse] session/start failed: %v", err)
				return
			}
			if resp == nil {
				return
			}
			resp.Body.Close()
		}()
	}
	resp, err := a.ginapseRequest(a.ginapseContextPath(gctx.Project), nil)
	if err != nil {
		logger.Error("[ginapse] context fetch failed: %v", err)
		return nil
	}
	if resp == nil {
		return nil
	}
	defer resp.Body.Close()
	if !isOK(resp) {
		return nil
	}
	var observations []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&observations); err != nil {
		logger.Error("[ginapse] invalid context response: %v", err)
		return nil
	}
	if len(observations) == 0 {
		return nil
	}
	message := formatContextSystemMessage(gctx.Project, observations)
	injectSystemMessage(payload, message)
	return gctx
}

func isOK(resp *http.Response) bool { return resp.StatusCode >= 200 && resp.StatusCode < 300 }

func formatContextSystemMessage(project string, observations []map[string]any) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "[Ginapse Memory — project: %s, %d observation", project, len(observations))
	if len(observations) != 1 {
		sb.WriteString("s")
	}
	sb.WriteString("]\n\n")
	lines := make([]string, 0, len(observations))
	for i, obs := range observations {
		kind, _ := obs["type"].(string)
		room, _ := obs["room"].(string)
		if room == "" {
			room = "general"
		}
		content, _ := obs["content"].(string)
		if content == "" {
			content, _ = obs["excerpt"].(string)
		}
		if content == "" {
			content, _ = obs["title"].(string)
		}
		lines = append(lines, fmt.Sprintf("%d. [%s] %s: %s", i+1, kind, room, content))
	}
	if sb.Len()+len(strings.Join(lines, "\n")) > 8192 {
		sb.Reset()
		fmt.Fprintf(&sb, "[Ginapse Memory — project: %s, %d observation", project, len(observations))
		if len(observations) != 1 {
			sb.WriteString("s")
		}
		sb.WriteString("]\n\n")
		kept := 0
		for _, line := range lines {
			plain := line
			if idx := strings.Index(plain, ". "); idx >= 0 {
				plain = plain[idx+2:]
			}
			if sb.Len()+len(plain)+1 > 8192-50 {
				break
			}
			sb.WriteString(plain)
			sb.WriteByte('\n')
			kept++
		}
		fmt.Fprintf(&sb, "[... %d more observations truncated]", len(observations)-kept)
		return sb.String()
	}
	sb.WriteString(strings.Join(lines, "\n"))
	return sb.String()
}

func injectSystemMessage(payload types.Payload, message string) {
	if message == "" {
		return
	}
	msgs, _ := payload["messages"].([]any)
	if msgs == nil {
		msgs = []any{}
	}
	idx := len(msgs)
	for i, m := range msgs {
		if obj, ok := m.(map[string]any); ok {
			if role, _ := obj["role"].(string); role != "system" {
				idx = i
				break
			}
		}
	}
	entry := map[string]any{"role": "system", "content": message}
	if idx == len(msgs) {
		msgs = append(msgs, entry)
	} else {
		msgs = append(msgs, nil)
		copy(msgs[idx+1:], msgs[idx:])
		msgs[idx] = entry
	}
	payload["messages"] = msgs
}
