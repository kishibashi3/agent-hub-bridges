#!/bin/bash
# Test 2 E2E: 旧名 journal からの再送を E2E で確認
#
# 判定基準:
# - `entry replayed successfully` のログが出る
# - journal から消える
# - turn の正常終了
# - `.notified` が残る（detach の場合）
#
# TODO (@knowledge からの返答待ち):
# - 宛先 participant を hub に登録する方法
# - bridge を起動して hub に接続する方法
# - 再送成功を hub 側で確認する方法

set -e

TEST_DIR="/tmp/codex2-e2e-484/test2-e2e"
rm -rf "$TEST_DIR"
mkdir -p "$TEST_DIR/journals" "$TEST_DIR/codex-home" "$TEST_DIR/logs"

export AGENT_HUB_JOURNAL_DIR="$TEST_DIR/journals"
export AGENT_HUB_URL="${AGENT_HUB_URL:-http://127.0.0.1:3000/mcp}"
export GITHUB_PAT="${GITHUB_PAT}"

BRIDGE="/home/hatch/app/agent-hub-bridges/bridge-codex2/bridge-codex2"
PARTICIPANT="test2sender"
TENANT="test2tenant"
RECIPIENT="test2recipient"
LOG_FILE="$TEST_DIR/logs/bridge.log"

echo "=== Test 2 E2E: journal replay from legacy location ==="
echo ""

# Step 1: 宛先 participant を hub に登録する
# TODO: @knowledge に確認中

# Step 2: 正しい形式の未送信 entry を旧名 journal に作成
echo "Step 2: Creating unsent journal entry in legacy location..."

JOURNAL_PATH="$AGENT_HUB_JOURNAL_DIR/${PARTICIPANT}.journal"
ENTRY_ID="test-$(date +%s)-$(head -c 8 /dev/urandom | xxd -p)"
CREATED_AT=$(date -u +"%Y-%m-%dT%H:%M:%S.%NZ")

cat > "$JOURNAL_PATH" <<EOF
{"id":"${ENTRY_ID}","to":"@${RECIPIENT}","message":"Test message from legacy journal","caused_by":"","created_at":"${CREATED_AT}"}
EOF

echo "Created journal entry:"
cat "$JOURNAL_PATH" | jq .
echo ""

# Step 3: tenant 付きで bridge を起動（移行と再送を実行）
echo "Step 3: Starting bridge with tenant..."
echo "Log file: $LOG_FILE"
echo ""

# TODO: bridge を起動して hub に接続
# TODO: 再送が成功するまで待つ（timeout なし）

# Step 4: 判定基準を確認
echo "Step 4: Checking E2E results..."
echo ""

# 判定基準:
# [ ] `entry replayed successfully` のログが出る
# [ ] journal から消える
# [ ] turn の正常終了

echo "=== Test 2 E2E draft complete ==="
echo ""
echo "Waiting for @knowledge response to complete implementation"
