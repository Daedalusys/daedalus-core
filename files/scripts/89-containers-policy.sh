#!/usr/bin/env bash
# Provide the containers-common default image signing policy for upstream
# 90-signing.sh to rewrite.
set -euo pipefail

POLICY_FILE="/etc/containers/policy.json"

# The headless fork base (almalinux-bootc 10-kitten) does not ship
# containers-common, so this file does not exist; upstream 90-signing.sh uses
# jq to merge signing rules **with the existing file as input** and exits 2
# when the file is missing. Installing containers-common would pull
# crun/runc/container-selinux (~4MiB) into a host image that runs no
# containers, so this drops a default policy equivalent to the EL10 packaged
# content (minus the redhat rule pointing at a nonexistent key).
if [ -f "${POLICY_FILE}" ]; then
    echo "policy.json 已存在(containers-common 在 base 里),89 跳过"
    exit 0
fi

mkdir -p /etc/containers
cat > "${POLICY_FILE}" <<'EOF'
{
    "default": [
        {
            "type": "insecureAcceptAnything"
        }
    ],
    "transports": {
        "docker-daemon": {
            "": [
                {
                    "type": "insecureAcceptAnything"
                }
            ]
        }
    }
}
EOF
