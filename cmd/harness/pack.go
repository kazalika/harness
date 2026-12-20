package main

import (
	"context"
	"flag"
	"fmt"

	"harness/internal/pack"
)

func (e *cliEnv) cmdPack(ctx context.Context, args []string) int {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" ||
		(len(args) > 1 && (args[1] == "-h" || args[1] == "--help")) {
		fmt.Fprintln(e.stdout, `harness pack export [-o harness-pack.tar.gz]
harness pack import <archive.tar.gz> [--sha256 hex] [--force]
harness pack pull <owner/repo> [--tag latest|vX.Y.Z] [--force]
harness pack push <owner/repo> --tag vX.Y.Z [--title text] [--notes text] [--allow-public]`)
		return 0
	}
	op, args := args[0], args[1:]
	fs := flag.NewFlagSet("pack "+op, flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	var target, out, hash, tag, title, notes string
	var force, public bool
	switch op {
	case "export":
		fs.StringVar(&out, "o", pack.Archive, "archive path")
	case "import", "pull", "push":
		if len(args) == 0 {
			fmt.Fprintln(e.stderr, "missing archive or repository")
			return 2
		}
		target, args = args[0], args[1:]
		if op != "push" {
			fs.BoolVar(&force, "force", false, "replace harness.yaml")
		}
		switch op {
		case "import":
			fs.StringVar(&hash, "sha256", "", "expected SHA-256")
		case "pull":
			fs.StringVar(&tag, "tag", "latest", "release tag")
		case "push":
			fs.StringVar(&tag, "tag", "", "release tag")
			fs.StringVar(&title, "title", "", "release title")
			fs.StringVar(&notes, "notes", "", "release notes")
			fs.BoolVar(&public, "allow-public", false, "allow a public repository")
		}
	default:
		fmt.Fprintln(e.stderr, "unknown pack command", op)
		return 2
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(e.stderr, "unexpected argument", fs.Arg(0))
		return 2
	}
	var err error
	switch op {
	case "export":
		err = pack.Export(e.homeDir, out)
	case "import":
		err = pack.Import(e.homeDir, target, hash, force)
	case "pull":
		err = pack.Pull(ctx, e.homeDir, target, tag, force)
	case "push":
		err = pack.Push(ctx, e.homeDir, target, tag, title, notes, public)
	}
	if err != nil {
		fmt.Fprintln(e.stderr, "pack:", err)
		return 1
	}
	fmt.Fprintln(e.stdout, "pack", op, "OK")
	return 0
}
