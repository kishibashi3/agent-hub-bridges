// bridge-gemini2 runs Antigravity CLI turns for agent-hub (#572).
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/kishibashi3/agent-hub-sdk/go/bridge"
)

// version はビルド時に ldflags で inject する。
var version = "dev"

type config struct {
	Probe         bool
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
		model       = fs.String("model", "", "agy model (default: AGENT_HUB_MODEL or agy default)")
		logLevel    = fs.String("log-level", "info", "log level: debug|info|warn|error")
		auth        = fs.String("gemini-auth", "login", "agy authentication (login in the seat HOME)")
		apiKeyFile  = fs.String("gemini-api-key-file", "", "absolute path of a 0600 file holding the Gemini API key (required for --gemini-auth=api-key)")
		probe       = fs.Bool("probe", false, "run a single agy turn with the prompt read from stdin")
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
		Probe: *probe, User: *participant, Tenant: t, AgentHubURL: url, GitHubPAT: pat, Workdir: wd, Model: m,
		LogLevel: *logLevel, Auth: mode, APIKey: apiKey, GeminiHomeDir: home,
	}, nil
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
	if !cfg.Probe {
		fmt.Fprintln(os.Stderr, "bridge-gemini2: use --probe for a one-turn trial; the pull worker is pending")
		os.Exit(3)
	}
	if cfg.Auth != authLogin {
		fmt.Fprintln(os.Stderr, "bridge-gemini2: agy probe requires login in the seat HOME")
		os.Exit(2)
	}
	if err := writeSettings(cfg); err != nil {
		fmt.Fprintln(os.Stderr, "bridge-gemini2:", err)
		os.Exit(1)
	}
	const maxPrompt = 1024 * 1024
	prompt, err := io.ReadAll(io.LimitReader(os.Stdin, maxPrompt+1))
	if err != nil || len(prompt) == 0 || len(prompt) > maxPrompt {
		fmt.Fprintln(os.Stderr, "bridge-gemini2: stdin must contain a nonempty prompt of at most 1 MiB")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	turn, err := runAgy(ctx, cfg, string(prompt))
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, "bridge-gemini2:", err)
		os.Exit(1)
	}
	fmt.Print(turn.Response)
}
