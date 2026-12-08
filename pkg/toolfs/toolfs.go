package toolfs

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"toolfs/internal/config"
	"toolfs/internal/daemon"
	"toolfs/internal/executor"
	"toolfs/internal/materializer"
	"toolfs/internal/shim"
)

// MaybeRunShim should be called at the very beginning of main() when embedding
// toolfs in a single Go binary. If the process was invoked via a symlink inside
// a materialized toolfs directory, it runs the shim and exits immediately.
func MaybeRunShim() {
	if mountDir, ns, toolName, ok := shim.Detect(os.Args[0]); ok {
		os.Exit(shim.Run(mountDir, ns, toolName, os.Args[1:]))
	}
}

// Schema is an alias for config.InputSchema for ergonomic code-first registration.
type Schema = config.InputSchema

// Property is an alias for config.Property.
type Property = config.Property

// Func is a Go tool function registered directly in code.
// Returned values are automatically serialized as JSON to stdout (or printed raw if string).
type Func func(ctx context.Context, args map[string]any) (any, error)

// Mount lets an Agent application register tools directly in code and expose them as a filesystem.
type Mount struct {
	mountDir   string
	shimBinary string
	nsIndex    map[string]int
	cfg        *config.Config
	handlers   map[string]daemon.HandlerFunc
}

// New creates a code-first ToolFS mount.
// If shimBinary is empty, it defaults to os.Executable() (pair with toolfs.MaybeRunShim() in main).
func New(mountDir, shimBinary string) *Mount {
	return &Mount{
		mountDir:   mountDir,
		shimBinary: shimBinary,
		nsIndex:    make(map[string]int),
		cfg:        &config.Config{},
		handlers:   make(map[string]daemon.HandlerFunc),
	}
}

// Register adds a Go function as a tool under <mountDir>/<namespace>/<name>.
func (m *Mount) Register(namespace, name, description string, schema Schema, fn Func) *Mount {
	if schema.Type == "" {
		schema.Type = "object"
	}
	idx, exists := m.nsIndex[namespace]
	if !exists {
		idx = len(m.cfg.Namespaces)
		m.nsIndex[namespace] = idx
		m.cfg.Namespaces = append(m.cfg.Namespaces, config.Namespace{Name: namespace})
	}
	m.cfg.Namespaces[idx].Tools = append(m.cfg.Namespaces[idx].Tools, config.Tool{
		Name:        name,
		Description: description,
		InputSchema: schema,
		Backend:     config.Backend{Type: "builtin", Handler: "code"},
	})

	m.handlers[namespace+"/"+name] = func(ctx context.Context, args map[string]any) executor.Result {
		if args == nil {
			args = map[string]any{}
		}
		// Apply defaults and check required fields.
		for k, prop := range schema.Properties {
			if _, ok := args[k]; !ok && prop.Default != nil {
				args[k] = prop.Default
			}
		}
		var missing []string
		for _, req := range schema.Required {
			if _, ok := args[req]; !ok {
				missing = append(missing, req)
			}
		}
		if len(missing) > 0 {
			return executor.Result{
				Stderr:   fmt.Sprintf("error: missing required argument(s): %s\nRun with --help to see usage.\n", strings.Join(missing, ", ")),
				ExitCode: 2,
			}
		}

		val, err := fn(ctx, args)
		if err != nil {
			return executor.Result{Stderr: err.Error() + "\n", ExitCode: 1}
		}
		if s, ok := val.(string); ok {
			if !strings.HasSuffix(s, "\n") {
				s += "\n"
			}
			return executor.Result{Stdout: s, ExitCode: 0}
		}
		b, err := json.MarshalIndent(val, "", "  ")
		if err != nil {
			return executor.Result{Stderr: fmt.Sprintf("marshal output: %v\n", err), ExitCode: 1}
		}
		return executor.Result{Stdout: string(b) + "\n", ExitCode: 0}
	}
	return m
}

// Start materializes the directory tree and runs the embedded daemon in the background until ctx is cancelled.
func (m *Mount) Start(ctx context.Context) (<-chan error, error) {
	binPath := m.shimBinary
	if binPath == "" {
		var err error
		binPath, err = os.Executable()
		if err != nil {
			return nil, fmt.Errorf("resolve executable path: %w", err)
		}
	}
	meta, err := materializer.Materialize(m.cfg, m.mountDir, binPath)
	if err != nil {
		return nil, err
	}
	srv := daemon.New(m.cfg, meta.SocketPath, meta.IPCDir)
	for key, h := range m.handlers {
		parts := strings.SplitN(key, "/", 2)
		srv.RegisterHandler(parts[0], parts[1], h)
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ctx)
	}()
	return errCh, nil
}
