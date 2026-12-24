package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"harness/internal/adapter"
	"harness/internal/config"
	"harness/internal/engine"
	"harness/internal/mcp"
	"harness/internal/server"
	"harness/internal/store"
	"harness/internal/upgrade"
	"harness/templates"
)

func newFlagSet(name string, out io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(out)
	return fs
}

func truncateRunes(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "…"
}

// --- 1. harness init ---

func (e *cliEnv) cmdInit(_ context.Context, args []string) int {
	fs := newFlagSet("harness init", e.stderr)
	force := fs.Bool("force", false, "Overwrite existing starter personas, skills, teams, and harness.yaml")
	fs.BoolVar(force, "f", false, "Shorthand for --force")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}

	rep, err := templates.BootstrapHome(e.homeDir, *force)
	if err != nil {
		fmt.Fprintf(e.stderr, "init failed: %v\n", err)
		return 1
	}

	fmt.Fprintf(e.stdout, "Initialized HARNESS_HOME: %s\n", rep.HomeDir)
	fmt.Fprintf(e.stdout, "  Created: %d file(s)\n", len(rep.Created))
	fmt.Fprintf(e.stdout, "  Updated: %d file(s)\n", len(rep.Updated))
	fmt.Fprintf(e.stdout, "  Preserved existing: %d file(s)\n", len(rep.Skipped))
	return 0
}

// --- 2. harness doctor ---

type cliDoctorReport struct {
	HomeDir            string                   `json:"home_dir"`
	AutoBootstrapped   bool                     `json:"auto_bootstrapped"`
	ActiveProfileSet   string                   `json:"active_profile_set"`
	ConfigValid        bool                     `json:"config_valid"`
	ValidationIssues   []config.ValidationIssue `json:"validation_issues"`
	GitReady           bool                     `json:"git_ready"`
	GitAttributesLF    bool                     `json:"gitattributes_lf"`
	OS                 string                   `json:"os"`
	Arch               string                   `json:"arch"`
	WSL2               bool                     `json:"wsl2"`
	WSL2SleepAdvice    string                   `json:"wsl2_sleep_advice,omitempty"`
	MacOSCaffeinate    *bool                    `json:"macos_caffeinate,omitempty"`
	Backends           []adapter.BackendHealth  `json:"backends"`
	SubscriptionQuotas []*adapter.QuotaSnapshot `json:"subscription_quotas,omitempty"`
}

func (e *cliEnv) cmdDoctor(ctx context.Context, args []string) int {
	fs := newFlagSet("harness doctor", e.stderr)
	asJSON := fs.Bool("json", false, "Output diagnostics as JSON")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}

	autoBoot := false
	if _, err := os.Stat(filepath.Join(e.homeDir, "harness.yaml")); err != nil {
		if _, bErr := templates.BootstrapHome(e.homeDir, false); bErr != nil {
			fmt.Fprintf(e.stderr, "auto-bootstrap failed: %v\n", bErr)
			return 1
		}
		autoBoot = true
	}

	ws, err := config.Load(e.homeDir)
	if err != nil {
		fmt.Fprintf(e.stderr, "load workspace failed: %v\n", err)
		return 1
	}
	st, err := store.New(filepath.Join(e.homeDir, "state"))
	if err != nil {
		fmt.Fprintf(e.stderr, "open state store failed: %v\n", err)
		return 1
	}
	_, _ = st.EnsureAuthToken()

	eng, err := engine.New(engine.Options{
		Workspace: ws,
		Store:     st,
		Adapters:  e.testAdapters,
	})
	if err != nil {
		fmt.Fprintf(e.stderr, "engine init failed: %v\n", err)
		return 1
	}
	defer eng.Close()

	sysDoc, _ := eng.Doctor(ctx)
	issues := ws.ValidateReport()
	if issues == nil {
		issues = []config.ValidationIssue{}
	}

	gitAttrLF := false
	if rawAttr, rErr := os.ReadFile(filepath.Join(e.homeDir, ".gitattributes")); rErr == nil {
		gitAttrLF = strings.Contains(strings.ToLower(string(rawAttr)), "eol=lf")
	}

	rep := cliDoctorReport{
		HomeDir:          e.homeDir,
		AutoBootstrapped: autoBoot,
		ActiveProfileSet: ws.EffectiveProfileSet(""),
		ConfigValid:      len(issues) == 0,
		ValidationIssues: issues,
		GitReady:         sysDoc.GitReady,
		GitAttributesLF:  gitAttrLF,
		OS:               runtime.GOOS,
		Arch:             runtime.GOARCH,
		WSL2:             isWSL2(),
		Backends:         sysDoc.Backends,
	}

	if runtime.GOOS == "darwin" {
		_, cErr := os.Stat("/usr/bin/caffeinate")
		hasCaff := cErr == nil
		rep.MacOSCaffeinate = &hasCaff
	}
	if rep.WSL2 {
		rep.WSL2SleepAdvice = "WSL2 detected: Windows 11 stops idle WSL2 VMs 60s after closing terminal windows. For multi-hour overnight runs, add `vmIdleTimeout=-1` under `[wsl2]` in `%USERPROFILE%\\.wslconfig` (then `wsl --shutdown`) or keep a live terminal/tmux session open."
	}

	// Query subscription quota buckets from ready backends (e.g. agy usage --json)
	readyMap := make(map[string]bool)
	for _, b := range rep.Backends {
		readyMap[strings.ToLower(b.Backend)] = b.Ready
	}
	for _, ad := range eng.ListAdapters() {
		name := strings.ToLower(ad.Name())
		if !readyMap[name] && name != "mock" {
			continue
		}
		qCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		snap, qErr := ad.QueryQuota(qCtx)
		cancel()
		if qErr == nil && snap != nil && len(snap.Groups) > 0 {
			rep.SubscriptionQuotas = append(rep.SubscriptionQuotas, snap)
		}
	}

	if *asJSON {
		enc := json.NewEncoder(e.stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
		return 0
	}

	fmt.Fprintf(e.stdout, "Harness Doctor (%s/%s)\n", rep.OS, rep.Arch)
	fmt.Fprintf(e.stdout, "────────────────────────────────────────────────────────\n")
	fmt.Fprintf(e.stdout, "HARNESS_HOME:       %s%s\n", rep.HomeDir, ternary(rep.AutoBootstrapped, " (auto-initialized)", ""))
	fmt.Fprintf(e.stdout, "Active Profile Set: %s\n", rep.ActiveProfileSet)
	fmt.Fprintf(e.stdout, "Config Validation:  %s\n", ternary(rep.ConfigValid, "OK (0 issues)", fmt.Sprintf("WARN (%d issue(s))", len(rep.ValidationIssues))))
	fmt.Fprintf(e.stdout, "Git Installed:      %s\n", ternary(rep.GitReady, "OK", "MISSING"))
	fmt.Fprintf(e.stdout, ".gitattributes LF:  %s\n", ternary(rep.GitAttributesLF, "OK (* text=auto eol=lf)", "MISSING (run 'harness init')"))

	if rep.MacOSCaffeinate != nil {
		fmt.Fprintf(e.stdout, "macOS caffeinate:   %s\n", ternary(*rep.MacOSCaffeinate, "OK (/usr/bin/caffeinate available for active runs)", "MISSING (/usr/bin/caffeinate not found)"))
	}
	if rep.WSL2 {
		fmt.Fprintf(e.stdout, "Environment:        WSL2 Linux\n")
		fmt.Fprintf(e.stdout, "Overnight Memo:     %s\n", rep.WSL2SleepAdvice)
	}

	fmt.Fprintf(e.stdout, "\nCLI Backends:\n")
	for _, b := range rep.Backends {
		status := "NOT READY"
		if b.Ready && b.Authenticated {
			status = "READY (authenticated)"
		} else if b.Ready {
			status = "BINARY FOUND (unauthenticated)"
		}
		ver := ""
		if b.Version != "" {
			ver = " [" + b.Version + "]"
		}
		fmt.Fprintf(e.stdout, "  • %-8s %-28s%s — %s\n", b.Backend, status, ver, b.Message)
	}

	fmt.Fprintf(e.stdout, "\nSubscription Quota Buckets:\n")
	if len(rep.SubscriptionQuotas) == 0 {
		fmt.Fprintf(e.stdout, "  (no live quota snapshot available)\n")
	} else {
		for _, q := range rep.SubscriptionQuotas {
			for _, g := range q.Groups {
				fmt.Fprintf(e.stdout, "  [%s] %s:\n", q.Backend, g.Name)
				for _, b := range g.Buckets {
					resetStr := ""
					if b.ResetTime != nil {
						resetStr = fmt.Sprintf(" (resets %s)", b.ResetTime.Local().Format(time.RFC822))
					}
					fmt.Fprintf(e.stdout, "    - %-14s %5.1f%% remaining%s\n", b.Window+" ("+b.ID+")", b.RemainingPct, resetStr)
				}
			}
		}
	}

	if len(rep.ValidationIssues) > 0 {
		fmt.Fprintf(e.stdout, "\nValidation Issues:\n")
		for _, iss := range rep.ValidationIssues {
			fmt.Fprintf(e.stdout, "  ! %s\n", iss.String())
		}
	}
	return 0
}

// --- 3. harness validate ---

func (e *cliEnv) cmdValidate(_ context.Context, args []string) int {
	fs := newFlagSet("harness validate", e.stderr)
	asJSON := fs.Bool("json", false, "Output validation report as JSON")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}

	ws, err := config.Load(e.homeDir)
	if err != nil {
		if *asJSON {
			_ = json.NewEncoder(e.stdout).Encode(map[string]any{
				"valid":  false,
				"issues": []config.ValidationIssue{{File: e.homeDir, Message: err.Error()}},
			})
		} else {
			fmt.Fprintf(e.stderr, "Configuration load failed: %v\n", err)
		}
		return 1
	}

	issues := ws.ValidateReport()
	if issues == nil {
		issues = []config.ValidationIssue{}
	}

	if *asJSON {
		enc := json.NewEncoder(e.stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{
			"valid":  len(issues) == 0,
			"issues": issues,
		})
		if len(issues) > 0 {
			return 1
		}
		return 0
	}

	if len(issues) == 0 {
		fmt.Fprintf(e.stdout, "OK: %s is valid and cross-OS portable (%d personas, %d skills, %d teams, 0 issues).\n",
			e.homeDir, len(ws.ListPersonas()), len(ws.ListSkills()), len(ws.ListTeams()))
		return 0
	}

	fmt.Fprintf(e.stdout, "Validation failed with %d issue(s):\n", len(issues))
	for _, iss := range issues {
		fmt.Fprintf(e.stdout, "  - %s\n", iss.String())
	}
	return 1
}

// --- 4. harness up & harness ui ---

func (e *cliEnv) cmdUp(ctx context.Context, args []string, defaultOpen bool) int {
	cmdName := "harness up"
	if defaultOpen {
		cmdName = "harness ui"
	}
	fs := newFlagSet(cmdName, e.stderr)
	portFlag := fs.Int("port", -1, "Loopback port to listen on (default from harness.yaml, typically 7470)")
	openFlag := fs.Bool("open", defaultOpen, "Open authenticated Web UI session in browser")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}

	ws, st, authToken, err := e.ensureBootstrappedWorkspace()
	if err != nil {
		fmt.Fprintf(e.stderr, "workspace setup failed: %v\n", err)
		return 1
	}

	port := ws.EffectiveServer().Port
	if *portFlag >= 0 {
		port = *portFlag
	}

	hot := os.Getenv("HARNESS_HOT_RESTART") == "1"
	if hot {
		port, err = strconv.Atoi(os.Getenv("HARNESS_HOT_PORT"))
		if err != nil || port <= 0 || port > 65535 {
			return 1
		}
		os.Unsetenv("HARNESS_HOT_RESTART")
		os.Unsetenv("HARNESS_HOT_PORT")
		*openFlag = false
	}
	// If daemon is already running (either on state/daemon.port or requested port), attach cleanly!
	if !hot && *portFlag < 0 {
		if _, activePort, alive := probeWorkspaceDaemon(ctx, st, port, authToken); alive {
			bootstrapURL := fmt.Sprintf("http://127.0.0.1:%d/auth/bootstrap?token=%s", activePort, authToken)
			fmt.Fprintf(e.stdout, "Harness daemon is already running on http://127.0.0.1:%d (http://localhost:%d)\n", activePort, activePort)
			fmt.Fprintf(e.stdout, "Web UI Bootstrap URL: %s\n", bootstrapURL)
			if *openFlag && !e.noBrowser {
				if bErr := openBrowserSafe(bootstrapURL); bErr != nil {
					fmt.Fprintf(e.stderr, "Note: could not auto-open browser (%v); open the URL above manually.\n", bErr)
				}
			}
			return 0
		}
	} else if !hot && port > 0 {
		if _, alive := probeRunningDaemon(ctx, port, authToken); alive {
			bootstrapURL := fmt.Sprintf("http://127.0.0.1:%d/auth/bootstrap?token=%s", port, authToken)
			fmt.Fprintf(e.stdout, "Harness daemon is already running on http://127.0.0.1:%d (http://localhost:%d)\n", port, port)
			fmt.Fprintf(e.stdout, "Web UI Bootstrap URL: %s\n", bootstrapURL)
			if *openFlag && !e.noBrowser {
				if bErr := openBrowserSafe(bootstrapURL); bErr != nil {
					fmt.Fprintf(e.stderr, "Note: could not auto-open browser (%v); open the URL above manually.\n", bErr)
				}
			}
			return 0
		}
	}

	// On WSL2 (when not in unit tests), automatically detect Windows Hyper-V excluded port ranges (like 4614-4713)
	// that prevent Windows wslrelay.exe from binding localhost:<port> on the Windows host!
	if !hot && len(e.testAdapters) == 0 && port > 0 {
		if safePort, note := resolveWSLSafePort(port); safePort != port {
			fmt.Fprintln(e.stdout, note)
			port = safePort
		}
	}

	eng, err := engine.New(engine.Options{
		Workspace: ws,
		Store:     st,
		Adapters:  e.testAdapters,
	})
	if err != nil {
		fmt.Fprintf(e.stderr, "engine init failed: %v\n", err)
		return 1
	}
	defer eng.Close()

	if recovered, rErr := eng.ReconcileInterruptedRuns(ctx); rErr == nil && len(recovered) > 0 {
		fmt.Fprintf(e.stdout, "Recovered %d interrupted Team Run(s) -> paused_interrupted (resumable in Web UI / CLI).\n", len(recovered))
	}

	path, err := upgrade.Executable()
	if err != nil {
		fmt.Fprintln(e.stderr, err)
		return 1
	}
	srv, err := server.New(server.Options{
		Executable: path,
		Version:    harnessVersion,
		Hot:        hot,
		Engine:     eng,
		Port:       port,
		AuthToken:  authToken,
	})
	if err != nil {
		fmt.Fprintf(e.stderr, "server init failed: %v\n", err)
		return 1
	}

	ln, err := srv.Listen()
	for n := 0; hot && n < 5 && isAddrInUse(err); n++ {
		time.Sleep(50 * time.Millisecond)
		ln, err = srv.Listen()
	}
	if err != nil {
		fmt.Fprintf(e.stderr, "listen on 127.0.0.1:%d failed: %v\n", port, err)
		return 1
	}
	cleanupPortFile := writeDaemonPortFile(st, srv.Port())
	defer cleanupPortFile()

	browserURL := srv.BootstrapURL()
	fmt.Fprintf(e.stdout, "Harness daemon listening on %s (and http://localhost:%d)\n", srv.BaseURL(), srv.Port())
	fmt.Fprintf(e.stdout, "Web UI Bootstrap URL: %s\n", browserURL)

	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- srv.Serve(ln)
	}()

	if err := eng.AutoResumeAfterUpgrade(ctx); err != nil {
		fmt.Fprintln(e.stderr, "auto-resume:", err)
	}
	if *openFlag && !e.noBrowser {
		go func(u string, wslDelay bool) {
			if wslDelay {
				// Give Windows wslrelay.exe ~700ms to notice the newly bound socket before opening browser.
				time.Sleep(700 * time.Millisecond)
			}
			if bErr := openBrowserSafe(u); bErr != nil {
				fmt.Fprintf(e.stderr, "Note: could not auto-open browser (%v); open the Bootstrap URL above manually.\n", bErr)
			}
		}(browserURL, isWSL2())
	}

	select {
	case <-srv.Restart():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = srv.Shutdown(shutCtx)
		cancel()
		if err != nil {
			fmt.Fprintln(e.stderr, err)
			return 1
		}
		cleanupPortFile()
		if err = srv.SaveSessions(); err != nil {
			fmt.Fprintln(e.stderr, err)
			return 1
		}
		eng.Close()
		env := append(os.Environ(), "HARNESS_HOT_RESTART=1", "HARNESS_HOT_PORT="+strconv.Itoa(srv.Port()))
		if err = hotRestartExec(path, os.Args, env); err != nil {
			fmt.Fprintln(e.stderr, "hot restart:", err)
			return 1
		}
		return 0
	case <-ctx.Done():
		fmt.Fprintf(e.stdout, "\nShutting down Harness daemon...\n")
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return 0
	case sErr := <-serveErrCh:
		if sErr != nil {
			fmt.Fprintf(e.stderr, "server error: %v\n", sErr)
			return 1
		}
		return 0
	}
}

// --- 5. harness chat ---

func (e *cliEnv) cmdChat(ctx context.Context, args []string) int {
	fs := newFlagSet("harness chat", e.stderr)
	model := fs.String("m", "", "Model name")
	fs.StringVar(model, "model", "", "Model name")
	tier := fs.String("t", "", "Abstract model tier (frontier, reasoning, coder, fast)")
	fs.StringVar(tier, "tier", "", "Abstract model tier")
	effort := fs.String("e", "", "Reasoning effort (low, medium, high, xhigh)")
	fs.StringVar(effort, "effort", "", "Reasoning effort")
	persona := fs.String("p", "", "Persona ID")
	fs.StringVar(persona, "persona", "", "Persona ID")
	backend := fs.String("b", "", "Backend provider (agy, codex, mock)")
	fs.StringVar(backend, "backend", "", "Backend provider")
	skillsCSV := fs.String("s", "", "Comma-separated skill IDs (e.g. harness-meta)")
	fs.StringVar(skillsCSV, "skills", "", "Comma-separated skill IDs")
	autonomy := fs.String("a", "", "Autonomy mode (full-access | workspace-auto | supervised)")
	fs.StringVar(autonomy, "autonomy", "", "Autonomy mode (full-access | workspace-auto | supervised)")
	paths := contextFlags(fs)
	cwd := fs.String("C", "", "Working directory (default: ~/HarnessWorkspaces/...)")
	fs.StringVar(cwd, "cwd", "", "Working directory")
	chatIDFlag := fs.String("chat", "", "Resume existing chat ID")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}

	ws, st, authToken, err := e.ensureBootstrappedWorkspace()
	if err != nil {
		fmt.Fprintf(e.stderr, "workspace setup failed: %v\n", err)
		return 1
	}

	var client *daemonClient
	if len(e.testAdapters) == 0 {
		if dc, _, alive := probeWorkspaceDaemon(ctx, st, ws.EffectiveServer().Port, authToken); alive {
			client = dc
		}
	}
	if client == nil {
		_, _, dc, cleanup, sErr := e.startInProcessDaemon(ws, st, authToken)
		if sErr != nil {
			fmt.Fprintf(e.stderr, "start local loopback engine failed: %v\n", sErr)
			return 1
		}
		defer cleanup()
		client = dc
	}

	var skills []string
	for _, item := range strings.Split(*skillsCSV, ",") {
		if s := strings.TrimSpace(item); s != "" {
			skills = append(skills, s)
		}
	}

	var chat server.ChatDetailResponse
	if strings.TrimSpace(*chatIDFlag) != "" {
		if _, err := client.doJSON(ctx, http.MethodGet, "/api/chats/"+strings.TrimSpace(*chatIDFlag), nil, &chat); err != nil {
			fmt.Fprintf(e.stderr, "open chat %q failed: %v\n", *chatIDFlag, err)
			return 1
		}
		if len(*paths) > 0 {
			var updated store.ChatRecord
			if _, err := client.doJSON(ctx, http.MethodPost, "/api/chats/"+chat.ID+"/context", map[string]any{"context_paths": append(chat.ContextPaths, (*paths)...)}, &updated); err != nil {
				fmt.Fprintf(e.stderr, "update chat context failed: %v\n", err)
				return 1
			}
			chat.ChatRecord = updated
		}
		if strings.TrimSpace(*autonomy) != "" {
			var updated store.ChatRecord
			if _, err := client.doJSON(ctx, http.MethodPost, "/api/chats/"+chat.ID+"/model", map[string]any{
				"autonomy": strings.TrimSpace(*autonomy),
			}, &updated); err != nil {
				fmt.Fprintf(e.stderr, "update chat autonomy failed: %v\n", err)
				return 1
			}
			chat.ChatRecord = updated
		}
	} else {
		var created store.ChatRecord
		_, err := client.doJSON(ctx, http.MethodPost, "/api/chats", map[string]any{
			"tier":          *tier,
			"backend":       *backend,
			"model":         *model,
			"effort":        *effort,
			"persona_id":    *persona,
			"skills":        skills,
			"autonomy":      strings.TrimSpace(*autonomy),
			"context_paths": *paths,
			"cwd":           *cwd,
		}, &created)
		if err != nil {
			fmt.Fprintf(e.stderr, "create chat failed: %v\n", err)
			return 1
		}
		chat.ChatRecord = created
	}

	var lastSeq int64
	for _, ev := range chat.Events {
		if ev.Seq > lastSeq {
			lastSeq = ev.Seq
		}
	}

	fmt.Fprintf(e.stdout, "Chat %s [%s / %s] (cwd: %s)\n", chat.ID, chat.Backend, chat.Model, chat.Cwd)
	fmt.Fprintf(e.stdout, "Commands: /model <model>, /tier <tier>, /autonomy <mode>, /promote <team_id> [goal], /quit\n\n")

	type lineResult struct {
		line string
		eof  bool
	}
	linesCh := make(chan lineResult, 16)
	go func() {
		scanner := bufio.NewScanner(e.stdin)
		scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
		for scanner.Scan() {
			linesCh <- lineResult{line: scanner.Text()}
		}
		linesCh <- lineResult{eof: true}
	}()

	for {
		fmt.Fprintf(e.stdout, "you> ")
		var in lineResult
		select {
		case <-ctx.Done():
			fmt.Fprintln(e.stdout)
			return 0
		case in = <-linesCh:
		}
		if in.eof {
			fmt.Fprintln(e.stdout)
			return 0
		}

		trimmed := strings.TrimSpace(in.line)
		if trimmed == "" {
			continue
		}

		// Slash commands
		if strings.HasPrefix(trimmed, "/") {
			fields := strings.Fields(trimmed)
			cmd := strings.ToLower(fields[0])
			switch cmd {
			case "/quit", "/exit":
				return 0
			case "/help":
				fmt.Fprintf(e.stdout, "  /model <model>            Switch model (or backend/model)\n")
				fmt.Fprintf(e.stdout, "  /tier <tier>              Switch abstract tier (frontier|reasoning|coder|fast)\n")
				fmt.Fprintf(e.stdout, "  /autonomy <mode>          Switch access mode (full-access|workspace-auto|supervised)\n")
				fmt.Fprintf(e.stdout, "  /promote <team_id> [goal] Promote chat transcript into a Team Run\n")
				fmt.Fprintf(e.stdout, "  /quit                     Exit chat\n")
				continue
			case "/autonomy":
				if len(fields) < 2 {
					fmt.Fprintf(e.stderr, "Usage: /autonomy <full-access|workspace-auto|supervised>\n")
					continue
				}
				var updated store.ChatRecord
				if _, err := client.doJSON(ctx, http.MethodPost, "/api/chats/"+chat.ID+"/model", map[string]any{"autonomy": fields[1]}, &updated); err != nil {
					fmt.Fprintf(e.stderr, "switch autonomy failed: %v\n", err)
					continue
				}
				chat.ChatRecord = updated
				fmt.Fprintf(e.stdout, "[switched autonomy -> %s]\n", chat.Autonomy)
				continue
			case "/model":
				if len(fields) < 2 {
					fmt.Fprintf(e.stderr, "Usage: /model <model> (or <backend>/<model>)\n")
					continue
				}
				arg := strings.TrimSpace(strings.TrimPrefix(trimmed, fields[0]))
				reqBody := map[string]any{"model": arg}
				if slash := strings.IndexByte(arg, '/'); slash > 0 {
					candBackend := strings.TrimSpace(arg[:slash])
					if candBackend == "agy" || candBackend == "codex" || candBackend == "claude" || candBackend == "mock" {
						reqBody["backend"] = candBackend
						reqBody["model"] = strings.TrimSpace(arg[slash+1:])
					}
				}
				var updated store.ChatRecord
				if _, err := client.doJSON(ctx, http.MethodPost, "/api/chats/"+chat.ID+"/model", reqBody, &updated); err != nil {
					fmt.Fprintf(e.stderr, "switch model failed: %v\n", err)
					continue
				}
				chat.ChatRecord = updated
				fmt.Fprintf(e.stdout, "[switched -> %s / %s (%s)]\n", chat.Backend, chat.Model, chat.Effort)
				continue
			case "/tier":
				if len(fields) < 2 {
					fmt.Fprintf(e.stderr, "Usage: /tier <frontier|reasoning|coder|fast>\n")
					continue
				}
				var updated store.ChatRecord
				if _, err := client.doJSON(ctx, http.MethodPost, "/api/chats/"+chat.ID+"/model", map[string]any{"tier": fields[1]}, &updated); err != nil {
					fmt.Fprintf(e.stderr, "switch tier failed: %v\n", err)
					continue
				}
				chat.ChatRecord = updated
				fmt.Fprintf(e.stdout, "[switched tier %s -> %s / %s (%s)]\n", chat.Tier, chat.Backend, chat.Model, chat.Effort)
				continue
			case "/promote":
				if len(fields) < 2 {
					fmt.Fprintf(e.stderr, "Usage: /promote <team_id> [optional goal]\n")
					continue
				}
				teamID := fields[1]
				goalText := ""
				if len(fields) > 2 {
					goalText = strings.TrimSpace(strings.Join(fields[2:], " "))
				}
				var runRec store.RunRecord
				_, err := client.doJSON(ctx, http.MethodPost, "/api/chats/"+chat.ID+"/promote", map[string]any{
					"team_id": teamID,
					"goal":    goalText,
				}, &runRec)
				if err != nil {
					fmt.Fprintf(e.stderr, "promote failed: %v\n", err)
					continue
				}
				fmt.Fprintf(e.stdout, "[promoted to Team Run %s (team=%s, artifact=chat-context.md)]\n", runRec.ID, runRec.TeamID)
				fmt.Fprintf(e.stdout, "Inspect with: harness runs show %s\n", runRec.ID)
				continue
			default:
				fmt.Fprintf(e.stderr, "Unknown command %q (type /help)\n", cmd)
				continue
			}
		}

		// Refresh latest seq before dispatching message
		var latest server.ChatDetailResponse
		if _, err := client.doJSON(ctx, http.MethodGet, "/api/chats/"+chat.ID, nil, &latest); err == nil {
			for _, ev := range latest.Events {
				if ev.Seq > lastSeq {
					lastSeq = ev.Seq
				}
			}
		}

		var receipt engine.ChatMessageReceipt
		if _, err := client.doJSON(ctx, http.MethodPost, "/api/chats/"+chat.ID+"/messages", map[string]string{"text": trimmed}, &receipt); err != nil {
			fmt.Fprintf(e.stderr, "send message failed: %v\n", err)
			continue
		}

		// Older daemons do not return IDs. With a FIFO, skip earlier turns,
		// including their permission prompts, until our message starts.
		started := receipt.MessageID == ""
		printedThoughtHeader := false
		printedTextDelta := false

		turnCtx, cancelStream := context.WithCancel(ctx)
		err := client.streamSSE(turnCtx, "/api/chats/"+chat.ID+"/events", lastSeq, func(ev store.Event) bool {
			if ev.Seq > lastSeq {
				lastSeq = ev.Seq
			}
			if !started {
				if ev.Type != "chat_message_started" && ev.Type != "chat_message_cancelled" {
					return false
				}
				var p struct {
					MessageID string `json:"message_id"`
				}
				if json.Unmarshal(ev.Payload, &p) != nil || p.MessageID != receipt.MessageID {
					return false
				}
				if ev.Type == "chat_message_cancelled" {
					fmt.Fprintln(e.stdout, "[message removed from queue]")
					return true
				}
				started = true
			}
			switch ev.Type {
			case "thought_delta":
				var p struct {
					Text string `json:"text"`
				}
				if json.Unmarshal(ev.Payload, &p) == nil && p.Text != "" {
					if !printedThoughtHeader {
						fmt.Fprintf(e.stdout, "[thinking] ")
						printedThoughtHeader = true
					}
					fmt.Fprint(e.stdout, p.Text)
				}
			case "tool_call":
				if printedThoughtHeader {
					fmt.Fprintln(e.stdout)
					printedThoughtHeader = false
				}
				var p adapter.StreamEvent
				if json.Unmarshal(ev.Payload, &p) == nil {
					fmt.Fprintf(e.stdout, "[tool] %s (%s)\n", p.ToolName, p.ToolStatus)
				}
			case "permission_requested":
				if printedThoughtHeader {
					fmt.Fprintln(e.stdout)
					printedThoughtHeader = false
				}
				var perm adapter.PermissionRequest
				if json.Unmarshal(ev.Payload, &perm) == nil {
					fmt.Fprintf(e.stdout, "\n[permission] Allow %s (%s)? [y/N/a (allow & full-access)]: ", perm.ToolName, perm.Title)
					allow := false
					grantFull := false
					select {
					case ans := <-linesCh:
						a := strings.ToLower(strings.TrimSpace(ans.line))
						if a == "a" || a == "all" || a == "full" || a == "full-access" {
							allow = true
							grantFull = true
						} else {
							allow = a == "y" || a == "yes"
						}
					case <-turnCtx.Done():
					}
					if grantFull {
						_, _ = client.doJSON(turnCtx, http.MethodPost, "/api/chats/"+chat.ID+"/model", map[string]any{"autonomy": "full-auto"}, nil)
					}
					_, _ = client.doJSON(turnCtx, http.MethodPost, fmt.Sprintf("/api/chats/%s/permissions/%s", chat.ID, perm.RequestID), map[string]bool{"allow": allow}, nil)
				}
			case "text_delta":
				if printedThoughtHeader {
					fmt.Fprintln(e.stdout)
					printedThoughtHeader = false
				}
				var p struct {
					Text string `json:"text"`
				}
				if json.Unmarshal(ev.Payload, &p) == nil && p.Text != "" {
					printedTextDelta = true
					fmt.Fprint(e.stdout, p.Text)
				}
			case "assistant_message":
				if printedThoughtHeader {
					fmt.Fprintln(e.stdout)
					printedThoughtHeader = false
				}
				var p struct {
					Text  string              `json:"text"`
					Usage *adapter.TokenUsage `json:"usage"`
				}
				if json.Unmarshal(ev.Payload, &p) == nil {
					if !printedTextDelta && p.Text != "" {
						fmt.Fprint(e.stdout, p.Text)
					}
					fmt.Fprintln(e.stdout)
					if p.Usage != nil && p.Usage.TotalTokens > 0 {
						fmt.Fprintf(e.stdout, "  [tokens: %d total (in %d / out %d)]\n\n", p.Usage.TotalTokens, p.Usage.InputTokens, p.Usage.OutputTokens)
					} else {
						fmt.Fprintln(e.stdout)
					}
				}
				return true
			case "turn_cancelled":
				fmt.Fprintln(e.stdout, "\n[turn cancelled]")
				return true
			case "turn_failed":
				var p struct {
					Error string `json:"error"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				fmt.Fprintf(e.stderr, "\n[turn failed: %s]\n\n", p.Error)
				return true
			}
			return false
		})
		cancelStream()
		if ctx.Err() != nil {
			stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			base := "/api/chats/" + chat.ID
			if !started {
				// It may have started while the stream was disconnecting.
				_, _ = client.doJSON(stopCtx, http.MethodDelete, base+"/queue/"+receipt.MessageID, nil, nil)
			}
			_, _ = client.doJSON(stopCtx, http.MethodPost, base+"/cancel?message_id="+receipt.MessageID, map[string]any{}, nil)
			cancel()
			return 0
		}
		if err != nil {
			fmt.Fprintf(e.stderr, "chat stream: %v\n", err)
		}
	}
}

// --- 6. harness run ---

func (e *cliEnv) cmdRun(ctx context.Context, args []string) int {
	fs := newFlagSet("harness run", e.stderr)
	teamID := fs.String("team", "", "Team ID from ~/.harness/teams/<id>.yaml (required)")
	goal := fs.String("goal", "", "Goal text for the team")
	goalFile := fs.String("goal-file", "", "Read goal text from file")
	fs.StringVar(goalFile, "task", "", "Alias for --goal-file")
	paths := contextFlags(fs)
	cwd := fs.String("C", "", "Target project directory (default: ~/HarnessWorkspaces/...)")
	fs.StringVar(cwd, "cwd", "", "Target project directory")
	duration := fs.String("duration", "", "Override max_wall_time budget (e.g. 1h, 6h)")
	maxTurns := fs.Int("max-turns", 0, "Override max_total_turns budget")
	autonomy := fs.String("autonomy", "", "Override autonomy (full-access | workspace-auto | supervised)")
	fs.StringVar(autonomy, "a", "", "Shorthand for --autonomy")
	unattended := fs.Bool("unattended", false, "Enable unattended mode (auto-deny external prompts)")
	profileSet := fs.String("profile-set", "", "Override model tier profile_set")
	asJSON := fs.Bool("json", false, "Print final RunRecord as JSON")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}

	hasUnattendedFlag := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "unattended" {
			hasUnattendedFlag = true
		}
	})

	if strings.TrimSpace(*teamID) == "" {
		fmt.Fprintf(e.stderr, "Error: --team <id> is required\n")
		return 2
	}
	resolvedGoal, err := resolveGoalInput(*goal, *goalFile)
	if err != nil {
		fmt.Fprintf(e.stderr, "Error: %v\n", err)
		return 2
	}

	ws, st, authToken, err := e.ensureBootstrappedWorkspace()
	if err != nil {
		fmt.Fprintf(e.stderr, "workspace setup failed: %v\n", err)
		return 1
	}

	var client *daemonClient
	attachedToDaemon := false
	if len(e.testAdapters) == 0 {
		if dc, _, alive := probeWorkspaceDaemon(ctx, st, ws.EffectiveServer().Port, authToken); alive {
			client = dc
			attachedToDaemon = true
		}
	}
	if client == nil {
		_, _, dc, cleanup, sErr := e.startInProcessDaemon(ws, st, authToken)
		if sErr != nil {
			fmt.Fprintf(e.stderr, "start local loopback engine failed: %v\n", sErr)
			return 1
		}
		defer cleanup()
		client = dc
	}

	reqPayload := map[string]any{
		"team_id":         strings.TrimSpace(*teamID),
		"goal":            resolvedGoal,
		"context_paths":   *paths,
		"cwd":             strings.TrimSpace(*cwd),
		"profile_set":     strings.TrimSpace(*profileSet),
		"autonomy":        strings.TrimSpace(*autonomy),
		"max_wall_time":   strings.TrimSpace(*duration),
		"max_total_turns": *maxTurns,
	}
	if hasUnattendedFlag {
		reqPayload["unattended"] = *unattended
	}

	var started store.RunRecord
	if _, err := client.doJSON(ctx, http.MethodPost, "/api/runs", reqPayload, &started); err != nil {
		fmt.Fprintf(e.stderr, "start run failed: %v\n", err)
		return 1
	}

	logOut := e.stdout
	if *asJSON {
		logOut = e.stderr
	}

	if attachedToDaemon {
		fmt.Fprintf(logOut, "Started Team Run %s via live daemon (watch simultaneously in Web UI!)\n", started.ID)
	} else {
		fmt.Fprintf(logOut, "Started Team Run %s (team=%s, cwd=%s)\n", started.ID, started.TeamID, started.Cwd)
	}

	// Stream run progress until terminal or paused state; stop gracefully on Ctrl+C!
	e.streamRunToCompletion(ctx, client, st, started.ID, logOut)

	var finalRun server.RunDetailResponse
	if _, err := client.doJSON(context.Background(), http.MethodGet, "/api/runs/"+started.ID, nil, &finalRun); err != nil {
		rec, sErr := st.GetRun(started.ID)
		if sErr != nil {
			fmt.Fprintf(e.stderr, "load final run failed: %v\n", err)
			return 1
		}
		finalRun.RunRecord = *rec
		finalRun.Artifacts, _ = st.ListArtifacts(started.ID)
	}

	artifactsDir := st.ArtifactsDir(finalRun.ID)
	if *asJSON {
		out := map[string]any{
			"run":           finalRun.RunRecord,
			"artifacts_dir": artifactsDir,
			"artifacts":     finalRun.Artifacts,
		}
		enc := json.NewEncoder(e.stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(out)
	} else {
		printRunSummary(e.stdout, finalRun.RunRecord, finalRun.Artifacts, artifactsDir)
	}

	if finalRun.Status == store.RunStatusFailed {
		return 1
	}
	return 0
}

func (e *cliEnv) streamRunToCompletion(ctx context.Context, client *daemonClient, st *store.Store, runID string, logOut io.Writer) {
	e.streamRunEventsAfter(ctx, client, st, runID, 0, false, logOut)
}

func (e *cliEnv) streamRunEventsAfter(
	ctx context.Context,
	client *daemonClient,
	st *store.Store,
	runID string,
	afterSeq int64,
	printTurnText bool,
	logOut io.Writer,
) {
	err := client.streamSSE(ctx, "/api/runs/"+runID+"/events", afterSeq, func(ev store.Event) bool {
		if ev.Seq <= afterSeq {
			return false
		}
		switch ev.Type {
		case "run_continued":
			var p struct {
				TargetAgentID  string `json:"target_agent_id"`
				PreviousStatus string `json:"previous_status"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			if p.PreviousStatus != "" {
				fmt.Fprintf(logOut, "  [continue] woke run (from %s) -> @%s\n", p.PreviousStatus, p.TargetAgentID)
			} else {
				fmt.Fprintf(logOut, "  [continue] -> @%s\n", p.TargetAgentID)
			}
		case "turn_started":
			fmt.Fprintf(logOut, "  [@%s] turn started\n", ev.AgentID)
		case "tool_call":
			var p adapter.StreamEvent
			if json.Unmarshal(ev.Payload, &p) == nil {
				fmt.Fprintf(logOut, "  [@%s] tool: %s\n", ev.AgentID, p.ToolName)
			}
		case "message_queued":
			var p struct {
				From    string `json:"from"`
				To      string `json:"to"`
				Summary string `json:"summary"`
			}
			if json.Unmarshal(ev.Payload, &p) == nil {
				oneLine := truncateRunes(strings.ReplaceAll(strings.TrimSpace(p.Summary), "\n", " "), 100)
				fmt.Fprintf(logOut, "  [msg] @%s -> @%s: %s\n", p.From, p.To, oneLine)
			}
		case "artifact_updated":
			var meta store.ArtifactMeta
			if json.Unmarshal(ev.Payload, &meta) == nil {
				fmt.Fprintf(logOut, "  [artifact] %s (rev %d) by @%s — %s\n", meta.Name, meta.Revision, ev.AgentID, meta.Summary)
			}
		case "turn_completed":
			if printTurnText {
				var p struct {
					Text string `json:"text"`
				}
				if json.Unmarshal(ev.Payload, &p) == nil && strings.TrimSpace(p.Text) != "" {
					fmt.Fprintf(logOut, "\n[@%s]\n%s\n\n", ev.AgentID, strings.TrimSpace(p.Text))
				}
			}
		case "run_wrapping_up":
			var p struct {
				Reason string `json:"reason"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			fmt.Fprintf(logOut, "  [wrap-up] entering protected wrap-up reserve (%s)\n", p.Reason)
		case "run_waiting_user", "run_completed", "run_failed", "run_stopped", "run_paused":
			return true
		}
		return false
	})

	if err != nil || ctx.Err() != nil {
		// Graceful Ctrl+C cancellation: stop the run so worker processes terminate cleanly!
		if ctx.Err() != nil {
			fmt.Fprintf(logOut, "\nInterrupt received — stopping Team Run %s...\n", runID)
			stopCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			_, _ = client.doJSON(stopCtx, http.MethodPost, "/api/runs/"+runID+"/stop", map[string]any{}, nil)
			cancel()
		}
	}
	_ = st
}

func printRunSummary(w io.Writer, rec store.RunRecord, artifacts []store.ArtifactMeta, artifactsDir string) {
	fmt.Fprintf(w, "\nRun Summary: %s\n", rec.ID)
	fmt.Fprintf(w, "────────────────────────────────────────────────────────\n")
	fmt.Fprintf(w, "Team:        %s (%s)\n", rec.TeamID, rec.TeamName)
	fmt.Fprintf(w, "Status:      %s%s\n", rec.Status, ternary(rec.CompletionStatus != "", " ("+rec.CompletionStatus+")", ""))
	fmt.Fprintf(w, "Workspace:   %s\n", rec.Cwd)
	fmt.Fprintf(w, "Metrics:     turns=%d | tool_calls=%d | tokens=%d | wall_time=%dms\n",
		rec.Metrics.TotalTurns, rec.Metrics.TotalToolCalls, rec.Metrics.TotalTokens, rec.Metrics.WallTimeMs)
	if strings.TrimSpace(rec.FinalSummary) != "" {
		fmt.Fprintf(w, "\nFinal Report:\n%s\n", strings.TrimSpace(rec.FinalSummary))
	}
	if len(artifacts) > 0 {
		fmt.Fprintf(w, "\nBoard Artifacts (%s):\n", artifactsDir)
		for _, a := range artifacts {
			fmt.Fprintf(w, "  • %s (rev %d, %d bytes) -> %s\n", a.Name, a.Revision, a.SizeBytes, filepath.Join(artifactsDir, a.Name))
		}
	}
}

// --- 7. harness runs ---

func (e *cliEnv) cmdRuns(ctx context.Context, args []string) int {
	sub := "list"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = args[0]
		rest = args[1:]
	} else if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprintf(e.stdout, "Usage: harness runs [list | show <id> [--json] | send <id> \"<message>\" [--to <member_id>] [--interrupt] [--no-wait] | autonomy <id> <full-access|workspace-auto|supervised> [--agent <member_id>] | pause <id> | resume <id> [--profile-set <ps>] | wrapup <id> | stop <id>]\n")
		return 0
	}

	ws, st, authToken, err := e.ensureBootstrappedWorkspace()
	if err != nil {
		fmt.Fprintf(e.stderr, "workspace setup failed: %v\n", err)
		return 1
	}

	var liveClient *daemonClient
	if dc, _, alive := probeWorkspaceDaemon(ctx, st, ws.EffectiveServer().Port, authToken); alive {
		liveClient = dc
	}

	switch sub {
	case "list":
		fs := newFlagSet("harness runs list", e.stderr)
		asJSON := fs.Bool("json", false, "Output runs list as JSON")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		var runs []store.RunRecord
		if liveClient != nil {
			_, err = liveClient.doJSON(ctx, http.MethodGet, "/api/runs", nil, &runs)
		} else {
			runs, err = st.ListRuns()
		}
		if err != nil {
			fmt.Fprintf(e.stderr, "list runs failed: %v\n", err)
			return 1
		}
		if runs == nil {
			runs = []store.RunRecord{}
		}
		if *asJSON {
			enc := json.NewEncoder(e.stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(runs)
			return 0
		}
		if len(runs) == 0 {
			fmt.Fprintf(e.stdout, "No team runs found.\n")
			return 0
		}
		tw := tabwriter.NewWriter(e.stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "RUN ID\tTEAM\tSTATUS\tTURNS\tTOOLS\tGOAL")
		for _, r := range runs {
			g := truncateRunes(strings.ReplaceAll(strings.TrimSpace(r.Goal), "\n", " "), 36)
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%s\n", r.ID, r.TeamID, r.Status, r.Metrics.TotalTurns, r.Metrics.TotalToolCalls, g)
		}
		_ = tw.Flush()
		return 0

	case "show":
		asJSON := false
		var runID string
		for _, a := range rest {
			if a == "--json" {
				asJSON = true
			} else if !strings.HasPrefix(a, "-") && runID == "" {
				runID = a
			}
		}
		if runID == "" {
			fmt.Fprintf(e.stderr, "Usage: harness runs show <run_id> [--json]\n")
			return 2
		}
		rec, err := st.GetRun(runID)
		if err != nil {
			fmt.Fprintf(e.stderr, "get run failed: %v\n", err)
			return 1
		}
		arts, _ := st.ListArtifacts(runID)
		if arts == nil {
			arts = []store.ArtifactMeta{}
		}
		if asJSON {
			enc := json.NewEncoder(e.stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(map[string]any{
				"run":           rec,
				"artifacts_dir": st.ArtifactsDir(runID),
				"artifacts":     arts,
			})
			return 0
		}
		printRunSummary(e.stdout, *rec, arts, st.ArtifactsDir(runID))
		return 0

	case "pause", "wrapup", "stop":
		if len(rest) == 0 {
			fmt.Fprintf(e.stderr, "Usage: harness runs %s <run_id>\n", sub)
			return 2
		}
		runID := strings.TrimSpace(rest[0])
		if liveClient != nil {
			var updated store.RunRecord
			if _, err := liveClient.doJSON(ctx, http.MethodPost, fmt.Sprintf("/api/runs/%s/%s", runID, sub), map[string]any{}, &updated); err != nil {
				fmt.Fprintf(e.stderr, "%s failed: %v\n", sub, err)
				return 1
			}
			fmt.Fprintf(e.stdout, "Run %s -> %s\n", updated.ID, updated.Status)
			return 0
		}
		if sub == "stop" {
			eng, err := engine.New(engine.Options{Workspace: ws, Store: st, Adapters: e.testAdapters})
			if err != nil {
				fmt.Fprintf(e.stderr, "engine init failed: %v\n", err)
				return 1
			}
			defer eng.Close()
			if err := eng.StopRun(ctx, runID); err != nil {
				fmt.Fprintf(e.stderr, "stop failed: %v\n", err)
				return 1
			}
			fmt.Fprintf(e.stdout, "Run %s -> stopped\n", runID)
			return 0
		}
		fmt.Fprintf(e.stderr, "No active Harness daemon found on port %d; '%s' requires a live run inside 'harness up'.\n", ws.EffectiveServer().Port, sub)
		return 1

	case "resume":
		var runID, profileSet string
		for i := 0; i < len(rest); i++ {
			if rest[i] == "--profile-set" && i+1 < len(rest) {
				profileSet = rest[i+1]
				i++
			} else if strings.HasPrefix(rest[i], "--profile-set=") {
				profileSet = strings.TrimPrefix(rest[i], "--profile-set=")
			} else if !strings.HasPrefix(rest[i], "-") && runID == "" {
				runID = rest[i]
			}
		}
		if runID == "" {
			fmt.Fprintf(e.stderr, "Usage: harness runs resume <run_id> [--profile-set <name>]\n")
			return 2
		}
		if liveClient != nil {
			var updated store.RunRecord
			if _, err := liveClient.doJSON(ctx, http.MethodPost, fmt.Sprintf("/api/runs/%s/resume", runID), map[string]string{"profile_set": profileSet}, &updated); err != nil {
				fmt.Fprintf(e.stderr, "resume failed: %v\n", err)
				return 1
			}
			fmt.Fprintf(e.stdout, "Resumed Run %s on daemon (status=%s)\n", updated.ID, updated.Status)
			return 0
		}
		// Run in-process when daemon is not running
		_, _, dc, cleanup, sErr := e.startInProcessDaemon(ws, st, authToken)
		if sErr != nil {
			fmt.Fprintf(e.stderr, "start local loopback engine failed: %v\n", sErr)
			return 1
		}
		defer cleanup()

		var updated store.RunRecord
		if _, err := dc.doJSON(ctx, http.MethodPost, fmt.Sprintf("/api/runs/%s/resume", runID), map[string]string{"profile_set": profileSet}, &updated); err != nil {
			fmt.Fprintf(e.stderr, "resume failed: %v\n", err)
			return 1
		}
		fmt.Fprintf(e.stdout, "Resumed Run %s in-process; streaming until completion...\n", updated.ID)
		e.streamRunToCompletion(ctx, dc, st, runID, e.stdout)
		finalRec, _ := st.GetRun(runID)
		if finalRec != nil {
			arts, _ := st.ListArtifacts(runID)
			printRunSummary(e.stdout, *finalRec, arts, st.ArtifactsDir(runID))
		}
		return 0

	case "autonomy":
		var positional []string
		var agentID string
		asJSON := false
		for i := 0; i < len(rest); i++ {
			arg := rest[i]
			switch {
			case arg == "-h" || arg == "--help":
				fmt.Fprintf(e.stdout, "Usage: harness runs autonomy <run_id> <full-access|workspace-auto|supervised> [--agent <member_id>] [--json]\n")
				return 0
			case arg == "--json":
				asJSON = true
			case (arg == "--agent" || arg == "-a") && i+1 < len(rest):
				agentID = strings.TrimSpace(rest[i+1])
				i++
			case strings.HasPrefix(arg, "--agent="):
				agentID = strings.TrimSpace(strings.TrimPrefix(arg, "--agent="))
			case strings.HasPrefix(arg, "-"):
				fmt.Fprintf(e.stderr, "Unknown flag %q\nUsage: harness runs autonomy <run_id> <full-access|workspace-auto|supervised> [--agent <member_id>]\n", arg)
				return 2
			default:
				if s := strings.TrimSpace(arg); s != "" {
					positional = append(positional, s)
				}
			}
		}
		if len(positional) < 2 {
			fmt.Fprintf(e.stderr, "Usage: harness runs autonomy <run_id> <full-access|workspace-auto|supervised> [--agent <member_id>]\n")
			return 2
		}
		runID := positional[0]
		mode := positional[1]

		var updated *store.RunRecord
		if liveClient != nil {
			var rec store.RunRecord
			if _, err := liveClient.doJSON(ctx, http.MethodPost, fmt.Sprintf("/api/runs/%s/autonomy", runID), map[string]string{
				"autonomy": mode,
				"agent_id": agentID,
			}, &rec); err != nil {
				fmt.Fprintf(e.stderr, "update run autonomy failed: %v\n", err)
				return 1
			}
			updated = &rec
		} else {
			eng, err := engine.New(engine.Options{Workspace: ws, Store: st, Adapters: e.testAdapters})
			if err != nil {
				fmt.Fprintf(e.stderr, "engine init failed: %v\n", err)
				return 1
			}
			defer eng.Close()
			rec, err := eng.SetRunAutonomy(ctx, runID, agentID, mode)
			if err != nil {
				fmt.Fprintf(e.stderr, "update run autonomy failed: %v\n", err)
				return 1
			}
			updated = rec
		}

		if asJSON {
			enc := json.NewEncoder(e.stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(updated)
			return 0
		}
		if agentID != "" {
			fmt.Fprintf(e.stdout, "Run %s (@%s) autonomy -> %s\n", updated.ID, agentID, updated.Agents[agentID].Autonomy)
		} else {
			fmt.Fprintf(e.stdout, "Run %s autonomy -> %s\n", updated.ID, updated.Autonomy)
		}
		return 0

	case "send", "ask", "continue":
		var positional []string
		var toAgent string
		interrupt := false
		noWait := false
		asJSON := false
		for i := 0; i < len(rest); i++ {
			arg := rest[i]
			switch {
			case arg == "-h" || arg == "--help":
				fmt.Fprintf(e.stdout, "Usage: harness runs %s <run_id> \"<message or follow-up task>\" [--to <agent_id>] [--interrupt] [--no-wait] [--json]\n", sub)
				return 0
			case arg == "--interrupt" || arg == "-i":
				interrupt = true
			case arg == "--no-wait":
				noWait = true
			case arg == "--json":
				asJSON = true
			case (arg == "--to" || arg == "-t" || arg == "--agent") && i+1 < len(rest):
				toAgent = strings.TrimSpace(rest[i+1])
				i++
			case strings.HasPrefix(arg, "--to="):
				toAgent = strings.TrimSpace(strings.TrimPrefix(arg, "--to="))
			case strings.HasPrefix(arg, "--agent="):
				toAgent = strings.TrimSpace(strings.TrimPrefix(arg, "--agent="))
			case strings.HasPrefix(arg, "-"):
				fmt.Fprintf(e.stderr, "Unknown flag %q\nUsage: harness runs %s <run_id> \"<message>\" [--to <agent_id>] [--interrupt] [--no-wait]\n", arg, sub)
				return 2
			default:
				positional = append(positional, arg)
			}
		}
		if len(positional) < 2 {
			fmt.Fprintf(e.stderr, "Usage: harness runs %s <run_id> \"<message or follow-up task>\" [--to <agent_id>] [--interrupt] [--no-wait]\n", sub)
			return 2
		}
		runID := strings.TrimSpace(positional[0])
		msgText := strings.TrimSpace(strings.Join(positional[1:], " "))
		if runID == "" || msgText == "" {
			fmt.Fprintf(e.stderr, "Usage: harness runs %s <run_id> \"<message or follow-up task>\" [--to <agent_id>] [--interrupt] [--no-wait]\n", sub)
			return 2
		}
		if noWait && liveClient == nil {
			fmt.Fprintf(e.stderr, "--no-wait requires a running Harness daemon ('harness up'); omit --no-wait to run and stream in-process.\n")
			return 1
		}

		// Record existing max sequence before dispatching the follow-up message so we only stream THIS round's events!
		var beforeSeq int64
		if existingEvents, rErr := st.ReadRunEvents(runID, 0); rErr == nil {
			for _, ev := range existingEvents {
				if ev.Seq > beforeSeq {
					beforeSeq = ev.Seq
				}
			}
		}

		client := liveClient
		if client == nil {
			_, _, dc, cleanup, sErr := e.startInProcessDaemon(ws, st, authToken)
			if sErr != nil {
				fmt.Fprintf(e.stderr, "start local loopback engine failed: %v\n", sErr)
				return 1
			}
			defer cleanup()
			client = dc
		}

		var sendResp struct {
			Status        string `json:"status"`
			RunID         string `json:"run_id"`
			TargetAgentID string `json:"target_agent_id"`
			RunStatus     string `json:"run_status"`
		}
		if _, err := client.doJSON(ctx, http.MethodPost, fmt.Sprintf("/api/runs/%s/messages", runID), map[string]any{
			"target_agent_id": toAgent,
			"text":            msgText,
			"interrupt":       interrupt,
		}, &sendResp); err != nil {
			fmt.Fprintf(e.stderr, "send message to run %s failed: %v\n", runID, err)
			return 1
		}

		resolvedTarget := sendResp.TargetAgentID
		if resolvedTarget == "" {
			resolvedTarget = toAgent
		}

		if noWait {
			if asJSON {
				enc := json.NewEncoder(e.stdout)
				enc.SetIndent("", "  ")
				_ = enc.Encode(sendResp)
			} else {
				fmt.Fprintf(e.stdout, "Queued message for Run %s -> @%s\n", runID, resolvedTarget)
			}
			return 0
		}

		logOut := e.stdout
		if asJSON {
			logOut = e.stderr
		}
		fmt.Fprintf(logOut, "Sent message to Run %s (@%s); streaming round...\n", runID, resolvedTarget)
		e.streamRunEventsAfter(ctx, client, st, runID, beforeSeq, true, logOut)

		var finalRun server.RunDetailResponse
		if _, err := client.doJSON(context.Background(), http.MethodGet, "/api/runs/"+runID, nil, &finalRun); err != nil {
			rec, sErr := st.GetRun(runID)
			if sErr != nil {
				fmt.Fprintf(e.stderr, "load final run failed: %v\n", err)
				return 1
			}
			finalRun.RunRecord = *rec
			finalRun.Artifacts, _ = st.ListArtifacts(runID)
		}

		artifactsDir := st.ArtifactsDir(finalRun.ID)
		if asJSON {
			out := map[string]any{
				"run":           finalRun.RunRecord,
				"artifacts_dir": artifactsDir,
				"artifacts":     finalRun.Artifacts,
			}
			enc := json.NewEncoder(e.stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(out)
		} else if finalRun.Status == store.RunStatusWaitingUser {
			fmt.Fprintf(e.stdout, "Run %s -> %s (ready for next question or task; sessions hibernated, turns=%d)\n",
				finalRun.ID, finalRun.Status, finalRun.Metrics.TotalTurns)
		} else {
			printRunSummary(e.stdout, finalRun.RunRecord, finalRun.Artifacts, artifactsDir)
		}

		if finalRun.Status == store.RunStatusFailed {
			return 1
		}
		return 0

	default:
		fmt.Fprintf(e.stderr, "Unknown runs subcommand %q (expected list, show, send, ask, continue, autonomy, pause, resume, wrapup, or stop)\n", sub)
		return 2
	}
}

// --- 8. harness bench ---

func (e *cliEnv) cmdBench(ctx context.Context, args []string) int {
	fs := newFlagSet("harness bench", e.stderr)
	teamsCSV := fs.String("teams", "", "Comma-separated team IDs to compare (e.g. starter-pair,my-team)")
	goal := fs.String("goal", "", "Benchmark task / goal text")
	goalFile := fs.String("goal-file", "", "Path to markdown/text file containing benchmark task")
	fs.StringVar(goalFile, "task", "", "Alias for --goal-file")
	paths := contextFlags(fs)
	cwd := fs.String("C", "", "Optional source project directory to clone per team")
	fs.StringVar(cwd, "workdir", "", "Alias for -C")
	judge := fs.String("judge", "", "Optional critic persona ID for comparative verdict")
	profileSet := fs.String("profile-set", "", "Optional profile_set override")
	duration := fs.String("duration", "", "Optional max_wall_time override per team")
	maxTurns := fs.Int("max-turns", 0, "Optional max_total_turns override per team")
	asJSON := fs.Bool("json", false, "Output BenchmarkReport as JSON")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}

	var teamIDs []string
	for _, item := range strings.Split(*teamsCSV, ",") {
		if id := strings.TrimSpace(item); id != "" {
			teamIDs = append(teamIDs, id)
		}
	}
	if len(teamIDs) == 0 {
		fmt.Fprintf(e.stderr, "Error: --teams <team1,team2> is required\n")
		return 2
	}
	resolvedGoal, err := resolveGoalInput(*goal, *goalFile)
	if err != nil {
		fmt.Fprintf(e.stderr, "Error: %v\n", err)
		return 2
	}

	ws, st, authToken, err := e.ensureBootstrappedWorkspace()
	if err != nil {
		fmt.Fprintf(e.stderr, "workspace setup failed: %v\n", err)
		return 1
	}

	eng, _, _, cleanup, err := e.startInProcessDaemon(ws, st, authToken)
	if err != nil {
		fmt.Fprintf(e.stderr, "start benchmark engine failed: %v\n", err)
		return 1
	}
	defer cleanup()

	rep, err := eng.RunBenchmark(ctx, engine.BenchmarkParams{
		Task:           resolvedGoal,
		TeamIDs:        teamIDs,
		ContextPaths:   *paths,
		SourceWorkdir:  strings.TrimSpace(*cwd),
		ProfileSet:     strings.TrimSpace(*profileSet),
		MaxWallTime:    strings.TrimSpace(*duration),
		MaxTotalTurns:  *maxTurns,
		JudgePersonaID: strings.TrimSpace(*judge),
	})
	if err != nil {
		fmt.Fprintf(e.stderr, "benchmark failed: %v\n", err)
		return 1
	}

	if *asJSON {
		enc := json.NewEncoder(e.stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
		return 0
	}

	fmt.Fprintf(e.stdout, "Benchmark Comparison (%d team(s))\n", len(rep.Results))
	fmt.Fprintf(e.stdout, "──────────────────────────────────────────────────────────────────────────────\n")
	tw := tabwriter.NewWriter(e.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "TEAM\tSTATUS\tWALL(ms)\tTURNS\tTOOLS\tTOKENS\tQUOTA Δ\tARTIFACTS DIR")
	for _, r := range rep.Results {
		fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%d\t%.1f%%\t%s\n",
			r.TeamID, r.Status, r.WallTimeMs, r.TotalTurns, r.TotalToolCalls, r.TotalTokens, r.QuotaUsedDeltaPct, r.ArtifactsDir)
	}
	_ = tw.Flush()

	if strings.TrimSpace(rep.JudgeVerdict) != "" {
		fmt.Fprintf(e.stdout, "\nJudge Verdict (%s):\n%s\n", *judge, strings.TrimSpace(rep.JudgeVerdict))
	}
	return 0
}

// --- 9. harness mcp-stdio ---

func (e *cliEnv) cmdMCPStdio(ctx context.Context, args []string) int {
	fs := newFlagSet("harness mcp-stdio", e.stderr)
	urlFlag := fs.String("url", "", "Loopback Streamable HTTP /mcp URL (default: $HARNESS_MCP_URL)")
	tokenFlag := fs.String("token", "", "Agent bearer token (default: $HARNESS_AGENT_TOKEN)")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}

	endpointURL := strings.TrimSpace(*urlFlag)
	if endpointURL == "" {
		endpointURL = strings.TrimSpace(os.Getenv("HARNESS_MCP_URL"))
	}
	token := strings.TrimSpace(*tokenFlag)
	if token == "" {
		token = strings.TrimSpace(os.Getenv("HARNESS_AGENT_TOKEN"))
	}
	if endpointURL == "" || token == "" {
		fmt.Fprintf(e.stderr, "Error: both --url ($HARNESS_MCP_URL) and --token ($HARNESS_AGENT_TOKEN) are required\n")
		return 2
	}

	if err := mcp.RunStdioProxy(ctx, endpointURL, token, e.stdin, e.stdout); err != nil && ctx.Err() == nil {
		fmt.Fprintf(e.stderr, "mcp-stdio error: %v\n", err)
		return 1
	}
	return 0
}

// --- Small Helpers ---

func resolveGoalInput(goalText, goalFilePath string) (string, error) {
	parts := []string{}
	if strings.TrimSpace(goalText) != "" {
		parts = append(parts, strings.TrimSpace(goalText))
	}
	if strings.TrimSpace(goalFilePath) != "" {
		data, err := os.ReadFile(config.ExpandHome(goalFilePath))
		if err != nil {
			return "", fmt.Errorf("read goal file %q: %w", goalFilePath, err)
		}
		if s := strings.TrimSpace(string(data)); s != "" {
			parts = append(parts, s)
		}
	}
	combined := strings.TrimSpace(strings.Join(parts, "\n\n"))
	if combined == "" {
		return "", fmt.Errorf("goal is required (pass --goal \"...\" or --goal-file <path>)")
	}
	return combined, nil
}

func ternary(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}

func contextFlags(fs *flag.FlagSet) *[]string {
	var paths []string
	for _, name := range []string{"add-dir", "path"} {
		fs.Func(name, "Additional context directory or file (repeatable)", func(v string) error { paths = append(paths, v); return nil })
	}
	return &paths
}
