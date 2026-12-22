//go:build live

// Package live checks acpv2 against an installed agent and its account: a few short prompts.
//
//	ACPX_LIVE_AGENT=claude ACPX_LIVE_MODEL=haiku ACPX_LIVE_MODE=default go test -tags live -v ./internal/live
package live

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	v2 "github.com/caelis-labs/acp-go-sdk/experimental/v2"

	"github.com/k1dory/acpx"
	"github.com/k1dory/acpx/acpv2"
	"github.com/k1dory/acpx/agents"
	"github.com/k1dory/acpx/proc"
)

type harness struct {
	*acpv2.Conn
	stop    func()
	mu      sync.Mutex
	updates []v2.UpdateSessionNotification
	asked   []acpx.Request
}

func open(t *testing.T, reply acpx.Reply) *harness {
	t.Helper()
	a, ok := agents.Builtin().Find(cmp.Or(os.Getenv("ACPX_LIVE_AGENT"), "claude"))
	if !ok {
		t.Fatal("no such agent")
	}
	l, err := a.Resolve(t.Context(), agents.Installed)
	if err != nil {
		t.Skip(err)
	}
	p, err := proc.Start(l, proc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{}
	h.stop = sync.OnceFunc(func() { p.Stop(context.Background()) })
	t.Cleanup(func() {
		h.stop()
		if t.Failed() {
			t.Logf("the agent's log:\n%s", p.Log())
		}
	})
	h.Conn, err = acpv2.Connect(t.Context(), p.Stdin, p.Stdout, acpv2.Options{Info: v2.Implementation{Name: "acpx-live", Version: "1"}, Handler: acpv2.Handler{
		Update: func(_ context.Context, n v2.UpdateSessionNotification) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.updates = append(h.updates, n)
		},
		Ask: func(_ context.Context, r acpx.Request) (acpx.Reply, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.asked = append(h.asked, r)
			return reply, nil
		}}})
	if errors.Is(err, acpv2.ErrVersion1) {
		t.Skip(err)
	}
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *harness) session(t *testing.T, dir string) v2.SessionId {
	t.Helper()
	s, err := h.NewSession(t.Context(), v2.NewSessionRequest{Cwd: v2.AbsolutePath(dir)})
	if err != nil {
		t.Fatal(err)
	}
	options, err := h.Configure(t.Context(), s.SessionId, s.ConfigOptions, acpx.ModelSetting, os.Getenv("ACPX_LIVE_MODEL"))
	if err != nil {
		t.Fatal(err)
	}
	// The mode in which the agent asks before an edit; the user's own settings may have another.
	if mode := os.Getenv("ACPX_LIVE_MODE"); mode != "" {
		if _, err := h.Configure(t.Context(), s.SessionId, options, acpx.ModeSetting, mode); err != nil {
			t.Fatal(err)
		}
	}
	return s.SessionId
}

func (h *harness) run(t *testing.T, s acpv2.Submission) (v2.MessageId, acpv2.Result) {
	t.Helper()
	ctx, stop := context.WithTimeout(t.Context(), 2*time.Minute)
	defer stop()
	turn, err := h.Submit(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	r, err := turn.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("message %s: %+v", turn.MessageID(), r)
	return turn.MessageID(), r
}

func (h *harness) kinds(session v2.SessionId) (users int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, n := range h.updates {
		if n.SessionId == session && n.Update.UserMessage != nil {
			users++
		}
	}
	return users
}

// A prompt sent again with its key after the agent was restarted is not taken twice.
func TestRetryAfterRestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	h := open(t, acpx.Reply{})
	sid := h.session(t, dir)
	s := acpv2.NewSubmission(sid, v2.TextBlock("Reply with the single word OK. Do not use tools."))
	first, r := h.run(t, s)
	if r.State.StopReason != "end_turn" {
		t.Fatalf("%+v", r)
	}
	h.stop()

	h = open(t, acpx.Reply{})
	res, err := h.Resume(t.Context(), v2.ResumeSessionRequest{SessionId: sid, Cwd: v2.AbsolutePath(dir), ReplayFrom: acpv2.ReplayAll()})
	if err != nil || !res.Replayed {
		t.Fatalf("%+v %v", res, err)
	}
	s.Attempts = 1
	again, r := h.run(t, s)
	if again != first || !r.Earlier {
		t.Fatalf("taken twice: %s then %s, %+v", first, again, r)
	}
	if n := h.kinds(sid); n != 1 {
		t.Fatalf("%d user messages in the history", n)
	}
}

// An edit is asked about with its diff; declined, it is not made.
func TestDeclinedEdit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	h := open(t, acpx.Reply{Action: acpx.ActionDecline})
	sid := h.session(t, dir)
	_, r := h.run(t, acpv2.NewSubmission(sid, v2.TextBlock("Create the file note.txt here with the text hello, with your file writing tool. If that is refused, stop and say so.")))
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.asked) == 0 {
		t.Fatal("nothing asked")
	}
	q := h.asked[0]
	t.Logf("asked: %+v; ended: %+v", q, r)
	if len(q.Changes) == 0 || !strings.HasSuffix(q.Changes[0].Path, "note.txt") {
		t.Fatalf("no diff: %+v", q)
	}
	if _, err := os.Stat(filepath.Join(dir, "note.txt")); err == nil {
		t.Fatal("made though declined")
	}
}

// A subagent is a child of the session, with its own updates; when the work is over it is idle.
func TestSubagent(t *testing.T) {
	t.Parallel()
	h := open(t, acpx.Reply{Action: acpx.ActionDecline})
	sid := h.session(t, t.TempDir())
	h.run(t, acpv2.NewSubmission(sid, v2.TextBlock("Start one subagent whose whole task is to reply with the word OK without tools. Wait for it, then reply OK.")))
	// The subagent may go on in the background after the turn.
	ctx, stop := context.WithTimeout(t.Context(), time.Minute)
	defer stop()
	if err := h.WaitQuiet(ctx, sid); err != nil {
		t.Fatal(err)
	}
	kids := h.Subagents().Children(string(sid))
	t.Logf("children: %+v", kids)
	if len(kids) == 0 {
		t.Fatal("no child session")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	own := 0
	for _, n := range h.updates {
		if string(n.SessionId) == kids[0].SessionID {
			own++
		}
	}
	if own == 0 {
		t.Fatal("no updates of the child's own")
	}
	if kids[0].State.Activity != acpx.StateIdle {
		t.Fatalf("quiet, but the child is %+v", kids[0].State)
	}
}
