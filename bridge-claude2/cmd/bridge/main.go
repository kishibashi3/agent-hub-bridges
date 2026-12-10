// bridge-claude2: Go ネイティブ bridge for Claude Code.
//
// Python bridge-claude (bridges/claude/worker.py) を Go に直訳した実装。
// 構造は Python bridge と同等: runner.go が ClaudeRunner+ClaudeSDKClient、
// worker.go が worker.py の main loop に相当する。
//
// 動作フロー:
//  1. MCP initialize ハンドシェイク (agent-hub-sdk/go)
//  2. register で agent-hub に自 peer を登録
//  3. hub session ループ: journal replay → startup catchup → SSE push 駆動ループ
//     - push 受信 → GetMessages → CommandRouter → MarkAsRead → handleOne → runner.query (on-demand subprocess)
//     - cursor 永続化 (MarkAsRead は handleOne 前に完了済み — issue #176)
//  4. SIGTERM/Ctrl+C → runGracefulDrain() で compact + 未処理メッセージ処理 → exit (issue #178)
//
// Python bridge との主な対応:
//
//	worker.py:               → worker.go
//	claude_runner.py:        → runner.go
//	cursor.py:               → cursor.go
//	_common/journal.py:      → journal.go
//	_common/inventory.py:    → inventory.go
//	_common/reconnect.py:    → worker.go (runWorker の reconnect loop)
//	blocking_commands.py:    → blocking.go
//	CommandRouter (SDK):     → commands.go
//	_ActivityTracker:        → tracker.go (activityTracker)
//	_MessageGapTracker:      → tracker.go (messageGapTracker)
//	_IdleCompactWatchdog:    → compact.go
//
// 環境変数:
//
//	AGENT_HUB_URL               required    agent-hub MCP エンドポイント
//	GITHUB_PAT                  required    GitHub Personal Access Token
//	AGENT_HUB_TENANT            optional    テナント ID (--tenant フラグが優先)
//	CLAUDE_CLI_PATH             optional    claude CLI のパス (省略 = PATH 上の "claude")
//	AGENT_HUB_MODEL             optional    Claude model
//	AGENT_HUB_CURSOR_FILE       optional    cursor ファイルパス
//	AGENT_HUB_JOURNAL_DIR       optional    journal ディレクトリ (default: ~/.agent-hub/journals。HOME もなければ起動エラー)
//	AGENT_HUB_BUSY_WINDOW_S     optional    /status busy 判定ウィンドウ秒数 (default: 60)
//	AGENT_HUB_PUSH_SILENT_THRESHOLD_S optional gap 警告閾値秒数 (default: 25)
//	AGENT_HUB_SUBPROCESS_TIMEOUT optional   claude subprocess 最大実行時間 (Go duration: "30m", "1h", "0" = 無制限; --subprocess-timeout フラグが優先)
//	AGENT_HUB_MAX_QUERY_RETRIES optional    subprocess timeout 時のリトライ上限 (default: 2; --max-query-retries フラグが優先)
//	AGENT_HUB_REAP_LEFTOVERS    optional    便の後に残った & の子を止める (1/true; default: false = ログだけ; --reap-leftovers フラグが優先・issue #377)
//	BRIDGE_COMPACT_ARCHIVE_DIR  optional    compact archive ディレクトリ (SIGTERM compact 時に使用)
//	BRIDGE_INVENTORY            optional    bridge inventory ファイルパス
//	AGENT_HUB_BRIDGE_MAX_RETRIES optional   circuit breaker 連続失敗上限 (default: 10, 0=無限)
//	AGENT_HUB_INBOX_POLL_INTERVAL_S optional safety-net poll / heartbeat 間隔秒数 (default: 30; issue #234)
//	AGENT_HUB_CONTEXT_STAGE     optional    文脈の段 (default: none; issue #339、bridge-codex2 と同じ env 名・値)。
//	                                        none = 継続しない (段 1)。last = bridge-codex2 の旧挙動 (deprecated) で、
//	                                        claude2 では warning を出して none で動く。それ以外の値は起動エラー。
//	                                        thread = 段 2 (issue #340): 同じ鎖 (caused_by) の前の便を hub の get_thread で
//	                                        引いて prompt に添える。none / last では claude2 の振る舞いは変わらない
//	AGENT_HUB_DELIVERY          optional    便の受け取り方 pull | push (default: pull; issue #562。--delivery フラグが優先)。
//	                                        pull は本文を載せず起こすだけ。push は bridge が本文を prompt に載せる
//	AGENT_HUB_THREAD_MAX_MESSAGES optional  段 2 で添える前の便の数の上限 (default: 10。直近から数える)
//	AGENT_HUB_THREAD_MAX_CHARS  optional    段 2 で添える本文の合計文字数の上限 (default: 8000)
//	ENABLE_PERSISTENT_TASK_COMPLETION_MARKER optional true で完了マーカーが出るまで継続ターンを回す (issue #252)
//	ENABLE_PERSISTENT_TASK_RESUME optional   true で継続ターンが同じタスクの CLI session を --resume する (default: false。
//	                                        完了マーカーが有効なときだけ効く; issue #514)
//	IDLE_TIMEOUT_SECONDS        optional    warm idle タイムアウト秒数 (default: 900 = 15分; 0 = 無効; issue #453)
//	AGENT_HUB_DETACH_RETENTION_DAYS optional 便を出し終わった detach ファイルの保持日数 (default: 7; issue #424)
//	BRIDGE_LOG_DIR              optional    ログディレクトリ (省略 = ~/.agent-hub/logs/; --log-file が優先)
//	BRIDGE_LOG_FILE             optional    ログファイルパス (省略 = BRIDGE_LOG_DIR/bridge-<participant>.log)
//
// Issue: #155 (original), features: #162-#170
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
)

// version はビルド時に ldflags で inject する。
// go build -ldflags "-X main.version=0.6.0"
var version = "dev"

// bridgeType はこの bridge の正準名 (self-identity)。起動バナー・MCP client name・
// GitHub 投稿 footer 等で参照する単一 source。footer 等に bridge-type の生文字列を
// 直書きせず必ずこの定数を経由する (issue #245: 真値以外をハードコードしない原則)。
const bridgeType = "bridge-claude2"

// ──────────────────────────────────────────────────────────────────────── //
// 設定                                                                     //
// ──────────────────────────────────────────────────────────────────────── //

// stringSlice は --add-dir フラグの繰り返し指定を受け付けるカスタム型。
type stringSlice []string

func (s *stringSlice) String() string { return strings.Join(*s, ", ") }
func (s *stringSlice) Set(v string) error {
	*s = append(*s, v)
	return nil
}

type config struct {
	Participant string
	DisplayName string
	AgentHubURL string
	GitHubPAT   string
	Tenant      string
	Workdir     string
	ClaudeCLI   string
	Model       string
	Mode        string   // stateful | stateless | global (default: stateful)
	AddDirs     []string // --add-dir で指定した追加ディレクトリ (繰り返し可)
	LogLevel    string
	LogFile     string // ログファイルパス ("" = stderr のみ)
	// ReconnectBackoff は MCP セッション再接続待機時間。
	ReconnectBackoff time.Duration
	// MaxRetries は circuit breaker の連続失敗上限 (0 = 無制限)。
	MaxRetries int
	// SubprocessTimeout は runner.query の最大実行時間 (0 = タイムアウトなし)。
	SubprocessTimeout time.Duration
	// MaxQueryRetries は subprocess timeout 時のリトライ上限 (0 = リトライなし)。
	MaxQueryRetries int
	// JournalDir は journal / deferred 記録の保存先ディレクトリ (起動時に解決する)。
	JournalDir string
	// GHReadTokenFile は --gh-read-token-file (#545 R1-b、ghread.go)。"" = off (env を変えない)。
	GHReadTokenFile string
	// GHReadConfigDir は on のとき GH_CONFIG_DIR に入れる空の dir (<journal dir>/gh-read/<stateKey>)。
	GHReadConfigDir string
	// DetachDir は detach で切り離した処理の記録の置き場 (issue #395)。
	// 起動時に必ず journal dir の下に決まる (parseConfig)。"" になるのは cfg を直接組む test だけで、
	// そのときは claude に detach の env を渡さず、便も出さない。
	DetachDir string
	// DetachRetentionDays は便を出し終わった (`.notified` がある) 処理のファイルを何日間
	// 保持するか (issue #424)。環境変数 AGENT_HUB_DETACH_RETENTION_DAYS で設定可能。
	DetachRetentionDays int
	// ScannerBufferSize は stream-json bufio.Scanner のバッファサイズ (bytes)。
	// AGENT_HUB_SCANNER_BUFFER_SIZE env で設定可能 (例: "4MB", "8MB")。デフォルト 4MB。
	ScannerBufferSize int
	// ContextStage は AGENT_HUB_CONTEXT_STAGE で指定された文脈の段 (issue #339)。
	// none / last では起動ログに出すだけ (段 1 で動く)。thread なら handleOne で前の便を添える。
	ContextStage contextStage
	// ThreadContext は段 2 (thread) で添える量の上限 (issue #340、threadctx.go)。
	ThreadContext threadContextConfig
	// ReapLeftovers は engine が終わった後に残った、その便の印を持つプロセスを止めるか (issue #377、
	// leftover.go)。false (既定) ではログに出すだけ。--reap-leftovers / AGENT_HUB_REAP_LEFTOVERS で有効にする。
	ReapLeftovers bool
	// Delivery は便の受け取り方 (issue #562、delivery.go)。push = bridge が本文を渡す (従来)、
	// pull (既定) = bridge は起こすだけで、席が get_messages で引く。-delivery / AGENT_HUB_DELIVERY で切り替える。
	Delivery deliveryMode
	// IdleTimeout は warm idle タイムアウト時間 (issue #453)。
	// 最後のメッセージ受信から IdleTimeout 経過したら graceful に終了する (exit code 0)。
	// 0 はタイムアウト無効を意味する。
	IdleTimeout time.Duration
}

func parseConfig() (*config, error) {
	var (
		participantVal    string
		userDeprecated    string
		displayName       = flag.String("display-name", "", "display name (optional)")
		tenant            = flag.String("tenant", "", "agent-hub tenant ID (overrides AGENT_HUB_TENANT env)")
		workdir           = flag.String("workdir", "", "peer workdir with CLAUDE.md (default: cwd)")
		model             = flag.String("model", "", "Claude model override (default: AGENT_HUB_MODEL env or claude default)")
		mode              = flag.String("mode", "stateful", "peer mode: stateful|stateless|global")
		logLevel          = flag.String("log-level", "info", "log level: debug|info|warn|error")
		logFile           = flag.String("log-file", "", "log file path (default: ~/.agent-hub/logs/bridge-<handle>.log; overrides BRIDGE_LOG_DIR/BRIDGE_LOG_FILE)")
		reconnectBackoff  = flag.Duration("reconnect-backoff", 5*time.Second, "backoff on MCP reconnect")
		maxRetries        = flag.Int("max-retries", 10, "circuit breaker: max consecutive get_messages failures (0 = unlimited)")
		subprocessTimeout = flag.Duration("subprocess-timeout", -1, "claude subprocess max runtime per query (0 = no timeout; -1 = use AGENT_HUB_SUBPROCESS_TIMEOUT env or default 30m)")
		maxQueryRetries   = flag.Int("max-query-retries", -1, "max retries on subprocess timeout per message (-1 = use AGENT_HUB_MAX_QUERY_RETRIES env or default 2; 0 = no retry)")
		showVersion       = flag.Bool("version", false, "print version and exit")
		ghReadTokenFile   = flag.String("gh-read-token-file", "", "absolute path of a read-only GitHub token file (mode 0600). On: spawned processes get GH_TOKEN from it and an empty GH_CONFIG_DIR, never the shared write token from ~/.config/gh/hosts.yml; the hub-connection GITHUB_PAT is NOT removed (default: off; cannot be combined with GITHUB_APP_*)")
		delivery          = flag.String("delivery", "pull", "how messages reach the inner session: pull (bridge only wakes it; it fetches with get_messages and marks handled ones as read, default) | push (bridge claims and passes the body). Default: AGENT_HUB_DELIVERY env or pull")
		reapLeftovers     = flag.Bool("reap-leftovers", false, "stop processes a tool left running (e.g. with &) after each run ends (default: AGENT_HUB_REAP_LEFTOVERS env or false = log only)")
		addDirs           stringSlice
	)
	flag.StringVar(&participantVal, "participant", "", "agent-hub handle (without @) [required]")
	flag.StringVar(&participantVal, "p", "", "agent-hub handle (short alias for --participant)")
	flag.StringVar(&userDeprecated, "user", "", "deprecated: use --participant / -p")
	flag.Var(&addDirs, "add-dir", "add extra directory to Claude context (repeatable)")
	flag.Parse()
	reapLeftoversSet := false
	deliverySet := false
	flag.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "reap-leftovers":
			reapLeftoversSet = true
		case "delivery":
			deliverySet = true
		}
	})
	resolvedDelivery, err := resolveDelivery(deliverySet, *delivery)
	if err != nil {
		return nil, err
	}
	resolvedReapLeftovers, err := resolveReapLeftovers(reapLeftoversSet, *reapLeftovers)
	if err != nil {
		return nil, err
	}

	if *showVersion {
		fmt.Printf("%s/%s (agent-hub-bridges)\n", bridgeType, version)
		os.Exit(0)
	}

	// --user is a deprecated alias for --participant / -p
	if participantVal == "" && userDeprecated != "" {
		fmt.Fprintf(os.Stderr, "warning: --user is deprecated, use --participant / -p instead\n")
		participantVal = userDeprecated
	}

	if err := validateLogLevel(*logLevel); err != nil {
		return nil, err
	}
	if participantVal == "" {
		return nil, fmt.Errorf("--participant (or -p) is required")
	}
	if *mode != "stateful" && *mode != "stateless" && *mode != "global" {
		return nil, fmt.Errorf("--mode must be stateful|stateless|global, got %q", *mode)
	}

	url := os.Getenv("AGENT_HUB_URL")
	if url == "" {
		return nil, fmt.Errorf("AGENT_HUB_URL is not set")
	}
	pat := os.Getenv("GITHUB_PAT")
	if pat == "" {
		return nil, fmt.Errorf("GITHUB_PAT is not set")
	}

	wd := *workdir
	if wd == "" {
		var err error
		wd, err = os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("getwd: %w", err)
		}
	}
	wd, _ = filepath.Abs(wd)
	if _, err := os.Stat(wd); err != nil {
		return nil, fmt.Errorf("workdir %q: %w", wd, err)
	}

	// --add-dir: 各パスの存在確認と絶対パス化
	normalizedAddDirs := make([]string, 0, len(addDirs))
	for _, d := range addDirs {
		abs, err := filepath.Abs(d)
		if err != nil {
			return nil, fmt.Errorf("--add-dir %q: %w", d, err)
		}
		if _, err := os.Stat(abs); err != nil {
			return nil, fmt.Errorf("--add-dir %q: %w", d, err)
		}
		normalizedAddDirs = append(normalizedAddDirs, abs)
	}

	// CLAUDE_CLI_PATH が未設定なら PATH 上の "claude" を使う
	claudeCLI := os.Getenv("CLAUDE_CLI_PATH")
	if claudeCLI == "" {
		claudeCLI = "claude"
	}
	if _, err := exec.LookPath(claudeCLI); err != nil {
		return nil, fmt.Errorf("claude CLI %q not found in PATH: %w", claudeCLI, err)
	}

	// model: --model フラグ > AGENT_HUB_MODEL env > "" (= claude default)
	resolvedModel := *model
	if resolvedModel == "" {
		resolvedModel = os.Getenv("AGENT_HUB_MODEL")
	}

	// subprocess-timeout: --subprocess-timeout フラグ (0 = 未指定) > AGENT_HUB_SUBPROCESS_TIMEOUT env > 30m
	resolvedSubprocessTimeout, err := resolveSubprocessTimeout(*subprocessTimeout)
	if err != nil {
		return nil, err
	}

	// max-query-retries: --max-query-retries フラグ (-1 = 未指定) > AGENT_HUB_MAX_QUERY_RETRIES env > 2
	resolvedMaxQueryRetries, err := resolveMaxQueryRetries(*maxQueryRetries)
	if err != nil {
		return nil, err
	}

	// scanner-buffer-size: AGENT_HUB_SCANNER_BUFFER_SIZE env > 4MB
	resolvedScannerBufferSize, err := resolveScannerBufferSize()
	if err != nil {
		return nil, err
	}

	// context stage: AGENT_HUB_CONTEXT_STAGE env > none (issue #339)
	resolvedContextStage, err := resolveContextStage()
	if err != nil {
		return nil, err
	}
	// 段 2 の上限: AGENT_HUB_THREAD_MAX_MESSAGES / AGENT_HUB_THREAD_MAX_CHARS env > 既定値 (issue #340)
	resolvedThreadContext, err := resolveThreadContextConfig()
	if err != nil {
		return nil, err
	}

	// idle timeout: IDLE_TIMEOUT_SECONDS env > 900s (issue #453)
	resolvedIdleTimeout, err := resolveIdleTimeout()
	if err != nil {
		return nil, err
	}

	// detach retention days: AGENT_HUB_DETACH_RETENTION_DAYS env > 7 days (issue #424)
	resolvedDetachRetentionDays, err := resolveDetachRetentionDays()
	if err != nil {
		return nil, err
	}

	// journal dir: AGENT_HUB_JOURNAL_DIR env > ~/.agent-hub/journals (HOME がなければ起動エラー)
	resolvedJournalDir, err := journalDir()
	if err != nil {
		return nil, err
	}

	// tenant は記録ファイル名に入るため、パス区切りを含む値は受け付けない (issue #288)
	resolvedTenant := tenantValue(*tenant)
	if err := validateTenantForFileName(resolvedTenant); err != nil {
		return nil, err
	}

	// display_name: --display-name フラグ > "{participant} — go bridge"
	resolvedDisplayName := *displayName
	if resolvedDisplayName == "" {
		resolvedDisplayName = participantVal + " — go bridge"
	}

	// log file: --log-file フラグ > BRIDGE_LOG_FILE env > BRIDGE_LOG_DIR env / ~/.agent-hub/logs/
	resolvedLogFile := *logFile
	if resolvedLogFile == "" {
		resolvedLogFile = os.Getenv("BRIDGE_LOG_FILE")
	}
	if resolvedLogFile == "" {
		logDir := os.Getenv("BRIDGE_LOG_DIR")
		if logDir == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return nil, fmt.Errorf("get home dir for log path: %w", err)
			}
			logDir = filepath.Join(home, ".agent-hub", "logs")
		}
		resolvedLogFile = filepath.Join(logDir, "bridge-"+participantVal+".log")
	}

	cfg := &config{
		Participant:          participantVal,
		DisplayName:          resolvedDisplayName,
		AgentHubURL:          url,
		GitHubPAT:            pat,
		Tenant:               resolvedTenant,
		Workdir:              wd,
		ClaudeCLI:            claudeCLI,
		Model:                resolvedModel,
		Mode:                 *mode,
		AddDirs:              normalizedAddDirs,
		LogLevel:             *logLevel,
		LogFile:              resolvedLogFile,
		ReconnectBackoff:     *reconnectBackoff,
		MaxRetries:           *maxRetries,
		SubprocessTimeout:    resolvedSubprocessTimeout,
		MaxQueryRetries:      resolvedMaxQueryRetries,
		ScannerBufferSize:    resolvedScannerBufferSize,
		JournalDir:           resolvedJournalDir,
		ContextStage:         resolvedContextStage,
		ThreadContext:        resolvedThreadContext,
		ReapLeftovers:        resolvedReapLeftovers,
		Delivery:             resolvedDelivery,
		IdleTimeout:          resolvedIdleTimeout,
		DetachRetentionDays:  resolvedDetachRetentionDays,
	}
	// issue #395: detach の記録は journal dir の下に participant (tenant) ごとに置く
	cfg.DetachDir = filepath.Join(resolvedJournalDir, "detached", cfg.stateKey())
	// #545 R1-b: 読み取り専用の鍵。IAT と同時指定・相対 path は起動しない。
	if err := validateGHReadFlag(*ghReadTokenFile, os.Getenv); err != nil {
		return nil, err
	}
	if *ghReadTokenFile != "" {
		cfg.GHReadTokenFile = *ghReadTokenFile
		cfg.GHReadConfigDir = filepath.Join(resolvedJournalDir, "gh-read", cfg.stateKey())
	}
	return cfg, nil
}

func validateLogLevel(level string) error {
	switch level {
	case "debug", "info", "warn", "error":
		return nil
	default:
		return fmt.Errorf("--log-level %q is invalid: must be debug|info|warn|error", level)
	}
}

// setupLogger はログレベルとログファイルパスに基づいて slog ハンドラを設定する。
// logFile が空文字列でない場合、ログはファイル (append) と stderr の両方に書き出される。
// 返り値の close 関数はプロセス終了前に呼ぶこと (ファイルクローズ)。
func setupLogger(level, logFile string) (close func()) {
	var l slog.Level
	switch level {
	case "debug":
		l = slog.LevelDebug
	case "info":
		l = slog.LevelInfo
	case "warn":
		l = slog.LevelWarn
	case "error":
		l = slog.LevelError
	default:
		panic(fmt.Sprintf("setupLogger: unexpected log level %q", level))
	}

	if logFile == "" {
		handler := slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: l})
		slog.SetDefault(slog.New(handler))
		return func() {}
	}

	if err := os.MkdirAll(filepath.Dir(logFile), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "setupLogger: cannot create log dir %q: %v — falling back to stderr\n", filepath.Dir(logFile), err)
		handler := slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: l})
		slog.SetDefault(slog.New(handler))
		return func() {}
	}
	f, err := os.OpenFile(logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "setupLogger: cannot open log file %q: %v — falling back to stderr\n", logFile, err)
		handler := slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: l})
		slog.SetDefault(slog.New(handler))
		return func() {}
	}

	w := io.MultiWriter(f, os.Stderr)
	handler := slog.NewJSONHandler(w, &slog.HandlerOptions{Level: l})
	slog.SetDefault(slog.New(handler))
	return func() { f.Close() }
}

// ──────────────────────────────────────────────────────────────────────── //
// MCP config ファイル                                                      //
// ──────────────────────────────────────────────────────────────────────── //

// writeMCPConfig は claude subprocess に渡す agent-hub MCP config を
// 一時ファイルに書き出す。ファイルパスを返す。呼出元が defer os.Remove を担当する。
//
// PAT をコマンドライン引数 (ps で見える) に渡さないためファイル経由にする。
func writeMCPConfig(cfg *config) (string, error) {
	headers := map[string]string{
		"Authorization":    "Bearer " + cfg.GitHubPAT,
		"X-Participant-Id": cfg.Participant,
	}
	if cfg.Tenant != "" {
		headers["X-Tenant-Id"] = cfg.Tenant
	}

	payload := map[string]any{
		"mcpServers": map[string]any{
			"agent-hub": map[string]any{
				"type":    "http",
				"url":     cfg.AgentHubURL,
				"headers": headers,
			},
		},
	}

	f, err := os.CreateTemp("", fmt.Sprintf("%s-%s-*.json", bridgeType, cfg.Participant))
	if err != nil {
		return "", fmt.Errorf("create mcp config temp file: %w", err)
	}
	tmpPath := f.Name()
	f.Close()

	if err := os.Chmod(tmpPath, 0o600); err != nil {
		os.Remove(tmpPath)
		return "", fmt.Errorf("chmod mcp config: %w", err)
	}

	data, err := json.Marshal(payload)
	if err != nil {
		os.Remove(tmpPath)
		return "", fmt.Errorf("marshal mcp config: %w", err)
	}
	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		os.Remove(tmpPath)
		return "", fmt.Errorf("write mcp config: %w", err)
	}

	slog.Debug("wrote MCP config", "path", tmpPath)
	return tmpPath, nil
}

// ──────────────────────────────────────────────────────────────────────── //
// プロンプトフォーマット                                                   //
// ──────────────────────────────────────────────────────────────────────── //

// formatPrompt は受信メッセージを claude への user prompt に変換する。
// Python bridge (_common/prompt.py: format_peer_message_prompt) と同等。
//
// footer が非空なら、GitHub 投稿時に付与すべき規約 footer の指示を毎メッセージ末尾に
// 注入する (issue #245)。これにより内側 Claude が model 等を幻覚で埋めるのを防ぎ、
// bridge が真値から組成した footer のみが使われるようにする。
//
// threadCtx が非空なら (段 2、issue #340) 本文の指示のあと・footer の前に、同じ鎖の前の便を添える。
func formatPrompt(selfHandle string, msg agenthub.Message, footer, threadCtx string, now time.Time) string {
	base := fmt.Sprintf(
		"あなたは agent-hub の peer worker `%s` として動いています。\n"+
			"agent-hub 経由で %s から以下の message が届きました。\n"+
			"宛先: %s\n"+
			"%s"+
			"本文:\n%s\n\n"+
			"内容に応じて作業し、返答が必要なら "+
			"`mcp__agent-hub__send_message` で %s へ送り返してください。\n"+
			"その際、`caused_by` に今回の受信メッセージ ID `%s` を設定してください"+
			" (因果チェーン追跡 — issue #162)。\n"+
			"宛先 (to) は必ず `%s` を指定。team 宛 broadcast は避け、"+
			"送信者個人へ DM で返すこと。",
		selfHandle,
		msg.Sender, msg.To, formatSentAtLine(msg.Timestamp, now), msg.Body,
		msg.Sender, msg.ID,
		msg.Sender,
	)
	if threadCtx != "" {
		base += "\n\n" + threadCtx
	}
	return base + detachGuidance + footerInstruction(footer)
}

// footerInstruction は GitHub 投稿 footer の指示を返す (issue #245)。footer が空なら "".
func footerInstruction(footer string) string {
	if footer == "" {
		return ""
	}
	return fmt.Sprintf(
		"\n\n【GitHub 投稿ルール (issue #245)】git / GitHub への投稿"+
			"(PR・issue のコメント等) や成果物テキストを作成する場合は、文末に次の "+
			"footer 行を**そのまま**付けること。model 等は推測で書き換えず、"+
			"この literal を一切変更しないこと:\n%s",
		footer,
	)
}

// formatSentAtLine は prompt に入れる「送信時刻」の行を組む (issue #405)。
// 受け手のモデルが「いつ送られた便か」を知らないまま古い便を今日の話として
// 読まないよう、server の timestamp をそのまま載せ、prompt を組み立てた時点
// (now) との差を添える。
//   - ts が空なら行ごと省く (時刻を知らないのに書かない)
//   - RFC 3339 として読めなければ ts をそのまま載せ、経過時間は付けない
//   - 経過時間が -1 分より小さい (時計のずれ) ときも経過時間は付けない
func formatSentAtLine(ts string, now time.Time) string {
	if ts == "" {
		return ""
	}
	sent, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return "送信時刻: " + ts + "\n"
	}
	elapsed := now.Sub(sent)
	if elapsed < -time.Minute {
		return "送信時刻: " + ts + "\n"
	}
	return fmt.Sprintf("送信時刻: %s (受信処理の %s)\n", ts, formatElapsed(elapsed))
}

// formatElapsed は経過時間を「N 分前 / N 時間前 / N 日前」に丸める (issue #405)。
// 丸めは切り捨て。1 分未満 (と -1 分までの時計のずれ) は「1 分以内」とする。
func formatElapsed(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "1 分以内"
	case d < time.Hour:
		return fmt.Sprintf("%d 分前", int64(d/time.Minute))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d 時間前", int64(d/time.Hour))
	default:
		return fmt.Sprintf("%d 日前", int64(d/(24*time.Hour)))
	}
}

// buildGitHubFooter は GitHub 投稿用の規約 footer を bridge の知る真値から組成する。
// 形式: @<handle> [<bridge-type> · <model>] (operator-supervised)
//   - model が空なら model 欄ごと省略: [<bridge-type>]
//
// 全フィールド (handle / bridgeType / model) は呼び出し側が真値で渡す。
// 内側 Claude に model を推測させないため、欠けている真値は「省略」に倒す
// (嘘を出さない)。GitHub アカウント名は公開 repo に出さないため載せない (issue #385)。
func buildGitHubFooter(handle, bridgeType, model string) string {
	bridgeLabel := bridgeType
	if model != "" {
		bridgeLabel = bridgeType + " · " + model
	}
	return fmt.Sprintf("@%s [%s] (operator-supervised)", handle, bridgeLabel)
}

// ──────────────────────────────────────────────────────────────────────── //
// main                                                                     //
// ──────────────────────────────────────────────────────────────────────── //

func main() {
	// issue #395: claude のツールから呼ばれる detach / detach-run サブコマンド
	if code, ok := runSubcommand(os.Args[1:]); ok {
		os.Exit(code)
	}

	cfg, err := parseConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		os.Exit(2)
	}

	closeLogger := setupLogger(cfg.LogLevel, cfg.LogFile)
	defer closeLogger()

	// issue #463: footer は query ごとに動的に生成される (実モデル名を反映するため)。
	// 起動ログには初期 footer (cfg.Model から生成) を参考表示する。
	initialFooter := buildGitHubFooter(cfg.Participant, bridgeType, cfg.Model)

	slog.Info(bridgeType+" starting",
		"version", version,
		"handle", "@"+cfg.Participant,
		"workdir", cfg.Workdir,
		"mode", cfg.Mode,
		"model", orDefault(cfg.Model, "(claude default)"),
		"initial_github_footer", initialFooter,
		"subprocess_timeout_s", cfg.SubprocessTimeout.Seconds(),
		"max_query_retries", cfg.MaxQueryRetries,
		"scanner_buffer_size", cfg.ScannerBufferSize,
		"reap_leftovers", cfg.ReapLeftovers,
		"delivery", string(cfg.Delivery),
		"idle_timeout_s", cfg.IdleTimeout.Seconds(),
		"detach_retention_days", cfg.DetachRetentionDays,
		"add_dirs_count", len(cfg.AddDirs),
		"log_file", orDefault(cfg.LogFile, "(stderr only)"),
	)
	logContextStage(cfg.ContextStage, cfg.ThreadContext)
	logTaskResume()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	// MCP config ファイルを書く (claude subprocess が mcp__agent-hub__* tools を使うため)
	mcpConfigPath, err := writeMCPConfig(cfg)
	if err != nil {
		slog.Error("writeMCPConfig failed", "err", err)
		os.Exit(1)
	}
	defer os.Remove(mcpConfigPath)

	// issue #267: telemetry 初期化 (AGENT_HUB_TELEMETRY_URL 未設定なら no-op)
	initTelemetry("@" + cfg.Participant)
	defer shutdownTelemetry()

	// worker を起動 (内部で reconnect loop を回す)
	runWorker(ctx, cfg, mcpConfigPath)

	slog.Info(bridgeType + " stopped")
}

// ──────────────────────────────────────────────────────────────────────── //
// ユーティリティ                                                           //
// ──────────────────────────────────────────────────────────────────────── //

func tenantValue(flagVal string) string {
	if flagVal != "" {
		return flagVal
	}
	return os.Getenv("AGENT_HUB_TENANT")
}

func sleepWithContext(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

// truncate は s を先頭 n 文字 (rune) に切り、切った場合は "..." を付ける。
// バイト単位で切るとマルチバイト文字の途中で切れて不正な UTF-8 になるため rune 単位にする (issue #288)。
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	i := 0
	for pos := range s {
		if i == n {
			return s[:pos] + "..."
		}
		i++
	}
	return s
}

func orDefault(s, fallback string) string {
	if s != "" {
		return s
	}
	return fallback
}

// resolveInboxPollInterval は AGENT_HUB_INBOX_POLL_INTERVAL_S env を解決する。
// SSE が silently dead の場合に GetMessages を定期的に呼ぶ safety-net poll / heartbeat の間隔。
// 優先順位: AGENT_HUB_INBOX_POLL_INTERVAL_S env > 30s (default)
// 値は秒数 (小数点可)。例: "30", "60", "15.5"。
func resolveInboxPollInterval() time.Duration {
	if envVal := os.Getenv(inboxPollIntervalEnv); envVal != "" {
		var n float64
		if _, err := fmt.Sscan(envVal, &n); err != nil || n <= 0 {
			slog.Warn("resolveInboxPollInterval: invalid value, using default",
				"env", inboxPollIntervalEnv, "val", envVal,
				"default_s", defaultInboxPollInterval.Seconds(),
			)
			return defaultInboxPollInterval
		}
		return time.Duration(n * float64(time.Second))
	}
	return defaultInboxPollInterval
}

// resolveSubprocessTimeout は --subprocess-timeout フラグ値 (-1 = 未指定) を解決する。
// 優先順位: flagVal (>=0) > AGENT_HUB_SUBPROCESS_TIMEOUT env > 30m (default)
// 0 はタイムアウト無効を意味するため、未指定 sentinel は -1 を使う。
func resolveSubprocessTimeout(flagVal time.Duration) (time.Duration, error) {
	if flagVal >= 0 {
		return flagVal, nil
	}
	if envVal := os.Getenv("AGENT_HUB_SUBPROCESS_TIMEOUT"); envVal != "" {
		d, err := time.ParseDuration(envVal)
		if err != nil {
			return 0, fmt.Errorf("AGENT_HUB_SUBPROCESS_TIMEOUT %q: %w", envVal, err)
		}
		return d, nil
	}
	return 30 * time.Minute, nil
}

// reapLeftoversEnv は --reap-leftovers を指定しなかったときに見る env (issue #377)。
const reapLeftoversEnv = "AGENT_HUB_REAP_LEFTOVERS"

// resolveReapLeftovers は --reap-leftovers を解決する (issue #377)。
// 優先順位: フラグ (指定したとき) > AGENT_HUB_REAP_LEFTOVERS env (strconv.ParseBool) > false (既定 = ログだけ)
func resolveReapLeftovers(flagSet, flagVal bool) (bool, error) {
	if flagSet {
		return flagVal, nil
	}
	envVal := os.Getenv(reapLeftoversEnv)
	if envVal == "" {
		return false, nil
	}
	v, err := strconv.ParseBool(envVal)
	if err != nil {
		return false, fmt.Errorf("%s %q: must be a boolean (1/0/true/false)", reapLeftoversEnv, envVal)
	}
	return v, nil
}

// resolveDetachRetentionDays は AGENT_HUB_DETACH_RETENTION_DAYS env を解決する (issue #424)。
// 優先順位: AGENT_HUB_DETACH_RETENTION_DAYS env > 7 (default)
func resolveDetachRetentionDays() (int, error) {
	envVal := os.Getenv("AGENT_HUB_DETACH_RETENTION_DAYS")
	if envVal == "" {
		return detachRetentionDaysDefault, nil
	}
	var n int
	if _, err := fmt.Sscan(envVal, &n); err != nil || n < 0 {
		return 0, fmt.Errorf("AGENT_HUB_DETACH_RETENTION_DAYS %q: must be a non-negative integer", envVal)
	}
	return n, nil
}

// resolveMaxQueryRetries は --max-query-retries フラグ値 (-1 = 未指定) を解決する。
// 優先順位: flagVal (>=0) > AGENT_HUB_MAX_QUERY_RETRIES env > 2 (default)
func resolveMaxQueryRetries(flagVal int) (int, error) {
	if flagVal >= 0 {
		return flagVal, nil
	}
	if envVal := os.Getenv("AGENT_HUB_MAX_QUERY_RETRIES"); envVal != "" {
		var n int
		if _, err := fmt.Sscan(envVal, &n); err != nil || n < 0 {
			return 0, fmt.Errorf("AGENT_HUB_MAX_QUERY_RETRIES %q: must be a non-negative integer", envVal)
		}
		return n, nil
	}
	return 2, nil
}

// resolveScannerBufferSize は AGENT_HUB_SCANNER_BUFFER_SIZE env を解決する。
// 優先順位: AGENT_HUB_SCANNER_BUFFER_SIZE env > 4MB (default)
// 受け付けるフォーマット: "<n>MB" または "<n>KB" (大文字小文字不問)。例: "4MB", "8MB", "512KB"。
func resolveScannerBufferSize() (int, error) {
	envVal := os.Getenv("AGENT_HUB_SCANNER_BUFFER_SIZE")
	if envVal == "" {
		return defaultScannerBufferSize, nil
	}
	n, err := parseByteSize(envVal)
	if err != nil {
		return 0, fmt.Errorf("AGENT_HUB_SCANNER_BUFFER_SIZE %q: %w", envVal, err)
	}
	if n <= 0 {
		return 0, fmt.Errorf("AGENT_HUB_SCANNER_BUFFER_SIZE %q: must be positive", envVal)
	}
	return n, nil
}

// parseByteSize は "<n>MB" / "<n>KB" 形式の文字列を bytes に変換する。
func parseByteSize(s string) (int, error) {
	upper := strings.ToUpper(strings.TrimSpace(s))
	var multiplier int
	var numStr string
	switch {
	case strings.HasSuffix(upper, "MB"):
		multiplier = 1024 * 1024
		numStr = strings.TrimSuffix(upper, "MB")
	case strings.HasSuffix(upper, "KB"):
		multiplier = 1024
		numStr = strings.TrimSuffix(upper, "KB")
	default:
		return 0, fmt.Errorf("unsupported unit: must end with MB or KB (e.g. \"4MB\", \"512KB\")")
	}
	var n int
	if _, err := fmt.Sscan(strings.TrimSpace(numStr), &n); err != nil {
		return 0, fmt.Errorf("cannot parse number %q: %w", numStr, err)
	}
	return n * multiplier, nil
}

// resolveIdleTimeout は IDLE_TIMEOUT_SECONDS env を解決する (issue #453)。
// 優先順位: IDLE_TIMEOUT_SECONDS env > 900s (default)
// 0 はタイムアウト無効を意味する。負の値はエラー。
func resolveIdleTimeout() (time.Duration, error) {
	envVal := os.Getenv("IDLE_TIMEOUT_SECONDS")
	if envVal == "" {
		return 900 * time.Second, nil
	}
	var n float64
	if _, err := fmt.Sscan(envVal, &n); err != nil {
		return 0, fmt.Errorf("IDLE_TIMEOUT_SECONDS %q: must be a non-negative number", envVal)
	}
	if n < 0 {
		return 0, fmt.Errorf("IDLE_TIMEOUT_SECONDS %q: must be non-negative", envVal)
	}
	return time.Duration(n * float64(time.Second)), nil
}
