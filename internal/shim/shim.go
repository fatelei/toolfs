package shim

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"toolfs/internal/config"
	"toolfs/internal/daemon"
	"toolfs/internal/executor"
	"toolfs/internal/materializer"
)

type schemaFile struct {
	Name        string             `json:"name"`
	Namespace   string             `json:"namespace"`
	Description string             `json:"description"`
	InputSchema config.InputSchema `json:"input_schema"`
}

// Detect checks whether argv0 points to a materialized toolfs shim symlink.
// If so, it returns (mountDir, namespace, toolName, true).
func Detect(argv0 string) (string, string, string, bool) {
	absArgv0, err := filepath.Abs(argv0)
	if err != nil {
		return "", "", "", false
	}
	// Do NOT resolve symlinks on absArgv0: the symlink's location encodes <mount>/<ns>/<tool>.
	nsDir := filepath.Dir(absArgv0)
	mountDir := filepath.Dir(nsDir)
	metaPath := filepath.Join(mountDir, materializer.MetaFileName)
	if _, err := os.Stat(metaPath); err != nil {
		return "", "", "", false
	}
	return mountDir, filepath.Base(nsDir), filepath.Base(absArgv0), true
}

// Run executes the shim: parses flags/stdin, handles --help, and invokes the daemon over UDS.
func Run(mountDir, namespace, toolName string, rawArgs []string) int {
	schemaPath := filepath.Join(mountDir, namespace, toolName+".schema.json")
	sf, _ := loadSchema(schemaPath)

	for _, a := range rawArgs {
		if a == "--help" || a == "-h" {
			printHelp(namespace, toolName, sf)
			return 0
		}
	}

	args := map[string]any{}

	// 1. Read JSON from stdin if piped (non-TTY).
	if stdinBytes, err := readPipedStdin(); err == nil && len(bytes.TrimSpace(stdinBytes)) > 0 {
		if err := json.Unmarshal(stdinBytes, &args); err != nil {
			fmt.Fprintf(os.Stderr, "error: invalid JSON on stdin: %v\n", err)
			return 2
		}
	}

	// 2. Parse CLI flags (--json '{...}', --key value, --key=value, --bool-flag).
	cliArgs, err := parseFlags(rawArgs, sf)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\nRun with --help to see usage.\n", err)
		return 2
	}
	for k, v := range cliArgs {
		args[k] = v
	}

	// 3. Call daemon: try Unix Domain Socket first, automatically fall back to File IPC
	// (which works inside strict sandboxes where socket connect() is blocked).
	sockPath := filepath.Join(mountDir, materializer.SockFileName)
	ipcDir := filepath.Join(mountDir, materializer.IPCDirName)
	if metaBytes, err := os.ReadFile(filepath.Join(mountDir, materializer.MetaFileName)); err == nil {
		var meta materializer.Meta
		if json.Unmarshal(metaBytes, &meta) == nil {
			if meta.SocketPath != "" {
				sockPath = meta.SocketPath
			}
			if meta.IPCDir != "" {
				ipcDir = meta.IPCDir
			}
		}
	}

	req := daemon.InvokeRequest{
		Namespace: namespace,
		Tool:      toolName,
		Args:      args,
	}
	res, err := invokeDaemon(sockPath, req)
	if err != nil {
		var ipcErr error
		res, ipcErr = invokeFileIPC(ipcDir, req)
		if ipcErr != nil {
			fmt.Fprintf(os.Stderr, "toolfs shim error: uds=(%v), file-ipc=(%v)\n(Is `toolfs serve` running for %s?)\n", err, ipcErr, mountDir)
			return 1
		}
	}

	if res.Stdout != "" {
		_, _ = io.WriteString(os.Stdout, res.Stdout)
	}
	if res.Stderr != "" {
		_, _ = io.WriteString(os.Stderr, res.Stderr)
	}
	return res.ExitCode
}

func invokeDaemon(sockPath string, reqBody daemon.InvokeRequest) (*executor.Result, error) {
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sockPath)
			},
		},
		Timeout: 60 * time.Second,
	}

	resp, err := client.Post("http://toolfs.local/invoke", "application/json", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var res executor.Result
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return nil, fmt.Errorf("decode daemon response: %w", err)
	}
	return &res, nil
}

func invokeFileIPC(ipcDir string, reqBody daemon.InvokeRequest) (*executor.Result, error) {
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}

	reqID := fmt.Sprintf("%d-%d.json", os.Getpid(), time.Now().UnixNano())
	reqTmp := filepath.Join(ipcDir, "req", reqID+".tmp")
	reqFinal := filepath.Join(ipcDir, "req", reqID)
	resFinal := filepath.Join(ipcDir, "res", reqID)

	if err := os.WriteFile(reqTmp, payload, 0o644); err != nil {
		return nil, fmt.Errorf("write ipc request: %w", err)
	}
	if err := os.Rename(reqTmp, reqFinal); err != nil {
		_ = os.Remove(reqTmp)
		return nil, fmt.Errorf("commit ipc request: %w", err)
	}

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(resFinal)
		if err == nil {
			_ = os.Remove(resFinal)
			var res executor.Result
			if err := json.Unmarshal(data, &res); err != nil {
				return nil, fmt.Errorf("decode ipc response: %w", err)
			}
			return &res, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = os.Remove(reqFinal)
	return nil, fmt.Errorf("timeout waiting for ipc response %s", reqID)
}

func parseFlags(rawArgs []string, sf *schemaFile) (map[string]any, error) {
	out := map[string]any{}
	for i := 0; i < len(rawArgs); i++ {
		arg := rawArgs[i]
		if !strings.HasPrefix(arg, "--") {
			return nil, fmt.Errorf("unexpected positional argument %q (use --key value or stdin JSON)", arg)
		}
		trimmed := strings.TrimPrefix(arg, "--")
		var key, val string
		hasVal := false
		if eq := strings.IndexByte(trimmed, '='); eq >= 0 {
			key = trimmed[:eq]
			val = trimmed[eq+1:]
			hasVal = true
		} else {
			key = trimmed
		}

		if key == "json" {
			if !hasVal {
				if i+1 >= len(rawArgs) {
					return nil, fmt.Errorf("--json requires a JSON object argument")
				}
				i++
				val = rawArgs[i]
			}
			var parsed map[string]any
			if err := json.Unmarshal([]byte(val), &parsed); err != nil {
				return nil, fmt.Errorf("invalid --json: %w", err)
			}
			for k, v := range parsed {
				out[k] = v
			}
			continue
		}

		propType := ""
		if sf != nil {
			if prop, ok := sf.InputSchema.Properties[key]; ok {
				propType = prop.Type
			}
		}

		if !hasVal {
			if propType == "boolean" {
				out[key] = true
				continue
			}
			if i+1 < len(rawArgs) && !strings.HasPrefix(rawArgs[i+1], "--") {
				i++
				val = rawArgs[i]
				hasVal = true
			} else {
				out[key] = true
				continue
			}
		}

		coerced, err := coerceValue(val, propType)
		if err != nil {
			return nil, fmt.Errorf("argument --%s: %w", key, err)
		}
		out[key] = coerced
	}
	return out, nil
}

func coerceValue(val, propType string) (any, error) {
	switch propType {
	case "integer":
		n, err := strconv.ParseInt(val, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("expected integer, got %q", val)
		}
		return n, nil
	case "number":
		f, err := strconv.ParseFloat(val, 64)
		if err != nil {
			return nil, fmt.Errorf("expected number, got %q", val)
		}
		return f, nil
	case "boolean":
		b, err := strconv.ParseBool(val)
		if err != nil {
			return nil, fmt.Errorf("expected boolean, got %q", val)
		}
		return b, nil
	case "object", "array":
		var v any
		if err := json.Unmarshal([]byte(val), &v); err != nil {
			return nil, fmt.Errorf("expected JSON %s, got %q", propType, val)
		}
		return v, nil
	default:
		return val, nil
	}
}

func readPipedStdin() ([]byte, error) {
	info, err := os.Stdin.Stat()
	if err != nil {
		return nil, err
	}
	if (info.Mode() & os.ModeCharDevice) != 0 {
		return nil, nil
	}
	return io.ReadAll(os.Stdin)
}

func loadSchema(path string) (*schemaFile, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var sf schemaFile
	if err := json.Unmarshal(b, &sf); err != nil {
		return nil, err
	}
	return &sf, nil
}

func printHelp(namespace, toolName string, sf *schemaFile) {
	fmt.Printf("%s/%s", namespace, toolName)
	if sf != nil && sf.Description != "" {
		fmt.Printf(" — %s", sf.Description)
	}
	fmt.Printf("\n\n")
	fmt.Printf("Usage:\n  %s [--flag value ...] [--json '{...}']\n  echo '{...}' | %s\n", toolName, toolName)

	if sf == nil || len(sf.InputSchema.Properties) == 0 {
		return
	}

	reqSet := map[string]bool{}
	for _, r := range sf.InputSchema.Required {
		reqSet[r] = true
	}

	keys := make([]string, 0, len(sf.InputSchema.Properties))
	for k := range sf.InputSchema.Properties {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	fmt.Println("\nParameters:")
	for _, k := range keys {
		p := sf.InputSchema.Properties[k]
		req := ""
		if reqSet[k] {
			req = " (required)"
		}
		def := ""
		if p.Default != nil {
			def = fmt.Sprintf(" [default: %v]", p.Default)
		}
		fmt.Printf("  --%-16s <%s>%s%s  %s\n", k, p.Type, req, def, p.Description)
	}
}
