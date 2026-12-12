package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/kishibashi3/agent-hub-sdk/go/bridge"
)

// agyTurn holds the engine response and the SDK's telemetry fields.
type agyTurn struct {
	bridge.TurnResult
	Response string
	Replies  []agyReply
}

type agyReply struct {
	ID       string `json:"id"`
	From     string `json:"from"`
	To       string `json:"to"`
	CausedBy string `json:"caused_by"`
}

type agyEvent struct {
	Event          string `json:"event"`
	ConversationID string `json:"conversation_id"`
	Step           *struct {
		Index int    `json:"step_index"`
		State string `json:"state"`
		Type  string `json:"step_type"`
		Name  string `json:"tool_name"`
		Tool  *struct {
			Parameters struct {
				Server    string   `json:"ServerName"`
				Name      string   `json:"ToolName"`
				Arguments agyReply `json:"Arguments"`
			} `json:"parameters"`
			Output string `json:"output"`
		} `json:"tool_info"`
	} `json:"step_update"`
	Result *struct {
		ConversationID string `json:"conversation_id"`
		Status         string `json:"status"`
		Response       string `json:"response"`
		Usage          *struct {
			Input     int `json:"input_tokens"`
			Output    int `json:"output_tokens"`
			CacheRead int `json:"cache_read_tokens"`
		} `json:"usage"`
	} `json:"result"`
}

func readAgyTurn(stdout io.Reader) (agyTurn, error) {
	var turn agyTurn
	started := make(map[int]time.Time)
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		if len(bytes.TrimSpace(scanner.Bytes())) == 0 {
			continue
		}
		var event agyEvent
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			return turn, fmt.Errorf("decode agy event: %w", err)
		}
		switch event.Event {
		case "init":
			turn.SessionID = event.ConversationID
		case "step_update":
			step := event.Step
			if step == nil || step.Type != "tool" {
				continue
			}
			now := time.Now()
			switch step.State {
			case "ACTIVE":
				if started[step.Index].IsZero() {
					started[step.Index] = now
				}
			case "DONE":
				start := started[step.Index]
				delete(started, step.Index)
				if start.IsZero() {
					start = now
				}
				turn.ToolUses = append(turn.ToolUses, bridge.ToolUse{Name: step.Name, Start: start, End: now})
				if tool := step.Tool; step.Name == "call_mcp_tool" && tool != nil &&
					tool.Parameters.Server == agentHubMCPServer && tool.Parameters.Name == "send_message" {
					var reply agyReply
					if json.Unmarshal([]byte(tool.Output), &reply) == nil && reply.ID != "" &&
						reply.From != "" && reply.To != "" && reply.To == tool.Parameters.Arguments.To &&
						reply.CausedBy != "" && reply.CausedBy == tool.Parameters.Arguments.CausedBy {
						turn.Replies = append(turn.Replies, reply)
					}
				}
			}
		case "result":
			result := event.Result
			if result == nil || result.Status == "" {
				return turn, fmt.Errorf("agy result has no status")
			}
			turn.SessionID = result.ConversationID
			turn.Response = result.Response
			turn.IsError = result.Status != "SUCCESS"
			if usage := result.Usage; usage != nil {
				turn.UsageKnown = true
				turn.InputTokens = usage.Input
				turn.OutputTokens = usage.Output
				turn.CacheReadInputTokens = usage.CacheRead
			}
			if turn.IsError {
				return turn, fmt.Errorf("agy reported a failed result")
			}
			return turn, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return turn, fmt.Errorf("read agy events: %w", err)
	}
	return turn, fmt.Errorf("agy exited without a result")
}

func runAgy(ctx context.Context, cfg *config, prompt string) (agyTurn, error) {
	input, err := json.Marshal(map[string]any{
		"event":   "user",
		"message": map[string]string{"content": prompt},
	})
	if err != nil {
		return agyTurn{}, err
	}
	args := []string{"--input-format", "stream-json", "--output-format", "stream-json", "--disable-slash-commands"}
	if cfg.Model != "" {
		args = append(args, "--model", cfg.Model)
	}
	cmd := exec.CommandContext(ctx, "agy", args...)
	cmd.Dir = cfg.Workdir
	cmd.Env = buildEnv(os.Environ(), cfg)
	cmd.Stdin = strings.NewReader(string(input) + "\n")
	cmd.WaitDelay = 5 * time.Second
	cmd.SysProcAttr = bridge.NewProcessGroupAttr()
	cmd.Cancel = func() error { return bridge.KillProcessTree(cmd.Process.Pid) }
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return agyTurn{}, err
	}
	if err := bridge.StartProcess(cmd); err != nil {
		return agyTurn{}, fmt.Errorf("start agy: %w", err)
	}
	turn, readErr := readAgyTurn(stdout)
	// Drain stdout so agy can exit even if it emits more output after the result.
	_, _ = io.Copy(io.Discard, stdout)
	waitErr := cmd.Wait()
	if err := ctx.Err(); err != nil {
		return turn, err
	}
	if waitErr != nil {
		return turn, fmt.Errorf("agy: %w", waitErr)
	}
	return turn, readErr
}
