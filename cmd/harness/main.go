package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"harness/internal/adapter"
	"harness/internal/config"
)

var harnessVersion = "0.2.6"

// cliEnv carries IO streams, resolved home directory, and optional test adapter overrides.
type cliEnv struct {
	homeDir      string
	stdin        io.Reader
	stdout       io.Writer
	stderr       io.Writer
	testAdapters []adapter.BackendAdapter
	noBrowser    bool
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	code := runCLI(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr, nil)
	os.Exit(code)
}

func runCLI(
	ctx context.Context,
	rawArgs []string,
	stdin io.Reader,
	stdout, stderr io.Writer,
	testAdapters []adapter.BackendAdapter,
) int {
	homeOverride, args, err := extractGlobalHomeFlag(rawArgs)
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 2
	}

	homeDir := homeOverride
	if strings.TrimSpace(homeDir) == "" {
		resolved, rErr := config.ResolveHome()
		if rErr != nil {
			fmt.Fprintf(stderr, "Error resolving HARNESS_HOME: %v\n", rErr)
			return 1
		}
		homeDir = resolved
	} else {
		homeDir = config.ExpandHome(homeDir)
	}

	env := &cliEnv{
		homeDir:      homeDir,
		stdin:        stdin,
		stdout:       stdout,
		stderr:       stderr,
		testAdapters: testAdapters,
	}

	if len(args) == 0 {
		printRootUsage(stdout)
		return 0
	}

	sub := args[0]
	subArgs := args[1:]

	switch sub {
	case "-h", "--help", "help":
		printRootUsage(stdout)
		return 0
	case "-v", "--version", "version":
		fmt.Fprintf(stdout, "harness v%s\n", harnessVersion)
		return 0
	case "pack":
		return env.cmdPack(ctx, subArgs)
	case "init":
		return env.cmdInit(ctx, subArgs)
	case "doctor":
		return env.cmdDoctor(ctx, subArgs)
	case "validate":
		return env.cmdValidate(ctx, subArgs)
	case "upgrade":
		return env.cmdUpgrade(ctx, subArgs)
	case "up":
		return env.cmdUp(ctx, subArgs, false)
	case "ui":
		return env.cmdUp(ctx, subArgs, true)
	case "chat":
		return env.cmdChat(ctx, subArgs)
	case "run":
		return env.cmdRun(ctx, subArgs)
	case "runs":
		return env.cmdRuns(ctx, subArgs)
	case "bench":
		return env.cmdBench(ctx, subArgs)
	case "mcp-stdio":
		return env.cmdMCPStdio(ctx, subArgs)
	default:
		fmt.Fprintf(stderr, "Unknown command %q.\n\n", sub)
		printRootUsage(stderr)
		return 2
	}
}

func extractGlobalHomeFlag(args []string) (string, []string, error) {
	var home string
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			out = append(out, args[i:]...)
			break
		}
		if a == "--home" {
			if i+1 >= len(args) {
				return "", nil, fmt.Errorf("--home requires a directory argument")
			}
			home = args[i+1]
			i++
			continue
		}
		if strings.HasPrefix(a, "--home=") {
			home = strings.TrimPrefix(a, "--home=")
			continue
		}
		out = append(out, a)
	}
	return home, out, nil
}

func printRootUsage(w io.Writer) {
	fmt.Fprintf(w, `Harness v%s — Portable Subscription-First Multi-Agent Platform

Usage:
  harness [--home <dir>] <command> [flags]

Commands:
  init        Initialize ~/.harness with starter personas, skills, and teams
  pack        Export, import, pull or push a portable library
  doctor      Diagnose CLI backends (agy/codex), subscription quota, git, and OS sleep settings
  validate    Validate all personas, skills, teams, topology connectivity, and portability
  upgrade     Update and restart [--from-disk] [--tag latest|vX.Y.Z] [--now] [--offline-binary]
  up          Start the local loopback daemon (127.0.0.1:7470)
  ui          Start (or attach to) the local daemon and open the Web UI in browser
  chat        Interactive terminal Single Chat (with /model, /tier, /autonomy, /promote, /quit)
  run         Execute a Team Run and stream live progress to terminal
  runs        Inspect, message, and control Team Runs (list | show | send | autonomy | pause | resume | wrapup | stop)
  bench       Benchmark multiple team topologies on the same task in isolated workspaces
  mcp-stdio   Bridge stdio JSON-RPC to the daemon's Streamable HTTP /mcp endpoint

Global Flags:
  --home <dir>   Override $HARNESS_HOME directory (default: ~/.harness)
  -h, --help     Show help for harness or any subcommand
`, harnessVersion)
}
