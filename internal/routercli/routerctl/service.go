// The login service: a systemd user unit on Linux, a launchd agent on macOS.
package routerctl

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const launchdLabel = "io.github.arhammahajan.router"

// Exit status 2 is a config error, which a restart cannot fix.
const systemdUnit = `[Unit]
Description=Router for LLM APIs

[Service]
ExecStart="%s" --config "%s"
Restart=on-failure
RestartPreventExitStatus=2
RestartSec=5
UMask=0077

[Install]
WantedBy=default.target
`

// Umask 63 is octal 077.
const launchdAgent = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + launchdLabel + `</string>
	<key>ProgramArguments</key>
	<array>
		<string>%s</string>
		<string>--config</string>
		<string>%s</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<dict>
		<key>SuccessfulExit</key>
		<false/>
	</dict>
	<key>Umask</key>
	<integer>63</integer>
	<key>StandardOutPath</key>
	<string>%[3]s</string>
	<key>StandardErrorPath</key>
	<string>%[3]s</string>
</dict>
</plist>
`

// installService creates and enables the login service without starting it.
// It reports false when this system has no service manager for the user.
func installService(ctx context.Context, opts Options) (bool, error) {
	if opts.LaunchAgent != "" {
		if err := os.MkdirAll(filepath.Dir(opts.LogPath), 0o755); err != nil {
			return false, err
		}
		_, err := writeNew(opts.LaunchAgent, fmt.Sprintf(launchdAgent,
			xmlText(opts.RouterBin), xmlText(opts.RouterConfig), xmlText(opts.LogPath)), 0o644)
		return err == nil, err
	}

	systemctl := func(args ...string) error {
		out, err := opts.execFn()(ctx, opts.systemctl(), append([]string{"--user"}, args...)...)
		if err != nil {
			return fmt.Errorf("systemctl --user %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	if systemctl("show-environment") != nil {
		return false, nil
	}
	escape := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`).Replace
	path := filepath.Join(opts.Paths.ConfigHome, "systemd", "user", opts.unit())
	if _, err := writeNew(path, fmt.Sprintf(systemdUnit, escape(opts.RouterBin), escape(opts.RouterConfig)), 0o644); err != nil {
		return false, err
	}
	if err := systemctl("daemon-reload"); err != nil {
		return false, err
	}
	err := systemctl("enable", opts.unit())
	return err == nil, err
}

func xmlText(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s)) // a Buffer never fails
	return b.String()
}

// launchdManaged reports whether the router's launchd agent exists.
func launchdManaged(opts Options) bool {
	return opts.LaunchAgent != "" && fileExists(opts.LaunchAgent)
}

func launchdLoaded(ctx context.Context, opts Options) bool {
	_, err := opts.execFn()(ctx, "launchctl", "print", launchdTarget())
	return err == nil
}

func launchdDomain() string { return fmt.Sprintf("gui/%d", os.Getuid()) }
func launchdTarget() string { return launchdDomain() + "/" + launchdLabel }

func startLaunchd(ctx context.Context, opts Options, waitReady time.Duration) error {
	args := []string{"bootstrap", launchdDomain(), opts.LaunchAgent} // loading also starts it
	if launchdLoaded(ctx, opts) {
		if waitLivez(ctx, opts, 0) == nil {
			return nil
		}
		args = []string{"kickstart", launchdTarget()}
	}
	if out, err := opts.execFn()(ctx, "launchctl", args...); err != nil {
		return fmt.Errorf("launchctl %s: %v: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return waitLivez(ctx, opts, waitReady)
}

// stopLaunchd unloads the agent, so launchd cannot restart it. It loads again
// at the next login, or with Start.
func stopLaunchd(ctx context.Context, opts Options, grace time.Duration) error {
	if !launchdLoaded(ctx, opts) {
		return nil
	}
	// bootout can return, even with an error, while the router still drains.
	out, err := opts.execFn()(ctx, "launchctl", "bootout", launchdTarget())
	for deadline := time.Now().Add(grace); launchdLoaded(ctx, opts); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			return fmt.Errorf("launchctl bootout: router still loaded after %s: %v: %s", grace, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}
