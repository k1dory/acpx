// Package acpx is a client for coding agents that speak the Agent Client Protocol
// (https://agentclientprotocol.com): what a program that drives such agents needs beyond the
// messages themselves. It is a library; the command line tool openclaw/acpx is another project.
//
// This package has the parts that do not depend on the protocol's version, and the client for
// ACP v1 on top of github.com/coder/acp-go-sdk:
//
//   - Conn (Dial): the SDK's connection that also keeps the session's subagents and tool calls,
//     and steers a turn in progress.
//   - Subagents: the tree of child sessions, what each is doing, and which requests it takes.
//   - ToolCalls and Change: the files a tool call changes, put together from its updates.
//   - Request, Reply and Pending: what an agent asks a person, for a client whose person is
//     elsewhere.
//   - Configure: a session's mode, model, reasoning level and switches, by category.
//
// Package acpv2 is the client for ACP v2, package agents knows how to start the agents, package
// proc runs one.
package acpx
