package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"

	"github.com/smweber/devvm/internal/backend"
	"github.com/smweber/devvm/internal/config"
	"github.com/smweber/devvm/internal/rex"
)

// Rex (internal/rex) on the cli's side: setup's step, the registration on
// the host where create/setup was typed, and its undoing on delete. Every
// failure here is one warning line: Rex is a convenience on top of a box
// that works without it, so it never fails create, setup or delete.

// rexStep is setup's rex step: install Rex as root (a box that has it
// already is left alone), then start its server once as the login user,
// so the box is usable before any daemon dials it. The daemon starts it
// again on every dial (session.rexOnDial): nothing else does in a smol VM.
func (a *App) rexStep(ctx context.Context, m *config.Machine, b backend.Backend) {
	if err := rex.Install(ctx, b, a.Stdout, a.Stderr); err != nil {
		fmt.Fprintf(a.Stderr, "devvm: rex: installing Rex in '%s' failed (%v); setup continues\n", m.Name, err)
		return
	}
	if err := rex.Start(ctx, b); err != nil {
		fmt.Fprintf(a.Stderr, "devvm: rex: starting the Rex server in '%s' failed (%v); setup continues\n", m.Name, err)
	}
}

// rexFirstHostPort is where the host port of a new Rex forward is looked
// for, upward: clear of the guest's 7297, so a box's own forward and the
// Rex server of this host (when it listens there) never meet.
const rexFirstHostPort = 7300

// hostPortFree reports whether a loopback port can be bound now. A var so
// a test does not depend on what this host has bound.
var hostPortFree = func(port int) bool {
	ln, err := net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		return false
	}
	ln.Close()
	return true
}

// registerRex makes the box reachable from the Rex app on this host, at
// the end of a create/setup whose template has rex: a saved forward of the
// guest's Rex port, and a Rex host labelled with the machine's name.
// Idempotent: a saved forward of that port is reused as it is, and a Rex
// host of that label is left alone. The hub side of a proxied create/setup
// never registers: the forward and the hosts list are the laptop's, which
// registers HUB/NAME itself once the hub returned.
func (a *App) registerRex(m *config.Machine, b backend.Backend) {
	if noSubscribe() {
		return
	}
	port, err := a.rexForward(m, b)
	if err != nil {
		fmt.Fprintf(a.Stderr, "devvm: rex: forwarding %s:%d: %v\n", m.Name, rex.GuestPort, err)
		if port == 0 {
			return
		}
	}
	a.registerRexHost(rexLabel(m.Name), port)
}

// rexForward saves and brings up the forward of the guest's Rex port, the
// way `ports add --exact` does, and returns its host port. A saved line
// for the port wins as it is (the user's, or an earlier setup's). A new
// one is exact, so the Rex host's address never goes stale by a bump. An
// error past the save still returns the port: the line is saved, and the
// forward comes up with the next start/attach.
func (a *App) rexForward(m *config.Machine, b backend.Backend) (int, error) {
	saved, err := a.savedPorts(m.Name)
	if err != nil {
		return 0, err
	}
	for _, line := range saved {
		pref, guest, exact, perr := parseSaved(line)
		if perr == nil && guest == rex.GuestPort {
			mapping, _, _ := config.SplitSavedPort(line)
			return pref, a.addPort(m, b, mapping, exact)
		}
	}
	port, err := a.pickRexPort()
	if err != nil {
		return 0, err
	}
	return port, a.addPort(m, b, fmt.Sprintf("%d:%d", port, rex.GuestPort), true)
}

// pickRexPort is the first port from rexFirstHostPort up that no saved
// forward of any machine on this host names as its host side, and that
// can be bound now. Saved lines count even while down: an exact one would
// otherwise come up busy beside this one.
func (a *App) pickRexPort() (int, error) {
	used := map[int]bool{}
	names, err := config.SavedPortsNames(a.Paths)
	if err != nil {
		return 0, err
	}
	for _, n := range names {
		lines, _ := config.LoadPorts(a.Paths, n)
		for _, line := range lines {
			if pref, _, _, err := parseSaved(line); err == nil {
				used[pref] = true
			}
		}
	}
	for p := rexFirstHostPort; p <= 65535; p++ {
		if !used[p] && hostPortFree(p) {
			return p, nil
		}
	}
	return 0, fmt.Errorf("no free host port from %d up", rexFirstHostPort)
}

// rexLabel is a machine's label in Rex's hosts: its name, and HUB@NAME for
// a hub machine, since rex reads any -S value with a slash as an address
// and so could never name a host labelled HUB/NAME.
func rexLabel(name string) string { return config.RuntimeName(name) }

// registerRexHost adds the Rex host label at the forward's address, unless
// Rex has a host of that label already (left alone: it may be the user's,
// and a host is shared by every device following the same Rex home). With
// no rex command here (the Mac app alone), it says what to add by hand.
func (a *App) registerRexHost(label string, port int) {
	endpoint := rex.Endpoint(port)
	hosts, err := rex.Hosts()
	switch {
	case rex.Missing(err):
		fmt.Fprintf(a.Stdout, "devvm: no rex command on this host: add a host '%s' at %s in Rex\n", label, endpoint)
		return
	case err != nil:
		fmt.Fprintf(a.Stderr, "devvm: rex: listing Rex's hosts failed (%v); add a host '%s' at %s in Rex\n", err, label, endpoint)
		return
	}
	if h, ok := rex.Find(hosts, label); ok {
		if !slices.Contains(h.Endpoints, endpoint) {
			fmt.Fprintf(a.Stderr, "devvm: rex: Rex has a host '%s' already, at %s; left as it is (devvm forwards %s's Rex server to %s)\n",
				h.Label, strings.Join(h.Endpoints, " "), label, endpoint)
		}
		return
	}
	if err := rex.Add(label, endpoint); err != nil {
		fmt.Fprintf(a.Stderr, "devvm: rex: adding the Rex host '%s' at %s failed (%v)\n", label, endpoint, err)
		return
	}
	fmt.Fprintf(a.Stdout, "devvm: added the Rex host '%s' at %s\n", label, endpoint)
}

// forgetRex undoes registerRex as a machine is deleted, from its saved
// forwards (read before they go): only a Rex host labelled with the name
// and reached at exactly that forward's address, and nothing else, is
// what registerRex made, so only that is removed. No forward of the Rex
// port, no rex command, no such host, or one at another address: nothing.
func (a *App) forgetRex(name string) {
	saved, _ := config.LoadPorts(a.Paths, name)
	port := 0
	for _, line := range saved {
		if pref, guest, _, err := parseSaved(line); err == nil && guest == rex.GuestPort {
			port = pref
			break
		}
	}
	if port == 0 {
		return
	}
	hosts, err := rex.Hosts()
	if err != nil {
		if !rex.Missing(err) {
			fmt.Fprintf(a.Stderr, "devvm: rex: listing Rex's hosts failed (%v); remove the host '%s' in Rex if it has one\n", err, rexLabel(name))
		}
		return
	}
	h, ok := rex.Find(hosts, rexLabel(name))
	if !ok || !h.Only(rex.Endpoint(port)) {
		return
	}
	if err := rex.Remove(h.Label); err != nil {
		fmt.Fprintf(a.Stderr, "devvm: rex: removing the Rex host '%s' failed (%v)\n", h.Label, err)
		return
	}
	fmt.Fprintf(a.Stdout, "devvm: removed the Rex host '%s'\n", h.Label)
}

// proxiedSetupRan reports a proxied create/setup that ran every step on
// the hub: exit 0, or exitSetupIncomplete (only a clone failed).
func proxiedSetupRan(err error) bool {
	var ec *exitCode
	return err == nil || (errors.As(err, &ec) && ec.code == exitSetupIncomplete)
}
