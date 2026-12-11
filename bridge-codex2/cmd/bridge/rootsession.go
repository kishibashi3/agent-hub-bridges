// rootsession.go — 文脈の段 3: 鎖の root ごとに engine セッションを resume する (issue #341)
//
// 段 3 (AGENT_HUB_CONTEXT_STAGE=root) のときだけ動く。便ごとに:
//
//  1. caused_by が空なら hub を呼ばない (この便が鎖の root なので対応表のキーは便 ID そのもの)
//  2. caused_by が空でなければ get_thread(便 ID, limit=1) で root を取得
//  3. 対応表 (root → sessionEntry) から SessionID と累積 token を取得
//  4. 累積 token がガード条件を超えていれば段 2 に fall back
//  5. 超えていなければ対応表の SessionID で resume
//
// get_thread が error を返したら、段 2 と同じ動作 (文脈を添えるが resume しない)。
//
// 対応表は JSON ファイル (CODEX_HOME/.bridge_root_sessions.json) に永続化する。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
	"github.com/kishibashi3/agent-hub-sdk/go/bridge"
)

const (
	// rootSessionStoreFile は対応表を永続化する JSON ファイル名。
	rootSessionStoreFile = ".bridge_root_sessions.json"
	// tokenThreshold は累積入力 token の閾値。超えたら段 2 に fall back する。
	// codex の窓は約 1M token (実測)。80% で段 2 に落とす。
	tokenThreshold = 800_000
	// getRootTimeout は get_thread 1 回の待ち時間。超えたら段 2 に fall back。
	getRootTimeout = 10 * time.Second
)

// sessionEntry は対応表の値。
type sessionEntry struct {
	SessionID        string    `json:"session_id"`
	CumulativeTokens int       `json:"cumulative_tokens"`
	LastUsedAt       time.Time `json:"last_used_at"`
	LastCompletedMsg string    `json:"last_completed_msg"` // gap 検出用
}

// rootSessionStore は対応表 (root → sessionEntry) を管理する。
type rootSessionStore struct {
	path     string
	sessions map[string]sessionEntry
}

// loadRootSessionStore は対応表を JSON ファイルから読み込む。
// ファイルが無い / 破損している場合は空の map で開始。
func loadRootSessionStore(codexHomeDir string) *rootSessionStore {
	path := filepath.Join(codexHomeDir, rootSessionStoreFile)
	store := &rootSessionStore{
		path:     path,
		sessions: make(map[string]sessionEntry),
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("root session store: failed to read", "path", path, "error", err)
		}
		return store
	}
	if err := json.Unmarshal(data, &store.sessions); err != nil {
		slog.Warn("root session store: failed to unmarshal", "path", path, "error", err)
		store.sessions = make(map[string]sessionEntry)
	}
	slog.Info("root session store: loaded", "path", path, "entries", len(store.sessions))
	return store
}

// save は対応表を JSON ファイルに保存する。
func (s *rootSessionStore) save() error {
	data, err := json.MarshalIndent(s.sessions, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	if err := os.WriteFile(s.path, data, 0600); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	return nil
}

// get は root に対応する sessionEntry を返す。無ければ空の entry。
func (s *rootSessionStore) get(rootID string) sessionEntry {
	return s.sessions[rootID]
}

// update は root の sessionEntry を更新する。
func (s *rootSessionStore) update(rootID string, entry sessionEntry) {
	s.sessions[rootID] = entry
}

// shouldFallbackToStage2 は累積 token が閾値を超えているかを判定する。
func shouldFallbackToStage2(entry sessionEntry) bool {
	return entry.CumulativeTokens >= tokenThreshold
}

// getRootID は便 ID から root ID を取得する。
// caused_by が空なら便 ID 自身が root。
// caused_by が空でなければ get_thread で root を取得。
// get_thread が error を返したら error を返す (呼び出し側で段 2 に fall back)。
func getRootID(ctx context.Context, f bridge.ThreadFetcher, msg agenthub.Message) (string, error) {
	if msg.CausedBy == "" {
		return msg.ID, nil
	}

	fctx, cancel := context.WithTimeout(ctx, getRootTimeout)
	defer cancel()
	th, err := f.GetThread(fctx, msg.ID, 1) // limit=1 で root だけ取得
	if err != nil {
		return "", err
	}
	if len(th.Messages) == 0 {
		// この便自身が root (caused_by が空でないのに thread に他の便が無い状況は稀だが念のため)
		return msg.ID, nil
	}
	return th.Messages[0].ID, nil
}

// rootSessionOutcome は root session 処理の結果。ログの outcome キーの値。
type rootSessionOutcome string

const (
	rootOutcomeResumed         rootSessionOutcome = "resumed"
	rootOutcomeNewSession      rootSessionOutcome = "new_session"
	rootOutcomeFallbackStage2  rootSessionOutcome = "fallback_to_stage2"
	rootOutcomeResumedAfterGap rootSessionOutcome = "resumed_after_gap"
)

// rootSessionResult は resolveRootSession の結果。
type rootSessionResult struct {
	RootID    string
	SessionID string // resume する session ID。空なら新規セッション
	Outcome   rootSessionOutcome
	Reason    string // fallback / gap の理由
	Tokens    int    // 現在の累積 token
	GapMsgID  string // gap がある場合、完了しなかった便 ID
}

// resolveRootSession は段 3 の root session 処理を行う。
// - root を取得
// - 対応表から sessionEntry を取得
// - ガード条件を確認
// - gap 検出
// 結果を固定キーで 1 行ログに出して返す。
func resolveRootSession(ctx context.Context, f bridge.ThreadFetcher, msg agenthub.Message, store *rootSessionStore) rootSessionResult {
	rootID, err := getRootID(ctx, f, msg)
	if err != nil {
		res := rootSessionResult{
			Outcome: rootOutcomeFallbackStage2,
			Reason:  fmt.Sprintf("get_thread failed: %s", bridge.Truncate(err.Error(), 300)),
		}
		logRootSession(msg, res)
		return res
	}

	entry := store.get(rootID)
	res := rootSessionResult{
		RootID:    rootID,
		SessionID: entry.SessionID,
		Tokens:    entry.CumulativeTokens,
	}

	// ガード条件: 累積 token が閾値を超えていたら段 2 に fall back
	if shouldFallbackToStage2(entry) {
		res.Outcome = rootOutcomeFallbackStage2
		res.Reason = fmt.Sprintf("cumulative_tokens %d >= threshold %d", entry.CumulativeTokens, tokenThreshold)
		logRootSession(msg, res)
		return res
	}

	// gap 検出: LastCompletedMsg が空でなく、caused_by が LastCompletedMsg でない場合
	if entry.LastCompletedMsg != "" && msg.CausedBy != entry.LastCompletedMsg {
		res.Outcome = rootOutcomeResumedAfterGap
		res.Reason = fmt.Sprintf("last_completed=%s but caused_by=%s", entry.LastCompletedMsg, msg.CausedBy)
		res.GapMsgID = entry.LastCompletedMsg
		logRootSession(msg, res)
		return res
	}

	if entry.SessionID == "" {
		res.Outcome = rootOutcomeNewSession
	} else {
		res.Outcome = rootOutcomeResumed
	}
	logRootSession(msg, res)
	return res
}

func logRootSession(msg agenthub.Message, res rootSessionResult) {
	attrs := []any{
		"msg_id", msg.ID, "caused_by", msg.CausedBy,
		"root_id", res.RootID, "outcome", string(res.Outcome),
	}
	if res.SessionID != "" {
		attrs = append(attrs, "session_id", res.SessionID)
	}
	if res.Tokens > 0 {
		attrs = append(attrs, "tokens", res.Tokens)
	}
	if res.Reason != "" {
		attrs = append(attrs, "reason", res.Reason)
	}
	if res.GapMsgID != "" {
		attrs = append(attrs, "gap_msg_id", res.GapMsgID)
	}
	if res.Outcome == rootOutcomeFallbackStage2 || res.Outcome == rootOutcomeResumedAfterGap {
		slog.Warn("root session", attrs...)
		return
	}
	slog.Info("root session", attrs...)
}
