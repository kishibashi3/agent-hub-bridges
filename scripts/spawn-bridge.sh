#!/usr/bin/env bash
# spawn-bridge.sh — bridge worker を適切な env で起動する
#
# 使い方:
#   scripts/spawn-bridge.sh <participant> [--workdir <path>] [--tenant <name>] [bridge options...]
#
# 例:
#   scripts/spawn-bridge.sh ntv-jira --workdir ~/projects/ntv-tools
#   scripts/spawn-bridge.sh bridges-impl --workdir ~/app/agent-hub-bridges
#
# 環境変数の読み込み順序:
#   1. ~/.agent-hub/fleet.env               全 bridge 共通（GITHUB_PAT 等）
#   2. ~/.agent-hub/env/<group>.env         グループ別（JIRA_API_TOKEN 等）
#   3. ~/.agent-hub/env/<participant>.env   participant 専用（オプション）
#
# グループの判定:
#   - ntv-jira                             → ntv-jira.env（JIRA_API_TOKEN）
#   - ntv-log-analyzer, cae-coder, ntv-backend-coder → ntv-iac.env（PULUMI_CONFIG_PASSPHRASE）
#   - その他                                → グループ env なし
#
# 環境変数:
#   FLEET_ENV_FILE        共通 env ファイル（既定: ~/.agent-hub/fleet.env）
#   FLEET_ENV_DIR         グループ/participant 別 env ディレクトリ（既定: ~/.agent-hub/env）
#   FLEET_BIN_DIR         bridge binary ディレクトリ（既定: ~/.agent-hub/bin）
#   BRIDGE_TYPE           起動する bridge の種類（既定: bridge-claude2）
#
# issue #391: fleet.env の平文トークンを用途ごとに分け、必要な bridge にだけ渡す

set -euo pipefail

FLEET_ENV_FILE="${FLEET_ENV_FILE:-$HOME/.agent-hub/fleet.env}"
FLEET_ENV_DIR="${FLEET_ENV_DIR:-$HOME/.agent-hub/env}"
FLEET_BIN_DIR="${FLEET_BIN_DIR:-$HOME/.agent-hub/bin}"
BRIDGE_TYPE="${BRIDGE_TYPE:-bridge-claude2}"

log() { echo "[spawn-bridge] $*" >&2; }
die() { log "ERROR: $*"; exit 1; }

# 引数チェック
if [[ $# -lt 1 ]]; then
    cat >&2 <<EOF
usage: $0 <participant> [bridge options...]

例:
  $0 ntv-jira --workdir ~/projects/ntv-tools
  $0 bridges-impl --workdir ~/app/agent-hub-bridges

環境変数で起動する bridge の種類を変更できます:
  BRIDGE_TYPE=bridge-codex2 $0 codex-impl
EOF
    exit 2
fi

participant="$1"
shift  # 残りの引数は bridge に渡す

# participant の形式検証（英数字・ハイフン・アンダースコアのみ）
if [[ ! "$participant" =~ ^[a-zA-Z0-9_-]+$ ]]; then
    die "invalid participant format: '${participant}' (must match [a-zA-Z0-9_-]+)"
fi

# bridge binary のパス解決
bridge_bin="$FLEET_BIN_DIR/$BRIDGE_TYPE"
if [[ ! -x "$bridge_bin" ]]; then
    # PATH から探す fallback
    if ! bridge_bin=$(command -v "$BRIDGE_TYPE" 2>/dev/null); then
        die "$BRIDGE_TYPE binary not found in $FLEET_BIN_DIR or PATH"
    fi
fi

log "participant: $participant"
log "bridge: $bridge_bin"

# 1. 共通 env を読み込む
if [[ -f "$FLEET_ENV_FILE" ]]; then
    log "loading common env: $FLEET_ENV_FILE"
    # shellcheck disable=SC1090
    source "$FLEET_ENV_FILE"
else
    log "warning: common env file not found: $FLEET_ENV_FILE"
fi

# 2. グループ別 env を読み込む
group_env=""
case "$participant" in
    ntv-jira)
        group_env="$FLEET_ENV_DIR/ntv-jira.env"
        ;;
    ntv-log-analyzer|cae-coder|ntv-backend-coder)
        group_env="$FLEET_ENV_DIR/ntv-iac.env"
        ;;
esac

if [[ -n "$group_env" ]]; then
    if [[ -f "$group_env" ]]; then
        log "loading group env: $group_env"
        # shellcheck disable=SC1090
        source "$group_env"
    else
        log "warning: group env file not found: $group_env (skipping)"
    fi
fi

# 3. participant 専用 env を読み込む（オプション）
participant_env="$FLEET_ENV_DIR/${participant}.env"
if [[ -f "$participant_env" ]]; then
    log "loading participant env: $participant_env"
    # shellcheck disable=SC1090
    source "$participant_env"
fi

# bridge を起動
log "starting bridge..."
exec "$bridge_bin" --participant "$participant" "$@"
