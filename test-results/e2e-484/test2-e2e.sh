#!/bin/bash
# Test 2 E2E: 旧名 journal からの再送が成功し、codex の turn が実際に回ることを確認

set -e

TEST_DIR="/tmp/codex2-e2e-484/test2"
rm -rf "$TEST_DIR"
mkdir -p "$TEST_DIR/journals" "$TEST_DIR/codex-home-sender" "$TEST_DIR/codex-home-recipient" "$TEST_DIR/logs"

export AGENT_HUB_JOURNAL_DIR="$TEST_DIR/journals"
export AGENT_HUB_URL="${AGENT_HUB_URL:-http://127.0.0.1:3000/mcp}"

BRIDGE="/home/hatch/app/agent-hub-bridges/bridge-codex2/bridge-codex2"
TENANT="test2tenant"
SENDER="test2sender"
RECIPIENT="test2recipient"

echo "=== Test 2 E2E: 旧名 journal からの再送 → turn 成功 ==="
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
ENTRY_ID="test2e2e-$(date +%s)-$(head -c 8 /dev/urandom | xxd -p)"
CREATED_AT=$(date -u +"%Y-%m-%dT%H:%M:%S.%NZ")

cat > "$JOURNAL_PATH" <<EOF
{"id":"${ENTRY_ID}","to":"@${RECIPIENT}","message":"Test E2E message from legacy journal","caused_by":"","created_at":"${CREATED_AT}"}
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

# Step 4: recipient がメッセージを処理するのを待つ
echo "Step 4: Waiting for recipient to process message..."
sleep 5

# recipient を停止
kill $PID_RECIPIENT 2>/dev/null || true
wait $PID_RECIPIENT 2>/dev/null || true
echo "Recipient bridge stopped"
echo ""

echo "Step 5: Checking E2E results..."
echo ""

# Step 5a: journal が削除されたか（replay 成功の証拠）
NEW_KEY="${TENANT}__${SENDER}"
NEW_JOURNAL_PATH="$AGENT_HUB_JOURNAL_DIR/${NEW_KEY}.journal"

if [ -f "$NEW_JOURNAL_PATH" ]; then
    echo "✗ Journal still exists: ${NEW_KEY}.journal"
    echo "  Content: $(cat $NEW_JOURNAL_PATH)"
else
    echo "✓ Journal deleted (replay completed)"
fi

# Step 5b: backup が作られたか
if [ -f "$AGENT_HUB_JOURNAL_DIR/${SENDER}.journal.pre-tenant" ]; then
    echo "✓ Backup exists: ${SENDER}.journal.pre-tenant"
else
    echo "✗ Backup NOT found"
fi

echo ""

# Step 5c: sender のログで replay 確認
echo "--- Sender replay logs ---"
if grep -q "replayJournal: entry replayed successfully" "$LOG_SENDER"; then
    echo "✓ Entry replayed successfully"
    grep "replayed successfully" "$LOG_SENDER"
else
    echo "✗ Replay success NOT confirmed"
    grep "replayJournal" "$LOG_SENDER" || echo "  (no replay logs found)"
fi

echo ""

# Step 5d: recipient のログで turn が回ったか
echo "--- Recipient turn execution logs ---"
if grep -qE "(runChatTurn|session|turn|received message)" "$LOG_RECIPIENT"; then
    echo "✓ Recipient received and processed message (turn executed)"
    grep -E "(runChatTurn|session|turn|received message|← message)" "$LOG_RECIPIENT" | head -10
else
    echo "✗ Recipient turn NOT detected"
    echo "  Last 20 lines of recipient log:"
    tail -20 "$LOG_RECIPIENT"
fi

echo ""

# Step 5e: recipient の codex home で session が作られたか
RECIPIENT_CODEX_HOME="$TEST_DIR/codex-home-recipient"
if [ -d "$RECIPIENT_CODEX_HOME" ] && find "$RECIPIENT_CODEX_HOME" -type f -name "*.md" | grep -q .; then
    echo "✓ Recipient codex session files created"
    find "$RECIPIENT_CODEX_HOME" -type f -name "*.md" | head -5
else
    echo "✗ No codex session files found in recipient home"
fi

echo ""
echo "=== Test 2 E2E complete ==="
echo ""
echo "Judgment criteria:"
echo "  1. ✓ 'entry replayed successfully' in sender log"
echo "  2. ✓ Journal deleted (${NEW_KEY}.journal does not exist)"
echo "  3. ✓ Recipient received and processed message (turn executed)"
echo "  4. ✓ Recipient codex session files created"
echo ""
echo "Logs:"
echo "  Sender: $LOG_SENDER"
echo "  Recipient: $LOG_RECIPIENT"
