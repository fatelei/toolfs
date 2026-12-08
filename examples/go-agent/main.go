package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"

	"toolfs/pkg/toolfs"
)

// Simulated in-memory database that only exists inside this Go process.
var users = map[string]map[string]any{
	"u_42": {"id": "u_42", "name": "Alice", "plan": "pro"},
	"u_99": {"id": "u_99", "name": "Bob", "plan": "free"},
}

var orders = map[string][]map[string]any{
	"u_42": {
		{"order_id": "ord_101", "item": "Pro Plan", "amount": 49},
		{"order_id": "ord_102", "item": "Extra Credits", "amount": 20},
	},
}

func main() {
	// 1. MUST be first line: if invoked via a .toolfs/<ns>/<tool> symlink,
	//    act as a shim, forward the call to the parent process, and exit.
	toolfs.MaybeRunShim()

	serveOnly := flag.Bool("serve", false, "keep daemon running for interactive testing")
	mountDir := flag.String("mount", ".toolfs-example", "directory to mount toolfs into")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// 2. Register Go functions directly in code.
	//    Empty shimBinary defaults to os.Executable() (this binary itself).
	m := toolfs.New(*mountDir, "")

	m.Register("crm", "get_user", "Look up a user profile by ID", toolfs.Schema{
		Properties: map[string]toolfs.Property{
			"id": {Type: "string", Description: "User ID (e.g. u_42)"},
		},
		Required: []string{"id"},
	}, func(ctx context.Context, args map[string]any) (any, error) {
		id, _ := args["id"].(string)
		u, ok := users[id]
		if !ok {
			return nil, fmt.Errorf("user %q not found", id)
		}
		return u, nil
	})

	m.Register("crm", "list_orders", "List orders for a given user ID", toolfs.Schema{
		Properties: map[string]toolfs.Property{
			"user_id": {Type: "string", Description: "User ID (e.g. u_42)"},
		},
		Required: []string{"user_id"},
	}, func(ctx context.Context, args map[string]any) (any, error) {
		uid, _ := args["user_id"].(string)
		return map[string]any{
			"user_id": uid,
			"orders":  orders[uid],
		}, nil
	})

	// 3. Start embedded daemon (UDS + File IPC fallback for strict sandboxes).
	errCh, err := m.Start(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "start toolfs failed: %v\n", err)
		os.Exit(1)
	}

	absMount, _ := filepath.Abs(*mountDir)
	fmt.Printf("Mounted embedded toolfs at %s\n\n", absMount)

	if *serveOnly {
		fmt.Println("Running in --serve mode. Try in another terminal:")
		fmt.Printf("  cat %s/README.md\n", *mountDir)
		fmt.Printf("  %s/crm/get_user --help\n", *mountDir)
		fmt.Printf("  %s/crm/get_user --id u_42\n", *mountDir)
		<-ctx.Done()
		_ = <-errCh
		return
	}

	// 4. Simulate an Agent that ONLY has a bash tool (zero tool schemas in prompt!).
	defer os.RemoveAll(*mountDir)

	steps := []struct {
		title string
		cmd   string
	}{
		{"Agent step 1: discover namespaces", fmt.Sprintf("cat %s/README.md", *mountDir)},
		{"Agent step 2: inspect crm/get_user --help", fmt.Sprintf("%s/crm/get_user --help", *mountDir)},
		{"Agent step 3: call crm/get_user (routes back to Go func)", fmt.Sprintf("%s/crm/get_user --id u_42", *mountDir)},
		{"Agent step 4: call crm/list_orders via stdin JSON", fmt.Sprintf(`echo '{"user_id":"u_42"}' | %s/crm/list_orders`, *mountDir)},
	}

	for _, s := range steps {
		fmt.Printf("=== %s ===\n$ %s\n", s.title, s.cmd)
		out, err := exec.Command("sh", "-c", s.cmd).CombinedOutput()
		fmt.Print(string(out))
		if err != nil {
			fmt.Fprintf(os.Stderr, "command failed: %v\n", err)
			os.Exit(1)
		}
		fmt.Println()
	}

	stop()
	if err := <-errCh; err != nil {
		fmt.Fprintf(os.Stderr, "shutdown error: %v\n", err)
		os.Exit(1)
	}
}
