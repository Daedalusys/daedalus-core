#!/usr/bin/env bash
# Three-repo split push script (for V3 build machines; this host has no gh, so
# it is the degraded artifact for review Issue H).
#
# Background: the physical rename is done (daedalus/{core,plugin,files} ->
# daedalus-core/), the main repo root layout = daedalus-core/ +
# daedalus-sdk/ + daedalus-plugins/ + the repo-root files.
# This script runs on a V3 build machine (with gh + network):
#   1) gh repo create for the 3 public repos
#   2) git subtree split daedalus-sdk/ and daedalus-plugins/ into standalone
#      repos (history preserved)
#   3) rename the main repo as a whole to daedalus-core (was
#      Daedalusys/Daedalusys) and push it directly
#   4) branch protection on main in the 3 repos (PR + 1 review + CI pass)
#
# Usage: run `bash scripts/push-3-repos.sh` in the repo root (V3 build machine).
# Prerequisites: gh logged in (`gh auth status`), git configured with an SSH
# key, the repo worktree clean or committed.
set -euo pipefail

# ============ 0. Prerequisites ============
command -v gh >/dev/null 2>&1 || { echo "错误:本机无 gh,请先在 V3 构建机安装并登录" >&2; exit 1; }
gh auth status >/dev/null 2>&1 || { echo "错误:gh 未登录,请先 gh auth login" >&2; exit 1; }

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

# Layout self-check: all three source trees must be present
for d in daedalus-core daedalus-sdk daedalus-plugins; do
    [ -d "$d" ] || { echo "错误:缺少 $d/,请确认物理改名已完成" >&2; exit 1; }
done

# ============ 1. Create the 3 GitHub repos ============
echo "=== 1/4 创建 GitHub 仓 ==="
# Skip creating repos that already exist (gh repo create errors on an
# existing repo and set -e would abort the script)
gh repo view Daedalusys/daedalus-core >/dev/null 2>&1 \
    || gh repo create Daedalusys/daedalus-core --public \
        --description "Daedalus image build + 5 core runtime (host/audit/tx/smoke/plugin-pack) + copilot"
gh repo view Daedalusys/daedalus-sdk >/dev/null 2>&1 \
    || gh repo create Daedalusys/daedalus-sdk --public \
        --description "Daedalus SDK: 11 security core packages (audit/policy/pathguard/shellpolicy/version/plugin/objectmodel/i18n/pkgquery/sysinfo/blueprint) + 5 Provider/Slot placeholders"
gh repo view Daedalusys/daedalus-plugins >/dev/null 2>&1 \
    || gh repo create Daedalusys/daedalus-plugins --public \
        --description "Daedalus plugins monorepo: 6 Go capability plugins (fs/shell/pkg/sysinfo/service/blueprint)"

# ============ 2. daedalus-core: rename the main repo as a whole, push directly ============
echo "=== 2/4 推送 daedalus-core(主仓) ==="
# The main repo's remote changes from Daedalusys/Daedalusys to
# Daedalusys/daedalus-core
git remote set-url origin git@github.com:Daedalusys/daedalus-core.git
git push -u origin main

# ============ 3. daedalus-sdk / daedalus-plugins: split out via subtree ============
echo "=== 3/4 拆分并推送 daedalus-sdk / daedalus-plugins ==="
# Use git subtree split to keep each subtree's history (the split branch's
# content sits at the repo root, no nested dirs)
# Without git-subtree, degrade to git filter-branch --subdirectory-filter (an
# equivalent transform; it runs inside a temp clone and never rewrites the main
# repo's branches)
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

# --- daedalus-sdk ---
if git subtree split -P daedalus-sdk -b split-sdk 2>/dev/null; then
    git clone -b split-sdk . "$TMP/sdk" 2>/dev/null || git worktree add "$TMP/sdk" split-sdk
else
    echo "  git subtree 不可用,退化为 filter-branch --subdirectory-filter"
    git clone -q . "$TMP/sdk"
    ( cd "$TMP/sdk" && git filter-branch -f --subdirectory-filter daedalus-sdk -- --all >/dev/null 2>&1 )
fi
(
    cd "$TMP/sdk"
    git remote set-url origin git@github.com:Daedalusys/daedalus-sdk.git 2>/dev/null \
        || git remote add origin git@github.com:Daedalusys/daedalus-sdk.git
    git push -u origin HEAD:main
)

# --- daedalus-plugins ---
if git subtree split -P daedalus-plugins -b split-plugins 2>/dev/null; then
    git clone -b split-plugins . "$TMP/plugins" 2>/dev/null || git worktree add "$TMP/plugins" split-plugins
else
    echo "  git subtree 不可用,退化为 filter-branch --subdirectory-filter"
    git clone -q . "$TMP/plugins"
    ( cd "$TMP/plugins" && git filter-branch -f --subdirectory-filter daedalus-plugins -- --all >/dev/null 2>&1 )
fi
(
    cd "$TMP/plugins"
    git remote set-url origin git@github.com:Daedalusys/daedalus-plugins.git 2>/dev/null \
        || git remote add origin git@github.com:Daedalusys/daedalus-plugins.git
    git push -u origin HEAD:main
)

# Clean up the temporary split branches (keeping them locally is fine too;
# deleting avoids polluting the main repo)
git branch -D split-sdk split-plugins 2>/dev/null || true

# ============ 4. branch protection (PR + 1 review + CI pass) ============
echo "=== 4/4 配置 main 分支保护 ==="
# Note: main in all 3 repos requires PR + 1 review + passing status checks.
# Once CI is ready, put the real job names into
# required_status_checks.contexts; for now only the PR review gate is enabled
# and the contexts are added when CI is ready.
for repo in daedalus-core daedalus-sdk daedalus-plugins; do
    # Note: the JSON body must be passed with --input; gh -f turns true/1/null
    # into strings and the GitHub API rejects that with 422 (verified the hard
    # way)
    gh api -X PUT "repos/Daedalusys/${repo}/branches/main/protection" \
        -H "Accept: application/vnd.github+json" \
        --input - <<'EOF' >/dev/null && echo "  ${repo}:main 分支保护已启用(PR + 1 review + CI)"
{
  "required_status_checks": {"strict": true, "contexts": ["test"]},
  "enforce_admins": true,
  "required_pull_request_reviews": {"required_approving_review_count": 1},
  "restrictions": null
}
EOF
done

echo "=== 完成:3 仓已创建并推送 ==="
echo "  https://github.com/Daedalusys/daedalus-core"
echo "  https://github.com/Daedalusys/daedalus-sdk"
echo "  https://github.com/Daedalusys/daedalus-plugins"
echo "后续:在 3 仓平级 clone 后配 go.work;补 CI 后回填 required_status_checks.contexts。"