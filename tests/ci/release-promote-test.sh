#!/usr/bin/env bash
# Behavioral selftest for the two "promote to Release" publishing legs.
#
# Why this must exist: the publishing legs run on two runners that execute build artifacts and only trigger on the
# shipping tier; a bug means "a Release holds an artifact that never passed verification". Nobody watches this daily,
# so every failure path is pinned here rather than relying on "the last real run was green".
#
# Coverage:
#   static  -- the publishing step runs only when **everything before succeeded** (if contains success()).
#     In GitHub Actions, once an if contains a status-check function the implicit success() is gone; writing
#     only `!cancelled()` lets artifacts that failed verification be published while the step shows green -- false green.
#   dynamic -- extract the run blocks and drive them with a fake gh, pinning: missing artifact / above 2GiB / create with --target /
#     identity check when the Release exists (never overwrite a Release pointing at another commit) / a concurrent leg
#     creating the Release first / uploaded filename must equal the asset name / temp staging cleaned / version drift rejected /
#     bounded retry after a gh blip (EOF) still completes, and exhausted retries still fail (verdict unchanged).
#
# Usage: bash tests/ci/release-promote-test.sh
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
WF="$ROOT/.github/workflows/build.yml"

PASS_N=0
FAIL_N=0
st() { # st <expected> <actual> <label>
    if [ "$1" = "$2" ]; then printf '  PASS  %s\n' "$3"; PASS_N=$((PASS_N + 1))
    else printf '  FAIL  %s (期望 %q,实际 %q)\n' "$3" "$1" "$2"; FAIL_N=$((FAIL_N + 1)); fi
}

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

printf '== release-promote-test.sh ==\n'

if [ ! -f "$WF" ]; then
    printf '  FAIL  找不到 %s\n' "$WF"
    printf 'RESULT: PROMOTE-TEST FAIL (1)\n'
    exit 1
fi

# extract_promote <nth> <if|run> -- take the if value / run body of the nth "Promote ... to GitHub Release" step.
# Walk the mapping structure by indentation rather than full-text grep: an `if:` in a comment is not the step's if.
# The name must anchor at `to GitHub Release` -- build-image has a `Promote image to :latest
# and :upstream` step, and matching only `- name: Promote` would extract it as the "first publishing step".
extract_promote() {
    awk -v nth="$1" -v what="$2" '
        /^      - name: / {
            # sel must be recomputed for every step: 1 only while "this step is the nth publishing step",
            # otherwise run blocks of later steps bleed in (the extracted script tail runs another job script).
            if ($0 ~ /^      - name: Promote .* to GitHub Release$/) { np++; sel = (np == nth) }
            else { sel = 0 }
            in_run = 0
            next
        }
        sel && what == "if" && /^        if: / { print substr($0, 13); next }
        sel && what == "run" && /^        run: \|/ { in_run = 1; next }
        sel && what == "run" && in_run {
            if ($0 == "") { print ""; next }
            if ($0 ~ /^          /) { print substr($0, 11); next }
            in_run = 0
        }
    ' "$WF"
}

QC_IF="$(extract_promote 1 if)"
ISO_IF="$(extract_promote 2 if)"
QC_SH="$TMP/promote-qcow2.sh"
ISO_SH="$TMP/promote-iso.sh"
extract_promote 1 run >"$QC_SH"
extract_promote 2 run >"$ISO_SH"

st 1 "$([ -s "$QC_SH" ] && echo 1 || echo 0)" "抽得出 qcow2 发布步骤的 run 块"
st 1 "$([ -s "$ISO_SH" ] && echo 1 || echo 0)" "抽得出 ISO 发布步骤的 run 块"
# When the wrong step is extracted (name prefix collision) the script is still "non-empty" -- prove the content really comes from the publishing leg.
st 1 "$(grep -c 'release-asset-name.sh' "$QC_SH")" "qcow2 的 run 块确实来自发布步骤"
st 1 "$(grep -c 'release-asset-name.sh' "$ISO_SH")" "ISO 的 run 块确实来自发布步骤"
# The publishing script is pure bash: any template placeholder means later steps' run blocks bled in.
st 0 "$(grep -c '\${{' "$QC_SH")" "qcow2 的 run 块未串进后续步骤(无模板占位符)"
st 0 "$(grep -c '\${{' "$ISO_SH")" "ISO 的 run 块未串进后续步骤(无模板占位符)"

# ------------------------------------------------ static gate: must have success() -----
# Without it, artifacts that failed verification are still published while the step shows green -- the whole plan's
# promise "what is published is the verified artifact" no longer holds.
for pair in "qcow2:$QC_IF" "iso:$ISO_IF"; do
    leg="${pair%%:*}"
    cond="${pair#*:}"
    st 1 "$(printf '%s' "$cond" | grep -c 'success()')" "$leg 发布步骤只在前面全部成功时才跑(if 含 success())"
done

# ------------------------------------------------------------- fake gh --------
FAKEBIN="$TMP/bin"
mkdir -p "$FAKEBIN"
cat >"$FAKEBIN/gh" <<'FAKEGH'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"$GH_LOG"

# --- transient-failure injection ----------------------------------------------
# <subcommand>_TRANSIENT_FAILS=N: the first N calls of that subcommand fail with rc=1 (diagnostic on stderr,
# simulating a transport EOF), and from call N+1 normal semantics apply.
# Orthogonal to "does the Release exist": in the real world both make gh return non-zero, but the former heals on retry
# while the latter never does -- without modeling them separately you cannot test "retry saves blips only, not absence".
tf="${GH_TRANSIENT_FAILS:-0}"
case "$1 $2" in
  "release upload")   tf="${GH_UPLOAD_TRANSIENT_FAILS:-$tf}" ;;
  "release view")     tf="${GH_VIEW_TRANSIENT_FAILS:-$tf}" ;;
  "release create")   tf="${GH_CREATE_TRANSIENT_FAILS:-$tf}" ;;
  "release download") tf="${GH_DOWNLOAD_TRANSIENT_FAILS:-$tf}" ;;
  "api "*)            tf="${GH_API_TRANSIENT_FAILS:-$tf}" ;;
esac
if [ "$tf" != "0" ]; then
  key="$GH_LOG.tf.$(printf '%s %s' "$1" "$2" | tr ' /' '__' | tr -cd '[:alnum:]._-')"
  n="$(cat "$key" 2>/dev/null || echo 0)"
  if [ "$n" -lt "$tf" ]; then
    printf '%s' "$((n + 1))" >"$key"
    printf 'gh %s: Get "https://api.github.com/...": EOF (模拟瞬断)\n' "$1 $2" >&2
    exit 1
  fi
fi

# --- normal semantics ---------------------------------------------------------
case "$1" in
  api) printf '%s\n' "${GH_API_SHA:-}"; exit "${GH_API_RC:-0}" ;;
  release)
    case "$2" in
      view)
        # Whether the Release exists is decided by **state**, not by how many times view was called: the publishing leg
        # wraps view in bounded retries, and driving by call count would let a retry misread "absent" as "present"
        # and test the wrong branch entirely. Present = this leg already attempted release create
        # (concurrent leg created it at the same instant -- the create race case).
        if [ -f "$GH_LOG.created" ]; then exit "${GH_VIEW_RC2:-${GH_VIEW_RC:-1}}"; fi
        exit "${GH_VIEW_RC:-1}" ;;
      create)
        # Record it whether it succeeds or fails: after a collision (other leg already created it), view must see it.
        : >"$GH_LOG.created"
        exit "${GH_CREATE_RC:-0}" ;;
      upload)
        # Keep a copy of each uploaded file: the checksum's core assertion is "SHA256SUMS can verify
        # the uploaded bytes", so the file contents must really be inspected, not argv counted.
        shift 3
        for f in "$@"; do
          case "$f" in --*) continue ;; */*) [ -f "$f" ] && cp "$f" "$GH_UPLOAD_DIR/" 2>/dev/null || true ;; esac
        done
        exit "${GH_UPLOAD_RC:-0}" ;;
      download)
        # Default: "Release has no SHA256SUMS yet" (rc=1); when GH_PREEXISTING_SUMS is non-empty,
        # simulate another leg having uploaded one line -- pins "append, not overwrite".
        dir=""
        while [ $# -gt 0 ]; do
          case "$1" in --dir) dir="$2"; shift 2 ;; *) shift ;; esac
        done
        if [ -n "${GH_PREEXISTING_SUMS:-}" ] && [ -n "$dir" ]; then
          printf '%s\n' "$GH_PREEXISTING_SUMS" >"$dir/SHA256SUMS"
          exit 0
        fi
        exit 1 ;;
    esac ;;
esac
exit 0
FAKEGH
chmod +x "$FAKEBIN/gh"

SHA="$(git -C "$ROOT" rev-parse HEAD)"
SHORT="${SHA:0:12}"

# run_leg <qcow2|iso> [RELEASE_TAG] -- prepare one clean workspace, run the matching run block, return its exit code.
run_leg() {
    local leg="$1" tag="${2:-}" script
    if [ "$leg" = qcow2 ]; then script="$QC_SH"; else script="$ISO_SH"; fi
    rm -rf "$TMP/ws" "$TMP/iso-verify" "$TMP/runner-temp" "$TMP/uploads" \
           "$TMP/gh.log.created" "$TMP"/gh.log.tf.*
    mkdir -p "$TMP/ws/output/qcow2" "$TMP/iso-verify/output" "$TMP/runner-temp" "$TMP/uploads"
    : >"$TMP/gh.log"
    # The ISO publishing leg reads the verdict file first (written by iso-verify.sh): only INSTALLED_LOGIN may promote.
    # ISO_VERDICT can change the verdict; __MISSING__ simulates "verdict file was not written".
    if [ "$leg" = iso ] && [ "${ISO_VERDICT:-INSTALLED_LOGIN}" != "__MISSING__" ]; then
        printf '%s\n' "${ISO_VERDICT:-INSTALLED_LOGIN}" >"$TMP/iso-verify/iso-verdict.txt"
    fi
    case "${SIZE:-0}" in
      0) ;;
      *) if [ "$leg" = qcow2 ]; then truncate -s "$SIZE" "$TMP/ws/output/qcow2/disk.qcow2"
         else truncate -s "$SIZE" "$TMP/iso-verify/output/bootc-almalinux-10-generic-iso-x86_64.iso"; fi ;;
    esac
    ( cd "$ROOT" && PATH="$FAKEBIN:$PATH" GH_LOG="$TMP/gh.log" \
      GITHUB_WORKSPACE="$TMP/ws" GITHUB_REPOSITORY="Daedalusys/daedalus-core" \
      GITHUB_SHA="${OVERRIDE_SHA:-$SHA}" RELEASE_TAG="$tag" VERIFY_WORK="$TMP/iso-verify" \
      RUNNER_TEMP="$TMP/runner-temp" GH_UPLOAD_DIR="$TMP/uploads" \
      bash "$script" ) >"$TMP/out.txt" 2>"$TMP/err.txt"
}
rc_of() { local rc=0; "$@" || rc=$?; printf '%s' "$rc"; }
upload_name() { grep '^release upload ' "$TMP/gh.log" | awk '{print $4}' | xargs -r basename; }
gh_calls() { wc -l <"$TMP/gh.log" | tr -d ' '; }

# --- A artifact missing -> rc1, never silently skip ---
st 1 "$(GH_VIEW_RC=1 rc_of run_leg qcow2)" "qcow2 缺失 → 退出码 1(不静默跳过)"
st 1 "$(grep -c '不得在产物缺失时静默跳过' "$TMP/out.txt")" "qcow2 缺失 → 报错文案可读"
st 1 "$(GH_VIEW_RC=1 rc_of run_leg iso)" "ISO 缺失 → 退出码 1(不静默跳过)"

# --- B no tag: short sha; not exists -> create (with --target) then upload ---
st 0 "$(SIZE=1300000000 GH_VIEW_RC=1 rc_of run_leg qcow2)" "qcow2 正常路径 → 退出码 0"
st 1 "$(grep -c "^release create $SHORT --target $SHA " "$TMP/gh.log")" "Release 不存在 → create 且 --target 钉本 run commit"
st "qcow2-$SHORT.qcow2" "$(upload_name)" "上传的文件名 = 目标资产名(不是 disk.qcow2)"
st 1 "$(grep -c '^release upload .*--clobber --repo Daedalusys/daedalus-core' "$TMP/gh.log")" "upload 带 --clobber(同一 ref 重跑幂等)"
# download must also use --clobber: on retry the previous attempt may have written half a file, and without it gh reports
# already exists and fails outright (retry wasted), while partial content is not truncated and re-fetched.
st 1 "$([ "$(grep -c '^release download .*--clobber' "$TMP/gh.log")" -ge 1 ] && echo 1 || echo 0)" \
    "download 带 --clobber(重试时能覆盖半截文件)"
st 0 "$(find "$TMP/runner-temp" -type f | wc -l | tr -d ' ')" "上传后清理临时落位"
st 1 "$(find "$TMP/ws/output/qcow2" -name '*.qcow2' | wc -l | tr -d ' ')" "产物目录未被污染(仍是 1 个原件)"
# The checksum must be produced from the same source as the asset: content genuinely verifies the uploaded bytes, not an empty table
st 1 "$(grep -c '^release upload .*SHA256SUMS' "$TMP/gh.log")" "upload 同时带 SHA256SUMS"
st 1 "$( ( cd "$TMP/uploads" && sha256sum -c --strict SHA256SUMS >/dev/null 2>&1 ) && echo 1 || echo 0 )" \
    "SHA256SUMS 能校验被上传的资产字节(内容真的对得上)"

# --- C exists and tag points at this run's commit -> fill in only, do not create ---
st 0 "$(SIZE=1300000000 GH_VIEW_RC=0 GH_API_SHA="$SHA" rc_of run_leg qcow2)" "已存在且 tag 指向本 commit → 退出码 0"
st 0 "$(grep -c '^release create ' "$TMP/gh.log")" "已存在 → 不再 create"
st 1 "$(grep -c '^release upload ' "$TMP/gh.log")" "已存在 → 仍补传资产"

# --- D exists but tag points at another commit -> must reject (never overwrite another's Release) ---
st 1 "$(SIZE=1300000000 GH_VIEW_RC=0 GH_API_SHA=deadbeefdeadbeefdeadbeefdeadbeefdeadbeef \
    rc_of run_leg qcow2)" "已存在但 tag 指向别的 commit → 退出码 1"
st 0 "$(grep -c '^release upload ' "$TMP/gh.log")" "tag 不匹配 → gh 零上传"

# --- E concurrency: create collides but the other leg already created the Release -> continue uploading assets ---
st 0 "$(SIZE=1300000000 GH_VIEW_RC=1 GH_VIEW_RC2=0 GH_CREATE_RC=1 GH_API_SHA="$SHA" \
    rc_of run_leg qcow2)" "create 撞车但 Release 已存在 → 退出码 0(视为成功)"
st 1 "$(grep -c '^release upload ' "$TMP/gh.log")" "create 撞车后仍补传资产"

# --- F tag push -> use the tag name ---
st 0 "$(SIZE=1300000000 GH_VIEW_RC=1 rc_of run_leg qcow2 v0.4.0)" "tag push → 退出码 0"
st "qcow2-v0.4.0.qcow2" "$(upload_name)" "tag push → 上传文件名带 tag"
# When another leg already uploaded one line, SHA256SUMS must be **appended** to, not overwritten --
# one file describes all assets of this release.
st 0 "$(SIZE=1300000000 GH_VIEW_RC=1 GH_PREEXISTING_SUMS="deadbeef  iso-verify-v0.4.0.iso" \
    rc_of run_leg qcow2 v0.4.0)" "已有 SHA256SUMS 时 → 退出码 0"
st 2 "$(wc -l <"$TMP/uploads/SHA256SUMS" | tr -d ' ')" "已有一行时 SHA256SUMS 追加为两行(不覆盖别人的)"
st 1 "$(grep -c 'iso-verify-v0.4.0.iso' "$TMP/uploads/SHA256SUMS")" "原有那一行仍在"

# --- G ISO leg same shape ---
st 0 "$(SIZE=1200000000 GH_VIEW_RC=1 rc_of run_leg iso v0.4.0)" "ISO 正常路径 → 退出码 0"
st "iso-verify-v0.4.0.iso" "$(upload_name)" "ISO 上传文件名 = 目标资产名"

# --- G2 ISO verdict is not INSTALLED_LOGIN -> do not promote (evidence stays in artifact) ---
st 0 "$(SIZE=1200000000 GH_VIEW_RC=1 ISO_VERDICT=BLOCKED_EXTERNAL rc_of run_leg iso v0.4.0)" \
    "ISO 判定 BLOCKED_EXTERNAL → 退出码 0(外因不判红)"
st 0 "$(gh_calls)" "ISO 判定 BLOCKED_EXTERNAL → gh 零调用(不把没验过装机的 ISO 发出去)"
st 0 "$(SIZE=1200000000 GH_VIEW_RC=1 ISO_VERDICT=LIVE_OK rc_of run_leg iso v0.4.0)" \
    "ISO 判定 LIVE_OK(没装机) → 退出码 0"
st 0 "$(gh_calls)" "ISO 判定 LIVE_OK → gh 零调用"
st 1 "$(SIZE=1200000000 GH_VIEW_RC=1 ISO_VERDICT=__MISSING__ rc_of run_leg iso v0.4.0)" \
    "ISO 判定文件缺失 → 退出码 1(不得在无判定时晋级)"

# --- H above 2GiB -> rc2, gh called zero times (no partial Release) ---
st 2 "$(SIZE=2200000000 GH_VIEW_RC=1 rc_of run_leg qcow2)" "qcow2 超 2GiB → 退出码 2"
st 0 "$(gh_calls)" "qcow2 超 2GiB → gh 零调用"

# --- I version drift (GITHUB_SHA != checked-out commit) -> guard blocks ---
st 1 "$(SIZE=1300000000 GH_VIEW_RC=1 OVERRIDE_SHA=0000000000000000000000000000000000000000 \
    rc_of run_leg qcow2)" "短 sha 与检出 commit 不一致 → 退出码 1"

# --- J gh blip: metadata call (view) hits EOF first -> bounded retry then completes normally ---
# The key assertion is "no further create": the successful retry's view sees the Release exists,
# so it takes the "fill in same-named assets only" branch. Without retry, the first view hitting EOF would be treated as
# "absent" -> wrongly takes the create branch (create runs for nothing and may collide).
st 0 "$(SIZE=1300000000 GH_VIEW_RC=0 GH_API_SHA="$SHA" GH_VIEW_TRANSIENT_FAILS=1 rc_of run_leg qcow2)" \
    "view 第一次瞬断(EOF) → 重试后退出码 0"
st 2 "$(grep -c '^release view ' "$TMP/gh.log")" "view 瞬断 → gh release view 被调用 2 次(至少一次重试)"
st 0 "$(grep -c '^release create ' "$TMP/gh.log")" "view 重试成功后看清「Release 已存在」→ 不再 create"
st 1 "$( ( cd "$TMP/uploads" && sha256sum -c --strict SHA256SUMS >/dev/null 2>&1 ) && echo 1 || echo 0 )" \
    "view 瞬断后 SHA256SUMS 仍校验得住被上传的资产字节"

# --- K real failure 2026-12-18: ISO promotion upload hits `...: EOF` -> one retry succeeds ---
# The failure shape is gh release upload's own initial GET returning EOF (not an argument/permission problem),
# so it is modeled as "upload subcommand fails rc=1 the first time", not as "Release does not exist".
st 0 "$(SIZE=1300000000 GH_VIEW_RC=1 GH_UPLOAD_TRANSIENT_FAILS=1 rc_of run_leg qcow2)" \
    "upload 第一次瞬断(EOF) → 重试后退出码 0"
st 2 "$(grep -c '^release upload ' "$TMP/gh.log")" "upload 瞬断 → gh release upload 被调用 2 次"
st "qcow2-$SHORT.qcow2" \
    "$(grep '^release upload ' "$TMP/gh.log" | tail -1 | awk '{print $4}' | xargs -r basename)" \
    "重传后上传的资产名仍是目标资产名"
st 1 "$( ( cd "$TMP/uploads" && sha256sum -c --strict SHA256SUMS >/dev/null 2>&1 ) && echo 1 || echo 0 )" \
    "重传后 SHA256SUMS 仍校验得住资产字节"
st 2 "$(grep -c '^release upload .*--clobber --repo Daedalusys/daedalus-core' "$TMP/gh.log")" "重传的两次 upload 都带 --clobber(重试幂等)"

# --- K2 ISO leg same shape: the 2026-12-18 EOF happened on this leg ---
st 0 "$(SIZE=1200000000 GH_VIEW_RC=1 GH_UPLOAD_TRANSIENT_FAILS=1 rc_of run_leg iso v0.4.0)" \
    "ISO upload 第一次瞬断(EOF,2026-12-18 实故同型) → 重试后退出码 0"
st 2 "$(grep -c '^release upload ' "$TMP/gh.log")" "ISO upload 瞬断 → gh release upload 被调用 2 次"
st "iso-verify-v0.4.0.iso" \
    "$(grep '^release upload ' "$TMP/gh.log" | tail -1 | awk '{print $4}' | xargs -r basename)" \
    "ISO 重传后上传的资产名仍是目标资产名"

# --- L retries are bounded: repeated failures exhaust the count and still fail (retry never hides real failures) ---
st 1 "$(SIZE=1300000000 GH_VIEW_RC=1 GH_UPLOAD_TRANSIENT_FAILS=2 rc_of run_leg qcow2)" \
    "upload 连续 2 次失败(用尽重试) → 退出码 1(不改判据)"
st 2 "$(grep -c '^release upload ' "$TMP/gh.log")" "upload 重试次数有界(最多 2 次)"
st 0 "$(find "$TMP/uploads" -type f | wc -l | tr -d ' ')" \
    "两次都失败 → 没有任何资产落盘(不产出半截发布)"

if [ "$FAIL_N" -eq 0 ]; then
    printf 'RESULT: PROMOTE-TEST PASS\n'
    exit 0
fi
printf 'RESULT: PROMOTE-TEST FAIL (%d)\n' "$FAIL_N"
exit 1
