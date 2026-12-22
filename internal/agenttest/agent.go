// Package agenttest is an agent for tests that says exactly what a test tells it to, in the order
// it is told.
package agenttest

import (
	"bufio"
	"encoding/json"
	"io"
	"testing"
	"time"
)

// Message is a JSON-RPC message from the client.
type Message struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

// Agent is the agent's side of a connection.
type Agent struct {
	t   testing.TB
	in  chan Message
	out *io.PipeWriter
}

// New is an agent and the client's ends of its stdin and stdout.
func New(t testing.TB) (a *Agent, stdin io.Writer, stdout io.Reader) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	a = &Agent{t: t, in: make(chan Message, 256), out: outW}
	go func() {
		defer close(a.in)
		r := bufio.NewReader(inR)
		for {
			line, err := r.ReadBytes('\n')
			if err != nil {
				return
			}
			var m Message
			if err := json.Unmarshal(line, &m); err != nil {
				t.Errorf("the client wrote %q: %v", line, err)
				return
			}
			a.in <- m
		}
	}()
	t.Cleanup(func() { _ = outW.Close(); _ = inR.Close() })
	return a, inW, outR
}

// Next is the client's next message, whatever it is; ok is false when none comes within d.
func (a *Agent) Next(d time.Duration) (m Message, ok bool) {
	select {
	case m, ok = <-a.in:
		return m, ok
	case <-time.After(d):
		return Message{}, false
	}
}

// Expect is the client's next message, which must be of the method ("" for a response).
func (a *Agent) Expect(method string) Message {
	a.t.Helper()
	m, ok := a.Next(5 * time.Second)
	if !ok || m.Method != method {
		a.t.Fatalf("got %+v (%v), want %q", m, ok, method)
	}
	return m
}

// Send writes raw lines; each is one message.
func (a *Agent) Send(lines ...string) {
	a.t.Helper()
	for _, l := range lines {
		if _, err := io.WriteString(a.out, l+"\n"); err != nil {
			a.t.Fatalf("write: %v", err)
		}
	}
}

// Reply answers a request; result is JSON.
func (a *Agent) Reply(m Message, result string) {
	a.t.Helper()
	a.Send(`{"jsonrpc":"2.0","id":` + string(m.ID) + `,"result":` + result + `}`)
}

// Fail answers a request with an error, as JSON.
func (a *Agent) Fail(m Message, err string) {
	a.t.Helper()
	a.Send(`{"jsonrpc":"2.0","id":` + string(m.ID) + `,"error":` + err + `}`)
}

// Update sends a session update, as JSON.
func (a *Agent) Update(session, update string) {
	a.t.Helper()
	a.Send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"` + session + `","update":` + update + `}}`)
}

// Ask sends a request; its answer comes with Expect("").
func (a *Agent) Ask(id, method, params string) {
	a.t.Helper()
	a.Send(`{"jsonrpc":"2.0","id":"` + id + `","method":"` + method + `","params":` + params + `}`)
}

// Close ends the agent's output, as its exit does.
func (a *Agent) Close() { _ = a.out.Close() }
