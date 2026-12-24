package adapter

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

var (
	portableHelperMu    sync.Mutex
	portableHelperCache = make(map[string][]byte)
)

// buildPortableTestHelper compiles (once per envKey+testFunc) and writes a small
// native trampoline executable that invokes the current Go test binary with
// envKey=1 and -test.run=^<testFunc>$ -- <args...>. Works identically on Linux,
// macOS, and Windows without requiring /bin/sh or cmd.exe.
func buildPortableTestHelper(t *testing.T, name, envKey, testFunc string) string {
	t.Helper()
	testExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cacheKey := testExe + "\x00" + envKey + "\x00" + testFunc

	portableHelperMu.Lock()
	binBytes, ok := portableHelperCache[cacheKey]
	portableHelperMu.Unlock()

	if !ok {
		buildDir := t.TempDir()
		srcPath := filepath.Join(buildDir, "main.go")
		outPath := filepath.Join(buildDir, "helper")
		if runtime.GOOS == "windows" {
			outPath += ".exe"
		}
		src := fmt.Sprintf(`package main

import (
	"errors"
	"os"
	"os/exec"
)

func main() {
	args := append([]string{"-test.run=^" + %q + "$", "--"}, os.Args[1:]...)
	cmd := exec.Command(%q, args...)
	cmd.Env = append(os.Environ(), %q+"=1")
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			os.Exit(ee.ExitCode())
		}
		os.Exit(1)
	}
}
`, testFunc, testExe, envKey)
		if err := os.WriteFile(srcPath, []byte(src), 0o600); err != nil {
			t.Fatalf("write helper source: %v", err)
		}
		cmd := exec.Command("go", "build", "-o", outPath, srcPath)
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOWORK=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("compile portable test helper %s: %v\n%s", name, err, string(out))
		}
		data, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatalf("read compiled helper: %v", err)
		}
		portableHelperMu.Lock()
		portableHelperCache[cacheKey] = data
		portableHelperMu.Unlock()
		binBytes = data
	}

	return writePortableHelperBytes(t, t.TempDir(), name, binBytes)
}

func writePortableHelperBytes(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	fileName := name
	if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(fileName), ".exe") {
		fileName += ".exe"
	}
	dst := filepath.Join(dir, fileName)
	if err := os.WriteFile(dst, data, 0o755); err != nil {
		t.Fatalf("write helper binary %s: %v", dst, err)
	}
	return dst
}

func extractHelperArgs() []string {
	for i, a := range os.Args {
		if a == "--" {
			return os.Args[i+1:]
		}
	}
	return nil
}
