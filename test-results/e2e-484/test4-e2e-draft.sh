#!/bin/bash
# Test 4 E2E: tenant 分離での detach 通知を E2E で確認
#
# 判定基準:
# - A・B を同時に起動したまま（timeout なし）
# - A の依頼で実際に detach を流す
# - A の hub に便が届く
# - B の hub に便が届かない
#
# TODO (@knowledge からの返答待ち):
# - participant を hub に登録する方法（2 つの tenant で同じ participant）
# - A・B を同時に起動する方法
# - A から detach コマンドを実行する方法
# - A の hub に便が届いたことを確認する方法
# - B の hub に便が届かないことを確認する方法

set -e

TEST_DIR="/tmp/codex2-e2e-484/test4-e2e"
rm -rf "$TEST_DIR"
mkdir -p "$TEST_DIR/journals" "$TEST_DIR/codex-home-a" "$TEST_DIR/codex-home-b" "$TEST_DIR/logs"

export AGENT_HUB_JOURNAL_DIR="$TEST_DIR/journals"
export AGENT_HUB_URL="${AGENT_HUB_URL:-http://127.0.0.1:3000/mcp}"
export GITHUB_PAT="${GITHUB_PAT}"

BRIDGE="/home/hatch/app/agent-hub-bridges/bridge-codex2/bridge-codex2"
PARTICIPANT="shareduser"
TENANT_A="tenantA"
TENANT_B="tenantB"
REQUESTER="test4requester"

echo "=== Test 4 E2E: tenant isolation for detach notifications ==="
echo ""

# Step 1: participant を hub に登録する（2 つの tenant で）
# TODO: @knowledge に確認中

# Step 2: A・B を同時に起動する
echo "Step 2: Starting bridges for tenant A and B..."
# TODO: A・B を background で起動
# TODO: 両方が hub に接続したことを確認

# Step 3: A の依頼で detach コマンドを実行
echo "Step 3: Executing detach command via tenant A..."
# TODO: A に対して detach コマンドを送信する方法

# Step 4: 判定基準を確認
echo "Step 4: Checking E2E results..."
echo ""

# 判定基準:
# [ ] A の hub に便が届く
# [ ] B の hub に便が届かない
# [ ] `.notified` が A の spool にのみ残る

echo "=== Test 4 E2E draft complete ==="
echo ""
echo "Waiting for @knowledge response to complete implementation"
