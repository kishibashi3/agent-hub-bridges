// runner.go — codexRunner (on-demand subprocess モード)
//
// bridge-claude2 の claudeRunner に相当するが、claude CLI の代わりに
// codex CLI を使う。subprocess の寿命は 1 query に限定する (on-demand)。
//
// 文脈の段 (AGENT_HUB_CONTEXT_STAGE、issue #339、contextstage.go):
//   - none (既定、段 1): 毎回 `codex exec ... -` で新規セッション。marker file は読まず書かない
//   - last (deprecated): 旧挙動のセッション継続
//   - 初回: `codex exec ... -` でプロンプトを stdin から渡す (新規セッション)
//   - 2回目以降: `codex exec resume --last ... -` で最新セッションを継続
//   - セッション状態は CODEX_HOME (永続ディレクトリ) に保存されるため bridge 再起動後も継続可能
//   - hasSession フラグ: 起動時に CODEX_HOME 内の marker file を確認、実行成功後に書き込む
//
// プロンプト受け渡し:
//   - `-` を引数に渡して stdin 経由でプロンプトを渡す (長いプロンプトに対応)
//   - agent-hub MCP config は CODEX_HOME/config.toml 経由で codex に渡す
//   - identity env vars (CODEX_BRIDGE_USER_ID / CODEX_BRIDGE_TENANT_ID) を subprocess env にセット
//
// Issue: #186
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/kishibashi3/agent-hub-sdk/go/bridge"
)

const sessionMarkerFile = ".bridge_has_session"

// errSubprocessTimeout は SubprocessTimeout によって subprocess が kill されたことを示す sentinel
// (issue #336 #1)。SIGTERM による context.Canceled とは区別する。
var errSubprocessTimeout = errors.New("subprocess timeout")

// agentHubMCPServer は CODEX_HOME/config.toml の `[mcp_servers.agent-hub]` の名前。
// `codex exec --json` の mcp_tool_call イベントの server 欄にこの名前が入る。
const agentHubMCPServer = "agent-hub"

// codexEvent は codex --json JSONL 出力の 1 イベント。
// 全フィールドを網羅する必要はなく、activity tracking と返信検知に必要な部分のみ定義する。
type codexEvent struct {
	Type     string      `json:"type"`
	ThreadID string      `json:"thread_id,omitempty"` // thread.started
	Usage    *codexUsage `json:"usage,omitempty"`     // turn.completed
	Item     *codexItem  `json:"item,omitempty"`
}

// codexItem は `item.started` / `item.completed` イベントの item (codex CLI 0.163.0 で確認)。
// MCP ツール呼び出しは type="mcp_tool_call" で、完了時の status は "completed" / "failed"。
type codexItem struct {
	ID        string          `json:"id,omitempty"`
	Type      string          `json:"type"`
	Command   string          `json:"command,omitempty"`
	Server    string          `json:"server,omitempty"`
	Tool      string          `json:"tool,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Status    string          `json:"status,omitempty"`
	Changes   []codexChange   `json:"changes,omitempty"` // file_change
	Query     string          `json:"query,omitempty"`   // web_search
}

type codexChange struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
}

// repliedCausedBy は ev が agent-hub の send_message の成功完了なら arguments.caused_by を返す
// (issue #336 #4)。成功完了でない・caused_by が無い場合は "" と false を返す。
func repliedCausedBy(ev codexEvent) (string, bool) {
	if ev.Type != "item.completed" || ev.Item == nil {
		return "", false
	}
	it := ev.Item
	if it.Type != "mcp_tool_call" || it.Server != agentHubMCPServer ||
		it.Tool != "send_message" || it.Status != "completed" {
		return "", false
	}
	var args struct {
		CausedBy string `json:"caused_by"`
	}
	if err := json.Unmarshal(it.Arguments, &args); err != nil || args.CausedBy == "" {
		return "", false
	}
	return args.CausedBy, true
}

// codexRunner は codex CLI subprocess の設定を保持する。
// on-demand モードでは subprocess はフィールドとして保持せず、
// query() が呼ばれるたびに新しい subprocess を spawn する。
type codexRunner struct {
	cfg           *config
	hasSession    bool   // true = 継続すべき session が CODEX_HOME に存在する
	sessionMarker string // hasSession を永続化する marker file のパス
	// autoReply は auto エラー返信の送信元別 cooldown (issue #336 #3)。
	autoReply *autoReplyLimiter
	// innerReplied は内側 codex が先回りで返信した inbound ID 集合 (issue #336 #4)。
	innerReplied *innerRepliedSet
	// rootStore は段 3 (issue #341) の root → sessionEntry 対応表。段 3 以外では nil。
	rootStore *rootSessionStore
	// currentRootResult は段 3 で現在処理中のメッセージの root session 情報。
	// query() の前に設定され、query() の後に対応表更新で参照される。
	currentRootResult *rootSessionResult
	// lastUsage は最後に query() で得られた usage。段 3 の対応表更新で使う。
	lastUsage queryUsage
}

// newCodexRunner は codexRunner を生成する。
// 段が last または root のときに継続処理を初期化する。
// - last: CODEX_HOME 内の marker file が存在すれば hasSession = true
// - root: rootSessionStore を読み込む
func newCodexRunner(cfg *config) *codexRunner {
	marker := filepath.Join(cfg.CodexHomeDir, sessionMarkerFile)
	r := &codexRunner{
		cfg:           cfg,
		sessionMarker: marker,
		autoReply:     newAutoReplyLimiter(autoReplyCooldown),
		innerReplied:  newInnerRepliedSet(),
	}
	if !r.continuesSession() {
		slog.Info("runner: context stage " + string(cfg.ContextStage) + " — every message starts a new codex session")
		return r
	}

	// 段 3: rootSessionStore を読み込む
	if cfg.ContextStage == bridge.ContextStageRoot {
		r.rootStore = loadRootSessionStore(cfg.CodexHomeDir)
		return r
	}

	// 段 last: marker file を確認
	if _, err := os.Stat(marker); err == nil {
		r.hasSession = true
		slog.Info("runner: previous session detected — will resume with --last", "marker", marker)
	} else {
		slog.Info("runner: no previous session — first exec will create a new session")
	}
	return r
}

// restart は on-demand モードでは no-op。
// CommandRouter の /restart ハンドラから呼ばれる。
func (r *codexRunner) restart(_ context.Context) error {
	slog.Info("runner: /restart — on-demand mode, no persistent subprocess to restart")
	return nil
}

// query は user prompt を codex に送り、subprocess 完了を待つ。
// メッセージ受信ごとに新しい subprocess を spawn し、完了後に終了させる (on-demand)。
// 返り値の queryUsage は telemetry.emitSpan に渡す (token 数は usage.go を参照)。
func (r *codexRunner) query(ctx context.Context, prompt, _ string, tracker *activityTracker) (queryUsage, error) {
	queryCtx := ctx
	if r.cfg.SubprocessTimeout > 0 {
		var cancel context.CancelFunc
		queryCtx, cancel = context.WithTimeout(ctx, r.cfg.SubprocessTimeout)
		defer cancel()
	}

	args := r.buildArgs()
	cmd := exec.CommandContext(queryCtx, r.cfg.CodexCLI, args...)
	cmd.Dir = r.cfg.Workdir
	cmd.Stderr = os.Stderr
	// issue #377: 便ごとの印。engine が終わった後、これを持って残っているものを bridge.ReapLeftovers が探す。
	// 親環境の同名の値は消してから付ける。
	runID := bridge.NewEngineRunID(r.cfg.User)
	cmd.Env = append(bridge.EnvWithout(r.buildEnv(), bridge.EngineRunEnv), bridge.EngineRunEnvEntry(runID))
	// issue #397: ターンを越える処理を detach で切り離せるよう、置き場と依頼を渡す
	cmd.Env = append(cmd.Env, r.detachEnv(ctx)...)
	// issue #336 #1: 上限到達・停止で kill するときは wrapper だけでなく子孫ごと止める (proctree.go)
	cmd.SysProcAttr = bridge.NewProcessGroupAttr()
	cmd.Cancel = func() error { return bridge.KillProcessTree(cmd.Process.Pid) }

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return queryUsage{IsError: true}, fmt.Errorf("runner: stdin pipe: %w", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		stdinPipe.Close()
		return queryUsage{IsError: true}, fmt.Errorf("runner: stdout pipe: %w", err)
	}
	if err := bridge.StartProcess(cmd); err != nil {
		stdinPipe.Close()
		return queryUsage{IsError: true}, fmt.Errorf("runner: start codex subprocess: %w", err)
	}
	// issue #377: ここから後のどの return も cmd.Wait() の後なので、engine が終わってから回収する
	defer bridge.ReapLeftovers(runID, r.cfg.ReapLeftovers)

	pid := cmd.Process.Pid
	mode := "new-session"
	if r.hasSession {
		mode = "resume"
	}
	slog.Info("runner: codex subprocess started", "pid", pid, "mode", mode)

	// subprocess が active であることを tracker に通知
	if tracker != nil {
		tracker.markActive()
	}

	// プロンプトを stdin に書き込み、EOF を送って codex に処理を開始させる
	if _, err := fmt.Fprintln(stdinPipe, prompt); err != nil {
		stdinPipe.Close()
		_ = cmd.Wait()
		return queryUsage{IsError: true}, fmt.Errorf("runner: write prompt to stdin: %w", err)
	}
	stdinPipe.Close()

	// stdout (JSONL) を読み取りながら activity tracking を行う
	usage := r.readOutput(queryCtx, stdoutPipe, tracker)
	r.applyTurnUsage(&usage, len(args) > 1 && args[1] == "resume")

	// issue #341: 段 3 の対応表更新のため、usage を記録する (エラー時も記録する)。
	r.lastUsage = usage

	if err := cmd.Wait(); err != nil {
		usage.IsError = true
		slog.Error("runner: codex subprocess exited with error", "pid", pid, "err", err)
		// issue #336 #1: 上限到達による kill は sentinel で区別する (親 ctx のキャンセルは除く)
		if ctx.Err() == nil && errors.Is(queryCtx.Err(), context.DeadlineExceeded) {
			return usage, fmt.Errorf("codex subprocess killed (SubprocessTimeout=%s, pid=%d): %w",
				r.cfg.SubprocessTimeout, pid, errSubprocessTimeout)
		}
		return usage, fmt.Errorf("codex subprocess error (pid=%d): %w", pid, err)
	}

	slog.Info("runner: codex subprocess finished", "pid", pid)

	// 成功: 次回から resume を使えるようにする (段 last のみ)
	if r.cfg.ContextStage == bridge.ContextStageLast {
		r.markSessionExists()
	}

	return usage, nil
}

// continuesSession は codex のセッションを便をまたいで継続する段 (last / root) かを返す。
func (r *codexRunner) continuesSession() bool {
	return r.cfg.ContextStage == bridge.ContextStageLast || r.cfg.ContextStage == bridge.ContextStageRoot
}

// buildArgs は段と session 状態に応じて codex CLI 引数を組み立てる。
// - 段 3 (root): currentRootResult.SessionID があれば resume
// - 段 last: hasSession があれば resume --last
// - それ以外: 新規セッション (exec)
func (r *codexRunner) buildArgs() []string {
	// 段 3: rootStore から SessionID を取得
	if r.cfg.ContextStage == bridge.ContextStageRoot && r.currentRootResult != nil && r.currentRootResult.SessionID != "" {
		return r.buildResumeArgsForRoot(r.currentRootResult.SessionID)
	}
	// 段 last: hasSession があれば --last で resume
	if r.cfg.ContextStage == bridge.ContextStageLast && r.hasSession {
		return r.buildResumeArgs()
	}
	return r.buildExecArgs()
}

// buildExecArgs は新規セッション用の引数を組み立てる。
//
//	codex exec --dangerously-bypass-approvals-and-sandbox --skip-git-repo-check --json
//	           -C <workdir> [--add-dir <dir>]... [-m <model>] -
func (r *codexRunner) buildExecArgs() []string {
	args := []string{
		"exec",
		"--dangerously-bypass-approvals-and-sandbox",
		"--skip-git-repo-check",
		"--json",
		"-C", r.cfg.Workdir,
	}
	if r.cfg.Model != "" {
		args = append(args, "-m", r.cfg.Model)
	}
	for _, dir := range r.cfg.AddDirs {
		args = append(args, "--add-dir", dir)
	}
	args = append(args, "-") // stdin からプロンプトを読む
	return args
}

// buildResumeArgs は継続セッション用の引数を組み立てる。
//
//	codex exec resume --last --dangerously-bypass-approvals-and-sandbox --skip-git-repo-check --json [-m <model>] -
//
// resume サブコマンドは -C / --add-dir をサポートしないが、cmd.Dir で workdir を指定するため問題なし。
func (r *codexRunner) buildResumeArgs() []string {
	args := []string{
		"exec", "resume", "--last",
		"--dangerously-bypass-approvals-and-sandbox",
		"--skip-git-repo-check",
		"--json",
	}
	if r.cfg.Model != "" {
		args = append(args, "-m", r.cfg.Model)
	}
	args = append(args, "-") // stdin からプロンプトを読む
	return args
}

// buildResumeArgsForRoot は段 3 (root) 用の resume 引数を組み立てる。
//
//	codex exec resume <session_id> --dangerously-bypass-approvals-and-sandbox --skip-git-repo-check --json [-m <model>] -
//
// 指定された session_id で resume する。resume サブコマンドは -C / --add-dir をサポートしないが、
// cmd.Dir で workdir を指定するため問題なし。
func (r *codexRunner) buildResumeArgsForRoot(sessionID string) []string {
	args := []string{
		"exec", "resume", sessionID,
		"--dangerously-bypass-approvals-and-sandbox",
		"--skip-git-repo-check",
		"--json",
	}
	if r.cfg.Model != "" {
		args = append(args, "-m", r.cfg.Model)
	}
	args = append(args, "-") // stdin からプロンプトを読む
	return args
}

// buildEnv は subprocess に渡す環境変数を組み立てる。
//
// CODEX_HOME を永続ディレクトリで上書きし、bridge identity 変数をセットする。
// config.toml の env_http_headers はこれらの変数名を参照して値を解決する。
func (r *codexRunner) buildEnv() []string {
	env := os.Environ()
	// 既存の CODEX_HOME / identity 変数を上書きするためマップを作る
	overrides := map[string]string{
		"CODEX_HOME": r.cfg.CodexHomeDir,
		envUserID:    r.cfg.User,
		"GITHUB_PAT": r.cfg.GitHubPAT,
	}
	if r.cfg.Tenant != "" {
		overrides[envTenantID] = r.cfg.Tenant
	}

	// 既存 env の中で上書き対象のキーを置換
	result := make([]string, 0, len(env)+len(overrides))
	replaced := make(map[string]bool)
	for _, kv := range env {
		for k, v := range overrides {
			if before, _, found := strings.Cut(kv, "="); found && before == k {
				kv = k + "=" + v
				replaced[k] = true
				break
			}
		}
		result = append(result, kv)
	}
	// 既存 env になかったキーを追加
	for k, v := range overrides {
		if !replaced[k] {
			result = append(result, k+"="+v)
		}
	}
	// #545 R1-b: --gh-read-token-file が on なら、GH_TOKEN を読み取り専用の鍵に差し替える。
	return applyGHRead(result, r.cfg.GHReadTokenFile, r.cfg.GHReadConfigDir)
}

// readOutput は codex --json JSONL 出力を読み取り、activity tracking を行う。
// subprocess が exit するまでブロックする。
// 1 行がバッファ上限を超えても読み取りは止めない (読み捨てて続ける。scanner.go、issue #302)。
//
// ctx キャンセル時は scanner.Scan() を即抜けするが、stdout の残データを drain しない。
// subprocess 側はパイプバッファが詰まると write ブロックまたは SIGPIPE で hang する恐れがある。
// cmd.Wait() はその後も呼ばれるため、subprocess が自己終了しない場合は
// SubprocessTimeout (WithTimeout) による強制終了に委ねる設計。
func (r *codexRunner) readOutput(ctx context.Context, stdout io.Reader, tracker *activityTracker) queryUsage {
	var usage queryUsage
	scanner := newStreamScanner(stdout, r.cfg.ScannerBufferSize)
	var cmds unfinishedCommands
	var tools toolTracker

	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return usage
		default:
		}

		line := scanner.Text()
		if line == "" {
			continue
		}

		var ev codexEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			slog.Debug("runner: codex JSONL parse skip", "line", bridge.Truncate(line, 120))
			continue
		}

		slog.Debug("runner: codex event", "type", ev.Type)

		// issue #336 #4: 内側 codex の send_message 成功を記録する
		if causedBy, ok := repliedCausedBy(ev); ok {
			usage.RepliedCausedBy = append(usage.RepliedCausedBy, causedBy)
		}

		// issue #397: 始まったまま終わっていないコマンドを数える
		cmds.observe(ev)

		// issue #512: child span 用の tool 記録と token usage
		tools.observe(ev, time.Now(), &usage.ToolUses)
		switch {
		case ev.Type == "thread.started":
			usage.ThreadID = ev.ThreadID
		case ev.Type == "turn.completed" && ev.Usage != nil:
			usage.threadTotal = ev.Usage
		}

		// agent 系イベントで tracker を更新
		switch ev.Type {
		case "agent_message", "message", "reasoning", "tool_call", "tool_result":
			if tracker != nil {
				tracker.markActive()
			}
		}
	}

	if err := scanner.Err(); err != nil {
		slog.Warn("runner: codex stdout scan error", "err", err)
	}
	// issue #397: 出力を最後まで読んだ時点で終わっていないコマンドは、codex の終了と一緒に止まる
	usage.UnfinishedCommands = cmds.remaining()
	// issue #433: 読み捨てた行数を記録 (完了を見落とした可能性があるため、通知の文言を弱める)
	usage.SkippedLines = scanner.SkippedLines()
	return usage
}

// unfinishedCommands は command_execution の item.started を数え、item.completed で外す (issue #397)。
//
// codex はコマンドが終わる前にモデルがターンを終えると、codex の終了時にそのコマンドを止める
// (codex CLI 0.163.0 の実機確認、#397)。そのとき JSONL には item.started (in_progress) だけが
// 出て、item.completed は出ないまま turn.completed になる。
type unfinishedCommands struct {
	order []string          // item.started の順の id
	cmd   map[string]string // 終わっていないコマンドの id → command
}

func (u *unfinishedCommands) observe(ev codexEvent) {
	if ev.Item == nil || ev.Item.Type != "command_execution" || ev.Item.ID == "" {
		return
	}
	switch ev.Type {
	case "item.started":
		if u.cmd == nil {
			u.cmd = make(map[string]string)
		}
		if _, ok := u.cmd[ev.Item.ID]; !ok {
			u.order = append(u.order, ev.Item.ID)
		}
		u.cmd[ev.Item.ID] = ev.Item.Command
	case "item.completed":
		delete(u.cmd, ev.Item.ID)
	}
}

// remaining は終わっていないコマンドを始まった順に返す。
func (u *unfinishedCommands) remaining() []string {
	var out []string
	for _, id := range u.order {
		if c, ok := u.cmd[id]; ok {
			out = append(out, c)
		}
	}
	return out
}

// markSessionExists は session marker file を書き込む。
// 次回起動時に hasSession = true で初期化できるようにする。
func (r *codexRunner) markSessionExists() {
	if r.hasSession {
		return
	}
	ts := time.Now().UTC().Format(time.RFC3339)
	if err := os.WriteFile(r.sessionMarker, []byte(ts+"\n"), 0o600); err != nil {
		slog.Warn("runner: failed to write session marker", "path", r.sessionMarker, "err", err)
		return
	}
	r.hasSession = true
	slog.Info("runner: session marker written — next startup will resume", "path", r.sessionMarker)
}

// inboundKey は ctx に処理中の依頼 (依頼主と message ID) を載せるキー (issue #397)。
type inboundKey struct{}

type inboundInfo struct {
	Session  string // 依頼主 (detach の便の宛先)
	CausedBy string // 処理中の依頼の message ID
}

// withInbound は処理中の依頼を ctx に載せる。query が detach 用の env に使う。
func withInbound(ctx context.Context, session, causedBy string) context.Context {
	return context.WithValue(ctx, inboundKey{}, inboundInfo{Session: session, CausedBy: causedBy})
}

// detachEnv は codex に渡す detach 用の env を返す (issue #397)。
// detach の置き場・依頼は分かるときだけ付ける。
func (r *codexRunner) detachEnv(ctx context.Context) []string {
	if r.cfg.DetachDir == "" {
		return nil
	}
	var env []string
	if exe, err := os.Executable(); err == nil {
		env = append(env, bridge.DetachBinEnv+"="+exe)
	}
	env = append(env, bridge.DetachDirEnv+"="+r.cfg.DetachDir)
	if in, ok := ctx.Value(inboundKey{}).(inboundInfo); ok {
		env = append(env, bridge.DetachSessionEnv+"="+in.Session, bridge.DetachCausedByEnv+"="+in.CausedBy)
	}
	return env
}
