package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"

	"github.com/spf13/cobra"

	"bridge/internal/config"
	"bridge/internal/logx"
	"bridge/internal/platform"
	"bridge/internal/selfupdate"
)

func updateCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "update",
		Short: "Install the latest release in " + config.InstallDir() + " now and start the service with it",
		Long: "Asks ViaVeritas for the latest release for this computer, downloads it, checks it against its signed " +
			"checksums, and has it install itself: the program in " + config.InstallDir() + " is replaced and the " +
			"service starts again with it. The pairing, folders and settings stay. It works whether or not the " +
			"service runs, and replaces a developer's build too. Nothing is changed when the latest is installed already.",
		Args: cobra.NoArgs,
		RunE: runUpdate,
	}
}

func runUpdate(cmd *cobra.Command, _ []string) error {
	if err := platform.Require("updating the bridge"); err != nil {
		return err
	}
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	installed := config.InstalledVersion()
	apiURL := config.Defaults().APIBaseURL
	if c, err := config.Load(); err == nil && c.APIBaseURL != "" {
		apiURL = c.APIBaseURL
	}
	offer, err := selfupdate.Ask(ctx, apiURL, installed, runtime.GOOS, config.ReleaseArch())
	if err != nil {
		return fmt.Errorf("ask %s for the latest release: %w", apiURL, err)
	}
	if offer == nil {
		logx.Ok("bridge", "%s is installed: it is the latest release", installed)
		return nil
	}
	if installed == "" {
		logx.Info("bridge", "no bridge is installed in %s: installing %s", config.InstallDir(), offer.Version)
	} else {
		logx.Info("bridge", "updating %s to %s", installed, offer.Version)
	}

	if err := secureInstallDir(); err != nil {
		return err
	}
	// Inside the install folder, which only administrators may change.
	dir, err := os.MkdirTemp(config.InstallDir(), ".update-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	bin, stage, err := selfupdate.New(nil).Prepare(ctx, *offer, dir)
	if err != nil {
		return fmt.Errorf("%s couldn't be installed (%s): %w", offer.Version, stage, err)
	}

	putBack, err := setAsideWhileRunning()
	if err != nil {
		return err
	}
	// The new version installs itself: it knows its own installation best.
	install := exec.CommandContext(ctx, bin, "install")
	install.Stdin, install.Stdout, install.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := install.Run(); err != nil {
		putBack()
		return fmt.Errorf("%s didn't install itself: %w", offer.Version, err)
	}
	return nil
}

// setAsideWhileRunning renames the installed program out of the way when this
// process runs from it on Windows, which replaces no running program but
// renames one; the service removes it as it starts. putBack restores it when
// the new version didn't take its place.
func setAsideWhileRunning() (putBack func(), err error) {
	target := config.InstalledBinary()
	exe, err := runningBinary()
	if err != nil || runtime.GOOS != "windows" {
		return func() {}, nil
	}
	if same, _ := sameFile(exe, target); !same {
		return func() {}, nil
	}
	aside := selfupdate.AsidePath(target)
	_ = os.Remove(aside)
	if err := os.Rename(target, aside); err != nil {
		return nil, fmt.Errorf("set the running program aside: %w", err)
	}
	return func() {
		if _, err := os.Stat(target); os.IsNotExist(err) {
			_ = os.Rename(aside, target)
		}
	}, nil
}
