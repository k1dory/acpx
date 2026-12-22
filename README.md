# acpx

A Go library for programs that drive coding agents over the
[Agent Client Protocol](https://agentclientprotocol.com): Claude Code, Codex, OpenCode, Gemini
CLI, Copilot and some fifty more. It speaks ACP v1 and v2 and gives both the same types.

It is a library and has nothing to do with the command line tool
[openclaw/acpx](https://github.com/openclaw/acpx).

```sh
go get github.com/k1dory/acpx
```

| Package | |
|---|---|
| `acpx` | Subagents, tool calls and their diffs, permissions and questions, session options: the same for both protocol versions. The ACP v1 client (`Dial`), on [coder/acp-go-sdk](https://github.com/coder/acp-go-sdk). |
| `acpv2` | The ACP v2 client (`Connect`): prompts with idempotency keys, an outbox, resuming. On [caelis-labs/acp-go-sdk](https://github.com/caelis-labs/acp-go-sdk). |
| `agents` | How each agent is started: a snapshot of the public ACP registry, agents that are not in it, and your own. |
| `proc` | Runs an agent as a child process and leaves nothing of it behind. |

ACP v2 is a preview: `acpv2` may change with it.

## A prompt over ACP v2

```go
agent, _ := agents.Builtin().Find("claude")
launch, err := agent.Resolve(false) // true: also run its npx/uvx package when it is not installed
p, err := proc.Start(launch, proc.Options{Dir: dir})
defer p.Stop(context.Background())

outbox, err := acpv2.NewDirOutbox(stateDir)
conn, err := acpv2.Connect(ctx, p.Stdin, p.Stdout, acpv2.Options{
	Info:   v2.Implementation{Name: "my-client", Version: "1.0.0"},
	Outbox: outbox,
	Handler: acpv2.Handler{
		Update: func(ctx context.Context, n v2.UpdateSessionNotification) { /* show it */ },
		Ask:    func(ctx context.Context, r acpx.Request) (acpx.Reply, error) { return askPerson(ctx, r) },
	},
})
// errors.Is(err, acpv2.ErrVersion1): start the agent again and use acpx.Dial.

s, err := conn.NewSession(ctx, v2.NewSessionRequest{Cwd: v2.AbsolutePath(dir)})
turn, err := conn.Submit(ctx, acpv2.NewSubmission(s.SessionId, v2.TextBlock("Fix the failing test")))
result, err := turn.Wait(ctx)
```

[`examples/ask`](examples/ask/main.go) is a whole client for both versions:

```sh
go run ./examples/ask -list
go run ./examples/ask -agent codex "what does this repository do?"
```

## Prompts that are not run twice

`NewSubmission` gives a prompt its idempotency key. When `Submit` fails, `SubmitError.Delivery`
says what is known:

| Delivery | | What to do |
|---|---|---|
| `NotSent` | Nothing was written to the agent. | Submit it again. |
| `Rejected` | The agent answered with an error. | Do not repeat it as it is. |
| `Unknown` | It was sent and no answer came. | Connect, `Resume` the session, submit the same `Submission`. |

With an `Outbox` the submission is on disk before it is sent and until the agent has it, so it
also survives a crash of the client: `Outbox.List` gives what is left. Nothing is sent again on
its own. `Result.Earlier` says that the agent had done the work on an earlier attempt.

The guarantee is the agent's: it need not keep a message it handles by itself, such as a slash
command, once the connection is lost.

## Subagents

`conn.Subagents()` is the tree of child sessions: `Children`, `Descendants`, `Root`, and for each
its title, state, directories and whether it takes a cancel. A child's updates and permission
requests come under its own session id (`Request.SessionID`). The protocol lets a client send a
child only `session/cancel`, and only while the child takes it; both connections refuse the rest
with `ErrChildSession`. Updates replayed by a load or resume do not make a child look alive.

An ACP v1 agent sends subagents to a client that declares them: use `acpx.ClientCapabilities()`.
In v2, `conn.WaitQuiet` also waits for subagents that go on after the turn.

## Diffs and permissions

A permission request may name a tool call and nothing else, its diff having come in an update
before. `Request.Changes` has the files with their operation (add, modify, delete, move, copy)
in either case; v1 gives the texts before and after, v2 one patch in Git's format
(`Request.Patch`). A `Reply` with `decline` picks the agent's *reject once*, so the agent goes on
without the operation; `cancel` picks nothing. `Pending` holds the requests while the answer is
on its way.

## Agents

```go
agents.Builtin().All()                               // 57 on macOS
launch.In("docker", "exec", "-i", box)               // in a container, a pod, a sandbox
launch.Shell()                                       // one quoted line, for ssh
registry.Add(agents.Agent{ID: "mine", Name: "Mine", Installed: agents.Launch{Args: []string{"mine", "acp"}}})
agents.Fetch(ctx, http.DefaultClient, agents.RegistryURL) // the registry as it is today
```

`Resolve` takes the installed agent. It downloads and runs a package only when told to, at the
version of the registry in use, and never downloads binaries.

Checked with the agents themselves on 2026-12-22: claude-agent-acp 0.109.0 (v2: a prompt, a
retry after a restart, a declined edit, a subagent; v1: a declined edit, a subagent), codex-acp 2.5.0 (v2: a prompt; v1: connecting), OpenCode 2.6.0 (v1: connecting). The commands of the others come
from the registry and their documentation and were not run.

codex-acp brings a Codex of its own, which may be older than the one installed and not know a
newer model ("not supported when using Codex with a ChatGPT account"). Update the adapter, or
set `CODEX_PATH` to the installed `codex` in its environment.

## Development

```sh
go vet ./... && go test -race ./... # with integration tests against a small agent process
# agents of the registry, downloaded and initialized; no account needed (CI does this)
ACPX_REGISTRY_AGENTS=claude,codex go test -tags registry -v ./internal/integration
# with an installed agent and its account; a few short prompts
ACPX_LIVE_AGENT=claude ACPX_LIVE_MODEL=haiku ACPX_LIVE_MODE=default go test -tags live -v ./internal/live
```

Changes between versions are in [CHANGELOG.md](CHANGELOG.md). Apache-2.0.
