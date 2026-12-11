// bridge-codex2: Go ネイティブ bridge for Codex CLI.
//
// bridge-claude2 をベースに runner を codex CLI に差し替えた実装。
// 文脈は既定で 1 便ごとに新しいセッション (段 1、issue #339)。AGENT_HUB_CONTEXT_STAGE=last で
// 旧挙動の `codex exec resume --last` (全員の便を 1 本のセッションに積む、deprecated) に戻せる。
//
// 動作フロー:
//  1. 永続 CODEX_HOME セットアップ: config.toml 書き込み + auth.json symlink 作成
//  2. MCP initialize ハンドシェイク (agent-hub-sdk/go)
//  3. register で agent-hub に自 peer を登録
//  4. hub session ループ: journal replay → startup catchup → polling loop
//     - message 受信 → CommandRouter → MarkAsRead → handleOne → runner.query (on-demand subprocess)
//     - cursor 永続化 (MarkAsRead は handleOne 前に完了済み — issue #176)
//  5. SIGTERM/Ctrl+C → runGracefulDrain() で未処理メッセージ処理 → exit
//
// 環境変数:
//
//	AGENT_HUB_URL               required    agent-hub MCP エンドポイント
//	GITHUB_PAT                  required    GitHub Personal Access Token
//	AGENT_HUB_TENANT            optional    テナント ID (--tenant フラグが優先)
//	CODEX_CLI_PATH              optional    codex CLI のパス (省略 = PATH 上の "codex")
//	CODEX_HOME_DIR              optional    永続 CODEX_HOME ディレクトリ (省略 = ~/.agent-hub/codex-home/<user>)
//	AGENT_HUB_MODEL             optional    codex model (-m フラグ相当)
//	AGENT_HUB_CURSOR_FILE       optional    cursor ファイルパス
//	AGENT_HUB_JOURNAL_DIR       optional    journal ディレクトリ
//	AGENT_HUB_BUSY_WINDOW_S     optional    /status busy 判定ウィンドウ秒数 (default: 60)
//	AGENT_HUB_PUSH_SILENT_THRESHOLD_S optional gap 警告閾値秒数 (default: 25)
//	BRIDGE_INVENTORY            optional    bridge inventory ファイルパス
//	AGENT_HUB_BRIDGE_MAX_RETRIES optional   circuit breaker 連続失敗上限 (default: 10, 0=無限)
//	AGENT_HUB_SUBPROCESS_TIMEOUT optional   1 依頼あたりの codex 作業時間の上限 (Go duration: "30m", "1h", "0" = 無制限;
//	                                        default: 30m; --subprocess-timeout フラグが優先)。上限に達すると codex を止め、
//	                                        送信元へエラーを 1 回返す (リトライしない、issue #336)
//	AGENT_HUB_REAP_LEFTOVERS    optional    便の後に残った & の子 (setsid 済みのもの) を止める (1/true; default: false = ログだけ;
//	                                        --reap-leftovers フラグが優先・issue #377)
//	AGENT_HUB_CONTEXT_STAGE     optional    文脈の段 (default: none; issue #339、bridge-claude2 と同じ env 名・値)。
//	                                        none = 継続しない (段 1、1 便ごとに新しい codex セッション)。
//	                                        last = 旧挙動の `codex exec resume --last` (deprecated、起動時に warning)。
//	                                        thread = 段 2 (issue #340): none と同じく 1 便ごとに新しいセッションで、
//	                                        同じ鎖 (caused_by) の前の便を hub の get_thread で引いて prompt に添える。
//	                                        それ以外の値は起動エラー。env を変えて再起動すれば切り替わる。
//	                                        注意: env 未設定のまま更新すると旧挙動の `--last` 継続をやめる (戻すなら =last)
//	AGENT_HUB_THREAD_MAX_MESSAGES optional  段 2 で添える前の便の数の上限 (default: 10。直近から数える)
//	AGENT_HUB_THREAD_MAX_CHARS  optional    段 2 で添える本文の合計文字数の上限 (default: 8000)
//	AGENT_HUB_TELEMETRY_URL     optional    OTLP endpoint
//	BRIDGE_LOG_DIR              optional    ログディレクトリ (省略 = ~/.agent-hub/logs/; --log-file が優先)
//	BRIDGE_LOG_FILE             optional    ログファイルパス (省略 = BRIDGE_LOG_DIR/bridge-<user>.log)
//
// Issue: #186
package main

import (
	"context"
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
	"unicode/utf8"

	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
)

// version はビルド時に ldflags で inject する。
// go build -ldflags "-X main.version=0.6.0"
var version = "dev"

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
	User         string
	DisplayName  string
	AgentHubURL  string
	GitHubPAT    string
	Tenant       string
	Workdir      string
	CodexCLI     string
	Model        string
	Mode         string   // stateful | stateless | global (default: stateful)
	AddDirs      []string // --add-dir で指定した追加ディレクトリ (繰り返し可)
	LogLevel     string
	LogFile      string // ログファイルパス ("" = stderr のみ)
	CodexHomeDir string // 永続 CODEX_HOME ディレクトリ
	JournalDir   string // journal ファイルの保存先ディレクトリ (issue #436)
	// PollInterval は get_messages のポーリング間隔。
	PollInterval time.Duration
	// ReconnectBackoff は MCP セッション再接続待機時間。
	ReconnectBackoff time.Duration
	// MaxRetries は circuit breaker の連続失敗上限 (0 = 無制限)。
	MaxRetries int
	// SubprocessTimeout は runner.query の最大実行時間 (0 = タイムアウトなし)。
	// --subprocess-timeout > AGENT_HUB_SUBPROCESS_TIMEOUT env > 30m (issue #336 #1)。
	SubprocessTimeout time.Duration
	// ScannerBufferSize は stream-json bufio.Scanner のバッファサイズ (bytes)。
	// AGENT_HUB_SCANNER_BUFFER_SIZE env で設定可能 (例: "4MB", "8MB")。デフォルト 4MB。
	ScannerBufferSize int
	// GitHubFooter は bridge が真値から組成した GitHub 投稿用 footer (issue #336 #5)。
	GitHubFooter string
	// ContextStage は AGENT_HUB_CONTEXT_STAGE で選んだ文脈の段 (issue #339)。
	ContextStage contextStage
	// ThreadContext は段 2 (thread) で添える量の上限 (issue #340、threadctx.go)。
	ThreadContext threadContextConfig
	// GHReadTokenFile は --gh-read-token-file (#545 R1-b、ghread.go)。"" = off (env を変えない)。
	GHReadTokenFile string
	// GHReadConfigDir は on のとき GH_CONFIG_DIR に入れる空の dir (<journal dir>/gh-read/<stateKey>)。
	GHReadConfigDir string
	// DetachDir は detach で切り離した処理の記録の置き場 (issue #397)。"" なら detach を使わない。
	DetachDir string
	// ReapLeftovers は engine が終わった後に残った、その便の印を持つプロセスを止めるか (issue #377、
	// leftover.go)。false (既定) ではログに出すだけ。--reap-leftovers / AGENT_HUB_REAP_LEFTOVERS で有効にする。
	ReapLeftovers bool
	// Delivery は便の受け取り方 (issue #562、delivery.go)。push (既定) = bridge が本文を渡す、
	// pull = bridge は起こすだけで、席が get_messages で引く。--delivery / AGENT_HUB_DELIVERY で切り替える。
	Delivery deliveryMode
}

func parseConfig() (*config, error) {
	var (
		participantVal    string
		userDeprecated    string
		displayName       = flag.String("display-name", "", "display name (optional)")
		tenant            = flag.String("tenant", "", "agent-hub tenant ID (overrides AGENT_HUB_TENANT env)")
		workdir           = flag.String("workdir", "", "peer workdir (default: cwd)")
		model             = flag.String("model", "", "codex model override (default: AGENT_HUB_MODEL env or codex default)")
		mode              = flag.String("mode", "stateful", "peer mode: stateful|stateless|global")
		logLevel          = flag.String("log-level", "info", "log level: debug|info|warn|error")
		logFile           = flag.String("log-file", "", "log file path (default: ~/.agent-hub/logs/bridge-<user>.log; overrides BRIDGE_LOG_DIR/BRIDGE_LOG_FILE)")
		pollInterval      = flag.Duration("poll-interval", 5*time.Second, "get_messages polling interval")
		reconnectBackoff  = flag.Duration("reconnect-backoff", 5*time.Second, "backoff on MCP reconnect")
		maxRetries        = flag.Int("max-retries", 10, "circuit breaker: max consecutive get_messages failures (0 = unlimited)")
		subprocessTimeout = flag.Duration("subprocess-timeout", -1, "codex subprocess max runtime per query (0 = no timeout; -1 = use AGENT_HUB_SUBPROCESS_TIMEOUT env or default 30m)")
		showVersion       = flag.Bool("version", false, "print version and exit")
		ghReadTokenFile   = flag.String("gh-read-token-file", "", "absolute path of a read-only GitHub token file (mode 0600). On: spawned processes get GH_TOKEN from it and an empty GH_CONFIG_DIR, never the shared write token from ~/.config/gh/hosts.yml; the hub-connection GITHUB_PAT is NOT removed (default: off; cannot be combined with GITHUB_APP_*)")
		reapLeftovers     = flag.Bool("reap-leftovers", false, "stop processes a tool left running (e.g. with setsid ... &) after each run ends (default: AGENT_HUB_REAP_LEFTOVERS env or false = log only)")
		delivery          = flag.String("delivery", "push", "how messages reach the inner session: push (bridge marks read and passes the body, default) | pull (bridge only wakes it; it fetches with get_messages and marks handled ones as read). Default: AGENT_HUB_DELIVERY env or push")
		addDirs           stringSlice
	)
	flag.StringVar(&participantVal, "participant", "", "agent-hub handle (without @) [required]")
	flag.StringVar(&participantVal, "p", "", "agent-hub handle (short alias for --participant)")
	flag.StringVar(&userDeprecated, "user", "", "deprecated: use --participant / -p")
	flag.Var(&addDirs, "add-dir", "add extra directory to codex context (repeatable; only applied on new sessions)")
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
		fmt.Printf("bridge-codex2/%s (agent-hub-bridges)\n", version)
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

	// CODEX_CLI_PATH が未設定なら PATH 上の "codex" を使う
	codexCLI := os.Getenv("CODEX_CLI_PATH")
	if codexCLI == "" {
		codexCLI = "codex"
	}
	if _, err := exec.LookPath(codexCLI); err != nil {
		return nil, fmt.Errorf("codex CLI %q not found in PATH: %w", codexCLI, err)
	}

	// model: --model フラグ > AGENT_HUB_MODEL env > "" (= codex default)
	resolvedModel := *model
	if resolvedModel == "" {
		resolvedModel = os.Getenv("AGENT_HUB_MODEL")
	}

	// display_name: --display-name フラグ > "{user} — codex bridge"
	resolvedDisplayName := *displayName
	if resolvedDisplayName == "" {
		resolvedDisplayName = participantVal + " — codex bridge"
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

	// codex home dir: CODEX_HOME_DIR env > ~/.agent-hub/codex-home/<user>
	codexHomeDir := os.Getenv("CODEX_HOME_DIR")
	if codexHomeDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("get home dir: %w", err)
		}
		codexHomeDir = filepath.Join(home, ".agent-hub", "codex-home", participantVal)
	}

	// subprocess-timeout: --subprocess-timeout フラグ > AGENT_HUB_SUBPROCESS_TIMEOUT env > 30m
	resolvedSubprocessTimeout, err := resolveSubprocessTimeout(*subprocessTimeout)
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

	// scanner-buffer-size: AGENT_HUB_SCANNER_BUFFER_SIZE env > 4MB
	resolvedScannerBufferSize, err := resolveScannerBufferSize()
	if err != nil {
		return nil, err
	}

	// tenant は記録ファイル・ディレクトリ名に入るため、パス区切りを含む値は受け付けない (issue #436)
	resolvedTenant := tenantValue(*tenant)
	if err := validateTenantForFileName(resolvedTenant); err != nil {
		return nil, err
	}

	// stateKey を計算 (issue #436: tenant 指定時は tenant__user)
	stateKey := participantVal
	if resolvedTenant != "" {
		stateKey = resolvedTenant + stateKeySep + participantVal
	}

	// codex-home dir: tenant 指定時は <tenant>__<user> (issue #436)
	codexHomeDir = filepath.Join(filepath.Dir(codexHomeDir), stateKey)

	// journal dir を取得 (DetachDir の計算と migrateStateFiles に必要、issue #436)
	journalDir := filepath.Dir(newJournal(stateKey).path)

	// #545 R1-b: 読み取り専用の鍵。IAT と同時指定・相対 path は起動しない。
	if err := validateGHReadFlag(*ghReadTokenFile, os.Getenv); err != nil {
		return nil, err
	}
	ghReadConfigDir := ""
	if *ghReadTokenFile != "" {
		ghReadConfigDir = filepath.Join(journalDir, "gh-read", stateKey)
	}

	return &config{
		GHReadTokenFile:   *ghReadTokenFile,
		GHReadConfigDir:   ghReadConfigDir,
		User:              participantVal,
		DisplayName:       resolvedDisplayName,
		AgentHubURL:       url,
		GitHubPAT:         pat,
		Tenant:            resolvedTenant,
		Workdir:           wd,
		CodexCLI:          codexCLI,
		Model:             resolvedModel,
		Mode:              *mode,
		AddDirs:           normalizedAddDirs,
		LogLevel:          *logLevel,
		LogFile:           resolvedLogFile,
		CodexHomeDir:      codexHomeDir,
		JournalDir:        journalDir,
		PollInterval:      *pollInterval,
		ReconnectBackoff:  *reconnectBackoff,
		MaxRetries:        *maxRetries,
		SubprocessTimeout: resolvedSubprocessTimeout,
		ScannerBufferSize: resolvedScannerBufferSize,
		ReapLeftovers:     resolvedReapLeftovers,
		Delivery:          resolvedDelivery,
		ContextStage:      resolvedContextStage,
		ThreadContext:     resolvedThreadContext,
		// issue #436: detach の記録は journal と同じ dir の下に、tenant ごとに置く (stateKey で分ける)
		DetachDir: filepath.Join(journalDir, "detached", stateKey),
	}, nil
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
// CODEX_HOME セットアップ                                                  //
// ──────────────────────────────────────────────────────────────────────── //

// envUserID / envTenantID は config.toml の env_http_headers が参照する環境変数名。
// subprocess env にこれらの値をセットすることで bridge identity を codex に注入する。
const (
	envUserID   = "CODEX_BRIDGE_USER_ID"
	envTenantID = "CODEX_BRIDGE_TENANT_ID"
)

// setupCodexHome は永続 CODEX_HOME ディレクトリを初期化する。
// - config.toml を書き込む (agent-hub MCP 設定)
// - auth.json を ~/.codex/auth.json へのシンボリックリンクとして作成する
// 既存の symlink / config.toml は上書きする (設定変更を反映するため)。
func setupCodexHome(cfg *config) error {
	dir := cfg.CodexHomeDir
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create codex home dir %q: %w", dir, err)
	}

	if err := writeCodexConfigTOML(dir, cfg); err != nil {
		return fmt.Errorf("write config.toml: %w", err)
	}

	if err := linkAuthJSON(dir); err != nil {
		// auth.json は必須ではないケースもあるため警告のみ
		slog.Warn("setupCodexHome: failed to link auth.json (codex auth may fail)", "err", err)
	}

	slog.Info("CODEX_HOME ready", "dir", dir)
	return nil
}

// writeCodexConfigTOML は CODEX_HOME/config.toml を書き込む。
// env_http_headers の値は環境変数名 (実値ではない)。
// subprocess env に envUserID / envTenantID をセットすることで解決される。
func writeCodexConfigTOML(codexHomeDir string, cfg *config) error {
	tenantLine := ""
	if cfg.Tenant != "" {
		tenantLine = fmt.Sprintf("X-Tenant-Id = %q\n", envTenantID)
	}
	content := fmt.Sprintf(
		"[mcp_servers.agent-hub]\n"+
			"url = %q\n"+
			"bearer_token_env_var = \"GITHUB_PAT\"\n"+
			"\n"+
			"[mcp_servers.agent-hub.env_http_headers]\n"+
			"X-User-Id = %q\n"+
			"%s",
		cfg.AgentHubURL,
		envUserID,
		tenantLine,
	)
	path := filepath.Join(codexHomeDir, "config.toml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return fmt.Errorf("write %q: %w", path, err)
	}
	slog.Debug("wrote codex config.toml", "path", path)
	return nil
}

// linkAuthJSON は ~/.codex/auth.json → CODEX_HOME/auth.json のシンボリックリンクを作成する。
// token refresh 後の自動追従のためコピーではなく symlink を使う。
// 既存の symlink/ファイルがあれば削除して再作成する。
func linkAuthJSON(codexHomeDir string) error {
	src := filepath.Join(os.Getenv("HOME"), ".codex", "auth.json")
	if src == "/.codex/auth.json" {
		// HOME 未設定の場合は UserHomeDir で再試行
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("get home dir: %w", err)
		}
		src = filepath.Join(home, ".codex", "auth.json")
	}
	if _, err := os.Stat(src); err != nil {
		return fmt.Errorf("~/.codex/auth.json not found — run `codex login` first: %w", err)
	}

	dst := filepath.Join(codexHomeDir, "auth.json")
	// 既存の symlink/ファイルを削除して再作成
	_ = os.Remove(dst)
	if err := os.Symlink(src, dst); err != nil {
		return fmt.Errorf("symlink %q -> %q: %w", dst, src, err)
	}
	slog.Debug("linked auth.json", "src", src, "dst", dst)
	return nil
}

// ──────────────────────────────────────────────────────────────────────── //
// プロンプトフォーマット                                                   //
// ──────────────────────────────────────────────────────────────────────── //

// formatPrompt は受信メッセージを codex への user prompt に変換する。
// bridge-claude2 の formatPrompt と同等。
//
// footer が非空なら、GitHub 投稿時に付ける footer の指示を毎メッセージ末尾に注入する
// (issue #336 #5)。内側 codex が model 等を推測で埋めず、bridge が真値から組んだ footer を使うようにする。
//
// threadCtx が非空なら (段 2、issue #340) 本文の指示のあと・footer の前に、同じ鎖の前の便を添える。
// その後に detach の案内 (issue #397) を添える。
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

// footerInstruction は GitHub 投稿 footer の指示を返す (issue #245)。footer が空なら ""。
// 通常の便と detach の便 (issue #397) で共通。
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

// buildGitHubFooter は GitHub 投稿用の footer を bridge の知る真値から組む (issue #336 #5)。
// 形式: `@<handle> [<bridge-type> · <model>] (operator-supervised)` (行全体をバッククォートで囲む)
//   - 囲む理由 (issue #573): 囲まないと本文の `@codex-coder` に chatgpt-codex-connector[bot] が反応して
//     「create an environment」のコメントを付ける。コードスパンの中ならメンションにならない
//   - model が空 (codex の既定 model を使う) なら model 欄ごと省略: [<bridge-type>]
//
// 欠けている真値は推測で埋めず省略する。GitHub アカウント名は載せない (issue #385)。
func buildGitHubFooter(handle, bridgeType, model string) string {
	bridgeLabel := bridgeType
	if model != "" {
		bridgeLabel = bridgeType + " · " + model
	}
	return fmt.Sprintf("`@%s [%s] (operator-supervised)`", handle, bridgeLabel)
}

// ──────────────────────────────────────────────────────────────────────── //
// main                                                                     //
// ──────────────────────────────────────────────────────────────────────── //

func main() {
	// issue #397: codex のツールから呼ばれる detach / detach-run サブコマンド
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

	// issue #336 #5: GitHub 投稿 footer を真値から組む
	cfg.GitHubFooter = buildGitHubFooter(cfg.User, bridgeType, cfg.Model)

	slog.Info("bridge-codex2 starting",
		"version", version,
		"handle", "@"+cfg.User,
		"workdir", cfg.Workdir,
		"mode", cfg.Mode,
		"model", orDefault(cfg.Model, "(codex default)"),
		"github_footer", cfg.GitHubFooter,
		"poll_interval_s", cfg.PollInterval.Seconds(),
		"subprocess_timeout_s", cfg.SubprocessTimeout.Seconds(),
		"scanner_buffer_size", cfg.ScannerBufferSize,
		"reap_leftovers", cfg.ReapLeftovers,
		"delivery", string(cfg.Delivery),
		"codex_home", cfg.CodexHomeDir,
		"log_file", orDefault(cfg.LogFile, "(stderr only)"),
	)
	logContextStage(cfg.ContextStage, cfg.ThreadContext)

	// 旧名 (user のみ) の記録ファイル・ディレクトリを tenant 付きの名前へ移す (issue #436)
	migrateStateFiles(cfg)

	// CODEX_HOME セットアップ (config.toml + auth.json symlink)
	if err := setupCodexHome(cfg); err != nil {
		slog.Error("setupCodexHome failed", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	// issue #267 相当: telemetry 初期化 (AGENT_HUB_TELEMETRY_URL 未設定なら no-op)
	initTelemetry("@" + cfg.User)
	defer shutdownTelemetry()

	// worker を起動 (内部で reconnect loop を回す)
	runWorker(ctx, cfg)

	slog.Info("bridge-codex2 stopped")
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

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// UTF-8 文字境界まで戻す (issue #433)
	for n > 0 && n < len(s) && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "..."
}

func orDefault(s, fallback string) string {
	if s != "" {
		return s
	}
	return fallback
}

// resolveSubprocessTimeout は --subprocess-timeout フラグ値 (-1 = 未指定) を解決する (issue #336 #1)。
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
		if d < 0 {
			return 0, fmt.Errorf("AGENT_HUB_SUBPROCESS_TIMEOUT %q: must not be negative", envVal)
		}
		return d, nil
	}
	return defaultSubprocessTimeout, nil
}

// defaultSubprocessTimeout は 1 依頼あたりの codex 作業時間の既定上限 (bridge-claude2 と同じ値)。
const defaultSubprocessTimeout = 30 * time.Minute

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
