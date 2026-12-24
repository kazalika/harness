package server

import "testing"

func TestPrivatePathBlocksUnixAndWindowsBackslashPaths(t *testing.T) {
	blocked := []string{
		"/repo/.env",
		"/repo/.env.local",
		"/repo/.git/config",
		"/workspace/profile/.ssh/id_rsa",
		"/workspace/profile/.ssh/id_ed25519_work",
		"/repo/certs/server.pem",
		"/repo/certs/private.KEY",
		"/srv/app/.harness/state/auth.token",
		"/srv/app/.harness/local.yaml",
		`C:\repo\.env`,
		`C:\repo\.ENV.production`,
		`C:\repo\.git\config`,
		`C:\Users\dev\.ssh\id_rsa`,
		`C:\Users\dev\.ssh\id_ed25519`,
		`C:\repo\certs\TLS.PEM`,
		`C:\repo\nested/mixed\.git\HEAD`,
		`D:\harness\state\session.token`,
		`D:\harness\local.env`,
		`\\server\share\.netrc`,
	}
	for _, p := range blocked {
		if !privatePath(p) {
			t.Errorf("expected privatePath(%q) = true, got false", p)
		}
	}

	allowed := []string{
		"/repo/README.md",
		"/repo/src/main.go",
		"/repo/config/env_example.txt",
		`C:\repo\README.md`,
		`C:\repo\src\main.go`,
		`C:\repo\docs\guide.md`,
	}
	for _, p := range allowed {
		if privatePath(p) {
			t.Errorf("expected privatePath(%q) = false, got true", p)
		}
	}
}
