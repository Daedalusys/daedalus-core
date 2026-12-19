#!/usr/bin/env bash
#
# agent 侧异构 E2E 驱动:把 daedalus-agent 装到 Ubuntu / Debian / RHEL 三类
# 宿主上,经控制面发一次低危 Plan,并**回到目标机上独立核实**那次变更真的发生了。
#
# 为什么"独立核实"是硬要求:agent 侧曾经的 apply 是个只打日志就返回 nil 的桩
# (applyStub),它让 ApplyIntent 回报 SUCCESS 而机器上什么都没变,控制面因此
# 把 Plan 判成 complete。所以本脚本**不采信**控制面 / agent 的任何自我汇报
# (status / result / tx_id 都不算数),只采信在目标机上跑出来的包管理器事实
# (dpkg-query / rpm -q)。判定与 plan-c-e2e.sh 互补:那个验"控制面编排对了",
# 本脚本验"被控机上那件事真的发生了"。
#
# 用法:
#   tests/fleet/agent-e2e.sh --selftest
#       不 ssh、不碰真机。复用 core 既有的本地 fake agent 端到端判据
#       (tests/integration 的 TestFleetE2E:真 mTLS + 真 Scheduler + 真夹具),
#       再单测本脚本自己的判定原语,含一个"说谎的 agent"负对照。
#   tests/fleet/agent-e2e.sh --hosts ubuntu=<ssh别名>[@<可拨地址>] [debian12=... rhel9=...]
#       真机矩阵:逐台装 agent → node add → node list → 低危 Plan + 目标机独立
#       核实 → 高危 Plan(container:既无内建回滚点也无执行器凭据)当场 dirty,
#       且目标机 agent 审计链在提交前后零增长(证明一个 RPC 都没发)。
#       需要:
#         - 控制面 mTLS 客户端凭证:DAEDALUS_FLEET_CLIENT_CERT / _KEY / DAEDALUS_FLEET_CA
#         - agent 出货包(二选一,**都缺或都给即退出 1**):
#             DAEDALUS_AGENT_RELEASE=vX.Y.Z  从 GitHub Release 取件并核对
#                                            SHA256SUMS(发布态正路;装完逐台断言
#                                            被控端自报 `<版本> commit=`)
#             DAEDALUS_AGENT_TARBALL=<path>  本地 tarball(开发态旁路,内含 bin/ 与
#                                            scripts/;不校验,也不断言版本)
#           取件跑在驱动机上,故驱动机需有可用的 gh(已 gh auth login);
#           目标机不需要 gh —— 包由本驱动经 ssh 送过去。
#         - 目标机有 systemd 与免密 sudo(install.sh 的前置)
#         - **各目标机的 agent 必须共用同一张 CA**:agent 首启会自举自己的 CA,而
#           控制面对一个 Plan 里的所有节点只持有一份客户端证书,三台各一套 CA 时
#           plan submit 谁都连不上。故须在 install 之前把同一张 CA 与各自签发的
#           服务端证书铺进 /etc/daedalus-agent/tls/(覆盖 ca.pem/agent.pem/agent.key,
#           配置里 cert_path/key_path/ca_path/ca_key_path 四个路径都非空才会开 mTLS)。
#           服务端证书的 SAN 必须是控制面拨号地址的 host 段(本驱动的用法是 localhost)。
#         - 目标机需已可用的包索引:cloud image 预置的索引可能指向归档里已被撤下
#           的版本,不刷新会让 package.set 因"取不到包"这种与被测对象无关的原因失败。
#
# 退出码:0 全部断言通过;非 0 表示有断言失败(逐条打印)。
#
# 证据:真机跑完把观察照实填进 tests/fleet/EVIDENCE/<日期>-agent-e2e.md。
# 与期望不符之处不隐瞒;发现缺陷开 issue 并把编号写进证据文件。

set -euo pipefail

# 真机驱动最怕"静默中断":set -e 下任何意外失败都会让整轮以半截日志收场,现场
# 看不出是哪一步。留一条 ERR 线索指名出错行,便于事后定位。
trap 'echo "agent-e2e: 第 $LINENO 行意外失败(exit=$?)" >&2' ERR

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
FIXTURES="$HERE/fixtures"
HOST_BIN="${DAEDALUS_HOST_BIN:-$ROOT/bin/daedalus-host}"
SSH="${DAEDALUS_SSH:-ssh}"
JQ="${DAEDALUS_JQ:-jq}"
AGENT_PORT="${DAEDALUS_AGENT_PORT:-9443}"
WANT_PKG="${DAEDALUS_E2E_PACKAGE:-nginx}"
POLICY_FILE="$ROOT/files/system/opt/daedalus/shared/policy.toml"

# 取件层:release 资产名推导 / 下载 + 校验和 / 装完的版本断言。三个函数只在这一处
# 定义,真机矩阵与自检共用同一份判定代码。
# shellcheck source=tests/fleet/lib/agent-release.sh
. "$HERE/lib/agent-release.sh"

# 目标机审计链取证(数行数):与 plan-c 混合腿共用同一份实现,高危腿的"零 RPC"
# 判据就建在它之上。
# shellcheck source=tests/fleet/lib/agent-audit.sh
. "$HERE/lib/agent-audit.sh"

# 本轮解析出的 agent 出货 tarball(绝对路径),由 resolve_agent_tarball 填。全轮
# 只解析一次:release 模式下重复下载是纯浪费,且每台机器各下一份会让"哪个包装的"
# 出现多个版本。
AGENT_TARBALL_RESOLVED=""

# 用仓内那份真实 policy.toml 判风险,而不是回退内置默认值 —— 判定表本身就是
# 单一事实源,用副本会掩盖"策略改动影响 Plan 判定"这类问题。操作者已显式
# 指定 DAEDALUS_POLICY_PATH 时不覆盖。
if [ -z "${DAEDALUS_POLICY_PATH:-}" ] && [ -r "$POLICY_FILE" ]; then
    export DAEDALUS_POLICY_PATH="$POLICY_FILE"
fi

pass=0
fail=0

ok()   { echo "  ok   - $*"; pass=$((pass + 1)); }
bad()  { echo "  FAIL - $*" >&2; fail=$((fail + 1)); }
step() { echo; echo "== $*"; }

# assert_jq <描述> <jq 表达式> <JSON>
assert_jq() {
    local desc="$1" expr="$2" json="$3"
    if printf '%s' "$json" | "$JQ" -e "$expr" >/dev/null 2>&1; then
        ok "$desc"
    else
        bad "$desc(jq: $expr)"
        echo "    实际输出: $json" >&2
    fi
}

# Topic files hold the extracted primitives/plan/target/selftest/matrix blocks;
# sourced in the same order they appeared inline before.
. "$(dirname "${BASH_SOURCE[0]}")/agent-e2e-primitives.sh"
. "$(dirname "${BASH_SOURCE[0]}")/agent-e2e-plan.sh"
. "$(dirname "${BASH_SOURCE[0]}")/agent-e2e-target.sh"
. "$(dirname "${BASH_SOURCE[0]}")/agent-e2e-selftest.sh"
. "$(dirname "${BASH_SOURCE[0]}")/agent-e2e-matrix.sh"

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
        --package) shift; WANT_PKG="${1:-nginx}" ;;
        -h|--help) sed -n '2,42p' "${BASH_SOURCE[0]}"; exit 0 ;;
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
            echo "用法:tests/fleet/agent-e2e.sh --hosts key=<ssh别名>[@<可拨地址>] ..." >&2
            exit 2
        fi
        if [ ! -x "$HOST_BIN" ]; then
            echo "找不到 daedalus-host 二进制($HOST_BIN);先 just go-build,或用 DAEDALUS_HOST_BIN 指定。" >&2
            exit 2
        fi
        for v in DAEDALUS_FLEET_CLIENT_CERT DAEDALUS_FLEET_CLIENT_KEY DAEDALUS_FLEET_CA; do
            if [ -z "${!v:-}" ]; then
                echo "缺少控制面 mTLS 客户端凭证:$v" >&2
                exit 2
            fi
        done
        # 取件来源必须在**动手装之前**定下来:配错(两个都给 / 都不给)时先报错退出 1,
        # 而不是装到一半才发现没包可用,留下半轮被改过的机器。
        if ! resolve_agent_tarball; then
            exit 1
        fi
        # 每次矩阵用独立的 fleet 根:node_id 每次 Register 都会轮换,复用同一个
        # 注册表会把上一轮的僵尸行算进"节点数"断言里。
        export DAEDALUS_FLEET_DIR
        DAEDALUS_FLEET_DIR="$(mktemp -d)"
        echo "fleet 根目录:$DAEDALUS_FLEET_DIR"
        run_matrix "${hosts[@]}"
        ;;
    *)
        sed -n '2,42p' "${BASH_SOURCE[0]}"
        exit 2
        ;;
esac

# 汇总之后就不是"意外失败"了:关掉 ERR 线索,免得把正常的非零退出也报成异常。
trap - ERR
echo
echo "agent-e2e: $pass 通过 / $fail 失败"
[ "$fail" -eq 0 ]
