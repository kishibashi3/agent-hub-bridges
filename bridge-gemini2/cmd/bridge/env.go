package main

import (
	"path/filepath"
	"strings"
)

func buildEnv(base []string, cfg *config) []string {
	out := make([]string, 0, len(base)+2)
	for _, entry := range base {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "HOME", "XDG_CONFIG_HOME", "GITHUB_PAT", "GEMINI_API_KEY", "GOOGLE_API_KEY":
			continue
		}
		out = append(out, entry)
	}
	return append(out, "HOME="+cfg.GeminiHomeDir, "XDG_CONFIG_HOME="+filepath.Join(cfg.GeminiHomeDir, ".config"))
}
