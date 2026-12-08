package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"toolfs/internal/config"
	"toolfs/internal/daemon"
	"toolfs/internal/materializer"
)

func TestEndToEndShimAndDaemon(t *testing.T) {
	tmpDir := t.TempDir()
	binPath := filepath.Join(tmpDir, "toolfs")
	mountDir := filepath.Join(tmpDir, ".toolfs")

	// Build binary
	build := exec.Command("go", "build", "-o", binPath, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}

	cfg, err := config.Load(filepath.Join("..", "..", "examples", "tools.json"))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}

	meta, err := materializer.Materialize(cfg, mountDir, binPath)
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv := daemon.New(cfg, meta.SocketPath, meta.IPCDir)
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ctx)
	}()

	// Wait for socket
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(meta.SocketPath); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 1. --help
	out, err := exec.Command(filepath.Join(mountDir, "demo", "calc"), "--help").CombinedOutput()
	if err != nil {
		t.Fatalf("--help failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "demo/calc") || !strings.Contains(string(out), "--op") {
		t.Fatalf("unexpected --help output:\n%s", out)
	}

	// 2. CLI flags (builtin calc)
	out, err = exec.Command(filepath.Join(mountDir, "demo", "calc"), "--op", "mul", "--a", "6", "--b", "7").CombinedOutput()
	if err != nil {
		t.Fatalf("calc failed: %v\n%s", err, out)
	}
	if strings.TrimSpace(string(out)) != "42" {
		t.Fatalf("expected 42, got %q", string(out))
	}

	// 3. Stdin JSON (builtin echo)
	cmd := exec.Command(filepath.Join(mountDir, "demo", "echo"))
	cmd.Stdin = strings.NewReader(`{"message":"hello toolfs","count":3}`)
	out, err = cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("echo failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), `"message": "hello toolfs"`) {
		t.Fatalf("unexpected echo output:\n%s", out)
	}

	// 4. Exec backend (sys/wordcount)
	out, err = exec.Command(filepath.Join(mountDir, "sys", "wordcount"), "--text", "hello world from toolfs").CombinedOutput()
	if err != nil {
		t.Fatalf("wordcount failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "4") {
		t.Fatalf("unexpected wordcount output:\n%s", out)
	}

	// 5. Missing required arg -> exit code 2
	cmd = exec.Command(filepath.Join(mountDir, "demo", "echo"))
	out, err = cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected error for missing required arg, got output: %s", out)
	}
	if !strings.Contains(string(out), "missing required argument") {
		t.Fatalf("unexpected error output:\n%s", out)
	}

	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("daemon shutdown error: %v", err)
	}
}
