package pack

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"harness/templates"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func starter(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	_, err := templates.BootstrapHome(home, false)
	check(t, err)
	return home
}
func put(t *testing.T, p, s string) {
	t.Helper()
	check(t, os.MkdirAll(filepath.Dir(p), 0755))
	check(t, os.WriteFile(p, []byte(s), 0600))
}
func content(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	check(t, err)
	return string(b)
}
func TestRoundTrip(t *testing.T) {
	source, dest := starter(t), starter(t)
	const notes = "version: 1\nmodels: [{backend: agy, model_id: test, role_tags: [ui]}]\n"
	put(t, filepath.Join(source, "model_notes.yaml"), notes)
	const script = "skills/harness-meta/scripts/run"
	put(t, filepath.Join(source, script), "if not auth_token:\n    proc.terminate()\n")
	for _, name := range []string{"state/key", "local.env", "local.yaml", "skills/harness-meta/.git/config", "skills/harness-meta/.env.test", "skills/harness-meta/key.token"} {
		put(t, filepath.Join(source, name), "# private")
		put(t, filepath.Join(dest, name), "# preserved")
	}
	file := filepath.Join(t.TempDir(), Archive)
	check(t, Export(source, file))
	before := content(t, file)
	check(t, Export(source, file))
	if before != content(t, file) {
		t.Fatal("non-deterministic export")
	}
	cfg := filepath.Join(dest, "harness.yaml")
	put(t, cfg, "# keep\n"+content(t, cfg))
	check(t, Import(dest, file, "", false))
	notesPath := filepath.Join(dest, "model_notes.yaml")
	if content(t, notesPath) != notes {
		t.Fatal("missing model notes")
	}
	const localNotes = "version: 1\nmodels: [{backend: codex, model_id: local}]\n"
	put(t, notesPath, localNotes)
	check(t, Import(dest, file, "", false))
	if content(t, notesPath) != localNotes {
		t.Fatal("local model notes overwritten without force")
	}
	if !strings.HasPrefix(content(t, cfg), "# keep") {
		t.Fatal("config overwritten")
	}
	if runtime.GOOS != "windows" {
		for name, perm := range map[string]os.FileMode{script: 0755, "personas/coder.md": 0644} {
			info, err := os.Stat(filepath.Join(dest, name))
			check(t, err)
			if info.Mode().Perm() != perm {
				t.Fatal(info.Mode())
			}
		}
	}
	check(t, Import(dest, file, fmt.Sprintf("%x", sha256.Sum256([]byte(before))), true))
	if content(t, notesPath) != notes {
		t.Fatal("model notes not replaced with force")
	}
	if content(t, cfg) != content(t, filepath.Join(source, "harness.yaml")) {
		t.Fatal("force ignored")
	}
	if content(t, filepath.Join(dest, "local.env")) != "# preserved" {
		t.Fatal("local file changed")
	}
	put(t, file, "bad")
	for _, hash := range []string{"", strings.Repeat("0", 64)} {
		if err := Import(dest, file, hash, false); err == nil || !strings.Contains(err.Error(), "SHA-256") {
			t.Fatalf("checksum must fail first: %v", err)
		}
	}
}

func archive(t *testing.T, name string, kind byte) string {
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	w := tar.NewWriter(gz)
	for _, n := range []string{"skills/harness-meta/scripts/first", name} {
		h := &tar.Header{Name: n, Typeflag: tar.TypeReg, Size: 1}
		if n == name && kind != tar.TypeReg {
			h.Typeflag = kind
			h.Linkname = "../../local.env"
			h.Size = 0
		}
		check(t, w.WriteHeader(h))
		if h.Size > 0 {
			_, err := w.Write([]byte("["))
			check(t, err)
		}
	}
	check(t, w.Close())
	check(t, gz.Close())
	f := filepath.Join(t.TempDir(), Archive)
	put(t, f, b.String())
	return f
}
func TestUnsafeOrInvalidPack(t *testing.T) {
	home := starter(t)
	for _, name := range []string{"../outside", "/tmp/file", "skills/../../local.env", "skills/../local.yaml", "skills/x/.env.dev", "skills/x/a.token", "skills/x/.git/config", "local.yaml", "state/file", "teams/broken.yaml", "harness.yaml", "skills/harness-meta/scripts/first"} {
		if err := Import(home, archive(t, name, tar.TypeReg), "", true); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
	for _, kind := range []byte{tar.TypeLink, tar.TypeSymlink, tar.TypeFifo} {
		if err := Import(home, archive(t, "skills/x/link", kind), "", true); err == nil {
			t.Fatalf("accepted %c", kind)
		}
	}
	if _, err := os.Stat(filepath.Join(home, "skills/harness-meta/scripts/first")); !os.IsNotExist(err) {
		t.Fatal("partial import")
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(home, "skills/link")); err == nil {
		if err := Import(home, archive(t, "skills/link/file", tar.TypeReg), "", true); err == nil {
			t.Fatal("accepted destination symlink")
		}
		if err := Export(home, filepath.Join(t.TempDir(), Archive)); err == nil {
			t.Fatal("export followed symlink")
		}
	} else if runtime.GOOS != "windows" {
		t.Fatal(err)
	}
}

func TestRejectSecrets(t *testing.T) {
	home := starter(t)
	for _, s := range []string{"/home/" + "someone/key", "/Users/" + "example/data", "password=" + strings.Repeat("a", 16), "ghp_" + strings.Repeat("x", 25), "-----BEGIN " + "PRIVATE KEY-----"} {
		put(t, filepath.Join(home, "skills/harness-meta/ref"), s)
		if err := Export(home, filepath.Join(t.TempDir(), Archive)); err == nil {
			t.Fatal("sensitive export allowed")
		}
	}
}

func buildFakeGHBinary(t *testing.T, binDir string) {
	t.Helper()
	srcDir := t.TempDir()
	srcPath := filepath.Join(srcDir, "main.go")
	outPath := filepath.Join(binDir, "gh")
	if runtime.GOOS == "windows" {
		outPath += ".exe"
	}
	const code = `package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

func main() {
	args := os.Args[1:]
	if logPath := os.Getenv("LOG"); logPath != "" {
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err == nil {
			_, _ = fmt.Fprintln(f, strings.Join(args, " "))
			_ = f.Close()
		}
	}
	if len(args) < 2 {
		os.Exit(1)
	}
	switch args[0] + " " + args[1] {
	case "repo view":
		fmt.Println(os.Getenv("INFO"))
	case "release view":
		if os.Getenv("EXISTS") != "yes" {
			os.Exit(1)
		}
	case "release download":
		dir := ""
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "--dir" {
				dir = args[i+1]
				break
			}
		}
		if dir == "" {
			os.Exit(1)
		}
		src := os.Getenv("SOURCE")
		if err := copyFile(filepath.Join(src, "harness-pack.tar.gz"), filepath.Join(dir, "harness-pack.tar.gz")); err != nil {
			os.Exit(1)
		}
		if os.Getenv("SUM") == "yes" {
			if err := copyFile(filepath.Join(src, "SHA256SUMS"), filepath.Join(dir, "SHA256SUMS")); err != nil {
				os.Exit(1)
			}
		}
	case "release create", "release edit", "release upload":
	default:
		os.Exit(1)
	}
}
`
	if err := os.WriteFile(srcPath, []byte(code), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "build", "-o", outPath, srcPath)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake gh: %v\n%s", err, string(out))
	}
}

func TestGitHub(t *testing.T) {
	home, bin := starter(t), t.TempDir()
	buildFakeGHBinary(t, bin)
	log := filepath.Join(bin, "log")
	t.Setenv("PATH", bin)
	t.Setenv("LOG", log)
	t.Setenv("EXISTS", "no")
	ctx := context.Background()
	push := func(public bool) error { return Push(ctx, home, "owner/repo", "v0.1.0", "title", "notes", public) }
	for _, info := range []string{"{}", "bad", `{"isPrivate":false}`} {
		t.Setenv("INFO", info)
		if push(false) == nil {
			t.Fatal("unverified push")
		}
	}
	if strings.Contains(content(t, log), "release") {
		t.Fatal("release attempted before privacy check")
	}
	check(t, push(true))
	t.Setenv("INFO", `{"isPrivate":true}`)
	t.Setenv("EXISTS", "yes")
	check(t, push(false))
	for _, op := range []string{"release create", "release upload", "release edit"} {
		if !strings.Contains(content(t, log), op) {
			t.Fatal(op)
		}
	}
	check(t, Export(home, filepath.Join(bin, Archive)))
	t.Setenv("SOURCE", bin)
	t.Setenv("SUM", "no")
	if Pull(ctx, home, "owner/repo", "latest", false) == nil {
		t.Fatal("missing SHA256SUMS accepted")
	}
	t.Setenv("SUM", "yes")
	check(t, Pull(ctx, home, "owner/repo", "v0.1.0", true))
	put(t, filepath.Join(bin, Archive), "bad")
	if Pull(ctx, home, "owner/repo", "latest", false) == nil {
		t.Fatal("corrupted download accepted")
	}
}

func TestSymlinkRootsAndCRLF(t *testing.T) {
	// Always verify CRLF SHA256SUMS handling and invalid output paths (portable across OSes).
	t.Run("CRLFManifestAndInvalidOutputs", func(t *testing.T) {
		srcHome := starter(t)
		dstHome := starter(t)
		outDir := t.TempDir()
		file := filepath.Join(outDir, Archive)
		check(t, Export(srcHome, file))
		manifest := filepath.Join(outDir, sums)
		put(t, manifest, strings.ReplaceAll(content(t, manifest), "\n", "\r\n"))
		check(t, Import(dstHome, file, "", false))
		if content(t, filepath.Join(dstHome, "harness.yaml")) != content(t, filepath.Join(srcHome, "harness.yaml")) {
			t.Fatal("missing imported config")
		}
		check(t, Export(dstHome, filepath.Join(outDir, "new", "nested", Archive)))
		for _, invalid := range []string{"", ".", "..", "/", outDir + "/missing/"} {
			if err := Export(srcHome, invalid); err == nil {
				t.Errorf("accepted output %q", invalid)
			}
		}
	})

	dir := t.TempDir()
	source := filepath.Join(dir, "source")
	dest := filepath.Join(dir, "dest")
	out := filepath.Join(dir, "tmp")
	if err := os.Symlink(starter(t), source); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlinks unavailable on Windows without elevation: %v", err)
		}
		t.Fatal(err)
	}
	realDest := t.TempDir()
	check(t, os.Symlink(realDest, dest))
	check(t, os.Symlink(t.TempDir(), out))
	file := filepath.Join(out, Archive)
	check(t, Export(source, file))
	manifest := filepath.Join(out, sums)
	put(t, manifest, strings.ReplaceAll(content(t, manifest), "\n", "\r\n"))
	check(t, Import(dest, file, "", false))
	if content(t, filepath.Join(realDest, "harness.yaml")) != content(t, filepath.Join(source, "harness.yaml")) {
		t.Fatal("missing imported config")
	}
	check(t, Export(dest, filepath.Join(out, "new", "nested", Archive)))
	cfg := filepath.Join(realDest, "harness.yaml")
	check(t, os.Remove(cfg))
	check(t, os.Symlink(filepath.Join(source, "harness.yaml"), cfg))
	if err := Export(dest, file); err == nil {
		t.Fatal("accepted symlinked config")
	}
}
