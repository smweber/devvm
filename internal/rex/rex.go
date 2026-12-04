// Package rex is everything devvm knows about Rex, a third-party terminal
// (a GUI app on the user's machine plus a `rex` server inside each box that
// holds its persistent sessions). A template's `rex = true` makes setup
// install the server in a box devvm made and start it, the forward daemon
// start it again on every dial (a smol VM has no init to do it at boot),
// and create/setup register the box as a Rex host on the host they ran on.
// It knows nothing of the cli or the session daemon: they call in here.
package rex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/smweber/devvm/internal/backend"
)

// GuestPort is the loopback TCP listener the start script gives the server
// (`--extra-listen`): the Mac app reaches it through a devvm forward.
const GuestPort = 7297

// installURL is Rex's own installer: it adds Rex's apt repository and
// installs the `rex` package, and is safe to re-run.
const installURL = "https://pkgs.superlogical.com/rex/install.sh"

// InstallScript installs Rex in the box, as root. A box that has `rex`
// already is left alone (a re-run setup costs one exec). Downloaded to a
// file before it runs, so a failed download is a failure rather than an
// empty script piped into sh; its stdin is /dev/null, so nothing in it can
// read the exec's.
const InstallScript = `command -v rex >/dev/null 2>&1 && { echo "devvm: rex is installed already"; exit 0; }
set -e
tmp=$(mktemp)
trap 'rm -f "$tmp"' EXIT
curl -fsSL ` + installURL + ` -o "$tmp"
DEBIAN_FRONTEND=noninteractive sh "$tmp" </dev/null`

// StartScript starts the box's Rex server, detached, with its loopback
// listener on GuestPort, as the login user. A server already running is
// left as it is (rex exits 0 and changes nothing), so it runs on every
// daemon dial; a box without `rex` is a no-op, which is what keys the dial's
// exec on the box rather than on any record (devvm stores nothing about
// how a box was shaped). The port is GuestPort's (a test pins the two
// together). rex's output goes to a file, not the exec's pipes:
// a server that inherited them would hold the exec open for its life.
const StartScript = `command -v rex >/dev/null 2>&1 || exit 0
log=$(mktemp) || exit 1
rex server start --extra-listen http://127.0.0.1:7297 --allow-anonymous </dev/null >"$log" 2>&1
rc=$?
[ "$rc" -eq 0 ] || tail -n 3 "$log" >&2
rm -f "$log"
exit "$rc"`

// Install runs InstallScript as root in the box, its output to stdout and
// stderr (it is setup's, like the prereqs').
func Install(ctx context.Context, b backend.Backend, stdout, stderr io.Writer) error {
	return b.Run(ctx, backend.ExecOpts{User: "root", Stream: true, Stdin: strings.NewReader(""),
		Stdout: stdout, Stderr: stderr}, "sh", "-c", InstallScript)
}

// Start runs StartScript once as the login user. A login shell, so the
// server's environment (which its sessions inherit) is the one a shell in
// the box has. The empty stdin keeps the terminal out of an ssh exec (on
// smol it is -i and an instant EOF). The error carries the script's last
// line of output.
func Start(ctx context.Context, b backend.Backend) error {
	var out bytes.Buffer
	err := b.Run(ctx, backend.ExecOpts{Login: true, Stdin: strings.NewReader(""), Stdout: &out, Stderr: &out},
		"sh", "-c", StartScript)
	if err != nil {
		if msg := lastLine(out.String()); msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
	}
	return err
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	return strings.TrimSpace(s)
}

// Endpoint is the address the Rex app on this host reaches a box's server
// at: the host side of its forward of GuestPort.
func Endpoint(hostPort int) string {
	return "http://127.0.0.1:" + strconv.Itoa(hostPort)
}

// Command runs this host's `rex` with args and returns its stdout. A var so
// tests need no real rex. An error wraps exec.ErrNotFound when there is no
// rex on PATH (Missing), and otherwise carries rex's last stderr line.
var Command = func(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "rex", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if msg := lastLine(stderr.String()); err != nil && msg != "" {
		err = fmt.Errorf("%w: %s", err, msg)
	}
	return out, err
}

// Missing reports an error from Command meaning there is no rex here.
func Missing(err error) bool { return errors.Is(err, exec.ErrNotFound) }

// callTimeout bounds one rex call: it talks to the Rex server on this host
// (and its home), which may be away.
const callTimeout = 15 * time.Second

// Host is one of the hosts `rex hosts --json` lists.
type Host struct {
	Label     string   `json:"label"`
	Endpoints []string `json:"endpoints"`
}

// Hosts lists this host's Rex hosts.
func Hosts() ([]Host, error) {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	out, err := Command(ctx, "hosts", "--json")
	if err != nil {
		return nil, err
	}
	var v struct {
		Hosts []struct {
			Host Host `json:"host"`
		} `json:"hosts"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return nil, fmt.Errorf("reading 'rex hosts --json': %w", err)
	}
	hosts := make([]Host, 0, len(v.Hosts))
	for _, h := range v.Hosts {
		hosts = append(hosts, h.Host)
	}
	return hosts, nil
}

// Find returns the host with label. Rex compares labels ignoring case, so
// this does too.
func Find(hosts []Host, label string) (Host, bool) {
	for _, h := range hosts {
		if strings.EqualFold(h.Label, label) {
			return h, true
		}
	}
	return Host{}, false
}

// Only reports whether h is reached at endpoint and nothing else: the one
// shape devvm's own registration has, so the one forget removes.
func (h Host) Only(endpoint string) bool {
	return len(h.Endpoints) == 1 && h.Endpoints[0] == endpoint
}

// Add registers a host.
func Add(label, endpoint string) error {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	_, err := Command(ctx, "hosts", "add", label, endpoint)
	return err
}

// Remove drops a host.
func Remove(label string) error {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	_, err := Command(ctx, "hosts", "remove", label)
	return err
}
