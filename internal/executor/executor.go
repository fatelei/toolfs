package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"toolfs/internal/config"
)

// Result is the unified output of a tool invocation.
type Result struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exit_code"`
}

// Run executes a tool with the given arguments.
func Run(ctx context.Context, tool *config.Tool, args map[string]any) Result {
	if args == nil {
		args = map[string]any{}
	}

	// Apply defaults from schema.
	for name, prop := range tool.InputSchema.Properties {
		if _, exists := args[name]; !exists && prop.Default != nil {
			args[name] = prop.Default
		}
	}

	// Validate required parameters.
	var missing []string
	for _, req := range tool.InputSchema.Required {
		if _, ok := args[req]; !ok {
			missing = append(missing, req)
		}
	}
	if len(missing) > 0 {
		return Result{
			Stderr:   fmt.Sprintf("error: missing required argument(s): %s\nRun with --help to see usage.\n", strings.Join(missing, ", ")),
			ExitCode: 2,
		}
	}

	switch tool.Backend.Type {
	case "exec":
		return runExec(ctx, tool, args)
	case "http":
		return runHTTP(ctx, tool, args)
	case "builtin":
		return runBuiltin(tool, args)
	default:
		return Result{
			Stderr:   fmt.Sprintf("error: unsupported backend type %q\n", tool.Backend.Type),
			ExitCode: 1,
		}
	}
}

func runExec(ctx context.Context, tool *config.Tool, args map[string]any) Result {
	argsJSON, err := json.Marshal(args)
	if err != nil {
		return Result{Stderr: fmt.Sprintf("error marshaling args: %v\n", err), ExitCode: 1}
	}

	expanded := make([]string, len(tool.Backend.Command))
	for i, part := range tool.Backend.Command {
		expanded[i] = substituteTemplate(part, args)
	}

	cmd := exec.CommandContext(ctx, expanded[0], expanded[1:]...)
	if tool.Backend.WorkDir != "" {
		cmd.Dir = tool.Backend.WorkDir
	}
	cmd.Env = append(os.Environ(), "TOOLFS_ARGS_JSON="+string(argsJSON))
	for k, v := range tool.Backend.Env {
		cmd.Env = append(cmd.Env, k+"="+substituteTemplate(v, args))
	}
	cmd.Stdin = bytes.NewReader(argsJSON)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err = cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
			if stderr.Len() == 0 {
				stderr.WriteString(err.Error() + "\n")
			}
		}
	}
	return Result{
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		ExitCode: exitCode,
	}
}

func runHTTP(ctx context.Context, tool *config.Tool, args map[string]any) Result {
	method := strings.ToUpper(tool.Backend.Method)
	if method == "" {
		method = http.MethodPost
	}
	rawURL := substituteTemplate(tool.Backend.URL, args)

	var body io.Reader
	if method == http.MethodGet || method == http.MethodDelete {
		u, err := url.Parse(rawURL)
		if err != nil {
			return Result{Stderr: fmt.Sprintf("invalid url %q: %v\n", rawURL, err), ExitCode: 1}
		}
		q := u.Query()
		for k, v := range args {
			if !strings.Contains(tool.Backend.URL, "{{"+k+"}}") {
				q.Set(k, fmt.Sprint(v))
			}
		}
		u.RawQuery = q.Encode()
		rawURL = u.String()
	} else {
		payload, err := json.Marshal(args)
		if err != nil {
			return Result{Stderr: fmt.Sprintf("marshal body: %v\n", err), ExitCode: 1}
		}
		body = bytes.NewReader(payload)
	}

	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return Result{Stderr: fmt.Sprintf("build request: %v\n", err), ExitCode: 1}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range tool.Backend.Headers {
		req.Header.Set(k, os.ExpandEnv(v))
	}

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return Result{Stderr: fmt.Sprintf("http request failed: %v\n", err), ExitCode: 1}
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return Result{Stderr: fmt.Sprintf("read response: %v\n", err), ExitCode: 1}
	}

	out := string(respBytes)
	if !strings.HasSuffix(out, "\n") && len(out) > 0 {
		out += "\n"
	}
	if resp.StatusCode >= 400 {
		return Result{
			Stderr:   fmt.Sprintf("HTTP %d: %s", resp.StatusCode, out),
			ExitCode: 1,
		}
	}
	return Result{Stdout: out, ExitCode: 0}
}

func runBuiltin(tool *config.Tool, args map[string]any) Result {
	switch tool.Backend.Handler {
	case "echo":
		b, _ := json.MarshalIndent(args, "", "  ")
		return Result{Stdout: string(b) + "\n", ExitCode: 0}
	case "now":
		format, _ := args["format"].(string)
		if format == "" {
			format = time.RFC3339
		}
		return Result{Stdout: time.Now().Format(format) + "\n", ExitCode: 0}
	case "calc":
		op, _ := args["op"].(string)
		a, okA := toFloat(args["a"])
		b, okB := toFloat(args["b"])
		if !okA || !okB {
			return Result{Stderr: "error: a and b must be numbers\n", ExitCode: 2}
		}
		var res float64
		switch op {
		case "add":
			res = a + b
		case "sub":
			res = a - b
		case "mul":
			res = a * b
		case "div":
			if b == 0 {
				return Result{Stderr: "error: division by zero\n", ExitCode: 2}
			}
			res = a / b
		default:
			return Result{Stderr: fmt.Sprintf("error: unknown op %q (use add, sub, mul, div)\n", op), ExitCode: 2}
		}
		return Result{Stdout: fmt.Sprintf("%g\n", res), ExitCode: 0}
	default:
		return Result{Stderr: fmt.Sprintf("error: unknown builtin handler %q\n", tool.Backend.Handler), ExitCode: 1}
	}
}

func substituteTemplate(s string, args map[string]any) string {
	for k, v := range args {
		s = strings.ReplaceAll(s, "{{"+k+"}}", fmt.Sprint(v))
	}
	return s
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	default:
		return 0, false
	}
}
