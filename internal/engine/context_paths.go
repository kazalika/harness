package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"harness/internal/config"
	"harness/internal/store"
)

// Keep file grants distinct from directories even if a file is later replaced.
func normalizeContext(cwd string, raw []string) (paths, files []string, err error) {
	seen := map[string]bool{canonicalPath(cwd): true}
	for _, v := range raw {
		p := config.ExpandHome(v)
		if p == "" {
			return nil, nil, fmt.Errorf("empty context path")
		}
		p, err = filepath.Abs(p)
		if err != nil {
			return nil, nil, err
		}
		p, err = filepath.EvalSymlinks(p)
		if err != nil {
			return nil, nil, err
		}
		if seen[p] {
			continue
		}
		info, err := os.Stat(p)
		if err != nil {
			return nil, nil, err
		}
		if info.Mode().IsRegular() {
			files = append(files, p)
		} else if !info.IsDir() {
			return nil, nil, fmt.Errorf("expected directory or regular file: %q", p)
		}
		seen[p] = true
		paths = append(paths, p)
	}
	return
}

func contextDirs(cwd string, paths, files []string) []string {
	if len(paths) == 0 {
		return nil
	}
	seen := map[string]bool{canonicalPath(cwd): true}
	var dirs []string
	for _, p := range paths {
		if slices.Contains(files, p) {
			p = filepath.Dir(p)
		}
		if !seen[p] {
			seen[p] = true
			dirs = append(dirs, p)
		}
	}
	return dirs
}

func (e *Engine) UpdateChatContext(id string, raw []string) (*store.ChatRecord, error) {
	rt := e.getOrCreateChatRuntime(id)
	if !rt.turnMu.TryLock() {
		return nil, fmt.Errorf("wait for the current turn to finish")
	}
	defer rt.turnMu.Unlock()
	cur, err := e.store.GetChat(id)
	if err != nil {
		return nil, err
	}
	paths, files, err := normalizeContext(cur.Cwd, raw)
	if err != nil {
		return nil, err
	}
	if slices.Equal(cur.ContextPaths, paths) && slices.Equal(cur.FocusFiles, files) {
		return cur, nil
	}
	rt.closeSession()
	return e.store.MutateChat(id, func(rec *store.ChatRecord) error {
		rec.ContextPaths, rec.FocusFiles = paths, files
		rec.ProviderSessionID = ""
		return nil
	})
}
