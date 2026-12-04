package session

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/smweber/devvm/internal/backend"
	"github.com/smweber/devvm/internal/config"
)

// A dial starts the box's Rex server (rex.StartScript, a no-op without
// rex) on a box devvm made, smol or a provider server, and never on an
// entry, a hub or a hub machine. A failure is logged once per change.
func TestRexOnDial(t *testing.T) {
	calls := make(chan string, 16)
	var fail error
	var mu sync.Mutex
	orig := rexStart
	rexStart = func(_ context.Context, b backend.Backend) error {
		calls <- fmt.Sprint(b)
		mu.Lock()
		defer mu.Unlock()
		return fail
	}
	t.Cleanup(func() { rexStart = orig })
	var lines []string
	var lmu sync.Mutex
	oldLog := transportLogf
	transportLogf = func(f string, a ...any) { lmu.Lock(); lines = append(lines, fmt.Sprintf(f, a...)); lmu.Unlock() }
	t.Cleanup(func() { transportLogf = oldLog })

	smol := &config.Machine{Name: "rexweb", Backend: config.BackendSmol}
	smol.SetManaged(true)
	server := config.NewProviderMachine("rexcloud", config.BackendHetzner, config.ProviderServer{Address: "1.2.3.4"})
	hub := config.NewHub("h", "dev@h")
	onHub := &config.Machine{Name: "h/web", Backend: config.BackendHub, Hub: hub}
	entry := config.NewRemote("box", "dev@box")
	entry.Agent = true // consent to an agent is not consent to Rex

	wait := func(want string) {
		t.Helper()
		select {
		case got := <-calls:
			if got != want {
				t.Errorf("rex start on %q, want %q", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no rex start for %s", want)
		}
	}
	for _, m := range []*config.Machine{smol, server} {
		rexOnDial(context.Background(), m, fakeNamed(m.Name))
		wait(m.Name)
	}
	for _, m := range []*config.Machine{entry, hub, onHub} {
		rexOnDial(context.Background(), m, fakeNamed(m.Name))
	}
	select {
	case got := <-calls:
		t.Errorf("rex start on %s", got)
	case <-time.After(100 * time.Millisecond):
	}

	// Failing: logged once, not on every reconnect; again after a change.
	mu.Lock()
	fail = errors.New("exit status 1: rex: no such flag")
	mu.Unlock()
	for range 3 {
		rexOnDial(context.Background(), smol, fakeNamed(smol.Name))
		wait(smol.Name)
	}
	time.Sleep(50 * time.Millisecond) // the log line follows the call
	lmu.Lock()
	got := strings.Join(lines, "\n")
	lmu.Unlock()
	if want := "rexweb: rex: starting the Rex server failed: exit status 1: rex: no such flag"; got != want {
		t.Errorf("log = %q, want %q once", got, want)
	}
}

// fakeNamed is a backend that names itself: rexOnDial only passes it on.
type fakeNamed string

func (f fakeNamed) String() string                                       { return string(f) }
func (fakeNamed) PowerStart() error                                      { return nil }
func (fakeNamed) PowerStop() error                                       { return nil }
func (fakeNamed) Status() (backend.State, error)                         { return backend.State{}, nil }
func (fakeNamed) Copy(string, string) error                              { return nil }
func (fakeNamed) Run(context.Context, backend.ExecOpts, ...string) error { return nil }
func (fakeNamed) Spawn(context.Context, backend.ExecOpts, ...string) (*backend.Session, error) {
	return nil, errors.New("no spawn")
}
