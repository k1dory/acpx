package acpv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	acp "github.com/caelis-labs/acp-go-sdk"
	v2 "github.com/caelis-labs/acp-go-sdk/experimental/v2"

	"github.com/k1dory/acpx"
	"github.com/k1dory/acpx/internal/agenttest"
)

const initialized = `{"protocolVersion":2,"info":{"name":"scripted","version":"1"},"capabilities":{"session":{}}}`

func async[T any](f func() (T, error)) func(t *testing.T) (T, error) {
	type result struct {
		v   T
		err error
	}
	ch := make(chan result, 1)
	go func() { v, err := f(); ch <- result{v, err} }()
	return func(t *testing.T) (T, error) {
		t.Helper()
		select {
		case r := <-ch:
			return r.v, r.err
		case <-time.After(5 * time.Second):
			t.Fatal("the call does not return")
			panic("unreachable")
		}
	}
}

func connect(t *testing.T, opts Options) (*Conn, *agenttest.Agent) {
	t.Helper()
	agent, stdin, stdout := agenttest.New(t)
	opts.Info = v2.Implementation{Name: "test", Version: "1"}
	if opts.RetrySettle == 0 {
		opts.RetrySettle = 50 * time.Millisecond
	}
	r := async(func() (*Conn, error) { return Connect(context.Background(), stdin, stdout, opts) })
	agent.Reply(agent.Expect("initialize"), initialized)
	c, err := r(t)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, agent
}

func newSession(t *testing.T, c *Conn, agent *agenttest.Agent) v2.SessionId {
	t.Helper()
	r := async(func() (v2.NewSessionResponse, error) {
		return c.NewSession(context.Background(), v2.NewSessionRequest{Cwd: "/w"})
	})
	agent.Reply(agent.Expect("session/new"), `{"sessionId":"s"}`)
	s, err := r(t)
	if err != nil {
		t.Fatal(err)
	}
	return s.SessionId
}

func submit(c *Conn, s Submission) func(*testing.T) (*Turn, error) {
	return async(func() (*Turn, error) { return c.Submit(context.Background(), s) })
}

func wait(turn *Turn) func(*testing.T) (Result, error) {
	return async(func() (Result, error) { return turn.Wait(context.Background()) })
}

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

const (
	running = `{"sessionUpdate":"state_update","state":"running"}`
	idle    = `{"sessionUpdate":"state_update","state":"idle","stopReason":"end_turn"}`
)

func userMessage(id string) string {
	return `{"sessionUpdate":"user_message","messageId":"` + id + `","content":[{"type":"text","text":"hi"}]}`
}

func pending(t *testing.T, turn *Turn) {
	t.Helper()
	ctx, stop := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer stop()
	if r, err := turn.Wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the turn ended: %+v %v", r, err)
	}
}

func submitError(t *testing.T, err error, want Delivery) *SubmitError {
	t.Helper()
	var se *SubmitError
	if !errors.As(err, &se) || se.Delivery != want {
		t.Fatalf("got %v, want delivery %s", err, want)
	}
	return se
}

// A prompt is taken with the response and ends when the work does; a repeated idle, and an idle
// from before it, end nothing.
func TestPromptLifecycle(t *testing.T) {
	c, agent := connect(t, Options{})
	sid := newSession(t, c, agent)
	s := NewSubmission(sid, v2.TextBlock("hi"))
	r := submit(c, s)
	m := agent.Expect("session/prompt")
	if !strings.Contains(string(m.Params), `"idempotencyKey":"`+string(s.Key)+`"`) {
		t.Fatalf("no key: %s", m.Params)
	}
	agent.Update("s", idle)
	agent.Reply(m, `{"messageId":"m1"}`)
	turn := must[*Turn](t)(r(t))
	if turn.MessageID() != "m1" {
		t.Fatalf("message %q", turn.MessageID())
	}
	agent.Update("s", userMessage("m1"))
	agent.Update("s", idle)
	pending(t, turn)
	agent.Update("s", running)
	agent.Update("s", `{"sessionUpdate":"state_update","state":"requires_action"}`)
	pending(t, turn)
	agent.Update("s", `{"sessionUpdate":"state_update","state":"idle","stopReason":"max_tokens","background":[{"type":"terminal","terminalId":"t1"}]}`)
	res := must[Result](t)(wait(turn)(t))
	if res.State.StopReason != "max_tokens" || res.Earlier || len(res.State.Background) != 1 {
		t.Fatalf("result: %+v", res)
	}
	// Background work goes on: the session is idle, not quiet.
	ctx, stop := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer stop()
	if err := c.WaitQuiet(ctx, sid); err == nil {
		t.Fatal("quiet with a terminal running")
	}
	agent.Update("s", `{"sessionUpdate":"state_update","state":"idle","background":[]}`)
	if err := c.WaitQuiet(context.Background(), sid); err != nil {
		t.Fatal(err)
	}
}

// The whole of a short turn may come before the response to its prompt.
func TestWorkEndsBeforeTheResponse(t *testing.T) {
	c, agent := connect(t, Options{})
	r := submit(c, NewSubmission(newSession(t, c, agent), v2.TextBlock("hi")))
	m := agent.Expect("session/prompt")
	agent.Update("s", userMessage("m1"))
	agent.Update("s", running)
	agent.Update("s", idle)
	agent.Reply(m, `{"messageId":"m1"}`)
	if res := must[Result](t)(wait(must[*Turn](t)(r(t)))(t)); res.State.StopReason != "end_turn" {
		t.Fatalf("%+v", res)
	}
}

// A prompt sent while the session works is not ended by the end of the work before it: only by
// the end after it was inserted.
func TestQueuedPrompt(t *testing.T) {
	c, agent := connect(t, Options{})
	sid := newSession(t, c, agent)
	first := submit(c, NewSubmission(sid, v2.TextBlock("one")))
	agent.Reply(agent.Expect("session/prompt"), `{"messageId":"m1"}`)
	t1 := must[*Turn](t)(first(t))
	agent.Update("s", running)
	second := submit(c, NewSubmission(sid, v2.TextBlock("two")))
	m := agent.Expect("session/prompt")
	agent.Update("s", idle) // the end of the first; the second is held
	must[Result](t)(wait(t1)(t))
	agent.Update("s", userMessage("m2"))
	agent.Reply(m, `{"messageId":"m2"}`)
	t2 := must[*Turn](t)(second(t))
	pending(t, t2)
	agent.Update("s", running)
	agent.Update("s", idle)
	must[Result](t)(wait(t2)(t))
}

// The connection breaks after a prompt was sent: what is known is "unknown", the outbox keeps it
// over the client's restart, and sent again after a resume it has the same key.
func TestRetryAcrossConnections(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "outbox")
	box := must[*DirOutbox](t)(NewDirOutbox(dir))
	c, agent := connect(t, Options{Outbox: box})
	sid := newSession(t, c, agent)
	s := NewSubmission(sid, v2.TextBlock("deploy"))
	r := submit(c, s)
	agent.Expect("session/prompt")
	agent.Close()
	_, err := r(t)
	submitError(t, err, Unknown)

	box = must[*DirOutbox](t)(NewDirOutbox(dir))
	left := must[[]Submission](t)(box.List(sid))
	if len(left) != 1 || left[0].Key != s.Key || left[0].Attempts != 1 || left[0].Prompt[0].Text.Text != "deploy" {
		t.Fatalf("outbox: %+v", left)
	}

	resume := func() (*Conn, *agenttest.Agent) {
		c, agent := connect(t, Options{Outbox: box})
		rr := async(func() (Resumed, error) {
			return c.Resume(context.Background(), v2.ResumeSessionRequest{SessionId: sid, Cwd: "/w", ReplayFrom: ReplayAll()})
		})
		m := agent.Expect("session/resume")
		agent.Update("s", userMessage("m1"))
		agent.Update("s", `{"sessionUpdate":"replay_complete"}`)
		agent.Update("s", idle)
		agent.Reply(m, `{}`)
		if res := must[Resumed](t)(rr(t)); !res.Replayed {
			t.Fatal("not replayed")
		}
		return c, agent
	}
	// The agent had it, and its work was over.
	c, agent = resume()
	r = submit(c, left[0])
	m := agent.Expect("session/prompt")
	if !strings.Contains(string(m.Params), string(s.Key)) {
		t.Fatalf("another key: %s", m.Params)
	}
	agent.Reply(m, `{"messageId":"m1"}`)
	res := must[Result](t)(wait(must[*Turn](t)(r(t)))(t))
	if !res.Earlier {
		t.Fatalf("result: %+v", res)
	}
	if left := must[[]Submission](t)(box.List(sid)); len(left) != 0 {
		t.Fatalf("left in the outbox: %+v", left)
	}

	// The agent takes it only now: slow to start, its end is still the work's.
	c, agent = resume()
	r = submit(c, left[0])
	agent.Reply(agent.Expect("session/prompt"), `{"messageId":"m2"}`)
	turn := must[*Turn](t)(r(t))
	agent.Update("s", userMessage("m2"))
	pending(t, turn) // longer than RetrySettle
	agent.Update("s", running)
	agent.Update("s", idle)
	if res := must[Result](t)(wait(turn)(t)); res.Earlier {
		t.Fatalf("result: %+v", res)
	}

	// The earlier attempt's work still runs.
	c, agent = resume()
	agent.Update("s", running)
	r = submit(c, left[0])
	agent.Reply(agent.Expect("session/prompt"), `{"messageId":"m1"}`)
	turn = must[*Turn](t)(r(t))
	pending(t, turn)
	agent.Update("s", idle)
	if res := must[Result](t)(wait(turn)(t)); res.Earlier {
		t.Fatalf("result: %+v", res)
	}
}

// What became of a prompt that failed is told apart.
func TestDelivery(t *testing.T) {
	box := must[*DirOutbox](t)(NewDirOutbox(t.TempDir()))
	c, agent := connect(t, Options{Outbox: box})
	sid := newSession(t, c, agent)
	list := func() int { return len(must[[]Submission](t)(box.List(sid))) }

	r := submit(c, NewSubmission(sid, v2.TextBlock("x")))
	agent.Fail(agent.Expect("session/prompt"), `{"code":-32602,"message":"no"}`)
	_, err := r(t)
	submitError(t, err, Rejected)
	if list() != 0 {
		t.Fatal("a rejected prompt is kept")
	}

	_, err = c.Submit(context.Background(), Submission{SessionID: sid})
	submitError(t, err, NotSent)

	ctx, cancel := context.WithCancel(context.Background())
	r = async(func() (*Turn, error) { return c.Submit(ctx, NewSubmission(sid, v2.TextBlock("x"))) })
	agent.Expect("session/prompt")
	cancel()
	_, err = r(t)
	submitError(t, err, Unknown)
	agent.Expect("$/cancel_request")
	if list() != 1 {
		t.Fatal("a prompt the agent may have is not kept")
	}

	agent.Update("s", `{"sessionUpdate":"subagent_update","sessionId":"kid"}`)
	agent.Update("s", running)
	for c.State(sid).Activity != acpx.StateRunning {
		time.Sleep(time.Millisecond)
	}
	_, err = c.Submit(context.Background(), NewSubmission("kid", v2.TextBlock("x")))
	if se := submitError(t, err, NotSent); !errors.Is(se, acpx.ErrChildSession) {
		t.Fatal(err)
	}

	_ = c.Close()
	_, err = c.Submit(context.Background(), NewSubmission(sid, v2.TextBlock("x")))
	submitError(t, err, NotSent)
}

type slowWriter struct {
	io.Writer
	slow chan time.Duration // for the writes to come, after the agent has the message
}

func (w slowWriter) Write(b []byte) (int, error) {
	n, err := w.Writer.Write(b)
	select {
	case d := <-w.slow:
		time.Sleep(d)
	default:
	}
	return n, err
}

// A prompt cancelled while it is being written is withdrawn all the same; a write that does not
// end does not hold Submit.
func TestCancelDuringWrite(t *testing.T) {
	agent, stdin, stdout := agenttest.New(t)
	w := slowWriter{stdin, make(chan time.Duration, 1)}
	r := async(func() (*Conn, error) {
		return Connect(context.Background(), w, stdout, Options{Info: v2.Implementation{Name: "t", Version: "1"}})
	})
	agent.Reply(agent.Expect("initialize"), initialized)
	c := must[*Conn](t)(r(t))
	defer c.Close()
	for _, slow := range []time.Duration{100 * time.Millisecond, 3 * time.Second} {
		ctx, cancel := context.WithCancel(context.Background())
		w.slow <- slow
		sent := async(func() (*Turn, error) { return c.Submit(ctx, NewSubmission("s", v2.TextBlock("x"))) })
		agent.Expect("session/prompt")
		cancel()
		_, err := sent(t)
		if se := submitError(t, err, Unknown); !errors.Is(se, context.Canceled) {
			t.Fatal(err)
		}
		if slow < writeGrace {
			agent.Expect("$/cancel_request")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := c.Submit(ctx, NewSubmission("s", v2.TextBlock("x")))
	submitError(t, err, NotSent)
}

// The end of a connection and of a session ends the waits on them.
func TestWaitsEnd(t *testing.T) {
	c, agent := connect(t, Options{})
	sid := newSession(t, c, agent)
	take := func() *Turn {
		r := submit(c, NewSubmission(sid, v2.TextBlock("x")))
		agent.Reply(agent.Expect("session/prompt"), `{"messageId":"m"}`)
		return must[*Turn](t)(r(t))
	}
	turn := wait(take())
	closed := async(func() (struct{}, error) { return struct{}{}, c.CloseSession(context.Background(), sid) })
	agent.Fail(agent.Expect("session/close"), `{"code":-32002,"message":"gone"}`)
	must[struct{}](t)(closed(t))
	if _, err := turn(t); !errors.Is(err, ErrSessionClosed) {
		t.Fatal(err)
	}
	sid = newSession(t, c, agent)
	turn = wait(take())
	agent.Close()
	if _, err := turn(t); err == nil {
		t.Fatal("no error at the connection's end")
	}
}

// A request that names a tool call finds the diff of the update sent just before it, even when
// the client is slow with updates. A person's reply is the agent's answer.
func TestRequestsWaitForUpdates(t *testing.T) {
	asked := make(chan acpx.Request, 4)
	c, agent := connect(t, Options{Handler: Handler{
		Update: func(context.Context, v2.UpdateSessionNotification) { time.Sleep(20 * time.Millisecond) },
		Ask: func(_ context.Context, r acpx.Request) (acpx.Reply, error) {
			asked <- r
			switch r.Kind {
			case acpx.RequestPermission:
				return acpx.Reply{Action: acpx.ActionDecline}, nil
			case acpx.RequestForm:
				return acpx.Reply{Action: acpx.ActionAccept, Content: map[string]any{"db": "pg"}}, nil
			}
			return acpx.Reply{}, errors.New("nobody there")
		}}})
	newSession(t, c, agent)
	for range 3 {
		agent.Update("s", running)
	}
	agent.Update("s", `{"sessionUpdate":"tool_call_update","toolCallId":"c","title":"Edit","kind":"edit","content":[{"type":"diff","changes":[{"operation":"delete","path":"/w/a"}],"patch":{"format":"git_patch","text":"diff --git"}}]}`)
	agent.Ask("1", "session/request_permission", `{"sessionId":"s","title":"Delete a?","subject":{"type":"tool_call","toolCall":{"toolCallId":"c"}},"options":[{"optionId":"y","name":"Yes","kind":"allow_once"},{"optionId":"n","name":"No","kind":"reject_once"}]}`)
	if m := agent.Expect(""); !strings.Contains(string(m.Result), `"optionId":"n"`) {
		t.Fatalf("answer: %+v", m)
	}
	if r := <-asked; r.Title != "Delete a?" || len(r.Changes) != 1 || r.Changes[0].Operation != acpx.OpDelete || r.Patch != "diff --git" {
		t.Fatalf("asked: %+v", r)
	}
	agent.Ask("2", "elicitation/create", `{"mode":"form","sessionId":"s","message":"Which?","requestedSchema":{"type":"object","properties":{"db":{"type":"string"}},"required":["db"]}}`)
	if m := agent.Expect(""); !strings.Contains(string(m.Result), `"action":"accept"`) || !strings.Contains(string(m.Result), `"db":"pg"`) {
		t.Fatalf("form: %s %s", m.Result, m.Error)
	}
	agent.Ask("3", "elicitation/create", `{"mode":"url","sessionId":"s","message":"Sign in","url":"https://x.example","elicitationId":"e"}`)
	if m := agent.Expect(""); !strings.Contains(string(m.Result), `"action":"cancel"`) {
		t.Fatalf("url: %s %s", m.Result, m.Error)
	}
}

// An update the SDK cannot read does not hold up the requests after it.
func TestBrokenUpdateDoesNotBlock(t *testing.T) {
	c, agent := connect(t, Options{})
	newSession(t, c, agent)
	agent.Update("s", `{"sessionUpdate":"state_update","state":7}`)
	agent.Update("s", `{"sessionUpdate":"_vendor","x":1}`)
	agent.Send(`{"jsonrpc":"2.0","method":"_vendor/event","params":{}}`, `{"jsonrpc":"2.0","method":"$/cancel_request","params":{"requestId":99}}`)
	agent.Ask("1", "session/request_permission", `{"sessionId":"s","title":"?","subject":{"type":"command","command":"ls","cwd":"/"},"options":[{"optionId":"y","name":"Yes","kind":"allow_once"}]}`)
	if m := agent.Expect(""); !strings.Contains(string(m.Result), `"cancelled"`) {
		t.Fatalf("answer: %s %s", m.Result, m.Error)
	}
}

// Subagents: current only after the replay; cancelled only while they take it.
func TestResumeSubagents(t *testing.T) {
	c, agent := connect(t, Options{})
	child := func(id string) string {
		return `{"sessionUpdate":"subagent_update","sessionId":"` + id + `","capabilities":{"cancel":{}},"state":{"state":"running"}}`
	}
	r := async(func() (Resumed, error) {
		return c.Resume(context.Background(), v2.ResumeSessionRequest{SessionId: "s", Cwd: "/w", ReplayFrom: ReplayAll()})
	})
	m := agent.Expect("session/resume")
	agent.Update("s", child("old"))
	agent.Update("s", `{"sessionUpdate":"tool_call_update","toolCallId":"c","capabilities":{"cancel":{}}}`)
	agent.Update("s", `{"sessionUpdate":"replay_complete"}`)
	agent.Update("s", child("new"))
	agent.Reply(m, `{}`)
	must[Resumed](t)(r(t))
	if n, ok := c.Subagents().Get("old"); !ok || n.CanCancel {
		t.Fatalf("old: %+v", n)
	}
	if err := c.Cancel(context.Background(), "old"); !errors.Is(err, acpx.ErrChildSession) {
		t.Fatal(err)
	}
	if err := c.Cancel(context.Background(), "new"); err != nil {
		t.Fatal(err)
	}
	agent.Expect("session/cancel")
	if err := c.CancelToolCall(context.Background(), "s", "other"); err == nil {
		t.Fatal("cancelled a call that does not take it")
	}
	cancelled := async(func() (struct{}, error) { return struct{}{}, c.CancelToolCall(context.Background(), "s", "c") })
	agent.Reply(agent.Expect("tool_call/cancel"), `{}`)
	must[struct{}](t)(cancelled(t))
}

// An agent of version 1 is told apart from one that fails, however it says so.
func TestVersion1(t *testing.T) {
	for name, answer := range map[string]func(*agenttest.Agent, agenttest.Message){
		"answers 1": func(a *agenttest.Agent, m agenttest.Message) {
			a.Reply(m, `{"protocolVersion":1,"agentCapabilities":{}}`)
		},
		"refuses 2": func(a *agenttest.Agent, m agenttest.Message) {
			a.Fail(m, `{"code":-32022,"message":"unsupported","data":{"supported":[1]}}`)
		},
	} {
		agent, stdin, stdout := agenttest.New(t)
		r := async(func() (*Conn, error) {
			return Connect(context.Background(), stdin, stdout, Options{Info: v2.Implementation{Name: "t", Version: "1"}})
		})
		answer(agent, agent.Expect("initialize"))
		if _, err := r(t); !errors.Is(err, ErrVersion1) {
			t.Errorf("%s: %v", name, err)
		}
	}
	agent, stdin, stdout := agenttest.New(t)
	r := async(func() (*Conn, error) {
		return Connect(context.Background(), stdin, stdout, Options{Info: v2.Implementation{Name: "t", Version: "1"}})
	})
	agent.Fail(agent.Expect("initialize"), `{"code":-32603,"message":"broken"}`)
	if _, err := r(t); err == nil || errors.Is(err, ErrVersion1) {
		t.Fatal(err)
	}
}

func TestConfigure(t *testing.T) {
	c, agent := connect(t, Options{})
	sid := newSession(t, c, agent)
	var options []v2.SessionConfigOption
	if err := json.Unmarshal([]byte(`[{"configId":"m","name":"Model","category":"model","type":"select","currentValue":"a","options":[{"value":"a","name":"A"},{"value":"x/b","name":"B"}]},
		{"configId":"web","name":"Web","type":"boolean","currentValue":false}]`), &options); err != nil {
		t.Fatal(err)
	}
	set := func(s acpx.Setting, want, sent string) {
		t.Helper()
		r := async(func() ([]v2.SessionConfigOption, error) {
			return c.Configure(context.Background(), sid, options, s, want)
		})
		m := agent.Expect("session/set_config_option")
		if !strings.Contains(string(m.Params), sent) {
			t.Fatalf("sent %s", m.Params)
		}
		agent.Reply(m, `{"configOptions":[]}`)
		if out := must[[]v2.SessionConfigOption](t)(r(t)); len(out) != 0 {
			t.Fatalf("options: %+v", out)
		}
	}
	set(acpx.ModelSetting, "b", `"value":"x/b"`)
	set(acpx.Setting{Name: "web", ID: "web"}, "true", `"value":true`)
	if _, err := c.Configure(context.Background(), sid, options, acpx.ModelSetting, "zzz"); err == nil {
		t.Fatal("an unknown model")
	}
}

func TestOutbox(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "o")
	box := must[*DirOutbox](t)(NewDirOutbox(dir))
	a, b := NewSubmission("../s", v2.TextBlock("a")), NewSubmission("../s", v2.TextBlock("b"))
	b.Created = a.Created.Add(time.Second)
	for _, s := range []Submission{b, a, a, NewSubmission("other", v2.TextBlock("c"))} {
		if err := box.Save(s); err != nil {
			t.Fatal(err)
		}
	}
	if l := must[[]Submission](t)(box.List("../s")); len(l) != 2 || l[0].Key != a.Key || l[1].Key != b.Key {
		t.Fatalf("list: %+v", l)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		info, _ := e.Info()
		if info.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/' {
			t.Errorf("%s is open to others: %v", e.Name(), info.Mode())
		}
	}
	if len(entries) != 3 {
		t.Fatalf("files: %v", entries)
	}
	if err := os.WriteFile(box.path("../s", b.Key), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if l, err := box.List("../s"); err == nil || len(l) != 1 {
		t.Fatalf("broken file: %+v %v", l, err)
	}
	for range 2 {
		if err := box.Remove("../s", a.Key); err != nil {
			t.Fatal(err)
		}
	}
}

const requestC = `{"sessionId":"s","title":"?","subject":{"type":"tool_call","toolCall":{"toolCallId":"c"}},"options":[{"optionId":"y","name":"Yes","kind":"allow_once"}]}`

func diffOf(path string) string {
	return `{"sessionUpdate":"tool_call_update","toolCallId":"c","content":[{"type":"diff","changes":[{"operation":"modify","path":"` + path + `"}]}]}`
}

// A permission request shows the call as it was when it was sent: not a later diff. Updates go
// on while a person thinks.
func TestPermissionKeepsItsPlace(t *testing.T) {
	asked, answer := make(chan acpx.Request, 100), make(chan struct{})
	updates := make(chan struct{}, 200)
	c, agent := connect(t, Options{Handler: Handler{
		Update: func(context.Context, v2.UpdateSessionNotification) { updates <- struct{}{} },
		Ask: func(_ context.Context, r acpx.Request) (acpx.Reply, error) {
			asked <- r
			<-answer
			return acpx.Reply{OptionID: "y"}, nil
		}}})
	newSession(t, c, agent)
	const many = 50 // more than the SDK handles at a time
	for i := range many {
		agent.Update("s", diffOf("/a"))
		agent.Ask(fmt.Sprint("p", i), "session/request_permission", requestC)
		agent.Update("s", diffOf("/b"))
		for range 2 { // handled though nobody answered
			select {
			case <-updates:
			case <-time.After(5 * time.Second):
				t.Fatalf("updates are held up after %d requests", i)
			}
		}
		if call, _ := c.ToolCalls().Get("s", "c"); call.Changes[0].Path != "/b" {
			t.Fatalf("the call is %+v", call)
		}
	}
	close(answer)
	for range many {
		agent.Expect("")
		if r := <-asked; len(r.Changes) != 1 || r.Changes[0].Path != "/a" {
			t.Fatalf("asked with %+v", r.Changes)
		}
	}
	// Withdrawn at once, or broken: neither holds up what follows.
	agent.Ask("w", "session/request_permission", requestC)
	agent.Send(`{"jsonrpc":"2.0","method":"$/cancel_request","params":{"requestId":"w"}}`)
	agent.Ask("x", "session/request_permission", `{"sessionId":5}`)
	agent.Update("s", diffOf("/c"))
	select {
	case <-updates:
	case <-time.After(5 * time.Second):
		t.Fatal("updates are held up")
	}
}

func resumeAll(c *Conn) func(*testing.T) (Resumed, error) {
	return async(func() (Resumed, error) {
		return c.Resume(context.Background(), v2.ResumeSessionRequest{SessionId: "s", Cwd: "/w", ReplayFrom: ReplayAll()})
	})
}

// History replayed while a turn runs does not end it; the state after it does.
func TestReplayDoesNotEndATurn(t *testing.T) {
	c, agent := connect(t, Options{})
	r := submit(c, NewSubmission(newSession(t, c, agent), v2.TextBlock("x")))
	agent.Reply(agent.Expect("session/prompt"), `{"messageId":"m2"}`)
	turn := must[*Turn](t)(r(t))
	agent.Update("s", running)
	rr := resumeAll(c)
	m := agent.Expect("session/resume")
	agent.Update("s", userMessage("m1"))
	agent.Update("s", running)
	agent.Update("s", idle)
	agent.Update("s", userMessage("m2"))
	agent.Update("s", `{"sessionUpdate":"replay_complete"}`)
	agent.Update("s", running)
	agent.Reply(m, `{}`)
	must[Resumed](t)(rr(t))
	pending(t, turn)
	agent.Update("s", idle)
	if res := must[Result](t)(wait(turn)(t)); res.Earlier {
		t.Fatalf("%+v", res)
	}
}

// Sent again without the history, a prompt that shows no sign of work is not said to be done; the
// work that starts late is still waited for.
func TestRetryUndecided(t *testing.T) {
	c, agent := connect(t, Options{})
	s := NewSubmission(newSession(t, c, agent), v2.TextBlock("x"))
	s.Attempts = 1
	r := submit(c, s)
	agent.Reply(agent.Expect("session/prompt"), `{"messageId":"m1"}`)
	turn := must[*Turn](t)(r(t))
	if _, err := wait(turn)(t); !errors.Is(err, ErrUndecided) {
		t.Fatal(err)
	}
	pending(t, turn)
	agent.Update("s", userMessage("m1"))
	agent.Update("s", running)
	pending(t, turn)
	agent.Update("s", idle)
	if res := must[Result](t)(wait(turn)(t)); res.Earlier {
		t.Fatalf("%+v", res)
	}
}

// A child's own state counts, for the tree and for WaitQuiet.
func TestWaitQuietForChildren(t *testing.T) {
	c, agent := connect(t, Options{})
	sid := newSession(t, c, agent)
	agent.Update("s", `{"sessionUpdate":"subagent_update","sessionId":"kid","state":{"state":"running"}}`)
	agent.Update("s", idle)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if k, _ := c.Subagents().Get("kid"); k.State.Activity == acpx.StateRunning {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no child")
		}
	}
	ctx, stop := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer stop()
	if err := c.WaitQuiet(ctx, sid); err == nil {
		t.Fatal("quiet with a child running")
	}
	quiet := async(func() (struct{}, error) { return struct{}{}, c.WaitQuiet(context.Background(), sid) })
	agent.Update("kid", idle)
	must[struct{}](t)(quiet(t))
}

// A resume the client stopped waiting for: the rest of its history is still history.
func TestAbandonedReplay(t *testing.T) {
	c, agent := connect(t, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	r := async(func() (Resumed, error) {
		return c.Resume(ctx, v2.ResumeSessionRequest{SessionId: "s", Cwd: "/w", ReplayFrom: ReplayAll()})
	})
	agent.Expect("session/resume")
	cancel()
	if _, err := r(t); err == nil {
		t.Fatal("no error")
	}
	child := `{"sessionUpdate":"subagent_update","sessionId":"kid","capabilities":{"cancel":{}}}`
	see := func(want bool) {
		t.Helper()
		agent.Ask("e", "session/request_permission", requestC) // answered after the updates before it
		for {
			m, ok := agent.Next(5 * time.Second)
			if !ok {
				t.Fatal("no answer")
			}
			if m.Method == "" {
				break
			}
		}
		if k, ok := c.Subagents().Get("kid"); !ok || k.CanCancel != want {
			t.Fatalf("child: %+v", k)
		}
	}
	agent.Update("s", child)
	see(false)
	agent.Update("s", `{"sessionUpdate":"replay_complete"}`)
	agent.Update("s", child)
	see(true)
}

// A replay from a later point does not take away what came before it.
func TestPartialReplayKeepsCalls(t *testing.T) {
	c, agent := connect(t, Options{})
	newSession(t, c, agent)
	agent.Update("s", diffOf("/a"))
	agent.Ask("e", "session/request_permission", requestC)
	agent.Expect("")
	var from v2.ReplayFrom
	if err := json.Unmarshal([]byte(`{"type":"_cursor","at":7}`), &from); err != nil {
		t.Fatal(err)
	}
	r := async(func() (Resumed, error) {
		return c.Resume(context.Background(), v2.ResumeSessionRequest{SessionId: "s", Cwd: "/w", ReplayFrom: &from})
	})
	agent.Reply(agent.Expect("session/resume"), `{}`)
	must[Resumed](t)(r(t))
	if call, ok := c.ToolCalls().Get("s", "c"); !ok || len(call.Changes) != 1 {
		t.Fatalf("call: %+v", call)
	}
}

// A resume given up, before or after it was sent, does not keep a turn from ending once the agent
// answered, even with a refusal.
func TestAbandonedResumeEndsTheTurn(t *testing.T) {
	c, agent := connect(t, Options{})
	r := submit(c, NewSubmission(newSession(t, c, agent), v2.TextBlock("x")))
	agent.Reply(agent.Expect("session/prompt"), `{"messageId":"m1"}`)
	turn := must[*Turn](t)(r(t))
	agent.Update("s", running)
	ctx, cancel := context.WithCancel(context.Background())
	give := func() func(*testing.T) (Resumed, error) {
		return async(func() (Resumed, error) {
			return c.Resume(ctx, v2.ResumeSessionRequest{SessionId: "s", Cwd: "/w", ReplayFrom: ReplayAll()})
		})
	}
	rr := give()
	m := agent.Expect("session/resume")
	cancel()
	for _, r := range []func(*testing.T) (Resumed, error){rr, give()} {
		if _, err := r(t); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	}
	agent.Update("s", running)
	agent.Update("s", idle) // history
	pending(t, turn)
	agent.Fail(m, `{"code":-32603,"message":"no"}`)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		c.mu.Lock()
		over := c.sessions["s"].replay == nil
		c.mu.Unlock()
		if over {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the replay does not end")
		}
	}
	agent.Update("s", idle)
	must[Result](t)(wait(turn)(t))
}

// Sent again while the history still comes, a prompt found in it is one from before.
func TestRetryDuringReplay(t *testing.T) {
	c, agent := connect(t, Options{})
	rr := resumeAll(c)
	m := agent.Expect("session/resume")
	s := NewSubmission("s", v2.TextBlock("x"))
	s.Attempts = 1
	r := submit(c, s)
	p := agent.Expect("session/prompt")
	agent.Update("s", userMessage("m1"))
	agent.Update("s", `{"sessionUpdate":"replay_complete"}`)
	agent.Update("s", idle)
	agent.Reply(m, `{}`)
	must[Resumed](t)(rr(t))
	agent.Reply(p, `{"messageId":"m1"}`)
	if res := must[Result](t)(wait(must[*Turn](t)(r(t)))(t)); !res.Earlier {
		t.Fatalf("%+v", res)
	}
}

// A client far behind the agent holds it back, by the number of updates and by their size; the
// connection does not end and every update comes.
func TestSlowClient(t *testing.T) {
	for name, tc := range map[string]struct{ n, size, then int }{
		"many": {3000, 10, 10}, "large": {60, 8 << 10, 8 << 10}, "no two fit": {4, 60 << 10, 100 << 10}, "larger than the limit": {4, 200 << 10, 200 << 10}} {
		t.Run(name, func(t *testing.T) {
			gate, got, all := make(chan struct{}), 0, make(chan struct{})
			c, agent := connect(t, Options{Limits: acp.ConnectionOptions{MaxNotificationBytes: 128 << 10}, Handler: Handler{Update: func(context.Context, v2.UpdateSessionNotification) {
				<-gate
				if got++; got == tc.n {
					close(all)
				}
			}}})
			go func() {
				for i := range tc.n {
					text := strings.Repeat("x", []int{tc.size, tc.then}[i%2])
					agent.Update("s", `{"sessionUpdate":"agent_message_chunk","messageId":"m","content":{"type":"text","text":"`+text+`"}}`)
				}
			}()
			time.Sleep(300 * time.Millisecond)
			close(gate)
			select {
			case <-all:
			case <-c.Done():
				t.Fatalf("the connection ended: %v", c.Err())
			case <-time.After(20 * time.Second):
				t.Fatal("the updates stopped")
			}
		})
	}
}

// Closing a connection ends the wait for a client that is behind.
func TestCloseWhileBehind(t *testing.T) {
	th := newThrottle(strings.NewReader("x"), &barrier{received: 1024, moved: make(chan struct{})}, &acp.ConnectionOptions{})
	done := make(chan struct{})
	th.done = done
	close(done)
	if _, err := th.Read(make([]byte, 1)); err != io.EOF {
		t.Fatal(err)
	}
}

// A resume sent again while the agent still answers the one given up waits for that answer: the
// refusal of the second would else make the rest of the first one's history current.
func TestResumeAgainWaits(t *testing.T) {
	c, agent := connect(t, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	give := func(ctx context.Context) func(*testing.T) (Resumed, error) {
		return async(func() (Resumed, error) {
			return c.Resume(ctx, v2.ResumeSessionRequest{SessionId: "s", Cwd: "/w", ReplayFrom: ReplayAll()})
		})
	}
	first := give(ctx)
	m := agent.Expect("session/resume")
	cancel()
	if _, err := first(t); err == nil {
		t.Fatal("no error")
	}
	second := give(context.Background())
	if m, ok := agent.Next(100 * time.Millisecond); ok {
		t.Fatalf("sent beside the first: %+v", m)
	}
	short, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer stop()
	if _, err := give(short)(t); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	agent.Reply(m, `{}`)
	agent.Reply(agent.Expect("session/resume"), `{}`)
	must[Resumed](t)(second(t))
}

// The agent refuses a resume and says at once that the work ended: that is not history.
func TestIdleRightAfterRefusedResume(t *testing.T) {
	for range 50 {
		c, agent := connect(t, Options{})
		r := submit(c, NewSubmission(newSession(t, c, agent), v2.TextBlock("x")))
		agent.Reply(agent.Expect("session/prompt"), `{"messageId":"m1"}`)
		turn := must[*Turn](t)(r(t))
		agent.Update("s", running)
		rr := resumeAll(c)
		m := agent.Expect("session/resume")
		agent.Fail(m, `{"code":-32603,"message":"no"}`)
		agent.Update("s", idle)
		if _, err := rr(t); err == nil {
			t.Fatal("no error")
		}
		must[Result](t)(wait(turn)(t))
	}
}
