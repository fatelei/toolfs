package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"toolfs/internal/config"
	"toolfs/internal/executor"
)

// HandlerFunc is an in-process Go tool handler registered via code.
type HandlerFunc func(ctx context.Context, args map[string]any) executor.Result

// InvokeRequest is sent from a shim to the daemon over UDS or file IPC.
type InvokeRequest struct {
	Namespace string         `json:"namespace"`
	Tool      string         `json:"tool"`
	Args      map[string]any `json:"args"`
}

// Server serves tool invocations over a Unix Domain Socket and/or File IPC.
type Server struct {
	cfg      *config.Config
	sockPath string
	ipcDir   string
	httpSrv  *http.Server

	mu       sync.RWMutex
	handlers map[string]HandlerFunc
}

// New creates a new daemon Server.
func New(cfg *config.Config, sockPath, ipcDir string) *Server {
	s := &Server{
		cfg:      cfg,
		sockPath: sockPath,
		ipcDir:   ipcDir,
		handlers: make(map[string]HandlerFunc),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/tools", s.handleTools)
	mux.HandleFunc("/invoke", s.handleInvoke)

	s.httpSrv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	return s
}

// RegisterHandler binds an in-process Go function to <namespace>/<tool>.
func (s *Server) RegisterHandler(namespace, tool string, fn HandlerFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handlers[namespace+"/"+tool] = fn
}

// Serve starts both the Unix Domain Socket server (if permitted) and the File IPC loop.
func (s *Server) Serve(ctx context.Context) error {
	var wg sync.WaitGroup
	errCh := make(chan error, 2)

	// 1. Start File IPC watcher (works even inside strict sandboxes with no socket access).
	if s.ipcDir != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.serveFileIPC(ctx)
		}()
	}

	// 2. Start Unix Domain Socket listener (best-effort if File IPC is available).
	var ln net.Listener
	if s.sockPath != "" {
		_ = os.Remove(s.sockPath)
		var err error
		ln, err = net.Listen("unix", s.sockPath)
		if err != nil {
			if s.ipcDir == "" {
				return fmt.Errorf("listen unix %s: %w", s.sockPath, err)
			}
			// Fallback to File IPC only.
		} else {
			defer func() {
				_ = ln.Close()
				_ = os.Remove(s.sockPath)
			}()
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := s.httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
					errCh <- err
				}
			}()
		}
	}

	select {
	case <-ctx.Done():
		if ln != nil {
			shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = s.httpSrv.Shutdown(shutCtx)
		}
		wg.Wait()
		return nil
	case err := <-errCh:
		return err
	}
}

func (s *Server) serveFileIPC(ctx context.Context) {
	reqDir := filepath.Join(s.ipcDir, "req")
	resDir := filepath.Join(s.ipcDir, "res")
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			entries, err := os.ReadDir(reqDir)
			if err != nil {
				continue
			}
			for _, e := range entries {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
					continue
				}
				reqPath := filepath.Join(reqDir, e.Name())
				data, err := os.ReadFile(reqPath)
				if err != nil {
					continue
				}
				// Claim request by removing it before executing.
				if err := os.Remove(reqPath); err != nil {
					continue
				}
				go s.processFileRequest(ctx, resDir, e.Name(), data)
			}
		}
	}
}

func (s *Server) processFileRequest(ctx context.Context, resDir, fileName string, data []byte) {
	var req InvokeRequest
	var res executor.Result
	if err := json.Unmarshal(data, &req); err != nil {
		res = executor.Result{
			Stderr:   fmt.Sprintf("invalid request json: %v\n", err),
			ExitCode: 2,
		}
	} else {
		res = s.execute(ctx, req)
	}

	outBytes, _ := json.Marshal(res)
	tmpPath := filepath.Join(resDir, fileName+".tmp")
	finalPath := filepath.Join(resDir, fileName)
	if err := os.WriteFile(tmpPath, outBytes, 0o644); err == nil {
		_ = os.Rename(tmpPath, finalPath)
	}
}

func (s *Server) execute(ctx context.Context, req InvokeRequest) executor.Result {
	s.mu.RLock()
	fn, hasHandler := s.handlers[req.Namespace+"/"+req.Tool]
	s.mu.RUnlock()

	if hasHandler {
		return fn(ctx, req.Args)
	}

	tool, ok := s.cfg.FindTool(req.Namespace, req.Tool)
	if !ok {
		return executor.Result{
			Stderr:   fmt.Sprintf("tool %s/%s not found\n", req.Namespace, req.Tool),
			ExitCode: 127,
		}
	}
	return executor.Run(ctx, tool, req.Args)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleTools(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.cfg)
}

func (s *Server) handleInvoke(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, executor.Result{
			Stderr:   "method not allowed\n",
			ExitCode: 1,
		})
		return
	}

	var req InvokeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, executor.Result{
			Stderr:   fmt.Sprintf("invalid request json: %v\n", err),
			ExitCode: 2,
		})
		return
	}

	res := s.execute(r.Context(), req)
	writeJSON(w, http.StatusOK, res)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
