#!/bin/bash
# Test 2 E2E Retry: 旧名 journal からの再送が成功し、codex が返信を返すところまで確認

set -e

TEST_DIR="/tmp/codex2-e2e-484-retry/test2"
rm -rf "$TEST_DIR"
mkdir -p "$TEST_DIR/journals" "$TEST_DIR/codex-home-sender" "$TEST_DIR/codex-home-recipient" "$TEST_DIR/logs"

export AGENT_HUB_JOURNAL_DIR="$TEST_DIR/journals"
export AGENT_HUB_URL="${AGENT_HUB_URL:-http://127.0.0.1:3000/mcp}"
export CODEX_CLI_PATH="/home/hatch/.local/bin/codex"

BRIDGE="/home/hatch/app/agent-hub-bridges/bridge-codex2/bridge-codex2"
TENANT="test2retry"
SENDER="test2sender"
RECIPIENT="test2recipient"

echo "=== Test 2 E2E Retry: 旧名 journal からの再送 → codex 返信成功 ==="
echo ""
echo "Using codex: $(which $CODEX_CLI_PATH)"
echo ""

# Step 1: recipient を先に起動（宛先を存在させ、メッセージを受信できるようにする）
echo "Step 1: Starting recipient bridge in background..."

LOG_RECIPIENT="$TEST_DIR/logs/recipient.log"

# recipient を background で起動（メッセージを受信して処理できるようにする）
CODEX_HOME_DIR="$TEST_DIR/codex-home-recipient" \
"$BRIDGE" \
  --participant "$RECIPIENT" \
  --tenant "$TENANT" \
  --log-level info \
  > "$LOG_RECIPIENT" 2>&1 &
PID_RECIPIENT=$!

echo "Recipient started (PID: $PID_RECIPIENT)"

# 2 秒待って起動を確認
sleep 2

if ! kill -0 $PID_RECIPIENT 2>/dev/null; then
    echo "✗ Recipient bridge died immediately"
    cat "$LOG_RECIPIENT"
    exit 1
fi

echo "✓ Recipient bridge is running"
echo ""

# Step 2: sender 用の旧名 journal entry を作成（recipient へのメッセージ）
echo "Step 2: Creating unsent journal entry in legacy location..."

JOURNAL_PATH="$AGENT_HUB_JOURNAL_DIR/${SENDER}.journal"
ENTRY_ID="test2retry-$(date +%s)-$(head -c 8 /dev/urandom | xxd -p)"
CREATED_AT=$(date -u +"%Y-%m-%dT%H:%M:%S.%NZ")

cat > "$JOURNAL_PATH" <<EOF
{"id":"${ENTRY_ID}","to":"@${RECIPIENT}","message":"Reply with 'E2E test successful' and nothing else.","caused_by":"","created_at":"${CREATED_AT}"}
EOF

echo "Created journal entry:"
cat "$JOURNAL_PATH" | jq .
echo ""

# Step 3: sender bridge を起動（移行と再送を実行）
echo "Step 3: Starting sender bridge to trigger migration and replay..."

LOG_SENDER="$TEST_DIR/logs/sender.log"

# sender を 10 秒起動して replay を実行
CODEX_HOME_DIR="$TEST_DIR/codex-home-sender" \
timeout 10s "$BRIDGE" \
  --participant "$SENDER" \
  --tenant "$TENANT" \
  --log-level info \
  > "$LOG_SENDER" 2>&1 || true

echo "Sender bridge stopped (replay completed)"
echo ""

# Step 4: recipient が turn を完了するのを待つ
echo "Step 4: Waiting for recipient to complete turn..."
echo "  (Waiting 90 seconds for codex to process and reply...)"
sleep 90

# Step 5: sender を再起動して、codex の返信を受信
echo ""
echo "Step 5: Restarting sender to receive codex reply..."

CODEX_HOME_DIR="$TEST_DIR/codex-home-sender" \
timeout 15s "$BRIDGE" \
  --participant "$SENDER" \
  --tenant "$TENANT" \
  --log-level info \
  >> "$LOG_SENDER" 2>&1 || true

echo "Sender bridge stopped"
echo ""

# recipient を停止
kill $PID_RECIPIENT 2>/dev/null || true
wait $PID_RECIPIENT 2>/dev/null || true
echo "Recipient bridge stopped"
echo ""

echo "=== Step 6: Checking E2E results ==="
echo ""

# Step 6a: journal が削除されたか（replay 成功の証拠）
NEW_KEY="${TENANT}__${SENDER}"
NEW_JOURNAL_PATH="$AGENT_HUB_JOURNAL_DIR/${NEW_KEY}.journal"

if [ -f "$NEW_JOURNAL_PATH" ]; then
    echo "✗ Journal still exists: ${NEW_KEY}.journal"
    echo "  Content: $(cat $NEW_JOURNAL_PATH)"
else
    echo "✓ Journal deleted (replay completed)"
fi

# Step 6b: backup が作られたか
if [ -f "$AGENT_HUB_JOURNAL_DIR/${SENDER}.journal.pre-tenant" ]; then
    echo "✓ Backup exists: ${SENDER}.journal.pre-tenant"
else
    echo "✗ Backup NOT found"
fi

echo ""

# Step 6c: sender のログで replay 確認
echo "--- Sender replay logs ---"
if grep -q "replayJournal: entry replayed successfully" "$LOG_SENDER"; then
    echo "✓ Entry replayed successfully"
    grep "replayed successfully" "$LOG_SENDER"
else
    echo "✗ Replay success NOT confirmed"
    grep "replayJournal" "$LOG_SENDER" || echo "  (no replay logs found)"
fi

echo ""

# Step 6d: recipient のログで turn が回ったか
echo "--- Recipient turn execution logs ---"
if grep -qE "(runChatTurn|runner: codex subprocess)" "$LOG_RECIPIENT"; then
    echo "✓ Recipient turn executed (codex subprocess started)"
    grep -E "(← message|runner: codex subprocess)" "$LOG_RECIPIENT" | head -10
else
    echo "✗ Recipient turn NOT detected"
fi

echo ""

# Step 6e: sender のログで codex の返信を受信したか
echo "--- Sender received codex reply ---"
if grep -qE "(← message.*from.*@${RECIPIENT}|received message from @${RECIPIENT})" "$LOG_SENDER"; then
    echo "✓ Sender received reply from recipient"
    grep -E "(← message.*from.*@${RECIPIENT})" "$LOG_SENDER" | tail -3
else
    echo "✗ Sender did NOT receive reply"
    echo "  Checking for any incoming messages..."
    grep "← message" "$LOG_SENDER" | tail -5 || echo "  (no incoming messages found)"
fi

echo ""

# Step 6f: recipient の codex session files
RECIPIENT_CODEX_HOME="$TEST_DIR/codex-home-recipient"
echo "--- Recipient codex session ---"
if [ -d "$RECIPIENT_CODEX_HOME" ]; then
    SESSION_FILES=$(find "$RECIPIENT_CODEX_HOME" -type f -name "*.md" | wc -l)
    if [ "$SESSION_FILES" -gt 0 ]; then
        echo "✓ Recipient codex session files created ($SESSION_FILES files)"
        find "$RECIPIENT_CODEX_HOME" -type f -name "*.md" | head -3
    else
        echo "✗ No codex session files found"
    fi
else
    echo "✗ Codex home directory not found"
fi

echo ""
echo "=== Test 2 E2E Retry complete ==="
echo ""
echo "Success criteria:"
echo "  1. Entry replayed successfully"
echo "  2. Journal deleted"
echo "  3. Recipient turn executed"
echo "  4. Sender received codex reply"
echo ""
echo "Logs:"
echo "  Sender: $LOG_SENDER"
echo "  Recipient: $LOG_RECIPIENT"
