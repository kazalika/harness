package main

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"harness/internal/server"
)

func TestHotExec(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("in-place unix.Exec hot restart test is POSIX-only")
	}
	home := t.TempDir()
	bin := filepath.Join(home, "harness")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatal(string(out), err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, bin, "--home", home, "up", "--port", "0", "--open=false")
	child.Stderr = os.Stderr
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); child.Wait() }()
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(home, "state", name))
		return strings.TrimSpace(string(b))
	}
	var c *daemonClient
	for c == nil {
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
		time.Sleep(30 * time.Millisecond)
		port, _ := strconv.Atoi(read("daemon.port"))
		if port == 7470 {
			t.Fatal("unexpected port")
		}
		c, _ = probeRunningDaemon(ctx, port, read("auth.token"))
	}
	const status = "/api/system/status?brief=1"
	var a, b server.UpgradeStatus
	if _, err := c.doJSON(ctx, "GET", status, nil, &a); err != nil {
		t.Fatal(err)
	}
	// Hold a request mid-body past the graceful HTTP shutdown deadline.
	addr := strings.TrimPrefix(c.baseURL, "http://")
	slow, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Close()
	slow.SetDeadline(time.Now().Add(12 * time.Second))
	fmt.Fprintf(slow, "POST /api/system/profile-set HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: 32\r\nExpect: 100-continue\r\n\r\n", addr, c.authToken)
	if line, err := bufio.NewReader(slow).ReadString('\n'); err != nil || !strings.Contains(line, "100 Continue") {
		t.Fatal(line, err)
	}
	if out, err := exec.CommandContext(ctx, bin, "--home", home, "upgrade", "--from-disk").CombinedOutput(); err != nil || !strings.Contains(string(out), a.Build) {
		t.Fatal(string(out), err)
	}
	for ctx.Err() == nil {
		time.Sleep(60 * time.Millisecond)
		if _, err := c.doJSON(ctx, "GET", status, nil, &b); err == nil && a.Boot != b.Boot && a.Build == b.Build && b.Version == harnessVersion {
			return
		}
	}
	t.Fatal(a, b)
}
