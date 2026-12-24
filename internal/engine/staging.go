package engine

import (
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"

	"harness/internal/adapter"
	"harness/internal/config"
)

func toAdapterExternalMCPs(specs []config.MCPServerSpec) []adapter.ExternalMCPServer {
	if len(specs) == 0 {
		return nil
	}
	out := make([]adapter.ExternalMCPServer, 0, len(specs))
	for _, s := range specs {
		var envCopy map[string]string
		if len(s.Env) > 0 {
			envCopy = make(map[string]string, len(s.Env))
			for k, v := range s.Env {
				envCopy[k] = v
			}
		}
		var headersCopy map[string]string
		if len(s.Headers) > 0 {
			headersCopy = make(map[string]string, len(s.Headers))
			for k, v := range s.Headers {
				headersCopy[k] = v
			}
		}
		out = append(out, adapter.ExternalMCPServer{
			Name:    s.Name,
			Type:    s.EffectiveType(),
			Command: s.Command,
			Args:    append([]string(nil), s.Args...),
			Env:     envCopy,
			URL:     s.URL,
			Headers: headersCopy,
		})
	}
	return out
}

// StagedSkill describes a single read-only staged copy of a skill assigned to an agent.
type StagedSkill struct {
	ID          string
	Name        string
	Description string
	StagedDir   string
	SkillMDPath string
}

// Reject symlinked parents below the trusted state directory, including a
// replaced agent directory. WalkDir alone only skips links inside its root.
func (e *Engine) checkSkillsRoot(root string) error {
	base := filepath.Clean(e.store.StateDir())
	rel, err := filepath.Rel(base, root)
	if err != nil || !filepath.IsLocal(rel) || filepath.Base(root) != "skills" {
		return fmt.Errorf("invalid staged skills path %q", root)
	}
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		base = filepath.Join(base, part)
		info, err := os.Lstat(base)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("invalid staged skills directory %q", base)
		}
	}
	return nil
}

func (e *Engine) stageSkills(root string, ids []string) ([]StagedSkill, []string, error) {
	if err := e.checkSkillsRoot(root); err != nil {
		return nil, nil, err
	}
	return StageAgentSkills(e.ws, root, ids)
}

func (e *Engine) unlockStagedSkills(root string) {
	if err := e.checkSkillsRoot(root); err != nil {
		log.Printf("skip staged skills cleanup: %v", err)
	} else if err := makeTreeWritable(root); err != nil {
		log.Printf("unlock staged skills: %v", err)
	}
}

// StageAgentSkills copies ONLY the skills assigned to a specific agent into targetSkillsRoot/<skill_id>
// and locks permissions down to read/execute-only (0555 for dirs/scripts, 0444 for regular files).
// Canonical ~/.harness/skills is NEVER passed into CLI sandboxes (§2.2 ARCHITECTURE.md).
func StageAgentSkills(ws *config.Workspace, targetSkillsRoot string, skillIDs []string) ([]StagedSkill, []string, error) {
	// Removing a read-only tree only requires write access to its directories.
	// Never walk a whole chat/run or change a file (possibly a hard link).
	if err := makeTreeWritable(targetSkillsRoot); err != nil {
		return nil, nil, fmt.Errorf("unlock staged skills: %w", err)
	}
	if err := os.RemoveAll(targetSkillsRoot); err != nil {
		return nil, nil, fmt.Errorf("clean previous staged skills %s: %w", targetSkillsRoot, err)
	}
	if len(skillIDs) == 0 {
		return nil, nil, nil
	}
	if err := os.MkdirAll(targetSkillsRoot, 0o755); err != nil {
		return nil, nil, fmt.Errorf("mkdir staged skills root %s: %w", targetSkillsRoot, err)
	}

	seen := make(map[string]bool, len(skillIDs))
	var staged []StagedSkill
	dirsToLock := []string{targetSkillsRoot}

	for _, id := range skillIDs {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true

		sk, ok := ws.GetSkill(id)
		if !ok {
			return nil, nil, fmt.Errorf("assigned skill %q not found in workspace", id)
		}

		destDir := filepath.Join(targetSkillsRoot, id)
		subDirs, err := copyDirReadOnly(sk.DirPath, destDir)
		if err != nil {
			return nil, nil, fmt.Errorf("stage skill %q: %w", id, err)
		}
		dirsToLock = append(dirsToLock, subDirs...)

		staged = append(staged, StagedSkill{
			ID:          sk.ID,
			Name:        sk.Name,
			Description: sk.Description,
			StagedDir:   destDir,
			SkillMDPath: filepath.Join(destDir, "SKILL.md"),
		})
	}

	// Lock directories from deepest to shallowest to 0555 (read+traverse, no write!).
	for i := len(dirsToLock) - 1; i >= 0; i-- {
		if err := chmodStagedDir(dirsToLock[i], 0o555); err != nil {
			return nil, nil, err
		}
	}

	return staged, []string{targetSkillsRoot}, nil
}

func copyDirReadOnly(srcRoot, dstRoot string) ([]string, error) {
	var createdDirs []string
	err := filepath.WalkDir(srcRoot, func(srcPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcRoot, srcPath)
		if err != nil {
			return err
		}
		dstPath := filepath.Join(dstRoot, rel)

		if d.IsDir() {
			if (strings.HasPrefix(d.Name(), ".") || d.Name() == "__pycache__") && rel != "." {
				return filepath.SkipDir
			}
			if err := os.MkdirAll(dstPath, 0o755); err != nil {
				return err
			}
			createdDirs = append(createdDirs, dstPath)
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") || strings.HasSuffix(d.Name(), ".pyc") {
			return nil
		}

		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}

		inScriptsDir := strings.Contains(filepath.ToSlash(rel), "scripts/")
		isExec := (info.Mode()&0o111 != 0) || inScriptsDir || strings.HasSuffix(d.Name(), ".sh")

		perm := os.FileMode(0o444)
		if isExec {
			perm = 0o555
		}
		return copyFileContents(srcPath, dstPath, perm)
	})
	return createdDirs, err
}

func copyFileContents(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Chmod(perm); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func makeTreeWritable(root string) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == root && os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return chmodStagedDir(p, 0o700)
		}
		return nil
	})
}
