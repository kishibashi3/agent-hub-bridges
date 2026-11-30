#!/usr/bin/env bash
# generate-systemd-env.sh — participant ごとの systemd EnvironmentFile を生成
#
# 使い方:
#   scripts/generate-systemd-env.sh <participant> [--workdir <path>] [--tenant <name>]
#
# 例:
#   scripts/generate-systemd-env.sh bridges-impl --workdir ~/app/agent-hub-bridges --tenant agent-hub
#   scripts/generate-systemd-env.sh ntv-jira --workdir ~/projects/ntv-tools
#
# 生成先: ~/.agent-hub/systemd/<participant>.env
#
# issue #252: idle timeout 後の自動再起動に向けた systemd 化

set -euo pipefail

SYSTEMD_ENV_DIR="${SYSTEMD_ENV_DIR:-$HOME/.agent-hub/systemd}"

log() { echo "[generate-systemd-env] $*" >&2; }
die() { log "ERROR: $*"; exit 1; }

# 引数チェック
if [[ $# -lt 1 ]]; then
    cat >&2 <<EOF
usage: $0 <participant> [--workdir <path>] [--tenant <name>]

例:
  $0 bridges-impl --workdir ~/app/agent-hub-bridges --tenant agent-hub
  $0 ntv-jira --workdir ~/projects/ntv-tools

生成先: $SYSTEMD_ENV_DIR/<participant>.env
EOF
    exit 2
fi

participant="$1"
shift

# participant の形式検証
if [[ ! "$participant" =~ ^[a-zA-Z0-9_-]+$ ]]; then
    die "invalid participant format: '${participant}'"
fi

# オプション解析
workdir=""
tenant=""

while [[ $# -gt 0 ]]; do
    case "$1" in
        --workdir)
            [[ $# -lt 2 ]] && die "--workdir requires an argument"
            workdir="$2"
            shift 2
            ;;
        --tenant)
            [[ $# -lt 2 ]] && die "--tenant requires an argument"
            tenant="$2"
            shift 2
            ;;
        *)
            die "unknown option: $1"
            ;;
    esac
done

# workdir の検証（指定された場合）
if [[ -n "$workdir" ]]; then
    # ~ 展開
    workdir="${workdir/#\~/$HOME}"
    if [[ ! -d "$workdir" ]]; then
        die "workdir does not exist: $workdir"
    fi
    # 絶対パスに変換
    workdir=$(cd "$workdir" && pwd)
fi

# 出力ディレクトリ作成
mkdir -p "$SYSTEMD_ENV_DIR"
chmod 700 "$SYSTEMD_ENV_DIR"

# 環境ファイル生成
env_file="$SYSTEMD_ENV_DIR/${participant}.env"

log "generating env file: $env_file"

cat > "$env_file" <<EOF
# systemd EnvironmentFile for bridge-claude2@${participant}.service
# Generated at $(date -u +"%Y-%m-%dT%H:%M:%SZ")

# Participant
BRIDGE_PARTICIPANT=${participant}

# Workdir (optional)
${workdir:+BRIDGE_WORKDIR=${workdir}}

# Tenant (optional)
${tenant:+BRIDGE_TENANT=${tenant}}
EOF

chmod 600 "$env_file"

log "env file created: $env_file"
log "workdir: ${workdir:-<not set>}"
log "tenant: ${tenant:-<not set>}"

echo
echo "Next steps:"
echo "  1. Review the generated file: $env_file"
echo "  2. Create systemd unit: sudo cp systemd/bridge-claude2@.service.template /etc/systemd/system/bridge-claude2@${participant}.service"
echo "  3. Reload systemd: sudo systemctl daemon-reload"
echo "  4. Start bridge: sudo systemctl start bridge-claude2@${participant}"
echo "  5. Enable auto-start: sudo systemctl enable bridge-claude2@${participant}"
