// Package agents knows how the coding agents and harnesses that speak ACP over stdio are
// started: those of the public ACP registry, more that are not in it, and an application's own.
package agents

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os/exec"
	"path"
	"runtime"
	"slices"
	"strings"
)

// RegistryURL is the public ACP registry (github.com/agentclientprotocol/registry).
const RegistryURL = "https://cdn.agentclientprotocol.com/registry/v1/latest/registry.json"

//go:embed registry.json
var snapshot []byte

// known is what the registry does not say: the command an agent's package installs, other names
// for it, what else it needs; and the agents that are not in the registry.
//
//go:embed known.json
var known []byte

// Launch is a command that starts an agent, speaking ACP on its stdin and stdout.
type Launch struct {
	Args []string          // the program and its arguments
	Env  map[string]string // what the agent needs set, for one it is not set for already
}

// Environ is Env as KEY=value, sorted.
func (l Launch) Environ() []string {
	var out []string
	for _, k := range slices.Sorted(maps.Keys(l.Env)) {
		out = append(out, k+"="+l.Env[k])
	}
	return out
}

// In is the launch run by another command, which passes stdin and stdout on: a container
// ("docker", "exec", "-i", name; "kubectl", "exec", "-i", pod, "--"), a sandbox. The agent's
// environment is set on the inner side, with env(1).
func (l Launch) In(prefix ...string) Launch {
	args := slices.Clone(prefix)
	if len(l.Env) > 0 {
		args = append(append(args, "env"), l.Environ()...)
	}
	return Launch{Args: append(args, l.Args...)}
}

// Shell is the launch as one line for a POSIX shell, quoted: what ssh takes
// (Launch{Args: []string{"ssh", host, l.Shell()}}).
func (l Launch) Shell() string {
	var out []string
	for _, a := range l.In().Args {
		out = append(out, "'"+strings.ReplaceAll(a, "'", `'\''`)+"'")
	}
	return strings.Join(out, " ")
}

// Package is an agent as a package its runner downloads and runs.
type Package struct {
	Runner string // npx or uvx
	Spec   string // the package with its version
	Args   []string
	Env    map[string]string
}

// Agent is a program that speaks ACP.
type Agent struct {
	ID      string // the registry's, or the application's
	Name    string
	Aliases []string // other names Find takes
	Version string   // the registry's latest; an installed one may be another
	// Installed starts the agent once it is installed; no Args when its command is not known.
	Installed Launch
	Package   *Package // nil: it has none
	Needs     []string // commands it runs itself, to be installed with it
}

// Launch is how the package is run. It downloads and executes the package's code.
func (p Package) Launch() Launch {
	args := []string{p.Runner}
	if p.Runner == "npx" {
		args = append(args, "-y")
	}
	return Launch{Args: append(append(args, p.Spec), p.Args...), Env: p.Env}
}

// NotInstalledError: an agent cannot be started on this machine.
type NotInstalledError struct {
	Agent   Agent
	Missing []string // the commands not found
}

func (e *NotInstalledError) Error() string {
	msg := fmt.Sprintf("agents: %s is not installed (%s not found)", e.Agent.Name, strings.Join(e.Missing, ", "))
	if e.Agent.Package != nil {
		msg += fmt.Sprintf("; its package is %s", e.Agent.Package.Spec)
	}
	return msg
}

// Resolve is the launch that works on this machine: the installed agent, else, only when
// download is set, its package at the registry's version. Otherwise the error is a
// *NotInstalledError. For another machine or a container take Installed or Package themselves.
func (a Agent) Resolve(download bool) (Launch, error) {
	var missing []string
	for _, c := range a.Needs {
		if _, err := exec.LookPath(c); err != nil {
			missing = append(missing, c)
		}
	}
	if len(missing) > 0 {
		return Launch{}, &NotInstalledError{Agent: a, Missing: missing}
	}
	if len(a.Installed.Args) > 0 {
		file, err := exec.LookPath(a.Installed.Args[0])
		if err == nil {
			return Launch{Args: append([]string{file}, a.Installed.Args[1:]...), Env: a.Installed.Env}, nil
		}
		missing = append(missing, a.Installed.Args[0])
	}
	if a.Package != nil && download {
		l := a.Package.Launch()
		file, err := exec.LookPath(l.Args[0])
		if err == nil {
			l.Args[0] = file
			return l, nil
		}
		missing = append(missing, l.Args[0])
	}
	return Launch{}, &NotInstalledError{Agent: a, Missing: missing}
}

// Registry is a set of agents. It is not to be changed while it is used elsewhere.
type Registry struct{ agents []Agent }

// Builtin is the agents known when this package was released: a snapshot of the public registry,
// and more.
func Builtin() *Registry {
	r, err := Parse(bytes.NewReader(snapshot))
	if err != nil {
		panic(err) // embedded and tested
	}
	return r
}

// All is every agent, sorted by ID.
func (r *Registry) All() []Agent {
	return slices.SortedFunc(slices.Values(r.agents), func(a, b Agent) int { return strings.Compare(a.ID, b.ID) })
}

// Find is an agent by its ID, or else by an alias; case does not matter.
func (r *Registry) Find(name string) (Agent, bool) {
	for _, a := range r.agents {
		if strings.EqualFold(a.ID, name) {
			return a, true
		}
	}
	for _, a := range r.agents {
		if slices.ContainsFunc(a.Aliases, func(s string) bool { return strings.EqualFold(s, name) }) {
			return a, true
		}
	}
	return Agent{}, false
}

// Add adds an agent, in place of the one with its ID.
func (r *Registry) Add(a Agent) error {
	if a.ID == "" || len(a.Installed.Args) == 0 && a.Package == nil {
		return errors.New("agents: an agent needs an ID and a command or a package")
	}
	r.agents = append(slices.DeleteFunc(r.agents, func(o Agent) bool { return strings.EqualFold(o.ID, a.ID) }), a)
	return nil
}

// Fetch is the public registry as it is now, with what Builtin adds to it. It says which code is
// downloaded and run (Resolve): an application that needs that to stay what it was tested with
// uses Builtin.
func Fetch(ctx context.Context, client *http.Client, url string) (*Registry, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("agents: %s: %s", url, resp.Status)
	}
	const limit = 8 << 20
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if len(b) > limit {
		return nil, fmt.Errorf("agents: %s: more than %d bytes", url, limit)
	}
	return Parse(bytes.NewReader(b))
}

type wirePackage struct {
	Package string            `json:"package"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
}

type extra struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Command string   `json:"command"`
	Args    []string `json:"args"`
	Aliases []string `json:"aliases"`
	Needs   []string `json:"needs"`
}

// Parse reads a registry in the public one's format, and adds what Builtin does.
func Parse(in io.Reader) (*Registry, error) {
	var w struct {
		Agents []struct {
			ID           string `json:"id"`
			Name         string `json:"name"`
			Version      string `json:"version"`
			Distribution struct {
				Npx    *wirePackage `json:"npx"`
				Uvx    *wirePackage `json:"uvx"`
				Binary map[string]struct {
					Cmd  string            `json:"cmd"`
					Args []string          `json:"args"`
					Env  map[string]string `json:"env"`
				} `json:"binary"`
			} `json:"distribution"`
		} `json:"agents"`
	}
	if err := json.NewDecoder(in).Decode(&w); err != nil {
		return nil, fmt.Errorf("agents: registry: %w", err)
	}
	var k struct {
		Registry map[string]extra `json:"registry"`
		More     []extra          `json:"more"`
	}
	if err := json.Unmarshal(known, &k); err != nil {
		return nil, err
	}
	r := &Registry{}
	for _, e := range w.Agents {
		x, d := k.Registry[e.ID], e.Distribution
		a := Agent{ID: e.ID, Name: e.Name, Version: e.Version, Aliases: x.Aliases, Needs: x.Needs}
		command := x.Command
		if b, ok := d.Binary[platform()]; ok {
			if command == "" {
				command = strings.TrimSuffix(path.Base(strings.ReplaceAll(b.Cmd, `\`, "/")), ".exe")
			}
			a.Installed = Launch{Args: append([]string{command}, b.Args...), Env: b.Env}
		}
		for runner, p := range map[string]*wirePackage{"uvx": d.Uvx, "npx": d.Npx} {
			if p == nil {
				continue
			}
			a.Package = &Package{Runner: runner, Spec: p.Package, Args: p.Args, Env: p.Env}
			if command != "" {
				a.Installed = Launch{Args: append([]string{command}, p.Args...), Env: p.Env}
			}
		}
		if a.ID == "" || a.Package == nil && len(a.Installed.Args) == 0 {
			continue // nothing for this platform
		}
		r.agents = append(r.agents, a)
	}
	for _, e := range k.More {
		if _, ok := r.Find(e.ID); !ok {
			r.agents = append(r.agents, Agent{ID: e.ID, Name: e.Name, Aliases: e.Aliases, Needs: e.Needs,
				Installed: Launch{Args: append([]string{e.Command}, e.Args...)}})
		}
	}
	return r, nil
}

// platform is this machine in the registry's terms.
func platform() string {
	arch := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]
	return runtime.GOOS + "-" + arch
}
