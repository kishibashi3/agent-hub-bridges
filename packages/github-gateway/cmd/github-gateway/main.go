// github-gateway は GitHub への書き込みを受ける非エージェント peer (issue #407)。
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/kishibashi3/agent-hub-bridges/packages/github-gateway/internal/gateway"
)

// version は build 時に -ldflags "-X main.version=..." で入れる。
var version = "dev"

func main() {
	if err := run(); err != nil {
		slog.Error("github-gateway stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		configPath  = flag.String("config", "", "gateway config file (YAML) [required]")
		participant = flag.String("participant", "github", "agent-hub handle (without @)")
		displayName = flag.String("display-name", "GitHub gateway", "display name")
		tenant      = flag.String("tenant", os.Getenv("AGENT_HUB_TENANT"), "agent-hub tenant ID (default: AGENT_HUB_TENANT)")
		check       = flag.Bool("check", false, "validate config, policy and keys, then exit")
		showVersion = flag.Bool("version", false, "print version and exit")
	)
	flag.Parse()
	if *showVersion {
		fmt.Println("github-gateway/" + version)
		return nil
	}
	if *configPath == "" || flag.NArg() > 0 {
		return fmt.Errorf("--config is required (and no positional arguments are accepted)")
	}
	// "@github" と書かれても同じ handle にする。"@@github" になると、自分宛の DM を
	// 宛先違いとして処理せずに既読にしてしまう
	name := strings.TrimPrefix(*participant, "@")
	if name == "" {
		return fmt.Errorf("--participant is empty")
	}
	hubURL, pat := os.Getenv("AGENT_HUB_URL"), os.Getenv("GITHUB_PAT")
	if !*check && (hubURL == "" || pat == "") {
		return fmt.Errorf("AGENT_HUB_URL and GITHUB_PAT must be set")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	// 1 回目の signal で受け取りをやめる。2 回目は既定の動作でプロセスが終わる
	context.AfterFunc(ctx, stop)

	cfg, err := gateway.LoadConfig(*configPath)
	if err != nil {
		return err
	}
	gh := gateway.NewGitHub("")
	if *check {
		return gateway.Check(ctx, cfg, gh)
	}
	g, err := gateway.New(ctx, cfg, "@"+name, gh)
	if err != nil {
		return err
	}
	defer g.Close()
	slog.Info("github-gateway starting", "version", version, "policy", cfg.PolicyPath,
		"policy_sha", g.PolicySHA(), "request_ttl", cfg.RequestTTL)
	g.Serve(ctx, gateway.HubOptions{
		URL: hubURL, PAT: pat, Participant: name, Tenant: *tenant, DisplayName: *displayName,
		PollInterval: 30 * time.Second, ReconnectBackoff: 5 * time.Second,
	})
	return nil
}
