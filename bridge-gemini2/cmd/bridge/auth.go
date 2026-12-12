package main

import (
	"fmt"
	"os"
	"strings"
)

// authMode は Gemini CLI の認証方式 (issue #572 M2)。
type authMode string

const (
	// authLogin は Google ログイン (oauth_creds.json)。席の HOME へ起動前にホストから同期する。
	authLogin authMode = "login"
	// authAPIKey は Gemini API key。--gemini-api-key-file のファイルから読み、GEMINI_API_KEY で渡す。
	authAPIKey authMode = "api-key"
)

func parseAuthMode(s string) (authMode, error) {
	switch authMode(s) {
	case authLogin, authAPIKey:
		return authMode(s), nil
	}
	return "", fmt.Errorf("--gemini-auth must be login|api-key, got %q", s)
}

// selectedType は settings.json の security.auth.selectedType の値。
// (名前は gemini-cli 0.73.0 のソース読みによる。実測は PR 2 の動作確認で行う。)
func (m authMode) selectedType() string {
	if m == authAPIKey {
		return "gemini-api-key"
	}
	return "oauth-personal"
}

// readAPIKeyFile は API key のファイルを読む。他者が読める mode (group/other に権限あり) は拒否する。
func readAPIKeyFile(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("--gemini-auth=api-key needs --gemini-api-key-file")
	}
	if !strings.HasPrefix(path, "/") {
		return "", fmt.Errorf("--gemini-api-key-file must be an absolute path, got %q", path)
	}
	fi, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("--gemini-api-key-file %q: %w", path, err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("--gemini-api-key-file %q has mode %o; use 0600", path, fi.Mode().Perm())
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read --gemini-api-key-file: %w", err)
	}
	key := strings.TrimSpace(string(b))
	if key == "" {
		return "", fmt.Errorf("--gemini-api-key-file %q is empty", path)
	}
	return key, nil
}
