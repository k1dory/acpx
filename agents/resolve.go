package agents

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Source is where Resolve may take an agent from.
type Source int

const (
	// Newest: the installed agent, or its package at the registry's version when that is newer or
	// the agent is not installed. The package's code is downloaded and run by npx or uvx when the
	// agent starts. With the registry of Latest it is the newest there is; with Builtin's, the
	// newest known when acpx was released.
	Newest Source = iota
	// Installed: only what is installed; nothing is downloaded.
	Installed
)

// Resolve is the launch that works on this machine. An installed agent whose version cannot be
// told (it is not an npm package) counts as the newest. An installed adapter is told to run the
// agent's CLI that is installed by itself when that is newer than the one the adapter brings
// (Engine). When there is nothing to start, the error is a *NotInstalledError. For another
// machine or a container take Agent.Installed or Package themselves.
func (a Agent) Resolve(ctx context.Context, from Source) (Launch, error) {
	var missing []string
	for _, c := range a.Needs {
		if _, err := exec.LookPath(c); err != nil {
			missing = append(missing, c)
		}
	}
	if len(missing) > 0 {
		return Launch{}, &NotInstalledError{Agent: a, Missing: missing}
	}
	var installed, packaged *Launch
	version := ""
	if len(a.Installed.Args) > 0 {
		if file, err := exec.LookPath(a.Installed.Args[0]); err == nil {
			installed = &Launch{Args: append([]string{file}, a.Installed.Args[1:]...), Env: maps.Clone(a.Installed.Env)}
			if a.Package != nil {
				var root string
				root, version = a.Package.installed(file)
				a.chooseEngine(ctx, installed, root)
			}
		} else {
			missing = append(missing, a.Installed.Args[0])
		}
	}
	if from == Newest && a.Package != nil && (installed == nil || newer(a.Version, version)) {
		l := a.Package.Launch()
		if file, err := exec.LookPath(l.Args[0]); err == nil {
			l.Args[0] = file
			packaged = &l
		} else {
			missing = append(missing, l.Args[0])
		}
	}
	switch {
	case packaged != nil:
		return *packaged, nil
	case installed != nil:
		return *installed, nil
	}
	return Launch{}, &NotInstalledError{Agent: a, Missing: missing}
}

// installed is the directory and version of the npm package a command belongs to; empty when it
// is not that package's.
func (p Package) installed(file string) (root, version string) {
	name := p.Spec
	if i := strings.LastIndex(name, "@"); i > 0 {
		name = name[:i]
	}
	// On Windows npm puts a script beside its node_modules; elsewhere a link into the package.
	dirs := []string{filepath.Join(filepath.Dir(file), "node_modules", filepath.FromSlash(name))}
	if real, err := filepath.EvalSymlinks(file); err == nil {
		for d := filepath.Dir(real); d != filepath.Dir(d); d = filepath.Dir(d) {
			dirs = append(dirs, d)
		}
	}
	for _, d := range dirs {
		if v := packageVersion(d, name); v != "" {
			return d, v
		}
	}
	return "", ""
}

func packageVersion(dir, name string) string {
	b, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return ""
	}
	var p struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if json.Unmarshal(b, &p) != nil || p.Name != name {
		return ""
	}
	return p.Version
}

// chooseEngine tells an installed adapter to run the CLI installed by itself, when it is newer
// than the one the adapter brings and the environment does not name one.
func (a Agent) chooseEngine(ctx context.Context, l *Launch, root string) {
	if a.Engine == nil || root == "" || os.Getenv(a.Engine.Env) != "" {
		return
	}
	file, err := exec.LookPath(a.Engine.Command)
	if err != nil {
		return
	}
	brought := ""
	// Where node looks for it: in the package's node_modules, then in each one above.
	for d := root; brought == "" && d != filepath.Dir(d); d = filepath.Dir(d) {
		brought = packageVersion(filepath.Join(d, "node_modules", filepath.FromSlash(a.Engine.Package)), a.Engine.Package)
	}
	if brought == "" || !newer(commandVersion(ctx, file), brought) {
		return
	}
	if l.Env == nil {
		l.Env = map[string]string{}
	}
	l.Env[a.Engine.Env] = file
}

var versionPattern = regexp.MustCompile(`\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?`)

func commandVersion(ctx context.Context, file string) string {
	ctx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	cmd := exec.CommandContext(ctx, file, "--version")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return versionPattern.FindString(string(out))
}

// newer: version a is known to be after b. A pre-release is before its release; two of the same
// release are not told apart.
func newer(a, b string) bool {
	na, preA, okA := parseVersion(a)
	nb, preB, okB := parseVersion(b)
	if !okA || !okB {
		return false
	}
	for i := range max(len(na), len(nb)) {
		var x, y int
		if i < len(na) {
			x = na[i]
		}
		if i < len(nb) {
			y = nb[i]
		}
		if x != y {
			return x > y
		}
	}
	return !preA && preB
}

func parseVersion(v string) (numbers []int, pre, ok bool) {
	v, _, _ = strings.Cut(v, "+")
	v, _, pre = strings.Cut(v, "-")
	for _, part := range strings.Split(v, ".") {
		n, err := strconv.Atoi(part)
		if err != nil {
			return nil, false, false
		}
		numbers = append(numbers, n)
	}
	return numbers, pre, true
}
