// bridge-gemini2: Go ネイティブ bridge for Gemini CLI (bridges#572 M2)。
//
// PR 1 (骨組み): フラグ・設定・席の HOME の準備 (settings.json の生成、認証の同期)・env の組み立て。
// runner・worker・delivery は後続の PR で入れる (PR 2 以降)。
//
// 環境変数:
//
//	AGENT_HUB_URL     required  agent-hub MCP endpoint
//	GITHUB_PAT        required  GitHub PAT (hub 接続の Bearer)
//	AGENT_HUB_TENANT  optional  tenant (--tenant が優先)
//	GEMINI_HOME_DIR   optional  席の HOME (省略 = ~/.agent-hub/gemini-home/<stateKey>)
//	AGENT_HUB_MODEL   optional  model (--model が優先)
package main

import (
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/kishibashi3/agent-hub-sdk/go/bridge"
)

// version はビルド時に ldflags で inject する。
var version = "dev"

type config struct {
	User          string
	Tenant        string
	AgentHubURL   string
	GitHubPAT     string
	Workdir       string
	Model         string
	LogLevel      string
	Auth          authMode
	APIKey        string // Auth == authAPIKey のときだけ。ログに出さない
	GeminiHomeDir string // 席の HOME
}

func parseConfig(args []string, getenv func(string) string, userHome string) (*config, error) {
	fs := flag.NewFlagSet("bridge-gemini2", flag.ContinueOnError)
	var (
		participant = fs.String("participant", "", "agent-hub handle (without @) [required]")
		tenant      = fs.String("tenant", "", "agent-hub tenant ID (overrides AGENT_HUB_TENANT env)")
		workdir     = fs.String("workdir", "", "peer workdir (default: cwd)")
		model       = fs.String("model", "", "gemini model (default: AGENT_HUB_MODEL env or gemini default)")
		logLevel    = fs.String("log-level", "info", "log level: debug|info|warn|error")
		auth        = fs.String("gemini-auth", "login", "gemini auth: login (Google login, synced from host ~/.gemini) | api-key")
		apiKeyFile  = fs.String("gemini-api-key-file", "", "absolute path of a 0600 file holding the Gemini API key (required for --gemini-auth=api-key)")
		showVersion = fs.Bool("version", false, "print version and exit")
	)
	fs.StringVar(participant, "p", "", "short alias for --participant")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if *showVersion {
		fmt.Printf("bridge-gemini2/%s (agent-hub-bridges)\n", version)
		os.Exit(0)
	}
	if *participant == "" {
		return nil, fmt.Errorf("--participant (or -p) is required")
	}
	switch *logLevel {
	case "debug", "info", "warn", "error":
	default:
		return nil, fmt.Errorf("--log-level must be debug|info|warn|error, got %q", *logLevel)
	}
	mode, err := parseAuthMode(*auth)
	if err != nil {
		return nil, err
	}
	apiKey := ""
	if mode == authAPIKey {
		if apiKey, err = readAPIKeyFile(*apiKeyFile); err != nil {
			return nil, err
		}
	} else if *apiKeyFile != "" {
		return nil, fmt.Errorf("--gemini-api-key-file is only for --gemini-auth=api-key")
	}
	url := getenv("AGENT_HUB_URL")
	if url == "" {
		return nil, fmt.Errorf("AGENT_HUB_URL is not set")
	}
	pat := getenv("GITHUB_PAT")
	if pat == "" {
		return nil, fmt.Errorf("GITHUB_PAT is not set")
	}
	t := *tenant
	if t == "" {
		t = getenv("AGENT_HUB_TENANT")
	}
	if err := bridge.ValidateTenantForFileName(t); err != nil {
		return nil, err
	}
	stateKey := bridge.StateKey(t, *participant)

	wd := *workdir
	if wd == "" {
		if wd, err = os.Getwd(); err != nil {
			return nil, fmt.Errorf("getwd: %w", err)
		}
	}
	if wd, err = filepath.Abs(wd); err != nil {
		return nil, err
	}
	if _, err := os.Stat(wd); err != nil {
		return nil, fmt.Errorf("workdir %q: %w", wd, err)
	}
	m := *model
	if m == "" {
		m = getenv("AGENT_HUB_MODEL")
	}
	home := getenv("GEMINI_HOME_DIR")
	if home == "" {
		home = filepath.Join(userHome, ".agent-hub", "gemini-home", stateKey)
	} else {
		home = filepath.Join(filepath.Dir(home), stateKey)
	}
	return &config{
		User: *participant, Tenant: t, AgentHubURL: url, GitHubPAT: pat, Workdir: wd, Model: m,
		LogLevel: *logLevel, Auth: mode, APIKey: apiKey, GeminiHomeDir: home,
	}, nil
}

// setupHome は席の HOME を整える: settings.json を書き直し、login ならホストの認証を同期する。
func setupHome(cfg *config, hostHome string) error {
	if err := writeSettings(cfg); err != nil {
		return err
	}
	if cfg.Auth == authLogin {
		if err := syncLoginCreds(hostHome, cfg.GeminiHomeDir); err != nil {
			return err
		}
	}
	return nil
}

func main() {
	hostHome, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "bridge-gemini2:", err)
		os.Exit(1)
	}
	cfg, err := parseConfig(os.Args[1:], os.Getenv, hostHome)
	if err != nil {
		fmt.Fprintln(os.Stderr, "bridge-gemini2:", err)
		os.Exit(2)
	}
	if err := setupHome(cfg, hostHome); err != nil {
		fmt.Fprintln(os.Stderr, "bridge-gemini2:", err)
		os.Exit(1)
	}
	slog.Info("gemini home ready", "dir", cfg.GeminiHomeDir, "auth", string(cfg.Auth))
	fmt.Fprintln(os.Stderr, "bridge-gemini2: runner is not implemented yet (bridges#572 M2 PR 2)")
	os.Exit(3)
}
