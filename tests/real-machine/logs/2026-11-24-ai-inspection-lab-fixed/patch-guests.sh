#!/bin/bash
# patch-guests.sh <port> -- install the new plugin binaries and policy into the guest (in-place replacement, see EVIDENCE.md).
#
# Why in-place replacement instead of rebuilding the image: this machine's CPU lacks x86-64-v3, so `just build` cannot run
# (`Fatal glibc error: CPU does not support x86-64-v3`). Image builds and the 76 gate run in CI.
#
# Prereq: build the binaries inside the repo first (all with -trimpath -buildvcs=false, same as the release leg):
#   daedalus-plugins: fs shell service dupe proc  -> /tmp/lab-bin/daedalus-<cap>
#   daedalus-core:    daedalus-audit daedalus-host daedalus-tx -> /tmp/lab-bin/
#   policy: daedalus-core/files/system/opt/daedalus/shared/policy.toml
set -euo pipefail
port=${1:?port}
LAB=${LAB:-$HOME/daedalus-lab}
BIN=${BIN:-/tmp/lab-bin}
POLICY=${POLICY:?指向 core 的生产 policy.toml}

# ProxyCommand must be quoted as a whole: expanding it from a variable word-splits it into
# `-o ProxyCommand=ssh -W %h:%p ...`, and ssh reports "Bad stdio forwarding specification".
gssh() {
  ssh -T \
    -o ProxyCommand='ssh -W %h:%p Masterwet_Server' \
    -o StrictHostKeyChecking=no \
    -o UserKnownHostsFile="$LAB/known_hosts" \
    -o LogLevel=ERROR \
    -i "$LAB/keys/id_ed25519" \
    -p "$port" daedalus@127.0.0.1 "$@"
}

# 1) /opt is read-only on bootc's composefs: create a writable shadow dir and bind it back
#    On repeat runs skip the copy (when already bound, /opt/daedalus is the shadow dir itself).
gssh 'if mountpoint -q /opt/daedalus; then echo "bind 已存在"; else
        sudo mkdir -p /var/lib/daedalus-lab &&
        sudo cp -a /opt/daedalus /var/lib/daedalus-lab/opt-daedalus &&
        sudo mount --bind /var/lib/daedalus-lab/opt-daedalus /opt/daedalus; fi'

# 2) Replace binaries
for cap in fs shell service dupe proc; do
  gssh "cat > /tmp/$cap.new" < "$BIN/daedalus-$cap"
  gssh "sudo install -m 0755 -o root -g root /tmp/$cap.new /opt/daedalus/plugins/daedalus.$cap/bin/daedalus-$cap && rm -f /tmp/$cap.new"
done
for b in daedalus-audit daedalus-host daedalus-tx daedalus-shell daedalus-service; do
  gssh "cat > /tmp/$b.new" < "$BIN/$b"
  gssh "sudo install -m 0755 -o root -g root /tmp/$b.new /usr/local/bin/$b && rm -f /tmp/$b.new"
done

# 3) Replace policy (every binary reading policy must be replaced together, otherwise old binaries refuse to start fail-closed)
gssh 'cat > /tmp/policy.toml.new' < "$POLICY"
gssh 'sudo install -m 0644 -o root -g root /tmp/policy.toml.new /opt/daedalus/shared/policy.toml && rm -f /tmp/policy.toml.new'

# 4) Self-check: whether the new binaries can load the policy
gssh 'sudo systemctl start daedalus-audit-rotate.service; echo "is-failed=$(systemctl is-failed daedalus-audit-rotate.service)"; sudo journalctl -u daedalus-audit-rotate --no-pager -n 2'
