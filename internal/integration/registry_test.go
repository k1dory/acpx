//go:build registry

package integration

import (
	"context"
	"errors"
	"os"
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

// Agents of the public registry, downloaded at the snapshot's versions, are started and
// initialized. No account is needed and no prompt is sent. ACPX_REGISTRY_AGENTS names them; each
// download runs the package's code, so it is meant for CI.
func TestRegistryAgents(t *testing.T) {
	names := os.Getenv("ACPX_REGISTRY_AGENTS")
	if names == "" {
		t.Skip("ACPX_REGISTRY_AGENTS is not set")
	}
	for _, name := range strings.Split(names, ",") {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, ok := agents.Builtin().Find(name)
			if !ok {
				t.Fatal("not known")
			}
			l, err := a.Resolve(t.Context(), agents.Newest)
			if err != nil {
				t.Fatal(err)
			}
			ctx, stop := context.WithTimeout(context.Background(), 3*time.Minute)
			defer stop()
			run := func() *proc.Process {
				p, err := proc.Start(l, proc.Options{Dir: t.TempDir()})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					p.Stop(context.Background())
					if t.Failed() {
						t.Logf("the agent's log:\n%s", p.Log())
					}
				})
				return p
			}
			p := run()
			c, err := acpv2.Connect(ctx, p.Stdin, p.Stdout, acpv2.Options{Info: v2.Implementation{Name: "acpx-ci", Version: "1"}})
			if err == nil {
				t.Logf("ACP v2: %s %s", c.Agent().Info.Name, c.Agent().Info.Version)
				return
			}
			if !errors.Is(err, acpv2.ErrVersion1) {
				t.Fatal(err)
			}
			p = run()
			conn := acpx.Dial(&v1Client{t: t}, p.Stdin, p.Stdout)
			r, err := conn.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: 1, ClientCapabilities: acpx.ClientCapabilities()})
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("ACP v1: %+v", r.AgentInfo)
		})
	}
}
