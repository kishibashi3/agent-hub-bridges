package main

import "strings"

// buildEnv は subprocess に渡す env を組む。HOME を席の HOME に差し替え、identity 変数と
// GITHUB_PAT (settings.json の header が参照する) を入れる。api-key のときは GEMINI_API_KEY も入れる。
// login のときは、親 env の GEMINI_API_KEY が認証方式を乱さないよう取り除く。
func buildEnv(base []string, cfg *config) []string {
	overrides := map[string]string{
		"HOME":           cfg.GeminiHomeDir,
		envParticipantID: cfg.User,
		"GITHUB_PAT":     cfg.GitHubPAT,
	}
	if cfg.Tenant != "" {
		overrides[envTenantID] = cfg.Tenant
	}
	drop := map[string]bool{}
	if cfg.Auth == authAPIKey {
		overrides["GEMINI_API_KEY"] = cfg.APIKey
	} else {
		drop["GEMINI_API_KEY"] = true
	}
	if cfg.Tenant == "" {
		drop[envTenantID] = true
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if _, ok := overrides[k]; ok || drop[k] {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}
