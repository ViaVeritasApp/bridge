// Command bridge keeps a folder in sync with ViaVeritas Files and serves it on the LAN.
package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/kardianos/service"
	"github.com/spf13/cobra"

	"bridge/internal/config"
	"bridge/internal/logx"
	"bridge/internal/platform"
)

func main() {
	root := &cobra.Command{Use: "bridge"}
	root.SilenceErrors = true
	root.SilenceUsage = true

	// Global --config overrides the config path for this invocation. Resolved
	// to absolute so a relative value is taken from the CWD, not the state dir.
	root.PersistentFlags().String("config", "", "path to config.json (default: <exe-dir>/config.json)")
	root.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		v, _ := cmd.Flags().GetString("config")
		if v = strings.TrimSpace(v); v != "" {
			abs, err := filepath.Abs(v)
			if err != nil {
				return fmt.Errorf("resolve --config %q: %w", v, err)
			}
			config.SetPath(abs)
		} else {
			warnLegacyState(cmd)
		}
		return nil
	}

	installCmd := &cobra.Command{
		Use:   "install",
		Short: "Install the bridge in " + config.InstallDir() + " and run it as a system service",
		RunE:  runInstall,
	}
	installCmd.Flags().Bool("force", false, "replace an installed bridge even when it is newer")
	installCmd.Flags().String("migrate-from", "", "bring in the pairing and synced folders of a bridge set up in this folder; its remote features, run_as, log sources and notices start from their defaults")
	root.AddCommand(installCmd)

	root.AddCommand(&cobra.Command{
		Use:   "restart",
		Short: "Stop the bridge service and start it again",
		RunE:  runRestart,
	})

	root.AddCommand(&cobra.Command{
		Use:   "version",
		Short: "Print this program's version",
		Run:   func(*cobra.Command, []string) { fmt.Println(config.DefaultVersion) },
	})

	configureCmd := &cobra.Command{
		Use:   "configure",
		Short: "Set the bridge's port, scan interval, hidden files and log folder",
		RunE:  runConfigure,
	}
	configureCmd.Flags().Int("bridge-port", 0, "port the bridge HTTP API binds (random free 6500-7500 if unset)")
	configureCmd.Flags().Int("scan-interval", 0, "file-watch stat-scan interval in seconds (default 15; kept if omitted)")
	configureCmd.Flags().Bool("include-hidden", false, "include dotfiles/hidden dirs in file-watch (default false)")
	configureCmd.Flags().String("log-dir", "", "directory for service log files (empty resets to <exe-dir>/logs)")
	root.AddCommand(configureCmd)

	featuresCmd := &cobra.Command{
		Use:   "features",
		Short: "List what this bridge does, and switch each on or off on this computer",
	}
	featuresCmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List its features: on here, in ViaVeritas, and so whether they run",
		Args:  cobra.NoArgs,
		RunE:  runFeatureList,
	})
	featuresCmd.AddCommand(&cobra.Command{
		Use:   "enable <feature>",
		Short: "Let a feature run on this computer (ViaVeritas can still switch it off)",
		Args:  cobra.ExactArgs(1),
		RunE:  runFeatureSet(true),
	})
	featuresCmd.AddCommand(&cobra.Command{
		Use:   "disable <feature>",
		Short: "Stop a feature on this computer, whatever ViaVeritas says",
		Args:  cobra.ExactArgs(1),
		RunE:  runFeatureSet(false),
	})
	root.AddCommand(featuresCmd)
	root.AddCommand(updatesCommand())
	root.AddCommand(logSourcesCommand())

	root.AddCommand(&cobra.Command{
		Use:   "pause",
		Short: "Pause all remote access (terminal, commands, connections into the network, logs) until resumed",
		Args:  cobra.NoArgs,
		RunE:  runPause(true),
	})
	root.AddCommand(&cobra.Command{
		Use:   "resume",
		Short: "Resume remote access, as each feature's switches allow",
		Args:  cobra.NoArgs,
		RunE:  runPause(false),
	})

	sessionsCmd := &cobra.Command{
		Use:   "sessions",
		Short: "List or end what ViaVeritas has open on this computer",
	}
	sessionsCmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List the streams open now, and who opened them",
		Args:  cobra.NoArgs,
		RunE:  runSessionsList,
	})
	sessionsCmd.AddCommand(&cobra.Command{
		Use:   "end <id>",
		Short: "End one of them",
		Args:  cobra.ExactArgs(1),
		RunE:  runSessionsEnd,
	})
	sessionsCmd.AddCommand(&cobra.Command{
		Use:   "run-as <user|system>",
		Short: "Run terminals and commands from ViaVeritas as the person signed in here (user) or the administrator (system)",
		Args:  cobra.ExactArgs(1),
		RunE:  runSessionsRunAs,
	})
	sessionsCmd.AddCommand(&cobra.Command{
		Use:   "notices <on|off>",
		Short: "Say on this computer's screen when ViaVeritas opens a terminal or runs a command",
		Args:  cobra.ExactArgs(1),
		RunE:  runSessionsNotices,
	})
	root.AddCommand(sessionsCmd)

	folderCmd := &cobra.Command{
		Use:   "folder",
		Short: "List, add, rename or remove the folders it syncs",
	}
	folderCmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List the folders it syncs",
		Args:  cobra.NoArgs,
		RunE:  runFolderList,
	})
	folderAdd := &cobra.Command{
		Use:   "add <path>",
		Short: "Sync one more folder, apart from those synced already",
		Args:  cobra.ExactArgs(1),
		RunE:  runFolderAdd,
	}
	folderAdd.Flags().String("name", "", "its name in Files (default: the folder's own)")
	folderCmd.AddCommand(folderAdd)
	folderCmd.AddCommand(&cobra.Command{
		Use:   "rename <name|path> <new name>",
		Short: "Change a folder's name in Files (its files move there, nothing on disk changes)",
		Args:  cobra.ExactArgs(2),
		RunE:  runFolderRename,
	})
	folderCmd.AddCommand(&cobra.Command{
		Use:   "remove <name|path>",
		Short: "Stop syncing a folder (its files leave Files, nothing on disk changes)",
		Args:  cobra.ExactArgs(1),
		RunE:  runFolderRemove,
	})
	root.AddCommand(folderCmd)

	root.AddCommand(&cobra.Command{
		Use:   "uninstall",
		Short: "Stop and remove the system service",
		RunE:  runUninstall,
	})

	pairCmd := &cobra.Command{
		Use:   "pair [code]",
		Short: "Claim a pairing code and persist config (with no code, or -, it is read from standard input)",
		Args:  cobra.MaximumNArgs(1),
		RunE:  runPair,
	}
	pairCmd.Flags().String("api-url", "", "API base URL (default "+config.Defaults().APIBaseURL+")")
	root.AddCommand(pairCmd)

	root.AddCommand(&cobra.Command{
		Use:   "setup",
		Short: "Open a guided web wizard for non-technical operators (configure → install → pair)",
		RunE:  runSetup,
	})

	// Internal entrypoint the OS service manager invokes (see
	// svcConfig.Arguments). Hidden: operators never type this.
	root.AddCommand(&cobra.Command{
		Use:    "service",
		Short:  "Run the bridge as the system service (internal; used by the service manager)",
		Hidden: true,
		RunE:   func(_ *cobra.Command, _ []string) error { return runServiceProcess() },
	})

	root.AddCommand(&cobra.Command{
		Use:   "status",
		Short: "Print current config and connectivity",
		RunE:  runStatus,
	})

	root.AddCommand(&cobra.Command{
		Use:   "preview",
		Short: "Show what the next sync would upload (no changes made)",
		RunE:  runPreview,
	})

	root.AddCommand(&cobra.Command{
		Use:   "resync",
		Short: "Clear the sync index so every file is re-sent on the next scan",
		RunE:  runResync,
	})

	logsCmd := &cobra.Command{
		Use:   "logs",
		Short: "Stream the service log in real time (Ctrl+C to stop)",
		RunE:  runLogs,
	}
	logsCmd.Flags().IntP("lines", "n", 50, "lines of existing log to show before following")
	logsCmd.Flags().Bool("follow", true, "keep streaming new log lines (Ctrl+C to stop)")
	root.AddCommand(logsCmd)

	// No subcommand. New installs invoke `service` explicitly, so this path
	// means either (a) a human ran the bare binary → open the setup wizard, or
	// (b) an OLD install whose unit predates the explicit arg → run the service.
	// service.Interactive() reports false only under a service manager
	// (independent of argv), so it distinguishes the two and keeps old
	// deployments working after an in-place binary upgrade.
	if len(os.Args) < 2 {
		if _, err := service.New(&program{}, svcConfig); err == nil && !service.Interactive() {
			if rerr := runServiceProcess(); rerr != nil {
				fmt.Fprintln(os.Stderr, rerr)
				os.Exit(1)
			}
			return
		}
		os.Exit(runBare())
	}

	if err := root.Execute(); err != nil {
		if !errors.Is(err, platform.ErrNotElevated) {
			logx.Error("bridge", "%v", err)
		}
		os.Exit(1)
	}
}

// warnLegacyState tells whoever runs a command from the folder of a bridge set
// up before installs copied themselves that the command reads the
// installation's settings, not those its service runs on.
func warnLegacyState(cmd *cobra.Command) {
	switch cmd.Name() {
	case "version", "service", "help", "completion":
		return
	case "install":
		if from, _ := cmd.Flags().GetString("migrate-from"); from != "" {
			return
		}
	}
	dir := config.LegacyState()
	if dir == "" {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		exe = "bridge"
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	run := "sudo " + quote(exe) + " install --migrate-from " + quote(dir)
	if runtime.GOOS == "windows" {
		run = `"` + exe + `" install --migrate-from "` + dir + `", from a prompt run as administrator`
	}
	logx.Warn("bridge", "%s holds the settings of a bridge set up there, which a service running the program from there reads; "+
		"this command reads and changes those in %s. Bring them in first: %s", dir, config.InstallDir(), run)
}

// runBare is a person running the program with no arguments: a double-click
// in Finder, Explorer or a file manager, or `bridge` typed in a terminal. It
// runs the setup wizard as root/Administrator in a terminal window, asking for
// the password there first when it needs it (see platform.StartSetup), and
// returns the exit code.
func runBare() int {
	if done, code := platform.StartSetup(); done {
		if code != 0 && code != 130 {
			waitForEnter()
		}
		return code
	}
	if err := launchSetupUI(); err != nil {
		if !errors.Is(err, platform.ErrNotElevated) {
			logx.Error("bridge", "%v", err)
		}
		waitForEnter()
		return 1
	}
	return 0
}

// waitForEnter keeps a terminal window a double-click opened from closing on
// an error before it can be read.
func waitForEnter() {
	if !platform.IsTerminal(os.Stdin) {
		return
	}
	fmt.Fprint(os.Stderr, "\n  Press Enter to exit.")
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
}
