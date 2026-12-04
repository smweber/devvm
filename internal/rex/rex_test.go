package rex

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The start script's listener is GuestPort (a const string cannot be
// built from it), and it is a no-op without rex in the box.
func TestStartScript(t *testing.T) {
	if !strings.Contains(StartScript, "--extra-listen http://127.0.0.1:"+strconv.Itoa(GuestPort)+" ") {
		t.Errorf("StartScript does not listen on %d:\n%s", GuestPort, StartScript)
	}
	if !strings.HasPrefix(StartScript, "command -v rex >/dev/null 2>&1 || exit 0\n") {
		t.Errorf("StartScript is not a no-op without rex:\n%s", StartScript)
	}
}

// stubCommand stands in for this host's rex.
func stubCommand(t *testing.T, f func(args []string) ([]byte, error)) {
	t.Helper()
	orig := Command
	Command = func(_ context.Context, args ...string) ([]byte, error) { return f(args) }
	t.Cleanup(func() { Command = orig })
}

// `rex hosts --json` as Rex 1.0.1 prints it; labels compare ignoring case,
// as Rex's do.
func TestHosts(t *testing.T) {
	stubCommand(t, func(args []string) ([]byte, error) {
		if !slices.Equal(args, []string{"hosts", "--json"}) {
			t.Errorf("args = %q", args)
		}
		return []byte(`{"home":{"label":"","endpoint":"unix:///s.sock","this_machine":true,"reached":true},
"hosts":[{"host":{"id":"host:1","label":"hub/web","endpoints":["http://127.0.0.1:7300"],"added_from":"personal"},"from":"home","held":false},
{"host":{"id":"host:2","label":"two","endpoints":["http://127.0.0.1:7301","unix:///x"]},"from":"home","held":false}],"warnings":[]}`), nil
	})
	hosts, err := Hosts()
	if err != nil {
		t.Fatal(err)
	}
	h, ok := Find(hosts, "HUB/web")
	if !ok || h.Label != "hub/web" || !h.Only(Endpoint(7300)) || h.Only(Endpoint(7301)) {
		t.Errorf("Find = %+v, %v", h, ok)
	}
	if h, _ := Find(hosts, "two"); h.Only(Endpoint(7301)) {
		t.Errorf("a host with two endpoints is not devvm's: %+v", h)
	}
	if _, ok := Find(hosts, "web"); ok {
		t.Error("found a label that is not there")
	}
}

// No rex on PATH is Missing; any other failure is not.
func TestMissing(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := Command(context.Background(), "hosts", "--json")
	if !Missing(err) {
		t.Errorf("no rex: err = %v, want Missing", err)
	}
	if Missing(errors.New("exit status 1: no host has that label")) {
		t.Error("a rex failure read as Missing")
	}
}
