#!/bin/bash
# Test 4 E2E Retry: A・B 同時稼働 → 実際の detach 実行 → 終了便が A の hub だけに届く

set -e

TEST_DIR="/tmp/codex2-e2e-484-retry/test4"
rm -rf "$TEST_DIR"
mkdir -p "$TEST_DIR/journals" "$TEST_DIR/codex-home-a" "$TEST_DIR/codex-home-b" "$TEST_DIR/logs"

export AGENT_HUB_JOURNAL_DIR="$TEST_DIR/journals"
export AGENT_HUB_URL="${AGENT_HUB_URL:-http://127.0.0.1:3000/mcp}"
export CODEX_CLI_PATH="/home/hatch/.local/bin/codex"

BRIDGE="/home/hatch/app/agent-hub-bridges/bridge-codex2/bridge-codex2"
BRIDGE_BIN="${AGENT_HUB_BRIDGE_BIN:-$BRIDGE}"
PARTICIPANT="test4shared"
REQUESTER="test4requester"
TENANT_A="test4retryA"
TENANT_B="test4retryB"

echo "=== Test 4 E2E Retry: A・B 同時稼働 → 実際の detach 実行 → 終了便は A のみ ==="
echo ""
echo "Using codex: $(which $CODEX_CLI_PATH)"
echo ""

KEY_A="${TENANT_A}__${PARTICIPANT}"
KEY_B="${TENANT_B}__${PARTICIPANT}"

# Step 1: A・B を background で起動
echo "Step 1: Starting bridges A and B simultaneously..."

LOG_A="$TEST_DIR/logs/bridge-a.log"
LOG_B="$TEST_DIR/logs/bridge-b.log"

# A を background で起動
CODEX_HOME_DIR="$TEST_DIR/codex-home-a" \
"$BRIDGE" \
  --participant "$PARTICIPANT" \
  --tenant "$TENANT_A" \
  --log-level info \
  > "$LOG_A" 2>&1 &
PID_A=$!

# B を background で起動
CODEX_HOME_DIR="$TEST_DIR/codex-home-b" \
"$BRIDGE" \
  --participant "$PARTICIPANT" \
  --tenant "$TENANT_B" \
  --log-level info \
  > "$LOG_B" 2>&1 &
PID_B=$!

echo "Bridge A started (PID: $PID_A)"
echo "Bridge B started (PID: $PID_B)"
echo ""

# 2 秒待って起動を確認
sleep 2

if ! kill -0 $PID_A 2>/dev/null; then
    echo "✗ Bridge A died immediately"
    cat "$LOG_A"
    exit 1
fi

if ! kill -0 $PID_B 2>/dev/null; then
    echo "✗ Bridge B died immediately"
    cat "$LOG_B"
    exit 1
fi

echo "✓ Both bridges are running simultaneously"
ps -p $PID_A -o pid,etime,cmd --no-headers
ps -p $PID_B -o pid,etime,cmd --no-headers
echo ""

# Step 2: requester を起動して A にメッセージを送る
echo "Step 2: Starting requester to send message to tenant A..."

LOG_REQUESTER="$TEST_DIR/logs/requester.log"

# requester から A の participant にメッセージを送る
# メッセージは「detach で簡単なコマンドを実行してください」という内容
CODEX_HOME_DIR="$TEST_DIR/codex-home-requester" \
"$BRIDGE" \
  --participant "$REQUESTER" \
  --tenant "$TENANT_A" \
  --log-level info \
  > "$LOG_REQUESTER" 2>&1 &
PID_REQUESTER=$!

echo "Requester started (PID: $PID_REQUESTER)"
sleep 2

# requester から A へメッセージを送る（journal に unsent entry を作成）
JOURNAL_PATH="$AGENT_HUB_JOURNAL_DIR/${TENANT_A}__${REQUESTER}.journal"
ENTRY_ID="test4retry-$(date +%s)-$(head -c 8 /dev/urandom | xxd -p)"
CREATED_AT=$(date -u +"%Y-%m-%dT%H:%M:%S.%NZ")

cat > "$JOURNAL_PATH" <<EOF
{"id":"${ENTRY_ID}","to":"@${PARTICIPANT}","message":"Please use the detach command to run 'echo Test detach from E2E retry' and reply with 'detach completed' when done.","caused_by":"","created_at":"${CREATED_AT}"}
EOF

echo "Created message from requester to participant in tenant A"
echo ""

# requester を再起動してメッセージを送信
kill $PID_REQUESTER 2>/dev/null || true
wait $PID_REQUESTER 2>/dev/null || true

CODEX_HOME_DIR="$TEST_DIR/codex-home-requester" \
timeout 10s "$BRIDGE" \
  --participant "$REQUESTER" \
  --tenant "$TENANT_A" \
  --log-level info \
  >> "$LOG_REQUESTER" 2>&1 || true

echo "Message sent from requester to participant"
echo ""

# Step 3: A が処理するのを待つ（codex が detach を実行する時間を含む）
echo "Step 3: Waiting for tenant A to process message and execute detach..."
echo "  (Waiting 120 seconds for codex to process, detach, and complete...)"
sleep 120

# Step 4: 両方の bridge を停止
echo ""
echo "Step 4: Stopping all bridges..."

kill $PID_A 2>/dev/null || true
kill $PID_B 2>/dev/null || true
wait $PID_A 2>/dev/null || true
wait $PID_B 2>/dev/null || true

echo "All bridges stopped"
echo ""

# Step 5: 結果を確認
echo "=== Step 5: Checking E2E results ==="
echo ""

# Step 5a: A のログで detach の実行を確認
echo "--- Tenant A detach execution ---"
if grep -qE "(detach-run|detach notice|← detach)" "$LOG_A"; then
    echo "✓ Detach execution detected in tenant A log"
    grep -E "(detach|← detach)" "$LOG_A" | head -10
else
    echo "⚠ Detach execution NOT detected in tenant A log"
    echo "  Checking for message processing..."
    grep -E "(← message|runner: codex subprocess)" "$LOG_A" | head -10 || echo "  (no messages found)"
fi

echo ""

# Step 5b: A の detach spool を確認
DETACH_SPOOL_A="$TEST_DIR/journals/detached/${KEY_A}"
echo "--- Tenant A detach spool ---"
if [ -d "$DETACH_SPOOL_A" ]; then
    FILE_COUNT=$(find "$DETACH_SPOOL_A" -type f | wc -l)
    if [ "$FILE_COUNT" -gt 0 ]; then
        echo "✓ Detach spool exists with $FILE_COUNT file(s)"
        ls -la "$DETACH_SPOOL_A"/ | head -20

        # .notified ファイルの確認
        NOTIFIED_COUNT=$(find "$DETACH_SPOOL_A" -name "*.notified" | wc -l)
        if [ "$NOTIFIED_COUNT" -gt 0 ]; then
            echo ""
            echo "✓ Found $NOTIFIED_COUNT .notified file(s)"
        else
            echo ""
            echo "⚠ No .notified files found"
        fi
    else
        echo "⚠ Detach spool exists but is empty"
    fi
else
    echo "⚠ Detach spool does not exist"
fi

echo ""

# Step 5c: A のログで detach 通知を確認
echo "--- Tenant A detach notification ---"
if grep -q "← detach notice" "$LOG_A"; then
    echo "✓ Detach notification detected in tenant A log"
    grep "← detach notice" "$LOG_A" | tail -5
else
    echo "⚠ Detach notification NOT detected in tenant A log"
fi

echo ""

# Step 5d: B のログに detach が漏れていないか確認
echo "--- Tenant B isolation check ---"
if grep -qE "(detach-run|detach notice|← detach)" "$LOG_B"; then
    echo "✗ Detach LEAKED to tenant B log (isolation broken!)"
    grep -E "(detach)" "$LOG_B" | tail -10
else
    echo "✓ No detach activity in tenant B log (correctly isolated)"
fi

echo ""

# Step 5e: B の detach spool が空か確認
DETACH_SPOOL_B="$TEST_DIR/journals/detached/${KEY_B}"
if [ -d "$DETACH_SPOOL_B" ]; then
    FILE_COUNT=$(find "$DETACH_SPOOL_B" -type f | wc -l)
    if [ "$FILE_COUNT" -eq 0 ]; then
        echo "✓ Tenant B detach spool is empty (correctly isolated)"
    else
        echo "✗ Tenant B detach spool contains $FILE_COUNT file(s) (isolation may be broken)"
        ls -la "$DETACH_SPOOL_B/"
    fi
else
    echo "✓ Tenant B detach spool does not exist (correctly isolated)"
fi

echo ""

# Step 5f: requester のログで participant からの返信を確認
echo "--- Requester received reply from participant ---"
# requester を再起動して返信を受信
CODEX_HOME_DIR="$TEST_DIR/codex-home-requester" \
timeout 10s "$BRIDGE" \
  --participant "$REQUESTER" \
  --tenant "$TENANT_A" \
  --log-level info \
  >> "$LOG_REQUESTER" 2>&1 || true

if grep -qE "(← message.*from.*@${PARTICIPANT})" "$LOG_REQUESTER"; then
    echo "✓ Requester received reply from participant"
    grep -E "(← message.*from.*@${PARTICIPANT})" "$LOG_REQUESTER" | tail -3
else
    echo "⚠ Requester did NOT receive reply"
fi

echo ""
echo "=== Test 4 E2E Retry complete ==="
echo ""
echo "Success criteria:"
echo "  1. Both bridges ran simultaneously"
echo "  2. Tenant A executed detach (real command, not manual record)"
echo "  3. .notified file created in tenant A spool"
echo "  4. Detach notification in tenant A log only"
echo "  5. No detach activity in tenant B (isolation)"
echo "  6. Hub received termination message (check with agent-hub tools)"
echo ""
echo "Logs:"
echo "  Tenant A: $LOG_A"
echo "  Tenant B: $LOG_B"
echo "  Requester: $LOG_REQUESTER"
