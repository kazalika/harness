package upgrade

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func buildFakeReleaseBinary(t *testing.T, versionLine string) []byte {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	out := filepath.Join(dir, "fake-harness")
	if runtime.GOOS == "windows" {
		out += ".exe"
	}
	code := fmt.Sprintf("package main\nimport \"fmt\"\nfunc main() { fmt.Println(%q) }\n", versionLine)
	if err := os.WriteFile(src, []byte(code), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "build", "-o", out, src)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOWORK=off")
	if raw, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake release binary: %v\n%s", err, string(raw))
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestStage(t *testing.T) {
	ctx := context.Background()
	target := filepath.Join(t.TempDir(), "harness")
	if runtime.GOOS == "windows" {
		target += ".exe"
	}
	if err := os.WriteFile(target, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	name := releaseAssetName(runtime.GOOS, runtime.GOARCH)
	payload := buildFakeReleaseBinary(t, "harness v1.2.3")
	sum := fmt.Sprintf("%x  %s\n", sha256.Sum256(payload), name)
	for _, manifest := range []string{"bad", sum + sum, fmt.Sprintf("%064d  %s\n", 0, name), sum} {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch filepath.Base(r.URL.Path) {
			case "latest":
				fmt.Fprint(w, `{"tag_name":"v1.2.3"}`)
			case "SHA256SUMS":
				fmt.Fprint(w, manifest)
			case name:
				_, _ = w.Write(payload)
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()
		if rel, err := CheckLatestRelease(ctx, ts.URL, "", "1.1.9"); err != nil || !rel.Available {
			t.Fatal(rel, err)
		}
		err := DownloadAndStageRelease(ctx, Options{target, ts.URL, "v1.2.3"})
		got, _ := os.ReadFile(target)
		if manifest == sum {
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatal(err)
			}
		} else if err == nil || string(got) != "old" {
			t.Fatal("changed target on invalid checksum")
		}
	}
	if err := DownloadAndStageRelease(ctx, Options{target, "http://example.invalid", "latest"}); err == nil || err.Error() != "HTTPS required" {
		t.Fatal(err)
	}
}

func TestReleaseAssetName(t *testing.T) {
	cases := []struct {
		goos, goarch, want string
	}{
		{"linux", "amd64", "harness-linux-amd64"},
		{"darwin", "arm64", "harness-darwin-arm64"},
		{"windows", "amd64", "harness-windows-amd64.exe"},
		{"windows", "arm64", "harness-windows-arm64.exe"},
	}
	for _, tc := range cases {
		if got := releaseAssetName(tc.goos, tc.goarch); got != tc.want {
			t.Errorf("releaseAssetName(%q, %q) = %q, want %q", tc.goos, tc.goarch, got, tc.want)
		}
	}
}
