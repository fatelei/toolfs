package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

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
	prompt := flag.String("prompt", "Look up user u_42 and calculate their total order amount.", "user prompt for the LLM agent")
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

	defer os.RemoveAll(*mountDir)

	// 4. If OPENAI_API_KEY is set, run a real LLM agent loop where the ONLY
	//    function-calling tool in context is `bash` (zero CRM schemas in context!).
	if apiKey := os.Getenv("OPENAI_API_KEY"); apiKey != "" {
		baseURL := strings.TrimRight(envOr("OPENAI_BASE_URL", "https://api.openai.com/v1"), "/")
		model := envOr("OPENAI_MODEL", "gpt-4o-mini")
		if err := runRealLLMAgent(ctx, baseURL, apiKey, model, *mountDir, *prompt); err != nil {
			fmt.Fprintf(os.Stderr, "agent error: %v\n", err)
			os.Exit(1)
		}
	} else {
		fmt.Println("Tip: Set OPENAI_API_KEY (and optional OPENAI_BASE_URL / OPENAI_MODEL) to run the real LLM agent loop.")
		fmt.Printf("Running offline simulation instead...\n\n")
		runOfflineDemo(*mountDir)
	}

	stop()
	if err := <-errCh; err != nil {
		fmt.Fprintf(os.Stderr, "shutdown error: %v\n", err)
		os.Exit(1)
	}
}

// --- Real OpenAI-compatible Agent Loop (only `bash` in tools!) ---

type chatMessage struct {
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	ToolCalls  []toolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

type toolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type chatRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
	Tools    []any         `json:"tools"`
}

type chatResponse struct {
	Choices []struct {
		Message chatMessage `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func runRealLLMAgent(ctx context.Context, baseURL, apiKey, model, mountDir, userPrompt string) error {
	// Notice: NONE of the crm/* tool schemas are passed to the LLM!
	// Only a single `bash` tool is in context.
	bashTool := map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        "bash",
			"description": "Execute a shell command in the workspace.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{
						"type":        "string",
						"description": "Shell command to run",
					},
				},
				"required": []string{"command"},
			},
		},
	}

	messages := []chatMessage{
		{
			Role: "system",
			Content: fmt.Sprintf(
				"You are a helpful assistant. Domain tools are exposed as executable files under %s/. "+
					"Start by inspecting %s/README.md or listing directories, use `<tool> --help` to check parameters, "+
					"and run tools via the bash tool.",
				mountDir, mountDir,
			),
		},
		{Role: "user", Content: userPrompt},
	}

	fmt.Printf("Model: %s | Prompt: %s\n\n", model, userPrompt)

	client := &http.Client{Timeout: 60 * time.Second}
	for turn := 1; turn <= 10; turn++ {
		bodyBytes, _ := json.Marshal(chatRequest{
			Model:    model,
			Messages: messages,
			Tools:    []any{bashTool},
		})

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/chat/completions", bytes.NewReader(bodyBytes))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+apiKey)

		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("llm request: %w", err)
		}
		respBytes, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return err
		}

		var cr chatResponse
		if err := json.Unmarshal(respBytes, &cr); err != nil {
			return fmt.Errorf("parse llm response (%d): %s", resp.StatusCode, string(respBytes))
		}
		if cr.Error != nil {
			return fmt.Errorf("llm api error: %s", cr.Error.Message)
		}
		if len(cr.Choices) == 0 {
			return fmt.Errorf("empty choices from llm")
		}

		msg := cr.Choices[0].Message
		messages = append(messages, msg)

		if len(msg.ToolCalls) == 0 {
			fmt.Printf("=== Final Answer (turn %d, prompt_tokens=%d) ===\n%s\n", turn, cr.Usage.PromptTokens, msg.Content)
			return nil
		}

		for _, tc := range msg.ToolCalls {
			var args struct {
				Command string `json:"command"`
			}
			_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
			fmt.Printf("[turn %d] $ %s\n", turn, args.Command)

			out, err := exec.CommandContext(ctx, "sh", "-c", args.Command).CombinedOutput()
			output := string(out)
			if err != nil && output == "" {
				output = err.Error()
			}
			fmt.Printf("%s\n", strings.TrimRight(output, "\n"))

			messages = append(messages, chatMessage{
				Role:       "tool",
				ToolCallID: tc.ID,
				Content:    output,
			})
		}
	}
	return fmt.Errorf("exceeded max turns (10)")
}

func runOfflineDemo(mountDir string) {
	steps := []struct {
		title string
		cmd   string
	}{
		{"Step 1: discover namespaces", fmt.Sprintf("cat %s/README.md", mountDir)},
		{"Step 2: inspect crm/get_user --help", fmt.Sprintf("%s/crm/get_user --help", mountDir)},
		{"Step 3: call crm/get_user (routes back to Go func)", fmt.Sprintf("%s/crm/get_user --id u_42", mountDir)},
		{"Step 4: call crm/list_orders via stdin JSON", fmt.Sprintf(`echo '{"user_id":"u_42"}' | %s/crm/list_orders`, mountDir)},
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
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
