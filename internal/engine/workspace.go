package engine

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

var worktreeSlugRegex = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// EnsureWorkspaceDir returns cleaned cwd if non-empty, or auto-creates
// <scratchRoot>/<YYYY-MM-DD>-<slug> when cwd is empty (§3 ARCHITECTURE.md).
func EnsureWorkspaceDir(cwd, scratchRoot, titleOrGoal string) (string, error) {
	trimmed := strings.TrimSpace(cwd)
	if trimmed != "" {
		if strings.HasPrefix(trimmed, "~") {
			if home, err := os.UserHomeDir(); err == nil {
				if trimmed == "~" {
					trimmed = home
				} else if strings.HasPrefix(trimmed, "~/") {
					trimmed = filepath.Join(home, trimmed[2:])
				}
			}
		}
		abs, err := filepath.Abs(trimmed)
		if err != nil {
			return "", fmt.Errorf("resolve cwd %q: %w", cwd, err)
		}
		if err := os.MkdirAll(abs, 0o755); err != nil {
			return "", fmt.Errorf("ensure cwd %s: %w", abs, err)
		}
		return abs, nil
	}

	if strings.TrimSpace(scratchRoot) == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			scratchRoot = os.TempDir()
		} else {
			scratchRoot = filepath.Join(home, "HarnessWorkspaces")
		}
	}

	datePrefix := time.Now().Format("2006-01-02")
	slug := slugifyLabel(titleOrGoal)
	baseDir := filepath.Join(scratchRoot, fmt.Sprintf("%s-%s", datePrefix, slug))

	if err := os.MkdirAll(scratchRoot, 0o755); err != nil {
		return "", fmt.Errorf("create scratch root: %w", err)
	}
	candidate := baseDir
	for suffix := 2; ; suffix++ {
		if err := os.Mkdir(candidate, 0o755); err == nil {
			return candidate, nil
		} else if !os.IsExist(err) {
			return "", fmt.Errorf("create scratch workspace %s: %w", candidate, err)
		}
		candidate = fmt.Sprintf("%s-%d", baseDir, suffix)
	}
}

func slugifyLabel(s string) string {
	var b strings.Builder
	lastHyphen := false
	count := 0
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastHyphen = false
			count++
		} else if unicode.IsSpace(r) || r == '-' || r == '_' || unicode.IsPunct(r) {
			if !lastHyphen && b.Len() > 0 {
				b.WriteByte('-')
				lastHyphen = true
				count++
			}
		}
		if count >= 32 {
			break
		}
	}
	res := strings.Trim(b.String(), "-")
	if res == "" {
		return "workspace"
	}
	return res
}

func checkGitInstalled(ctx context.Context) bool {
	cCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return exec.CommandContext(cCtx, "git", "--version").Run() == nil
}

// IsGitRepo checks whether dir lies inside a valid Git working tree without touching the repo.
func IsGitRepo(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--is-inside-work-tree")
	out, err := cmd.Output()
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

// GitHeadCommit returns the current HEAD commit SHA of dir (empty string if not a git repo or unborn HEAD).
func GitHeadCommit(dir string) string {
	if strings.TrimSpace(dir) == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// CreateManagedWorktree creates an isolated git worktree outside the user's repo inside
// state/runs/<run_id>/worktrees/<name> so Zero Repo Pollution is preserved (§2.4 ARCHITECTURE.md).
func CreateManagedWorktree(ctx context.Context, repoDir, runDir, runID, name, baseRef string) (string, string, error) {
	name = strings.TrimSpace(name)
	if name == "" || strings.Contains(name, "..") || !worktreeSlugRegex.MatchString(name) {
		return "", "", fmt.Errorf("invalid worktree name %q", name)
	}
	baseRef = strings.TrimSpace(baseRef)
	if strings.HasPrefix(baseRef, "-") {
		return "", "", fmt.Errorf("invalid worktree base_ref %q", baseRef)
	}
	if !IsGitRepo(repoDir) {
		return "", "", fmt.Errorf("workspace %q is not a git repository", repoDir)
	}

	worktreesRoot := filepath.Join(runDir, "worktrees")
	if err := os.MkdirAll(worktreesRoot, 0o755); err != nil {
		return "", "", fmt.Errorf("mkdir worktrees root: %w", err)
	}

	wtPath := filepath.Join(worktreesRoot, name)
	branch := fmt.Sprintf("harness/%s/%s", sanitizeBranchSegment(runID), name)

	// Reuse existing managed worktree if already created for this run/name.
	if info, err := os.Stat(wtPath); err == nil && info.IsDir() && IsGitRepo(wtPath) {
		return wtPath, branch, nil
	}

	args := []string{"-C", repoDir, "worktree", "add", "-B", branch, wtPath}
	if baseRef != "" {
		out, err := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-parse", "--verify", "--end-of-options", baseRef+"^{commit}").Output()
		if err != nil {
			return "", "", fmt.Errorf("resolve worktree base_ref %q: %w", baseRef, err)
		}
		args = append(args, strings.TrimSpace(string(out)))
	}

	cmd := exec.CommandContext(ctx, "git", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", "", fmt.Errorf("git worktree add failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return wtPath, branch, nil
}

func sanitizeBranchSegment(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

// caffeinateManager keeps `/usr/bin/caffeinate -i -w <daemon_pid>` running on macOS
// whenever at least one Team Run is active (§6.3 ARCHITECTURE.md).
type caffeinateManager struct {
	mu         sync.Mutex
	activeRuns int
	cmd        *exec.Cmd
	goos       string
	binaryPath string
}

func newCaffeinateManager() *caffeinateManager {
	return &caffeinateManager{
		goos:       runtime.GOOS,
		binaryPath: "/usr/bin/caffeinate",
	}
}

func (c *caffeinateManager) acquire() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.activeRuns++
	if c.activeRuns > 1 || c.goos != "darwin" || c.cmd != nil {
		return
	}
	if _, err := os.Stat(c.binaryPath); err != nil {
		return
	}
	cmd := exec.Command(c.binaryPath, "-i", "-w", strconv.Itoa(os.Getpid()))
	if err := cmd.Start(); err == nil {
		c.cmd = cmd
		go func(proc *exec.Cmd) {
			_ = proc.Wait()
		}(cmd)
	}
}

func (c *caffeinateManager) release() {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.activeRuns > 0 {
		c.activeRuns--
	}
	if c.activeRuns == 0 && c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
		c.cmd = nil
	}
}

func (c *caffeinateManager) closeAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.activeRuns = 0
	if c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
		c.cmd = nil
	}
}
