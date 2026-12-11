// cursor.go — cursor ファイルのパス template (本体は agent-hub-sdk の go/bridge)
package main

// cursorFileTemplate は cursor ファイルの既定パス (%s に stateKey)。AGENT_HUB_CURSOR_FILE が優先される。
const cursorFileTemplate = "/tmp/bridge-codex2-%s-cursor.json"
