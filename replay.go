package acpx

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strconv"
	"sync"

	acp "github.com/coder/acp-go-sdk"
)

// replayedMethod is a notification acpx puts into the agent's output itself, right before the
// response to session/load.
const replayedMethod = "_acpx/replayed"

// askedMethod is one more, right before a session/request_permission, with its parameters.
const askedMethod = "_acpx/asked"

// seenMethod is one more, after every windowLines messages: the client got this far (Dial).
const seenMethod = "_acpx/seen"

// The SDK keeps up to 1024 notifications the client has not handled yet and closes the connection
// at one more. The agent's output is read no further ahead than windows*windowLines messages: past
// that the agent waits for the client, as it would for any reader of its stdout.
const (
	windowLines = 128
	windows     = 4
)

// markKey is the _meta key under which a permission request carries its mark.
const markKey = "github.com/k1dory/acpx/mark"

// maxLine is the longest line the SDK reads; a longer one ends its connection.
const maxLine = 10 << 20

// replayMarker puts acpx's own notifications into the agent's output where its order matters. The
// SDK hands responses, requests and notifications to different goroutines; notifications alone
// are handled in order, so a notification of its own in front of a message marks its place:
//
//   - The response to session/load: the protocol says what an update says of a subagent before it
//     is history, after it current. By the time LoadSession returns, updates sent after the
//     response may have been handled already.
//   - A session/request_permission: it shows the tool call as it is at that point. Updates sent
//     after it may be handled before the request is.
//
// It also holds the agent back when the client falls behind (seenMethod).
//
// It sits on both of the agent's pipes. Requests to the agent pass as they are, and of its output
// only a permission request is changed: it gets a mark in _meta.
type replayMarker struct {
	w io.Writer
	r *bufio.Reader
	c []io.Closer // the two pipes, those that are

	mu    sync.Mutex
	loads map[string]string // request id → session id
	asked uint64
	open  map[string]string // permission requests not answered yet: request id → mark
	// answered is called when the client's answer to the request with this mark goes out.
	answered func(mark string)

	lines  int           // since the last seenMethod
	unseen chan struct{} // the seenMethods the client did not come to yet

	closeOnce sync.Once
	closed    chan struct{}

	out     []byte // read, not yet returned
	midLine bool   // the last chunk returned ended inside a line
}

// idKey is a request id to compare by: "<" and "\u003c" are one string, and the answer may spell it
// another way than the request did. A number stays as it is written.
func idKey(id json.RawMessage) string {
	var s string
	if json.Unmarshal(id, &s) != nil {
		return string(id)
	}
	b, _ := json.Marshal(s)
	return string(b)
}

func newReplayMarker(w io.Writer, r io.Reader) *replayMarker {
	m := &replayMarker{w: w, r: bufio.NewReaderSize(r, 64<<10), loads: map[string]string{}, open: map[string]string{}, answered: func(string) {}, unseen: make(chan struct{}, windows), closed: make(chan struct{})}
	for _, p := range []any{r, w} {
		if c, ok := p.(io.Closer); ok {
			m.c = append(m.c, c)
		}
	}
	return m
}

// close ends the agent's output for the SDK, wherever its reader is.
func (m *replayMarker) close() {
	m.closeOnce.Do(func() {
		close(m.closed)
		for _, c := range m.c {
			_ = c.Close()
		}
	})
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
			m.loads[idKey(msg.ID)] = msg.Params.SessionID
			m.mu.Unlock()
		}
	}
	m.answer(b)
	return m.w.Write(b)
}

// answer looks for the answer to a permission request. Each gets one, also a request withdrawn
// before the client was asked.
func (m *replayMarker) answer(b []byte) {
	m.mu.Lock()
	waiting := len(m.open) > 0
	m.mu.Unlock()
	if !waiting {
		return
	}
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if json.Unmarshal(b, &msg) != nil || msg.ID == nil || msg.Method != "" {
		return
	}
	m.mu.Lock()
	mark, ok := m.open[idKey(msg.ID)]
	delete(m.open, idKey(msg.ID))
	m.mu.Unlock()
	if ok {
		m.answered(mark)
	}
}

// waiting: the request with this mark is not answered yet.
func (m *replayMarker) waiting(mark string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, open := range m.open {
		if open == mark {
			return true
		}
	}
	return false
}

func (m *replayMarker) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	select {
	case <-m.closed:
		return 0, io.EOF
	default:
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

// fill reads the next line; one longer than the SDK takes passes in parts. An error with data is
// returned again by the next read.
func (m *replayMarker) fill() error {
	var line []byte
	for {
		chunk, err := m.r.ReadSlice('\n')
		line = append(line, chunk...)
		more := err == bufio.ErrBufferFull
		if more && !m.midLine && len(line) <= maxLine {
			continue
		}
		whole := !m.midLine && !more
		m.midLine = more
		if whole {
			line = append(m.window(), m.mark(line)...)
		}
		m.out = line
		if more {
			return nil
		}
		return err
	}
}

// window is the seenMethod notification when it is due before the next line. It waits while the
// client has as many of them before it as it may.
func (m *replayMarker) window() []byte {
	if m.lines++; m.lines <= windowLines {
		return nil
	}
	m.lines = 1
	select {
	case m.unseen <- struct{}{}:
	case <-m.closed: // the next read ends the output
	}
	return []byte(`{"jsonrpc":"2.0","method":"` + seenMethod + `"}` + "\n")
}

// seen: the client came to a seenMethod. One the agent made up itself counts for nothing.
func (m *replayMarker) seen() {
	select {
	case <-m.unseen:
	default:
	}
}

// mark is a line with what is to go before it.
func (m *replayMarker) mark(line []byte) []byte {
	if bytes.Contains(line, []byte("session/request_permission")) {
		return m.markAsked(line)
	}
	m.mu.Lock()
	looking := len(m.loads) > 0
	m.mu.Unlock()
	if looking {
		return append(m.marker(line), line...)
	}
	return line
}

func (m *replayMarker) markAsked(line []byte) []byte {
	var msg, params, meta map[string]json.RawMessage
	var method string
	if json.Unmarshal(line, &msg) != nil || json.Unmarshal(msg["method"], &method) != nil ||
		method != "session/request_permission" || msg["id"] == nil || json.Unmarshal(msg["params"], &params) != nil || params == nil {
		return line
	}
	if json.Unmarshal(params["_meta"], &meta) != nil || meta == nil {
		meta = map[string]json.RawMessage{}
	}
	m.asked++
	number := strconv.FormatUint(m.asked, 10)
	meta[markKey], _ = json.Marshal(number)
	params["_meta"], _ = json.Marshal(meta)
	msg["params"], _ = json.Marshal(params)
	request, err := json.Marshal(msg)
	if err != nil || len(request) >= maxLine {
		return line
	}
	mark, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": askedMethod, "params": msg["params"]})
	if err != nil {
		return line
	}
	m.mu.Lock()
	m.open[idKey(msg["id"])] = number
	m.mu.Unlock()
	return append(append(append(mark, '\n'), request...), '\n')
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
	session, ok := m.loads[idKey(msg.ID)]
	delete(m.loads, idKey(msg.ID))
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

func permissionMark(p acp.RequestPermissionRequest) string {
	var mark string
	_ = p.Meta.Get(markKey, &mark)
	return mark
}

// asked takes a permission request in its place among the updates.
func (o *observer) asked(params json.RawMessage) error {
	var p acp.RequestPermissionRequest
	if err := json.Unmarshal(params, &p); err != nil {
		return err // the SDK refuses the request itself too
	}
	r := permissionRequest(o.conn.calls, p)
	o.conn.mu.Lock()
	defer o.conn.mu.Unlock()
	if mark := permissionMark(p); o.conn.pipes.waiting(mark) {
		o.conn.asked[mark] = r
	}
	return nil
}
