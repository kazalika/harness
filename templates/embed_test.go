package templates

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harness/internal/config"
)

func TestBootstrapHomeAndPermissions(t *testing.T) {
	home := t.TempDir()

	rep, err := BootstrapHome(home, false)
	if err != nil {
		t.Fatalf("BootstrapHome(false) failed: %v", err)
	}
	if len(rep.Created) == 0 {
		t.Fatalf("expected files to be created, got 0")
	}
	if len(rep.Skipped) != 0 || len(rep.Updated) != 0 {
		t.Fatalf("unexpected skipped/updated on clean dir: %+v", rep)
	}

	// Verify dotfile mapping
	for _, mustExist := range []string{
		".gitattributes",
		".gitignore",
		"harness.yaml",
		"local.env.example",
		"personas/curator.md",
		"personas/system-architect.md",
		"skills/harness-meta/SKILL.md",
		"skills/run-benchmarks/scripts/compare_runs.py",
		"teams/feature-delivery.yaml",
	} {
		p := filepath.Join(home, filepath.FromSlash(mustExist))
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected %s to exist: %v", mustExist, err)
		}
	}

	// Verify 0755 on skills/*/scripts/* and 0644 on regular files
	scriptInfo, err := os.Stat(filepath.Join(home, "skills", "run-benchmarks", "scripts", "compare_runs.py"))
	if err != nil {
		t.Fatalf("stat script: %v", err)
	}
	if got := scriptInfo.Mode().Perm(); got != 0o755 {
		t.Fatalf("expected 0755 on skill script, got %04o", got)
	}

	yamlInfo, err := os.Stat(filepath.Join(home, "harness.yaml"))
	if err != nil {
		t.Fatalf("stat harness.yaml: %v", err)
	}
	if got := yamlInfo.Mode().Perm(); got != 0o644 {
		t.Fatalf("expected 0644 on harness.yaml, got %04o", got)
	}

	// Validate bootstrapped workspace passes full config validation
	ws, err := config.Load(home)
	if err != nil {
		t.Fatalf("config.Load failed: %v", err)
	}
	if err := ws.ValidateAll(); err != nil {
		t.Fatalf("ValidateAll failed on bootstrapped templates: %v", err)
	}

	// Modify harness.yaml and delete one persona; verify force=false preserves edits and restores missing file
	harnessPath := filepath.Join(home, "harness.yaml")
	origHarness, err := os.ReadFile(harnessPath)
	if err != nil {
		t.Fatalf("read harness.yaml: %v", err)
	}
	customMarker := "# user custom marker\n"
	if err := os.WriteFile(harnessPath, append([]byte(customMarker), origHarness...), 0o644); err != nil {
		t.Fatalf("write custom harness.yaml: %v", err)
	}
	deletedPersona := filepath.Join(home, "personas", "perf-coder.md")
	if err := os.Remove(deletedPersona); err != nil {
		t.Fatalf("remove persona: %v", err)
	}

	rep2, err := BootstrapHome(home, false)
	if err != nil {
		t.Fatalf("second BootstrapHome(false) failed: %v", err)
	}
	if len(rep2.Created) != 1 || rep2.Created[0] != "personas/perf-coder.md" {
		t.Fatalf("expected only personas/perf-coder.md created, got %+v", rep2.Created)
	}
	afterNoForce, err := os.ReadFile(harnessPath)
	if err != nil {
		t.Fatalf("read harness.yaml: %v", err)
	}
	if !strings.HasPrefix(string(afterNoForce), customMarker) {
		t.Fatalf("BootstrapHome(false) overwrote user edits in harness.yaml!")
	}

	// Now force=true should overwrite and report Updated
	rep3, err := BootstrapHome(home, true)
	if err != nil {
		t.Fatalf("BootstrapHome(true) failed: %v", err)
	}
	if len(rep3.Updated) == 0 {
		t.Fatalf("expected Updated files with force=true")
	}
	afterForce, err := os.ReadFile(harnessPath)
	if err != nil {
		t.Fatalf("read harness.yaml: %v", err)
	}
	if strings.HasPrefix(string(afterForce), customMarker) {
		t.Fatalf("BootstrapHome(true) did not overwrite harness.yaml")
	}
}
