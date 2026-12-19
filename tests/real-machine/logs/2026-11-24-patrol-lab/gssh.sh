#!/bin/bash
# gssh.sh <port> <cmd...>  -- connect to the lab guest through the Masterwet_Server jump host.
set -uo pipefail
port=$1; shift
LAB=${LAB:-$HOME/daedalus-lab}
exec ssh -T \
  -o ProxyCommand='ssh -W %h:%p Masterwet_Server' \
  -o StrictHostKeyChecking=no \
  -o UserKnownHostsFile="$LAB/known_hosts" \
  -o LogLevel=ERROR \
  -i "$LAB/keys/id_ed25519" \
  -p "$port" daedalus@127.0.0.1 "$@"
