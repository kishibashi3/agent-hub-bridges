package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const agentHubMCPServer = "agent-hub"

func settingsJSON(cfg *config, existing []byte) ([]byte, error) {
	document := make(map[string]json.RawMessage)
	if len(bytes.TrimSpace(existing)) != 0 {
		if err := json.Unmarshal(existing, &document); err != nil || document == nil {
			return nil, fmt.Errorf("invalid agy MCP configuration")
		}
	}
	servers := make(map[string]json.RawMessage)
	if raw := document["mcpServers"]; raw != nil {
		if err := json.Unmarshal(raw, &servers); err != nil || servers == nil {
			return nil, fmt.Errorf("invalid agy mcpServers configuration")
		}
	}
	headers := map[string]string{
		"Authorization":    "Bearer " + cfg.GitHubPAT,
		"X-Participant-Id": cfg.User,
	}
	if cfg.Tenant != "" {
		headers["X-Tenant-Id"] = cfg.Tenant
	}
	entry, err := json.Marshal(map[string]any{
		"serverUrl": cfg.AgentHubURL,
		"headers":   headers,
	})
	if err != nil {
		return nil, err
	}
	servers[agentHubMCPServer] = entry
	document["mcpServers"], err = json.Marshal(servers)
	if err != nil {
		return nil, err
	}
	return json.MarshalIndent(document, "", "  ")
}

// agy 1.5.30 used literal headers in the authenticated probe. Keep them in a
// private, seat-specific file and exclude the PAT from the process environment.
func writeSettings(cfg *config) error {
	dir := filepath.Join(cfg.GeminiHomeDir, ".gemini", "config")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create agy config directory: %w", err)
	}
	path := filepath.Join(dir, "mcp_config.json")
	existing, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	data, err := settingsJSON(cfg, existing)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".mcp-config-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(append(data, '\n'))
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), path)
}
