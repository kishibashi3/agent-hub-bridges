// toolspan.go — tool_use ごとの child span 用の記録と sanitize (issue #510)
//
// Python bridge-claude の ToolUseRecord / _sanitize_tool_input (issue #109, #112) の移植。
// Python は key 名が機密のものだけを伏せるが、それだけでは send_message の message や
// Write の content のような本文がそのまま span に乗る。こちらは値を出してよい key を
// 列挙し、それ以外はすべて "***" にする (Python が伏せる key は必ず伏せられる)。
// 出してよい key でも、機密らしい文字列を含む値は丸ごと "***" にする。
// この検出はパターン一致なので、形の決まっていない secret までは拾えない。
package main

import (
	"bytes"
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
)

const (
	// toolArgMaxLen は tool.args.<key> の値の上限 (文字数)。
	toolArgMaxLen = 200
	maskedValue   = "***"
	elided        = "…"
)

// toolArgAllowedKeys は値を span に出してよい引数名 (小文字)。
// 本文・プロンプトが入りうる引数 (message / content / prompt / old_string / query 等) は足さないこと。
var toolArgAllowedKeys = map[string]bool{
	"file_path": true, "notebook_path": true, "path": true,
	"pattern": true, "glob": true, "type": true, "output_mode": true,
	"offset": true, "limit": true, "timeout": true, "replace_all": true,
	"command": true, "url": true,
	"to": true, "caused_by": true, "message_id": true, "message_ids": true,
	"subagent_type": true, "skill": true,
}

// secretValuePattern は値に機密が含まれていそうかの判定。false negative を避ける側に倒す (issue #115)。
var secretValuePattern = regexp.MustCompile(`(?i)` + strings.Join([]string{
	`passw|passwd|secret|token|credential|authorization|bearer|cookie`,
	`(api|private|access)[-_]?key`,
	`(^|[^a-z])(pat|key|pwd)\s*=`,
	`gh[pousr]_[a-z0-9]{10}|github_pat_|sk-[a-z0-9_-]{10}|xox[abposr]-|akia[0-9a-z]{16}|aiza[0-9a-z_-]{20}|ya29\.`,
	`eyj[a-z0-9_-]{8,}\.[a-z0-9_-]{8,}`,
	`-----begin`,
	`://[^/\s"']*:[^/\s"']*@`,
	`(^|\s)(-u|--user)[\s=]*[^\s:]+:`,
	`sshpass|mysql\S*\s.*-p\S`,
	`hooks\.slack\.com|/api/webhooks/`,
}, "|"))

// toolUseRecord は完了した tool_use 1 回分の記録。
// 入力は観測した時点で sanitize し、生の値は持たない。
type toolUseRecord struct {
	Name    string
	Args    map[string]string
	Start   time.Time // tool_use を含む assistant イベントを読んだ時刻
	End     time.Time // 対応する tool_result を読んだ時刻
	IsError bool
}

// toolTracker は tool_use と tool_result を tool_use_id で突き合わせる。
// tool_result が来なかった tool_use は記録しない (Python と同じ)。
type toolTracker struct {
	pending map[string]toolUseRecord
}

func (t *toolTracker) observe(ev streamEvent, now time.Time, done *[]toolUseRecord) {
	if ev.Message == nil {
		return
	}
	for _, block := range ev.Message.Content {
		switch {
		case ev.Type == "assistant" && block.Type == "tool_use":
			if t.pending == nil {
				t.pending = map[string]toolUseRecord{}
			}
			t.pending[block.ID] = toolUseRecord{Name: block.Name, Args: sanitizeToolInput(block.Input), Start: now}
		case ev.Type == "user" && block.Type == "tool_result":
			rec, ok := t.pending[block.ToolUseID]
			if !ok {
				continue
			}
			delete(t.pending, block.ToolUseID)
			rec.End = now
			rec.IsError = block.IsError
			*done = append(*done, rec)
		}
	}
}

// sanitizeToolInput は tool_use の input を span 属性にできる形にする。
// object でない input は何も出さない。
func sanitizeToolInput(raw json.RawMessage) map[string]string {
	var input map[string]json.RawMessage
	if err := json.Unmarshal(raw, &input); err != nil {
		return nil
	}
	out := make(map[string]string, len(input))
	for k, v := range input {
		out[k] = sanitizeToolArg(strings.ToLower(k), v)
	}
	return out
}

func sanitizeToolArg(key string, raw json.RawMessage) string {
	if !toolArgAllowedKeys[key] {
		return maskedValue
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		var buf bytes.Buffer
		if err := json.Compact(&buf, raw); err != nil {
			return maskedValue
		}
		s = buf.String()
	}
	// 判定は切り詰める前の値全体に対して行う
	if secretValuePattern.MatchString(s) {
		return maskedValue
	}
	switch key {
	case "command":
		s = stripCommandText(s)
	case "url":
		s = stripURL(s)
	}
	return truncateRunes(s, toolArgMaxLen)
}

// stripCommandText はコマンドから本文が入りやすい部分を落とす: 2 行目以降、heredoc、
// 空白を含む引用符の中身 (commit message や --body など)。
func stripCommandText(cmd string) string {
	line, rest, _ := strings.Cut(strings.TrimSpace(cmd), "\n")
	cut := rest != ""
	if before, _, found := strings.Cut(line, "<<"); found {
		line, cut = before, true
	}
	var b strings.Builder
	runes := []rune(line)
	for i := 0; i < len(runes); i++ {
		q := runes[i]
		if q != '"' && q != '\'' {
			b.WriteRune(q)
			continue
		}
		end := i + 1
		for end < len(runes) && runes[end] != q {
			if q == '"' && runes[end] == '\\' {
				end++
			}
			end++
		}
		if end >= len(runes) { // 閉じていない (次の行に続く) 引用符は以降を落とす
			b.WriteRune(q)
			cut = true
			break
		}
		if inner := string(runes[i+1 : end]); strings.IndexFunc(inner, unicode.IsSpace) >= 0 {
			b.WriteString(string(q) + elided + string(q))
		} else {
			b.WriteString(string(runes[i : end+1]))
		}
		i = end
	}
	if cut {
		b.WriteString(elided)
	}
	return b.String()
}

// stripURL は userinfo / query / fragment を落とす。解釈できなければ伏せる。
func stripURL(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return maskedValue
	}
	u.User, u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = nil, "", false, "", ""
	return u.String()
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
