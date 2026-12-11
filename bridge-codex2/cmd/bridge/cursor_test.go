package main

import agenthub "github.com/kishibashi3/agent-hub-sdk/go"

func msgAt(id, ts string) agenthub.Message {
	return agenthub.Message{ID: id, Sender: "@a", To: "@codex-test", Body: "body " + id, Timestamp: ts}
}
