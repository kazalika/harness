package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"harness/internal/config"
	"harness/internal/engine"
	"harness/internal/server"
	"harness/internal/store"
	"harness/templates"
)

type daemonClient struct {
	baseURL    string
	authToken  string
	httpClient *http.Client
	streamHTTP *http.Client
}

func newDaemonClient(baseURL, authToken string) *daemonClient {
	return &daemonClient{
		baseURL:    strings.TrimRight(baseURL, "/"),
		authToken:  strings.TrimSpace(authToken),
		httpClient: &http.Client{Timeout: 30 * time.Second},
		streamHTTP: &http.Client{Timeout: 0}, // No timeout for SSE streams
	}
}

func (c *daemonClient) doJSON(ctx context.Context, method, path string, reqBody any, out any) (int, error) {
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return 0, err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.authToken)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errObj struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(respBytes, &errObj) == nil && errObj.Error != "" {
			return resp.StatusCode, fmt.Errorf("%s", errObj.Error)
		}
		return resp.StatusCode, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	if out != nil && len(bytes.TrimSpace(respBytes)) > 0 {
		if err := json.Unmarshal(respBytes, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode response: %w", err)
		}
	}
	return resp.StatusCode, nil
}

// streamSSE connects to an SSE endpoint (/api/chats/{id}/events or /api/runs/{id}/events)
// with Bearer authentication and invokes onEvent for each store.Event until onEvent returns stop=true or ctx ends.
func (c *daemonClient) streamSSE(ctx context.Context, path string, afterSeq int64, onEvent func(ev store.Event) (stop bool)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.authToken)
	req.Header.Set("Accept", "text/event-stream")
	if afterSeq > 0 {
		req.Header.Set("Last-Event-ID", fmt.Sprintf("%d", afterSeq))
	}

	resp, err := c.streamHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("SSE HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}

	scanner := bufio.NewScanner(resp.Body)
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 8*1024*1024)

	var dataLines []string
	dispatch := func() bool {
		if len(dataLines) == 0 {
			return false
		}
		raw := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		var ev store.Event
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			return false
		}
		return onEvent(ev)
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if stop := dispatch(); stop {
				return nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			val := strings.TrimPrefix(line, "data:")
			val = strings.TrimPrefix(val, " ")
			dataLines = append(dataLines, val)
		}
	}
	_ = dispatch()
	if err := scanner.Err(); err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}

// probeRunningDaemon checks whether a Harness daemon is already listening on 127.0.0.1:<port>
// and authenticated with our local state/auth.token.
func probeRunningDaemon(ctx context.Context, port int, authToken string) (*daemonClient, bool) {
	if port <= 0 || strings.TrimSpace(authToken) == "" {
		return nil, false
	}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	probeCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, baseURL+"/api/catalog", nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set("Authorization", "Bearer "+authToken)
	client := &http.Client{Timeout: 2500 * time.Millisecond}
	resp, err := client.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode == http.StatusOK {
		return newDaemonClient(baseURL, authToken), true
	}
	return nil, false
}

// probeWorkspaceDaemon checks state/daemon.port first (in case WSL auto-shifted an excluded port or custom --port is active),
// then falls back to configuredPort.
func probeWorkspaceDaemon(ctx context.Context, st *store.Store, configuredPort int, authToken string) (*daemonClient, int, bool) {
	if st != nil {
		if b, err := os.ReadFile(filepath.Join(st.StateDir(), "daemon.port")); err == nil {
			if p, pErr := strconv.Atoi(strings.TrimSpace(string(b))); pErr == nil && p > 0 {
				if dc, ok := probeRunningDaemon(ctx, p, authToken); ok {
					return dc, p, true
				}
			}
		}
	}
	if configuredPort > 0 {
		if dc, ok := probeRunningDaemon(ctx, configuredPort, authToken); ok {
			return dc, configuredPort, true
		}
	}
	return nil, 0, false
}

func writeDaemonPortFile(st *store.Store, port int) func() {
	if st == nil || port <= 0 {
		return func() {}
	}
	p := filepath.Join(st.StateDir(), "daemon.port")
	_ = os.WriteFile(p, []byte(strconv.Itoa(port)+"\n"), 0o600)
	return func() {
		_ = os.Remove(p)
	}
}

type portRange struct {
	start int
	end   int
}

// resolveWSLSafePort checks Windows `netsh.exe interface ipv4 show excludedportrange protocol=tcp`
// because Hyper-V / WinNAT reserves dynamic 100-port blocks (like 4614-4713) on Windows, causing
// wslrelay.exe to silently fail forwarding localhost:<port> on the Windows host!
func resolveWSLSafePort(preferred int) (int, string) {
	if preferred <= 0 || !isWSL2() {
		return preferred, ""
	}
	netsh, err := exec.LookPath("netsh.exe")
	if err != nil {
		return preferred, ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, netsh, "interface", "ipv4", "show", "excludedportrange", "protocol=tcp").Output()
	if err != nil || len(out) == 0 {
		return preferred, ""
	}

	var ranges []portRange
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		lo, err1 := strconv.Atoi(fields[0])
		hi, err2 := strconv.Atoi(fields[1])
		if err1 == nil && err2 == nil && lo > 0 && hi >= lo && hi <= 65535 {
			ranges = append(ranges, portRange{start: lo, end: hi})
		}
	}

	inExcluded := func(p int) (portRange, bool) {
		for _, r := range ranges {
			if p >= r.start && p <= r.end {
				return r, true
			}
		}
		return portRange{}, false
	}

	hit, blocked := inExcluded(preferred)
	if !blocked {
		return preferred, ""
	}

	// Prefer DefaultPort (7470) first if free, otherwise step above the blocked range.
	candidates := []int{config.DefaultPort}
	for p := hit.end + 1; p < hit.end+500 && p < 65000; p++ {
		candidates = append(candidates, p)
	}
	for _, cand := range candidates {
		if _, bad := inExcluded(cand); !bad {
			note := fmt.Sprintf("Note: TCP port %d is inside Windows Hyper-V excluded port range (%d-%d), where Windows blocks localhost forwarding; switched to port %d.", preferred, hit.start, hit.end, cand)
			return cand, note
		}
	}
	return preferred, ""
}

// ensureBootstrappedWorkspace auto-initializes $HARNESS_HOME if harness.yaml is not present yet, then loads Workspace + Store.
func (e *cliEnv) ensureBootstrappedWorkspace() (*config.Workspace, *store.Store, string, error) {
	harnessYAML := filepath.Join(e.homeDir, "harness.yaml")
	if _, err := os.Stat(harnessYAML); err != nil {
		if _, bErr := templates.BootstrapHome(e.homeDir, false); bErr != nil {
			return nil, nil, "", bErr
		}
	}
	ws, err := config.Load(e.homeDir)
	if err != nil {
		return nil, nil, "", err
	}
	st, err := store.New(filepath.Join(e.homeDir, "state"))
	if err != nil {
		return nil, nil, "", err
	}
	tok, err := st.EnsureAuthToken()
	if err != nil {
		return nil, nil, "", err
	}
	return ws, st, tok, nil
}

// startInProcessDaemon spins up an in-process Engine + ephemeral loopback HTTP/SSE/MCP server on 127.0.0.1:0.
func (e *cliEnv) startInProcessDaemon(ws *config.Workspace, st *store.Store, authToken string) (*engine.Engine, *server.Server, *daemonClient, func(), error) {
	eng, err := engine.New(engine.Options{
		Workspace: ws,
		Store:     st,
		Adapters:  e.testAdapters,
	})
	if err != nil {
		return nil, nil, nil, nil, err
	}

	srv, err := server.New(server.Options{
		Engine:    eng,
		Port:      0,
		AuthToken: authToken,
	})
	if err != nil {
		_ = eng.Close()
		return nil, nil, nil, nil, err
	}

	ln, err := srv.Listen()
	if err != nil {
		_ = eng.Close()
		return nil, nil, nil, nil, err
	}

	go func() {
		_ = srv.Serve(ln)
	}()

	cleanup := func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		_ = eng.Close()
	}

	return eng, srv, newDaemonClient(srv.BaseURL(), authToken), cleanup, nil
}

// isWSL2 detects Windows Subsystem for Linux via /proc/version.
func isWSL2() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	data, err := os.ReadFile("/proc/version")
	if err != nil {
		return false
	}
	lower := strings.ToLower(string(data))
	return strings.Contains(lower, "microsoft") || strings.Contains(lower, "wsl")
}

// openBrowserSafe opens url in the user's OS browser without shell metacharacter injection,
// enforcing a short 2.5s timeout so a frozen WSL2 Windows interop bridge never hangs the CLI.
func openBrowserSafe(url string) error {
	url = strings.TrimSpace(url)
	if url == "" {
		return fmt.Errorf("empty URL")
	}
	if strings.ContainsAny(url, "\r\n\x00") {
		return fmt.Errorf("invalid URL")
	}
	parsed, pErr := neturl.Parse(url)
	if pErr != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return fmt.Errorf("unsupported browser URL scheme")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()

	switch runtime.GOOS {
	case "darwin":
		cmd := exec.CommandContext(ctx, "open", url)
		return cmd.Run()
	case "windows":
		if rundll, err := exec.LookPath("rundll32.exe"); err == nil {
			if err := exec.CommandContext(ctx, rundll, "url.dll,FileProtocolHandler", url).Run(); err == nil {
				return nil
			}
		}
		if ps, err := exec.LookPath("powershell.exe"); err == nil {
			safeLiteral := "'" + strings.ReplaceAll(url, "'", "''") + "'"
			if err := exec.CommandContext(ctx, ps, "-NoProfile", "-NonInteractive", "-Command", "Start-Process "+safeLiteral).Run(); err == nil {
				return nil
			}
		}
		return fmt.Errorf("Windows browser launch failed (open the URL above manually)")
	case "linux":
		if isWSL2() {
			if wslview, err := exec.LookPath("wslview"); err == nil {
				if err := exec.CommandContext(ctx, wslview, url).Run(); err == nil {
					return nil
				}
			}
			if rundll, err := exec.LookPath("rundll32.exe"); err == nil {
				if err := exec.CommandContext(ctx, rundll, "url.dll,FileProtocolHandler", url).Run(); err == nil {
					return nil
				}
				if ctx.Err() != nil {
					return fmt.Errorf("WSL2 Windows interop timed out (run 'wsl --shutdown' in Windows PowerShell if Windows<->WSL bridge is frozen)")
				}
			}
			if ps, err := exec.LookPath("powershell.exe"); err == nil {
				safeLiteral := "'" + strings.ReplaceAll(url, "'", "''") + "'"
				if err := exec.CommandContext(ctx, ps, "-NoProfile", "-NonInteractive", "-Command", "Start-Process "+safeLiteral).Run(); err == nil {
					return nil
				}
				if ctx.Err() != nil {
					return fmt.Errorf("WSL2 Windows interop timed out (run 'wsl --shutdown' in Windows PowerShell if Windows<->WSL bridge is frozen)")
				}
			}
			return fmt.Errorf("WSL2 browser launch failed (copy the URL above into your Windows browser)")
		}
		if xdg, err := exec.LookPath("xdg-open"); err == nil {
			return exec.CommandContext(ctx, xdg, url).Start()
		}
		return fmt.Errorf("no browser launcher found (install wslview or xdg-open)")
	default:
		return fmt.Errorf("automatic browser launch unsupported on %s", runtime.GOOS)
	}
}
