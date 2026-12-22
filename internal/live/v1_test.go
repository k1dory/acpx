//go:build live

package live

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/k1dory/acpx"
	"github.com/k1dory/acpx/agents"
	"github.com/k1dory/acpx/proc"
)

type v1Client struct {
	acp.Client
	conn  chan *acpx.Conn
	asked chan acpx.Request
}

func (c *v1Client) SessionUpdate(context.Context, acp.SessionNotification) error { return nil }

func (c *v1Client) RequestPermission(_ context.Context, p acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	conn := <-c.conn
	c.conn <- conn
	r := conn.PermissionRequest(p)
	c.asked <- r
	resp, _, err := acpx.PermissionResponse(r, acpx.Reply{Action: acpx.ActionDecline})
	return resp, err
}

// The same over ACP v1: a declined edit with its diff, and a subagent.
func TestV1(t *testing.T) {
	t.Parallel()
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
	t.Cleanup(func() {
		p.Stop(context.Background())
		if t.Failed() {
			t.Logf("the agent's log:\n%s", p.Log())
		}
	})
	ctx, stop := context.WithTimeout(t.Context(), 90*time.Second)
	defer stop()
	client := &v1Client{conn: make(chan *acpx.Conn, 1), asked: make(chan acpx.Request, 16)}
	conn := acpx.Dial(client, p.Stdin, p.Stdout)
	client.conn <- conn
	if _, err := conn.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1, ClientCapabilities: acpx.ClientCapabilities()}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	s, err := conn.NewSession(ctx, acp.NewSessionRequest{Cwd: dir, McpServers: []acp.McpServer{}})
	if err != nil {
		t.Fatal(err)
	}
	st := acpx.SessionState{Modes: s.Modes, Options: s.ConfigOptions}
	for _, c := range []struct {
		setting acpx.Setting
		want    string
	}{{acpx.ModelSetting, os.Getenv("ACPX_LIVE_MODEL")}, {acpx.ModeSetting, os.Getenv("ACPX_LIVE_MODE")}} {
		if st, err = acpx.Configure(ctx, conn, s.SessionId, st, c.setting, c.want); err != nil {
			t.Fatal(err)
		}
	}
	prompt := func(text string) {
		t.Helper()
		r, err := conn.Prompt(ctx, acp.PromptRequest{SessionId: s.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock(text)}})
		if err != nil || r.StopReason != acp.StopReasonEndTurn {
			t.Fatalf("%+v %v", r, err)
		}
	}
	prompt("Create the file note.txt here with the text hello, with your file writing tool. If that is refused, stop and say so.")
	select {
	case r := <-client.asked:
		if len(r.Changes) == 0 || !strings.HasSuffix(r.Changes[0].Path, "note.txt") || r.Changes[0].NewText == nil {
			t.Fatalf("no diff: %+v", r)
		}
	default:
		t.Fatal("nothing asked")
	}
	if _, err := os.Stat(filepath.Join(dir, "note.txt")); err == nil {
		t.Fatal("made though declined")
	}
	prompt("Start one subagent whose whole task is to reply with the word OK without tools. Wait for it, then reply OK.")
	kids := conn.Subagents().Children(string(s.SessionId))
	t.Logf("children: %+v", kids)
	if len(kids) == 0 {
		t.Fatal("no child session")
	}
}
