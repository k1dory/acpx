package integration

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v2 "github.com/caelis-labs/acp-go-sdk/experimental/v2"
	acp "github.com/coder/acp-go-sdk"

	"github.com/k1dory/acpx"
	"github.com/k1dory/acpx/acpv2"
	"github.com/k1dory/acpx/agents"
	"github.com/k1dory/acpx/proc"
)

// start runs the small agent the way an application runs its own: added to the registry, found
// by name, resolved, started.
func start(t *testing.T, version, state string) *proc.Process {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	r := agents.Builtin()
	if err := r.Add(agents.Agent{ID: "small", Name: "Small", Installed: agents.Launch{Args: []string{exe},
		Env: map[string]string{"ACPX_TEST_AGENT": version, "ACPX_TEST_STATE": state}}}); err != nil {
		t.Fatal(err)
	}
	a, _ := r.Find("small")
	l, err := a.Resolve(t.Context(), agents.Installed)
	if err != nil {
		t.Fatal(err)
	}
	p, err := proc.Start(l, proc.Options{Dir: state, Grace: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Stop(context.Background()) })
	return p
}

func limit(t *testing.T) context.Context {
	ctx, stop := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(stop)
	return ctx
}

func connect(t *testing.T, p *proc.Process, box acpv2.Outbox, ask func(context.Context, acpx.Request) (acpx.Reply, error)) *acpv2.Conn {
	t.Helper()
	c, err := acpv2.Connect(limit(t), p.Stdin, p.Stdout, acpv2.Options{Info: v2.Implementation{Name: "it", Version: "1"},
		Outbox: box, RetrySettle: 100 * time.Millisecond, Handler: acpv2.Handler{Ask: ask}})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// The agent dies with a prompt it had taken; the client, started anew, finds the prompt in its
// outbox and sends it again: the agent has it once, and did its work once.
func TestV2CrashAndRetry(t *testing.T) {
	ctx, state, outbox := limit(t), t.TempDir(), t.TempDir()
	box, err := acpv2.NewDirOutbox(outbox)
	if err != nil {
		t.Fatal(err)
	}
	p := start(t, "2", state)
	c := connect(t, p, box, nil)
	s, err := c.NewSession(ctx, v2.NewSessionRequest{Cwd: v2.AbsolutePath(state)})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Submit(ctx, acpv2.NewSubmission(s.SessionId, v2.TextBlock("die")))
	var failed *acpv2.SubmitError
	if !errors.As(err, &failed) || failed.Delivery != acpv2.Unknown {
		t.Fatalf("submit: %v", err)
	}
	<-p.Exited()
	if p.Err() == nil || !strings.Contains(p.Log(), "out of memory") {
		t.Fatalf("exit: %v, log %q", p.Err(), p.Log())
	}

	if box, err = acpv2.NewDirOutbox(outbox); err != nil {
		t.Fatal(err)
	}
	left, err := box.List(s.SessionId)
	if err != nil || len(left) != 1 {
		t.Fatalf("outbox: %+v %v", left, err)
	}
	c = connect(t, start(t, "2", state), box, nil)
	r, err := c.Resume(ctx, v2.ResumeSessionRequest{SessionId: s.SessionId, Cwd: v2.AbsolutePath(state), ReplayFrom: acpv2.ReplayAll()})
	if err != nil || !r.Replayed {
		t.Fatalf("resume: %+v %v", r, err)
	}
	if kid, ok := c.Subagents().Get("kid"); !ok || kid.CanCancel || kid.State.Activity != "" {
		t.Fatalf("a replayed child is taken for a live one: %+v", kid)
	}
	turn, err := c.Submit(ctx, left[0])
	if err != nil {
		t.Fatal(err)
	}
	if res, err := turn.Wait(ctx); err != nil || !res.Earlier {
		t.Fatalf("wait: %+v %v", res, err)
	}
	if h := readHistory(filepath.Join(state, "history.json")); len(h) != 1 || h[0].Runs != 1 {
		t.Fatalf("the agent's history: %+v", h)
	}
	if left, err = box.List(s.SessionId); err != nil || len(left) != 0 {
		t.Fatalf("outbox: %+v %v", left, err)
	}
}

func checkAsked(t *testing.T, r acpx.Request) {
	t.Helper()
	if r.SessionID != "kid" || len(r.Changes) != 1 || r.Changes[0].Operation != acpx.OpAdd || !strings.HasSuffix(r.Changes[0].Path, "note.txt") {
		t.Errorf("asked: %+v", r)
	}
}

func checkNote(t *testing.T, state string, want bool) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(state, "note.txt")); (err == nil) != want {
		t.Errorf("the file is there: %v, want %v", err == nil, want)
	}
}

// A subagent asks to write a file: a person elsewhere sees the diff and answers through Pending.
func TestV2SubagentEdit(t *testing.T) {
	for name, reply := range map[string]acpx.Reply{"allowed": {OptionID: "y"}, "declined": {Action: acpx.ActionDecline}} {
		t.Run(name, func(t *testing.T) {
			ctx, state, people := limit(t), t.TempDir(), acpx.NewPending()
			c := connect(t, start(t, "2", state), nil, func(ctx context.Context, r acpx.Request) (acpx.Reply, error) {
				checkAsked(t, r)
				r = people.Open(r)
				go func() {
					reply.RequestID = r.ID
					if err := people.Resolve(reply); err != nil {
						t.Error(err)
					}
				}()
				got, ok := people.Wait(ctx, r.ID, 10*time.Second)
				if !ok {
					return got, errors.New("nobody answered")
				}
				return got, nil
			})
			s, err := c.NewSession(ctx, v2.NewSessionRequest{Cwd: v2.AbsolutePath(state)})
			if err != nil {
				t.Fatal(err)
			}
			turn, err := c.Submit(ctx, acpv2.NewSubmission(s.SessionId, v2.TextBlock("edit")))
			if err != nil {
				t.Fatal(err)
			}
			if res, err := turn.Wait(ctx); err != nil || res.State.StopReason != "end_turn" {
				t.Fatalf("%+v %v", res, err)
			}
			checkNote(t, state, name == "allowed")
			if kid, _ := c.Subagents().Get("kid"); kid.State.Activity != acpx.StateIdle {
				t.Fatalf("child: %+v", kid)
			}
			if _, err := c.Submit(ctx, acpv2.NewSubmission("kid", v2.TextBlock("x"))); !errors.Is(err, acpx.ErrChildSession) {
				t.Fatalf("a prompt for the child: %v", err)
			}
		})
	}
}

type v1Client struct {
	acp.Client
	t     *testing.T
	conn  chan *acpx.Conn
	reply acpx.Reply
}

func (c *v1Client) SessionUpdate(context.Context, acp.SessionNotification) error { return nil }

func (c *v1Client) RequestPermission(_ context.Context, p acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	conn := <-c.conn
	c.conn <- conn
	r := conn.PermissionRequest(p)
	checkAsked(c.t, r)
	resp, _, err := acpx.PermissionResponse(r, c.reply)
	return resp, err
}

// An agent of version 1 is found out by the v2 client and driven by the other; its session is
// loaded by a second process.
func TestV1FallbackEditAndLoad(t *testing.T) {
	ctx, state := limit(t), t.TempDir()
	p := start(t, "1", state)
	if _, err := acpv2.Connect(ctx, p.Stdin, p.Stdout, acpv2.Options{Info: v2.Implementation{Name: "it", Version: "1"}}); !errors.Is(err, acpv2.ErrVersion1) {
		t.Fatalf("connect: %v", err)
	}
	p.Stop(ctx)

	dial := func(reply acpx.Reply) *acpx.Conn {
		p := start(t, "1", state)
		client := &v1Client{t: t, conn: make(chan *acpx.Conn, 1), reply: reply}
		conn := acpx.Dial(client, p.Stdin, p.Stdout)
		client.conn <- conn
		if _, err := conn.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1, ClientCapabilities: acpx.ClientCapabilities()}); err != nil {
			t.Fatal(err)
		}
		return conn
	}
	prompt := func(conn *acpx.Conn) {
		r, err := conn.Prompt(ctx, acp.PromptRequest{SessionId: "s", Prompt: []acp.ContentBlock{acp.TextBlock("edit")}})
		if err != nil || r.StopReason != acp.StopReasonEndTurn {
			t.Fatalf("prompt: %+v %v", r, err)
		}
	}
	conn := dial(acpx.Reply{Action: acpx.ActionDecline})
	if _, err := conn.NewSession(ctx, acp.NewSessionRequest{Cwd: state, McpServers: []acp.McpServer{}}); err != nil {
		t.Fatal(err)
	}
	prompt(conn)
	checkNote(t, state, false)

	conn = dial(acpx.Reply{OptionID: "y"})
	if _, err := conn.LoadSession(ctx, acp.LoadSessionRequest{SessionId: "s", Cwd: state, McpServers: []acp.McpServer{}}); err != nil {
		t.Fatal(err)
	}
	if kid, ok := conn.Subagents().Get("kid"); !ok || kid.CanCancel || kid.State.Activity != "" {
		t.Fatalf("a replayed child is taken for a live one: %+v", kid)
	}
	prompt(conn)
	checkNote(t, state, true)
}
