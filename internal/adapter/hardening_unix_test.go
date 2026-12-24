//go:build !windows

package adapter

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCodexQueryQuotaProcessGroupCleanup(t *testing.T) {
	tmpDir := t.TempDir()
	pidFile := filepath.Join(tmpDir, "grandchild.pid")
	fakeCodex := filepath.Join(tmpDir, "fake-codex-quota.sh")

	// Spawns a long-lived grandchild (`sleep 30`), records its PID, answers initialize + rateLimits, then waits.
	script := fmt.Sprintf(`#!/bin/sh
sleep 30 >/dev/null 2>&1 &
echo $! > %q
while IFS= read -r line; do
  case "$line" in
    *'"id":1'*)
      echo '{"jsonrpc":"2.0","id":1,"result":{"serverInfo":{"name":"fake"}}}'
      ;;
    *'"id":2'*)
      echo '{"jsonrpc":"2.0","id":2,"result":{"rateLimits":{"limitId":"codex","planType":"pro","primary":{"usedPercent":10,"windowDurationMins":10080},"secondary":{"usedPercent":5,"windowDurationMins":300}}}}'
      ;;
  esac
done
`, pidFile)
	if err := os.WriteFile(fakeCodex, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	fakeHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(fakeHome, "auth.json"), []byte(`{"token":"dummy"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	ad := NewCodexAdapter(CodexConfig{
		BinaryPath:   fakeCodex,
		RealCodexDir: fakeHome,
	})
	snap, err := ad.QueryQuota(context.Background())
	if err != nil {
		t.Fatalf("QueryQuota failed: %v", err)
	}
	if snap == nil || len(snap.Groups) == 0 {
		t.Fatalf("expected quota groups, got %+v", snap)
	}

	rawPID, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read grandchild pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid grandchild pid %q: %v", string(rawPID), err)
	}

	// Wait briefly for OS to reap the SIGKILLed grandchild.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil {
			return // grandchild is gone!
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("grandchild pid %d survived CodexAdapter.QueryQuota teardown (process group leak)", pid)
}
