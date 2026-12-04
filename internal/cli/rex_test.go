package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/smweber/devvm/internal/backend"
	"github.com/smweber/devvm/internal/config"
	"github.com/smweber/devvm/internal/rex"
	"github.com/smweber/devvm/internal/session"
)

// rexFake stands in for this host's rex: it keeps a hosts list, answers
// `hosts --json` from it, and records every call.
type rexFake struct {
	mu      sync.Mutex
	hosts   []rex.Host
	calls   [][]string
	missing bool   // no rex on PATH
	fail    string // a verb (add, remove) that fails
}

func fakeRex(t *testing.T, hosts ...rex.Host) *rexFake {
	t.Helper()
	f := &rexFake{hosts: hosts}
	orig := rex.Command
	rex.Command = func(_ context.Context, args ...string) ([]byte, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls = append(f.calls, args)
		if f.missing {
			return nil, &exec.Error{Name: "rex", Err: exec.ErrNotFound}
		}
		if len(args) < 2 || args[0] != "hosts" {
			t.Errorf("rex %q", args)
			return nil, errors.New("unexpected")
		}
		if args[1] == f.fail {
			return nil, errors.New("exit status 1: rex broke")
		}
		switch args[1] {
		case "--json":
			var v struct {
				Hosts []struct {
					Host rex.Host `json:"host"`
				} `json:"hosts"`
			}
			for _, h := range f.hosts {
				v.Hosts = append(v.Hosts, struct {
					Host rex.Host `json:"host"`
				}{h})
			}
			return json.Marshal(v)
		case "add":
			f.hosts = append(f.hosts, rex.Host{Label: args[2], Endpoints: args[3:]})
		case "remove":
			f.hosts = slices.DeleteFunc(f.hosts, func(h rex.Host) bool { return strings.EqualFold(h.Label, args[2]) })
		}
		return nil, nil
	}
	t.Cleanup(func() { rex.Command = orig })
	return f
}

// did returns the calls of one verb (add, remove).
func (f *rexFake) did(verb string) [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out [][]string
	for _, c := range f.calls {
		if len(c) > 1 && c[1] == verb {
			out = append(out, c)
		}
	}
	return out
}

func (f *rexFake) reset() {
	f.mu.Lock()
	f.calls = nil
	f.mu.Unlock()
}

// freePorts makes hostPortFree answer from busy instead of this host.
func freePorts(t *testing.T, busy ...int) {
	t.Helper()
	orig := hostPortFree
	hostPortFree = func(p int) bool { return !slices.Contains(busy, p) }
	t.Cleanup(func() { hostPortFree = orig })
}

// The Rex port is the first from 7300 up that no saved line of any machine
// names as its host side (exact or not, a hub machine's too) and that
// binds now.
func TestPickRexPort(t *testing.T) {
	a := newTestApp(t)
	freePorts(t, 7302, 7305)
	for name, lines := range map[string][]string{
		"web":   {"7300:7297 exact", "8080", "7303"},
		"h/api": {"7301:80", "bad line"},
		"box":   {"7304:22"},
	} {
		if err := config.SavePorts(a.Paths, name, lines); err != nil {
			t.Fatal(err)
		}
	}
	if p, err := a.pickRexPort(); err != nil || p != 7306 {
		t.Errorf("pickRexPort = %d, %v; want 7306", p, err)
	}
}

// registerRex: a new exact forward and a Rex host; idempotent; a saved
// line for the port is reused as it is; a host of the label is left alone
// (a warning if it is elsewhere); with no rex here, one line to add it by
// hand; never on the hub side of a proxied command.
func TestRegisterRex(t *testing.T) {
	a := newTestApp(t)
	var out, errw bytes.Buffer
	a.Stdout, a.Stderr = &out, &errw
	m := config.NewRemote("box", "dev@example")
	if err := writeEntry(a.Paths, m); err != nil {
		t.Fatal(err)
	}
	b, err := backend.For(m, a.Paths)
	if err != nil {
		t.Fatal(err)
	}
	od := serveOwnerDaemon(t, a.Paths, "box", map[string]session.Response{
		session.OpAdd: {OK: true, Host: 7300},
	}, false)
	freePorts(t)
	rx := fakeRex(t)
	saved := func() []string { s, _ := config.LoadPorts(a.Paths, "box"); return s }

	a.registerRex(m, b)
	if got := saved(); !slices.Equal(got, []string{"7300:7297 exact"}) {
		t.Errorf("saved = %v", got)
	}
	if adds := od.requests(session.OpAdd); len(adds) != 1 || adds[0].Host != 7300 || adds[0].Guest != rex.GuestPort || !adds[0].Exact {
		t.Errorf("adds = %+v, want 7300:7297 exact", adds)
	}
	if got := rx.did("add"); len(got) != 1 || !slices.Equal(got[0], []string{"hosts", "add", "box", "http://127.0.0.1:7300"}) {
		t.Errorf("rex adds = %q", got)
	}
	if !strings.Contains(out.String(), "devvm: added the Rex host 'box' at http://127.0.0.1:7300\n") || errw.Len() > 0 {
		t.Errorf("stdout %q, stderr %q", out.String(), errw.String())
	}

	// Again: nothing new.
	rx.reset()
	out.Reset()
	a.registerRex(m, b)
	if got := saved(); !slices.Equal(got, []string{"7300:7297 exact"}) || len(rx.did("add")) > 0 || errw.Len() > 0 {
		t.Errorf("re-register: saved %v, rex adds %q, stderr %q", saved(), rx.did("add"), errw.String())
	}

	// The user's own line for the port wins as it is, and a Rex host of
	// the label elsewhere is left alone, with a warning.
	if err := config.SavePorts(a.Paths, "box", []string{"9000:7297"}); err != nil {
		t.Fatal(err)
	}
	rx.reset()
	before := len(od.requests(session.OpAdd))
	a.registerRex(m, b)
	if got := saved(); !slices.Equal(got, []string{"9000:7297"}) {
		t.Errorf("saved = %v, want the user's line untouched", got)
	}
	if adds := od.requests(session.OpAdd)[before:]; len(adds) != 1 || adds[0].Host != 9000 || adds[0].Exact {
		t.Errorf("adds = %+v, want 9000:7297 as saved", adds)
	}
	if len(rx.did("add")) > 0 || !strings.Contains(errw.String(), "devvm: rex: Rex has a host 'box' already, at http://127.0.0.1:7300; left as it is (devvm forwards box's Rex server to http://127.0.0.1:9000)\n") {
		t.Errorf("rex adds %q, stderr %q", rx.did("add"), errw.String())
	}

	// No rex here: one line to add it by hand.
	if err := config.RemovePorts(a.Paths, "box"); err != nil {
		t.Fatal(err)
	}
	rx.missing = true
	out.Reset()
	errw.Reset()
	a.registerRex(m, b)
	if !strings.Contains(out.String(), "devvm: no rex command on this host: add a host 'box' at http://127.0.0.1:7300 in Rex\n") || errw.Len() > 0 {
		t.Errorf("no rex: stdout %q, stderr %q", out.String(), errw.String())
	}

	// The hub side of a proxied create/setup: the laptop registers.
	if err := config.RemovePorts(a.Paths, "box"); err != nil {
		t.Fatal(err)
	}
	t.Setenv(backend.NoSubscribeEnv, "1")
	rx.reset()
	a.registerRex(m, b)
	if got := saved(); len(got) > 0 || len(rx.calls) > 0 {
		t.Errorf("hub side registered: saved %v, rex %q", got, rx.calls)
	}
}

// forgetRex removes only the Rex host registerRex would have made: the
// machine's label at exactly its saved Rex forward's address.
func TestForgetRex(t *testing.T) {
	at := func(label string, ports ...string) rex.Host {
		h := rex.Host{Label: label}
		for _, p := range ports {
			h.Endpoints = append(h.Endpoints, "http://127.0.0.1:"+p)
		}
		return h
	}
	for _, tc := range []struct {
		name    string
		lines   []string
		hosts   []rex.Host
		missing bool
		removed bool
	}{
		{"no rex forward", []string{"8080"}, []rex.Host{at("web", "8080")}, false, false},
		{"no rex here", []string{"7300:7297 exact"}, nil, true, false},
		{"no such host", []string{"7300:7297 exact"}, []rex.Host{at("api", "7300")}, false, false},
		{"elsewhere", []string{"7300:7297 exact"}, []rex.Host{at("web", "7301")}, false, false},
		{"and elsewhere", []string{"7300:7297 exact"}, []rex.Host{at("web", "7300", "7301")}, false, false},
		{"devvm's", []string{"8080", "7300:7297 exact"}, []rex.Host{at("api", "7301"), at("WEB", "7300")}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestApp(t)
			var out, errw bytes.Buffer
			a.Stdout, a.Stderr = &out, &errw
			if err := config.SavePorts(a.Paths, "web", tc.lines); err != nil {
				t.Fatal(err)
			}
			rx := fakeRex(t, tc.hosts...)
			rx.missing = tc.missing
			a.forgetRex("web")
			if got := len(rx.did("remove")) > 0; got != tc.removed {
				t.Errorf("removed = %v, want %v (calls %q)", got, tc.removed, rx.calls)
			}
			if tc.name == "no rex forward" && len(rx.calls) > 0 {
				t.Errorf("rex asked with no Rex forward: %q", rx.calls)
			}
			if errw.Len() > 0 {
				t.Errorf("stderr %q", errw.String())
			}
		})
	}
	// A failure is one warning.
	a := newTestApp(t)
	var errw bytes.Buffer
	a.Stdout, a.Stderr = new(bytes.Buffer), &errw
	if err := config.SavePorts(a.Paths, "web", []string{"7300:7297 exact"}); err != nil {
		t.Fatal(err)
	}
	rx := fakeRex(t, at("web", "7300"))
	rx.fail = "remove"
	a.forgetRex("web")
	if got := errw.String(); got != "devvm: rex: removing the Rex host 'web' failed (exit status 1: rex broke)\n" {
		t.Errorf("stderr = %q", got)
	}
}

// delete forgets the Rex host before the saved forwards go.
func TestDeleteForgetsRex(t *testing.T) {
	a := newTestApp(t)
	fakeManagedSmol(t, a, "web")
	if err := config.SavePorts(a.Paths, "web", []string{"7300:7297 exact"}); err != nil {
		t.Fatal(err)
	}
	rx := fakeRex(t, rex.Host{Label: "web", Endpoints: []string{"http://127.0.0.1:7300"}})
	if err := runTree(t, a, "delete", "web", "--yes"); err != nil {
		t.Fatalf("delete: %v\n%s", err, a.Stderr)
	}
	if got := rx.did("remove"); len(got) != 1 || got[0][2] != "web" {
		t.Errorf("rex removes = %q", got)
	}
	if _, err := os.Stat(a.Paths.PortsPath("web")); !os.IsNotExist(err) {
		t.Errorf("delete left the ports file: %v", err)
	}
}

// `config rm HUB` drops its machines' saved forwards here, the Rex one
// included, so the Rex host registered for HUB/NAME goes with it: a later
// box could take its port. The hub's own name is never one.
func TestConfigRmHubForgetsRex(t *testing.T) {
	a := newTestApp(t)
	fakeSSH(t, "exit 1")
	writeHub(t, a, "h", map[string][]string{"web": {"3000", "7300:7297 exact"}})
	rx := fakeRex(t, rex.Host{Label: "h@web", Endpoints: []string{"http://127.0.0.1:7300"}}, rex.Host{Label: "h", Endpoints: []string{"http://127.0.0.1:7300"}})
	if err := runTree(t, a, "config", "rm", "h"); err != nil {
		t.Fatalf("config rm h: %v\n%s", err, a.Stderr)
	}
	if got := rx.did("remove"); len(got) != 1 || got[0][2] != "h@web" {
		t.Errorf("rex removes = %q", got)
	}
}

func countOf(s []string, v string) int {
	n := 0
	for _, x := range s {
		if x == v {
			n++
		}
	}
	return n
}

// failSmolvm makes the fake smolvm (fakeLocalSmolvm, whose log is log)
// fail every call matching pattern with msg on stderr.
func failSmolvm(t *testing.T, log, pattern, msg string) {
	t.Helper()
	path := filepath.Join(filepath.Dir(log), "smolvm")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	head, rest, _ := strings.Cut(string(data), "\n")
	logLine, rest, _ := strings.Cut(rest, "\n")
	arm := "case \"$*\" in *" + pattern + "*) echo '" + msg + "' >&2; exit 6;; esac\n"
	if err := os.WriteFile(path, []byte(head+"\n"+logLine+"\n"+arm+rest), 0o755); err != nil {
		t.Fatal(err)
	}
}

// setup with rex: installed as root and started after share auth and
// before the hook, then registered on this host; a failure there is a
// warning, and setup goes on.
func TestSetupRex(t *testing.T) {
	a := newTestApp(t)
	log := fakeManagedSmol(t, a, "web")
	stubBrowser(t, log)
	writeDevvmTOML(t, a, "[templates.default]\nhook = \"cmd:/opt/hook.sh\"\nrex = true\n")
	od := serveOwnerDaemon(t, a.Paths, "web", map[string]session.Response{
		session.OpAdd: {OK: true, Host: 7300},
	}, false)
	freePorts(t)
	rx := fakeRex(t)
	if err := runTree(t, a, "setup", "web"); err != nil {
		t.Fatalf("setup: %v\n%s", err, a.Stderr)
	}
	data, _ := os.ReadFile(log)
	inOrder(t, string(data),
		"AGENT-INSTALL web",
		"pkgs.superlogical.com/rex/install.sh", // install
		"sudo -u dev -H env SMOLVM_GUEST=1 bash -lc exec \"$@\" _ sh -c command -v rex", // start, as dev in a login shell
		"rex server start --extra-listen http://127.0.0.1:7297 --allow-anonymous",
		"/opt/hook.sh",
	)
	// The install is root's: smol's exec enters as root, with no sudo to dev.
	installs := 0
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasSuffix(line, rex.InstallScript[:strings.IndexByte(rex.InstallScript, '\n')]) {
			installs++
			if strings.Contains(line, "sudo -u dev") {
				t.Errorf("rex install ran as dev: %q", line)
			}
		}
	}
	if installs != 1 {
		t.Errorf("%d rex installs", installs)
	}
	if got, _ := config.LoadPorts(a.Paths, "web"); !slices.Equal(got, []string{"7300:7297 exact"}) {
		t.Errorf("saved = %v", got)
	}
	if adds := od.requests(session.OpAdd); len(adds) != 1 || !adds[0].Exact {
		t.Errorf("adds = %+v", adds)
	}
	if got := rx.did("add"); len(got) != 1 || got[0][2] != "web" {
		t.Errorf("rex adds = %q", got)
	}

	// The install failing is one warning: the hook still runs and setup
	// succeeds.
	failSmolvm(t, log, "superlogical", "curl: (6) Could not resolve host")
	os.Remove(log)
	if err := runTree(t, a, "setup", "web"); err != nil {
		t.Fatalf("setup with a failing install: %v", err)
	}
	if w := a.Stderr.(*bytes.Buffer).String(); !strings.Contains(w, "devvm: rex: installing Rex in 'web' failed (exit status 6") ||
		!strings.Contains(w, "; setup continues\n") {
		t.Errorf("stderr = %q", w)
	}
	data, _ = os.ReadFile(log)
	if !strings.Contains(string(data), "/opt/hook.sh") {
		t.Errorf("the hook did not run after a failed rex install:\n%s", data)
	}

	// Without rex, none of it.
	writeDevvmTOML(t, a, "[templates.default]\nhook = \"cmd:/opt/hook.sh\"\n")
	os.Remove(log)
	rx.reset()
	if err := runTree(t, a, "setup", "web"); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(log); strings.Contains(string(data), "rex") || len(rx.calls) > 0 {
		t.Errorf("setup without rex: rex %q, smolvm:\n%s", rx.calls, data)
	}
}

// The hub side of a proxied setup --rex installs and starts Rex but
// registers nothing: the laptop does.
func TestSetupRexHubSide(t *testing.T) {
	a := newTestApp(t)
	log := fakeManagedSmol(t, a, "web")
	stubBrowser(t, log)
	t.Setenv(backend.NoSubscribeEnv, "1")
	if err := runTree(t, a, "setup", "web", "--inline-template", "--hook=none", "--rex"); err != nil {
		t.Fatalf("setup: %v\n%s", err, a.Stderr)
	}
	data, _ := os.ReadFile(log)
	inOrder(t, string(data), "pkgs.superlogical.com/rex/install.sh", "rex server start")
	if got, _ := config.LoadPorts(a.Paths, "web"); len(got) > 0 {
		t.Errorf("hub side saved %v", got) // and newTestApp fails on any rex call
	}
}

// A laptop whose template has rex sends --rex to the hub (with or without
// --template: its own default decides too) and registers HUB/NAME on
// itself afterwards; a hub without the flag gets one line.
func TestProxiedRex(t *testing.T) {
	a := newTestApp(t)
	_, argvLog := fakeHub(t, a)
	pinTTY(t, false)
	writeDevvmTOML(t, a, "[templates.default]\nrex = true\n\n[templates.r]\nmemory = 1024\n\n[templates.plain]\nrex = false\n")
	od := serveOwnerDaemon(t, a.Paths, "h/web", map[string]session.Response{
		session.OpAdd: {OK: true, Host: 7300},
	}, false)
	freePorts(t)
	rx := fakeRex(t)

	if err := runTree(t, a, "setup", "h/web"); err != nil {
		t.Fatalf("setup: %v\n%s", err, a.Stderr)
	}
	if calls := devvmCalls(t, argvLog); len(calls) != 1 || !slices.Equal(calls[0], []string{"setup", "web", "--rex"}) {
		t.Errorf("hub got %q", calls)
	}
	if got, _ := config.LoadPorts(a.Paths, "h/web"); !slices.Equal(got, []string{"3000", "7300:7297 exact"}) {
		t.Errorf("laptop saved %v", got)
	}
	if adds := od.requests(session.OpAdd); len(adds) != 1 || !adds[0].Exact || adds[0].Guest != rex.GuestPort {
		t.Errorf("adds = %+v", adds)
	}
	if got := rx.did("add"); len(got) != 1 || !slices.Equal(got[0], []string{"hosts", "add", "h@web", "http://127.0.0.1:7300"}) {
		t.Errorf("rex adds = %q", got)
	}

	// --template T: --rex rides with the inline template.
	os.Remove(argvLog)
	if err := runTree(t, a, "setup", "h/web", "-t", "r"); err != nil {
		t.Fatal(err)
	}
	if calls := devvmCalls(t, argvLog); len(calls) != 1 || !slices.Contains(calls[0], "--inline-template") ||
		countOf(calls[0], "--rex") != 1 {
		t.Errorf("hub got %q", calls)
	}

	// A template without rex sends nothing and registers nothing.
	os.Remove(argvLog)
	rx.reset()
	if err := runTree(t, a, "setup", "h/web", "-t", "plain"); err != nil {
		t.Fatal(err)
	}
	if calls := devvmCalls(t, argvLog); len(calls) != 1 || slices.Contains(calls[0], "--rex") || len(rx.calls) > 0 {
		t.Errorf("hub got %q, rex %q", calls, rx.calls)
	}

	// create: the leftover list is cleared first, then the Rex forward saved.
	if err := config.SavePorts(a.Paths, "h/api", []string{"1"}); err != nil {
		t.Fatal(err)
	}
	serveOwnerDaemon(t, a.Paths, "h/api", map[string]session.Response{session.OpAdd: {OK: true, Host: 7301}}, false)
	freePorts(t, 7300) // h/web's saved line holds 7300 already; this one is busy too
	os.Remove(argvLog)
	if err := runTree(t, a, "create", "h/api", "--yes"); err != nil {
		t.Fatalf("create: %v\n%s", err, a.Stderr)
	}
	if calls := devvmCalls(t, argvLog); len(calls) != 1 || !slices.Contains(calls[0], "--rex") {
		t.Errorf("hub got %q", calls)
	}
	if got, _ := config.LoadPorts(a.Paths, "h/api"); !slices.Equal(got, []string{"7301:7297 exact"}) {
		t.Errorf("h/api saved %v", got)
	}

	// A failed proxied setup registers nothing.
	t.Setenv("FAKE_DEVVM_EXIT", "1")
	if err := config.RemovePorts(a.Paths, "h/web"); err != nil {
		t.Fatal(err)
	}
	rx.reset()
	if err := runTree(t, a, "setup", "h/web"); err == nil {
		t.Fatal("failed setup succeeded")
	}
	if got, _ := config.LoadPorts(a.Paths, "h/web"); len(got) > 0 || len(rx.calls) > 0 {
		t.Errorf("failed setup registered: saved %v, rex %q", got, rx.calls)
	}

	// A hub too old for --rex.
	fakeHubWith(t, a, t.TempDir(), `echo 'Error: unknown flag: --rex' >&2; exit 1`+"\n")
	if err := runTree(t, a, "setup", "h/web"); err == nil || err.Error() != "hub h runs a devvm without the template's rex; run 'devvm update' there" {
		t.Errorf("old hub: %v", err)
	}
}
