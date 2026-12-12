package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
)

const (
	envParticipantID = "GEMINI_BRIDGE_PARTICIPANT_ID"
	envTenantID      = "GEMINI_BRIDGE_TENANT_ID"

	agentHubMCPServer = "agent-hub"
)

// settingsJSON は <seat HOME>/.gemini/settings.json の中身を組む。実値 (PAT・API key) は書かず、
// header は環境変数の参照 (${VAR}) にして、起動する subprocess の env で解決させる。
//
// 注: header の ${VAR} 展開と、環境変数の redaction の形は gemini-cli 0.73.0 のソース読みで、
// 実接続は未検証 (M0 の結果)。PR 2 の動作確認で実測して直す。
func settingsJSON(cfg *config) ([]byte, error) {
	headers := map[string]string{
		"Authorization":    "Bearer ${GITHUB_PAT}",
		"X-Participant-Id": "${" + envParticipantID + "}",
	}
	if cfg.Tenant != "" {
		headers["X-Tenant-Id"] = "${" + envTenantID + "}"
	}
	doc := map[string]any{
		"security": map[string]any{
			"auth": map[string]any{"selectedType": cfg.Auth.selectedType()},
			// shell tool に実値の鍵を渡さない。
			"environmentVariableRedaction": map[string]any{
				"enabled": true,
				"blocked": []string{"GITHUB_PAT", "GEMINI_API_KEY"},
			},
		},
		"mcpServers": map[string]any{
			agentHubMCPServer: map[string]any{
				"httpUrl": cfg.AgentHubURL,
				"headers": headers,
				"trust":   true,
			},
		},
	}
	return json.MarshalIndent(doc, "", "  ")
}

// writeSettings は認証方式を含む settings.json を起動のたびに書き直す (方式の変更を反映するため)。
func writeSettings(cfg *config) error {
	dir := filepath.Join(cfg.GeminiHomeDir, ".gemini")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %q: %w", dir, err)
	}
	b, err := settingsJSON(cfg)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, append(b, '\n'), 0o600); err != nil {
		return fmt.Errorf("write %q: %w", path, err)
	}
	return nil
}

// syncLoginCreds はホストの ~/.gemini/oauth_creds.json を席の HOME へコピーする (login のとき、起動前に毎回)。
// gemini-cli は更新を rename で行うため symlink は使えない (M0、#572)。
func syncLoginCreds(hostHome, seatHome string) error {
	src := filepath.Join(hostHome, ".gemini", "oauth_creds.json")
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("%s not found — run `gemini` on the host and log in first: %w", src, err)
	}
	defer in.Close()
	dstDir := filepath.Join(seatHome, ".gemini")
	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dstDir, ".oauth_creds.sync.*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := io.Copy(tmp, in); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dstDir, "oauth_creds.json")); err != nil {
		return err
	}
	slog.Debug("synced oauth_creds.json", "dst", dstDir)
	return nil
}
