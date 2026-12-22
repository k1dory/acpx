package agents

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// Every agent known here can be started some way, and its names lead to it alone.
func TestBuiltin(t *testing.T) {
	r := Builtin()
	all := r.All()
	if len(all) < 40 {
		t.Fatalf("%d agents", len(all))
	}
	owner := map[string]string{}
	for _, a := range all {
		if a.Name == "" || len(a.Installed.Args) == 0 && a.Package == nil {
			t.Errorf("%s: %+v", a.ID, a)
		}
		if len(a.Installed.Args) > 0 && strings.ContainsAny(a.Installed.Args[0], `/\`) {
			t.Errorf("%s: %q is not a command name", a.ID, a.Installed.Args[0])
		}
		if a.Package != nil {
			// A package run without its version would run whatever is the latest.
			if i := strings.LastIndex(a.Package.Spec, "@"); i <= 0 && !strings.Contains(a.Package.Spec, "==") {
				t.Errorf("%s: package %s has no version", a.ID, a.Package.Spec)
			}
		}
		for _, n := range append([]string{a.ID}, a.Aliases...) {
			if o := owner[strings.ToLower(n)]; o != "" {
				t.Errorf("%s names both %s and %s", n, o, a.ID)
			}
			owner[strings.ToLower(n)] = a.ID
			if got, ok := r.Find(n); !ok || got.ID != a.ID {
				t.Errorf("Find(%s) = %s", n, got.ID)
			}
		}
	}
	for name, want := range map[string]string{
		"Claude":   "claude-agent-acp",
		"codex":    "codex-acp",
		"gemini":   "gemini --acp",
		"copilot":  "copilot --acp",
		"hermes":   "hermes acp",
		"openclaw": "openclaw acp",
		"trae":     "traecli acp serve",
	} {
		if a, _ := r.Find(name); strings.Join(a.Installed.Args, " ") != want {
			t.Errorf("%s: %v", name, a.Installed.Args)
		}
	}
	if _, ok := r.Find("nothing"); ok {
		t.Error("found nothing")
	}
}

// Every name the command table has is in the registry: a rename there is noticed.
func TestKnownMatchesRegistry(t *testing.T) {
	r := Builtin()
	for _, id := range []string{"claude-acp", "codex-acp", "github-copilot-cli", "factory-droid", "qwen-code", "pi-acp", "poolside", "kilo"} {
		if a, ok := r.Find(id); !ok || len(a.Aliases) == 0 {
			t.Errorf("%s: %+v", id, a)
		}
	}
}

func fakeCommands(t *testing.T, names ...string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts")
	}
	dir := t.TempDir()
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	return dir
}

// The installed agent comes first; a package is run only when that was allowed.
func TestResolve(t *testing.T) {
	a := Agent{ID: "x", Name: "X", Installed: Launch{Args: []string{"xcli", "acp"}, Env: map[string]string{"X": "1"}},
		Package: &Package{Runner: "npx", Spec: "x@1.0.0", Args: []string{"acp"}, Env: map[string]string{"P": "1"}}}
	dir := fakeCommands(t, "npx")
	_, err := a.Resolve(false)
	var missing *NotInstalledError
	if !errors.As(err, &missing) || !slices.Equal(missing.Missing, []string{"xcli"}) || !strings.Contains(err.Error(), "x@1.0.0") {
		t.Fatalf("not installed: %v", err)
	}
	l, err := a.Resolve(true)
	if err != nil || !slices.Equal(l.Args, []string{filepath.Join(dir, "npx"), "-y", "x@1.0.0", "acp"}) || l.Env["P"] != "1" {
		t.Fatalf("package: %+v %v", l, err)
	}
	dir = fakeCommands(t, "npx", "xcli")
	if l, err = a.Resolve(true); err != nil || !slices.Equal(l.Args, []string{filepath.Join(dir, "xcli"), "acp"}) || l.Env["X"] != "1" {
		t.Fatalf("installed: %+v %v", l, err)
	}
	a.Needs = []string{"engine"}
	if _, err = a.Resolve(true); !errors.As(err, &missing) || !slices.Equal(missing.Missing, []string{"engine"}) {
		t.Fatalf("needs: %v", err)
	}
}

func TestLaunchElsewhere(t *testing.T) {
	l := Launch{Args: []string{"agent", "it's"}, Env: map[string]string{"B": "2 3", "A": "1"}}
	in := l.In("docker", "exec", "-i", "box")
	if !slices.Equal(in.Args, []string{"docker", "exec", "-i", "box", "env", "A=1", "B=2 3", "agent", "it's"}) || in.Env != nil {
		t.Fatalf("in: %+v", in)
	}
	if s := l.Shell(); s != `'env' 'A=1' 'B=2 3' 'agent' 'it'\''s'` {
		t.Fatalf("shell: %s", s)
	}
	if !reflect.DeepEqual(Launch{Args: []string{"a"}}.In("x").Args, []string{"x", "a"}) {
		t.Fatal("no env")
	}
}

func TestAddAndFetch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			_, _ = w.Write([]byte(`{"agents":[{"id":"new","name":"New","version":"2","distribution":{"uvx":{"package":"new@2","args":["acp"]}}},{"id":"elsewhere","name":"E","distribution":{"binary":{"plan9-mips":{"cmd":"./e"}}}}]}`))
		case "/bad":
			_, _ = w.Write([]byte(`<html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	r, err := Fetch(context.Background(), srv.Client(), srv.URL+"/ok")
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := r.Find("new"); !ok || a.Package.Launch().Args[0] != "uvx" || len(a.Installed.Args) != 0 {
		t.Fatalf("new: %+v", a)
	}
	if _, ok := r.Find("elsewhere"); ok {
		t.Fatal("an agent with nothing for this platform")
	}
	if _, ok := r.Find("hermes"); !ok {
		t.Fatal("no additions")
	}
	for _, p := range []string{"/bad", "/none"} {
		if _, err := Fetch(context.Background(), srv.Client(), srv.URL+p); err == nil {
			t.Errorf("%s: no error", p)
		}
	}
	if err := r.Add(Agent{ID: "NEW", Name: "Mine", Installed: Launch{Args: []string{"mine"}}}); err != nil {
		t.Fatal(err)
	}
	if a, _ := r.Find("new"); a.Name != "Mine" {
		t.Fatalf("not replaced: %+v", a)
	}
	if r.Add(Agent{ID: "x"}) == nil {
		t.Fatal("an agent with no way to start it")
	}
}
