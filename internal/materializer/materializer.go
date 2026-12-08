package materializer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"toolfs/internal/config"
)

const (
	MetaFileName = ".toolfs.meta.json"
	SockFileName = ".toolfs.sock"
	IPCDirName   = ".ipc"
)

// Meta is written to the mount root so shims can locate the daemon socket and IPC dir.
type Meta struct {
	MountDir   string `json:"mount_dir"`
	SocketPath string `json:"socket_path"`
	IPCDir     string `json:"ipc_dir"`
	BinaryPath string `json:"binary_path"`
}

// Materialize creates the directory tree, READMEs, schemas, and symlink shims.
func Materialize(cfg *config.Config, mountDir, binaryPath string) (*Meta, error) {
	absMount, err := filepath.Abs(mountDir)
	if err != nil {
		return nil, fmt.Errorf("resolve mount dir: %w", err)
	}
	absBin, err := filepath.Abs(binaryPath)
	if err != nil {
		return nil, fmt.Errorf("resolve binary path: %w", err)
	}

	if err := os.MkdirAll(absMount, 0o755); err != nil {
		return nil, fmt.Errorf("create mount dir %s: %w", absMount, err)
	}

	sockPath := filepath.Join(absMount, SockFileName)
	// macOS limits Unix domain socket paths (sun_path) to 104 bytes.
	if len(sockPath) > 95 {
		sum := sha256.Sum256([]byte(absMount))
		sockPath = filepath.Join("/tmp", "toolfs-"+hex.EncodeToString(sum[:8])+".sock")
	}

	ipcDir := filepath.Join(absMount, IPCDirName)
	if err := os.MkdirAll(filepath.Join(ipcDir, "req"), 0o755); err != nil {
		return nil, fmt.Errorf("create ipc req dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(ipcDir, "res"), 0o755); err != nil {
		return nil, fmt.Errorf("create ipc res dir: %w", err)
	}

	meta := &Meta{
		MountDir:   absMount,
		SocketPath: sockPath,
		IPCDir:     ipcDir,
		BinaryPath: absBin,
	}
	metaBytes, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(absMount, MetaFileName), metaBytes, 0o644); err != nil {
		return nil, fmt.Errorf("write meta: %w", err)
	}

	// Write top-level README.md
	if err := os.WriteFile(filepath.Join(absMount, "README.md"), []byte(renderRootREADME(cfg)), 0o644); err != nil {
		return nil, fmt.Errorf("write root README: %w", err)
	}

	for _, ns := range cfg.Namespaces {
		nsDir := filepath.Join(absMount, ns.Name)
		if err := os.MkdirAll(nsDir, 0o755); err != nil {
			return nil, fmt.Errorf("create namespace dir %s: %w", nsDir, err)
		}

		if err := os.WriteFile(filepath.Join(nsDir, "README.md"), []byte(renderNamespaceREADME(ns)), 0o644); err != nil {
			return nil, fmt.Errorf("write namespace README: %w", err)
		}

		for _, t := range ns.Tools {
			// Write <tool>.schema.json
			schemaDoc := map[string]any{
				"name":         t.Name,
				"namespace":    ns.Name,
				"description":  t.Description,
				"input_schema": t.InputSchema,
			}
			schemaBytes, err := json.MarshalIndent(schemaDoc, "", "  ")
			if err != nil {
				return nil, err
			}
			schemaPath := filepath.Join(nsDir, t.Name+".schema.json")
			if err := os.WriteFile(schemaPath, schemaBytes, 0o644); err != nil {
				return nil, fmt.Errorf("write schema %s: %w", schemaPath, err)
			}

			// Create symlink shim <ns>/<tool> -> toolfs binary
			shimPath := filepath.Join(nsDir, t.Name)
			_ = os.Remove(shimPath)
			if err := os.Symlink(absBin, shimPath); err != nil {
				return nil, fmt.Errorf("create shim symlink %s -> %s: %w", shimPath, absBin, err)
			}
		}
	}

	return meta, nil
}

func renderRootREADME(cfg *config.Config) string {
	var b strings.Builder
	b.WriteString("# ToolFS\n\n")
	b.WriteString("Tools are exposed as executable files grouped by namespace.\n\n")
	b.WriteString("## Usage\n\n")
	b.WriteString("```bash\n")
	b.WriteString("# Inspect a tool's parameters\n")
	b.WriteString("./<namespace>/<tool> --help\n\n")
	b.WriteString("# Invoke with CLI flags\n")
	b.WriteString("./<namespace>/<tool> --key value\n\n")
	b.WriteString("# Or pipe JSON via stdin\n")
	b.WriteString("echo '{\"key\":\"value\"}' | ./<namespace>/<tool>\n")
	b.WriteString("```\n\n")
	b.WriteString("## Namespaces\n\n")
	for _, ns := range cfg.Namespaces {
		desc := ns.Description
		if desc == "" {
			desc = fmt.Sprintf("%d tool(s)", len(ns.Tools))
		}
		fmt.Fprintf(&b, "- `%s/` — %s\n", ns.Name, desc)
	}
	return b.String()
}

func renderNamespaceREADME(ns config.Namespace) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", ns.Name)
	if ns.Description != "" {
		b.WriteString(ns.Description + "\n\n")
	}
	b.WriteString("## Tools\n\n")
	for _, t := range ns.Tools {
		fmt.Fprintf(&b, "- `./%s` — %s (schema: `%s.schema.json`)\n", t.Name, t.Description, t.Name)
	}
	return b.String()
}
