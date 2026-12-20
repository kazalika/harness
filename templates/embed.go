package templates

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"harness/internal/config"
)

// FS embeds the canonical starter library shipped inside the harness binary.
//
//go:embed dot.gitattributes dot.gitignore harness.yaml local.env.example personas skills teams
var FS embed.FS

// BootstrapReport summarizes files created, overwritten, or preserved during BootstrapHome.
type BootstrapReport struct {
	HomeDir string   `json:"home_dir"`
	Created []string `json:"created"`
	Updated []string `json:"updated"`
	Skipped []string `json:"skipped"`
}

// BootstrapHome initializes $HARNESS_HOME with the embedded starter library.
// When force is false, only missing files are created and existing user edits are never overwritten.
func BootstrapHome(homeDir string, force bool) (BootstrapReport, error) {
	var err error
	if strings.TrimSpace(homeDir) == "" {
		homeDir, err = config.ResolveHome()
		if err != nil {
			return BootstrapReport{}, err
		}
	} else {
		homeDir = config.ExpandHome(homeDir)
	}

	rep := BootstrapReport{
		HomeDir: homeDir,
		Created: []string{},
		Updated: []string{},
		Skipped: []string{},
	}

	baseDirs := []string{
		homeDir,
		filepath.Join(homeDir, "personas"),
		filepath.Join(homeDir, "skills"),
		filepath.Join(homeDir, "teams"),
		filepath.Join(homeDir, "state"),
		filepath.Join(homeDir, "state", "chats"),
		filepath.Join(homeDir, "state", "runs"),
	}
	for _, d := range baseDirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return rep, fmt.Errorf("create directory %s: %w", d, err)
		}
	}

	err = fs.WalkDir(FS, ".", func(embedPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if embedPath == "." {
			return nil
		}

		mappedRel := mapEmbeddedPath(embedPath)
		targetPath := filepath.Join(homeDir, filepath.FromSlash(mappedRel))

		if d.IsDir() {
			return os.MkdirAll(targetPath, 0o755)
		}

		existed := false
		if info, statErr := os.Stat(targetPath); statErr == nil {
			if info.IsDir() {
				return fmt.Errorf("expected file at %s, found directory", targetPath)
			}
			existed = true
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("stat %s: %w", targetPath, statErr)
		}

		if existed && !force {
			rep.Skipped = append(rep.Skipped, mappedRel)
			return nil
		}

		data, readErr := FS.ReadFile(embedPath)
		if readErr != nil {
			return fmt.Errorf("read embedded %s: %w", embedPath, readErr)
		}
		if utf8.Valid(data) {
			data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
			data = bytes.ReplaceAll(data, []byte("\r"), []byte("\n"))
		}

		perm := filePermForRelPath(mappedRel)
		if err := writeBootstrapFileAtomic(targetPath, data, perm); err != nil {
			return err
		}

		if existed {
			rep.Updated = append(rep.Updated, mappedRel)
		} else {
			rep.Created = append(rep.Created, mappedRel)
		}
		return nil
	})
	if err != nil {
		return rep, err
	}

	sort.Strings(rep.Created)
	sort.Strings(rep.Updated)
	sort.Strings(rep.Skipped)
	return rep, nil
}

func mapEmbeddedPath(embedPath string) string {
	clean := path.Clean(embedPath)
	switch clean {
	case "dot.gitattributes":
		return ".gitattributes"
	case "dot.gitignore":
		return ".gitignore"
	default:
		return clean
	}
}

func filePermForRelPath(relSlash string) os.FileMode {
	// Files inside skills/<skill_id>/scripts/... must be executable (0755).
	parts := strings.Split(relSlash, "/")
	if len(parts) >= 4 && parts[0] == "skills" && parts[2] == "scripts" {
		return 0o755
	}
	return 0o644
}

func writeBootstrapFileAtomic(targetPath string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".bootstrap-tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write %s: %w", tmpName, err)
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod %s: %w", tmpName, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, targetPath); err != nil {
		return fmt.Errorf("rename %s -> %s: %w", tmpName, targetPath, err)
	}
	if err := os.Chmod(targetPath, perm); err != nil {
		return fmt.Errorf("chmod %s: %w", targetPath, err)
	}
	cleanup = false
	return nil
}
