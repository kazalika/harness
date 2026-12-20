package server

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

const peekLimit = 256 << 10

func privatePath(path string) bool {
	for _, name := range strings.Split(strings.ToLower(path), "/") {
		switch name {
		case ".git", ".ssh", ".gnupg", ".env", "local.env", "local.yaml", "session.token", "auth.token", ".netrc", ".npmrc", ".pypirc":
			return true
		}
		switch filepath.Ext(name) {
		case ".pem", ".key", ".p12", ".pfx", ".keystore":
			return true
		}
		if strings.HasPrefix(name, ".env") || strings.HasPrefix(name, "id_rsa") || strings.HasPrefix(name, "id_ed25519") {
			return true
		}
	}
	return false
}

// Walk the canonical absolute path from / using pinned directory descriptors.
// A symlink inserted after EvalSymlinks must never redirect the open.
func openCanonical(path string) (*os.File, error) {
	const flags = unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK
	fd, err := unix.Open("/", flags|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for i, part := range parts {
		mode := flags
		if i < len(parts)-1 {
			mode |= unix.O_DIRECTORY
		}
		next, err := unix.Openat(fd, part, mode, 0)
		unix.Close(fd)
		if err != nil {
			return nil, err
		}
		fd = next
	}
	return os.NewFile(uintptr(fd), path), nil
}

func localPath(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel)
}

func (s *Server) handleFilePeek(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	q := r.URL.Query()
	chat, run, path := q.Get("chat_id"), q.Get("run_id"), strings.TrimPrefix(q.Get("path"), "file://")
	if (chat == "") == (run == "") || path == "" || len(path) > 4096 || strings.ContainsRune(path, 0) {
		writeJSONError(w, 400, "expected path and one chat_id or run_id")
		return
	}
	var cwd string
	var paths, files []string
	if chat != "" {
		rec, err := s.eng.Store().GetChat(chat)
		if err != nil {
			writeJSONError(w, 404, "chat not found")
			return
		}
		cwd, paths, files = rec.Cwd, rec.ContextPaths, rec.FocusFiles
	} else {
		rec, err := s.eng.Store().GetRun(run)
		if err != nil {
			writeJSONError(w, 404, "run not found")
			return
		}
		cwd, paths, files = rec.Cwd, rec.ContextPaths, rec.FocusFiles
	}
	if !filepath.IsAbs(cwd) {
		writeJSONError(w, 400, "invalid workspace")
		return
	}
	cwd = filepath.Clean(cwd)
	root, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		writeJSONError(w, 404, "workspace not found")
		return
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(cwd, path)
	}
	path = filepath.Clean(path)
	// Additional roots are canonical at registration. Never follow a
	// replacement symlink to redefine the boundary of an existing grant.
	allowed := func(real string) bool {
		if (localPath(cwd, path) || localPath(root, path)) && localPath(root, real) {
			return true
		}
		for _, base := range paths {
			if !filepath.IsAbs(base) {
				continue
			}
			if slices.Contains(files, base) {
				if path == base && real == base {
					return true
				}
			} else if localPath(base, path) && localPath(base, real) {
				return true
			}
		}
		return false
	}
	if privatePath(path) || (!localPath(cwd, path) && !allowed(path)) {
		writeJSONError(w, 403, "path denied")
		return
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		writeJSONError(w, 404, "file not found")
		return
	}
	if !allowed(real) || privatePath(real) {
		writeJSONError(w, 403, "path denied")
		return
	}
	f, err := openCanonical(real)
	if err != nil {
		writeJSONError(w, 403, "cannot open file")
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		writeJSONError(w, 400, "expected a regular file")
		return
	}
	data, err := io.ReadAll(io.LimitReader(f, peekLimit+1))
	if err != nil {
		writeJSONError(w, 500, "cannot read file")
		return
	}
	if bytes.IndexByte(data, 0) >= 0 {
		writeJSONError(w, 415, "binary file")
		return
	}
	truncated := len(data) > peekLimit
	if truncated {
		data = data[:peekLimit]
		if i := bytes.LastIndexByte(data, '\n'); i >= 0 {
			data = data[:i+1]
		}
	}
	lines := bytes.Count(data, []byte("\n"))
	if len(data) > 0 && data[len(data)-1] != '\n' {
		lines++
	}
	rel, _ := filepath.Rel(root, real)
	writeJSON(w, 200, map[string]any{
		"path": filepath.ToSlash(rel), "abs_path": real, "size": info.Size(), "truncated": truncated, "total_lines": lines,
		"language": strings.TrimPrefix(filepath.Ext(real), "."), "content": strings.ToValidUTF8(string(data), "�"),
	})
}
