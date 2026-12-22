package acpx

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"sync"
)

// replayedMethod is a notification acpx puts into the agent's output itself, right before the
// response to session/load.
const replayedMethod = "_acpx/replayed"

// maxLine is the longest line the SDK reads; a longer one ends its connection.
const maxLine = 10 << 20

// replayMarker marks where the replay of a session/load ends. The protocol says it is the
// response: what an update says of a subagent before it is history, after it current. The SDK
// hands responses and notifications to different goroutines, so by the time LoadSession returns,
// updates sent after the response may have been handled already. The marker is a notification of
// its own in front of the response: the SDK handles it in its place among the updates.
//
// It sits on both of the agent's pipes and changes nothing else: requests pass as they are, and
// the agent's output is looked at only while a session/load waits for its response.
type replayMarker struct {
	w io.Writer
	r *bufio.Reader

	mu    sync.Mutex
	loads map[string]string // request id → session id

	out     []byte // read, not yet returned
	midLine bool   // the last chunk returned ended inside a line
}

func newReplayMarker(w io.Writer, r io.Reader) *replayMarker {
	return &replayMarker{w: w, r: bufio.NewReaderSize(r, 64<<10), loads: map[string]string{}}
}

// Write passes a message to the agent; the SDK writes one whole message per call.
func (m *replayMarker) Write(b []byte) (int, error) {
	if bytes.Contains(b, []byte(`"session/load"`)) {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				SessionID string `json:"sessionId"`
			} `json:"params"`
		}
		if json.Unmarshal(b, &msg) == nil && msg.Method == "session/load" && msg.ID != nil {
			m.mu.Lock()
			m.loads[string(msg.ID)] = msg.Params.SessionID
			m.mu.Unlock()
		}
	}
	return m.w.Write(b)
}

func (m *replayMarker) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(m.out) == 0 {
		if err := m.fill(); err != nil && len(m.out) == 0 {
			return 0, err
		}
	}
	n := copy(p, m.out)
	m.out = m.out[n:]
	return n, nil
}

// fill reads the next line, or a part of one when it is long and nothing is looked for. An error
// with data is returned again by the next read.
func (m *replayMarker) fill() error {
	chunk, err := m.r.ReadSlice('\n')
	start := !m.midLine
	m.midLine = err == bufio.ErrBufferFull
	m.mu.Lock()
	looking := len(m.loads) > 0
	m.mu.Unlock()
	if !start || !looking {
		m.out = append(m.out[:0:0], chunk...)
		if m.midLine {
			return nil
		}
		return err
	}
	line := bytes.Clone(chunk)
	for err == bufio.ErrBufferFull && len(line) <= maxLine {
		chunk, err = m.r.ReadSlice('\n')
		line = append(line, chunk...)
	}
	if m.midLine = err == bufio.ErrBufferFull; m.midLine {
		m.out = line
		return nil
	}
	m.out = append(m.marker(line), line...)
	return err
}

// marker is the notification to put before line: none unless it answers a session/load.
func (m *replayMarker) marker(line []byte) []byte {
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if json.Unmarshal(line, &msg) != nil || msg.ID == nil || msg.Method != "" {
		return nil
	}
	m.mu.Lock()
	session, ok := m.loads[string(msg.ID)]
	delete(m.loads, string(msg.ID))
	m.mu.Unlock()
	if !ok {
		return nil
	}
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": replayedMethod, "params": map[string]string{"sessionId": session}})
	return append(b, '\n')
}

func (o *observer) replayed(_ context.Context, params json.RawMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if json.Unmarshal(params, &p) == nil {
		o.conn.subagents.endReplay(p.SessionID)
	}
}
