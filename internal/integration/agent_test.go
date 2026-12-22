// Package integration runs the whole library against agents that are real processes: a small one
// of its own, which keeps its sessions on disk as agents do, and, with the tag registry, those
// of the public registry.
package integration

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The test binary is the agent when ACPX_TEST_AGENT is set: its value is the protocol version.
func TestMain(m *testing.M) {
	if v := os.Getenv("ACPX_TEST_AGENT"); v != "" {
		(&agent{version: v, dir: os.Getenv("ACPX_TEST_STATE"), in: bufio.NewReader(os.Stdin)}).serve()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type message struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		ProtocolVersion int                     `json:"protocolVersion"`
		SessionID       string                  `json:"sessionId"`
		Key             string                  `json:"idempotencyKey"`
		Prompt          []struct{ Text string } `json:"prompt"`
		ReplayFrom      json.RawMessage         `json:"replayFrom"`
	} `json:"params"`
	Result struct {
		Outcome struct {
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	} `json:"result"`
}

// stored is a message the agent took; runs counts how often it did its work.
type stored struct {
	ID, Key, Text string
	Runs          int
}

type agent struct {
	version, dir string
	in           *bufio.Reader
	asked        int
}

func (a *agent) send(v string) { fmt.Println(v) }

func (a *agent) reply(id json.RawMessage, result string) {
	a.send(`{"jsonrpc":"2.0","id":` + string(id) + `,"result":` + result + `}`)
}

func (a *agent) update(session, u string) {
	a.send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"` + session + `","update":` + u + `}}`)
}

func (a *agent) next() (m message, ok bool) {
	line, err := a.in.ReadBytes('\n')
	if err != nil {
		return m, false
	}
	if err := json.Unmarshal(line, &m); err != nil {
		fmt.Fprintf(os.Stderr, "bad message %s: %v\n", line, err)
		os.Exit(2)
	}
	return m, true
}

func (a *agent) file() string { return filepath.Join(a.dir, "history.json") }

func readHistory(file string) (h []stored) {
	if b, err := os.ReadFile(file); err == nil {
		if err := json.Unmarshal(b, &h); err != nil {
			panic(err)
		}
	}
	return h
}

func (a *agent) save(h []stored) {
	b, _ := json.Marshal(h)
	if err := os.WriteFile(a.file(), b, 0o600); err != nil {
		panic(err)
	}
}

func (a *agent) serve() {
	fmt.Fprintln(os.Stderr, "agent started")
	for {
		m, ok := a.next()
		if !ok {
			return
		}
		s := m.Params.SessionID
		switch m.Method {
		case "initialize":
			if a.version == "1" {
				a.reply(m.ID, `{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}`)
			} else {
				a.reply(m.ID, `{"protocolVersion":2,"info":{"name":"small","version":"1"},"capabilities":{"session":{}}}`)
			}
		case "session/new":
			a.reply(m.ID, `{"sessionId":"s"}`)
		case "session/load", "session/resume":
			if a.version == "1" || m.Params.ReplayFrom != nil {
				for _, h := range readHistory(a.file()) {
					a.user(s, h)
				}
				a.child(s, "running") // history: it was when the client last saw it
			}
			if a.version != "1" {
				if m.Params.ReplayFrom != nil {
					a.update(s, `{"sessionUpdate":"replay_complete"}`)
				}
				a.state(s, `"state":"idle"`)
			}
			a.reply(m.ID, `{}`)
		case "session/prompt":
			a.prompt(m)
		case "session/close":
			a.reply(m.ID, `{}`)
		}
	}
}

func (a *agent) state(s, fields string) {
	if a.version != "1" {
		a.update(s, `{"sessionUpdate":"state_update",`+fields+`}`)
	}
}

func (a *agent) user(s string, h stored) {
	content := `{"type":"text","text":"` + h.Text + `"}`
	if a.version == "1" {
		a.update(s, `{"sessionUpdate":"user_message_chunk","content":`+content+`}`)
		return
	}
	a.update(s, `{"sessionUpdate":"user_message","messageId":"`+h.ID+`","content":[`+content+`]}`)
}

func (a *agent) child(s, state string) {
	a.update(s, `{"sessionUpdate":"subagent_update","sessionId":"kid","title":"Helper","capabilities":{"cancel":{}},"state":{"state":"`+state+`"}}`)
}

// prompt does what the text says: "die" exits once the message is kept and before it answers,
// "edit" has a subagent ask to change a file.
func (a *agent) prompt(m message) {
	s, text, history := m.Params.SessionID, m.Params.Prompt[0].Text, readHistory(a.file())
	for _, h := range history {
		if h.Key != "" && h.Key == m.Params.Key {
			a.reply(m.ID, `{"messageId":"`+h.ID+`"}`)
			return
		}
	}
	h := stored{ID: fmt.Sprintf("m%d", len(history)+1), Key: m.Params.Key, Text: text, Runs: 1}
	a.save(append(history, h))
	if text == "die" {
		fmt.Fprintln(os.Stderr, "out of memory")
		os.Exit(7)
	}
	if a.version != "1" {
		a.user(s, h)
		a.reply(m.ID, `{"messageId":"`+h.ID+`"}`)
	}
	a.state(s, `"state":"running"`)
	if text == "edit" {
		a.edit(s)
	}
	a.state(s, `"state":"idle","stopReason":"end_turn"`)
	if a.version == "1" {
		a.reply(m.ID, `{"stopReason":"end_turn"}`)
	}
}

func (a *agent) edit(s string) {
	a.child(s, "running")
	file := filepath.ToSlash(filepath.Join(a.dir, "note.txt"))
	diff := `{"type":"diff","path":"` + file + `","newText":"hello"}`
	request := `"toolCall":{"toolCallId":"c"}`
	kind := "tool_call"
	if a.version != "1" {
		diff = `{"type":"diff","changes":[{"operation":"add","path":"` + file + `"}],"patch":{"format":"git_patch","text":"+hello"}}`
		request = `"title":"Write?","subject":{"type":"tool_call",` + request + `}`
		kind = "tool_call_update"
	}
	a.update("kid", `{"sessionUpdate":"`+kind+`","toolCallId":"c","title":"Write","kind":"edit","content":[`+diff+`]}`)
	a.asked++
	id := fmt.Sprintf("ask%d", a.asked)
	a.send(`{"jsonrpc":"2.0","id":"` + id + `","method":"session/request_permission","params":{"sessionId":"kid",` + request +
		`,"options":[{"optionId":"y","name":"Yes","kind":"allow_once"},{"optionId":"n","name":"No","kind":"reject_once"}]}}`)
	for {
		m, ok := a.next()
		if !ok {
			os.Exit(0)
		}
		if strings.Trim(string(m.ID), `"`) != id {
			continue
		}
		if m.Result.Outcome.OptionID == "y" {
			if err := os.WriteFile(filepath.Join(a.dir, "note.txt"), []byte("hello"), 0o600); err != nil {
				panic(err)
			}
		}
		break
	}
	a.child(s, "idle")
}
