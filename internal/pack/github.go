package pack

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
)

var repository = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]*/[a-zA-Z0-9_.-]+$`)
var version = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

func gh(ctx context.Context, args ...string) ([]byte, error) {
	out, err := exec.CommandContext(ctx, "gh", args...).Output()
	if e, ok := err.(*exec.ExitError); ok {
		return nil, fmt.Errorf("gh %s: %w: %s", args[0], err, e.Stderr)
	}
	return out, err
}

func Pull(ctx context.Context, home, repo, tag string, force bool) error {
	if !repository.MatchString(repo) || (tag != "latest" && !version.MatchString(tag)) {
		return fmt.Errorf("expected owner/repo and latest or vX.Y.Z")
	}
	dir, err := os.MkdirTemp("", "harness-pull-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	args := []string{"release", "download"}
	if tag != "latest" {
		args = append(args, tag)
	}
	if _, err = gh(ctx, append(args, "--repo", repo, "--dir", dir, "--pattern", Archive, "--pattern", sums)...); err != nil {
		return err
	}
	file := filepath.Join(dir, Archive)
	hash, err := checksum(file, true)
	if err != nil {
		return err
	}
	return Import(home, file, hash, force)
}

func Push(ctx context.Context, home, repo, tag, title, notes string, allowPublic bool) error {
	if !repository.MatchString(repo) || !version.MatchString(tag) {
		return fmt.Errorf("expected owner/repo and --tag vX.Y.Z")
	}
	out, err := gh(ctx, "repo", "view", repo, "--json", "isPrivate")
	if err != nil {
		return err
	}
	var info struct {
		Private *bool `json:"isPrivate"`
	}
	if json.Unmarshal(out, &info) != nil || info.Private == nil {
		return fmt.Errorf("unknown repository visibility")
	}
	if !*info.Private && !allowPublic {
		return fmt.Errorf("refusing public repository without --allow-public")
	}
	dir, err := os.MkdirTemp("", "harness-push-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, Archive)
	if err = Export(home, file); err != nil {
		return err
	}
	manifest := filepath.Join(dir, sums)
	if _, err = gh(ctx, "release", "view", tag, "--repo", repo, "--json", "tagName"); err != nil {
		if title == "" {
			title = "Harness Pack " + tag
		}
		if notes == "" {
			notes = "Portable Harness library " + tag
		}
		_, err = gh(ctx, "release", "create", tag, "--repo", repo, "--title", title, "--notes", notes, file, manifest)
		return err
	}
	if _, err = gh(ctx, "release", "upload", tag, "--repo", repo, "--clobber", file, manifest); err != nil {
		return err
	}
	args := []string{"release", "edit", tag, "--repo", repo}
	if title != "" {
		args = append(args, "--title", title)
	}
	if notes != "" {
		args = append(args, "--notes", notes)
	}
	if title != "" || notes != "" {
		_, err = gh(ctx, args...)
	}
	return err
}
