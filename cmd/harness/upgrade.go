package main

import (
	"context"
	"fmt"
	"time"

	"harness/internal/server"
	"harness/internal/upgrade"
)

func (e *cliEnv) cmdUpgrade(ctx context.Context, args []string) int {
	fs := newFlagSet("upgrade", e.stderr)
	tag := fs.String("tag", "latest", "latest or vX.Y.Z")
	disk := fs.Bool("from-disk", false, "Restart from the installed binary")
	now := fs.Bool("now", false, "Cancel active turns")
	offline := fs.Bool("offline-binary", false, "Only replace the local binary")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return 2
	}
	fail := func(err error) int { fmt.Fprintln(e.stderr, err); return 1 }
	if !*offline {
		ws, st, tok, err := e.ensureBootstrappedWorkspace()
		if err != nil {
			return fail(err)
		}
		if c, _, ok := probeWorkspaceDaemon(ctx, st, ws.EffectiveServer().Port, tok); ok {
			const endpoint = "/api/system/status?brief=1"
			var before server.UpgradeStatus
			if _, err = c.doJSON(ctx, "GET", endpoint, nil, &before); err != nil {
				return fail(err)
			}
			if before.Boot == "" {
				return fail(fmt.Errorf("daemon predates hot upgrades; restart manually once"))
			}
			mode := "github"
			if *disk {
				mode = "disk"
			}
			if _, err = c.doJSON(ctx, "POST", "/api/system/upgrade", map[string]any{"mode": mode, "force": *now, "tag": *tag}, nil); err != nil {
				return fail(err)
			}
			tick := time.NewTicker(500 * time.Millisecond)
			defer tick.Stop()
			last := ""
			missing := 0
			for {
				select {
				case <-ctx.Done():
					return fail(ctx.Err())
				case <-tick.C:
				}
				var st server.UpgradeStatus
				if _, err = c.doJSON(ctx, "GET", endpoint, nil, &st); err != nil {
					missing++
					if missing >= 60 {
						return fail(err)
					}
					continue
				}
				missing = 0
				if st.Error != "" {
					return fail(fmt.Errorf("%s", st.Error))
				}
				if st.Boot != "" && st.Boot != before.Boot {
					fmt.Fprintf(e.stdout, "Harness v%s (%s)\n", st.Version, st.Build)
					return 0
				}
				line := fmt.Sprintf("%s · active turns: %d %v", st.Phase, st.Active, st.Actors)
				if last != line {
					fmt.Fprintln(e.stdout, line)
					last = line
				}
			}
		}
	}
	if *disk {
		return fail(fmt.Errorf("--from-disk requires a running daemon"))
	}
	path, err := upgrade.Executable()
	if err != nil {
		return fail(err)
	}
	if err = upgrade.DownloadAndStageRelease(ctx, upgrade.Options{TargetPath: path, Tag: *tag}); err != nil {
		return fail(err)
	}
	fmt.Fprintln(e.stdout, "Installed", path)
	return 0
}
