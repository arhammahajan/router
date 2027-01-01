package routerctl

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
	routerenv "github.com/arhammahajan/router/internal/routercli/env"
)

// setupRig fakes a machine: a router that answers only while it runs, and the
// service manager that starts and stops it.
type setupRig struct {
	opts    Options
	out     bytes.Buffer
	calls   []string
	running bool
	unit    bool // systemd knows the unit
	systemd bool // systemd runs for this user
}

func newSetupRig(t *testing.T) *setupRig {
	t.Helper()
	for _, name := range []string{"ROUTER_CONFIG", "MODEL_ROUTER_CONFIG", "HARNESS_ROUTER_CONFIG", "ROUTER_API_KEY", "MODEL_ROUTER_API_KEY", "ROUTER_API_KEYS", "MODEL_ROUTER_API_KEYS"} {
		t.Setenv(name, "")
	}
	r := &setupRig{systemd: true}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !r.running {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	original := starterConfig
	t.Cleanup(func() { starterConfig = original })
	starterConfig = strings.Replace(original, "port = 4000", "port = "+u.Port(), 1)

	paths := testPaths(t)
	t.Setenv("HOME", paths.Home)
	t.Setenv("XDG_CONFIG_HOME", paths.ConfigHome)
	r.opts = directOpts(paths, "http://elsewhere.invalid") // setup must follow the config
	r.opts.Stdout = &r.out
	r.opts.Exec = r.exec
	r.opts.RouterBin = filepath.Join(paths.Home, "my bin", "routerd")
	if _, err := writeNew(r.opts.RouterBin, "", 0o755); err != nil {
		t.Fatal(err)
	}
	r.opts.Spawn = func(string, []string, string) (int, error) {
		r.calls = append(r.calls, "spawn")
		r.running = true
		return 4242, nil
	}
	return r
}

func (r *setupRig) exec(_ context.Context, name string, args ...string) ([]byte, error) {
	if name == "systemctl" {
		args = args[1:] // --user
	}
	r.calls = append(r.calls, args[0])
	missing := errors.New("exit status 1")
	switch args[0] {
	case "show-environment":
		if !r.systemd {
			return nil, missing
		}
	case "list-unit-files", "is-enabled":
		if !r.unit {
			return nil, missing
		}
		return []byte(r.opts.unit()), nil
	case "enable":
		r.unit = true
	case "print":
		if !r.running {
			return nil, missing
		}
	case "start", "bootstrap":
		r.running = true
	case "bootout":
		r.running = false
	}
	return nil, nil
}

func (r *setupRig) setup(t *testing.T) string {
	t.Helper()
	r.out.Reset()
	r.calls = nil
	if err := Setup(context.Background(), r.opts, time.Second); err != nil {
		t.Fatalf("setup: %v\n%s", err, r.out.String())
	}
	return r.out.String()
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestSetupSystemd(t *testing.T) {
	r := newSetupRig(t)
	out := r.setup(t)

	cfgPath := filepath.Join(r.opts.Paths.ConfigHome, "router", "router.toml")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(cfgPath); st.Mode().Perm() != 0o600 {
		t.Errorf("config mode = %v, want 0600", st.Mode().Perm())
	}
	key := cfg.Server.APIKeys[0]
	if len(key) < 20 || key == "GENERATED-KEY" || !strings.Contains(out, key) {
		t.Errorf("key %q is not random, or setup did not show it:\n%s", key, out)
	}
	unit := read(t, filepath.Join(r.opts.Paths.ConfigHome, "systemd", "user", "router.service"))
	if want := fmt.Sprintf("ExecStart=%q --config %q\n", r.opts.RouterBin, cfgPath); !strings.Contains(unit, want) {
		t.Errorf("unit lacks %q:\n%s", want, unit)
	}
	for _, call := range []string{"daemon-reload", "enable", "start"} {
		if !slices.Contains(r.calls, call) {
			t.Errorf("no systemctl %s in %v", call, r.calls)
		}
	}

	// A second run keeps the edited config and the service, and touches nothing.
	edited := read(t, cfgPath) + "# mine\n"
	if err := os.WriteFile(cfgPath, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	out = r.setup(t)
	if read(t, cfgPath) != edited || strings.Count(out, "(kept)") != 2 || strings.Contains(out, key) {
		t.Errorf("second run changed the config or showed the key again:\n%s", out)
	}
	for _, call := range []string{"daemon-reload", "enable", "start"} {
		if slices.Contains(r.calls, call) {
			t.Errorf("second run called systemctl %s", call)
		}
	}
}

func TestSetupLaunchd(t *testing.T) {
	r := newSetupRig(t)
	r.opts.LaunchAgent = filepath.Join(r.opts.Paths.Home, "Library", "LaunchAgents", launchdLabel+".plist")
	r.opts.RouterBin = filepath.Join(r.opts.Paths.Home, "a&b", "routerd")
	if _, err := writeNew(r.opts.RouterBin, "", 0o755); err != nil {
		t.Fatal(err)
	}
	r.setup(t)

	var plist struct {
		Strings []string `xml:"dict>string"`
		Args    []string `xml:"dict>array>string"`
	}
	if err := xml.Unmarshal([]byte(read(t, r.opts.LaunchAgent)), &plist); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(r.opts.Paths.ConfigHome, "router", "router.toml")
	if want := []string{r.opts.RouterBin, "--config", cfgPath}; !slices.Equal(plist.Args, want) {
		t.Errorf("arguments = %q, want %q", plist.Args, want)
	}
	if want := []string{launchdLabel, r.opts.LogPath, r.opts.LogPath}; !slices.Equal(plist.Strings, want) {
		t.Errorf("label and logs = %q, want %q", plist.Strings, want)
	}
	if got := managedMode(context.Background(), r.opts); got != "launchd" {
		t.Errorf("managed = %q", got)
	}

	// The other commands must use launchd too, or it would restart a stopped router.
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	r.opts.Router = configEndpoint(cfg)
	r.calls = nil
	if err := Restart(context.Background(), r.opts, time.Second); err != nil || !r.running {
		t.Fatalf("restart: %v, running=%v", err, r.running)
	}
	if err := Stop(context.Background(), r.opts, time.Second); err != nil || r.running {
		t.Fatalf("stop: %v, running=%v", err, r.running)
	}
	if want := []string{"print", "bootout", "print", "print", "bootstrap", "print", "bootout", "print"}; !slices.Equal(r.calls, want) {
		t.Errorf("launchctl calls = %v, want %v", r.calls, want)
	}
}

func TestSetupWithoutServiceManager(t *testing.T) {
	r := newSetupRig(t)
	r.systemd = false
	if out := r.setup(t); !strings.Contains(out, "Service: none") || !r.running {
		t.Errorf("router was not started without a service:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(r.opts.Paths.ConfigHome, "systemd")); err == nil {
		t.Error("setup wrote a unit that nothing will run")
	}
}

func TestSetupWithRunningRouter(t *testing.T) {
	t.Run("started by router start", func(t *testing.T) {
		r := newSetupRig(t)
		r.running = true
		writePid(t, r.opts.PidPath, 4242)
		alive := true
		r.opts.Kill = func(_ int, sig syscall.Signal) error {
			if sig == syscall.SIGTERM {
				alive, r.running = false, false
			}
			if !alive && sig == 0 {
				return errors.New("no such process")
			}
			return nil
		}
		r.setup(t)
		if alive || !slices.Contains(r.calls, "start") {
			t.Errorf("the service did not take over: old router alive=%v, calls=%v", alive, r.calls)
		}
	})
	t.Run("started by something else", func(t *testing.T) {
		r := newSetupRig(t)
		r.running = true
		err := Setup(context.Background(), r.opts, time.Second)
		if err == nil || !strings.Contains(err.Error(), "already runs") || slices.Contains(r.calls, "enable") {
			t.Errorf("err = %v, calls = %v; want a refusal without a service", err, r.calls)
		}
	})
}

// Every commented block in the starter config must work once uncommented.
func TestStarterConfigBlocks(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLIPROXYAPI_API_KEY", "a")
	t.Setenv("OPENROUTER_API_KEY", "b")
	path := filepath.Join(t.TempDir(), "router.toml")
	body := regexp.MustCompile(`(?m)^# (\[|[a-z_]+ += )`).ReplaceAllString(starterConfig, "$1")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Llama == nil || cfg.CLIProxyAPI == nil || cfg.Providers["openrouter"] == nil || len(cfg.Models) != 1 {
		t.Errorf("a block is missing from:\n%s", body)
	}
}

func TestConfiguredEndpoint(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "router.toml")
	if err := os.WriteFile(path, []byte("[server]\nhost = \"0.0.0.0\"\nport = 4321\nauth_mode = \"required\"\napi_keys = [\"from-config\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unset := routerenv.RouterSettings{URL: routerenv.DefaultURL, APIKey: routerenv.DefaultAPIKey}
	remote := routerenv.RouterSettings{URL: "https://router.example", APIKey: routerenv.DefaultAPIKey}
	for _, tc := range []struct {
		name, path string
		in, want   routerenv.RouterSettings
	}{
		{"follows the config", path, unset, routerenv.RouterSettings{URL: "http://127.0.0.1:4321", APIKey: "from-config"}},
		{"keeps a chosen key", path, routerenv.RouterSettings{URL: routerenv.DefaultURL, APIKey: "mine"}, routerenv.RouterSettings{URL: "http://127.0.0.1:4321", APIKey: "mine"}},
		{"never sends the key elsewhere", path, remote, remote},
		{"no config", path + ".missing", unset, unset},
	} {
		if got := configuredEndpoint(tc.path, tc.in); got != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
}
