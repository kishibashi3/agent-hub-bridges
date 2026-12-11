// toolspan.go — codex の item イベントごとの child span 用の記録と sanitize (issue #512)
//
// span の属性は bridge-claude2 (issue #510) と揃える。sanitize の規則
// (toolArgAllowedKeys 以降) は bridge-claude2/cmd/bridge/toolspan.go の写し。片方を変えたら両方直すこと。
//
// 値を出してよい key を列挙し、それ以外はすべて "***" にする。出してよい key でも、機密らしい
// 文字列を含む値は丸ごと "***" にする。この検出はパターン一致なので、形の決まっていない
// secret までは拾えない。
//
// tool.name は codex の item type (command_execution / file_change / web_search)。
// mcp_tool_call だけは claude と同じ "mcp__<server>__<tool>" にし、bridge をまたいで集計できるようにする。
package main

import (
	"bytes"
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/kishibashi3/agent-hub-sdk/go/bridge"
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

// toolUseRecord は完了した tool item 1 件分の記録。
// 入力は観測した時点で sanitize し、生の値は持たない。
// 形は SDK の bridge.ToolUse (Start は item.started を読んだ時刻で、無ければ End と同じ。
// End は item.completed を読んだ時刻)。
type toolUseRecord = bridge.ToolUse

// toolTracker は item.started と item.completed を item id で突き合わせる。
// item.completed が出なかった item は記録しない (bridge-claude2 の tool_result 無しと同じ)。
type toolTracker struct {
	started map[string]time.Time
}

func (t *toolTracker) observe(ev codexEvent, now time.Time, done *[]toolUseRecord) {
	it := ev.Item
	if it == nil || toolItemName(it) == "" {
		return
	}
	switch ev.Type {
	case "item.started":
		if it.ID == "" {
			return
		}
		if t.started == nil {
			t.started = map[string]time.Time{}
		}
		t.started[it.ID] = now
	case "item.completed":
		start, ok := t.started[it.ID]
		if !ok {
			start = now
		}
		delete(t.started, it.ID)
		// web_search の query は started では空なので、引数は completed から取る
		*done = append(*done, toolUseRecord{
			Name:    toolItemName(it),
			Args:    toolItemArgs(it),
			Start:   start,
			End:     now,
			IsError: it.Status == "failed",
		})
	}
}

// toolItemName は tool の item なら span に使う名前を返す。tool でない item (agent_message /
// reasoning / todo_list / error 等) は ""。
func toolItemName(it *codexItem) string {
	switch it.Type {
	case "command_execution", "file_change", "web_search":
		return it.Type
	case "mcp_tool_call":
		return "mcp__" + it.Server + "__" + it.Tool
	}
	return ""
}

func toolItemArgs(it *codexItem) map[string]string {
	switch it.Type {
	case "command_execution":
		return map[string]string{"command": sanitizeStringArg("command", unwrapShellCommand(it.Command))}
	case "file_change":
		paths := make([]string, 0, len(it.Changes))
		kinds := make([]string, 0, len(it.Changes))
		for _, c := range it.Changes {
			paths = append(paths, c.Path)
			kinds = append(kinds, c.Kind)
		}
		return map[string]string{
			"path": sanitizeStringArg("path", strings.Join(paths, ",")),
			"type": sanitizeStringArg("type", strings.Join(kinds, ",")),
		}
	case "mcp_tool_call":
		return sanitizeToolInput(it.Arguments)
	case "web_search":
		if it.Query == "" {
			return nil
		}
		return map[string]string{"query": sanitizeStringArg("query", it.Query)}
	}
	return nil
}

func sanitizeStringArg(key, value string) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return maskedValue
	}
	return sanitizeToolArg(key, raw)
}

// unwrapShellCommand は codex が command_execution に載せる `/bin/bash -lc <引用した script>` から
// script を取り出す。そのまま stripCommandText に渡すと、引用された script 全体が省かれて
// 何を実行したか分からなくなるため。形が違えば元の文字列を返す。
func unwrapShellCommand(cmd string) string {
	words, ok := splitShellWords(cmd)
	if !ok || len(words) != 3 || (words[1] != "-lc" && words[1] != "-c") {
		return cmd
	}
	switch words[0][strings.LastIndex(words[0], "/")+1:] {
	case "bash", "sh", "zsh":
		return words[2]
	}
	return cmd
}

// splitShellWords は POSIX shell の引用規則で単語に分ける (展開はしない)。
// 引用が閉じていなければ false。
func splitShellWords(s string) ([]string, bool) {
	var words []string
	var b strings.Builder
	var quote rune
	inWord, escaped := false, false
	for _, c := range s {
		switch {
		case escaped:
			// 二重引用符の中の \ は、特別な文字の前でだけ消える
			if quote == '"' && !strings.ContainsRune("\"\\$`\n", c) {
				b.WriteRune('\\')
			}
			b.WriteRune(c)
			escaped = false
		case c == '\\' && quote != '\'':
			escaped, inWord = true, true
		case quote != 0:
			if c == quote {
				quote = 0
			} else {
				b.WriteRune(c)
			}
		case c == '\'' || c == '"':
			quote, inWord = c, true
		case c == ' ' || c == '\t' || c == '\n':
			if inWord {
				words = append(words, b.String())
				b.Reset()
				inWord = false
			}
		default:
			b.WriteRune(c)
			inWord = true
		}
	}
	if quote != 0 || escaped {
		return nil, false
	}
	if inWord {
		words = append(words, b.String())
	}
	return words, true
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
