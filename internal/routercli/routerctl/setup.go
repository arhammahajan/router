// First-run setup: a starter config and a service that starts at login.
package routerctl

import (
	"context"
	"crypto/rand"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/arhammahajan/router/internal/config"
)

//go:embed starter.toml
var starterConfig string

// Setup writes a starter config, makes the router start at login, and starts
// it. It keeps a config or service that already exists, so it is safe to
// repeat. Without systemd or launchd it only starts the router.
func Setup(ctx context.Context, opts Options, waitReady time.Duration) error {
	bin, err := filepath.Abs(opts.RouterBin)
	if err != nil {
		return err
	}
	if !fileExists(bin) {
		return fmt.Errorf("routerd not found: put it next to router, or set ROUTER_BIN")
	}
	opts.RouterBin = bin
	if opts.RouterConfig, err = filepath.Abs(configPath(opts.Paths)); err != nil {
		return err
	}

	out := opts.stdout()
	created, err := writeNew(opts.RouterConfig, strings.Replace(starterConfig, "GENERATED-KEY", rand.Text(), 1), 0o600)
	if err != nil {
		return fmt.Errorf("create config: %w", err)
	}
	cfg, err := config.Load(opts.RouterConfig)
	if err != nil {
		return fmt.Errorf("%s: %w", opts.RouterConfig, err)
	}
	opts.Router = configEndpoint(cfg)
	note := "kept"
	if created {
		note = "created"
	}
	fmt.Fprintf(out, "Config:  %s (%s)\n", opts.RouterConfig, note)

	managed := managedMode(ctx, opts)
	live := waitLivez(ctx, opts, 0) == nil
	if managed == "none" && live {
		return fmt.Errorf("a router that this command does not manage already runs at %s; stop it, then run router setup again", opts.Router.URL)
	}
	switch managed {
	case "systemd", "launchd":
		fmt.Fprintf(out, "Service: %s (kept)\n", managed)
	default:
		installed, err := installService(ctx, opts)
		if err != nil {
			return fmt.Errorf("create service: %w", err)
		}
		if !installed {
			fmt.Fprintln(out, "Service: none, because systemd does not run for this user. Start the router yourself after a reboot: router start")
			break
		}
		fmt.Fprintln(out, "Service: created, starts when you log in")
		if opts.LaunchAgent == "" && os.Getenv("SSH_CONNECTION") != "" {
			fmt.Fprintln(out, "         It stops when you log out. To keep it running: loginctl enable-linger")
		}
		if managed == "direct" { // hand the port over to the service
			if err := stopDirect(opts, DefaultStopGrace); err != nil {
				return err
			}
			live = false
		}
	}
	if !live {
		if err := Start(ctx, opts, waitReady); err != nil {
			return fmt.Errorf("%w; see: router logs", err)
		}
	}
	fmt.Fprintf(out, "Router:  running at %s\n", opts.Router.URL)
	if created {
		fmt.Fprintf(out, `
It has no models yet:
  1. Add a provider in the config file above
  2. Run: router restart
  3. Check: router models

Clients connect to %s with this API key: %s
`, opts.Router.URL, opts.Router.APIKey)
	}
	return nil
}

// writeNew creates path with its directories. It reports false, and changes
// nothing, when path exists.
func writeNew(path, content string, mode os.FileMode) (bool, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, err = f.WriteString(content)
	return true, errors.Join(err, f.Close())
}
