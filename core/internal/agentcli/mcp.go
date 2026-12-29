package agentcli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// SafeMergeJSONMCPConfig merges entry into the mcpServers[serverName] slot of a
// host JSON config. Every other mcpServers entry and every other top-level key
// is preserved. A malformed config file is never overwritten.
func SafeMergeJSONMCPConfig(configPath, serverName string, entry map[string]any) error {
	configPath = strings.TrimSpace(configPath)
	if configPath == "" {
		return fmt.Errorf("%w: config path is empty", ErrInvalidMCPConfig)
	}
	serverName = strings.TrimSpace(serverName)
	if serverName == "" {
		return fmt.Errorf("%w: server name is empty", ErrInvalidMCPConfig)
	}
	if entry == nil {
		return fmt.Errorf("%w: entry is nil", ErrInvalidMCPConfig)
	}
	abs, err := filepath.Abs(configPath)
	if err != nil {
		return fmt.Errorf("%w: resolve %q: %v", ErrInvalidMCPConfig, configPath, err)
	}
	abs = filepath.Clean(abs)

	existed := true
	perm := os.FileMode(0o600)
	existingBytes, err := os.ReadFile(abs)
	if err != nil {
		if os.IsNotExist(err) {
			existed = false
			existingBytes = nil
		} else {
			return fmt.Errorf("agentcli: read MCP config %q: %v", abs, err)
		}
	}
	if existed {
		info, statErr := os.Stat(abs)
		if statErr != nil {
			return fmt.Errorf("agentcli: stat MCP config %q: %v", abs, statErr)
		}
		if info.IsDir() {
			return fmt.Errorf("%w: %q is a directory", ErrInvalidMCPConfig, abs)
		}
		if mode := info.Mode().Perm(); mode != 0 {
			perm = mode
		}
	}

	document := map[string]any{}
	if len(bytes.TrimSpace(existingBytes)) > 0 {
		decoder := json.NewDecoder(bytes.NewReader(existingBytes))
		decoder.UseNumber()
		if err := decoder.Decode(&document); err != nil {
			return fmt.Errorf("%w: parse %q: %v", ErrInvalidMCPConfig, abs, err)
		}
		if document == nil {
			return fmt.Errorf("%w: %q is not a JSON object", ErrInvalidMCPConfig, abs)
		}
		var trailing any
		if err := decoder.Decode(&trailing); err != io.EOF {
			return fmt.Errorf("%w: %q contains trailing data after the JSON object", ErrInvalidMCPConfig, abs)
		}
	}

	servers := map[string]any{}
	if raw, ok := document["mcpServers"]; ok && raw != nil {
		typed, isObject := raw.(map[string]any)
		if !isObject {
			return fmt.Errorf("%w: mcpServers in %q must be a JSON object", ErrInvalidMCPConfig, abs)
		}
		servers = typed
	}

	entryBytes, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("%w: encode mcp server entry: %v", ErrInvalidMCPConfig, err)
	}
	normalizedEntry, err := decodeJSONObject(entryBytes)
	if err != nil {
		return fmt.Errorf("%w: encode mcp server entry: %v", ErrInvalidMCPConfig, err)
	}
	servers[serverName] = normalizedEntry
	document["mcpServers"] = servers

	newBytes, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return fmt.Errorf("%w: encode MCP config: %v", ErrInvalidMCPConfig, err)
	}
	newBytes = append(newBytes, '\n')
	if existed && bytes.Equal(existingBytes, newBytes) {
		return nil
	}
	if err := writeFileAtomic(abs, newBytes, perm); err != nil {
		return err
	}
	return nil
}

func decodeJSONObject(data []byte) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var object map[string]any
	if err := decoder.Decode(&object); err != nil {
		return nil, err
	}
	if object == nil {
		return nil, fmt.Errorf("value is not a JSON object")
	}
	return object, nil
}
