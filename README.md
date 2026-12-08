# toolfs

Expose arbitrary tools (Go functions, Python/TS handlers, shell commands, HTTP APIs) as a filesystem using **Daemon + Symlink Shim** — no FUSE, no kernel extensions, works on macOS, Linux, and strict sandboxes.

Agents discover tools lazily via `ls` / `cat` / `--help` instead of loading all tool JSON schemas into the LLM context window.

---

## Architecture

- **Single multi-call binary (`toolfs`)**:
  - `toolfs serve` starts a local daemon listening on both a **Unix Domain Socket** (`.toolfs.sock`) and a **File IPC queue** (`.toolfs/.ipc/{req,res}/`) and materializes the tool directory tree.
  - Each tool is materialized as a symlink `.toolfs/<namespace>/<tool> -> /path/to/toolfs`.
  - When invoked through the symlink, `toolfs` enters **shim mode**: reads `argv[0]` to identify `<namespace>/<tool>`, parses `--help`, `--key value`, `--json`, or `stdin` JSON, and forwards the call to the daemon.
  - **Sandbox-friendly fallback**: If a strict sandbox blocks Unix socket `connect()`, the shim automatically falls back to File IPC (atomic file write/rename in `.toolfs/.ipc/`).

```text
.toolfs/
├── .toolfs.meta.json
├── .toolfs.sock
├── .ipc/
│   ├── req/
│   └── res/
├── README.md
├── demo/
│   ├── README.md
│   ├── calc -> /path/to/bin/toolfs
│   ├── calc.schema.json
│   ├── echo -> /path/to/bin/toolfs
│   └── echo.schema.json
└── sys/
    ├── README.md
    ├── wordcount -> /path/to/bin/toolfs
    └── wordcount.schema.json
```

---

## Quick Start (CLI / Config)

```bash
# Build
go build -o bin/toolfs ./cmd/toolfs

# Start daemon and materialize .toolfs/
./bin/toolfs serve --config examples/tools.json --mount .toolfs
```

In another terminal (or from an AI agent):

```bash
# Discover namespaces & tools
cat .toolfs/README.md
cat .toolfs/demo/README.md

# Inspect a tool's parameters (reads local .schema.json, zero daemon latency)
.toolfs/demo/calc --help

# Invoke with CLI flags
.toolfs/demo/calc --op mul --a 6 --b 7

# Invoke with stdin JSON & pipe to jq
echo '{"message":"hello toolfs","count":3}' | .toolfs/demo/echo | jq .message

# Structured JSON output
.toolfs/sys/wordcount --text "hello world from toolfs"
# {"lines":0,"words":4,"bytes":23}
```

---

## Using `toolfs` from Code

### 1. Go (Embedded Single-Binary SDK)

See the complete runnable example in [examples/go-agent/main.go](examples/go-agent/main.go):

```bash
go build -o bin/go-agent ./examples/go-agent

# Real LLM Agent loop (only `bash` is in context; zero CRM tool schemas in prompt!)
OPENAI_API_KEY=sk-... ./bin/go-agent --prompt "Look up user u_42 and calculate their total order amount."
# Also works with any OpenAI-compatible endpoint via OPENAI_BASE_URL and OPENAI_MODEL

# Offline simulation (no API key needed)
./bin/go-agent

# Or keep .toolfs-example/ mounted for interactive testing
./bin/go-agent --serve
```

Import `toolfs/pkg/toolfs` directly. Call `toolfs.MaybeRunShim()` on the first line of `main()` so your own Agent binary acts as both the embedded daemon and the symlink shim — **no separate `bin/toolfs` binary required**:

```go
package main

import (
    "context"
    "toolfs/pkg/toolfs"
)

func main() {
    // Intercepts invocations coming from .toolfs/<ns>/<tool> symlinks and exits.
    toolfs.MaybeRunShim()

    ctx, cancel := context.WithCancel(context.Background())
    defer cancel()

    // Empty shimBinary defaults to os.Executable() (this binary itself).
    m := toolfs.New(".toolfs", "")
    m.Register("crm", "get_user", "Look up a user by ID", toolfs.Schema{
        Properties: map[string]toolfs.Property{
            "id": {Type: "string", Description: "User ID"},
        },
        Required: []string{"id"},
    }, func(ctx context.Context, args map[string]any) (any, error) {
        return map[string]any{"id": args["id"], "name": "Alice"}, nil
    })

    if _, err := m.Start(ctx); err != nil {
        panic(err)
    }

    // Run your agent loop here; tell the LLM tools live in .toolfs/
}
```

### 2. Other Languages (Python / TypeScript / Rust)

There are three clean ways to integrate non-Go agents:

1. **In-process thin SDK + reuse `bin/toolfs` as Shim (Recommended)**
   Because the File IPC protocol is just JSON files in `.toolfs/.ipc/{req,res}/`, a ~50-line Python/TS wrapper can register in-process functions, materialize `README.md` + `*.schema.json` + symlinks to `bin/toolfs`, and poll `.ipc/req/`.
   - Tool functions keep direct access to in-process DB pools, auth clients, and memory state.
   - Every tool invocation launches the native Go `bin/toolfs` shim (~5 ms) instead of cold-starting Python/Node.

   Minimal Python File-IPC worker loop example:
   ```python
   import json, os, time
   from pathlib import Path

   HANDLERS = {
       "crm/get_user": lambda args: {"id": args["id"], "name": "Alice"},
   }

   def serve_file_ipc(ipc_dir: Path):
       req_dir, res_dir = ipc_dir / "req", ipc_dir / "res"
       while True:
           for p in req_dir.glob("*.json"):
               req = json.loads(p.read_text())
               p.unlink(missing_ok=True)
               key = f"{req['namespace']}/{req['tool']}"
               try:
                   out = HANDLERS[key](req.get("args", {}))
                   res = {"stdout": json.dumps(out) + "\n", "stderr": "", "exit_code": 0}
               except Exception as e:
                   res = {"stdout": "", "stderr": f"{e}\n", "exit_code": 1}
               tmp = res_dir / (p.name + ".tmp")
               tmp.write_text(json.dumps(res))
               os.replace(tmp, res_dir / p.name)
           time.sleep(0.01)
   ```

2. **HTTP Callback (`backend.type = "http"`)**
   Run `toolfs serve` alongside an existing FastAPI / Express service and point each tool in `tools.json` to `http://127.0.0.1:8000/tools/<name>`.

3. **MCP Bridge**
   Wrap existing MCP servers (FastMCP / TS MCP SDK) by syncing `tools/list` into `.toolfs/` and forwarding calls to `tools/call`.

---

## Trade-offs: Token Savings vs. Execution Latency

### How many tokens does it save?

A typical native Function Calling JSON schema costs **~150–300 tokens per tool**, and is re-sent on **every turn** of the conversation:

| Tool Count | Native Function Calling (per turn) | `toolfs` Fixed Prompt | `toolfs` On-Demand (`README` + `--help` for 2–3 used tools) | Schema Token Savings |
| :--- | :--- | :--- | :--- | :--- |
| **10 tools** | ~2,000 tokens | ~150 tokens | ~300 tokens | **~75–80%** |
| **50 tools** | ~10,000 tokens | ~150 tokens | ~300 tokens | **~95%** |
| **100 tools** | ~20,000+ tokens | ~150 tokens | ~300 tokens | **~98%** |

In addition, because tools run in a shell, agents can pipe large outputs through `jq`, `grep`, or `head` before returning them to the LLM — often saving **80%–99% of tool-output tokens** as well.

### How much slower is execution?

1. **Local Shim + IPC overhead (negligible)**:
   - **Unix Domain Socket**: **~3–8 ms** per call (Go binary startup + local socket round-trip).
   - **File IPC fallback (strict sandbox)**: **~10–25 ms** per call (10 ms poll interval).
   - Compared to LLM inference (1–5+ seconds per turn), local IPC overhead is effectively invisible.

2. **Extra LLM discovery turns (the real cost)**:
   - **First time** using an unseen tool in a session: **+1 to 2 extra LLM turns** (`ls` / `cat README.md` + `--help`), typically adding **~2–6 seconds** one-time.
   - **Subsequent calls** to the same tool in the same session: **0 extra turns**.

**Rule of thumb**: Keep your **3–5 highest-frequency core tools** in native Function Calling for zero-turn latency, and move the remaining **20–200+ long-tail tools** into `toolfs`.

---

## Run Tests

```bash
go test -v ./...
```
