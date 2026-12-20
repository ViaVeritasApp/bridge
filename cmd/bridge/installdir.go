package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"bridge/internal/config"
	"bridge/internal/logx"
	"bridge/internal/safefs"
	"bridge/internal/selfupdate"
)

// What a bridge set up beside its program brings into the installation with
// its pairing: its file index and its certificate.
var stateFiles = []string{"index.txt", filepath.Join("tls", "cert.pem"), filepath.Join("tls", "key.pem"), filepath.Join("tls", "meta.json")}

// installProgram puts this program where the service runs it
// (config.InstalledBinary), so wherever it was unpacked doesn't matter. The
// install folder and the folders above it are made the administrators' before
// anything is copied, and what an update left there is removed. A newer
// installed version is kept unless force. migrateFrom, when given, is the
// folder of a bridge set up beside its program: its pairing and synced
// folders come along.
func installProgram(force bool, migrateFrom string) error {
	exe, err := runningBinary()
	if err != nil {
		return fmt.Errorf("locate this program: %w", err)
	}
	dir, target := config.InstallDir(), config.InstalledBinary()
	if err := secureInstallDir(); err != nil {
		return err
	}
	same, _ := sameFile(exe, target)
	installed := config.InstalledVersion()
	if !same && installed != "" && !force && config.CompareVersions(installed, config.DefaultVersion) > 0 {
		return fmt.Errorf("a newer bridge (%s) is installed in %s: run that one, or pass --force to replace it with %s",
			installed, dir, config.DefaultVersion)
	}

	// Windows can't replace a program that runs; elsewhere it's tidier stopped too.
	if err := stopService(); err != nil {
		logx.Warn("bridge", "could not stop the service: %v", err)
	}
	for _, p := range selfupdate.Leftovers(dir, target) {
		if err := os.RemoveAll(p); err != nil {
			if p == selfupdate.AsidePath(target) {
				// `bridge update` still runs from it: the service removes it as it starts.
				continue
			}
			return fmt.Errorf("remove %s: %w", p, err)
		}
	}
	if !same {
		if err := replaceFile(exe, target, 0o755); err != nil {
			return fmt.Errorf("copy the program to %s: %w", target, err)
		}
	}
	if err := config.WriteInstalledVersion(config.DefaultVersion); err != nil {
		return fmt.Errorf("record the installed version: %w", err)
	}
	if migrateFrom != "" {
		if err := migrateState(migrateFrom); err != nil {
			return err
		}
	}
	if err := secureInstallDir(); err != nil {
		return err
	}
	switch {
	case installed != "" && installed != config.DefaultVersion:
		logx.Ok("bridge", "updated %s from %s to %s", dir, installed, config.DefaultVersion)
	case !same:
		logx.Ok("bridge", "installed %s in %s", config.DefaultVersion, dir)
	}
	return nil
}

// publicNames are what everyone may read in the install folder: the program,
// its version and the log.
func publicNames() []string {
	return []string{filepath.Base(config.InstalledBinary()), "version", "logs"}
}

func secureInstallDir() error {
	_, err := safefs.SecureInstallDir(config.InstallDir(), publicNames(), true)
	return err
}

// migrateState brings a bridge set up beside its program (in from) into the
// installation: its pairing, certificate, file index and synced folders. What
// it let ViaVeritas do on this computer (remote features, the account sessions
// run as, the logs it reads, the notices) starts from the defaults again.
func migrateState(from string) error {
	from, err := filepath.Abs(from)
	if err != nil {
		return err
	}
	to := config.InstallDir()
	if sameDir(from, to) {
		return fmt.Errorf("%s is the install folder: name the folder the bridge was set up in", from)
	}
	if cur, err := config.Load(); err == nil && cur.BridgeID != "" {
		return fmt.Errorf("%s holds a paired bridge already: nothing was brought from %s", to, from)
	}
	src := filepath.Join(from, "config.json")
	if !safefs.Trusted(from) || !safefs.Trusted(src) {
		return fmt.Errorf("%s isn't an administrator's, is a link, or others may change it: nothing was brought from it", src)
	}
	f, _, err := safefs.OpenRead(src)
	if err != nil {
		return fmt.Errorf("read %s: %w", src, err)
	}
	b, err := io.ReadAll(io.LimitReader(f, 1<<20))
	f.Close()
	if err != nil {
		return fmt.Errorf("read %s: %w", src, err)
	}
	var old config.Config
	if err := json.Unmarshal(b, &old); err != nil {
		return fmt.Errorf("%s can't be read: %w", src, err)
	}
	if old.BridgeID == "" {
		return fmt.Errorf("%s holds no paired bridge", src)
	}
	folders := append([]config.Folder{}, old.Folders...)
	if len(old.Folders) == 0 && old.LegacyDataRoot != "" {
		root := old.LegacyDataRoot
		if !filepath.IsAbs(root) {
			root = filepath.Join(from, root)
		}
		folders = append(folders, config.Folder{Path: filepath.Clean(root)})
	}

	for _, name := range stateFiles {
		if err := copyTrusted(filepath.Join(from, name), filepath.Join(to, name)); err != nil {
			return err
		}
	}
	var left []string
	cfg, err := config.Update(func(c *config.Config) error {
		c.APIBaseURL, c.GatewayURL, c.BridgeID, c.OrganizationID = old.APIBaseURL, old.GatewayURL, old.BridgeID, old.OrganizationID
		c.ClientID, c.ClientSecret, c.SigningKey = old.ClientID, old.ClientSecret, old.SigningKey
		c.AllowedOrigin, c.TLSDomain, c.Subdomain = old.AllowedOrigin, old.TLSDomain, old.Subdomain
		if old.BridgePort != 0 {
			c.BridgePort = old.BridgePort
		}
		c.Features, c.PortalFeatures, c.RunAs, c.LogSources, c.HideSessionNotices = nil, nil, "", nil, false
		c.Folders, left = nil, nil
		for _, f := range folders {
			next, _, err := c.AddFolder(f.Path, f.Name)
			if err != nil {
				left = append(left, fmt.Sprintf("%s (%v)", f.Path, err))
				continue
			}
			*c = next
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("save the settings brought from %s: %w", from, err)
	}
	for _, l := range left {
		logx.Warn("bridge", "left out the synced folder %s: add it again with `bridge folder add` once it can be", l)
	}
	logx.Ok("bridge", "brought the pairing and %d synced folder(s) from %s: remote features, run_as, log sources and notices start from their defaults",
		len(cfg.Folders), from)
	return nil
}

// copyTrusted copies src, a plain file of an administrator's (root's), to dst;
// nothing when src isn't there.
func copyTrusted(src, dst string) error {
	if _, err := os.Lstat(src); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if !safefs.Trusted(src) {
		return fmt.Errorf("%s isn't an administrator's, is a link, or others may change it: nothing was brought", src)
	}
	in, _, err := safefs.OpenRead(src)
	if err != nil {
		return fmt.Errorf("read %s: %w", src, err)
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	return writeReplacing(in, dst, 0o600)
}

func sameDir(a, b string) bool {
	ia, err := os.Stat(a)
	if err != nil {
		return false
	}
	ib, err := os.Stat(b)
	return err == nil && os.SameFile(ia, ib)
}

func runningBinary() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil {
		exe = resolved
	}
	return exe, nil
}

func sameFile(a, b string) (bool, error) {
	sa, err := os.Stat(a)
	if err != nil {
		return false, err
	}
	sb, err := os.Stat(b)
	if err != nil {
		return false, err
	}
	return os.SameFile(sa, sb), nil
}

// replaceFile writes src's bytes beside dst and renames them over it, so dst
// is never half written.
func replaceFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	return writeReplacing(in, dst, mode)
}

// writeReplacing writes r to a new file of its own beside dst, never one that
// was there already, and renames it over dst.
func writeReplacing(r io.Reader, dst string, mode os.FileMode) error {
	out, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".*")
	if err != nil {
		return err
	}
	tmp := out.Name()
	if _, err := io.Copy(out, r); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}
