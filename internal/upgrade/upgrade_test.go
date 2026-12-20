package upgrade

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestStage(t *testing.T) {
	ctx := context.Background()
	target := filepath.Join(t.TempDir(), "harness")
	if err := os.WriteFile(target, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	name := "harness-" + runtime.GOOS + "-" + runtime.GOARCH
	script := "#!/bin/sh\necho harness v1.2.3\n"
	sum := fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(script)), name)
	for _, manifest := range []string{"bad", sum + sum, fmt.Sprintf("%064d  %s\n", 0, name), sum} {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch filepath.Base(r.URL.Path) {
			case "latest":
				fmt.Fprint(w, `{"tag_name":"v1.2.3"}`)
			case "SHA256SUMS":
				fmt.Fprint(w, manifest)
			case name:
				fmt.Fprint(w, script)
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
			if err != nil || string(got) != script {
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
