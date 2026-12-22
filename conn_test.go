package acpx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/k1dory/acpx/internal/agenttest"
)

type testClient struct {
	acp.Client
	updates chan acp.SessionNotification
	ask     func(acp.RequestPermissionRequest) acp.RequestPermissionResponse
}

func (c *testClient) SessionUpdate(_ context.Context, n acp.SessionNotification) error {
	c.updates <- n
	return nil
}

func (c *testClient) RequestPermission(_ context.Context, p acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	return c.ask(p), nil
}

func newClient() *testClient { return &testClient{updates: make(chan acp.SessionNotification, 64)} }

// async runs a call that waits for the agent.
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

func dial(t *testing.T, client acp.Client, init string) (*Conn, *agenttest.Agent) {
	t.Helper()
	agent, stdin, stdout := agenttest.New(t)
	conn := Dial(client, stdin, stdout)
	r := async(func() (acp.InitializeResponse, error) {
		return conn.Initialize(context.Background(), acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber, ClientCapabilities: ClientCapabilities()})
	})
	m := agent.Expect("initialize")
	for _, want := range []string{`"notices":{}`, `"compaction":{}`, `"subagents":{}`, `"boolean":{}`} {
		if !strings.Contains(string(m.Params), want) {
			t.Errorf("initialize lacks %s: %s", want, m.Params)
		}
	}
	agent.Reply(m, init)
	if _, err := r(t); err != nil {
		t.Fatal(err)
	}
	return conn, agent
}

func (c *testClient) next(t *testing.T) acp.SessionUpdate {
	t.Helper()
	select {
	case n := <-c.updates:
		return n.Update
	case <-time.After(5 * time.Second):
		t.Fatal("no update")
		panic("unreachable")
	}
}

// Capabilities the protocol gained since are read by the SDK now; an agent of another version is
// refused.
func TestInitialize(t *testing.T) {
	conn, _ := dial(t, newClient(), `{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"systemPrompt":{}}},"_meta":{"steering":{"supported":true}}}`)
	if !conn.TakesSystemPrompt() || !conn.CanSteer() {
		t.Fatalf("agent: %+v", conn.Agent())
	}
	if b, _ := json.Marshal(SystemPrompt("Be brief.")); !strings.Contains(string(b), `"mode":"append"`) || !strings.Contains(string(b), "Be brief.") || SystemPrompt("") != nil {
		t.Fatalf("system prompt: %s", b)
	}

	agent, stdin, stdout := agenttest.New(t)
	other := Dial(newClient(), stdin, stdout)
	r := async(func() (acp.InitializeResponse, error) {
		return other.Initialize(context.Background(), acp.InitializeRequest{ProtocolVersion: 1})
	})
	agent.Reply(agent.Expect("initialize"), `{"protocolVersion":2,"info":{"name":"x","version":"1"},"capabilities":{}}`)
	if _, err := r(t); err == nil {
		t.Fatal("version 2 taken")
	}
}

// In the client's own methods the trackers are current: the diff of an update is with the
// permission request that names its call, also for a subagent's.
func TestPermissionAfterUpdate(t *testing.T) {
	client := newClient()
	var conn *Conn
	asked := make(chan Request, 1)
	client.ask = func(p acp.RequestPermissionRequest) acp.RequestPermissionResponse {
		r := conn.PermissionRequest(p)
		asked <- r
		resp, _, _ := PermissionResponse(r, Reply{Action: ActionDecline})
		return resp
	}
	conn, agent := dial(t, client, `{"protocolVersion":1}`)
	agent.Update("root", `{"sessionUpdate":"subagent_update","sessionId":"kid","title":"Fixer"}`)
	agent.Update("kid", `{"sessionUpdate":"tool_call","toolCallId":"c","title":"Edit","kind":"edit","content":[{"type":"diff","path":"/w/a","oldText":"1","newText":"2"}]}`)
	agent.Ask("p1", "session/request_permission", `{"sessionId":"kid","toolCall":{"toolCallId":"c"},"options":[{"optionId":"y","name":"Yes","kind":"allow_once"},{"optionId":"n","name":"No","kind":"reject_once"}]}`)
	if m := agent.Expect(""); !strings.Contains(string(m.Result), `"optionId":"n"`) {
		t.Fatalf("answer: %s", m.Result)
	}
	if r := <-asked; r.SessionID != "kid" || r.Title != "Edit" || len(r.Changes) != 1 || r.Changes[0].Path != "/w/a" {
		t.Fatalf("asked: %+v", r)
	}
	if n, ok := conn.Subagents().Get("kid"); !ok || n.ParentID != "root" {
		t.Fatalf("child: %+v", n)
	}
	if c, ok := conn.ToolCalls().Get("kid", "c"); !ok || c.Kind != "edit" {
		t.Fatalf("call: %+v", c)
	}
}

// No method of the connection sends for a child what the protocol does not allow; nothing of it
// reaches the agent.
func TestConnRefusesForChildren(t *testing.T) {
	client := newClient()
	conn, agent := dial(t, client, `{"protocolVersion":1,"_meta":{"steering":{"supported":true}}}`)
	agent.Update("root", `{"sessionUpdate":"subagent_update","sessionId":"kid"}`)
	client.next(t)
	ctx, kid := context.Background(), acp.SessionId("kid")
	for name, call := range map[string]func() error{
		"prompt": func() error { _, err := conn.Prompt(ctx, acp.PromptRequest{SessionId: kid}); return err },
		"cancel": func() error { return conn.Cancel(ctx, acp.CancelNotification{SessionId: kid}) },
		"load":   func() error { _, err := conn.LoadSession(ctx, acp.LoadSessionRequest{SessionId: kid}); return err },
		"resume": func() error { _, err := conn.ResumeSession(ctx, acp.ResumeSessionRequest{SessionId: kid}); return err },
		"close":  func() error { _, err := conn.CloseSession(ctx, acp.CloseSessionRequest{SessionId: kid}); return err },
		"delete": func() error { _, err := conn.DeleteSession(ctx, acp.DeleteSessionRequest{SessionId: kid}); return err },
		"mode": func() error {
			_, err := conn.SetSessionMode(ctx, acp.SetSessionModeRequest{SessionId: kid})
			return err
		},
		"option": func() error {
			_, err := conn.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{ValueId: &acp.SetSessionConfigOptionValueId{SessionId: kid}})
			return err
		},
		"switch": func() error {
			_, err := conn.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{Boolean: &acp.SetSessionConfigOptionBoolean{SessionId: kid}})
			return err
		},
		"fork": func() error {
			_, err := conn.UnstableForkSession(ctx, acp.UnstableForkSessionRequest{SessionId: kid})
			return err
		},
		"title": func() error {
			_, err := conn.UnstableSetSessionTitle(ctx, acp.UnstableSetSessionTitleRequest{SessionId: kid})
			return err
		},
		"archive": func() error {
			_, err := conn.UnstableArchiveSession(ctx, acp.UnstableArchiveSessionRequest{SessionId: kid})
			return err
		},
		"restore": func() error {
			_, err := conn.UnstableUnarchiveSession(ctx, acp.UnstableUnarchiveSessionRequest{SessionId: kid})
			return err
		},
		"steer": func() error { _, err := conn.Steer(ctx, kid, "x"); return err },
	} {
		if err := call(); !errors.Is(err, ErrChildSession) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if m, ok := agent.Next(50 * time.Millisecond); ok {
		t.Fatalf("sent: %+v", m)
	}
	agent.Update("root", `{"sessionUpdate":"subagent_update","sessionId":"kid","capabilities":{"cancel":{}}}`)
	client.next(t)
	if err := conn.Cancel(ctx, acp.CancelNotification{SessionId: kid}); err != nil {
		t.Fatal(err)
	}
	agent.Expect("session/cancel")
}

// The response to session/load divides history from now, whatever the SDK does first.
func TestLoadDividesHistory(t *testing.T) {
	for range 50 {
		client := newClient()
		conn, agent := dial(t, client, `{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}`)
		r := async(func() (acp.LoadSessionResponse, error) {
			return conn.LoadSession(context.Background(), acp.LoadSessionRequest{SessionId: "root", Cwd: "/w", McpServers: []acp.McpServer{}})
		})
		m := agent.Expect("session/load")
		child := func(id string) string {
			return `{"sessionUpdate":"subagent_update","sessionId":"` + id + `","capabilities":{"cancel":{}},"state":{"state":"running"}}`
		}
		agent.Update("root", child("old"))
		agent.Reply(m, `{}`)
		agent.Update("root", child("new"))
		client.next(t)
		client.next(t)
		if _, err := r(t); err != nil {
			t.Fatal(err)
		}
		if n, _ := conn.Subagents().Get("old"); n.CanCancel || n.State.Activity != "" {
			t.Fatalf("history taken for current: %+v", n)
		}
		if n, _ := conn.Subagents().Get("new"); !n.CanCancel || n.State.Activity != StateRunning {
			t.Fatalf("current taken for history: %+v", n)
		}
	}
}

// Closing a session drops what is kept of it and its children; the connection's end leaves no
// child confirmed.
func TestCloseAndDisconnect(t *testing.T) {
	client := newClient()
	conn, agent := dial(t, client, `{"protocolVersion":1}`)
	for _, root := range []string{"r1", "r2"} {
		agent.Update(root, `{"sessionUpdate":"subagent_update","sessionId":"kid-`+root+`","state":{"state":"running"}}`)
		agent.Update("kid-"+root, `{"sessionUpdate":"tool_call","toolCallId":"c","title":"t"}`)
		client.next(t)
		client.next(t)
	}
	r := async(func() (acp.CloseSessionResponse, error) {
		return conn.CloseSession(context.Background(), acp.CloseSessionRequest{SessionId: "r1"})
	})
	agent.Reply(agent.Expect("session/close"), `{}`)
	if _, err := r(t); err != nil {
		t.Fatal(err)
	}
	_, kid := conn.Subagents().Get("kid-r1")
	_, call := conn.ToolCalls().Get("kid-r1", "c")
	if kid || call {
		t.Fatal("kept after close")
	}
	agent.Close()
	<-conn.Done()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if n, ok := conn.Subagents().Get("kid-r2"); ok && n.State.Activity == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a child is running on a closed connection")
		}
		time.Sleep(time.Millisecond)
	}
}

// Steer joins the turn in progress; an agent without steering is not asked.
func TestSteer(t *testing.T) {
	conn, agent := dial(t, newClient(), `{"protocolVersion":1,"_meta":{"steering":{"supported":true}}}`)
	r := async(func() (SteerOutcome, error) { return conn.Steer(context.Background(), "s1", "also check the tests") })
	m := agent.Expect(SteerMethod)
	for _, want := range []string{`"idleBehavior":"promptRequired"`, `"text":"also check the tests"`, `"sessionId":"s1"`} {
		if !strings.Contains(string(m.Params), want) {
			t.Errorf("request lacks %s: %s", want, m.Params)
		}
	}
	agent.Reply(m, `{"outcome":"injected"}`)
	if out, err := r(t); err != nil || out != SteerInjected {
		t.Fatalf("%q %v", out, err)
	}
	plain, agent := dial(t, newClient(), `{"protocolVersion":1}`)
	if out, err := plain.Steer(context.Background(), "s1", "x"); err != nil || out != SteerPromptRequired {
		t.Fatalf("without steering: %q %v", out, err)
	}
	if m, ok := agent.Next(20 * time.Millisecond); ok {
		t.Fatalf("asked: %+v", m)
	}
}

type chunked struct {
	r io.Reader
	n int
}

func (c chunked) Read(p []byte) (int, error) { return c.r.Read(p[:min(len(p), c.n)]) }

// The marker comes right before the response it belongs to, however the output is cut into reads
// and however long its lines are, and nothing else changes.
func TestReplayMarker(t *testing.T) {
	long := `{"method":"session/update","params":"` + strings.Repeat("x", 200<<10) + `"}`
	lines := []string{long, `{"id":1,"result":{}}`, `{"id":2,"method":"fs/read_text_file"}`, long, `{"id":2,"result":{"x":1}}`, `not json`, `{"id":2,"result":{}}`}
	marker := `{"jsonrpc":"2.0","method":"` + replayedMethod + `","params":{"sessionId":"s"}}`
	var want []string
	for i, l := range lines {
		if i == 4 {
			want = append(want, marker)
		}
		want = append(want, l)
	}
	for _, size := range []int{1, 7, 4096, 1 << 20} {
		if size == 1 && testing.Short() {
			continue
		}
		var sent bytes.Buffer
		m := newReplayMarker(&sent, chunked{strings.NewReader(strings.Join(lines, "\n")), size})
		req := `{"id":2,"method":"session/load","params":{"sessionId":"s"}}` + "\n"
		if n, err := m.Write([]byte(req)); err != nil || n != len(req) || sent.String() != req {
			t.Fatalf("write: %d %v %q", n, err, sent.String())
		}
		got, err := io.ReadAll(m)
		if err != nil || string(got) != strings.Join(want, "\n") {
			t.Fatalf("size %d: %v, %d bytes, want %d", size, err, len(got), len(strings.Join(want, "\n")))
		}
	}
}

// The connection is used from many goroutines at once.
func TestConcurrentUse(t *testing.T) {
	client := newClient()
	client.updates = make(chan acp.SessionNotification, 1000)
	conn, agent := dial(t, client, `{"protocolVersion":1}`)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 100 {
				conn.Subagents().Descendants("root")
				conn.ToolCalls().Get("root", "c")
				_ = conn.Agent()
			}
		})
	}
	for range 100 {
		agent.Update("root", `{"sessionUpdate":"subagent_update","sessionId":"kid","state":{"state":"running"}}`)
		agent.Update("root", `{"sessionUpdate":"tool_call","toolCallId":"c","title":"t","content":[{"type":"diff","path":"/a","newText":"x"}]}`)
	}
	wg.Wait()
}

// A permission request shows the call as it was when it was sent, whatever comes after it; the
// client sees the agent's own _meta.
func TestPermissionKeepsItsPlace(t *testing.T) {
	client := newClient()
	var conn *Conn
	asked, slow := make(chan Request, 1), make(chan struct{})
	client.ask = func(p acp.RequestPermissionRequest) acp.RequestPermissionResponse {
		<-slow // the update after the request is handled first
		if p.Meta["agent"] == nil {
			t.Error("the agent's _meta is gone")
		}
		asked <- conn.PermissionRequest(p)
		resp, _, _ := PermissionResponse(Request{}, Reply{Action: ActionCancel})
		return resp
	}
	conn, agent := dial(t, client, `{"protocolVersion":1}`)
	diff := func(text string) string {
		return `{"sessionUpdate":"tool_call_update","toolCallId":"c","content":[{"type":"diff","path":"/w/a","newText":"` + text + `"}]}`
	}
	agent.Update("s", diff("A"))
	agent.Ask("p", "session/request_permission", `{"_meta":{"agent":1},"sessionId":"s","toolCall":{"toolCallId":"c"},"options":[{"optionId":"y","name":"Yes","kind":"allow_once"}]}`)
	agent.Update("s", diff("B"))
	client.next(t)
	client.next(t)
	close(slow)
	if r := <-asked; len(r.Changes) != 1 || *r.Changes[0].NewText != "A" {
		t.Fatalf("asked with %+v", r.Changes)
	}
	agent.Expect("")
	if c, _ := conn.ToolCalls().Get("s", "c"); *c.Changes[0].NewText != "B" {
		t.Fatal("the request took back a later diff")
	}
	conn.mu.Lock()
	defer conn.mu.Unlock()
	if len(conn.asked) != 0 {
		t.Fatal("kept after the answer")
	}
}

// A load the client stopped waiting for: its history is history until the agent answers.
func TestAbandonedLoad(t *testing.T) {
	client := newClient()
	conn, agent := dial(t, client, `{"protocolVersion":1}`)
	ctx, cancel := context.WithCancel(context.Background())
	r := async(func() (acp.LoadSessionResponse, error) {
		return conn.LoadSession(ctx, acp.LoadSessionRequest{SessionId: "s", Cwd: "/w", McpServers: []acp.McpServer{}})
	})
	m := agent.Expect("session/load")
	cancel()
	if _, err := r(t); err == nil {
		t.Fatal("no error")
	}
	child := `{"sessionUpdate":"subagent_update","sessionId":"kid","capabilities":{"cancel":{}}}`
	agent.Update("s", child)
	client.next(t)
	if n, _ := conn.Subagents().Get("kid"); n.CanCancel {
		t.Fatal("history taken for current")
	}
	agent.Reply(m, `{}`)
	agent.Update("s", child)
	client.next(t)
	if n, _ := conn.Subagents().Get("kid"); !n.CanCancel {
		t.Fatal("current taken for history")
	}
}

// A client far behind the agent holds it back; the connection does not end, nothing is lost or
// reordered, and an agent that names acpx's own notification changes nothing.
func TestSlowClient(t *testing.T) {
	client := newClient()
	conn, agent := dial(t, client, `{"protocolVersion":1}`)
	const n = 3000
	var sent atomic.Int64
	go func() {
		agent.Send(`{"jsonrpc":"2.0","method":"_acpx/seen"}`)
		for i := range n {
			agent.Update("s", fmt.Sprintf(`{"sessionUpdate":"tool_call","toolCallId":"c%d","title":"t"}`, i))
			sent.Add(1)
		}
	}()
	time.Sleep(300 * time.Millisecond) // nobody takes the updates
	if got := sent.Load(); got >= 1024 {
		t.Errorf("%d updates read ahead", got)
	}
	for i := range n {
		if u := client.next(t); u.ToolCall == nil || string(u.ToolCall.ToolCallId) != fmt.Sprintf("c%d", i) {
			t.Fatalf("update %d: %+v", i, u)
		}
	}
	select {
	case <-conn.Done():
		t.Fatal("the connection ended")
	default:
	}
}

// What a message chunk costs the client.
func BenchmarkMessageChunk(b *testing.B) {
	o := &observer{Client: discard{}, conn: &Conn{subagents: NewSubagents(), calls: NewToolCalls(1)}, ready: closedChan()}
	n := acp.SessionNotification{SessionId: "s", Update: acp.UpdateAgentMessageText("some words")}
	for b.Loop() {
		_ = o.SessionUpdate(context.Background(), n)
	}
}

type discard struct{ acp.Client }

func (discard) SessionUpdate(context.Context, acp.SessionNotification) error { return nil }

func closedChan() chan struct{} { c := make(chan struct{}); close(c); return c }

type stuckClient struct{ acp.Client }

func (stuckClient) SessionUpdate(ctx context.Context, _ acp.SessionNotification) error {
	<-ctx.Done()
	return ctx.Err()
}

// Close ends a connection whose client does not come back from an update, with calls waiting and
// the agent held back.
func TestCloseStuckClient(t *testing.T) {
	conn, agent := dial(t, stuckClient{}, `{"protocolVersion":1}`)
	prompt := make(chan error, 1)
	go func() {
		_, err := conn.Prompt(context.Background(), acp.PromptRequest{SessionId: "s", Prompt: []acp.ContentBlock{acp.TextBlock("x")}})
		prompt <- err
	}()
	agent.Expect("session/prompt")
	for range windows*windowLines + 1 {
		agent.Update("s", `{"sessionUpdate":"tool_call","toolCallId":"c","title":"t"}`)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	for _, ended := range []func() bool{
		func() bool {
			select {
			case <-conn.Done():
				return true
			case <-time.After(15 * time.Second):
				return false
			}
		},
		func() bool {
			select {
			case err := <-prompt:
				return err != nil
			case <-time.After(5 * time.Second):
				return false
			}
		},
	} {
		if !ended() {
			t.Fatal("the connection does not end")
		}
	}
}

// A permission withdrawn while the client is behind is never asked, and nothing of it is kept.
// The id comes back spelled another way than the agent wrote it.
func TestAnsweredPermissionIsForgotten(t *testing.T) {
	client := newClient()
	client.ask = func(acp.RequestPermissionRequest) acp.RequestPermissionResponse {
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}
	}
	conn, agent := dial(t, client, `{"protocolVersion":1}`)
	for _, id := range []string{`"p"`, `"p<&>"`, `"\u0070\/"`, `9007199254740993`} {
		agent.Send(`{"jsonrpc":"2.0","id":` + id + `,"method":"session/request_permission","params":{"sessionId":"s","toolCall":{"toolCallId":"c"},"options":[]}}`)
		agent.Expect("")
		conn.mu.Lock()
		asked := len(conn.asked)
		conn.mu.Unlock()
		conn.pipes.mu.Lock()
		open := len(conn.pipes.open)
		conn.pipes.mu.Unlock()
		if asked != 0 || open != 0 {
			t.Errorf("%s: kept %d snapshots, %d requests", id, asked, open)
		}
	}
}

func TestWithdrawnPermissionIsForgotten(t *testing.T) {
	client := newClient()
	client.updates = make(chan acp.SessionNotification)
	client.ask = func(acp.RequestPermissionRequest) acp.RequestPermissionResponse {
		t.Error("asked")
		return acp.RequestPermissionResponse{}
	}
	conn, agent := dial(t, client, `{"protocolVersion":1}`)
	agent.Update("s", `{"sessionUpdate":"tool_call","toolCallId":"c","title":"t"}`)
	agent.Ask("p", "session/request_permission", `{"sessionId":"s","toolCall":{"toolCallId":"c"},"options":[]}`)
	agent.Send(`{"jsonrpc":"2.0","method":"$/cancel_request","params":{"requestId":"p"}}`)
	agent.Expect("") // the SDK's answer
	client.next(t)
	agent.Update("s", `{"sessionUpdate":"tool_call","toolCallId":"d","title":"t"}`)
	client.next(t)
	conn.mu.Lock()
	defer conn.mu.Unlock()
	if len(conn.asked) != 0 || len(conn.pipes.open) != 0 {
		t.Fatalf("kept: %v %v", conn.asked, conn.pipes.open)
	}
}
