// Package upgrade verifies release assets before replacing the running program.
package upgrade

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

const repoName = "kazalika/harness"

var tagRE = regexp.MustCompile(`^v(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})$`)

func Executable() (string, error) {
	p, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(p)
}

func BuildID(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)[:6]), nil
}

func Version(ctx context.Context, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.WaitDelay = time.Second
	b, err := cmd.Output()
	if err != nil {
		return "", err
	}
	line := strings.TrimSpace(string(b))
	tag, ok := strings.CutPrefix(line, "harness ")
	if !ok || !tagRE.MatchString(tag) {
		return "", fmt.Errorf("invalid harness version")
	}
	return tag[1:], nil
}

func fetch(ctx context.Context, endpoint string, w io.Writer, limit int64) error {
	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return err
	}
	allowed := func(u *url.URL) bool {
		return u.User == nil && (u.Scheme == "https" || u.Scheme == "http" && req.URL.Scheme == "http" && u.Host == req.URL.Host && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost"))
	}
	if !allowed(req.URL) {
		return fmt.Errorf("HTTPS required")
	}
	c := http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) > 5 || !allowed(r.URL) {
			return fmt.Errorf("unsafe release redirect")
		}
		return nil
	}}
	res, err := c.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("release request: %s", res.Status)
	}
	n, err := io.Copy(w, io.LimitReader(res.Body, limit+1))
	if err != nil {
		return err
	}
	if n > limit || n == 0 {
		return fmt.Errorf("invalid asset size")
	}
	return nil
}

type Release struct {
	Latest    string `json:"latest_version"`
	Available bool   `json:"update_available"`
	URL       string `json:"release_url"`
}

func CheckLatestRelease(ctx context.Context, baseURL, repo string, current ...string) (Release, error) {
	if baseURL == "" {
		baseURL = "https://api.github.com"
	}
	if repo == "" {
		repo = repoName
	}
	var b strings.Builder
	if err := fetch(ctx, baseURL+"/repos/"+repo+"/releases/latest", &b, 2<<20); err != nil {
		return Release{}, err
	}
	var meta struct {
		Tag string `json:"tag_name"`
	}
	if json.Unmarshal([]byte(b.String()), &meta) != nil || !tagRE.MatchString(meta.Tag) {
		return Release{}, fmt.Errorf("invalid release tag")
	}
	var a, c [3]int
	fmt.Sscanf(meta.Tag, "v%d.%d.%d", &a[0], &a[1], &a[2])
	if len(current) > 0 {
		fmt.Sscanf(current[0], "%d.%d.%d", &c[0], &c[1], &c[2])
	}
	r := Release{Latest: meta.Tag[1:], URL: "https://github.com/" + repo + "/releases/tag/" + meta.Tag}
	for i := range a {
		if a[i] != c[i] {
			r.Available = a[i] > c[i]
			break
		}
	}
	return r, nil
}

type Options struct{ TargetPath, BaseURL, Tag string }

func DownloadAndStageRelease(ctx context.Context, o Options) error {
	if o.BaseURL == "" {
		o.BaseURL = "https://github.com"
	}
	root := o.BaseURL + "/" + repoName + "/releases/"
	if o.Tag == "" || o.Tag == "latest" {
		root += "latest/download/"
	} else if tagRE.MatchString(o.Tag) {
		root += "download/" + o.Tag + "/"
	} else {
		return fmt.Errorf("invalid tag")
	}
	name := releaseAssetName(runtime.GOOS, runtime.GOARCH)
	var b strings.Builder
	if err := fetch(ctx, root+"SHA256SUMS", &b, 64<<10); err != nil {
		return err
	}
	want := ""
	for _, line := range strings.Split(strings.TrimSuffix(b.String(), "\n"), "\n") {
		if len(line) < 67 || line[64:66] != "  " {
			return fmt.Errorf("invalid SHA256SUMS")
		}
		if _, err := hex.DecodeString(line[:64]); err != nil {
			return err
		}
		if line[66:] == name {
			if want != "" {
				return fmt.Errorf("duplicate checksum")
			}
			want = strings.ToLower(line[:64])
		}
	}
	if want == "" {
		return fmt.Errorf("missing checksum")
	}
	dir := filepath.Dir(o.TargetPath)
	f, err := os.CreateTemp(dir, stageTempPattern)
	if err != nil {
		return err
	}
	path := f.Name()
	defer os.Remove(path)
	defer f.Close()
	h := sha256.New()
	if err = fetch(ctx, root+name, io.MultiWriter(f, h), 64<<20); err != nil {
		return err
	}
	if fmt.Sprintf("%x", h.Sum(nil)) != want {
		return fmt.Errorf("SHA-256 mismatch")
	}
	if err = f.Chmod(0755); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if runtime.GOOS == "darwin" {
		_ = exec.CommandContext(ctx, "/usr/bin/xattr", "-d", "com.apple.quarantine", path).Run()
	}
	v, err := Version(ctx, path)
	if err != nil {
		return err
	}
	if tagRE.MatchString(o.Tag) && "v"+v != o.Tag {
		return fmt.Errorf("release version mismatch")
	}
	return replaceStagedBinary(path, o.TargetPath)
}

func releaseAssetName(goos, goarch string) string {
	name := "harness-" + goos + "-" + goarch
	if goos == "windows" {
		name += ".exe"
	}
	return name
}
