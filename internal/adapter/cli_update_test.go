package adapter

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestDetectCLIInstallOrigin(t *testing.T) {
	cases := []struct {
		name       string
		backend    string
		binPath    string
		resolved   string
		wantOrigin CLIInstallOrigin
		wantHint   string
	}{
		{
			name:       "homebrew apple silicon symlink",
			backend:    "codex",
			binPath:    "/opt/homebrew/bin/codex",
			resolved:   "/opt/homebrew/Cellar/codex/0.179.0/bin/codex",
			wantOrigin: CLIOriginHomebrew,
			wantHint:   "brew upgrade codex",
		},
		{
			name:       "linuxbrew",
			backend:    "agy",
			binPath:    "/opt/linuxbrew/bin/agy",
			resolved:   "/opt/linuxbrew/Cellar/agy/1.6.4/bin/agy",
			wantOrigin: CLIOriginHomebrew,
			wantHint:   "brew upgrade agy",
		},
		{
			name:       "npm global codex",
			backend:    "codex",
			binPath:    "/usr/local/bin/codex",
			resolved:   "/usr/local/lib/node_modules/@openai/codex/bin/codex",
			wantOrigin: CLIOriginNpm,
			wantHint:   "npm i -g @openai/codex",
		},
		{
			name:       "windows npm appdata",
			backend:    "codex",
			binPath:    `C:\AppData\Roaming\npm\codex.cmd`,
			resolved:   `C:\AppData\Roaming\npm\codex.cmd`,
			wantOrigin: CLIOriginNpm,
			wantHint:   "npm i -g @openai/codex",
		},
		{
			name:       "windows winget",
			backend:    "codex",
			binPath:    `C:\AppData\Local\Microsoft\WinGet\Packages\OpenAI.Codex\codex.exe`,
			resolved:   `C:\AppData\Local\Microsoft\WinGet\Packages\OpenAI.Codex\codex.exe`,
			wantOrigin: CLIOriginWinget,
			wantHint:   "winget upgrade codex",
		},
		{
			name:       "standalone codex symlink",
			backend:    "codex",
			binPath:    "/srv/u/.local/bin/codex",
			resolved:   "/srv/u/.codex/packages/standalone/current/bin/codex",
			wantOrigin: CLIOriginStandalone,
			wantHint:   "codex update",
		},
		{
			name:       "standalone agy local bin",
			backend:    "agy",
			binPath:    "/srv/u/.local/bin/agy",
			resolved:   "/srv/u/.local/bin/agy",
			wantOrigin: CLIOriginStandalone,
			wantHint:   "agy update",
		},
		{
			name:       "snap package",
			backend:    "codex",
			binPath:    "/snap/bin/codex",
			resolved:   "/snap/codex/42/bin/codex",
			wantOrigin: CLIOriginUnknown,
			wantHint:   "snap refresh codex",
		},
		{
			name:       "system usr bin",
			backend:    "agy",
			binPath:    "/usr/bin/agy",
			resolved:   "/usr/bin/agy",
			wantOrigin: CLIOriginUnknown,
			wantHint:   "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origin, _, hint := DetectCLIInstallOrigin(tc.backend, tc.binPath, tc.resolved)
			if origin != tc.wantOrigin {
				t.Fatalf("origin = %q, want %q", origin, tc.wantOrigin)
			}
			if hint != tc.wantHint {
				t.Fatalf("hint = %q, want %q", hint, tc.wantHint)
			}
		})
	}
}

func TestStripANSIAndSanitizeUpdateLine(t *testing.T) {
	raw := "\x1b[32mDownloading\x1b[0m 10%\r\x1b[32mDownloading\x1b[0m 100%\r\n"
	got := sanitizeCLIUpdateLine(raw)
	if got != "Downloading 100%" {
		t.Fatalf("sanitizeCLIUpdateLine = %q, want %q", got, "Downloading 100%")
	}
	osc := "\x1b]8;;https://example.invalid\x07Release notes\x1b]8;;\x07"
	if s := StripANSI(osc); s != "Release notes" {
		t.Fatalf("StripANSI OSC = %q, want %q", s, "Release notes")
	}
}

func TestInspectCLIMissingBinary(t *testing.T) {
	agy := NewAgyAdapter(AgyConfig{BinaryPath: filepath.Join(t.TempDir(), "missing-agy")})
	info, err := agy.InspectCLI(context.Background())
	if err != nil {
		t.Fatalf("InspectCLI unexpected error: %v", err)
	}
	if info.Installed || info.CanAutoUpdate || info.Origin != CLIOriginUnknown {
		t.Fatalf("unexpected missing binary info: %+v", info)
	}
}

func TestAgyAndCodexInspectUpdateAndCacheInvalidation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fake CLI helper test")
	}
	tmp := t.TempDir()

	// 1. Fake standalone agy CLI that upgrades version and adds a new model on `update`.
	agyVerFile := filepath.Join(tmp, "agy.ver")
	if err := os.WriteFile(agyVerFile, []byte("agy 1.0.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	agyBin := filepath.Join(tmp, "agy")
	agyScript := `#!/bin/sh
case "$1" in
  --version)
    cat "` + agyVerFile + `"
    ;;
  update)
    printf "\033[36mChecking release...\033[0m\n"
    printf "Downloading 50%%\rDownloading 100%%\n" >&2
    printf "agy 1.1.0\n" > "` + agyVerFile + `"
    printf "Updated to agy 1.1.0\n"
    ;;
  models)
    ver=$(cat "` + agyVerFile + `")
    if [ "$ver" = "agy 1.1.0" ]; then
      printf "gemini-new-model\tGemini New Model\n"
    else
      printf "gemini-old-model\tGemini Old Model\n"
    fi
    ;;
esac
`
	if err := os.WriteFile(agyBin, []byte(agyScript), 0o755); err != nil {
		t.Fatal(err)
	}

	agy := NewAgyAdapter(AgyConfig{BinaryPath: agyBin})
	info1, err := agy.InspectCLI(context.Background())
	if err != nil {
		t.Fatalf("agy InspectCLI: %v", err)
	}
	if !info1.Installed || !info1.CanAutoUpdate || info1.Origin != CLIOriginStandalone || info1.CurrentVersion != "agy 1.0.0" {
		t.Fatalf("unexpected initial agy info: %+v", info1)
	}

	var agyLines []string
	if err := agy.UpdateCLI(context.Background(), func(line string) {
		agyLines = append(agyLines, line)
	}); err != nil {
		t.Fatalf("agy UpdateCLI: %v", err)
	}
	if len(agyLines) != 3 || agyLines[0] != "Checking release..." || agyLines[1] != "Downloading 100%" || agyLines[2] != "Updated to agy 1.1.0" {
		t.Fatalf("unexpected streamed lines: %#v", agyLines)
	}
	info2, _ := agy.InspectCLI(context.Background())
	if info2.CurrentVersion != "agy 1.1.0" {
		t.Fatalf("expected updated version agy 1.1.0, got %q", info2.CurrentVersion)
	}
	models, _ := agy.ListModels(context.Background())
	if len(models) != 1 || models[0].ID != "gemini-new-model" {
		t.Fatalf("expected refreshed agy models, got %+v", models)
	}

	// 2. Fake standalone codex CLI that updates models_cache.json with identical size/mtime risk -> InvalidateModelCache clears cache.
	codexHome := filepath.Join(tmp, "codex-home")
	if err := os.MkdirAll(codexHome, 0o755); err != nil {
		t.Fatal(err)
	}
	cacheFile := filepath.Join(codexHome, "models_cache.json")
	if err := os.WriteFile(cacheFile, []byte(`{"models":[{"slug":"gpt-old","display_name":"GPT Old","visibility":"list","priority":1}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	codexBin := filepath.Join(tmp, "codex")
	codexScript := `#!/bin/sh
case "$1" in
  --version)
    echo "codex-cli 0.179.0"
    ;;
  update)
    echo "Updating codex standalone..."
    printf '{"models":[{"slug":"gpt-new","display_name":"GPT New","visibility":"list","priority":1}]}' > "$CODEX_HOME/models_cache.json"
    echo "Done"
    ;;
esac
`
	if err := os.WriteFile(codexBin, []byte(codexScript), 0o755); err != nil {
		t.Fatal(err)
	}
	codex := NewCodexAdapter(CodexConfig{BinaryPath: codexBin, RealCodexDir: codexHome})
	mBefore, _ := codex.ListModels(context.Background())
	if len(mBefore) != 1 || mBefore[0].ID != "gpt-old" {
		t.Fatalf("unexpected codex models before update: %+v", mBefore)
	}
	if err := codex.UpdateCLI(context.Background(), nil); err != nil {
		t.Fatalf("codex UpdateCLI: %v", err)
	}
	mAfter, _ := codex.ListModels(context.Background())
	if len(mAfter) != 1 || mAfter[0].ID != "gpt-new" {
		t.Fatalf("expected codex model cache invalidated after update, got %+v", mAfter)
	}

	// 3. Package-managed (npm) symlink must be refused by UpdateCLI.
	npmTargetDir := filepath.Join(tmp, "node_modules", "@openai", "codex", "bin")
	if err := os.MkdirAll(npmTargetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	npmReal := filepath.Join(npmTargetDir, "codex")
	if err := os.WriteFile(npmReal, []byte("#!/bin/sh\necho codex 0.179.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	npmLink := filepath.Join(tmp, "codex-npm")
	if err := os.Symlink(npmReal, npmLink); err != nil {
		t.Fatal(err)
	}
	codexNpm := NewCodexAdapter(CodexConfig{BinaryPath: npmLink})
	npmInfo, _ := codexNpm.InspectCLI(context.Background())
	if npmInfo.Origin != CLIOriginNpm || npmInfo.CanAutoUpdate || npmInfo.UpgradeHint != "npm i -g @openai/codex" {
		t.Fatalf("unexpected npm InspectCLI: %+v", npmInfo)
	}
	if err := codexNpm.UpdateCLI(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "npm i -g @openai/codex") {
		t.Fatalf("expected UpdateCLI to reject npm install, got %v", err)
	}

	// 4. Timeout kills process group promptly.
	slowBin := filepath.Join(tmp, "slow-agy")
	if err := os.WriteFile(slowBin, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	slowAd := NewAgyAdapter(AgyConfig{BinaryPath: slowBin})
	tCtx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = slowAd.UpdateCLI(tCtx, nil)
	if err == nil {
		t.Fatal("expected timeout error from slow update")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("slow update did not abort promptly on ctx timeout: %v", elapsed)
	}
}
