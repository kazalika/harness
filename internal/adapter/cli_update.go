package adapter

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// DefaultCLIUpdateTimeout bounds any single `<cli> update` subprocess execution.
const DefaultCLIUpdateTimeout = 5 * time.Minute

const (
	maxCLIUpdateLineBytes = 4096
	maxCLIUpdateLines     = 2000
)

var (
	ansiCSIRegex = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	ansiOSCRegex = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	ansiEscRegex = regexp.MustCompile(`\x1b[@-Z\\-_]`)
)

// StripANSI removes common ANSI CSI/OSC escape sequences from CLI output.
func StripANSI(s string) string {
	if !strings.ContainsRune(s, '\x1b') {
		return s
	}
	s = ansiOSCRegex.ReplaceAllString(s, "")
	s = ansiCSIRegex.ReplaceAllString(s, "")
	s = ansiEscRegex.ReplaceAllString(s, "")
	return s
}

// DetectCLIInstallOrigin classifies how a CLI binary was installed based on its
// invoked path and symlink-resolved target path.
func DetectCLIInstallOrigin(backend, binPath, resolvedPath string) (origin CLIInstallOrigin, managedBy, upgradeHint string) {
	bk := strings.ToLower(strings.TrimSpace(backend))
	normBin := normalizeInspectPath(binPath)
	normRes := normalizeInspectPath(resolvedPath)
	combined := normBin + "\n" + normRes

	switch {
	case hasAnyPathToken(combined, "/opt/homebrew/", "/usr/local/cellar/", "/homebrew/", "/linuxbrew/", "/cellar/"):
		return CLIOriginHomebrew, "Homebrew", fmt.Sprintf("brew upgrade %s", bk)

	case hasAnyPathToken(combined, "/node_modules/", "/.npm-global/", "/npm-global/", "/appdata/roaming/npm/", "/.pnpm/", "/pnpm/", "/.yarn/", "/yarn/", "/.volta/", "/.nvm/versions/node/"):
		return CLIOriginNpm, "npm", npmUpgradeHint(bk)

	case hasAnyPathToken(combined, "/microsoft/winget/", "/winget/packages/", "/windowsapps/"):
		return CLIOriginWinget, "winget", fmt.Sprintf("winget upgrade %s", bk)

	case hasAnyPathToken(combined, "/snap/"):
		return CLIOriginUnknown, "snap", fmt.Sprintf("snap refresh %s", bk)

	case hasAnyPathToken(combined, "/nix/store/"):
		return CLIOriginUnknown, "nix", ""

	case isSystemPackageBin(normRes) && !hasAnyPathToken(combined, "/.codex/", "/.local/", "/.agy/", "/.antigravity/"):
		return CLIOriginUnknown, "system", ""

	default:
		return CLIOriginStandalone, "standalone", fmt.Sprintf("%s update", bk)
	}
}

func normalizeInspectPath(p string) string {
	s := strings.ToLower(strings.TrimSpace(p))
	s = strings.ReplaceAll(s, `\`, "/")
	return s
}

func hasAnyPathToken(haystack string, tokens ...string) bool {
	for _, tok := range tokens {
		if strings.Contains(haystack, tok) {
			return true
		}
	}
	return false
}

func isSystemPackageBin(normPath string) bool {
	return strings.HasPrefix(normPath, "/usr/bin/") || strings.HasPrefix(normPath, "/bin/")
}

func npmUpgradeHint(backend string) string {
	switch backend {
	case "codex":
		return "npm i -g @openai/codex"
	default:
		return fmt.Sprintf("npm i -g %s", backend)
	}
}

func inspectCLIBinary(ctx context.Context, backend, binPath string, extraEnv map[string]string) CLIInstallInfo {
	info := CLIInstallInfo{
		Backend: backend,
		Origin:  CLIOriginUnknown,
	}
	if strings.TrimSpace(binPath) == "" {
		info.UpgradeHint = defaultInstallHint(backend)
		return info
	}

	info.Installed = true
	info.BinaryPath = binPath
	if resolved, err := filepath.EvalSymlinks(binPath); err == nil && strings.TrimSpace(resolved) != "" {
		info.ResolvedPath = resolved
	} else {
		info.ResolvedPath = binPath
	}

	info.Origin, info.ManagedBy, info.UpgradeHint = DetectCLIInstallOrigin(backend, info.BinaryPath, info.ResolvedPath)
	info.CanAutoUpdate = info.Origin == CLIOriginStandalone

	verCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	verCmd := exec.CommandContext(verCtx, binPath, "--version")
	configureCommandContextGroup(verCmd)
	if len(extraEnv) > 0 {
		verCmd.Env = mergeEnvMap(os.Environ(), extraEnv)
	}
	if out, err := verCmd.CombinedOutput(); err == nil {
		info.CurrentVersion = firstNonEmptyLine(StripANSI(string(out)))
	}
	return info
}

func defaultInstallHint(backend string) string {
	switch strings.ToLower(strings.TrimSpace(backend)) {
	case "codex":
		return "npm i -g @openai/codex"
	case "agy":
		return "agy update"
	default:
		return ""
	}
}

func firstNonEmptyLine(raw string) string {
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		if t := strings.TrimSpace(line); t != "" {
			return t
		}
	}
	return ""
}

func runCLIUpdateCommand(
	ctx context.Context,
	backend string,
	binPath string,
	extraEnv map[string]string,
	onLine func(line string),
) error {
	if strings.TrimSpace(binPath) == "" {
		return fmt.Errorf("%w: %s binary not found", ErrBackendUnavailable, backend)
	}

	resolved := binPath
	if r, err := filepath.EvalSymlinks(binPath); err == nil && strings.TrimSpace(r) != "" {
		resolved = r
	}
	origin, managedBy, hint := DetectCLIInstallOrigin(backend, binPath, resolved)
	if origin != CLIOriginStandalone {
		return fmt.Errorf("%s is managed by %s (%s); run: %s", backend, managedBy, origin, hint)
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > DefaultCLIUpdateTimeout {
		runCtx, cancel = context.WithTimeout(ctx, DefaultCLIUpdateTimeout)
		defer cancel()
	}

	cmd := exec.CommandContext(runCtx, binPath, "update")
	configureCommandContextGroup(cmd)
	envOverrides := map[string]string{
		"NO_COLOR": "1",
		"TERM":     "dumb",
	}
	for k, v := range extraEnv {
		envOverrides[k] = v
	}
	cmd.Env = mergeEnvMap(os.Environ(), envOverrides)

	pr, pw, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("create update output pipe: %w", err)
	}
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return fmt.Errorf("start %s update: %w", backend, err)
	}
	registerStartedProcess(cmd)
	_ = pw.Close()

	var lastNonEmpty string
	linesSent := 0
	lr := newBoundedLineReader(pr, maxCLIUpdateLineBytes*4)
	for {
		rawLine, oversized, readErr := lr.readLine()
		if !oversized && len(rawLine) > 0 {
			clean := sanitizeCLIUpdateLine(string(rawLine))
			if clean != "" {
				lastNonEmpty = clean
				if onLine != nil && linesSent < maxCLIUpdateLines {
					onLine(clean)
					linesSent++
				}
			}
		} else if oversized && onLine != nil && linesSent < maxCLIUpdateLines {
			onLine("... [длинная строка вывода пропущена] ...")
			linesSent++
		}
		if readErr != nil {
			break
		}
	}
	_ = pr.Close()

	waitErr := cmd.Wait()
	releaseStartedProcess(cmd)
	if waitErr != nil {
		if runCtx.Err() != nil {
			return fmt.Errorf("%s update cancelled or timed out: %w", backend, runCtx.Err())
		}
		if lastNonEmpty != "" {
			return fmt.Errorf("%s update failed: %w (%s)", backend, waitErr, lastNonEmpty)
		}
		return fmt.Errorf("%s update failed: %w", backend, waitErr)
	}
	return nil
}

func sanitizeCLIUpdateLine(raw string) string {
	s := StripANSI(raw)
	s = strings.TrimRight(s, "\r\n")
	// Handle carriage-return progress bars by keeping the final non-empty frame.
	if strings.ContainsRune(s, '\r') {
		parts := strings.Split(s, "\r")
		picked := ""
		for i := len(parts) - 1; i >= 0; i-- {
			if strings.TrimSpace(parts[i]) != "" {
				picked = parts[i]
				break
			}
		}
		s = picked
	}
	s = strings.TrimSpace(s)
	if len(s) > maxCLIUpdateLineBytes {
		s = truncateUTF8Prefix(s, maxCLIUpdateLineBytes)
	}
	return s
}

// --- AgyAdapter CLIUpdater & ModelCacheInvalidator ---

// InspectCLI inspects the installed `agy` binary path, symlink target, version, and install origin.
func (a *AgyAdapter) InspectCLI(ctx context.Context) (CLIInstallInfo, error) {
	binPath, err := a.resolveBinary()
	if err != nil {
		return inspectCLIBinary(ctx, "agy", "", nil), nil
	}
	return inspectCLIBinary(ctx, "agy", binPath, nil), nil
}

// UpdateCLI executes `agy update` in a process group and streams cleaned output lines.
func (a *AgyAdapter) UpdateCLI(ctx context.Context, onLine func(line string)) error {
	binPath, err := a.resolveBinary()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrBackendUnavailable, err)
	}
	if err := runCLIUpdateCommand(ctx, "agy", binPath, nil, onLine); err != nil {
		return err
	}
	a.InvalidateModelCache()
	return nil
}

// InvalidateModelCache satisfies ModelCacheInvalidator (`agy models` is queried live on each call).
func (a *AgyAdapter) InvalidateModelCache() {}

// --- CodexAdapter CLIUpdater & ModelCacheInvalidator ---

// InspectCLI inspects the installed `codex` binary path, symlink target, version, and install origin.
func (c *CodexAdapter) InspectCLI(ctx context.Context) (CLIInstallInfo, error) {
	binPath, err := c.resolveBinary()
	if err != nil {
		return inspectCLIBinary(ctx, "codex", "", nil), nil
	}
	var env map[string]string
	if strings.TrimSpace(c.cfg.RealCodexDir) != "" {
		env = map[string]string{"CODEX_HOME": strings.TrimSpace(c.cfg.RealCodexDir)}
	}
	return inspectCLIBinary(ctx, "codex", binPath, env), nil
}

// UpdateCLI executes `codex update` in a process group, streams cleaned output lines,
// and invalidates the cached Codex model catalog upon completion.
func (c *CodexAdapter) UpdateCLI(ctx context.Context, onLine func(line string)) error {
	binPath, err := c.resolveBinary()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrBackendUnavailable, err)
	}
	var env map[string]string
	if strings.TrimSpace(c.cfg.RealCodexDir) != "" {
		env = map[string]string{"CODEX_HOME": strings.TrimSpace(c.cfg.RealCodexDir)}
	}
	if err := runCLIUpdateCommand(ctx, "codex", binPath, env, onLine); err != nil {
		return err
	}
	c.InvalidateModelCache()
	return nil
}

// InvalidateModelCache drops the in-memory models_cache.json snapshot so the next
// ListModels() call reloads any newly added models from disk immediately.
func (c *CodexAdapter) InvalidateModelCache() {
	c.modelsCacheMu.Lock()
	c.modelsCache = codexModelsCacheEntry{}
	c.modelsCacheMu.Unlock()
}

var (
	_ CLIUpdater            = (*AgyAdapter)(nil)
	_ CLIUpdater            = (*CodexAdapter)(nil)
	_ ModelCacheInvalidator = (*AgyAdapter)(nil)
	_ ModelCacheInvalidator = (*CodexAdapter)(nil)
	_                       = io.EOF
)
