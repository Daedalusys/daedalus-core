#!/usr/bin/env bash
#
# Plan C 异构被控 E2E:控制面(fleet 客户端 / node registry / 分桶调度器 / plan CLI)
# 对三台异构被控机发起并跟踪一次跨机 Plan。
#
# 用法:
#   tests/fleet/plan-c-e2e.sh --selftest
#       不 ssh、不依赖真机:校验夹具 + 跑 core 里的真 mTLS 端到端判据
#       (tests/integration/fleet_e2e_test.go:loopback TCP + 双向证书 + 真
#       Scheduler + 真夹具)。CI 与开发机都能跑。
#   tests/fleet/plan-c-e2e.sh --hosts ubuntu24=10.0.0.11 debian12=10.0.0.12 rhel9=10.0.0.13
#       真机矩阵:逐台登记 → 口径 C(声明版本不符)→ 低危 Plan → 落点体检
#       (控制面判 low、agent 按包落点拒)→ 高危 Plan(含一台无回滚点)→ 人审恢复
#       → 混合 Plan(agent 落地 + atomic 停手)。
#       需要:各台机已按 daedalus-agent 的 install.sh 装好并 active;控制面本机
#       有 mTLS 客户端凭证(DAEDALUS_FLEET_CLIENT_CERT / _KEY / DAEDALUS_FLEET_CA)。
#
# 环境变量:
#   DAEDALUS_FLEET_GUEST_ALIASES
#       夹具机器名 → ssh 主机别名的映射(形如 "ubuntu24-a=vmu legacy-no-snapshot=vmc")。
#       控制面地址(`--hosts`)指的是 agent gRPC 端口,与"怎么登进那台机核实"是两件事;
#       口径 C 与混合两条腿要在目标机上独立核实(装没装上 / 收没收到 intent),
#       缺别名即判 FAIL —— 核实不了就不算绿,不拿控制面回报顶替。
#
# 退出码:0 全部断言通过;非 0 表示某一步断言失败(逐条打印)。
#
# 证据:真机跑完请把观察填进 tests/fleet/EVIDENCE/ 下的模板文件(照实写,
# 含与期望不符之处与对应 issue 号)。

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
FIXTURES="$ROOT/tests/fleet/fixtures"
HOST_BIN="${DAEDALUS_HOST_BIN:-$ROOT/bin/daedalus-host}"

# 目标机审计链取证(数行数)与 agent-e2e 高危腿共用同一份实现:两边都靠"链上
# 有没有新行"证明 intent 到没到过那台机,口径不许各写一套。
# shellcheck source=tests/fleet/lib/agent-audit.sh
. "$ROOT/tests/fleet/lib/agent-audit.sh"

pass=0
fail=0

ok()   { echo "  ok   - $*"; pass=$((pass + 1)); }
bad()  { echo "  FAIL - $*" >&2; fail=$((fail + 1)); }
step() { echo; echo "== $*"; }

# assert_jq <描述> <jq 表达式> <stdin 的 JSON>
assert_jq() {
    local desc="$1" expr="$2" json="$3"
    if echo "$json" | jq -e "$expr" >/dev/null 2>&1; then
        ok "$desc"
    else
        bad "$desc(jq: $expr)"
        echo "    实际输出: $json" >&2
    fi
}

# Topic files hold the extracted selftest/matrix/landing blocks; sourced in the
# same order they appeared inline before.
. "$(dirname "${BASH_SOURCE[0]}")/plan-c-e2e-selftest.sh"
. "$(dirname "${BASH_SOURCE[0]}")/plan-c-e2e-matrix.sh"
. "$(dirname "${BASH_SOURCE[0]}")/plan-c-e2e-landing.sh"

run_matrix() {
    local hosts=("$@")
    register_hosts "${hosts[@]}"
    verify_node_list "${#hosts[@]}"

    local TMPD
    TMPD="$(mktemp -d)"

    # 口径 C 腿放在低危腿前面:此时 vmu 的 nginx 还是基线(未装),"装上后才核对
    # 版本"才是干净的证据;跑过一次之后 vmu 上已有 nginx,再做就只能算 no-op。
    run_version_mismatch_leg "$TMPD"

    # 低危腿不带版本诉求:Plan 的 intents 是**全局的**(一套 intents 对所有机器),
    # Ubuntu 24.04 是 1.24.0 / Debian 12 是 1.22.1 / RHEL 9 是 1.20.1 —— 声明任何一个
    # 版本都等于让其余两台在口径 C 下如实失败。要验版本口径就走上面那条专门的腿。
    step "低危腿:package.set nginx(low)"
    if render_plan "$FIXTURES/plan-low-nginx.json" "$TMPD/low.json"; then
        submit_and_check "$TMPD/low.json" complete \
            'all(.results[]; .tx_id != "")'
    else
        bad "渲染低危夹具失败"
    fi

    # 落点体检腿排在低危腿之后:它不装也不卸任何东西(拒绝发生在执行器之前),
    # 与前后两条腿都不抢状态。
    run_landing_check_leg "$TMPD"

    step "高危腿:container(high,该 kind 既无内建回滚点也无执行器凭据 → 下发前拒)"
    local nosnap="${NODE_IDS[legacy-no-snapshot]:-}"
    if [ -z "$nosnap" ]; then
        bad "没有名为 legacy-no-snapshot 的被控机(--hosts 少了它)"
    elif render_plan "$FIXTURES/plan-high-container.json" "$TMPD/high.json" "$nosnap"; then
        submit_and_check "$TMPD/high.json" dirty \
            'any(.results[]; (.message | ascii_downcase | contains("snapshot")))'
    else
        bad "渲染高危夹具失败"
    fi

    step "人审恢复(spec §4.3 三选一;本脚本演练 --skip)"
    # --skip 收的是 Plan 里的 machine_id,渲染后它就是被控机的 node_id。
    run_recovery_skip "${nosnap:-}" "$TMPD/advance.json"
    echo
    echo "  提示:回滚路径由人执行(控制面不代跑远程回滚)。dirty 时 plan status 会给出"
    echo "        每台已成功节点的本地命令:daedalus-tx rollback <tx_id>。"

    # 混合腿必须排在 container 腿之后:两条腿都用 vmc,前者要求它按 agent 登记,
    # 后者要把它重登记成 atomic(行按 node_id 覆盖,顺序反了 container 腿就换了分支)。
    run_mixed_leg "$TMPD"
}


# ------------------------------------------------------------------ main ----

mode=""
hosts=()
while [ $# -gt 0 ]; do
    case "$1" in
        --selftest) mode=selftest ;;
        --hosts)
            mode=matrix
            shift
            while [ $# -gt 0 ] && [[ "$1" != --* ]]; do hosts+=("$1"); shift; done
            continue
            ;;
        -h|--help) sed -n '2,20p' "${BASH_SOURCE[0]}"; exit 0 ;;
        *) echo "未知参数:$1" >&2; exit 2 ;;
    esac
    shift
done

case "$mode" in
    selftest)
        run_selftest
        ;;
    matrix)
        if [ "${#hosts[@]}" -eq 0 ]; then
            echo "用法:tests/fleet/plan-c-e2e.sh --hosts name=addr [name=addr ...]" >&2
            exit 2
        fi
        if [ ! -x "$HOST_BIN" ]; then
            echo "找不到 daedalus-host 二进制($HOST_BIN);先 just go-build,或用 DAEDALUS_HOST_BIN 指定。" >&2
            exit 2
        fi
        run_matrix "${hosts[@]}"
        ;;
    *)
        sed -n '2,20p' "${BASH_SOURCE[0]}"
        exit 2
        ;;
esac

echo
echo "plan-c-e2e: $pass 通过 / $fail 失败"
[ "$fail" -eq 0 ]
