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

func write(t *testing.T, file, text string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
}

// Nothing is downloaded with Installed; Newest takes the package when there is no agent, or an
// older one.
func TestResolve(t *testing.T) {
	ctx := context.Background()
	a := Agent{ID: "x", Name: "X", Installed: Launch{Args: []string{"xcli", "acp"}, Env: map[string]string{"X": "1"}},
		Version: "2.10.0", Package: &Package{Runner: "npx", Spec: "@x/cli@2.10.0", Args: []string{"acp"}, Env: map[string]string{"P": "1"}}}
	dir := fakeCommands(t, "npx")
	_, err := a.Resolve(ctx, Installed)
	var missing *NotInstalledError
	if !errors.As(err, &missing) || !slices.Equal(missing.Missing, []string{"xcli"}) || !strings.Contains(err.Error(), "@x/cli@2.10.0") {
		t.Fatalf("not installed: %v", err)
	}
	isPackage := func(l Launch, err error) bool {
		return err == nil && slices.Equal(l.Args, []string{filepath.Join(dir, "npx"), "-y", "@x/cli@2.10.0", "acp"}) && l.Env["P"] == "1"
	}
	isInstalled := func(l Launch, err error) bool {
		return err == nil && slices.Equal(l.Args, []string{filepath.Join(dir, "xcli"), "acp"}) && l.Env["X"] == "1"
	}
	if l, err := a.Resolve(ctx, Newest); !isPackage(l, err) {
		t.Fatalf("package: %+v %v", l, err)
	}

	// As npm installs it: a link into the package.
	pkg := filepath.Join(t.TempDir(), "node_modules", "@x", "cli")
	write(t, filepath.Join(pkg, "dist", "index.js"), "#!/bin/sh\n", 0o755)
	if err := os.Symlink(filepath.Join(pkg, "dist", "index.js"), filepath.Join(dir, "xcli")); err != nil {
		t.Fatal(err)
	}
	for version, newest := range map[string]func(Launch, error) bool{"2.9.1": isPackage, "2.10.0": isInstalled, "2.11.0": isInstalled, "": isInstalled} {
		write(t, filepath.Join(pkg, "package.json"), `{"name":"@x/cli","version":"`+version+`"}`, 0o644)
		if l, err := a.Resolve(ctx, Newest); !newest(l, err) {
			t.Errorf("newest with %q installed: %+v %v", version, l, err)
		}
		if l, err := a.Resolve(ctx, Installed); !isInstalled(l, err) {
			t.Errorf("installed %q: %+v %v", version, l, err)
		}
	}
	// An older one is better than none when there is no npx.
	write(t, filepath.Join(pkg, "package.json"), `{"name":"@x/cli","version":"1.0.0"}`, 0o644)
	if err := os.Remove(filepath.Join(dir, "npx")); err != nil {
		t.Fatal(err)
	}
	if l, err := a.Resolve(ctx, Newest); !isInstalled(l, err) {
		t.Fatalf("without npx: %+v %v", l, err)
	}
	a.Needs = []string{"engine"}
	if _, err = a.Resolve(ctx, Newest); !errors.As(err, &missing) || !slices.Equal(missing.Missing, []string{"engine"}) {
		t.Fatalf("needs: %v", err)
	}
}

// An installed adapter runs the CLI installed by itself when that is newer than the one the
// adapter brings, unless the environment names one.
func TestEngine(t *testing.T) {
	ctx := context.Background()
	a, _ := Builtin().Find("codex")
	if a.Engine == nil {
		t.Fatal("no engine")
	}
	dir := fakeCommands(t)
	t.Setenv("CODEX_PATH", "")
	pkg := filepath.Join(t.TempDir(), "node_modules", "@agentclientprotocol", "codex-acp")
	write(t, filepath.Join(pkg, "dist", "index.js"), "#!/bin/sh\n", 0o755)
	write(t, filepath.Join(pkg, "package.json"), `{"name":"@agentclientprotocol/codex-acp","version":"2.5.0"}`, 0o644)
	if err := os.Symlink(filepath.Join(pkg, "dist", "index.js"), filepath.Join(dir, "codex-acp")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "codex"), "#!/bin/sh\necho codex-cli 0.179.0\n", 0o755)
	brings := func(at, version string) {
		write(t, filepath.Join(at, "@openai", "codex", "package.json"), `{"name":"@openai/codex","version":"`+version+`"}`, 0o644)
	}
	path := func() string {
		t.Helper()
		l, err := a.Resolve(ctx, Installed)
		if err != nil {
			t.Fatal(err)
		}
		return l.Env["CODEX_PATH"]
	}
	if p := path(); p != "" {
		t.Fatalf("with nothing to compare: %q", p)
	}
	brings(filepath.Dir(filepath.Dir(pkg)), "0.165.0") // beside the adapter
	if p := path(); p != filepath.Join(dir, "codex") {
		t.Fatalf("older one brought: %q", p)
	}
	brings(filepath.Join(pkg, "node_modules"), "0.180.0") // the adapter's own comes first
	if p := path(); p != "" {
		t.Fatalf("newer one brought: %q", p)
	}
	brings(filepath.Join(pkg, "node_modules"), "0.165.0")
	t.Setenv("CODEX_PATH", "/my/codex")
	if p := path(); p != "" {
		t.Fatalf("the user's choice is replaced: %q", p)
	}
}

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"0.179.0", "0.165.0", true}, {"2.10.0", "2.9.9", true}, {"1.0.0", "1.0.0", false}, {"1.0.0", "1.0.0-rc.1", true},
		{"1.0.0-rc.1", "1.0.0", false}, {"1.2", "1.1.9", true}, {"", "1.0.0", false}, {"1.0.0", "", false}, {"x", "1.0.0", false}} {
		if newer(c.a, c.b) != c.want {
			t.Errorf("newer(%q, %q) = %v", c.a, c.b, !c.want)
		}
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
