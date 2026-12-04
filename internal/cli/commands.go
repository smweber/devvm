package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/smweber/devvm/internal/config"
)

// machineArg builds the standard "one machine name" positional spec with
// completion.
func (a *App) machineArg(cmd *cobra.Command) {
	cmd.Args = cobra.ExactArgs(1)
	cmd.ValidArgsFunction = a.completeMachines
}

func (a *App) createCmd() *cobra.Command {
	var s createSpec
	c := &cobra.Command{
		Use:   "create [NAME]",
		Short: "Create a local smol VM or a Hetzner server, then set it up from a template",
		Long: "Create a local smol VM (or, with --backend hetzner, a Hetzner Cloud server,\n" +
			"which bills until 'devvm delete') and shape it with 'setup'. NAME and any\n" +
			"unset fields are prompted for on a terminal, seeded from the template; pass\n" +
			"them as flags/args to run non-interactively. Precedence: flag > --template >\n" +
			"[templates.default] > built-in; a server's placement also falls back to\n" +
			"[providers.hetzner] in devvm.toml, which names its ssh key.\n\n" +
			"Remote boxes and hubs are not created: add one to devvm.toml with\n" +
			"'devvm config add NAME --backend remote|hub --host H'; devvm connects to it\n" +
			"and never shapes it.",
		Args: cobra.MaximumNArgs(1),
		// `create HUB/NAME` is the one proxied leaf whose name exists nowhere
		// yet: the hub makes the VM, and with no --yes its huh form runs
		// there through the forwarded terminal. Without --template, --yes
		// resolves unset fields from the hub's own templates, deliberately:
		// they describe its VMs (hub.md §3). With --template the laptop
		// resolves it and sends every field explicitly (proxy.go).
		RunE: func(cmd *cobra.Command, args []string) error {
			// Refused here, before a HUB/NAME is proxied: the hub would
			// refuse it too, a round trip later.
			if err := checkCreateBackend(s.Backend); err != nil {
				return err
			}
			onHub := false
			if len(args) > 0 {
				_, _, onHub, _ = config.SplitHubName(args[0])
			}
			// HUB/NAME is a smol VM there, so the placement flags are
			// refused before the proxy rather than dropped on the hub.
			if onHub || s.Backend == config.BackendSmol {
				if err := s.refuseSmolPlacement(); err != nil {
					return err
				}
			}
			// A provider server is never on a hub (providers.md §6): there
			// is no exec to own there, so nothing for HUB/NAME to address.
			if config.IsProviderBackend(s.Backend) {
				if onHub {
					return fmt.Errorf("create %s --backend %s: a %s server is never on a hub; run 'devvm create NAME --backend %s' here",
						args[0], s.Backend, providerTitle(s.Backend), s.Backend)
				}
			}
			return a.hubOr(func(cmd *cobra.Command, args []string) error {
				if len(args) > 0 {
					s.Name = args[0]
				}
				return a.runCreate(s)
			})(cmd, args)
		},
	}
	f := c.Flags()
	f.StringVarP(&s.Backend, "backend", "b", "", "smol (default) or hetzner (a cloud server; asked on a terminal when [providers.*] is set)")
	f.StringVar(&s.ServerType, "server-type", "", "hetzner: server type (template server_type; default "+config.DefaultServerType+")")
	f.StringVar(&s.Location, "location", "", "hetzner: location (template, then [providers.hetzner]; default "+config.DefaultLocation+")")
	f.StringVar(&s.Image, "image", "", "hetzner: image name or id (template, then [providers.hetzner]; default "+config.DefaultImage+")")
	f.StringVarP(&s.Template, flagTemplate, "t", "", "template to create from (default: default)")
	addTemplateFlags(f, &s.tmplFlags, flagMemory, flagDisk, flagHook)
	f.BoolVarP(&s.Yes, "yes", "y", false, "don't prompt; resolve unset fields from flags, the template, then built-in defaults")
	_ = c.RegisterFlagCompletionFunc(flagTemplate, a.completeTemplates)
	return c
}

func (a *App) shellCmd() *cobra.Command {
	var transport string
	c := &cobra.Command{
		Use:   "shell NAME",
		Short: "Open a raw login shell (no tmux)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if ok, err := hubMachineArg(args); err != nil {
				return err
			} else if ok {
				return a.proxyInteractive(cmd, args, transport)
			}
			return a.runShell(args[0], transport)
		},
	}
	c.Flags().StringVar(&transport, "transport", "", "remote transport: ssh|mosh (default: the entry's transport)")
	a.machineArg(c)
	return c
}

func (a *App) attachCmd() *cobra.Command {
	var transport string
	c := &cobra.Command{
		Use:   "attach NAME",
		Short: "Attach to the persistent dev tmux session",
		RunE: func(cmd *cobra.Command, args []string) error {
			if ok, err := hubMachineArg(args); err != nil {
				return err
			} else if ok {
				return a.proxyInteractive(cmd, args, transport)
			}
			return a.runAttach(args[0], transport)
		},
	}
	c.Flags().StringVar(&transport, "transport", "", "remote transport: ssh|mosh (default: the entry's transport)")
	a.machineArg(c)
	return c
}

func (a *App) execCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "exec NAME CMD...",
		Short: "Run a command as the dev user",
		Long: "Run a command as the dev user in a login shell on the machine.\n" +
			"The command's exit status is devvm's, except 255 on a machine reached\n" +
			"over ssh: ssh itself uses 255 for \"cannot reach\", and it is reported as such.",
		Args:               cobra.ArbitraryArgs, // counted below, after a --help
		DisableFlagParsing: true,                // pass CMD's own flags through untouched
		RunE: func(cmd *cobra.Command, args []string) error {
			if args = leafArgs(args); wantsHelp(args) {
				return cmd.Help()
			}
			if len(args) < 2 {
				return fmt.Errorf("requires at least 2 arg(s), only received %d", len(args))
			}
			return a.hubOr(func(cmd *cobra.Command, args []string) error {
				return a.runExec(args[0], args[1:])
			})(cmd, args)
		},
	}
	return c
}

// portsCmd groups per-machine port forwarding: add/rm/list edit this host's
// saved forwards (<State>/ports/NAME, never the conf), up/down drive the live
// forwards.
func (a *App) portsCmd() *cobra.Command {
	c := &cobra.Command{Use: "ports", Short: "Manage a machine's port forwards"}

	var exact bool
	add := &cobra.Command{
		Use:   "add NAME HOST:GUEST",
		Short: "Save a forward host HOST -> guest GUEST and bring it up (auto-bumps on conflict)",
		Args:  cobra.ExactArgs(2),
		RunE:  func(cmd *cobra.Command, args []string) error { return a.runPort(args[0], args[1], exact) },
	}
	add.Flags().BoolVar(&exact, "exact", false, "never bump: a taken HOST port leaves the forward pending until it frees")
	rm := &cobra.Command{
		Use:   "rm NAME HOST:GUEST",
		Short: "Remove a configured forward + tear it down",
		Args:  cobra.ExactArgs(2),
		RunE:  func(cmd *cobra.Command, args []string) error { return a.runUnport(args[0], args[1]) },
	}
	list := &cobra.Command{
		Use:   "list [NAME]",
		Short: "List configured + live forwards; no NAME shows every machine",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return a.runPortsListAll()
			}
			return a.runPortsList(args[0])
		},
		ValidArgsFunction: a.completeMachines,
	}
	up := &cobra.Command{
		Use:   "up NAME",
		Short: "Bring up all configured forwards",
		RunE:  func(cmd *cobra.Command, args []string) error { return a.tunnelUp(args[0]) },
	}
	a.machineArg(up)
	down := &cobra.Command{
		Use:   "down NAME",
		Short: "Take the saved forwards down (back on the next attach, shell, start or ports up)",
		RunE:  func(cmd *cobra.Command, args []string) error { return a.tunnelDown(args[0]) },
	}
	a.machineArg(down)

	c.AddCommand(add, rm, list, up, down)
	return c
}

func (a *App) startCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "start NAME",
		Short: "Start the machine (backend-aware)",
		// A HUB/NAME start is proxied, then brings up this host's own
		// configured forwards (hub.md §3): the hub's start only knows the
		// hub's conf.
		RunE: func(cmd *cobra.Command, args []string) error {
			if ok, err := hubMachineArg(args); err != nil {
				return err
			} else if ok {
				return a.startHubMachine(cmd, args)
			}
			return a.runStart(args[0])
		},
	}
	a.machineArg(c)
	return c
}

func (a *App) stopCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "stop NAME",
		Short: "Stop the machine (backend-aware; a stopped Hetzner server still bills)",
		RunE:  a.hubOrStopForwards(func(cmd *cobra.Command, args []string) error { return a.runStop(args[0]) }),
	}
	a.machineArg(c)
	return c
}

func (a *App) deleteCmd() *cobra.Command {
	var yes bool
	c := &cobra.Command{
		Use:   "delete NAME",
		Short: "Delete a smol VM or Hetzner server devvm made, or HUB/NAME (an entry is 'config rm')",
		RunE:  func(cmd *cobra.Command, args []string) error { return a.runDelete(args[0], yes) },
	}
	c.Flags().BoolVarP(&yes, "yes", "y", false, "don't confirm")
	a.machineArg(c)
	c.ValidArgsFunction = a.completeDeletable
	return c
}

func (a *App) statusCmd() *cobra.Command {
	var verbose, plain, watch, local, exitOnEOF bool
	c := &cobra.Command{
		Use:   "status [NAME]",
		Short: "Machine status, grouped by backend; no NAME lists all machines",
		Long: "Show machine status. Without NAME, lists every machine grouped by backend\n" +
			"(smol, remote, hub, hetzner) with a live forward count. -v adds a lifecycle\n" +
			"track, live smol resource sizes, and per-machine forward detail. With NAME,\n" +
			"always shows full detail.\n" +
			"A remote box is probed first (a live ssh master, else a TCP connect: never a\n" +
			"login) and is reachable, unreachable, or ? when never probed or behind a\n" +
			"ProxyJump; -v says when and how it was last reached.\n" +
			"Machines on a hub are listed as HUB/NAME with the state the hub reports (each\n" +
			"hub is asked in parallel, with a short timeout; a hub that does not answer\n" +
			"shows its last listing as 'unreachable'). --local lists this host only: no hub\n" +
			"is read or dialed, and remote boxes show their last probe.\n" +
			"--plain emits one tab-separated\n" +
			"'name<TAB>backend<TAB>state<TAB>forwards<TAB>managed<TAB>verified' row per\n" +
			"machine (no headers or grouping) for scripts: backend is smol, remote, hub or\n" +
			"hetzner; state is one of running, stopped, starting, stopping, reachable,\n" +
			"unreachable, broken conf or ?; forwards is up:N, reconnecting:N, down (ports\n" +
			"configured, no daemon) or - (none configured); managed is managed (a smol VM\n" +
			"or server devvm made; one it did not make is not listed), shadowed (a\n" +
			"devvm.toml entry hiding a local smol VM of the same name) or - (entries, hubs,\n" +
			"and machines on a hub too old to say); verified is verified=<unix>:<how> or\n" +
			"verified=- for a remote box, - otherwise. Consumers should treat any other\n" +
			"token as unknown. A devvm.toml that does not parse fails status (non-zero);\n" +
			"under --watch it pauses the stream until the file parses again.\n" +
			"--plain --watch keeps running and re-emits the whole listing, blank-line\n" +
			"separated, whenever devvm changes a machine's state or a hub reports one (no\n" +
			"polling; remote boxes are probed at start and on 'devvm __refresh'). Changes\n" +
			"made behind devvm's back — 'smolvm machine stop' run directly, a VM crash —\n" +
			"are not observed; re-run a plain status on demand for those.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if watch && !plain {
				return fmt.Errorf("--watch requires --plain")
			}
			if watch && len(args) > 0 {
				return fmt.Errorf("--watch lists every machine; it does not take a NAME")
			}
			if local && len(args) > 0 {
				return fmt.Errorf("--local lists every machine on this host; it does not take a NAME")
			}
			if watch {
				return a.runStatusWatch(cmd.Context(), local, exitOnEOF)
			}
			if plain {
				return a.runStatusPlain(local)
			}
			if len(args) == 0 {
				return a.runStatusAll(verbose, local)
			}
			return a.runStatus(args[0])
		},
		ValidArgsFunction: a.completeAnyMachine, // status takes a hub too
	}
	c.Flags().BoolVarP(&verbose, "verbose", "v", false, "expand lifecycle, live resources, and forwards")
	c.Flags().BoolVar(&plain, "plain", false, "machine-readable: 'name<TAB>backend<TAB>state<TAB>forwards<TAB>managed<TAB>verified' per line")
	c.Flags().BoolVar(&watch, "watch", false, "with --plain: re-emit the listing on every devvm-made change (event-driven, not polled)")
	c.Flags().BoolVar(&local, "local", false, "this host only: skip every hub (what a hub runs for its own callers)")
	// Hidden: the laptop's hub watch pipe sets it (hublist.go). Opt-in only,
	// so the menu bar app's own watch child (stdin /dev/null: EOF at once)
	// and an interactive user are untouched.
	c.Flags().BoolVar(&exitOnEOF, strings.TrimPrefix(statusExitFlag, "--"), false, "with --watch: exit when stdin reaches EOF (for a watcher held over ssh)")
	_ = c.Flags().MarkHidden(strings.TrimPrefix(statusExitFlag, "--"))
	return c
}

// keysCmd groups authorized_keys management for remote machines (host-side over
// one exec; see internal/keys). NAME is the first positional of each leaf.
func (a *App) keysCmd() *cobra.Command {
	c := &cobra.Command{Use: "keys", Short: "Manage a machine's authorized SSH keys"}

	add := &cobra.Command{
		Use:   "add NAME [github:USER | FILE | KEY...]",
		Short: "Add public keys (remote machines); no spec adds this host's ~/.ssh/id_*.pub",
		Long: "Add public keys to the machine's ~/.ssh/authorized_keys: github:USER's keys\n" +
			"(commented USER@github), the keys in FILE, or one key typed inline. With no\n" +
			"spec, this host's own ~/.ssh/id_*.pub. A key with no comment gets this\n" +
			"host's short hostname; a key already there is not added twice.",
		Args: cobra.ArbitraryArgs, // counted below, after a retired flag's refusal
		RunE: func(cmd *cobra.Command, args []string) error {
			// Retired: a spec, not a flag, since flags parse like any leaf's.
			if cmd.Flags().Changed("from-github") {
				return fmt.Errorf("--from-github is gone: use 'devvm keys add NAME github:USER'")
			}
			if len(args) < 1 {
				return fmt.Errorf("requires at least 1 arg(s), only received 0")
			}
			return a.hubOr(func(cmd *cobra.Command, args []string) error {
				return a.runAuthorizeKey(args[0], args[1:])
			})(cmd, args)
		},
		ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			if len(args) == 0 {
				return a.completeMachines(cmd, args, toComplete)
			}
			return nil, cobra.ShellCompDirectiveDefault // a key file
		},
	}
	// Kept only to refuse it. NoOptDefVal: a bare --from-github, or one
	// followed by USER as a positional, refuses with the same line.
	add.Flags().String("from-github", "", "retired: use github:USER")
	add.Flags().Lookup("from-github").NoOptDefVal = "USER"
	_ = add.Flags().MarkHidden("from-github")
	list := &cobra.Command{
		Use:   "list NAME",
		Short: "List authorized keys (remote machines)",
		RunE:  a.hubOr(func(cmd *cobra.Command, args []string) error { return a.runKeys(args[0]) }),
	}
	a.machineArg(list)
	rm := &cobra.Command{
		Use:               "rm NAME PATTERN",
		Short:             "Remove one key by fingerprint, comment, or key-line substring",
		Args:              cobra.ExactArgs(2),
		RunE:              a.hubOr(func(cmd *cobra.Command, args []string) error { return a.runRevokeKey(args[0], args[1]) }),
		ValidArgsFunction: a.completeMachines,
	}

	c.AddCommand(add, list, rm)
	return c
}
