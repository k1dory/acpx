// Command ask gives a coding agent one prompt and shows what it does: over ACP v2 when the agent
// speaks it, else over v1. Permissions are asked on the terminal.
//
//	go run ./examples/ask -agent codex "what does this repository do?"
//	go run ./examples/ask -agent claude            # no prompt: say what the agent can do
//	go run ./examples/ask -list
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"

	v2 "github.com/caelis-labs/acp-go-sdk/experimental/v2"
	acp "github.com/coder/acp-go-sdk"

	"github.com/k1dory/acpx"
	"github.com/k1dory/acpx/acpv2"
	"github.com/k1dory/acpx/agents"
	"github.com/k1dory/acpx/proc"
)

func main() {
	name := flag.String("agent", "codex", "the agent's id or alias")
	installed := flag.Bool("installed", false, "run only what is installed, download nothing")
	list := flag.Bool("list", false, "list the agents known")
	only1 := flag.Bool("v1", false, "do not try ACP v2")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if *list {
		for _, a := range agents.Builtin().All() {
			state := "installed"
			if _, err := a.Resolve(ctx, agents.Installed); err != nil {
				state = "-"
			}
			fmt.Printf("%-20s %-10s %s\n", a.ID, state, strings.Join(a.Aliases, ", "))
		}
		return
	}
	if err := run(ctx, *name, strings.Join(flag.Args(), " "), *installed, *only1); err != nil {
		fmt.Fprintln(os.Stderr, "ask:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, name, prompt string, installed, only1 bool) error {
	registry, source := agents.Builtin(), agents.Installed
	if !installed {
		var err error
		if registry, err = agents.Latest(ctx); err != nil {
			fmt.Fprintln(os.Stderr, "the registry of this build is used:", err)
		}
		source = agents.Newest
	}
	agent, ok := registry.Find(name)
	if !ok {
		return fmt.Errorf("no agent %q (see -list)", name)
	}
	launch, err := agent.Resolve(ctx, source)
	if err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, strings.Join(append(launch.Environ(), launch.Args...), " "))
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	if !only1 {
		err := with(launch, dir, func(p *proc.Process) error { return askV2(ctx, p, dir, prompt) })
		if !errors.Is(err, acpv2.ErrVersion1) {
			return err
		}
	}
	// A v1 agent is started anew: the v2 initialize told it nothing of the client.
	return with(launch, dir, func(p *proc.Process) error { return askV1(ctx, p, dir, prompt) })
}

func with(l agents.Launch, dir string, f func(*proc.Process) error) error {
	p, err := proc.Start(l, proc.Options{Dir: dir})
	if err != nil {
		return err
	}
	err = f(p)
	p.Stop(context.Background())
	if err != nil && !errors.Is(err, acpv2.ErrVersion1) && p.Log() != "" {
		err = fmt.Errorf("%w\nthe agent's log:\n%s", err, p.Log())
	}
	return err
}

func askV2(ctx context.Context, p *proc.Process, dir, prompt string) error {
	initCtx, stop := context.WithTimeout(ctx, 2*time.Minute)
	defer stop()
	conn, err := acpv2.Connect(initCtx, p.Stdin, p.Stdout, acpv2.Options{
		Info: v2.Implementation{Name: "acpx-ask", Version: "0.5.0"},
		Handler: acpv2.Handler{
			Update: func(_ context.Context, n v2.UpdateSessionNotification) { show(string(n.SessionId), n.Update) },
			Ask:    func(ctx context.Context, r acpx.Request) (acpx.Reply, error) { return answer(ctx, r) },
		}})
	if err != nil {
		return err
	}
	defer conn.Close()
	if prompt == "" {
		return describe("ACP v2", conn.Agent())
	}
	s, err := conn.NewSession(ctx, v2.NewSessionRequest{Cwd: v2.AbsolutePath(dir)})
	if err != nil {
		return err
	}
	turn, err := conn.Submit(ctx, acpv2.NewSubmission(s.SessionId, v2.TextBlock(prompt)))
	if err != nil {
		return err
	}
	res, err := turn.Wait(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("\n[%s]\n", res.State.StopReason)
	if res.State.Error != nil {
		return res.State.Error
	}
	return nil
}

// client is a v1 client that shows updates and asks on the terminal.
type client struct {
	acp.Client // the file system and terminals: not declared, so not called
	conn       chan *acpx.Conn
}

func (c *client) SessionUpdate(_ context.Context, n acp.SessionNotification) error {
	show(string(n.SessionId), n.Update)
	return nil
}

func (c *client) RequestPermission(ctx context.Context, p acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	conn := <-c.conn
	c.conn <- conn
	r := conn.PermissionRequest(p)
	reply, err := answer(ctx, r)
	if err != nil {
		reply = acpx.Reply{Action: acpx.ActionCancel}
	}
	resp, _, err := acpx.PermissionResponse(r, reply)
	return resp, err
}

func askV1(ctx context.Context, p *proc.Process, dir, prompt string) error {
	c := &client{conn: make(chan *acpx.Conn, 1)}
	conn := acpx.Dial(c, p.Stdin, p.Stdout)
	defer conn.Close()
	c.conn <- conn
	initCtx, stop := context.WithTimeout(ctx, 2*time.Minute)
	defer stop()
	init, err := conn.Initialize(initCtx, acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber, ClientCapabilities: acpx.ClientCapabilities()})
	if err != nil {
		return err
	}
	if prompt == "" {
		return describe("ACP v1", init)
	}
	s, err := conn.NewSession(ctx, acp.NewSessionRequest{Cwd: dir, McpServers: []acp.McpServer{}})
	if err != nil {
		return err
	}
	r, err := conn.Prompt(ctx, acp.PromptRequest{SessionId: s.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock(prompt)}})
	if err != nil {
		return err
	}
	fmt.Printf("\n[%s]\n", r.StopReason)
	return nil
}

func describe(version string, agent any) error {
	b, err := json.MarshalIndent(agent, "", "  ")
	fmt.Printf("%s\n%s\n", version, b)
	return err
}

// show prints the text of messages, and the kind of every other update.
func show(session string, update any) {
	b, err := json.Marshal(update)
	if err != nil {
		return
	}
	var u struct {
		Kind    string          `json:"sessionUpdate"`
		Title   string          `json:"title"`
		State   json.RawMessage `json:"state"`
		Content json.RawMessage `json:"content"`
	}
	_ = json.Unmarshal(b, &u)
	var text struct{ Text string }
	if u.Kind == "agent_message_chunk" && json.Unmarshal(u.Content, &text) == nil {
		fmt.Print(text.Text)
		return
	}
	fmt.Fprintf(os.Stderr, "\n· %s %s %s %s", session, u.Kind, u.Title, u.State)
}

func answer(_ context.Context, r acpx.Request) (acpx.Reply, error) {
	fmt.Printf("\n%s %s\n%s\n", r.Title, r.Message, r.Command)
	for _, c := range r.Changes {
		fmt.Printf("  %s %s %s\n", c.Operation, c.OldPath, c.Path)
	}
	fmt.Print(r.Patch)
	if r.Kind != acpx.RequestPermission {
		return acpx.Reply{Action: acpx.ActionDecline}, nil
	}
	for i, o := range r.Options {
		fmt.Printf("  %d. %s\n", i+1, o.Name)
	}
	fmt.Print("which? ")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		return acpx.Reply{}, err
	}
	i, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || i < 1 || i > len(r.Options) {
		return acpx.Reply{Action: acpx.ActionDecline}, nil
	}
	return acpx.Reply{OptionID: r.Options[i-1].ID}, nil
}
