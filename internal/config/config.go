package config

import (
	"encoding/json"
	"fmt"
	"os"
)

// Config is the root configuration for toolfs.
type Config struct {
	Namespaces []Namespace `json:"namespaces"`
}

// Namespace groups related tools into a subdirectory under the mount point.
type Namespace struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Tools       []Tool `json:"tools"`
}

// Tool defines a single callable tool exposed as an executable shim.
type Tool struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	InputSchema InputSchema `json:"input_schema"`
	Backend     Backend     `json:"backend"`
}

// InputSchema is a JSON Schema (object) describing the tool's parameters.
type InputSchema struct {
	Type       string              `json:"type"`
	Properties map[string]Property `json:"properties,omitempty"`
	Required   []string            `json:"required,omitempty"`
}

// Property describes a single parameter in InputSchema.
type Property struct {
	Type        string `json:"type"`
	Description string `json:"description,omitempty"`
	Default     any    `json:"default,omitempty"`
}

// Backend defines how the daemon executes the tool.
// Supported types: "exec", "http", "builtin".
type Backend struct {
	Type string `json:"type"`

	// For "exec":
	Command []string          `json:"command,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	WorkDir string            `json:"work_dir,omitempty"`

	// For "http":
	Method  string            `json:"method,omitempty"`
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`

	// For "builtin":
	Handler string `json:"handler,omitempty"`
}

// Load reads and validates a JSON config file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// Validate checks basic structural invariants.
func (c *Config) Validate() error {
	if len(c.Namespaces) == 0 {
		return fmt.Errorf("config must define at least one namespace")
	}
	nsSeen := make(map[string]bool)
	for _, ns := range c.Namespaces {
		if ns.Name == "" {
			return fmt.Errorf("namespace name cannot be empty")
		}
		if nsSeen[ns.Name] {
			return fmt.Errorf("duplicate namespace %q", ns.Name)
		}
		nsSeen[ns.Name] = true
		toolSeen := make(map[string]bool)
		for _, t := range ns.Tools {
			if t.Name == "" {
				return fmt.Errorf("tool name cannot be empty in namespace %q", ns.Name)
			}
			if toolSeen[t.Name] {
				return fmt.Errorf("duplicate tool %q in namespace %q", t.Name, ns.Name)
			}
			toolSeen[t.Name] = true
			switch t.Backend.Type {
			case "exec":
				if len(t.Backend.Command) == 0 {
					return fmt.Errorf("tool %s/%s: exec backend requires command", ns.Name, t.Name)
				}
			case "http":
				if t.Backend.URL == "" {
					return fmt.Errorf("tool %s/%s: http backend requires url", ns.Name, t.Name)
				}
			case "builtin":
				if t.Backend.Handler == "" {
					return fmt.Errorf("tool %s/%s: builtin backend requires handler", ns.Name, t.Name)
				}
			default:
				return fmt.Errorf("tool %s/%s: unsupported backend type %q", ns.Name, t.Name, t.Backend.Type)
			}
		}
	}
	return nil
}

// FindTool looks up a tool by namespace and name.
func (c *Config) FindTool(namespace, name string) (*Tool, bool) {
	for i := range c.Namespaces {
		if c.Namespaces[i].Name != namespace {
			continue
		}
		for j := range c.Namespaces[i].Tools {
			if c.Namespaces[i].Tools[j].Name == name {
				return &c.Namespaces[i].Tools[j], true
			}
		}
	}
	return nil, false
}
