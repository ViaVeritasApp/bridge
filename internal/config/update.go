package config

import (
	"errors"
	"os"
	"path/filepath"
	"sync"

	"bridge/internal/safefs"
)

// ErrUnchanged, from Update's change, leaves config.json as it is.
var ErrUnchanged = errors.New("nothing to change")

var updating sync.Mutex

// Update changes config.json under a lock that every process of the bridge
// takes to change it: it reads the config (the defaults when there is none
// yet), lets change edit it, and saves it, so a change made meanwhile by the
// service, the CLI or the setup page is never undone. change returning
// ErrUnchanged saves nothing; any other error is returned and saves nothing.
func Update(change func(*Config) error) (Config, error) {
	updating.Lock()
	defer updating.Unlock()
	if err := EnsureDir(); err != nil {
		return Config{}, err
	}
	unlock, err := safefs.Lock(filepath.Join(Dir(), "config.lock"))
	if err != nil {
		return Config{}, err
	}
	defer unlock()

	cfg, err := Load()
	if err != nil {
		if _, serr := os.Stat(Path()); !errors.Is(serr, os.ErrNotExist) {
			return cfg, err
		}
		cfg = Defaults()
	}
	if err := change(&cfg); err != nil {
		if errors.Is(err, ErrUnchanged) {
			return cfg, nil
		}
		return cfg, err
	}
	return cfg, Save(cfg)
}
