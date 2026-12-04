package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// TestServeAgainstFakeHub は SDK 越しに受信・返信・既読が一巡することを確かめる。
func TestServeAgainstFakeHub(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	var replies []map[string]any
	read := make(chan string, 1)
	inbox, _ := json.Marshal([]map[string]any{{
		"id": "h1", "from": "@bridges-impl", "to": "@github", "caused_by": nil,
		"message":   "/issue comment kishibashi3/agent-hub#1\nhello",
		"timestamp": e.now.Format(time.RFC3339Nano),
	}})
	served := false
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		text := "{}"
		mu.Lock()
		switch req.Params.Name {
		case "get_messages":
			text = "[]"
			if !served {
				text, served = string(inbox), true
			}
		case "send_message":
			replies = append(replies, req.Params.Arguments)
		case "mark_as_read":
			select {
			case read <- fmt.Sprint(req.Params.Arguments["message_id"]):
			default:
			}
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("mcp-session-id", "s1")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID,
			"result": map[string]any{"content": []map[string]any{{"type": "text", "text": text}}}})
	}))
	defer hub.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.g.Serve(ctx, HubOptions{URL: hub.URL, PAT: "p", Participant: "github",
			PollInterval: 20 * time.Millisecond, ReconnectBackoff: 20 * time.Millisecond})
	}()
	select {
	case id := <-read:
		if id != "h1" {
			t.Errorf("read = %q", id)
		}
	case <-time.After(10 * time.Second):
		t.Error("message was not processed")
	}
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if len(replies) != 1 || replies[0]["to"] != "@bridges-impl" || replies[0]["caused_by"] != "h1" {
		t.Errorf("replies = %v", replies)
	}
	if e.gh.postCount() != 1 {
		t.Errorf("posts = %d", e.gh.postCount())
	}
}
