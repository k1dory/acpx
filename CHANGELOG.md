# Changelog

## v0.5.0

New: ACP v2 (`acpv2`), subagents, tool calls with their diffs, boolean options, `agents`, `proc`.
ACP v1 now uses coder/acp-go-sdk v0.20.0, which types what acpx read off the wire before.

Moving from v0.4:

| v0.4 | v0.5 |
|---|---|
| `Dial(client, in, out, WireOptions{…})` | `Dial(client, in, out)`; declare `ClientCapabilities()` in `Initialize` |
| `NewWire`, `Wire.Classify`, `ExtraUpdate`, `KindOf` | gone: `SessionUpdate` has `Notice`, `CompactionUpdate` and the rest |
| `Wire.SystemPrompt()`, `Wire.Steering()` | `Conn.TakesSystemPrompt()`, `Conn.CanSteer()` |
| `SessionMeta(meta, prompt)` | the request's `SystemPrompt: SystemPrompt(prompt)`, and `Meta` for the rest |
| `PromptBlocks` left out a relative path | it is an error |
| `Setting.Match` over the SDK's options | over `[]ConfigValue` |
| `PermissionRequest(p)` | still there; `Conn.PermissionRequest(p)` also knows the call's updates |

Changed behaviour:

- An agent that sends updates faster than the client handles them waits for the client. The SDKs
  close the connection at 1024 updates not handled yet. `Conn.Close` ends a connection whose
  client does not return from an update.
- A permission declined with `ActionDecline` picks the agent's `reject_once` option. It used to
  answer `cancelled`, which an agent may take for the end of the turn.
- `CheckContent` also checks a form's limits: length, pattern, format, range, number of choices.
- `Initialize` fails when the agent answers with another protocol version.
