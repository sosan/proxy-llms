package processor

import (
	"context"
	"strings"
	"testing"
	"time"

	"proxy-llms-go/internal/types"
)

func TestPreparePayload(t *testing.T) {
	cases := []struct {
		name     string
		in       types.Payload
		provider string
		model    string
	}{
		{
			name:     "explicit provider is preserved",
			in:       types.Payload{"provider": "ollama", "model": "x"},
			provider: "ollama", model: "x",
		},
		{
			name:     "missing model uses nvidia default",
			in:       types.Payload{"messages": []any{}},
			provider: "nvidia", model: "gpt-oss-120b",
		},
		{
			name:     "alias resolves to first matching provider",
			in:       types.Payload{"model": "claude-opus-4-7"},
			provider: "claude", model: "claude-opus-4-7",
		},
		{
			name:     "full id resolves to provider",
			in:       types.Payload{"model": "z-ai/glm4.7"},
			provider: "nvidia", model: "z-ai/glm4.7",
		},
		{
			name:     "unknown model falls back to nvidia",
			in:       types.Payload{"model": "unknown/model"},
			provider: "nvidia", model: "unknown/model",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := preparePayload(tc.in)
			if out["provider"] != tc.provider || out["model"] != tc.model {
				t.Fatalf("got %+v, want provider=%s model=%s", out, tc.provider, tc.model)
			}
		})
	}
}

func TestStatusAndSnapshotEvent(t *testing.T) {
	m := New(types.Config{}, nil)
	const id = "p1"
	m.processes[id] = &process{
		state: types.ProcessState{Status: StatusCompleted, Result: map[string]any{"ok": true}, Progress: 100},
	}
	resp, ok := m.Status(id)
	if !ok || !resp.Success {
		t.Fatalf("status lookup failed: %+v %v", resp, ok)
	}
	state, ok := resp.Data.(types.ProcessState)
	if !ok || state.Status != StatusCompleted || state.Progress != 100 {
		t.Fatalf("unexpected state: %+v", resp.Data)
	}

	event, ok := m.SnapshotEvent(id)
	if !ok {
		t.Fatal("snapshot should always produce an event")
	}
	want := "data: {\"status\":\"completed\",\"progress\":100,\"result\":{\"ok\":true},\"message\":\"Streaming endpoint initialized.\"}\n\n"
	if event != want {
		t.Fatalf("event = %q, want %q", event, want)
	}

	missing, ok := m.SnapshotEvent("unknown")
	if !ok || !strings.Contains(missing, `"status":"connected"`) || !strings.Contains(missing, `"progress":0`) {
		t.Fatalf("unexpected missing-process event: %q %v", missing, ok)
	}
	if resp, found := m.Status("unknown"); found || !resp.Success {
		t.Fatalf("unknown status should be pending with ok=false: %+v %v", resp, found)
	}
}

func TestSubscribeSnapshotAndBroadcast(t *testing.T) {
	m := New(types.Config{}, nil)
	const id = "p2"
	m.processes[id] = &process{
		state:       types.ProcessState{Status: StatusPending, Progress: 0},
		subscribers: make(map[*subscriber]struct{}),
	}
	ch, unsubscribe := m.Subscribe(id)
	defer unsubscribe()

	select {
	case first := <-ch:
		state := first.Data.(types.ProcessState)
		if state.Status != StatusPending || state.Progress != 0 {
			t.Fatalf("bad snapshot: %+v", state)
		}
	case <-time.After(time.Second):
		t.Fatal("no snapshot received")
	}

	m.updateState(id, func(s *types.ProcessState) {
		s.Status = StatusProcessing
		s.Progress = 10
	})
	select {
	case event := <-ch:
		state := event.Data.(types.ProcessState)
		if state.Status != StatusProcessing || state.Progress != 10 {
			t.Fatalf("bad broadcast: %+v", state)
		}
	case <-time.After(time.Second):
		t.Fatal("no broadcast received")
	}

	unsubscribe()
	if _, open := <-ch; open {
		t.Fatal("channel should be closed after unsubscribe")
	}
	m.updateState(id, func(s *types.ProcessState) { s.Status = StatusCompleted })
}

func TestStartFailsFastForUnknownProvider(t *testing.T) {
	m := New(types.Config{}, nil)
	id, err := m.Start(context.Background(), types.Payload{"provider": "bogus", "model": "x"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	ch, unsubscribe := m.Subscribe(id)
	defer unsubscribe()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case event := <-ch:
			state, ok := event.Data.(types.ProcessState)
			if !ok {
				t.Fatalf("unexpected event data: %+v", event.Data)
			}
			if state.Status == StatusFailed {
				if !strings.Contains(state.Error, "bogus") {
					t.Fatalf("unexpected error: %q", state.Error)
				}
				return
			}
		case <-deadline:
			t.Fatal("process never reached failed state")
		}
	}
}
