// Package tui renders a split terminal view: scrolling, selectable logs on the
// left (with an action bar) and a live rate-limit slot grid on the right.
// Built with Bubble Tea v2 + Bubbles v2 + Lip Gloss v2.
package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"runtime/debug"
	"sort"
	"strings"
	"time"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/tracing"
)

// SlotInfo is one scheduled quota slot.
type SlotInfo struct {
	At   string `json:"at"`
	Kind string `json:"kind"`
}

// ContextInfo mirrors the "context" object of the /debug/slots response.
type ContextInfo struct {
	Messages          int `json:"messages"`
	Tokens            int `json:"tokens"`
	LastMessageTokens int `json:"lastMessageTokens"`
	MaxTokens         int `json:"maxTokens"`
}

// LastRequest mirrors the "lastRequest" object of the /debug/slots response.
type LastRequest struct {
	ID         string  `json:"id"`
	Model      string  `json:"model"`
	Provider   string  `json:"provider"`
	Status     int     `json:"status"`
	Stream     bool    `json:"stream"`
	TTFTMs     float64 `json:"ttftMs"`
	GenMs      float64 `json:"genMs"`
	TotalMs    float64 `json:"totalMs"`
	PromptToks float64 `json:"promptTokens"`
	Completion float64 `json:"completion"`
	TokPerSec  float64 `json:"tokPerSec"`
	Finish     string  `json:"finish"`
	Error      string  `json:"error"`
}

// GinapseInfo mirrors the "ginapse" object of the /debug/slots response: the
// last heartbeat against the ginapse server (latency included).
type GinapseInfo struct {
	URL         string `json:"url"`
	OK          bool   `json:"ok"`
	LatencyMs   int64  `json:"latencyMs"`
	Checks      int64  `json:"checks"`
	LastCheckMs int64  `json:"lastCheckMs"`
	Error       string `json:"error,omitempty"`
}

// Snapshot mirrors the /debug/slots response.
type Snapshot struct {
	Provider           string           `json:"provider"`
	Limit              int              `json:"limit"`
	WindowMs           int64            `json:"windowMs"`
	DispatchesInWindow int              `json:"dispatchesInWindow"`
	DispatchWindowMs   int64            `json:"dispatchWindowMs"`
	DispatchNextExpiry int64            `json:"dispatchNextExpiryMs"`
	Used               int              `json:"used"`
	Free               int              `json:"free"`
	Slots              []SlotInfo       `json:"slots"`
	ByKind             map[string]int   `json:"byKind"`
	Inflight           int              `json:"inflight"`
	MaxConcurrent      int              `json:"maxConcurrent"`
	CircuitOpen        bool             `json:"circuitOpen"`
	CircuitRemainingMs int64            `json:"circuitRemainingMs"`
	Ginapse            *GinapseInfo     `json:"ginapse,omitempty"`
	Context            *ContextInfo     `json:"context,omitempty"`
	LastRequest        *LastRequest     `json:"lastRequest,omitempty"`
	Traces             []tracing.Record `json:"traces,omitempty"`
	Error              string           `json:"error,omitempty"`
}

// Options controls the live view.
type Options struct {
	BaseURL  string
	Provider string
	Interval time.Duration
}

type refreshMsg struct {
	snap Snapshot
	err  error
}

type logsMsg struct{}

func waitForLogs() tea.Cmd {
	return func() tea.Msg {
		<-logger.Notify()
		return logsMsg{}
	}
}

func refreshCmd(client *http.Client, opts Options, interval time.Duration) tea.Cmd {
	return tea.Tick(interval, func(time.Time) tea.Msg {
		snap, err := Fetch(context.Background(), client, opts)
		return refreshMsg{snap: snap, err: err}
	})
}

type button struct {
	label  string
	action string
}

var buttons = []button{
	{" Copiar todo (a) ", "copy_all"},
	{" Copiar sel. (c) ", "copy_sel"},
	{" Salir (q) ", "quit"},
}

type model struct {
	opts       Options
	client     *http.Client
	vp         viewport.Model
	ready      bool
	width      int
	height     int
	snap       Snapshot
	fetchErr   error
	logs       []string
	cursor     int  // raw log line under the cursor (moves freely with keys/mouse)
	cursorCol  int  // column (in cells) of the cursor within the line
	clicked    bool // cursor placed by mouse: single-cell cursor, no whole-line selection
	anchor     int  // selection anchor line; -1 = no selection
	anchorCol  int  // selection anchor column
	dragging   bool // left button held after a click in the log area
	follow     bool // auto-scroll to the newest log line
	focus      int
	showTraces bool
	status     string
	// render caches: re-rendering 1000 styled lines per mouse-motion event
	// is what made selection laggy.
	lineH         []int // wrapped height of each raw log line
	virt          []int // prefix sums of lineH (len = len(logs)+1): virtual line of raw i = virt[i]
	rendered      []string
	renderedSrc   []string
	renderedState []lineRenderState
}

// lineRenderState is the per-line input that produced rendered[i]; when both
// the raw line and this state are unchanged, the rendered string is reused.
type lineRenderState struct {
	selected bool
	c0, c1   int
	cursor   bool
	clicked  bool
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func newModel(opts Options) *model {
	vp := viewport.New(viewport.WithWidth(60), viewport.WithHeight(20))
	vp.SoftWrap = true // long log lines wrap instead of being cut off
	return &model{
		opts:   opts,
		client: &http.Client{Timeout: 3 * time.Second},
		vp:     vp,
		anchor: -1,
		follow: true,
		status: "↑/↓ mueven el cursor, shift+↑/↓ selecciona, 'a' copia todo, 'c' copia selección, 't' mezcla logs y trazas.",
	}
}

func (m *model) Init() tea.Cmd {
	return tea.Batch(
		refreshCmd(m.client, m.opts, m.opts.Interval),
		waitForLogs(),
	)
}

// levelStyle colors a log line by its [LEVEL] tag, except rate-limit lines,
// where the origin matters more than the severity: light orange for local
// denials (nothing sent to NVIDIA), light red for NVIDIA API 429s.
func levelStyle(line string) lipgloss.Style {
	if strings.Contains(line, "tool_call") {
		return toolCallStyle
	}
	if strings.Contains(line, "tool_result") {
		return toolResultStyle
	}
	if strings.Contains(line, "upstream #") {
		if strings.Contains(line, "HTTP 0") || strings.Contains(line, "· 4") || strings.Contains(line, "· 5") || strings.Contains(line, "retry") {
			return warnStyle
		}
		return attemptStyle
	}
	if strings.Contains(line, "slots request=") {
		return dimStyle
	}
	if strings.Contains(line, "continuación de prompt") {
		return titleStyle
	}
	if strings.Contains(line, "upstream: no enviado") {
		return localRateStyle
	}
	if strings.Contains(line, "upstream meta ·") {
		return attemptStyle
	}
	switch {
	case strings.Contains(line, "NVIDIA API 429") || strings.Contains(line, "NVIDIA_API_429") ||
		strings.Contains(line, "upstream_rate_limited"):
		return nvidiaRateStyle
	case strings.Contains(line, "LOCAL DENIAL") || strings.Contains(line, "LOCAL 429") ||
		strings.Contains(line, "local_rate_limited") || strings.Contains(line, "LOCAL_DENIAL") ||
		strings.Contains(line, "no request sent to NVIDIA API"):
		return localRateStyle
	}
	switch {
	case strings.Contains(line, "[ERROR]"):
		return errStyle
	case strings.Contains(line, "[WARN]"):
		return warnStyle
	case strings.Contains(line, "[NOTICE]"):
		return noticeStyle
	case strings.Contains(line, "[DEBUG]"):
		return debugStyle
	default:
		return lipgloss.NewStyle()
	}
}

func (m *model) loadLogs() {
	m.logs = logger.Tail(1000)
	if m.showTraces {
		m.logs = mergeLogsWithTraces(m.logs, m.snap.Traces)
	}
	if len(m.logs) == 0 {
		m.vp.SetContent("")
		m.lineH, m.virt = nil, nil
		m.rendered, m.renderedSrc, m.renderedState = nil, nil, nil
		return
	}
	m.cursor = clamp(m.cursor, 0, len(m.logs)-1)
	if m.anchor > len(m.logs)-1 {
		m.anchor = len(m.logs) - 1
	}
	if m.follow {
		m.cursor = len(m.logs) - 1
	}
	// Wrapped-height cache: virtualLineAt/rawLineAt become O(1)/O(log n)
	// instead of O(n) lipgloss.Width scans per mouse event.
	width := m.vp.Width()
	m.lineH = make([]int, len(m.logs))
	m.virt = make([]int, len(m.logs)+1)
	for i, line := range m.logs {
		h := 1
		if width > 0 {
			h = max(1, (lipgloss.Width(line)+width-1)/width)
		}
		m.lineH[i] = h
		m.virt[i+1] = m.virt[i] + h
	}
	lo, hi, hasSel := m.selectionRange()
	lines := make([]string, len(m.logs))
	src := make([]string, len(m.logs))
	states := make([]lineRenderState, len(m.logs))
	for i, line := range m.logs {
		base := levelStyle(line)
		st := lineRenderState{cursor: i == m.cursor, clicked: m.clicked && i == m.cursor}
		if hasSel && i >= lo && i <= hi {
			c0, c1 := m.selectionCols(i, lo, hi)
			st.selected, st.c0, st.c1 = true, c0, c1
		}
		if i < len(m.renderedSrc) && m.renderedSrc[i] == line && m.renderedState[i] == st {
			lines[i] = m.rendered[i] // unchanged line: reuse the styled string
		} else {
			switch {
			case st.selected:
				lines[i] = renderSelected(line, st.c0, st.c1, base, st.cursor)
			case st.cursor && st.clicked:
				lines[i] = renderCellCursor(line, m.cursorCol, base)
			case st.cursor:
				lines[i] = cursorStyle.Render(line)
			default:
				lines[i] = base.Render(line)
			}
		}
		src[i] = line
		states[i] = st
	}
	m.rendered, m.renderedSrc, m.renderedState = lines, src, states
	m.vp.SetContent(strings.Join(lines, "\n"))
	if m.follow {
		m.vp.GotoBottom()
	} else {
		m.ensureVisible()
	}
}

// mergeLogsWithTraces adds a compact trace tree immediately after each
// matching [trace] log row, keeping the prompt and its upstream activity
// together in the left pane.
func mergeLogsWithTraces(logs []string, traces []tracing.Record) []string {
	byID := make(map[string]tracing.Record, len(traces))
	for _, trace := range traces {
		byID[trace.RequestID] = trace
	}
	merged := make([]string, 0, len(logs)+len(traces)*3)
	for _, line := range logs {
		merged = append(merged, line)
		marker := "[trace] prompt="
		at := strings.Index(line, marker)
		if at < 0 {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line[at:], marker))
		if len(fields) == 0 {
			continue
		}
		id := fields[0]
		trace, ok := byID[id]
		if !ok {
			continue
		}
		if trace.ParentRequestID != "" {
			relation := "    ├─ continuación de prompt " + trace.ParentRequestID
			for _, result := range trace.InputToolResult {
				if result.ID == "" {
					continue
				}
				if parent, exists := byID[trace.ParentRequestID]; exists {
					for _, call := range parent.OutputToolCall {
						if call.ID == result.ID {
							relation += " · tool_call"
							if call.Name != "" {
								relation += " " + call.Name
							}
							relation += " · " + call.ID
							break
						}
					}
				}
				break
			}
			merged = append(merged, relation)
		}
		for i, attempt := range trace.Attempts {
			branch := "├─"
			if i == len(trace.Attempts)-1 && len(trace.InputToolResult)+len(trace.OutputToolCall) == 0 {
				branch = "└─"
			}
			row := fmt.Sprintf("    %s upstream #%d · HTTP %d · %.0fms", branch, attempt.Number, attempt.Status, attempt.DurationMs)
			if attempt.Error != "" {
				row += " · " + attempt.Error
			}
			if attempt.RetryDelayMs > 0 {
				row += fmt.Sprintf(" · retry %.0fms", attempt.RetryDelayMs)
			}
			merged = append(merged, row)
			if len(attempt.Diagnostics) > 0 {
				keys := make([]string, 0, len(attempt.Diagnostics))
				for key := range attempt.Diagnostics {
					keys = append(keys, key)
				}
				sort.Strings(keys)
				parts := make([]string, 0, len(keys))
				for _, key := range keys {
					parts = append(parts, key+"="+attempt.Diagnostics[key])
				}
				merged = append(merged, "       upstream meta · "+strings.Join(parts, " · "))
			}
		}
		for i, result := range trace.InputToolResult {
			branch := "├─"
			if i == len(trace.InputToolResult)-1 && len(trace.OutputToolCall) == 0 {
				branch = "└─"
			}
			label := "tool_result"
			if result.Name != "" {
				label += " " + result.Name
			}
			if result.ID != "" {
				label += " · " + result.ID
			}
			merged = append(merged, "    "+branch+" "+label)
		}
		for i, call := range trace.OutputToolCall {
			branch := "├─"
			if i == len(trace.OutputToolCall)-1 {
				branch = "└─"
			}
			label := "tool_call"
			if call.Name != "" {
				label += " " + call.Name
			}
			if call.ID != "" {
				label += " · " + call.ID
			}
			merged = append(merged, "    "+branch+" "+label)
		}
		if trace.Status == http.StatusTooManyRequests && len(trace.Attempts) == 0 && trace.Error == "local_rate_limited" {
			merged = append(merged, "    └─ upstream: no enviado · denegación local (circuito/cuota)")
		}
		merged = append(merged, fmt.Sprintf("       slots request=%d tool_result=%d tool_call=%d · finish=%s · parent=%s",
			trace.Slots.Request, trace.Slots.ToolResult, trace.Slots.ToolCall, orDash(trace.FinishReason), orDash(trace.ParentRequestID)))
	}
	return merged
}

// renderSelected renders one raw log line highlighting the cell range
// [c0,c1) with the selection style; the cursor line keeps its cursor style on
// the unselected parts.
func renderSelected(raw string, c0, c1 int, base lipgloss.Style, cursorLine bool) string {
	runes := []rune(raw)
	c0 = clamp(c0, 0, len(runes))
	c1 = clamp(c1, c0, len(runes))
	edge := base
	if cursorLine {
		edge = cursorStyle
	}
	return edge.Render(string(runes[:c0])) + selStyle.Render(string(runes[c0:c1])) + edge.Render(string(runes[c1:]))
}

// renderCellCursor renders a mouse-placed cursor: a single inverted cell at
// col instead of highlighting the whole line.
func renderCellCursor(raw string, col int, base lipgloss.Style) string {
	runes := []rune(raw)
	col = clamp(col, 0, len(runes))
	end := min(col+1, len(runes))
	return base.Render(string(runes[:col])) + cursorStyle.Render(string(runes[col:end])) + base.Render(string(runes[end:]))
}

// selectionRange returns the selected raw-line range. Without an anchor the
// selection is just the cursor line.
func (m *model) selectionRange() (lo, hi int, ok bool) {
	if len(m.logs) == 0 {
		return 0, 0, false
	}
	cursor := clamp(m.cursor, 0, len(m.logs)-1)
	if m.anchor < 0 {
		return cursor, cursor, false
	}
	lo, hi = clamp(m.anchor, 0, len(m.logs)-1), cursor
	if lo > hi {
		lo, hi = hi, lo
	}
	return lo, hi, true
}

// selectionCols returns the selected cell range within line i, given the
// selected line range [lo,hi].
func (m *model) selectionCols(i, lo, hi int) (c0, c1 int) {
	runes := len([]rune(m.logs[i]))
	if lo == hi {
		return min(m.anchorCol, m.cursorCol), max(m.anchorCol, m.cursorCol)
	}
	if i == lo {
		if m.anchor == lo {
			return m.anchorCol, runes
		}
		return m.cursorCol, runes
	}
	if i == hi {
		if m.anchor == hi {
			return 0, m.anchorCol
		}
		return 0, m.cursorCol
	}
	return 0, runes
}

// moveCursor moves the free cursor by delta lines. extend=true (shift+arrows)
// grows the selection from the anchor; otherwise the selection is cleared.
func (m *model) moveCursor(delta int, extend bool) {
	if len(m.logs) == 0 {
		return
	}
	m.clicked = false // keyboard cursor keeps the full-line highlight
	if extend {
		if m.anchor < 0 {
			m.anchor = m.cursor
			m.anchorCol = 0
		}
	} else {
		m.anchor = -1
	}
	m.cursor = clamp(m.cursor+delta, 0, len(m.logs)-1)
	if delta < 0 {
		m.cursorCol = 0
	} else {
		m.cursorCol = len([]rune(m.logs[m.cursor]))
	}
	m.follow = m.cursor == len(m.logs)-1
	m.ensureVisible()
}

// ensureVisible scrolls the viewport so the cursor line is on screen.
func (m *model) ensureVisible() {
	h := m.vp.Height()
	if h <= 0 {
		return
	}
	v := m.virtualLineAt(m.cursor)
	if v < m.vp.YOffset() {
		m.vp.SetYOffset(v)
	}
	if v >= m.vp.YOffset()+h {
		m.vp.SetYOffset(v - h + 1)
	}
}

// virtualLineAt converts a raw log-line index to the viewport YOffset
// (virtual, wrapped lines). O(1) via the prefix-sum cache built in loadLogs.
func (m *model) virtualLineAt(raw int) int {
	if len(m.virt) > 0 {
		return m.virt[min(max(raw, 0), len(m.virt)-1)]
	}
	width := m.vp.Width()
	if width <= 0 {
		return raw
	}
	total := 0
	for i := range min(raw, len(m.logs)) {
		total += max(1, (lipgloss.Width(m.logs[i])+width-1)/width)
	}
	return total
}

func (m *model) rawLineAt(yoffset int) int {
	if len(m.virt) > 1 {
		// first raw line whose wrapped segment ends past yoffset
		return min(sort.Search(len(m.logs), func(i int) bool { return m.virt[i+1] > yoffset }), len(m.logs)-1)
	}
	width := m.vp.Width()
	if width <= 0 || len(m.logs) == 0 {
		return max(0, len(m.logs)-1)
	}
	total := 0
	for i, line := range m.logs {
		h := max(1, (lipgloss.Width(line)+width-1)/width)
		if yoffset >= total && yoffset < total+h {
			return i
		}
		total += h
	}
	return max(0, len(m.logs)-1)
}

// selectionText returns the exact selected substring: full lines between the
// anchor and cursor lines, trimmed to the anchor/cursor columns on the edge
// lines.
func (m *model) selectionText() string {
	if len(m.logs) == 0 {
		return ""
	}
	lo, hi, hasSel := m.selectionRange()
	if !hasSel {
		if m.clicked {
			return "" // a plain click selects nothing
		}
		return m.logs[m.cursor]
	}
	parts := make([]string, 0, hi-lo+1)
	for i := lo; i <= hi; i++ {
		c0, c1 := m.selectionCols(i, lo, hi)
		runes := []rune(m.logs[i])
		c0 = clamp(c0, 0, len(runes))
		c1 = clamp(c1, c0, len(runes))
		parts = append(parts, string(runes[c0:c1]))
	}
	return strings.Join(parts, "\n")
}

func (m *model) runAction(action string) (tea.Model, tea.Cmd) {
	switch action {
	case "copy_all":
		m.status = fmt.Sprintf("Copiadas %d líneas al portapapeles (OSC52)", len(m.logs))
		return m, tea.SetClipboard(strings.Join(m.logs, "\n"))
	case "copy_sel":
		text := m.selectionText()
		if text == "" {
			m.status = "Sin selección: arrastra con el ratón o usa shift+↑/↓"
			return m, nil
		}
		m.status = fmt.Sprintf("Copiada selección (%d caracteres) al portapapeles", len(text))
		return m, tea.SetClipboard(text)
	case "quit":
		return m, func() tea.Msg { return tea.Quit() }
	}
	return m, nil
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyMsg:
		switch msg.String() {
		case "q", "ctrl+c":
			return m, func() tea.Msg { return tea.Quit() }
		case "esc":
			m.anchor = -1
			m.status = "Selección limpiada"
			return m, nil
		case "a":
			return m.runAction("copy_all")
		case "c":
			return m.runAction("copy_sel")
		case "t":
			m.showTraces = !m.showTraces
			if m.showTraces {
				m.status = "Logs + trazas: prompt → upstream → tool_calls / tool_results (t vuelve a logs)"
			} else {
				m.status = "Logs normales (t muestra los árboles de trazas)"
			}
			m.loadLogs()
			return m, nil
		case "tab":
			m.focus = (m.focus + 1) % len(buttons)
			return m, nil
		case "enter":
			return m.runAction(buttons[m.focus].action)
		case "up", "k":
			m.moveCursor(-1, false)
			return m, nil
		case "down", "j":
			m.moveCursor(1, false)
			return m, nil
		case "shift+up", "shift+k":
			m.moveCursor(-1, true)
			return m, nil
		case "shift+down", "shift+j":
			m.moveCursor(1, true)
			return m, nil
		case "pgup":
			m.moveCursor(-max(1, m.vp.Height()), false)
			return m, nil
		case "pgdown":
			m.moveCursor(max(1, m.vp.Height()), false)
			return m, nil
		case "home":
			m.moveCursor(-len(m.logs), false)
			return m, nil
		case "end":
			m.moveCursor(len(m.logs), false)
			return m, nil
		}
		var cmd tea.Cmd
		m.vp, cmd = m.vp.Update(msg)
		return m, cmd

	case tea.MouseClickMsg:
		mouse := msg.Mouse()
		if idx, ok := buttonAt(mouse.X, mouse.Y, m.vp.Height(), m.width*7/10); ok {
			m.focus = idx
			return m.runAction(buttons[idx].action)
		}
		if line, col, ok := m.logCellAt(mouse.X, mouse.Y); ok {
			m.cursor, m.cursorCol = line, col
			m.clicked = true // plain click: cell cursor, no whole-line selection
			m.anchor = -1    // the drag re-anchors at the click cell
			m.dragging = mouse.Button == tea.MouseLeft
			m.follow = line == len(m.logs)-1
			m.ensureVisible()
			m.loadLogs()
			return m, nil
		}
		m.dragging = false
		var cmd tea.Cmd
		m.vp, cmd = m.vp.Update(msg)
		return m, cmd

	case tea.MouseMotionMsg:
		// Cell-motion mode only reports motion while a button is held: this
		// is a drag. Extend the selection from the anchor to the hovered cell.
		mouse := msg.Mouse()
		if m.dragging && mouse.Button == tea.MouseLeft {
			if line, col, ok := m.logCellAt(mouse.X, mouse.Y); ok {
				if m.anchor < 0 {
					m.anchor, m.anchorCol = m.cursor, m.cursorCol
				}
				if line == m.cursor && col == m.cursorCol {
					return m, nil // same cell: skip the re-render
				}
				m.cursor, m.cursorCol = line, col
				m.follow = false
				m.ensureVisible()
				m.loadLogs()
				return m, nil
			}
		}
		return m, nil

	case tea.MouseReleaseMsg:
		m.dragging = false
		return m, nil

	case tea.MouseWheelMsg:
		mouse := msg.Mouse()
		switch mouse.Button {
		case tea.MouseWheelUp:
			m.moveCursor(-3, false)
		case tea.MouseWheelDown:
			m.moveCursor(3, false)
		}
		return m, nil

	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		logWidth := m.width * 7 / 10
		if logWidth < 30 {
			logWidth = 30
		}
		m.vp.SetWidth(max(1, logWidth-7)) // leave room for the scrollbar column
		logHeight := m.height - 7
		if logHeight < 1 {
			logHeight = 1
		}
		m.vp.SetHeight(logHeight)
		m.vp.SoftWrap = true
		m.ready = true
		m.loadLogs()
		return m, nil

	case logsMsg:
		m.loadLogs()
		return m, waitForLogs()

	case refreshMsg:
		m.fetchErr = msg.err
		if msg.err == nil {
			m.snap = msg.snap
		}
		m.loadLogs()
		return m, refreshCmd(m.client, m.opts, m.opts.Interval)
	}
	return m, nil
}

// logLineAt maps terminal coordinates to a raw log line. The left box has a
// border row (0) and a title row (1); the viewport content starts at row 2.
func (m *model) logLineAt(x, y int) (int, bool) {
	line, _, ok := m.logCellAt(x, y)
	return line, ok
}

// logCellAt maps terminal coordinates to a raw log line and the column (in
// runes) within that line. Soft wrap cuts lines hard at the viewport width,
// so the virtual line v maps to raw line rawLineAt(v) plus the wrapped
// segment (v - virtualLineAt(raw)) * width cells, plus the x offset inside
// the segment (content starts at x=1, right after the box border).
func (m *model) logCellAt(x, y int) (line, col int, ok bool) {
	if len(m.logs) == 0 || y < 2 || y >= 2+m.vp.Height() {
		return 0, 0, false
	}
	logPaneWidth := m.width * 7 / 10
	if logPaneWidth < 30 {
		logPaneWidth = 30
	}
	if x >= logPaneWidth {
		return 0, 0, false // click landed in the right (slots) pane
	}
	width := m.vp.Width()
	if width <= 0 {
		return 0, 0, false
	}
	v := y - 2 + m.vp.YOffset() // virtual (wrapped) line index
	raw := m.rawLineAt(v)
	seg := v - m.virtualLineAt(raw)
	cx := clamp(x-1, 0, width-1) // content starts at x=1; scrollbar column clamps to the last cell
	cell := seg*width + cx
	col = runeIndexAtCell(m.logs[raw], cell)
	return raw, col, true
}

// runeIndexAtCell converts a cell offset into the rune index that starts at
// that cell (wide runes count as 2 cells).
func runeIndexAtCell(s string, cell int) int {
	if cell <= 0 {
		return 0
	}
	w := 0
	for i, r := range s {
		if w >= cell {
			return i
		}
		w += max(1, lipgloss.Width(string(r)))
	}
	return len([]rune(s))
}

func buttonAt(x, y, logHeight, logWidth int) (int, bool) {
	buttonsRow := 4 + logHeight
	if y != buttonsRow {
		return 0, false
	}
	cursor := 1 // content starts right after the left border column
	for i, b := range buttons {
		w := lipgloss.Width(b.label) + 2 // label + horizontal padding
		if x >= cursor && x < cursor+w {
			return i, true
		}
		cursor += w + 1 // +1 for the space between buttons
	}
	_ = logWidth
	return 0, false
}

var (
	titleStyle      = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("39"))
	boxStyle        = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("240"))
	okStyle         = lipgloss.NewStyle().Foreground(lipgloss.Color("42"))
	badStyle        = lipgloss.NewStyle().Foreground(lipgloss.Color("196"))
	dimStyle        = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	buttonStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("252")).Background(lipgloss.Color("238")).Padding(0, 1)
	focusStyle      = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("16")).Background(lipgloss.Color("51")).Padding(0, 1)
	selStyle        = lipgloss.NewStyle().Foreground(lipgloss.Color("201")).Background(lipgloss.Color("53"))
	cursorStyle     = lipgloss.NewStyle().Background(lipgloss.Color("238")).Foreground(lipgloss.Color("255"))
	errStyle        = lipgloss.NewStyle().Foreground(lipgloss.Color("196"))
	warnStyle       = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
	noticeStyle     = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("51"))
	debugStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	attemptStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("39"))
	toolCallStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("42"))
	toolResultStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("201"))
	// Rate-limit origin: light orange = denied locally (no upstream call),
	// light red = denied by the NVIDIA API itself.
	localRateStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("216"))
	nvidiaRateStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("210"))
)

func renderButtons(focus int) string {
	parts := make([]string, 0, len(buttons))
	for i, b := range buttons {
		style := buttonStyle
		if i == focus {
			style = focusStyle
		}
		parts = append(parts, style.Render(b.label))
	}
	return strings.Join(parts, " ")
}

func (m *model) View() tea.View {
	if !m.ready {
		v := tea.NewView("Inicializando TUI…")
		v.AltScreen = true
		return v
	}
	logsWidth := m.width * 7 / 10
	if logsWidth < 30 {
		logsWidth = 30
	}
	slotsWidth := m.width - logsWidth - 2
	if slotsWidth < 20 {
		slotsWidth = 20
	}
	boxHeight := m.height - 2
	if boxHeight < 8 {
		boxHeight = 8
	}

	status := m.status
	if lo, hi, ok := m.selectionRange(); ok && m.anchor >= 0 {
		status = selStyle.Render(fmt.Sprintf("SELECCIÓN líneas %d-%d (%d caracteres, c copiar, Esc limpiar)", lo+1, hi+1, len(m.selectionText())))
	} else if len(m.logs) > 0 {
		status = fmt.Sprintf("%s  |  línea %d/%d", m.status, m.cursor+1, len(m.logs))
	}
	leftInner := strings.Join([]string{
		titleStyle.Render(" LOGS "),
		withScrollbar(m.vp.View(), m.vp.Width(), m.vp.Height(), m.vp.YOffset(), m.vp.TotalLineCount()),
		dimStyle.Render(strings.Repeat("─", max(0, logsWidth-5))),
		status,
		renderButtons(m.focus),
	}, "\n")
	left := boxStyle.Width(logsWidth - 2).Height(boxHeight - 2).Render(leftInner)
	rightTitle, rightContent := " SLOTS ", renderSlots(m.snap, m.fetchErr, slotsWidth-4, boxHeight-2)
	right := boxStyle.Width(slotsWidth - 2).Height(boxHeight - 2).Render(
		titleStyle.Render(rightTitle) + "\n" + rightContent)
	view := tea.NewView(lipgloss.JoinHorizontal(lipgloss.Top, left, right))
	view.AltScreen = true
	view.MouseMode = tea.MouseModeCellMotion
	return view
}

// withScrollbar appends a vertical scrollbar column to a viewport frame.
func withScrollbar(content string, width, height, offset, total int) string {
	if width <= 0 || height <= 0 {
		return content
	}
	lines := strings.Split(content, "\n")
	if len(lines) > height {
		lines = lines[:height]
	}
	for len(lines) < height {
		lines = append(lines, "")
	}
	track := make([]string, height)
	for i := range track {
		track[i] = "│"
	}
	if total > height {
		thumbSize := height * height / total
		if thumbSize < 1 {
			thumbSize = 1
		}
		if thumbSize > height {
			thumbSize = height
		}
		maxOffset := total - height
		start := offset * (height - thumbSize) / maxOffset
		if start < 0 {
			start = 0
		}
		if start > height-thumbSize {
			start = height - thumbSize
		}
		for i := start; i < start+thumbSize; i++ {
			track[i] = "█"
		}
	} else {
		for i := range track {
			track[i] = "·"
		}
	}
	for i, line := range lines {
		lines[i] = lipgloss.NewStyle().Width(width).Render(line) + " " + dimStyle.Render(track[i])
	}
	return strings.Join(lines, "\n")
}

// renderSlots builds the right-hand pane content.
func renderSlots(s Snapshot, fetchErr error, width, maxRows int) string {
	var b strings.Builder
	if fetchErr != nil {
		b.WriteString(badStyle.Render("Error: " + fetchErr.Error()))
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "proveedor: %s\n", s.Provider)
	if g := s.Ginapse; g != nil {
		if g.OK {
			fmt.Fprintf(&b, "ginapse: %s %s latencia=%dms checks=%d\n",
				okStyle.Render("●"), g.URL, g.LatencyMs, g.Checks)
		} else {
			errMsg := g.Error
			if errMsg == "" {
				errMsg = "sin respuesta"
			}
			fmt.Fprintf(&b, "ginapse: %s %s — %s\n", badStyle.Render("●"), g.URL, errMsg)
		}
	} else {
		b.WriteString(dimStyle.Render("ginapse: desactivado"))
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "usa=%d  libre=%d  limite=%d  ventana=%ds\n", s.Used, s.Free, s.Limit, s.WindowMs/1000)
	fmt.Fprintf(&b, "inflight=%d/%d  circuito=", s.Inflight, s.MaxConcurrent)
	if s.CircuitOpen {
		b.WriteString(badStyle.Render(fmt.Sprintf("ABIERTO (%ds)", s.CircuitRemainingMs/1000)))
	} else {
		b.WriteString(okStyle.Render("CERRADO"))
	}
	b.WriteString("\n")
	if s.Context != nil {
		pct := 0
		if s.Context.MaxTokens > 0 {
			pct = s.Context.Tokens * 100 / s.Context.MaxTokens
		}
		fmt.Fprintf(&b, "contexto: %d/%d tokens (%d%%)  msgs=%d  último=%d\n",
			s.Context.Tokens, s.Context.MaxTokens, pct, s.Context.Messages, s.Context.LastMessageTokens)
	}
	if lr := s.LastRequest; lr != nil {
		statusStyle := okStyle
		if lr.Status >= 500 || lr.Error != "" {
			statusStyle = badStyle
		} else if lr.Status >= 400 {
			statusStyle = warnStyle
		}
		fmt.Fprintf(&b, "último: %s %s %s stream=%t ttft=%.0fms gen=%.0fms total=%.0fms tok/s=%.2f finish=%s\n",
			statusStyle.Render(fmt.Sprintf("%d", lr.Status)), lr.Model, lr.ID,
			lr.Stream, lr.TTFTMs, lr.GenMs, lr.TotalMs, lr.TokPerSec, orDash(lr.Finish))
	}
	b.WriteString("\n")

	kinds := make([]string, 0, len(s.ByKind))
	for k := range s.ByKind {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	b.WriteString("tipos: ")
	for _, k := range kinds {
		fmt.Fprintf(&b, "%s=%d  ", k, s.ByKind[k])
	}
	b.WriteString("\n")
	dispatchWindow := s.DispatchWindowMs
	if dispatchWindow <= 0 {
		dispatchWindow = s.WindowMs
	}
	remaining := int64(0)
	if s.DispatchesInWindow > 0 && s.DispatchNextExpiry > 0 {
		remaining = (s.DispatchNextExpiry + 999) / 1000
	}
	dispatchLine := fmt.Sprintf("NVIDIA: %d/%d | %ds", s.DispatchesInWindow, s.Limit, dispatchWindow/1000)
	if remaining > 0 {
		dispatchLine += fmt.Sprintf(" | -1 en %ds", remaining)
	}
	if s.Limit > 0 && s.DispatchesInWindow >= s.Limit-2 {
		b.WriteString(warnStyle.Render(dispatchLine))
		b.WriteString("\n\n")
	} else {
		b.WriteString(dispatchLine)
		b.WriteString("\n\n")
	}

	// Leyenda en vertical.
	glyph := func(kind string) string {
		switch kind {
		case "tool_result":
			return lipgloss.NewStyle().Foreground(lipgloss.Color("201")).Render("◆")
		case "tool_call":
			return lipgloss.NewStyle().Foreground(lipgloss.Color("51")).Render("★")
		default:
			return lipgloss.NewStyle().Foreground(lipgloss.Color("214")).Render("■")
		}
	}
	b.WriteString(glyph("request") + " request\n")
	b.WriteString(glyph("tool_result") + " tool_result\n")
	b.WriteString(glyph("tool_call") + " tool_call\n")
	b.WriteString(dimStyle.Render("·") + " libre\n")
	b.WriteString("\n")

	// Matriz horizontal: hasta slotsPerRow slots por fila (los más antiguos a
	// la izquierda/arriba, son los que antes liberan cuota), recortada a las
	// filas disponibles.
	const slotsPerRow = 10
	avail := maxRows - strings.Count(b.String(), "\n")
	if avail < 1 {
		avail = 1
	}
	total := s.Limit
	if total < 0 {
		total = 0
	}
	rows := (total + slotsPerRow - 1) / slotsPerRow
	shown := min(rows, avail)
	for r := 0; r < shown; r++ {
		var row strings.Builder
		for c := 0; c < slotsPerRow; c++ {
			i := r*slotsPerRow + c
			if i >= total {
				break
			}
			if i < len(s.Slots) {
				row.WriteString(glyph(s.Slots[i].Kind))
			} else {
				row.WriteString(dimStyle.Render("·"))
			}
			if c < slotsPerRow-1 && i+1 < total {
				row.WriteString(" ")
			}
		}
		b.WriteString(row.String())
		b.WriteString("\n")
	}
	if rows > shown {
		b.WriteString(dimStyle.Render(fmt.Sprintf("… %d filas más\n", rows-shown)))
	}
	return b.String()
}

// Fetch obtains one snapshot from the running proxy.
func Fetch(ctx context.Context, client *http.Client, opts Options) (Snapshot, error) {
	var out Snapshot
	url := strings.TrimRight(opts.BaseURL, "/") + "/debug/slots?provider=" + opts.Provider
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return out, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return out, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	err = json.NewDecoder(resp.Body).Decode(&out)
	return out, err
}

// Run starts the split-view program. Plain log output is muted while the alt
// screen is active; all lines remain in the scrolling/selectable viewport.
// A panic inside the TUI is logged (with stack) to the durable file log and
// returned as an error, so the caller can fall back to headless mode instead
// of dying with the TUI gone and no trace on disk.
func Run(ctx context.Context, opts Options) (err error) {
	if opts.Interval <= 0 {
		opts.Interval = 2 * time.Second
	}
	prevSink := logger.Sink()
	logger.SetSink(io.Discard)
	// The log pane is a live monitor: record INFO lines (access/metrics) into
	// the history even without DEBUG=true. The sink stays discarded, so
	// nothing leaks to stderr while the alt screen is active.
	logger.SetHistoryInfo(true)
	defer func() {
		logger.SetSink(prevSink)
		logger.SetHistoryInfo(false)
		if r := recover(); r != nil {
			logger.Error("TUI panic: %v\n%s", r, debug.Stack())
			err = fmt.Errorf("tui panic: %v", r)
		}
	}()

	p := tea.NewProgram(newModel(opts), tea.WithContext(ctx))
	_, err = p.Run()
	return err
}
