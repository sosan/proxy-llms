package tui

import (
	"errors"
	"image/color"
	"io"
	"strings"
	"testing"
	"time"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"proxy-llms-go/internal/logger"
)

func TestRenderSlots(t *testing.T) {
	frame := renderSlots(Snapshot{
		Provider: "nvidia", Limit: 4, WindowMs: 60_000,
		Used: 3, Free: 1,
		Slots: []SlotInfo{
			{At: "2026-01-01T00:00:00.000Z", Kind: "request"},
			{At: "2026-01-01T00:00:01.000Z", Kind: "tool_result"},
			{At: "2026-01-01T00:00:02.000Z", Kind: "tool_call"},
		},
		ByKind:        map[string]int{"request": 1, "tool_result": 1, "tool_call": 1},
		Inflight:      1,
		MaxConcurrent: 6,
	}, nil, 40, 30)

	for _, want := range []string{
		"usa=3", "libre=1", "request=1", "tool_result=1", "tool_call=1",
		"inflight=1/6", "CERRADO", "libre",
	} {
		if !strings.Contains(frame, want) {
			t.Errorf("frame missing %q: %s", want, frame)
		}
	}

	withError := renderSlots(Snapshot{}, errors.New("boom"), 40, 30)
	if !strings.Contains(withError, "boom") {
		t.Fatalf("fetch error not rendered: %s", withError)
	}
}

func TestRenderSlotsGinapse(t *testing.T) {
	ok := renderSlots(Snapshot{Ginapse: &GinapseInfo{
		URL: "http://127.0.0.1:7437", OK: true, LatencyMs: 12, Checks: 7,
	}}, nil, 40, 30)
	for _, want := range []string{"ginapse:", "http://127.0.0.1:7437", "latencia=12ms", "checks=7"} {
		if !strings.Contains(ok, want) {
			t.Errorf("ok frame missing %q: %s", want, ok)
		}
	}
	down := renderSlots(Snapshot{Ginapse: &GinapseInfo{
		URL: "http://127.0.0.1:7437", OK: false, Error: "HTTP 500",
	}}, nil, 40, 30)
	if !strings.Contains(down, "HTTP 500") {
		t.Errorf("down frame missing error: %s", down)
	}
	off := renderSlots(Snapshot{}, nil, 40, 30)
	if !strings.Contains(off, "ginapse: desactivado") {
		t.Errorf("off frame missing disabled marker: %s", off)
	}
}

func TestScrollbarIsRendered(t *testing.T) {
	content := "linea1\nlinea2\nlinea3"
	frame := withScrollbar(content, 20, 3, 1, 10)
	lines := strings.Split(frame, "\n")
	if len(lines) != 3 {
		t.Fatalf("want 3 lines, got %d", len(lines))
	}
	blocks := 0
	for _, line := range lines {
		blocks += strings.Count(line, "█")
		if !strings.Contains(line, "│") && !strings.Contains(line, "█") && !strings.Contains(line, "·") {
			t.Fatalf("line has no scrollbar column: %q", line)
		}
	}
	if blocks == 0 || blocks >= 3 {
		t.Fatalf("want a partial thumb, got %d blocks", blocks)
	}
}

func TestSlotsMatrixIsHorizontal(t *testing.T) {
	glyphs := func(line string) int {
		n := 0
		for _, r := range line {
			if r == '■' || r == '◆' || r == '★' || r == '·' {
				n++
			}
		}
		return n
	}

	// 12 slots -> 2 matrix rows of 10 + 2 (plus the 4 legend lines).
	s := Snapshot{Provider: "nvidia", Limit: 12, WindowMs: 60_000, Used: 12, MaxConcurrent: 6}
	for i := 0; i < 12; i++ {
		s.Slots = append(s.Slots, SlotInfo{At: "2026-01-01T00:00:00.000Z", Kind: "request"})
	}
	frame := renderSlots(s, nil, 60, 40)
	var rows []string
	for _, line := range strings.Split(frame, "\n") {
		if n := glyphs(line); n > 0 {
			rows = append(rows, line)
		}
	}
	if len(rows) != 4+2 {
		t.Fatalf("want 4 legend + 2 matrix rows, got %d: %q", len(rows), rows)
	}
	if n := glyphs(rows[4]); n != 10 {
		t.Fatalf("first matrix row must hold 10 slots, got %d: %q", n, rows[4])
	}
	if n := glyphs(rows[5]); n != 2 {
		t.Fatalf("second matrix row must hold 2 slots, got %d: %q", n, rows[5])
	}

	// 32 slots -> 3 rows of 10 + 1 row of 2.
	big := Snapshot{Provider: "nvidia", Limit: 32, WindowMs: 60_000, Used: 32, MaxConcurrent: 6}
	for i := 0; i < 32; i++ {
		big.Slots = append(big.Slots, SlotInfo{At: "2026-01-01T00:00:00.000Z", Kind: "request"})
	}
	frame = renderSlots(big, nil, 60, 40)
	rows = rows[:0]
	for _, line := range strings.Split(frame, "\n") {
		if n := glyphs(line); n > 0 {
			rows = append(rows, line)
		}
	}
	want := []int{10, 10, 10, 2}
	if len(rows) != 4+len(want) {
		t.Fatalf("want 4 legend + %d matrix rows, got %d", len(want), len(rows))
	}
	for i, w := range want {
		if n := glyphs(rows[4+i]); n != w {
			t.Fatalf("matrix row %d has %d glyphs, want %d: %q", i, n, w, rows[4+i])
		}
	}

	// Row cap: with few rows available, the grid is truncated with a marker.
	small := renderSlots(big, nil, 60, 8)
	if !strings.Contains(small, "…") {
		t.Fatalf("expected truncation marker in capped frame: %q", small)
	}
}

func TestSelectionAndButtons(t *testing.T) {
	logger.SetSink(io.Discard)
	defer logger.SetSink(io.Discard)
	logger.Configure(true, false, false)
	for _, line := range []string{"alpha", "beta", "gamma"} {
		logger.Info("%s", line)
	}

	m := &model{
		opts:   Options{Interval: 1000000000},
		vp:     viewport.New(viewport.WithWidth(60), viewport.WithHeight(10)),
		ready:  true,
		width:  100,
		height: 24,
		anchor: -1,
		follow: true,
	}
	m.loadLogs()
	if got := len(m.logs); got < 3 {
		t.Fatalf("want at least 3 log lines, got %d", got)
	}

	// Free cursor: move up from the bottom (follow mode puts cursor on last).
	m.moveCursor(-1, false)
	if m.anchor != -1 {
		t.Fatal("plain cursor move must clear the selection anchor")
	}
	// shift+down extends a selection from the anchor.
	m.moveCursor(1, true)
	m.moveCursor(1, true)
	text := m.selectionText()
	if !strings.Contains(text, "beta") || !strings.Contains(text, "gamma") {
		t.Fatalf("selection should span lines beta..gamma, got %q", text)
	}

	// Mouse click positions the cursor and sets the anchor.
	if line, ok := m.logLineAt(5, 2+m.vp.YOffset()); !ok || line != m.vp.YOffset() {
		t.Fatalf("logLineAt: line=%d ok=%v yoffset=%d", line, ok, m.vp.YOffset())
	}

	// View renders the button bar (no up/down/select buttons) and selection status.
	m.width, m.height = 100, 24
	view := m.View()
	for _, want := range []string{"Copiar todo", "Copiar sel.", "Salir", "SELECCIÓN"} {
		if !strings.Contains(view.Content, want) {
			t.Errorf("view missing %q", want)
		}
	}
	for _, unwanted := range []string{"Seleccionar", "Arriba", "Abajo"} {
		if strings.Contains(view.Content, unwanted) {
			t.Errorf("view should not contain button %q", unwanted)
		}
	}

	// Esc clears the selection.
	m.anchor = 0
	m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	if m.anchor != -1 {
		t.Fatal("esc should clear the selection anchor")
	}
}

func TestMouseDragSelectsCharacters(t *testing.T) {
	logger.SetSink(io.Discard)
	defer logger.SetSink(io.Discard)
	logger.Configure(true, false, false)
	logger.Info("linea previa uno")
	logger.Info("linea previa dos")
	logger.Info("abcdefghij") // last log line, 10-char payload

	m := &model{
		opts:   Options{Interval: 1000000000},
		vp:     viewport.New(viewport.WithWidth(80), viewport.WithHeight(10)),
		ready:  true,
		width:  100,
		height: 24,
		anchor: -1,
		follow: true,
	}
	m.vp.SoftWrap = true
	m.loadLogs()
	if len(m.logs) == 0 {
		t.Fatal("no logs loaded")
	}
	last := len(m.logs) - 1
	// Log lines carry a "[timestamp] [LEVEL] " prefix; locate the payload.
	base := strings.Index(m.logs[last], "abcdefghij")
	if base < 0 {
		t.Fatalf("payload not found in last log line: %q", m.logs[last])
	}

	// Click at content col base+2 (the 'c') on the last log line.
	y := 2 + m.virtualLineAt(last) - m.vp.YOffset()
	x := 1 + base + 2
	if line, col, ok := m.logCellAt(x, y); !ok || line != last || col != base+2 {
		t.Fatalf("logCellAt(%d,%d) = line=%d col=%d ok=%v, want line=%d col=%d", x, y, line, col, ok, last, base+2)
	}
	m.cursor, m.cursorCol = last, base+2
	m.anchor, m.anchorCol = last, base+2
	m.dragging = true

	// Drag to content col base+5 (the 'f'): selection must be "cde".
	if line, col, ok := m.logCellAt(1+base+5, y); !ok || line != last || col != base+5 {
		t.Fatalf("logCellAt drag = line=%d col=%d ok=%v, want line=%d col=%d", line, col, ok, last, base+5)
	}
	m.cursor, m.cursorCol = last, base+5
	if got := m.selectionText(); got != "cde" {
		t.Fatalf("drag selection = %q, want %q", got, "cde")
	}

	// Drag backwards past the anchor: selection is the same span, reversed.
	m.cursor, m.cursorCol = last, base+1
	if got := m.selectionText(); got != "b" {
		t.Fatalf("backwards drag selection = %q, want %q", got, "b")
	}

	// Multi-line drag: anchor at the end of the last line, cursor on the
	// previous line col 3 -> text spans from col 3 of that line to the end.
	m.anchor, m.anchorCol = last, len([]rune(m.logs[last]))
	m.cursor, m.cursorCol = last-1, 3
	got := m.selectionText()
	if !strings.HasSuffix(got, "abcdefghij") || !strings.Contains(got, "\n") {
		t.Fatalf("multi-line selection = %q, want suffix %q with newline", got, "abcdefghij")
	}
}

func TestMouseDragViaUpdateSelectsCharacters(t *testing.T) {
	logger.SetSink(io.Discard)
	defer logger.SetSink(io.Discard)
	logger.Configure(true, false, false)
	for i := 0; i < 5; i++ {
		logger.Info("marcador-%d abcdefghij", i)
	}

	m := &model{
		opts:   Options{Interval: time.Hour},
		vp:     viewport.New(viewport.WithWidth(80), viewport.WithHeight(10)),
		anchor: -1,
		follow: true,
	}
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m.loadLogs()

	// Localiza la línea con el marcador 2 y la columna de "abcdefghij".
	target := -1
	for i, l := range m.logs {
		if strings.Contains(l, "marcador-2") {
			target = i
		}
	}
	if target < 0 {
		t.Fatal("marcador-2 no encontrado en los logs")
	}
	base := strings.Index(m.logs[target], "abcdefghij")
	y := 2 + m.virtualLineAt(target) - m.vp.YOffset()

	// Clic en la 'c' (col base+2) y arrastre hasta la 'f' (col base+5).
	m.Update(tea.MouseClickMsg{X: 1 + base + 2, Y: y, Button: tea.MouseLeft})
	m.Update(tea.MouseMotionMsg{X: 1 + base + 5, Y: y, Button: tea.MouseLeft})
	m.Update(tea.MouseReleaseMsg{X: 1 + base + 5, Y: y, Button: tea.MouseLeft})

	if got := m.selectionText(); got != "cde" {
		t.Fatalf("selectionText tras arrastre = %q, want %q (anchor=%d col=%d cursor=%d col=%d)",
			got, "cde", m.anchor, m.anchorCol, m.cursor, m.cursorCol)
	}

	// El render debe resaltar sólo ese rango: la línea destino contiene el
	// tramo seleccionado con estilo de selección y el resto sin él.
	lo, hi, _ := m.selectionRange()
	if lo != target || hi != target {
		t.Fatalf("selectionRange = %d-%d, want %d-%d", lo, hi, target, target)
	}
	c0, c1 := m.selectionCols(target, lo, hi)
	if c0 != base+2 || c1 != base+5 {
		t.Fatalf("selectionCols = %d-%d, want %d-%d", c0, c1, base+2, base+5)
	}
}

func TestSoftWrapExpandsLongLines(t *testing.T) {
	logger.SetSink(io.Discard)
	defer logger.SetSink(io.Discard)
	logger.Configure(true, false, false)
	long := "linea-larga-" + strings.Repeat("x", 200)
	logger.Info("%s", long)

	m := &model{
		opts:   Options{Interval: 1000000000},
		vp:     viewport.New(viewport.WithWidth(40), viewport.WithHeight(10)),
		ready:  true,
		width:  100,
		height: 24,
	}
	m.vp.SoftWrap = true
	m.loadLogs()

	// The 200+ char line must occupy several virtual lines at width 40.
	if got := m.vp.TotalLineCount(); got <= len(m.logs) {
		t.Fatalf("soft wrap did not expand lines: total=%d logs=%d", got, len(m.logs))
	}
	// Selection mapping must still resolve the wrapped offset to the raw line.
	if got := m.rawLineAt(m.vp.TotalLineCount() - 1); got != len(m.logs)-1 {
		t.Fatalf("rawLineAt(last)=%d want %d", got, len(m.logs)-1)
	}
	if got := m.virtualLineAt(len(m.logs) - 1); got >= m.vp.TotalLineCount() {
		t.Fatalf("virtualLineAt(last)=%d total=%d", got, m.vp.TotalLineCount())
	}
}

func TestButtonAtFindsButtons(t *testing.T) {
	// First button starts right after the left border (x=1).
	idx, ok := buttonAt(1, 4+10, 10, 70)
	if !ok || idx != 0 {
		t.Fatalf("want first button at (1,14), got idx=%d ok=%v", idx, ok)
	}
	idx, ok = buttonAt(4, 4+10, 10, 70)
	if !ok || idx != 0 {
		t.Fatalf("want first button at (4,14), got idx=%d ok=%v", idx, ok)
	}
	// Each button is hit at its own position.
	cursor := 1
	for i, btn := range buttons {
		w := lipgloss.Width(btn.label) + 2
		got, ok := buttonAt(cursor, 4+10, 10, 70)
		if !ok || got != i {
			t.Fatalf("button %d (%q) at x=%d: got idx=%d ok=%v", i, btn.label, cursor, got, ok)
		}
		cursor += w + 1
	}
	if _, ok := buttonAt(4, 0, 10, 70); ok {
		t.Fatal("click outside the button row must not hit a button")
	}
}

func TestSplitViewContainsBothPanes(t *testing.T) {
	logger.SetSink(io.Discard)
	defer logger.SetSink(io.Discard)
	logger.Configure(true, false, false)
	logger.Info("linea-de-prueba")

	m := &model{
		opts:   Options{Interval: 1000000000},
		client: nil,
		vp:     viewport.New(viewport.WithWidth(60), viewport.WithHeight(10)),
		ready:  true,
		width:  100,
		height: 24,
		anchor: -1,
		follow: true,
	}
	m.loadLogs()
	view := m.View()
	for _, want := range []string{"LOGS", "SLOTS", "linea-de-prueba", "inflight="} {
		if !strings.Contains(view.Content, want) {
			t.Errorf("split view missing %q", want)
		}
	}
	if !view.AltScreen {
		t.Error("alt screen must be enabled")
	}
}

func TestRateLimitLineColors(t *testing.T) {
	local := levelStyle("[WARN] [ratelimit] LOCAL DENIAL provider=nvidia reason=quota_full — no request sent to NVIDIA API")
	upstream := levelStyle("[WARN] [ratelimit] NVIDIA API 429 — circuit OPEN provider=nvidia ttlMs=2400000")
	for _, tc := range []struct {
		name string
		got  color.Color
		want color.Color
	}{
		{"local denial", local.GetForeground(), lipgloss.Color("216")},
		{"NVIDIA API denial", upstream.GetForeground(), lipgloss.Color("210")},
		{"ordinary WARN", levelStyle("[WARN] ordinary warning").GetForeground(), lipgloss.Color("214")},
	} {
		r1, g1, b1, _ := tc.got.RGBA()
		r2, g2, b2, _ := tc.want.RGBA()
		if r1 != r2 || g1 != g2 || b1 != b2 {
			t.Errorf("%s color mismatch: got %d,%d,%d want %d,%d,%d", tc.name, r1, g1, b1, r2, g2, b2)
		}
	}
}

func TestPlainClickDoesNotSelectWholeLine(t *testing.T) {
	logger.SetSink(io.Discard)
	defer logger.SetSink(io.Discard)
	logger.Configure(true, false, false)
	for i := 0; i < 4; i++ {
		logger.Info("linea-%d abcdefghij", i)
	}

	m := &model{
		opts:   Options{Interval: time.Hour},
		vp:     viewport.New(viewport.WithWidth(80), viewport.WithHeight(10)),
		anchor: -1,
		follow: true,
	}
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m.loadLogs()
	target := len(m.logs) - 1
	base := strings.Index(m.logs[target], "abcdefghij")
	if base < 0 {
		t.Fatalf("payload not found: %q", m.logs[target])
	}
	y := 2 + m.virtualLineAt(target) - m.vp.YOffset()

	// Plain click on the 'c': cursor moves, but nothing is selected.
	m.Update(tea.MouseClickMsg{X: 1 + base + 2, Y: y, Button: tea.MouseLeft})
	m.Update(tea.MouseReleaseMsg{X: 1 + base + 2, Y: y, Button: tea.MouseLeft})
	if !m.clicked {
		t.Fatal("click should mark the cursor as mouse-placed")
	}
	if m.anchor != -1 {
		t.Fatalf("plain click must not anchor a selection, anchor=%d", m.anchor)
	}
	if got := m.selectionText(); got != "" {
		t.Fatalf("plain click must not select the whole line, got %q", got)
	}

	// Keyboard move restores the full-line cursor behaviour.
	m.moveCursor(-1, false)
	if m.clicked {
		t.Fatal("keyboard move should clear the mouse-click flag")
	}
	if got := m.selectionText(); got != m.logs[m.cursor] {
		t.Fatalf("keyboard cursor copies its line, got %q want %q", got, m.logs[m.cursor])
	}
}
