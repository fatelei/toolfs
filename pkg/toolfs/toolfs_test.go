package toolfs_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"toolfs/pkg/toolfs"
)

func TestCodeFirstSDK(t *testing.T) {
	tmpDir := t.TempDir()
	binPath := filepath.Join(tmpDir, "toolfs")
	mountDir := filepath.Join(tmpDir, ".toolfs")

	build := exec.Command("go", "build", "-o", binPath, "../../cmd/toolfs")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build toolfs binary: %v\n%s", err, out)
	}

	m := toolfs.New(mountDir, binPath)
	m.Register("crm", "get_user", "Look up a user by ID", toolfs.Schema{
		Properties: map[string]toolfs.Property{
			"id": {Type: "string", Description: "User ID"},
		},
		Required: []string{"id"},
	}, func(ctx context.Context, args map[string]any) (any, error) {
		return map[string]any{
			"id":   args["id"],
			"name": "Alice",
			"role": "admin",
		}, nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh, err := m.Start(ctx)
	if err != nil {
		t.Fatalf("start mount: %v", err)
	}

	// Invoke the Go function via its materialized filesystem shim!
	out, err := exec.Command(filepath.Join(mountDir, "crm", "get_user"), "--id", "u_42").CombinedOutput()
	if err != nil {
		t.Fatalf("invoke crm/get_user failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), `"id": "u_42"`) || !strings.Contains(string(out), `"name": "Alice"`) {
		t.Fatalf("unexpected output:\n%s", out)
	}

	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("shutdown error: %v", err)
	}
}
