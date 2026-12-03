// usage.go — turn.completed の token usage を便ごとの値にする (issue #512)
//
// codex CLI (0.172.0 で確認) の `exec --json` は turn.completed.usage に token 数を出す。
// ただし値は **thread (セッション) の累計** で、`exec resume` した便では前の便の分も含む。
// 便ごとの値にするには、同じ thread の前回の累計を引く。継続する段 (last / root) では
// 前回の累計を CODEX_HOME に保存する。
//
// span に載せる値の意味は bridge-claude2 に揃える: input_tokens は cache read を含まない
// (codex の input_tokens は cached_input_tokens を含むので引く)。
package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
)

const threadUsageFile = ".bridge_thread_usage.json"

// codexUsage は turn.completed.usage。
type codexUsage struct {
	InputTokens       int `json:"input_tokens"`
	CachedInputTokens int `json:"cached_input_tokens"`
	OutputTokens      int `json:"output_tokens"`
}

func loadThreadUsage(path string) map[string]codexUsage {
	totals := map[string]codexUsage{}
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("usage: failed to read thread usage", "path", path, "err", err)
		}
		return totals
	}
	if err := json.Unmarshal(data, &totals); err != nil || totals == nil {
		slog.Warn("usage: broken thread usage file — ignoring", "path", path, "err", err)
		return map[string]codexUsage{}
	}
	return totals
}

func saveThreadUsage(path string, totals map[string]codexUsage) error {
	data, err := json.Marshal(totals)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// applyTurnUsage は usage.threadTotal (thread の累計) から、この便の token 数を usage に入れる。
// resumed は `exec resume` で起動したか。
//
// 値が分からないとき (turn.completed が無い / resume したのに前回の累計が無い) は UsageKnown を
// false のままにする。0 や累計をそのまま載せると燃費として誤った数字になるため。
//
// turn.completed を出さずに終わった便の分は、同じ thread の次の便に含まれる。
func (r *codexRunner) applyTurnUsage(usage *queryUsage, resumed bool) {
	if usage.threadTotal == nil {
		return
	}
	total := *usage.threadTotal
	var base codexUsage
	if r.continuesSession() {
		if usage.ThreadID == "" {
			slog.Warn("usage: no thread id — token usage of this turn is unknown")
			return
		}
		path := filepath.Join(r.cfg.CodexHomeDir, threadUsageFile)
		totals := loadThreadUsage(path)
		prev, ok := totals[usage.ThreadID]
		totals[usage.ThreadID] = total
		if err := saveThreadUsage(path, totals); err != nil {
			slog.Warn("usage: failed to save thread usage", "path", path, "err", err)
		}
		if resumed {
			if !ok {
				slog.Warn("usage: no previous total for the resumed thread — token usage of this turn is unknown",
					"thread_id", usage.ThreadID)
				return
			}
			base = prev
		}
	}
	input := total.InputTokens - base.InputTokens
	cached := total.CachedInputTokens - base.CachedInputTokens
	output := total.OutputTokens - base.OutputTokens
	if cached < 0 || output < 0 || input < cached {
		slog.Warn("usage: inconsistent thread totals — token usage of this turn is unknown",
			"thread_id", usage.ThreadID, "total", total, "previous", base)
		return
	}
	usage.InputTokens = input - cached
	usage.CacheReadInputTokens = cached
	usage.OutputTokens = output
	usage.UsageKnown = true
}
