// Command router: CLI for managing and inspecting the router daemon.
//
// Usage:
//
//	router setup
//	router start [--config PATH] [--foreground] [--wait DURATION]
//	router stop
//	router restart [--wait DURATION]
//	router status [--json]
//	router models [--json] [--pick]
//	router providers [--config PATH] [--json]
//	router validate [--config PATH]
//	router logs [--follow] [-n LINES]
//	router usage [--days N] [--by day|model|provider] [--json] [--import-jsonl FILE] [PATH]
//	router version | help [topic]
//
// Exit codes: 0 success, 1 runtime failure, 2 usage error.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	routerenv "github.com/arhammahajan/router/internal/routercli/env"
	"github.com/arhammahajan/router/internal/routercli/modelpick"
	"github.com/arhammahajan/router/internal/routercli/routerctl"
	usageagg "github.com/arhammahajan/router/internal/routercli/usage"
	"github.com/arhammahajan/router/internal/server"
	"github.com/arhammahajan/router/internal/telemetry"
)

const progName = "router"

func main() {
	os.Exit(run(os.Args[1:]))
}

// Seams for unit tests so tests never touch the real home directory,
// systemd, or live router processes unless explicitly testing them.
var (
	routerDefaultPaths    = routerenv.DefaultPaths
	routerEnv             = routerenv.RouterEnv
	routerDetect          = routerctl.Detect
	routerSetup           = routerctl.Setup
	routerStart           = routerctl.Start
	routerStop            = routerctl.Stop
	routerRestart         = routerctl.Restart
	routerFetchStatus     = routerctl.FetchStatus
	routerListModels      = routerctl.ListModels
	routerExplainModel    = routerctl.ExplainModel
	routerValidateConfig  = routerctl.ValidateConfig
	routerLogs            = routerctl.Logs
	routerExecForeground  = execForeground
	routerFetchPickModels = modelpick.Fetch
	routerPickModel       = modelpick.Pick
)

func usage(w *os.File) {
	fmt.Fprintf(w, `Usage: router <command> [options]

Commands:
  setup                                                    create a config, and start the router now and at login
  start [--config PATH] [--foreground] [--wait DURATION]   start the router daemon
  stop                                                     stop the router daemon
  restart [--wait DURATION]                                restart the router daemon
  status [--json]                                          show daemon and endpoint status
  models [--json] [--pick]                                 list or interactively pick models
  models explain <model> [--ingress DIALECT] [--body FILE] [--json]   explain routing and effective capabilities
  providers [--config PATH] [--json]                       list providers with status, host:port, dialects, and compat
  validate [--config PATH]                                 validate router configuration offline
  logs [--follow] [-n LINES]                               show router logs
  usage [--days N] [--by day|model|provider] [--json] [--import-jsonl FILE] [PATH]   summarize or import telemetry usage
  version                                                  print version and exit
  help [topic]                                             show help for a command

Environment:
  ROUTER_URL             router base URL (default: http://127.0.0.1:4000; MODEL_ROUTER_URL is a legacy alias)
  ROUTER_API_KEY         router bearer token (MODEL_ROUTER_API_KEY is a legacy alias)
  ROUTER_BIN             routerd binary path override (MODEL_ROUTER_BIN and HARNESS_ROUTER_BIN are legacy aliases)
  ROUTER_CONFIG          router config path override (MODEL_ROUTER_CONFIG and HARNESS_ROUTER_CONFIG are legacy aliases)
`)
}

func failUsage(format string, args ...any) int {
	fmt.Fprintf(os.Stderr, "%s: %s\n", progName, fmt.Sprintf(format, args...))
	usage(os.Stderr)
	return 2
}

func run(args []string) int {
	if len(args) == 0 {
		return failUsage("choose a command")
	}
	switch args[0] {
	case "-h", "--help":
		usage(os.Stdout)
		return 0
	case "version", "--version", "-v":
		fmt.Println(progName, server.BuildVersion)
		return 0
	case "help":
		if len(args) > 1 {
			return topicHelp(args[1])
		}
		usage(os.Stdout)
		return 0
	case "setup":
		return runSetup(args[1:])
	case "start":
		return runStart(args[1:])
	case "stop":
		return runStop(args[1:])
	case "restart":
		return runRestart(args[1:])
	case "status":
		return runStatus(args[1:])
	case "models":
		return runModels(args[1:])
	case "providers":
		return runProviders(args[1:])
	case "validate":
		return runValidate(args[1:])
	case "logs":
		return runLogs(args[1:])
	case "usage":
		return runUsage(args[1:])
	default:
		return failUsage("unknown command: %s", args[0])
	}
}

func topicHelp(topic string) int {
	switch topic {
	case "setup":
		fmt.Println("router setup")
	case "start":
		fmt.Println("router start [--config PATH] [--foreground] [--wait DURATION]")
	case "stop":
		fmt.Println("router stop")
	case "restart":
		fmt.Println("router restart [--wait DURATION]")
	case "status":
		fmt.Println("router status [--json]")
	case "models":
		fmt.Println("router models [--json] [--pick]")
		fmt.Println("router models explain <model> [--ingress openai-chat|openai-responses|anthropic|gemini] [--body FILE|-] [--header K=V] [--user-agent UA] [--stream] [--json]")
	case "providers":
		fmt.Println("router providers [--config PATH] [--json]")
	case "validate":
		fmt.Println("router validate [--config PATH]")
	case "logs":
		fmt.Println("router logs [--follow] [-n LINES]")
	case "usage":
		fmt.Println("router usage [--days N] [--by day|model|provider] [--json] [--import-jsonl FILE] [PATH]")
	default:
		return failUsage("unknown help topic: %s", topic)
	}
	return 0
}

func routerOptions() (routerctl.Options, routerenv.Paths, routerenv.RouterSettings) {
	paths := routerDefaultPaths()
	router := routerEnv(paths)
	opts := routerDetect(paths, router)
	return opts, paths, opts.Router
}

func runSetup(args []string) int {
	if len(args) > 0 {
		if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
			return topicHelp("setup")
		}
		return failUsage("setup takes no arguments")
	}
	opts, _, _ := routerOptions()
	if err := routerSetup(context.Background(), opts, 30*time.Second); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", progName, err)
		return 1
	}
	return 0
}

func runStart(args []string) int {
	fs := flag.NewFlagSet("router start", flag.ContinueOnError)
	config := fs.String("config", "", "router config path override")
	foreground := fs.Bool("foreground", false, "run in the foreground instead of daemonizing")
	wait := fs.Duration("wait", 30*time.Second, "how long to wait for readiness")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		return failUsage("start takes no positional arguments")
	}
	opts, _, router := routerOptions()
	if *config != "" {
		opts.RouterConfig = *config
	}
	if *foreground {
		if opts.RouterBin == "" {
			fmt.Fprintf(os.Stderr, "%s: no router binary found\n", progName)
			return 1
		}
		argv := []string{opts.RouterBin}
		if opts.RouterConfig != "" {
			argv = append(argv, "--config", opts.RouterConfig)
		}
		fmt.Fprintf(os.Stderr, "%s: foreground start: %s\n", progName, strings.Join(argv, " "))
		return routerExecForeground(argv)
	}
	if err := routerStart(context.Background(), opts, *wait); err != nil {
		return failStart(opts, err)
	}
	fmt.Printf("router started at %s\n", router.URL)
	return 0
}

// failStart reports why the router did not come up. A config error is the
// usual cause, and the router only writes it to its log.
func failStart(opts routerctl.Options, err error) int {
	fmt.Fprintf(os.Stderr, "%s: %v\n", progName, err)
	if cfgErr := routerValidateConfig(opts.RouterConfig); cfgErr != nil {
		fmt.Fprintf(os.Stderr, "%s: %s: %v\n", progName, opts.RouterConfig, cfgErr)
	} else {
		fmt.Fprintf(os.Stderr, "%s: see: router logs\n", progName)
	}
	return 1
}

func runStop(args []string) int {
	if len(args) > 0 {
		if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
			return topicHelp("stop")
		}
		return failUsage("stop takes no arguments")
	}
	opts, _, _ := routerOptions()
	if err := routerStop(context.Background(), opts, 15*time.Second); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", progName, err)
		return 1
	}
	fmt.Println("router stopped")
	return 0
}

func runRestart(args []string) int {
	fs := flag.NewFlagSet("router restart", flag.ContinueOnError)
	wait := fs.Duration("wait", 30*time.Second, "how long to wait for readiness")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		return failUsage("restart takes no positional arguments")
	}
	opts, _, router := routerOptions()
	if err := routerRestart(context.Background(), opts, *wait); err != nil {
		return failStart(opts, err)
	}
	fmt.Printf("router restarted at %s\n", router.URL)
	return 0
}

func runStatus(args []string) int {
	jsonOut := false
	for _, a := range args {
		switch a {
		case "--json":
			jsonOut = true
		case "-h", "--help":
			return topicHelp("status")
		default:
			return failUsage("unknown status flag: %s", a)
		}
	}
	opts, _, _ := routerOptions()
	status, err := routerFetchStatus(context.Background(), opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", progName, err)
		return 1
	}
	if jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(status); err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", progName, err)
			return 1
		}
		return 0
	}
	printRouterStatus(status)
	if !status.Livez {
		return 1
	}
	return 0
}

func runModels(args []string) int {
	if len(args) > 0 && args[0] == "explain" {
		return runModelsExplain(args[1:])
	}
	jsonOut := false
	pick := false
	for _, a := range args {
		switch a {
		case "--json":
			jsonOut = true
		case "--pick":
			pick = true
		case "-h", "--help":
			return topicHelp("models")
		default:
			return failUsage("unknown models flag: %s", a)
		}
	}
	if jsonOut && pick {
		return failUsage("--json and --pick are mutually exclusive")
	}
	opts, _, _ := routerOptions()
	if pick {
		models, err := routerFetchPickModels(opts)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", progName, err)
			return 1
		}
		if len(models) == 0 {
			fmt.Fprintf(os.Stderr, "%s: the router serves no models\n", progName)
			return 1
		}
		if picked, ok := routerPickModel(models); ok {
			fmt.Println(picked.ID)
			return 0
		}
		fmt.Print(modelpick.Render(models))
		return 0
	}
	models, err := routerListModels(context.Background(), opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", progName, err)
		return 1
	}
	if jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(models); err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", progName, err)
			return 1
		}
		return 0
	}
	for _, m := range models {
		fmt.Println(m.ID)
	}
	return 0
}

func runValidate(args []string) int {
	fs := flag.NewFlagSet("router validate", flag.ContinueOnError)
	config := fs.String("config", "", "router config path (default: detected)")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		return failUsage("validate takes no positional arguments")
	}
	opts, _, _ := routerOptions()
	path := *config
	if path == "" {
		path = opts.RouterConfig
	}
	if path == "" {
		return failUsage("no router config found; pass --config PATH")
	}
	if err := routerValidateConfig(path); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", progName, err)
		return 2
	}
	fmt.Printf("configuration valid: %s\n", path)
	return 0
}

func runLogs(args []string) int {
	fs := flag.NewFlagSet("router logs", flag.ContinueOnError)
	follow := fs.Bool("follow", false, "keep streaming new log lines")
	lines := fs.Int("n", 50, "number of trailing lines")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		return failUsage("logs takes no positional arguments")
	}
	opts, _, _ := routerOptions()
	if err := routerLogs(context.Background(), opts, *follow, *lines); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", progName, err)
		return 1
	}
	return 0
}

func defaultUsagePath(paths routerenv.Paths) string {
	dbPath := filepath.Join(paths.StateHome, "router", "telemetry.db")
	if _, err := os.Stat(dbPath); err == nil {
		return dbPath
	}
	legacy := filepath.Join(paths.StateHome, "router", "accounting.jsonl")
	if _, err := os.Stat(legacy); err == nil {
		return legacy
	}
	return dbPath
}

func runUsage(args []string) int {
	fs := flag.NewFlagSet("router usage", flag.ContinueOnError)
	days := fs.Int("days", 0, "limit to the last N days (0 = all)")
	by := fs.String("by", "day", "grouping: day, model, or provider")
	jsonOut := fs.Bool("json", false, "emit JSON")
	importJSONL := fs.String("import-jsonl", "", "import legacy accounting JSONL records into the telemetry SQLite DB")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if *importJSONL != "" {
		dbPath := fs.Arg(0)
		if dbPath == "" {
			dbPath = filepath.Join(routerDefaultPaths().StateHome, "router", "telemetry.db")
		}
		store, err := telemetry.OpenStore(dbPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: open telemetry db: %v\n", progName, err)
			return 1
		}
		defer store.Close()
		n, err := store.ImportJSONL(context.Background(), *importJSONL, telemetry.NewPricer(nil))
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: import jsonl: %v\n", progName, err)
			return 1
		}
		fmt.Printf("imported %d records from %s into %s\n", n, *importJSONL, dbPath)
		return 0
	}
	if *by != "day" && *by != "model" && *by != "provider" {
		return failUsage("unknown --by grouping: %s", *by)
	}
	path := fs.Arg(0)
	if path == "" {
		path = defaultUsagePath(routerDefaultPaths())
	}
	entries, err := usageagg.Load(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", progName, err)
		return 1
	}
	summary := usageagg.Aggregate(entries, time.Now(), *days)
	if *jsonOut {
		fmt.Println(usageagg.RenderJSON(summary))
		return 0
	}
	fmt.Print(usageagg.RenderTable(summary, *by))
	return 0
}

func printRouterStatus(status routerctl.Status) {
	fmt.Printf("url:      %s\n", status.URL)
	fmt.Printf("managed:  %s\n", status.Managed)
	fmt.Printf("live:     %t\n", status.Livez)
	fmt.Printf("ready:    %t\n", status.Ready)
	if status.Version != "" {
		fmt.Printf("version:  %s\n", status.Version)
	}
	fmt.Printf("models:   %d\n", status.Models)
	if status.TelemetryURL != "" {
		state := "offline"
		if status.TelemetryLive {
			state = "live"
		}
		fmt.Printf("telemetry: %s (%s)\n", status.TelemetryURL, state)
	}
	if status.DiagnosticsNote != "" {
		fmt.Printf("diagnostics: %s\n", status.DiagnosticsNote)
	}
}

func execForeground(argv []string) int {
	attr := &os.ProcAttr{Files: []*os.File{os.Stdin, os.Stdout, os.Stderr}}
	process, err := os.StartProcess(argv[0], argv, attr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", progName, err)
		return 1
	}
	state, err := process.Wait()
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", progName, err)
		return 1
	}
	if code := state.ExitCode(); code >= 0 {
		return code
	}
	return 1
}
