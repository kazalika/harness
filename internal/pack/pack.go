// Package pack transfers portable Harness workspace files.
package pack

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"harness/internal/config"
)

const Archive = "harness-pack.tar.gz"
const sums = "SHA256SUMS"
const limit = 64 << 20

var sensitive = regexp.MustCompile(`(?i)/(home|users)/[^/\s]+|sk-[\w-]{16,}|gh[pousr]_\w{20,}|github_pat_\w{20,}|AIza[\w-]{32,}|(AKIA|ASIA)[A-Z0-9]{16}|-----BEGIN [ A-Z0-9]*PRIVATE KEY-----|(token|password|secret|api[_-]?key)["']?[ \t]*[:=][ \t]*["']?[\w+./-]{12,}`)

func allowed(name string) bool {
	if name == "harness.yaml" || name == config.ModelNotesFile {
		return true
	}
	root, _, ok := strings.Cut(name, "/")
	if !ok || (root != "personas" && root != "skills" && root != "teams") || !fs.ValidPath(name) || strings.ContainsAny(name, "\\:\x00\r\n") {
		return false
	}
	for _, part := range strings.Split(strings.ToLower(name), "/") {
		switch part {
		case ".git", "state", "local.env", "local.yaml", "__pycache__", ".ds_store":
			return false
		}
		if strings.HasPrefix(part, ".env") || strings.HasSuffix(part, ".token") {
			return false
		}
	}
	return true
}

func mode(name string) fs.FileMode {
	if strings.HasPrefix(name, "skills/") && strings.Contains(name, "/scripts/") {
		return 0755
	}
	return 0644
}

func validate(home string) error {
	ws, err := config.Load(home)
	if err != nil {
		return err
	}
	return ws.ValidateAll()
}

func read(file string, max int64) ([]byte, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if int64(len(data)) > max {
		return nil, fmt.Errorf("pack size limit exceeded")
	}
	return data, err
}

// Walk only portable roots, including local overrides solely for staged validation.
func walk(home string, local bool, visit func(string, []byte) error) error {
	remaining := int64(limit)
	return filepath.WalkDir(home, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, err := filepath.Rel(home, p)
		if err != nil {
			return err
		}
		name = filepath.ToSlash(name)
		if name == "." {
			if !d.IsDir() {
				return fmt.Errorf("invalid home directory")
			}
			return nil
		}
		root := name == "personas" || name == "teams" || name == "skills"
		if !root && !allowed(name) && !(local && (name == "local.env" || name == "local.yaml")) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if name == "harness.yaml" || name == config.ModelNotesFile {
				return fmt.Errorf("invalid config directory")
			}
			return nil
		}
		if root || !d.Type().IsRegular() {
			return fmt.Errorf("unsupported file: %s", name)
		}
		data, err := read(p, remaining)
		if err != nil {
			return err
		}
		remaining -= int64(len(data))
		return visit(name, data)
	})
}

func Export(home, out string) error {
	base := filepath.Base(out)
	if base == "." || base == ".." || strings.HasSuffix(out, "/") ||
		strings.EqualFold(base, sums) || strings.ContainsAny(base, "\r\n") {
		return fmt.Errorf("invalid output name")
	}
	home, err := filepath.EvalSymlinks(home)
	if err != nil {
		return err
	}
	info, err := os.Lstat(filepath.Join(home, "harness.yaml"))
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("harness.yaml must be a regular file")
	}
	if err := validate(home); err != nil {
		return err
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	err = walk(home, false, func(name string, data []byte) error {
		switch strings.ToLower(filepath.Ext(name)) {
		case ".pem", ".key", ".p12", ".pfx":
			return fmt.Errorf("private key file: %s", name)
		}
		if sensitive.Match(data) || sensitive.MatchString(name) {
			return fmt.Errorf("possible credential or personal path in %s", name)
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Size: int64(len(data)), Mode: int64(mode(name)), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		_, err := tw.Write(data)
		return err
	})
	if err != nil {
		return err
	}
	if err = tw.Close(); err != nil {
		return err
	}
	if err = gz.Close(); err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(out), 0755); err != nil {
		return err
	}
	if err = install(filepath.Dir(out), base, buf.Bytes(), 0600); err != nil {
		return err
	}
	return install(filepath.Dir(out), sums, []byte(fmt.Sprintf("%x  %s\n", sha256.Sum256(buf.Bytes()), base)), 0600)
}

func checksum(file string, required bool) (string, error) {
	data, err := read(filepath.Join(filepath.Dir(file), sums), 1<<20)
	if os.IsNotExist(err) && !required {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimRight(line, "\r")
		hash, name, ok := strings.Cut(line, " ")
		if ok && len(hash) == 64 && strings.TrimPrefix(strings.TrimLeft(name, " "), "*") == filepath.Base(file) {
			return hash, nil
		}
	}
	return "", fmt.Errorf("missing checksum for %s", filepath.Base(file))
}

func Import(home, file, hash string, force bool) error {
	if hash == "" {
		var err error
		hash, err = checksum(file, false)
		if err != nil {
			return err
		}
	}
	data, err := read(file, limit+1<<20)
	if err != nil {
		return err
	}
	if hash != "" && !strings.EqualFold(hash, fmt.Sprintf("%x", sha256.Sum256(data))) {
		return fmt.Errorf("SHA-256 mismatch")
	}
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer gz.Close()
	stream := &io.LimitedReader{R: gz, N: limit + 8<<20}
	tr := tar.NewReader(stream)
	stage, err := os.MkdirTemp("", "harness-import-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	write := func(name string, data []byte) error {
		p := filepath.Join(stage, name)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			return err
		}
		return os.WriteFile(p, data, 0600)
	}
	if err = os.MkdirAll(home, 0700); err != nil {
		return err
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return err
	}
	if err = walk(home, true, write); err != nil {
		return err
	}
	seen := map[string]bool{}
	var names []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := h.Name
		if h.Typeflag != tar.TypeReg || !allowed(name) || seen[name] || len(seen) >= 10000 || h.Size > limit {
			return fmt.Errorf("invalid pack entry: %q", name)
		}
		seen[name] = true
		if (name == "harness.yaml" || name == config.ModelNotesFile) && !force {
			if _, err := os.Stat(filepath.Join(stage, name)); err == nil {
				continue
			} else if !os.IsNotExist(err) {
				return err
			}
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			return err
		}
		if err = write(name, body); err != nil {
			return err
		}
		names = append(names, name)
	}
	if _, err = io.Copy(io.Discard, stream); err != nil {
		return err
	}
	if stream.N == 0 || len(seen) == 0 {
		return fmt.Errorf("oversized or empty pack")
	}
	if err = validate(stage); err != nil {
		return err
	}
	for _, name := range names {
		data, err := os.ReadFile(filepath.Join(stage, name))
		if err != nil {
			return err
		}
		if err = install(home, name, data, mode(name)); err != nil {
			return err
		}
	}
	return nil
}
