#!/usr/bin/env bash
# stop-bridge.sh — bridge worker を停止して inventory を更新する
#
# 使い方:
#   scripts/stop-bridge.sh --participant <handle>     # 単体停止
#   scripts/stop-bridge.sh --dead              # hub 切断中 bridge を一括終了
#
# --dead モード:
#   circuit breaker が書いた /tmp/agent-hub-bridge-*.dead マーカーを検索し、
#   対応するプロセスを kill して inventory を更新する (issue #82)。
#   このマーカーを書くのは Python 版の bridge (agent-hub-bridge-claude) なので、
#   同じ handle で動く bridge-claude2 等は止めない。
#
# 対象: agent-hub-bridge-claude / bridge-claude2 / bridge-codex2。
#   -participant / --participant / -p / --user 等の書き方の違いは問わない。
#   同じ handle の bridge が複数あれば (二重起動・tenant 違い) すべて止める。
#   SIGTERM を送るだけで終了は待たない (drain が処理中のターンを待つことがある)。
#
# systemd 管理の bridge (bridge-*@<handle>.service) は、kill しても Restart=always で
# 戻るので止めない。systemctl stop を案内して終了コード 1 で終わる。
#
# 環境変数:
#   BRIDGE_INVENTORY   inventory ファイルの絶対パス (省略時は AGENT_HUB_ROLES から自動検出)
#   AGENT_HUB_ROLES    自動検出用 — パスを '-' で置換して .claude/projects/ の key にする
#
# 例:
#   BRIDGE_INVENTORY=~/.claude/projects/foo/bridge-inventory.md \
#     ./scripts/stop-bridge.sh --dead

set -euo pipefail

# ---------------------------------------------------------------------------
# inventory ファイルのパス解決
# ---------------------------------------------------------------------------
if [[ -z "${BRIDGE_INVENTORY:-}" ]]; then
    if [[ -n "${AGENT_HUB_ROLES:-}" ]]; then
        project_key=$(echo "$AGENT_HUB_ROLES" | sed 's|/|-|g')
        BRIDGE_INVENTORY="$HOME/.claude/projects/${project_key}/bridge-inventory.md"
    fi
fi

# ---------------------------------------------------------------------------
# 引数パース
# ---------------------------------------------------------------------------
mode="user"  # default: --participant モード
user_handle=""

while [[ $# -gt 0 ]]; do
    case "$1" in
        --participant)
            user_handle="$2"
            mode="user"
            shift 2
            ;;
        --dead)
            mode="dead"
            shift
            ;;
        -h|--help)
            echo "usage: $0 --participant <handle>"     >&2
            echo "       $0 --dead"              >&2
            echo ""                              >&2
            echo "  --participant <handle>  指定 bridge を停止して inventory を更新する" >&2
            echo "  --dead                 dead marker (/tmp/agent-hub-bridge-*.dead) の" >&2
            echo "                         bridge を一括 kill して inventory を更新する"  >&2
            exit 0
            ;;
        *)
            echo "error: unknown argument: $1" >&2
            echo "usage: $0 --participant <handle> | --dead" >&2
            exit 2
            ;;
    esac
done

# ---------------------------------------------------------------------------
# helper: handle の形式を検証する (Minor #2: sed injection 防止)
# handle は英数字・ハイフン・アンダースコアのみ許可する。
# ---------------------------------------------------------------------------
_validate_handle() {
    local h="$1"
    if [[ -z "$h" ]]; then
        echo "error: handle is empty" >&2
        return 1
    fi
    if [[ ! "$h" =~ ^[a-zA-Z0-9_-]+$ ]]; then
        echo "error: invalid handle format: '${h}' (must match [a-zA-Z0-9_-]+)" >&2
        return 1
    fi
}

# ---------------------------------------------------------------------------
# helper: handle の bridge を管理している systemd unit 名を出す (なければ何も出さない)
# RestartSec の待ち中はプロセスが無いので、unit の状態も見る。
# ---------------------------------------------------------------------------
_systemd_unit() {
    local h="$1" p t unit state
    shift
    for p in "$@"; do
        unit=$(grep -oE "bridge-[a-z0-9]+@${h}\.service" "/proc/${p}/cgroup" 2>/dev/null | head -1 || true)
        if [[ -n "$unit" ]]; then
            echo "$unit"
            return 0
        fi
    done
    command -v systemctl >/dev/null 2>&1 || return 0
    for t in bridge-claude2 bridge-codex2; do
        unit="${t}@${h}.service"
        state=$(systemctl show "$unit" -p ActiveState --value 2>/dev/null || true)
        case "$state" in
            active|activating|reloading|deactivating)
                echo "$unit"
                return 0
                ;;
        esac
    done
}

# ---------------------------------------------------------------------------
# helper: bridge を 1 件停止して inventory を更新する
# ---------------------------------------------------------------------------
_stop_one() {
    local handle="$1"
    local reason="${2:-manual}"  # Minor #3: :-fallback で空文字も "manual" に正規化

    # handle の形式検証 (sed injection 防止)
    _validate_handle "$handle" || return 1

    local names='agent-hub-bridge-claude|bridge-claude2|bridge-codex2'
    [[ "$mode" == "dead" ]] && names='agent-hub-bridge-claude'

    # 先頭から当てる: 引数にこの文字列を含むだけの別プロセス (shell / claude) を除く。
    # 名前の直後は flag に限る: detach / detach-run 等のサブコマンドを除く。
    local pattern="^([^ ]*/)?(python[0-9.]* )?([^ ]*/)?(${names})(@[^ ]+)? (-.* )?--?(participant|p|user)[ =]${handle}( |\$)"
    local pids=() p
    while read -r p; do
        pids+=("$p")
    done < <(pgrep -f -- "$pattern" || true)
    local PID="${pids[*]:-}"

    if [[ "$mode" != "dead" ]]; then
        local unit
        unit=$(_systemd_unit "$handle" ${pids[@]+"${pids[@]}"})
        if [[ -n "$unit" ]]; then
            echo "error: @${handle} は systemd 管理です (${unit}, pid=${PID:-none})。kill しても再起動されるので止めません" >&2
            echo "       sudo systemctl stop ${unit}" >&2
            echo "       再起動だけなら: sudo systemctl restart ${unit}" >&2
            return 1
        fi
    fi

    if [[ ${#pids[@]} -eq 0 ]]; then
        echo "info: @${handle} — no running process found" >&2
    else
        local failed=0
        for p in "${pids[@]}"; do
            if kill "$p" 2>/dev/null; then
                echo "sent SIGTERM to @${handle} (pid=${p})" >&2
            elif ps -p "$p" >/dev/null 2>&1; then
                echo "error: kill failed for @${handle} (pid=${p})" >&2
                failed=1
            fi
        done
        # 止められていないのに inventory と dead marker を片付けない
        [[ $failed -eq 0 ]] || return 1
    fi

    # inventory 更新 (BRIDGE_INVENTORY が有効な場合のみ)
    if [[ -n "${BRIDGE_INVENTORY:-}" ]] && [[ -f "$BRIDGE_INVENTORY" ]]; then
        local NOW
        NOW=$(date '+%Y-%m-%d %H:%M')

        # Critical #1 (BSD sed 互換): -i.bak で macOS/BSD sed に対応し、
        # 即座に .bak を削除することで副作用ファイルを残さない。
        # 参考: kishibashi3/agent-hub-roles#11

        # Currently running テーブルから該当行を削除
        sed -i.bak "/\`@${handle}\`/d" "$BRIDGE_INVENTORY" \
            && rm -f "${BRIDGE_INVENTORY}.bak"

        # Activity log に stop エントリを追加
        sed -i.bak "/^新しいエントリを上に追加/a - ${NOW} — **stop** \`@${handle}\` — ${reason} (pid=${PID:-unknown})" \
            "$BRIDGE_INVENTORY" \
            && rm -f "${BRIDGE_INVENTORY}.bak"

        echo "inventory updated: $BRIDGE_INVENTORY" >&2
    fi

    # dead marker が残っていれば削除
    local dead_marker="/tmp/agent-hub-bridge-${handle}.dead"
    if [[ -f "$dead_marker" ]]; then
        rm -f "$dead_marker"
        echo "removed dead marker: $dead_marker" >&2
    fi
}

# ---------------------------------------------------------------------------
# --dead モード: dead marker を持つ bridge を一括終了
# ---------------------------------------------------------------------------
if [[ "$mode" == "dead" ]]; then
    # /tmp/agent-hub-bridge-*.dead を glob (nullglob で 0 件でもエラーにしない)
    shopt -s nullglob
    dead_files=(/tmp/agent-hub-bridge-*.dead)
    shopt -u nullglob

    if [[ ${#dead_files[@]} -eq 0 ]]; then
        echo "info: no dead bridges found (no /tmp/agent-hub-bridge-*.dead files)" >&2
        exit 0
    fi

    count=0
    for dead_file in "${dead_files[@]}"; do
        [[ -f "$dead_file" ]] || continue

        # ファイル名から handle を取得:
        #   /tmp/agent-hub-bridge-bridges-impl.dead → bridges-impl
        local_handle=$(basename "$dead_file" .dead)
        local_handle="${local_handle#agent-hub-bridge-}"

        echo "processing dead bridge: @${local_handle} (marker=${dead_file})" >&2
        _stop_one "$local_handle" "dead bridge cleanup" || {
            echo "warning: failed to stop @${local_handle}, skipping" >&2
            continue
        }
        (( count++ )) || true
    done

    echo "done: cleaned up ${count} dead bridge(s)" >&2
    exit 0
fi

# ---------------------------------------------------------------------------
# --participant モード: 単体停止
# ---------------------------------------------------------------------------
if [[ -z "$user_handle" ]]; then
    echo "error: --participant <handle> is required" >&2
    echo "usage: $0 --participant <handle>" >&2
    echo "       $0 --dead" >&2
    exit 2
fi

_stop_one "$user_handle" "manual stop"
