package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"github.com/kardianos/service"
	"github.com/spf13/cobra"

	"bridge/internal/config"
	"bridge/internal/control"
	"bridge/internal/logx"
	"bridge/internal/pair"
	"bridge/internal/platform"
	"bridge/internal/safefs"
	"bridge/internal/setupui"
	"bridge/internal/watch"
)

func runInstall(cmd *cobra.Command, _ []string) error {
	code, apiURL, err := pairFlags(cmd)
	if err != nil {
		return err
	}
	if err := platform.Require("installing the bridge service"); err != nil {
		return err
	}
	if code != "" {
		// This copy may run from anywhere (the one-line install's temporary
		// folder): the pairing belongs in the settings the service reads.
		config.SetPath(filepath.Join(config.InstallDir(), "config.json"))
		id, err := pairedIn(config.InstallDir())
		if err != nil {
			return fmt.Errorf("read the installed bridge's settings: %w", err)
		}
		if id != "" {
			return &exitError{exitPairedAlready, fmt.Errorf("the bridge in %s is paired already (bridge %s); nothing was changed. "+
				"To pair it with this code instead, run: %s", config.InstallDir(), id, installedCommand("pair "+code))}
		}
	}
	force, _ := cmd.Flags().GetBool("force")
	migrateFrom, _ := cmd.Flags().GetString("migrate-from")
	if err := installService(force, migrateFrom); err != nil {
		return err
	}
	if code == "" {
		return nil
	}
	return pairInstalled(apiURL, code)
}

// installService copies the program into the install folder, and registers
// and starts its service.
func installService(force bool, migrateFrom string) error {
	if err := installProgram(force, migrateFrom); err != nil {
		return err
	}
	if _, err := config.Update(func(c *config.Config) error {
		if c.BridgeID == "" || c.BridgePort != 0 {
			return config.ErrUnchanged
		}
		return ensurePort(c)
	}); err != nil {
		return err
	}
	s, err := service.New(&program{}, svcConfig)
	if err != nil {
		return err
	}
	if err := s.Install(); err != nil {
		if !strings.Contains(err.Error(), "already exists") {
			return err
		}
		logx.Warn("bridge", "service already installed (%v); replacing it", err)
		if rerr := reinstallService(s); rerr != nil {
			return fmt.Errorf("replace existing service: %w", rerr)
		}
		logx.Ok("bridge", "replaced existing service installation")
	}

	// Open the Windows Firewall for inbound LAN connections. Best-effort: a
	// failure must not fail the install (operator can add the rule by hand).
	// No-op on macOS/Linux. Runs before Start() so the listener is reachable
	// as soon as it comes up.
	if ferr := platform.Current().EnsureFirewallRule(); ferr != nil {
		logx.Warn("bridge", "could not add the Windows Firewall rule (%v); the "+
			"bridge may be unreachable from the LAN — add an inbound allow rule "+
			"for %q manually, or re-run `bridge install`", ferr, platform.Current().FirewallRuleName())
	} else {
		logx.Ok("bridge", "firewall rule %q is in place", platform.Current().FirewallRuleName())
	}

	if serr := s.Start(); serr != nil {
		logx.Warn("bridge", "service registered but did not start now (it will start on boot, and `pair` will start it): %v", serr)
	} else {
		logx.Ok("bridge", "service started")
	}
	return nil
}

func runConfigure(cmd *cobra.Command, _ []string) error {
	if err := platform.Require("saving the bridge configuration"); err != nil {
		return err
	}

	var before config.Config
	cfg, err := config.Update(func(cfg *config.Config) error {
		// Pristine snapshot for change detection. Config has a slice field
		// (AllowedOrigin), so compare with reflect.DeepEqual, not ==.
		before = *cfg

		// Bridge HTTP API port: explicit flag wins, else the existing config's
		// port, else a random free port. The only port the bridge binds.
		bridgePort, err := selectPort(cmd, "bridge-port", cfg.BridgePort, 6500, 7500, "0.0.0.0", "selected random free bridge port")
		if err != nil {
			return err
		}
		cfg.BridgePort = bridgePort

		if cmd.Flags().Changed("scan-interval") {
			v, _ := cmd.Flags().GetInt("scan-interval")
			if v < 1 {
				return fmt.Errorf("--scan-interval must be >= 1 second")
			}
			cfg.ScanIntervalSeconds = v
		}
		if cmd.Flags().Changed("include-hidden") {
			v, _ := cmd.Flags().GetBool("include-hidden")
			cfg.IncludeHidden = v
		}
		if cmd.Flags().Changed("log-dir") {
			v, _ := cmd.Flags().GetString("log-dir")
			if v = strings.TrimSpace(v); v != "" {
				abs, aerr := filepath.Abs(v)
				if aerr != nil {
					return fmt.Errorf("resolve --log-dir %q: %w", v, aerr)
				}
				// Its log would sync with the folder, and change at every scan.
				if f, ok := cfg.FolderHolding(abs); ok {
					return fmt.Errorf("--log-dir %s is in %q, which is synced: choose a folder apart from it", abs, f.Name)
				}
				// The service writes there as root: only administrators may
				// change what lies on the way to it.
				if err := safefs.SecureLogDir(abs); err != nil {
					return fmt.Errorf("--log-dir %s: %w", abs, err)
				}
				cfg.LogDirectory = abs
			} else {
				cfg.LogDirectory = "" // reset to default (<exe-dir>/logs)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	logx.Ok("bridge", "configured port=%d", cfg.BridgePort)

	if !reflect.DeepEqual(cfg, before) {
		restartOrStartService("service restarted to apply new config")
	} else {
		logx.Ok("bridge", "no configuration changes; service left running")
	}
	return nil
}

func runUninstall(_ *cobra.Command, _ []string) error {
	if err := platform.Require("uninstalling the bridge service"); err != nil {
		return err
	}
	s, err := service.New(&program{}, svcConfig)
	if err != nil {
		return err
	}
	if serr := platform.Current().StopService(s, svcConfig.Name); serr != nil {
		// Not running / not loaded is fine — we're tearing it down anyway.
		logx.Info("bridge", "service not running or already stopped (%v); proceeding to uninstall", serr)
	} else {
		logx.Ok("bridge", "service stopped")
	}
	if uerr := s.Uninstall(); uerr != nil {
		return uerr
	}
	logx.Ok("bridge", "service uninstalled")

	// Best-effort firewall-rule cleanup. A leftover rule is harmless (nothing
	// listens once the service is gone), so a failure is logged, not fatal.
	// No-op on macOS/Linux.
	if ferr := platform.Current().RemoveFirewallRule(); ferr != nil {
		logx.Warn("bridge", "could not remove the Windows Firewall rule %q (%v); "+
			"you may delete it manually", platform.Current().FirewallRuleName(), ferr)
	} else {
		logx.Ok("bridge", "firewall rule %q removed", platform.Current().FirewallRuleName())
	}
	return nil
}

func runPair(cmd *cobra.Command, args []string) error {
	apiURL, _ := cmd.Flags().GetString("api-url")
	if err := platform.Require("saving the bridge configuration"); err != nil {
		return err
	}
	code, err := pairingCode(cmd, args)
	if err != nil {
		return err
	}
	claimed, err := claimAndSave(apiURL, code)
	if err != nil {
		return err
	}
	urls := claimed.urls
	fmt.Printf("Paired. Bridge ID: %s\n", claimed.cfg.BridgeID)
	if urls.BridgeBaseURL != "" {
		fmt.Printf("Bridge API at %s\n", urls.BridgeBaseURL)
	}
	if urls.BridgeMdnsBaseURL != "" {
		fmt.Printf("Also reachable via %s (mDNS)\n", urls.BridgeMdnsBaseURL)
	}
	if urls.BridgeTLSBaseURL != "" {
		fmt.Printf("HTTPS URL: %s\n", urls.BridgeTLSBaseURL)
	}
	return nil
}

// paired is what a claim leaves: the saved config, the addresses the bridge
// gave, and the name ViaVeritas gave it.
type paired struct {
	cfg  config.Config
	urls pair.LANURLs
	name string
}

// claimAndSave claims code with the API at apiURL (the default one when
// empty), saves the pairing in the config, and restarts the service so it
// starts on it.
func claimAndSave(apiURL, code string) (paired, error) {
	if strings.TrimSpace(apiURL) == "" {
		apiURL = config.Defaults().APIBaseURL
	}
	cfg := config.LoadOrDefaults()
	// Its address on the network goes with the claim, so it needs a port first.
	if err := ensurePort(&cfg); err != nil {
		return paired{cfg: cfg}, err
	}

	urls := pair.GuessLANURLs(cfg)

	claimCfg, name, err := pair.Claim(apiURL, code, urls.BridgeBaseURL)
	if err != nil {
		return paired{cfg: cfg, urls: urls}, err
	}

	// Paired with another organization: what it kept of the one before
	// (queued telemetry, crash reports, its log, the file index) isn't the new
	// one's to see. The service holds them, so it stops first.
	if before := config.LoadOrDefaults(); before.BridgeID != "" && before.OrganizationID != claimCfg.OrganizationID {
		if err := stopService(); err != nil {
			return paired{cfg: cfg, urls: urls}, fmt.Errorf("the service must stop before the bridge joins another organization: %w", err)
		}
		forgetOrganization(before)
	}

	cfg, err = config.Update(func(c *config.Config) error {
		if c.BridgePort == 0 {
			c.BridgePort = cfg.BridgePort
		}
		c.APIBaseURL = claimCfg.APIBaseURL
		c.GatewayURL = claimCfg.GatewayURL
		c.BridgeID = claimCfg.BridgeID
		c.OrganizationID = claimCfg.OrganizationID
		c.ClientID = claimCfg.ClientID
		c.ClientSecret = claimCfg.ClientSecret
		c.SigningKey = claimCfg.SigningKey
		c.AllowedOrigin = claimCfg.AllowedOrigin
		// TLS provisioning info — empty until ACME succeeds; the cert arrives
		// later via heartbeat.
		c.TLSDomain = claimCfg.TLSDomain
		c.Subdomain = claimCfg.Subdomain
		return nil
	})
	if err != nil {
		return paired{cfg: cfg, urls: urls}, err
	}

	restartOrStartService("service restarted to apply new config")
	return paired{cfg: cfg, urls: urls, name: name}, nil
}

// pairingCode is the code given, or with none or "-", the first line of
// standard input: the setup page passes it so, keeping it off the command
// line other accounts can read.
func pairingCode(cmd *cobra.Command, args []string) (string, error) {
	if len(args) == 1 && args[0] != "-" {
		return strings.TrimSpace(args[0]), nil
	}
	line, err := bufio.NewReader(io.LimitReader(cmd.InOrStdin(), 256)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("reading the pairing code: %w", err)
	}
	code := strings.TrimSpace(line)
	if code == "" {
		return "", errors.New("no pairing code: give it, or write it to standard input")
	}
	return code, nil
}

// forgetOrganization drops what the bridge kept while paired with the
// organization before: its queued telemetry and crash report, the file index,
// and its log, moved where the bridge's log source doesn't read.
func forgetOrganization(before config.Config) {
	for _, name := range []string{"events.jsonl", "crash.log"} {
		if err := os.Remove(filepath.Join(config.Dir(), name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			logx.Warn("pair", "could not drop %s: %v", name, err)
		}
	}
	if err := watch.ResetIndex(); err != nil {
		logx.Warn("pair", "could not clear the file index: %v", err)
	}
	if err := logx.RotateFile(before.LogFile()); err != nil {
		logx.Warn("pair", "could not set the earlier log aside: %v", err)
	}
	logx.Info("pair", "joined another organization: the earlier one's telemetry, file index and log are set aside")
}

func runSetup(_ *cobra.Command, _ []string) error { return launchSetupUI() }

// launchSetupUI runs the operator-facing web wizard — behavior of both the
// `setup` subcommand and the bare (no-argument) binary.
func launchSetupUI() error {
	if err := platform.Require("running the setup wizard"); err != nil {
		return err
	}
	// Ctrl+C cleanly stops the local server.
	ctx, stop := signalContext()
	defer stop()
	return setupui.Serve(ctx, setupui.Hooks{ServiceState: serviceState})
}

// serviceState is the service manager's word on the bridge's service.
func serviceState() string {
	s, err := service.New(&program{}, svcConfig)
	if err != nil {
		return "unknown"
	}
	st, err := s.Status()
	if errors.Is(err, service.ErrNotInstalled) {
		return "not_installed"
	}
	if err != nil {
		return "unknown"
	}
	switch st {
	case service.StatusRunning:
		return "running"
	case service.StatusStopped:
		return "stopped"
	}
	return "unknown"
}

// runRestart stops the service and starts it again: it picks up its settings
// and scans its folder at once.
func runRestart(_ *cobra.Command, _ []string) error {
	if err := platform.Require("restarting the bridge service"); err != nil {
		return err
	}
	s, err := service.New(&program{}, svcConfig)
	if err != nil {
		return err
	}
	if serr := platform.Current().StopService(s, svcConfig.Name); serr != nil {
		logx.Info("bridge", "service wasn't running (%v); starting it", serr)
	}
	if err := s.Start(); err != nil {
		return fmt.Errorf("start the service: %w", err)
	}
	logx.Ok("bridge", "service restarted")
	return nil
}

func runStatus(_ *cobra.Command, _ []string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	kv := func(k, v string, quoted bool) {
		key := logx.Key(fmt.Sprintf("%-10s", k))
		var val string
		if quoted {
			val = logx.Str(strconv.Quote(v))
		} else {
			val = logx.Scalar(v)
		}
		fmt.Printf("%s = %s\n", key, val)
	}
	section := func(name string) {
		fmt.Println()
		fmt.Println(logx.Heading("[" + name + "]"))
	}

	linked := "false"
	if cfg.BridgeID != "" {
		linked = "true"
	}
	credentials := "absent"
	if cfg.ClientSecret != "" {
		credentials = "present"
	}
	signingKey := "absent (download links fail until the next heartbeat brings it)"
	if cfg.SigningKey != "" {
		signingKey = "present"
	}
	urls := pair.GuessLANURLs(cfg)

	fmt.Println(logx.Comment("# bridge status"))
	section("pairing")
	kv("linked", linked, false)
	kv("bridge_id", cfg.BridgeID, true)
	kv("credentials", credentials, true)
	kv("signing_key", signingKey, true)
	kv("organization", cfg.OrganizationID, true)
	kv("api", cfg.APIBaseURL, true)
	gateway := cfg.GatewayURL
	if cfg.BridgeID != "" && gateway == "" {
		gateway = "none: pair the bridge again, or nothing from ViaVeritas reaches it"
	}
	kv("gateway", gateway, true)
	section("serving")
	kv("bind", cfg.BridgeAddr(), true)
	for _, f := range cfg.Folders {
		kv("folder", f.Name+" = "+f.Path, true)
	}
	kv("lan_url", urls.BridgeBaseURL, true)
	kv("mdns_url", urls.BridgeMdnsBaseURL, true)
	kv("tls_url", urls.BridgeTLSBaseURL, true)
	section("heartbeat")
	kv("last_beat", cfg.LastHeartbeatAt, true)
	section("watch")
	kv("scan_every", cfg.ScanInterval().String(), false)
	kv("hidden", strconv.FormatBool(cfg.IncludeHidden), false)
	section("config")
	kv("path", config.Path(), true)
	kv("logs", cfg.LogFile(), true)
	section("features")
	for _, f := range config.Built {
		kv(string(f), featureState(cfg, f), false)
	}
	if cfg.RemotePaused {
		kv("remote", "paused", false)
	}
	section("service")
	if st, err := control.Ask(); err == nil {
		connection := "not connected"
		if st.Socket.Connected {
			connection = "connected since " + st.Socket.Since
		} else if st.Socket.Error != "" {
			connection = "not connected: " + st.Socket.Error
		}
		kv("connection", connection, true)
		kv("streams", strconv.Itoa(len(st.Streams)), false)
	} else {
		kv("running", "false", false)
	}
	return nil
}

func runPreview(cmd *cobra.Command, _ []string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	plan, err := watch.Preview(cmd.Context(), cfg)
	if err != nil {
		return err
	}

	kv := func(k, v string) {
		fmt.Printf("%s = %s\n", logx.Key(fmt.Sprintf("%-10s", k)), logx.Scalar(v))
	}

	fmt.Println(logx.Comment("# bridge sync preview"))
	fmt.Println()
	fmt.Println(logx.Heading("[preview]"))
	kv("mode", plan.Mode)
	if plan.Mode == "skip" {
		kv("reason", plan.Reason)
		return nil
	}
	index := "present"
	if !plan.IndexFound {
		index = "missing"
	}
	kv("folders", strings.Join(plan.Folders, ", "))
	if len(plan.Unavailable) > 0 {
		kv("unreadable", strings.Join(plan.Unavailable, ", ")+" (their files stay as they were)")
	}
	kv("index", index)
	kv("index_path", watch.IndexPath())
	kv("indexed", strconv.Itoa(plan.Indexed))
	kv("skipped", strconv.Itoa(plan.Skipped))
	kv("left_out", strconv.Itoa(plan.LeftOut))
	kv("created", strconv.Itoa(plan.Created))
	kv("modified", strconv.Itoa(plan.Modified))
	kv("deleted", strconv.Itoa(plan.Deleted))
	kv("total", strconv.Itoa(plan.Total))
	kv("scan_took", plan.ScanTook.String())
	if plan.Mode == "none" && plan.Indexed > 0 {
		fmt.Println()
		fmt.Println(logx.Comment(fmt.Sprintf("# nothing to upload: index.txt already lists all %d file(s).", plan.Indexed)))
		fmt.Println(logx.Comment("# if these files are missing in API, run: bridge resync"))
	}
	if plan.Skipped > 0 {
		fmt.Println()
		fmt.Println(logx.Comment(fmt.Sprintf("# WARNING: %d entr%s under the data root were unreadable and skipped — check folder permissions/ownership.", plan.Skipped, map[bool]string{true: "y", false: "ies"}[plan.Skipped == 1])))
	}
	return nil
}

func runResync(_ *cobra.Command, _ []string) error {
	if err := platform.Require("resetting the sync index"); err != nil {
		return err
	}
	if err := watch.ResetIndex(); err != nil {
		return fmt.Errorf("could not reset the sync index: %w", err)
	}
	logx.Ok("watch", "sync index cleared (%s) — the running service re-sends the full inventory on its next scan", watch.IndexPath())
	fmt.Println("Sync index cleared. The bridge will re-send every file on its next scan (within one scan interval).")
	return nil
}
