package bootstrap

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The host's zone is TZ when that is a name, else where /etc/localtime
// points (Linux and macOS keep zoneinfo in different places), else
// /etc/timezone. Only a name that is a safe relative path is passed on.
func TestHostTimezone(t *testing.T) {
	dir := t.TempDir()
	zone := func(root, name string) string {
		p := filepath.Join(dir, root, "zoneinfo", filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("TZif"), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	link := func(name, target string) string {
		l := filepath.Join(dir, name)
		if err := os.Symlink(target, l); err != nil {
			t.Fatal(err)
		}
		return l
	}
	file := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	linux := link("linux", zone("usr/share", "America/Toronto"))
	macos := link("macos", zone("var/db/timezone", "America/Argentina/Buenos_Aires"))
	copied := file("copied", "TZif")
	debian := file("timezone", "Europe/Berlin\n")
	hostile := file("hostile", "../../etc/passwd\n")
	none := filepath.Join(dir, "missing")

	for _, tc := range []struct{ name, env, localtime, tzFile, want string }{
		{"linux link", "", linux, none, "America/Toronto"},
		{"macos link", "", macos, none, "America/Argentina/Buenos_Aires"},
		{"TZ wins", "Asia/Tokyo", linux, debian, "Asia/Tokyo"},
		{"TZ with colon", ":Etc/GMT+5", linux, none, "Etc/GMT+5"},
		{"TZ posix rule falls through", "PST8PDT,M3.2.0,M11.1.0", linux, none, "America/Toronto"},
		{"TZ path falls through", "/usr/share/zoneinfo/UTC", linux, none, "America/Toronto"},
		{"TZ dotdot falls through", "../x", linux, none, "America/Toronto"},
		{"copied localtime, /etc/timezone", "", copied, debian, "Europe/Berlin"},
		{"link wins over /etc/timezone", "", linux, debian, "America/Toronto"},
		{"hostile /etc/timezone", "", copied, hostile, ""},
		{"nothing", "", none, none, ""},
	} {
		if got := hostTimezone(tc.env, tc.localtime, tc.tzFile); got != tc.want {
			t.Errorf("%s: hostTimezone = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Only a smol VM gets the timezone step, after the package install (a
// tzdata that came in as a dependency is configured as UTC).
func TestTimezoneStepSmolOnly(t *testing.T) {
	install := strings.Index(smolPrereqs, "install -y "+devvmPackages)
	set := strings.Index(smolPrereqs, "\nset_timezone \"$2\"")
	if install < 0 || set < install {
		t.Errorf("smol prereqs: install at %d, set_timezone at %d; want install first", install, set)
	}
	if strings.Contains(remotePrereqs, "set_timezone") {
		t.Error("remote prereqs set a timezone: a provider server keeps its image's")
	}
}

// The step itself, run against a scratch root: the link and /etc/timezone
// for a zone the image has, nothing for an empty or unknown one.
func TestSetTimezoneScript(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	run := func(tz string, withZone bool) (root, out string) {
		root = t.TempDir()
		for _, d := range []string{"etc", "usr/share/zoneinfo/America"} {
			if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if withZone {
			if err := os.WriteFile(filepath.Join(root, "usr/share/zoneinfo/America/Toronto"), []byte("TZif"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		// The guest's paths under the scratch root, and no apt.
		script := strings.NewReplacer("/usr/share/zoneinfo/", root+"/usr/share/zoneinfo/",
			"/etc/", root+"/etc/", aptGet, "false").Replace(setTimezone)
		b, err := exec.Command(bash, "-c", "set -e\n"+script, "_", "box", tz).CombinedOutput()
		if err != nil {
			t.Fatalf("tz %q: the step failed the script: %v\n%s", tz, err, b)
		}
		return root, string(b)
	}

	root, out := run("America/Toronto", true)
	if got, _ := os.Readlink(filepath.Join(root, "etc/localtime")); got != root+"/usr/share/zoneinfo/America/Toronto" {
		t.Errorf("localtime -> %q (output %q)", got, out)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "etc/timezone")); string(b) != "America/Toronto\n" {
		t.Errorf("/etc/timezone = %q", b)
	}

	root, out = run("", true)
	if _, err := os.Lstat(filepath.Join(root, "etc/localtime")); err == nil || out != "" {
		t.Errorf("an empty zone touched the box (output %q)", out)
	}

	// No such zone and no tzdata to be had: one warning, nothing written.
	root, out = run("America/Toronto", false)
	if _, err := os.Lstat(filepath.Join(root, "etc/localtime")); err == nil || !strings.Contains(out, "could not set this host's timezone: America/Toronto") {
		t.Errorf("a failed tzdata install: output %q", out)
	}
}
