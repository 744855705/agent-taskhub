package agentcli

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

const (
	// PackageTypeServer marks a taskhub server release package.
	PackageTypeServer = "server"
	// PackageTypePlugin marks a host plugin release package.
	PackageTypePlugin = "plugin"
)

// Manifest models manifest.json shipped at the root of every release archive.
type Manifest struct {
	PackageType string         `json:"package_type"`
	Version     string         `json:"version"`
	Host        string         `json:"host,omitempty"`
	DefaultRole string         `json:"default_role,omitempty"`
	Files       []ManifestFile `json:"files,omitempty"`
	MCPConfig   *MCPConfig     `json:"mcp_config,omitempty"`
}

// ManifestFile describes one packaged file or directory. It accepts either a
// plain string (source == target) or an object with source/target/host/role keys.
type ManifestFile struct {
	Source     string `json:"source,omitempty"`
	Target     string `json:"target,omitempty"`
	Host       string `json:"host,omitempty"`
	Role       string `json:"role,omitempty"`
	Executable bool   `json:"executable,omitempty"`
}

// UnmarshalJSON accepts both "plugin/file.js" and {"source":...,"target":...}.
func (f *ManifestFile) UnmarshalJSON(data []byte) error {
	var single string
	if err := json.Unmarshal(data, &single); err == nil {
		f.Source = single
		f.Target = single
		f.Host = ""
		return nil
	}
	type alias ManifestFile
	var object alias
	if err := json.Unmarshal(data, &object); err != nil {
		return fmt.Errorf("agentcli: manifest files entry must be a string or an object: %w", err)
	}
	*f = ManifestFile(object)
	return nil
}

// MCPConfig declares the host MCP server entry shipped by a plugin package. It
// accepts either {"config_path":...,"format":...,"server_name":...,"entry":{...}}
// or a bare entry object.
type MCPConfig struct {
	ConfigPath string         `json:"config_path,omitempty"`
	Format     string         `json:"format,omitempty"`
	ServerName string         `json:"server_name,omitempty"`
	Entry      map[string]any `json:"entry,omitempty"`
}

// UnmarshalJSON accepts both the wrapped form and a bare MCP server entry.
func (c *MCPConfig) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("agentcli: manifest mcp_config must be an object: %w", err)
	}
	_, hasName := raw["server_name"]
	_, hasEntry := raw["entry"]
	_, hasConfigPath := raw["config_path"]
	_, hasFormat := raw["format"]
	if hasName || hasEntry || hasConfigPath || hasFormat {
		type alias MCPConfig
		var wrapped alias
		if err := json.Unmarshal(data, &wrapped); err != nil {
			return fmt.Errorf("agentcli: parse manifest mcp_config: %w", err)
		}
		*c = MCPConfig(wrapped)
		return nil
	}
	entry := make(map[string]any, len(raw))
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.UseNumber()
	if err := decoder.Decode(&entry); err != nil {
		return fmt.Errorf("agentcli: parse manifest mcp_config entry: %w", err)
	}
	*c = MCPConfig{Entry: entry}
	return nil
}

// ParseManifest parses and validates a manifest.json document.
func ParseManifest(data []byte) (*Manifest, error) {
	var manifest Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidManifest, err)
	}
	if err := normalizeAndValidateManifest(&manifest); err != nil {
		return nil, err
	}
	return &manifest, nil
}

// LoadManifest reads and validates a manifest.json file.
func LoadManifest(path string) (*Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w: read %q: %v", ErrInvalidManifest, path, err)
	}
	return ParseManifest(data)
}

func normalizeAndValidateManifest(manifest *Manifest) error {
	manifest.PackageType = strings.ToLower(strings.TrimSpace(manifest.PackageType))
	manifest.Version = strings.TrimSpace(manifest.Version)
	manifest.Host = strings.ToLower(strings.TrimSpace(manifest.Host))
	if manifest.DefaultRole != "" {
		role, err := normalizeRole(manifest.DefaultRole)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidManifest, err)
		}
		manifest.DefaultRole = role
	}
	switch manifest.PackageType {
	case PackageTypeServer:
	case PackageTypePlugin:
		if err := validateID("host", manifest.Host); err != nil {
			return fmt.Errorf("%w: plugin manifest requires a valid host: %v", ErrInvalidManifest, err)
		}
	default:
		return fmt.Errorf("%w: package_type %q must be %q or %q", ErrInvalidManifest, manifest.PackageType, PackageTypeServer, PackageTypePlugin)
	}
	if _, err := parseVersion(manifest.Version); err != nil {
		return fmt.Errorf("%w: version %q is invalid", ErrInvalidManifest, manifest.Version)
	}
	for i := range manifest.Files {
		file := &manifest.Files[i]
		file.Source = strings.TrimSpace(file.Source)
		file.Target = strings.TrimSpace(file.Target)
		file.Host = strings.ToLower(strings.TrimSpace(file.Host))
		if file.Source == "" && file.Target == "" {
			return fmt.Errorf("%w: files[%d] has neither source nor target", ErrInvalidManifest, i)
		}
		if file.Source != "" {
			if err := validateRelativePackagePath("source", file.Source); err != nil {
				return fmt.Errorf("%w: files[%d]: %v", ErrInvalidManifest, i, err)
			}
		}
		if file.Target != "" {
			if err := validateTargetPackagePath("target", file.Target); err != nil {
				return fmt.Errorf("%w: files[%d]: %v", ErrInvalidManifest, i, err)
			}
		}
		if file.Host != "" {
			if err := validateID("file host", file.Host); err != nil {
				return fmt.Errorf("%w: files[%d]: %v", ErrInvalidManifest, i, err)
			}
		}
		if file.Role != "" {
			role, err := normalizeRole(file.Role)
			if err != nil {
				return fmt.Errorf("%w: files[%d]: %v", ErrInvalidManifest, i, err)
			}
			file.Role = role
		}
	}
	if manifest.MCPConfig != nil {
		manifest.MCPConfig.ConfigPath = strings.TrimSpace(manifest.MCPConfig.ConfigPath)
		if manifest.MCPConfig.ConfigPath != "" {
			if err := validateTargetPackagePath("mcp_config.config_path", manifest.MCPConfig.ConfigPath); err != nil {
				return fmt.Errorf("%w: %v", ErrInvalidManifest, err)
			}
		}
		manifest.MCPConfig.Format = strings.ToLower(strings.TrimSpace(manifest.MCPConfig.Format))
		if manifest.MCPConfig.Format == "" {
			manifest.MCPConfig.Format = "json"
		}
		switch manifest.MCPConfig.Format {
		case "json", "toml", "yaml":
		default:
			return fmt.Errorf("%w: mcp_config.format %q must be json, toml, or yaml", ErrInvalidManifest, manifest.MCPConfig.Format)
		}
		manifest.MCPConfig.ServerName = strings.TrimSpace(manifest.MCPConfig.ServerName)
		if manifest.MCPConfig.ServerName == "" {
			manifest.MCPConfig.ServerName = "taskhub"
		}
		if len(manifest.MCPConfig.Entry) == 0 {
			return fmt.Errorf("%w: mcp_config.entry must not be empty", ErrInvalidManifest)
		}
	}
	return nil
}

// validateTargetPackagePath allows either a package-relative path or a
// home-relative path starting with "~/" (used to target real host plugin/skill
// directories such as "~/.gemini/config/plugins/plan-and-verify").
func validateTargetPackagePath(kind, value string) error {
	trimmed := strings.TrimSpace(value)
	normalized := strings.ReplaceAll(trimmed, `\`, "/")
	if strings.HasPrefix(normalized, "~/") {
		rest := strings.TrimPrefix(normalized, "~/")
		return validateRelativePackagePath(kind, rest)
	}
	return validateRelativePackagePath(kind, value)
}

func validateRelativePackagePath(kind, value string) error {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return fmt.Errorf("%w: %s path is empty", ErrInvalidManifest, kind)
	}
	if strings.HasPrefix(trimmed, "-") {
		return fmt.Errorf("%w: %s path %q must not start with '-'", ErrInvalidManifest, kind, value)
	}
	normalized := strings.ReplaceAll(trimmed, `\`, "/")
	if strings.HasPrefix(normalized, "/") || isWindowsDrivePath(normalized) || strings.Contains(normalized, ":") {
		return fmt.Errorf("%w: %s path %q must stay relative", ErrInvalidManifest, kind, value)
	}
	for _, segment := range strings.Split(normalized, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return fmt.Errorf("%w: %s path %q contains an unsafe segment", ErrInvalidManifest, kind, value)
		}
	}
	return nil
}
