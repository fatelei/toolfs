package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"toolfs/internal/config"
	"toolfs/internal/daemon"
	"toolfs/internal/materializer"
	"toolfs/internal/shim"
)

func main() {
	// Multi-call binary: if invoked via a symlink inside a toolfs mount, act as a shim.
	if mountDir, ns, toolName, ok := shim.Detect(os.Args[0]); ok {
		os.Exit(shim.Run(mountDir, ns, toolName, os.Args[1:]))
	}

	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	switch os.Args[1] {
	case "serve":
		runServe(os.Args[2:])
	case "help", "-h", "--help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
}

func runServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cfgPath := fs.String("config", "examples/tools.json", "path to tools JSON config")
	mountDir := fs.String("mount", ".toolfs", "directory to materialize toolfs into")
	_ = fs.Parse(args)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load config failed: %v\n", err)
		os.Exit(1)
	}

	binPath, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "resolve executable path: %v\n", err)
		os.Exit(1)
	}

	meta, err := materializer.Materialize(cfg, *mountDir, binPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "materialize failed: %v\n", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	fmt.Printf("toolfs daemon listening on %s\n", meta.SocketPath)
	fmt.Printf("mounted at %s\n", meta.MountDir)

	srv := daemon.New(cfg, meta.SocketPath, meta.IPCDir)
	if err := srv.Serve(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "daemon error: %v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Println(`toolfs — expose tools as a filesystem (Daemon + Symlink Shim, no FUSE required)

Usage:
  toolfs serve --config <tools.json> --mount <.toolfs>`)
}
