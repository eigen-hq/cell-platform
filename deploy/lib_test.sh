#!/usr/bin/env bash
# Tests for lib.sh with a fake kubectl. Run: deploy/lib_test.sh
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# Fake kubectl: behaviour comes from $FAKE (notfound | down | value). Calls go
# to $FAKE_LOG, env files passed via --from-env-file to $FAKE_ENV.
cat >"$tmp/kubectl" <<'EOF'
#!/usr/bin/env bash
echo "$*" >>"$FAKE_LOG"
for a in "$@"; do
  case $a in --from-env-file=*) cat "${a#--from-env-file=}" >>"$FAKE_ENV" ;; esac
done
case "$FAKE:$*" in
  *--dry-run=client*) echo "kind: Secret" ;;
  *"create -f -"*) cat >/dev/null ;;
  notfound:*) echo 'Error from server (NotFound): secrets "x" not found' >&2; exit 1 ;;
  down:*) echo 'The connection to the server was refused' >&2; exit 1 ;;
  value:*get*) printf '%s' "$(printf 'secret-pw' | base64)" ;;
  oldtarget:*rclone*) ;;
  oldtarget:*get*) printf '%s' "$(printf 'v' | base64)" ;;
  stalwart:*get*) echo 1 stalwart ;;
  postfix:*get* | queued:*get* | busy:*get*) echo 1 postfix ;;
  drained:*get*) echo 0 postfix ;;
  busy:*comm*) [ -e "$FAKE_LOG.busy" ] && echo 0 || { touch "$FAKE_LOG.busy"; echo 1; } ;;
  *comm*) echo 0 ;;
  queued:*"postqueue -j"*) printf '{"queue_id":"A"}\n{"queue_id":"B"}\n' ;;
esac
EOF
chmod +x "$tmp/kubectl"
export PATH="$tmp:$PATH" FAKE_LOG="$tmp/log" FAKE_ENV="$tmp/env"
source "$here/lib.sh"

fails=0
check() { # description, expected, actual
  if [ "$2" = "$3" ]; then echo "ok   $1"; else echo "FAIL $1: want '$2', got '$3'"; fails=$((fails + 1)); fi
}

applied=$'configmap/cell-mesh configured\ndeployment.apps/cell-mesh unchanged\nsecret/mesh-router-state created'
check "configured sees a changed resource" 0 "$(configured "$applied" configmap/cell-mesh && echo 0 || echo 1)"
check "configured ignores an unchanged one" 1 "$(configured "$applied" deployment.apps/cell-mesh && echo 0 || echo 1)"
check "configured ignores a new one" 1 "$(configured "$applied" secret/mesh-router-state && echo 0 || echo 1)"
check "configured matches the whole name" 1 "$(configured "$applied" configmap/cell && echo 0 || echo 1)"
images=$'IMAGE TAG IMAGE ID SIZE\nr/op v1 sha256:a 39MB\nr/op v2 sha256:b 39MB\nr/op v3 sha256:c 39MB\nr/op <none> sha256:d 39MB\nr/op v0 sha256:c 39MB\nr/opx v1 sha256:e 1MB'
check "old_images names the repository's other images" "sha256:a sha256:b sha256:d" "$(old_images r/op v3 <<<"$images" | sort | xargs)"
check "old_images keeps all while the tag is missing" "" "$(old_images r/op v9 <<<"$images")"
check "old_images tells tag 01 from tag 1" "sha256:b" "$(printf 'r/op 01 sha256:a 1MB\nr/op 1 sha256:b 1MB\n' | old_images r/op 01)"
export FAKE=value; check "secret_value decodes" "secret-pw" "$(secret_value ns s password)"
export FAKE=notfound; check "secret_value on missing secret prints nothing" "" "$(secret_value ns s password)"
drained() { (RETRY_ATTEMPTS=2 RETRY_DELAY=0 drain_old_mail) >/dev/null 2>&1 && echo ok || echo stopped; }
# The cutover's steps in the order kubectl saw them.
cutover() { sed -n 's/.*master_service_disable=inet.*/close/p; s/.*master_service_disable= .*/reopen/p; s/.*postqueue -f.*/flush/p; s/.*comm.*/sessions/p; s/.*postqueue -j.*/queue/p; s/.* scale .*/stop/p; s/.* wait .*/gone/p' "$FAKE_LOG" | xargs; }
for c in "notfound|a cell without a mail server drains nothing|ok " \
  "stalwart|Stalwart has no old queue to drain|ok " \
  "drained|a Postfix an earlier run stopped is left as it is|ok " \
  "postfix|Postfix stops taking mail, sends its queue and is stopped|ok close flush sessions queue stop gone" \
  "busy|a sender still connected is waited for before the last queue check|ok close flush sessions queue sessions queue stop gone" \
  "queued|a Postfix queue with mail stops the upgrade and Postfix takes mail again|stopped close flush sessions queue sessions queue reopen" \
  "down|drain_old_mail aborts on API error|stopped "; do
  IFS='|' read -r FAKE what want <<<"$c"
  export FAKE
  : >"$FAKE_LOG"
  rm -f "$FAKE_LOG.busy"
  got=$(drained)
  check "$what" "$want" "$got $(cutover)"
done
for c in "notfound|a cell without its own mail server goes on|ok" \
  "stalwart|a mail server an earlier run started stops the run|stopped" \
  "down|no_mail_server aborts on API error|stopped"; do
  IFS='|' read -r FAKE what want <<<"$c"
  export FAKE
  check "$what" "$want" "$( (CELL_INGRESS_IP=203.0.113.5 no_mail_server) >/dev/null 2>&1 && echo ok || echo stopped)"
done
export FAKE=down; check "secret_value aborts on API error" "1" "$( (secret_value ns s password >/dev/null 2>&1) && echo 0 || echo 1)"

# node.sh's port check (node.sh runs on its own, so the function comes from there)
source <(sed -n '/^node_iface()/p; /^ports_taken()/,/^}/p; /^taken_ports()/,/^}/p' "$here/node.sh")
listeners=$(printf 'LISTEN 0 4096 100.64.0.7:443 0.0.0.0:*\nLISTEN 0 4096 127.0.0.1:80 0.0.0.0:*\nLISTEN 0 4096 192.0.2.100:443 0.0.0.0:*\n')
check "port check leaves other addresses alone" "" "$(ports_taken 192.0.2.10 <<<"$listeners")"
check "port check finds the cell address" "192.0.2.10:443" "$(printf '%s\nLISTEN 0 1 192.0.2.10:443 0.0.0.0:*\n' "$listeners" | ports_taken 192.0.2.10)"
check "port check finds a wildcard" "*:80" "$(printf 'LISTEN 0 1 *:80 *:*\n' | ports_taken 192.0.2.10)"
check "port check finds an IPv4-mapped address" "192.0.2.10:443" "$(printf 'LISTEN 0 1 [::ffff:192.0.2.10]:443 [::]:*\n' | ports_taken 192.0.2.10)"
check "port check finds the relay port" "0.0.0.0:3478" "$(printf 'UNCONN 0 0 0.0.0.0:3478 0.0.0.0:*\n' | ports_taken 192.0.2.10 3478)"
check "port check ignores other udp ports" "" "$(printf 'UNCONN 0 0 0.0.0.0:34780 0.0.0.0:*\n' | ports_taken 192.0.2.10 3478)"
# ss fake: TCP_LISTENERS for -Hltn, UDP_LISTENERS for -Hlun.
ss() { case $1 in -Hltn) printf '%s' "${TCP_LISTENERS:-}" ;; -Hlun) printf '%s' "${UDP_LISTENERS:-}" ;; esac; }
check "free ports print nothing" "" "$(TCP_LISTENERS="" UDP_LISTENERS="" taken_ports 192.0.2.10)"
check "free ports print nothing with other listeners" "" "$(TCP_LISTENERS="$listeners" UDP_LISTENERS=$'UNCONN 0 0 127.0.0.1:3478 0.0.0.0:*\n' taken_ports 192.0.2.10)"
check "a taken relay port is named" " udp 0.0.0.0:3478" "$(UDP_LISTENERS=$'UNCONN 0 0 0.0.0.0:3478 0.0.0.0:*\n' taken_ports 192.0.2.10)"
check "taken web and relay ports are named" "*:80 udp 0.0.0.0:3478" "$(TCP_LISTENERS=$'LISTEN 0 1 *:80 *:*\n' UDP_LISTENERS=$'UNCONN 0 0 0.0.0.0:3478 0.0.0.0:*\n' taken_ports 192.0.2.10)"
addrs=$'2: eth0    inet 192.0.2.10/32 scope global dynamic eth0\n3: enp7s0    inet 10.0.0.2/32 brd 10.0.0.2 scope global dynamic enp7s0\n4: tailscale0    inet 100.64.0.1/32 scope global tailscale0'
check "flannel takes the private interface" enp7s0 "$(node_iface 10.0.0.2 <<<"$addrs")"
check "flannel takes the public one on a single address" eth0 "$(node_iface 192.0.2.10 <<<"$addrs")"
check "an address of another machine has no interface" "" "$(node_iface 10.0.0.20 <<<"$addrs")"
# An update keeps the server, key and address a machine joined with (E-213),
# as k3s' install script quotes them.
source <(sed -n '/^join_settings()/,/^}/p' "$here/node.sh")
printf "K3S_TOKEN='K10abc::id.secret'\nK3S_URL='https://10.0.0.2:6443'\n" >"$tmp/k3s-agent.env"
printf 'node-ip: 100.64.0.7\nflannel-iface: tailscale0\n' >"$tmp/k3s-config.yaml"
check "a joined machine keeps its join" "10.0.0.2 K10abc::id.secret 100.64.0.7" "$(join_settings "$tmp/k3s-agent.env" "$tmp/k3s-config.yaml")"
check "a missing config keeps no address" "10.0.0.2 K10abc::id.secret " "$(join_settings "$tmp/k3s-agent.env" "$tmp/none.yaml")"
printf "K3S_URL='https://10.0.0.2:6443'\n" >"$tmp/k3s-agent.env"
check "a join without token stops the update" stopped "$(join_settings "$tmp/k3s-agent.env" "$tmp/k3s-config.yaml" >/dev/null && echo ok || echo stopped)"
printf "K3S_TOKEN='K10abc::id.secret'\n" >"$tmp/k3s-agent.env"
check "a join without server stops the update" stopped "$(join_settings "$tmp/k3s-agent.env" "$tmp/k3s-config.yaml" >/dev/null && echo ok || echo stopped)"
# The kubelet removes unused images before Longhorn stops at 75 % used (E-104).
source <(sed -n '/^kubelet_images()/p' "$here/node.sh")
gc=$(kubelet_images 2>/dev/null) || true
high=$(awk '$1 == "imageGCHighThresholdPercent:" {print $2}' <<<"$gc")
low=$(awk '$1 == "imageGCLowThresholdPercent:" {print $2}' <<<"$gc")
check "image GC starts before Longhorn stops" yes "$([ "${high:-100}" -lt 75 ] && [ "${low:-100}" -lt "${high:-0}" ] && echo yes || echo no)"
check "unused images go after an age" 1 "$(grep -c '^imageMaximumGCAge: [1-9][0-9]*h$' <<<"$gc")"
mkdir -p "$tmp/net/eth0/device" "$tmp/net/enp7s0/device" "$tmp/net/docker0"
addrs4=$'2: eth0    inet 192.0.2.10/32 scope global eth0\n3: enp7s0    inet 10.0.0.2/32 scope global enp7s0\n4: docker0    inet 172.17.0.1/16 scope global docker0\n5: tailscale0    inet 100.64.0.1/32 scope global tailscale0'
check "the private network card is found" 10.0.0.2 "$(private_addrs "$tmp/net" <<<"$addrs4")"
check "no private network, no address" "" "$(private_addrs "$tmp/net" <<<"${addrs4/10.0.0.2/203.0.113.5}")"
check "172.16/12 is private" 0 "$(private_ip 172.31.0.1; echo $?)"
check "172.32 is not private" 1 "$(private_ip 172.32.0.1; echo $?)"
check "mail from the cell's own address" 203.0.113.5 "$(mail_address 203.0.113.5 203.0.113.5)"
check "mail from behind 1:1 NAT" 203.0.113.5 "$(mail_address 203.0.113.5 10.0.0.2)"
check "no route, the cell's address" 203.0.113.5 "$(mail_address 203.0.113.5 '')"
check "mail from another public address: no own server" "" "$(mail_address 203.0.113.5 198.51.100.7)"
check "behind NAT: no own server" "" "$(mail_address 10.0.0.2 203.0.113.5)"
check "a local cell: no own server" "" "$(mail_address 127.0.0.1 '')"
check "a new cell is asked domain and email" "domain email" "$(unset CELL_DOMAIN CELL_ACME_EMAIL CELL_TLS CELL_NAME; questions "$tmp/none" | xargs)"
check "a given domain is still asked the email" email "$(CELL_DOMAIN=c.example.com; unset CELL_ACME_EMAIL CELL_TLS CELL_NAME; questions "$tmp/none" | xargs)"
check "acme without email is asked the email" email "$(CELL_DOMAIN=c.example.com CELL_TLS=acme; unset CELL_ACME_EMAIL CELL_NAME; questions "$tmp/none" | xargs)"
check "self-signed is asked nothing" "" "$(CELL_DOMAIN=c.example.com CELL_TLS=selfsigned; unset CELL_ACME_EMAIL CELL_NAME; questions "$tmp/none")"
check "a cell from the naming service is asked nothing" "" "$(touch "$tmp/names"; unset CELL_DOMAIN CELL_ACME_EMAIL CELL_TLS CELL_NAME; questions "$tmp/names")"
check "a password is shown once with its note" $'  Login       secret-pw\n              note\n|' "$(FAKE=value show_once "$tmp/shown" Login ns s k note; echo "|"; FAKE=value show_once "$tmp/shown" Login ns s k note)"
check "a missing password returns 2 and is not marked" "2 no" "$(FAKE=notfound show_once "$tmp/m2" L ns s k; echo "$? $([ -f "$tmp/m2" ] && echo yes || echo no)")"
check "an unreadable password fails and is not marked" "1 no" "$(FAKE=down show_once "$tmp/m1" L ns s k 2>/dev/null; echo "$? $([ -f "$tmp/m1" ] && echo yes || echo no)")"
ss() { return 42; }
check "a failing ss fails the check" 1 "$( (set -o pipefail; taken_ports 192.0.2.10 >/dev/null) && echo 0 || echo 1)"
unset -f ss

accounts=$(CELL_DOMAIN=acme-x.cells.test CELL_NAMES_LABEL=acme-x CELL_NAMES_TOKEN=tok names_accounts '{"forgejo.acme-x.cells.test":{"subdomain":"forgejo"}}' auth api)
check "names_accounts keeps the apps and adds platform hosts" 'api.acme-x.cells.test auth.acme-x.cells.test forgejo.acme-x.cells.test|api acme-x tok' \
  "$(python3 -c 'import json,sys; a=json.load(sys.stdin); print(" ".join(sorted(a)) + "|" + " ".join(a["api.acme-x.cells.test"][k] for k in ("subdomain","username","password")))' <<<"$accounts")"

export FAKE=down
check "a failed read of the stored accounts aborts and prints nothing" "1:" \
  "$(out=$(CELL_DOMAIN=d CELL_NAMES_LABEL=l CELL_NAMES_TOKEN=t names_accounts_manifest auth 2>/dev/null) && echo "0:$out" || echo "1:$out")"

export FAKE=oldtarget
check "a target from before the gateway is kept" "v v v" "$(stored_backup_target; echo "$CELL_BACKUP_S3_ENDPOINT $CELL_BACKUP_S3_SECRET_KEY $CELL_BACKUP_PASSWORD")"
export FAKE=value
check "a stored gateway target is kept" "secret-pw" "$(stored_backup_target; echo "$stored")"
check "a target in the environment wins" "" "$(CELL_BACKUP_S3_ENDPOINT=https://b; stored_backup_target; echo "$stored")"
export FAKE=notfound
check "no stored target" "" "$(stored_backup_target; echo "$stored${CELL_BACKUP_S3_ENDPOINT:-}")"
export FAKE=down
check "a failed read of the stored target aborts" "1" "$( (stored_backup_target >/dev/null 2>&1) && echo 0 || echo 1)"

: >"$FAKE_LOG"
check "ensure_secret aborts on API error" "1" "$( (ensure_secret ns s Opaque a=b >/dev/null 2>&1) && echo 0 || echo 1)"
check "ensure_secret does not create after API error" "0" "$(grep -c create "$FAKE_LOG" || true)"
: >"$FAKE_LOG"
: >"$FAKE_ENV"
export FAKE=notfound
ensure_secret ns s Opaque user=a password=hunter2
check "ensure_secret creates a missing secret" "1" "$(grep -c 'create -f -' "$FAKE_LOG")"
check "ensure_secret passes values via env file" "user=a password=hunter2" "$(paste -sd' ' "$FAKE_ENV")"
check "ensure_secret keeps values out of argv" "0" "$(grep -c hunter2 "$FAKE_LOG" || true)"
: >"$FAKE_LOG"
: >"$FAKE_ENV"
manifest=$(backup_target_manifest "[target] secret_access_key = s3secret" gatewayKey=masterkey "localVolume=hostPath: {path: \"/b\"}")
check "backup_target_manifest encodes values" 'masterkey|hostPath: {path: "/b"}' "$(grep -E '^  (gatewayKey|localVolume):' <<<"$manifest" | awk '{gsub(/"/, "", $2); print $2}' | while read -r v; do base64 -d <<<"$v"; echo; done | paste -sd'|' -)"
check "die inside \$(...) still reports on stderr" "|error: gone" "$(: >"$CELL_STEP_FILE"; out=$( (die gone) 2>"$tmp/err"); printf '%s|' "$out"; grep -o 'error: gone' "$tmp/err")"
b64=$(backup_target_manifest $'[target]\ntype = s3' root= | awk '$1 == "rclone.conf:" {gsub(/"/, "", $2); print $2}')
check "backup_target_manifest writes rclone.conf as the operator does (no final line break)" "$(printf '[target]\ntype = s3' | base64)" "$(base64 -d <<<"$b64" | base64)"
check "no target writes an empty rclone.conf" '  rclone.conf: ""' "$(backup_target_manifest "" root= | grep rclone.conf)"
check "backup_target_manifest keeps values out of argv" "0" "$(grep -cE 'masterkey|hunter3|s3secret' "$FAKE_LOG" || true)"

# The endpoint rule, from the cases the Go side tests too.
while read -r endpoint private want; do
  case $endpoint in '' | '#'*) continue ;; esac
  check "endpoint $endpoint (private network: $private)" "$want" "$(backup_endpoint_ok "$endpoint" "$private" && echo ok || echo refused)"
done <"$here/../internal/cell/testdata/endpoints.txt"
inject=$'https://s3.example.com\nendpoint = http://203.0.113.5'
check "an endpoint with a line break is refused" "refused" "$(backup_endpoint_ok "$inject" false && echo ok || echo refused)"
s3ok() { env CELL_BACKUP_S3_ACCESS_KEY=AK CELL_BACKUP_S3_SECRET_KEY=sk "$@" bash -c 'source "$1"; s3_env_ok' _ "$here/lib.sh" >/dev/null 2>&1 && echo ok || echo refused; }
check "an https target passes" "ok" "$(s3ok CELL_BACKUP_S3_ENDPOINT=https://s3.example.com)"
check "an injected endpoint is refused" "refused" "$(s3ok CELL_BACKUP_S3_ENDPOINT="$inject")"
check "a key with a line break is refused" "refused" "$(s3ok CELL_BACKUP_S3_ENDPOINT=https://s3.example.com CELL_BACKUP_S3_SECRET_KEY=$'sk\nendpoint = http://203.0.113.5')"
check "a key with a comment mark is refused" "refused" "$(s3ok CELL_BACKUP_S3_ENDPOINT=https://s3.example.com CELL_BACKUP_S3_ACCESS_KEY='a#b')"
check "a region with a space is refused" "refused" "$(s3ok CELL_BACKUP_S3_ENDPOINT=https://s3.example.com CELL_BACKUP_S3_REGION='a b')"
check "plain http needs the flag" "refused" "$(s3ok CELL_BACKUP_S3_ENDPOINT=http://10.0.0.5:9000)"
check "plain http to a private IP with the flag passes" "ok" "$(s3ok CELL_BACKUP_S3_ENDPOINT=http://10.0.0.5:9000 CELL_BACKUP_S3_PRIVATE_NETWORK=true)"
# The installer refuses such a target before it changes anything.
printf '#!/bin/sh\nexit 1\n' >"$tmp/curl" && chmod +x "$tmp/curl"
: >"$FAKE_LOG"
out=$(unset CELL_UI_LOG CELL_STEP_FILE CELL_STEP_DIR; CELL_DOMAIN=c.example.com OPERATOR_IMAGE=x CELL_BACKUP_S3_ENDPOINT=http://203.0.113.5 CELL_BACKUP_S3_PRIVATE_NETWORK=true "$here/bootstrap.sh" 2>&1) && rc=0 || rc=$?
check "bootstrap stops on a public http target" "1 https" "$rc $(grep -o https <<<"$out" | head -1)"
check "bootstrap stops before any kubectl call" "" "$(cat "$FAKE_LOG")"
rm "$tmp/curl"

BASE_DIR=$tmp CELL_IMAGES_LOCK=$here/images.lock
printf 'host: ${CELL_DOMAIN}\n' >"$tmp/t.yaml"
export CELL_DOMAIN=example.org; check "render substitutes" "host: example.org" "$(render t.yaml)"
check "render fails on unset variable" "1" "$( (unset CELL_DOMAIN; render t.yaml >/dev/null 2>&1) && echo 0 || echo 1)"

export RETRY_ATTEMPTS=3 RETRY_DELAY=0
succeed_on() { echo x >>"$tmp/attempts"; [ "$(wc -l <"$tmp/attempts")" -ge "$1" ]; }
: >"$tmp/attempts"
check "retry succeeds on a middle attempt" "0" "$(retry succeed_on 2 && echo 0 || echo 1)"
: >"$tmp/attempts"
check "retry succeeds on the last attempt" "0" "$(retry succeed_on 3 2>/dev/null && echo 0 || echo 1)"
: >"$tmp/attempts"
check "retry fails when every attempt fails" "1" "$(retry succeed_on 4 2>/dev/null && echo 0 || echo 1)"
check "retry stops after the last attempt" "3" "$(wc -l <"$tmp/attempts" | tr -d ' ')"

# build_image with fake docker and k3d: $FAKE_DOCKER is ok | fail.
mkdir -p "$tmp/src/cmd" && echo 'package main' >"$tmp/src/cmd/main.go"
cat >"$tmp/docker" <<'EOF'
#!/usr/bin/env bash
echo "docker $*" >>"$FAKE_LOG"
case "$FAKE_DOCKER:$1" in
  *:image) exit 1 ;;                       # never built before
  fail:build) echo "build failed" >&2; exit 1 ;;
  ok:build) exit 0 ;;
  *:exec) exit 0 ;;                          # image not in the cell yet
esac
EOF
cat >"$tmp/k3d" <<'EOF'
#!/usr/bin/env bash
echo "k3d $*" >>"$FAKE_LOG"
[ "$FAKE_K3D" = ok ]
EOF
chmod +x "$tmp/docker" "$tmp/k3d"
: >"$FAKE_LOG"
out=$(FAKE_DOCKER=fail FAKE_K3D=ok build_image app op "$tmp/src" c cmd 2>/dev/null) && rc=0 || rc=$?
check "build_image fails when the build fails" "1:" "$rc:$out"
check "build_image does not import a failed build" "0" "$(grep -c '^k3d' "$FAKE_LOG" || true)"
out=$(FAKE_DOCKER=ok FAKE_K3D=fail build_image app op "$tmp/src" c cmd 2>/dev/null) && rc=0 || rc=$?
check "build_image fails when the import fails" "1:" "$rc:$out"
out=$(FAKE_DOCKER=ok FAKE_K3D=ok build_image app op "$tmp/src" c cmd) && rc=0 || rc=$?
check "build_image prints the hashed reference" "0:yes" "$rc:$([[ $out =~ ^app:[0-9a-f]{12}$ ]] && echo yes || echo "no ($out)")"
out=$(FAKE_DOCKER=ok FAKE_K3D=ok build_image app op "$tmp/src" c missing-dir 2>/dev/null) && rc=0 || rc=$?
check "build_image fails on missing sources" "1:" "$rc:$out"

# The live line never wraps: at most cols - 1 characters, also when narrow.
for cols in 20 45 70 80 200; do
  for label in "Identity" "Cell address a-rather-long-cell-name from https://names.example.org"; do
    line=$(ui_cl="" ui_dim="" ui_off="" ui_tick_line "$cols" x "$label" "12m 05s" "Longhorn: 5 of 8 ready, and more" 2>&1)
    check "live line fits $cols columns (${label:0:8})" "ok" "$([ "${#line}" -le $((cols - 1)) ] && echo ok || echo "${#line}: $line")"
  done
done
check "live line keeps the detail when it fits" "  x Identity                                 12m 05s  Longhorn: 5 of 8 ready" "$(ui_cl="" ui_dim="" ui_off="" ui_tick_line 120 x Identity "12m 05s" "Longhorn: 5 of 8 ready")"

# Certificate failures name the CA's reason and the machine's own drop rules.
kubectl() { printf '%b' "$FAKE_CHALLENGES"; }
check "acme_reason reports a refused challenge" "invalid: Timeout during connect (likely firewall problem)" \
  "$(FAKE_CHALLENGES='other.x invalid nope\nauth.x invalid Timeout during connect (likely firewall problem)\n' acme_reason auth.x)"
check "acme_reason reports a failing check" "pending: failed to perform self check: connection timed out" \
  "$(FAKE_CHALLENGES='auth.x pending failed to perform self check: connection timed out\n' acme_reason auth.x)"
check "acme_reason is quiet without a reason" "" "$(FAKE_CHALLENGES='auth.x pending <none>\nauth.x valid <none>\n' acme_reason auth.x)"
unset -f kubectl
nft() { cat <<'RULES'
table ip filter {
	chain FORWARD {
		type filter hook forward priority filter; policy drop;
	}
}
table inet workstation_guard {
	chain public_forward {
		type filter hook forward priority filter - 10; policy accept;
		iifname "eth0" ct state established,related return
		iifname "eth0" counter packets 42 bytes 2512 drop
	}
	chain public_input {
		type filter hook input priority filter; policy drop;
	}
}
RULES
}
check "forward_drops names custom forward drops only" "nftables inet workstation_guard, chain public_forward" "$(forward_drops)"
out=$(: >"$CELL_STEP_FILE"; CELL_TLS=acme CELL_DOMAIN=cell.x CELL_INGRESS_IP=192.0.2.1 cert_failed "Timeout during connect" 2>&1) && rc=0 || rc=$?
check "cert_failed names reason, ports and the drop rule" "1:3" "$rc:$(grep -cE 'Timeout during connect|tcp 80, 443|workstation_guard, chain public_forward' <<<"$out")"
nft() { echo "nft: broken" >&2; return 1; }
out=$(set -e; : >"$CELL_STEP_FILE"; CELL_TLS=acme CELL_DOMAIN=cell.x CELL_INGRESS_IP=192.0.2.1 cert_failed "Timeout during connect" 2>&1) && rc=0 || rc=$?
check "cert_failed keeps its message when nft fails" "1:2" "$rc:$(grep -cE 'Timeout during connect|tcp 80, 443' <<<"$out")"
unset -f nft
out=$(set -e; : >"$CELL_STEP_FILE"; PATH=/nonexistent CELL_TLS=acme CELL_DOMAIN=cell.x CELL_INGRESS_IP=192.0.2.1 cert_failed "Timeout during connect" 2>&1) && rc=0 || rc=$?
check "cert_failed keeps its message without nft" "1:1" "$rc:$(grep -c 'Timeout during connect' <<<"$out")"
out=$(: >"$CELL_STEP_FILE"; : >"$CELL_STEP_FILE.cmd"; RETRY_ATTEMPTS=1 retry false --flag 2>&1) && rc=0 || rc=$?
check "retry names the failed command" "1:false --flag" "$rc:$(cat "$CELL_STEP_FILE.cmd")"
: >"$CELL_STEP_FILE.cmd"

# A failed Secret apply keeps the Secret's values out of the log.
kubectl() { cat >/dev/null; printf 'Error from server (Invalid): error when applying patch:\n{"data":{"password":"aHVudGVyMg=="}}\naHVudGVyMg==\n' >&2; return 1; }
out=$(data_manifest ns s password=hunter2 | apply_secret 2>&1) && rc=0 || rc=$?
check "apply_secret withholds the Secret on failure" "1:0:1" "$rc:$(grep -c 'aHVudGVyMg' <<<"$out"):$(grep -c 'Error from server (Invalid)' <<<"$out")"
unset -f kubectl
# The install log is root's alone, also when an older one was readable.
printf old >"$tmp/install.log"; chmod 644 "$tmp/install.log"
( CELL_STEP_DIR=""; CELL_STEP_FILE=$tmp/ui-step; CELL_UI_LOG=""; ui_start "$tmp/install.log" ) 3>/dev/null
check "ui_start makes the log private" "600" "$(stat -c %a "$tmp/install.log" 2>/dev/null || stat -f %Lp "$tmp/install.log")"
ln -s "$tmp/elsewhere" "$tmp/link.log"
out=$( (CELL_STEP_DIR=""; CELL_STEP_FILE=$tmp/ui-step; CELL_UI_LOG=""; ui_start "$tmp/link.log") 2>&1) && rc=0 || rc=$?
check "ui_start refuses a linked log" "1:no" "$rc:$([ -e "$tmp/elsewhere" ] && echo yes || echo no)"

# wait_ready counts available deployments; kubectl prints
# "<replicas> <available> <generation> <observed generation>".
kubectl() { printf '%b' "$FAKE_DEPLOYS"; }
out=$(FAKE_DEPLOYS='1 1 3 3\n2 2 1 1\n0 <none> 1 1\n' wait_ready x ns 0 2>&1) && rc=0 || rc=$?
check "wait_ready returns when all are available" "0" "$rc"
out=$(: >"$CELL_STEP_FILE"; FAKE_DEPLOYS='1 1 1 1\n1 <none> 1 1\n' wait_ready Longhorn ns 0 2>&1) && rc=0 || rc=$?
check "wait_ready fails at the deadline with the count" "1:1 of 2" "$rc:$(grep -o '1 of 2' <<<"$out" | head -1)"
out=$(: >"$CELL_STEP_FILE"; FAKE_DEPLOYS='1 1 4 3\n' wait_ready x ns 0 2>&1) && rc=0 || rc=$?
check "wait_ready does not trust the status of an older spec" "1" "$rc"
out=$(: >"$CELL_STEP_FILE"; FAKE_DEPLOYS='1 1 1 1\n' wait_ready x ns 0 a b 2>&1) && rc=0 || rc=$?
check "wait_ready waits for named deployments not created yet" "1" "$rc"
unset -f kubectl

# pin_images adds the digest from the lock; strict refuses an unlisted image field.
sum=sha256:$(printf 'a%.0s' {1..64})
printf '# comment\nquay.io/x/y:v1@%s\n' "$sum" >"$tmp/images.lock"
export CELL_IMAGES_LOCK=$tmp/images.lock
check "pin_images pins a listed image" "image: \"quay.io/x/y:v1@$sum\"" "$(pin_images lax <<<'image: "quay.io/x/y:v1"')"
check "pin_images pins a flag value" "--img=quay.io/x/y:v1@$sum" "$(pin_images lax <<<'--img=quay.io/x/y:v1')"
check "pin_images keeps a pinned image" "image: quay.io/x/y:v1@$sum" "$(pin_images lax <<<"image: quay.io/x/y:v1@$sum")"
check "pin_images leaves another tag alone" "image: quay.io/x/y:v10" "$(pin_images lax <<<'image: quay.io/x/y:v10')"
out=$(pin_images strict <<<'image: ghcr.io/o/new:v2' 2>&1) && rc=0 || rc=$?
check "pin_images strict refuses an unlisted image" "1:ghcr.io/o/new:v2" "$rc:$(grep -o 'ghcr.io/o/new:v2' <<<"$out" | head -1)"
out=$(pin_images strict <<<$'image: quay.io/x/y:v1\nimage: ghcr.io/o/new:v2' 2>/dev/null) || true
check "pin_images strict prints nothing for rejected input" "" "$out"
out=$(pin_images strict <<<'image: quay.io/x/y:v1' 2>&1) && rc=0 || rc=$?
check "pin_images strict accepts a listed image" "0" "$rc"
unset CELL_IMAGES_LOCK

# fetch passes on a download only when it matches its pin (E-65).
printf 'kind: List\n' >"$tmp/served"
pin=$( (sha256sum "$tmp/served" 2>/dev/null || shasum -a 256 "$tmp/served") | awk '{print $1}')
curl() { while [ $# -gt 1 ]; do [ "$1" = -o ] && cp "$tmp/served" "$2"; shift; done; }
mkdir "$tmp/fetch"
check "fetch prints the pinned file" "kind: List" "$(TMPDIR=$tmp/fetch fetch https://example.invalid/m "$pin")"
out=$(: >"$CELL_STEP_FILE"; TMPDIR=$tmp/fetch fetch https://example.invalid/m 0000 2>&1) && rc=0 || rc=$?
check "fetch refuses another file and keeps none of it" "1:0:1:" "$rc:$(grep -c 'kind: List' <<<"$out"):$(grep -c 'not the pinned file' <<<"$out"):$(ls "$tmp/fetch")"
out=$( (: >"$CELL_STEP_FILE"; TMPDIR=$tmp/fetch fetch https://example.invalid/m "$pin" >&- || exit) 2>&1) && rc=0 || rc=$?
check "fetch fails when it cannot pass the file on" "1:1:" "$rc:$(grep -c 'could not pass on' <<<"$out"):$(ls "$tmp/fetch")"
curl() { return 22; }
out=$(: >"$CELL_STEP_FILE"; TMPDIR=$tmp/fetch fetch https://example.invalid/m "$pin" 2>&1) && rc=0 || rc=$?
check "fetch fails when the download fails" "1:1:" "$rc:$(grep -c 'could not download' <<<"$out"):$(ls "$tmp/fetch")"
unset -f curl
check "the installer downloads from GitHub only through fetch" "" \
  "$(grep -nE 'https://(github\.com|raw\.githubusercontent\.com)' "$here"/{node,bootstrap,install,lib,ui}.sh | grep -vE ':[0-9]+:[[:space:]]*#|fetch "https|\?ref=\$EXTERNAL_SNAPSHOTTER_COMMIT"' || true)"

# install_k3s replaces k3s only when its binary and install script both
# match their pins; a failed download keeps the old one, so a rerun
# installs again.
source <(sed -n '/^install_k3s()/,/^}/p' "$here/node.sh")
mkdir -p "$tmp/k3s/bin"
printf 'new k3s\n' >"$tmp/k3s/binary"
printf 'echo "$INSTALL_K3S_SKIP_DOWNLOAD $INSTALL_K3S_BIN_DIR $*" >"$K3S_TEST_RAN"\n' >"$tmp/k3s/install.sh"
uname() { echo x86_64; }
# A fake download: install.sh and the binary, or a failed one for $K3S_TEST_FAIL.
curl() {
  local o="" u
  while [ $# -gt 0 ]; do case $1 in -o) o=$2; shift 2 ;; -*) shift ;; *) u=$1; shift ;; esac; done
  [ "${u##*/}" != "${K3S_TEST_FAIL:-}" ] || return 22
  case $u in */install.sh) cp "$tmp/k3s/install.sh" "$o" ;; *) cp "$tmp/k3s/binary" "$o" ;; esac
}
k3s_sums() {
  K3S_VERSION=v1.0.0+k3s1 K3S_INSTALL_SHA256=$(sha "$tmp/k3s/install.sh") K3S_SHA256_AMD64=$(sha "$tmp/k3s/binary") K3S_SHA256_ARM64=x K3S_TEST_RAN=$tmp/k3s/ran "$@"
}
sha() { (sha256sum "$1" 2>/dev/null || shasum -a 256 "$1") | awk '{print $1}'; }
for fail in install.sh k3s; do
  printf 'old k3s\n' >"$tmp/k3s/bin/k3s"
  rm -f "$tmp/k3s/ran"
  out=$(: >"$CELL_STEP_FILE"; K3S_TEST_FAIL=$fail k3s_sums install_k3s agent "$tmp/k3s/bin" 2>&1) && rc=0 || rc=$?
  check "a failed download of $fail keeps the old k3s" "1:old k3s:no" "$rc:$(cat "$tmp/k3s/bin/k3s"):$([ -e "$tmp/k3s/ran" ] && echo yes || echo no)"
done
out=$(: >"$CELL_STEP_FILE"; K3S_TEST_FAIL=none k3s_sums install_k3s agent "$tmp/k3s/bin" 2>&1) && rc=0 || rc=$?
check "install_k3s puts the pinned k3s in place and sets up the service" "0:new k3s:binary $tmp/k3s/bin agent" "$rc:$(cat "$tmp/k3s/bin/k3s"):$(cat "$tmp/k3s/ran" 2>/dev/null)"
unset -f curl uname k3s_sums sha install_k3s

# name_k3s_runc widens the apparmor package's runc profile to k3s' runc and
# loads it on every run, so a failed load is tried again (E-83).
source <(sed -n '/^name_k3s_runc()/,/^}/p' "$here/node.sh")
aa=$tmp/apparmor
mkdir -p "$aa"
printf 'abi <abi/5.0>,\nprofile runc /usr/{bin,sbin}/runc flags=(unconfined) {\n  userns,\n}\n' >"$aa/runc"
apparmor_parser() { echo "$*" >>"$tmp/aa-loaded"; [ -z "${AA_FAIL:-}" ]; }
(AA_FAIL=1 name_k3s_runc "$aa") 2>/dev/null && rc=0 || rc=$?
check "a failed profile load fails the run" "1" "$rc"
rm -f "$tmp/aa-loaded"
(name_k3s_runc "$aa") && rc=0 || rc=$?
check "the rerun loads the profile again" "0:-r $aa/cell-runc" "$rc:$(cat "$tmp/aa-loaded")"
check "the profile also covers k3s' runc" "1" "$(grep -c '^profile runc /{usr/{bin,sbin},var/lib/rancher/k3s/data/\*/bin}/runc flags=(unconfined) {$' "$aa/cell-runc")"
check "the package's profile is set aside" "$aa/runc" "$(readlink "$aa/disable/runc")"
printf 'profile runc /opt/runc {\n}\n' >"$aa/runc"
(name_k3s_runc "$aa") 2>/dev/null && rc=0 || rc=$?
check "an unknown runc profile stops the run" "1" "$rc"
unset -f apparmor_parser name_k3s_runc

# The machine's watchdog heals in steps and stops at its limits (E-212).
source <(sed -n '/^watchdog_next()/,/^}/p; /^watchdog_kubectl()/p; /^watchdog_run()/,/^}/p; /^watchdog_script()/,/^}/p' "$here/node.sh")
n=1000000
check "the watchdog waits for 3 failed checks" wait "$(watchdog_next $n 2 0 </dev/null)"
check "then it restarts k3s" restart "$(watchdog_next $n 3 0 </dev/null)"
check "a restart gets 10 minutes" wait "$(watchdog_next $n 9 $((n - 599)) </dev/null)"
check "a restart that did not heal leads to a reboot" reboot "$(watchdog_next $n 9 $((n - 600)) </dev/null)"
check "2 reboots today still allow a third" reboot "$(printf '%s\n' $((n - 7200)) $((n - 9000)) | watchdog_next $n 9 1)"
check "no reboot within an hour of the last" stop "$(echo $((n - 3599)) | watchdog_next $n 9 1)"
check "no fourth reboot within a day" stop "$(printf '%s\n' $((n - 4000)) $((n - 8000)) $((n - 80000)) | watchdog_next $n 9 1)"
check "reboots older than a day do not count" reboot "$(printf '%s\n' $((n - 86400)) $((n - 90000)) $((n - 99999)) | watchdog_next $n 9 1)"
check "a reboot time in the future stops it" stop "$(echo $((n + 60)) | watchdog_next $n 9 1)"
check "the written watchdog is valid bash" 0 "$(bash -n <(watchdog_script) && echo 0)"
export WATCHDOG_ROOT=$tmp/wd
wlog=$tmp/wd.log
mkdir -p "$WATCHDOG_ROOT/run"
date() { echo "$n"; }
hostname() { echo Slider-1; }
sync() { :; }
timeout() { shift; "$@"; }
systemctl() {
  case $1 in
    is-enabled) [ -z "${OFF:-}" ] ;;
    is-active) [ -z "${DOWN:-}" ] ;;
    *) echo "systemctl $*" >>"$wlog" ;;
  esac
}
curl() {
  case $* in
    *healthz) [ -z "${HUNG:-}" ] ;;
  esac
}
# k3s keeps the Node's report and logs when it changes; MAILED is the
# report the operator mailed.
report=''
k3s() {
  [ "$1" != crictl ] || return 0
  [ -z "${SERVER_DOWN:-}" ] || return 1
  case $* in
    *annotate*) [ "${*: -1}" = "cell.internal/watchdog=$report" ] || { report=${*: -1} && report=${report#*=} && echo "annotate ${*: -1}" >>"$wlog"; } ;;
    *watchdog-mailed*) printf '%s' "${MAILED:-}" ;;
    *livez*) [ -z "${API_DOWN:-}" ] ;;
    *readyz*) [ -z "${NOT_READY:-}" ] ;;
    *jsonpath*) [ -z "${MARK:-}" ] || printf '%s %s' "$MARK" "${MARK_AT:-$n}" ;;
  esac
}
check "a joined machine asks the server itself, past k3s-agent" "--server https://s:6443" "$(server=https://s:6443 && k3s() { echo "$*"; } && watchdog_kubectl get node | grep -o -- '--server [^ ]*')"
check "the server asks itself" "" "$(server='' && k3s() { echo "$*"; } && watchdog_kubectl get node | grep -o -- '--server' || :)"
# watch <runs> runs the watchdog that often, a minute apart, without set -e
# as on the machine; did prints what it did.
watch() {
  : >"$wlog"
  for _ in $(seq "$1"); do watchdog_run k3s-agent https://server:6443 >/dev/null || :; n=$((n + 60)); done
}
did() { xargs <"$wlog"; }
HUNG=1
watch 2
check "2 failed checks do nothing yet" "" "$(did)"
watch 1
check "the third restarts k3s" "systemctl --no-block restart k3s-agent" "$(did)"
watch 9
check "the restart gets its 10 minutes" "" "$(did)"
t=$n
watch 1
check "then the machine reboots" "systemctl reboot" "$(did)"
check "the reboot is on record" "$t" "$(cat "$WATCHDOG_ROOT/var/lib/cell/watchdog/reboots")"
rm -r "$WATCHDOG_ROOT/run/cell-watchdog" # the reboot
SERVER_DOWN=1
watch 5
check "while the server does not answer, nothing counts" "" "$(did)"
unset SERVER_DOWN
watch 3
check "then it reports the reboot on the Node and counts again" "annotate cell.internal/watchdog=$t reboot the kubelet does not answer systemctl --no-block restart k3s-agent" "$(did)"
t=$((n + 540))
watch 11
check "no second reboot within the hour: its stop waits for the reboot's mail" "" "$(did)"
MAILED=$report
watch 1
check "then it reports the stop" "annotate cell.internal/watchdog=$t stop the kubelet does not answer" "$(did)"
watch 3
check "the stop is reported once" "" "$(did)"
n=$((n + 86400))
watch 3
check "it stays stopped while the failure lasts, past its limits" "" "$(did)"
MAILED=$report
watch 1
check "a mailed report leaves the line" "" "$(cat "$WATCHDOG_ROOT/var/lib/cell/watchdog/reports")"
unset HUNG
watch 1
check "a healthy check starts over" "" "$(ls "$WATCHDOG_ROOT/run/cell-watchdog")"
n=$((n + 7200)) MARK=1700000000
watch 1
check "the operator's mark counts as confirmed: k3s restarts at once" "systemctl --no-block restart k3s-agent" "$(did)"
SERVER_DOWN=1
watch 2
unset SERVER_DOWN
watch 1
check "an API that does not answer keeps what it counted: no second restart" "" "$(did)"
DOWN=1 # the restart hangs, and with it the way to the mark
t=$((n + 540))
watch 10
check "a mark the restart did not heal reboots the machine" "systemctl reboot" "$(did)"
unset DOWN
rm -r "$WATCHDOG_ROOT/run/cell-watchdog"
watch 5
check "the mark it rebooted for counts no more" "annotate cell.internal/watchdog=$t reboot k3s-agent does not run" "$(did)"
MARK=1700000999 MARK_AT=$((n - 300))
watch 3
check "a mark the operator no longer renews counts no more" "" "$(did)"
unset MARK_AT
watch 1
check "a new mark counts again" "systemctl --no-block restart k3s-agent" "$(did)"
MARK='$(touch pwned) 1'
watch 3
check "a mark that is no mark counts not" "" "$(did)"
unset MARK
API_DOWN=1
: >"$wlog"
for _ in 1 2 3; do watchdog_run k3s >/dev/null || :; n=$((n + 60)); done
check "the server's API that does not answer restarts k3s" "systemctl --no-block restart k3s" "$(did)"
unset API_DOWN
watch 1
HUNG=1
watch 3
check "a joined machine restarts k3s-agent" "systemctl --no-block restart k3s-agent" "$(did)"
NOT_READY=1
watch 11
check "a joined machine waits while the server's API is not ready" "" "$(did)"
unset NOT_READY
watch 10
check "the restart gets its 10 minutes from when the API is back" "" "$(did)$([ ! -e "$WATCHDOG_ROOT/run/cell-watchdog/stopped" ] || echo stopped)"
watch 1
check "then it acts" acted "$({ [ -n "$(did)" ] || [ -e "$WATCHDOG_ROOT/run/cell-watchdog/stopped" ]; } && echo acted)"
unset HUNG
watch 1
watch 1
HUNG=1
watch 3
check "k3s-agent restarts again" "systemctl --no-block restart k3s-agent" "$(did)"
unset HUNG
SERVER_DOWN=1
watch 11
unset SERVER_DOWN
HUNG=1
watch 10
check "a server that does not answer gives the restart 10 minutes from when it is back" "" "$(did)$([ ! -e "$WATCHDOG_ROOT/run/cell-watchdog/stopped" ] || echo stopped)"
unset HUNG
watch 1
OFF=1 DOWN=1
watch 5
check "k3s a person turned off stays off" "" "$(did)"
unset OFF
echo $$ >"$WATCHDOG_ROOT/run/cell-node.updating"
watch 5
check "it leaves k3s alone while node.sh runs" "" "$(did)"
sh -c 'echo $$' >"$WATCHDOG_ROOT/run/cell-node.updating"
watch 3
check "a node.sh that failed leaves it no longer alone" "systemctl --no-block restart k3s-agent" "$(did)"
unset DOWN WATCHDOG_ROOT MAILED report
unset -f date hostname sync timeout systemctl curl k3s watch did watchdog_next watchdog_kubectl watchdog_run watchdog_script

# install.sh starts node.sh as a process of its own: it passes every pin
# node.sh needs.
call=$(grep '"$here/node.sh"' "$here/install.sh")
for v in $(grep -oE '\$\{K3S_[A-Z0-9_]+:\?' "$here/node.sh" | tr -d '${:?' | sort -u); do
  check "install.sh passes $v to node.sh" "1" "$(grep -c "$v=\$$v " <<<"$call")"
done
# Once the machines take this release, install.sh cannot fail any more: a
# failure would send the server back and leave them ahead (E-213). The
# server's watchdog turns on only after that (E-212).
after=$(awk '/^apply node-update.yaml$/ { n = NR } { line[NR] = $0 } END { for (i = n + 1; i <= NR; i++) print line[i] }' "$here/install.sh")
check "install.sh does not die after the machines' rollout" "0" "$(grep -c 'die ' <<<"$after")"
check "install.sh turns the server's watchdog on after the machines' rollout" "1" "$(grep -c '^systemctl enable --now -q cell-watchdog.timer ||' <<<"$after")"

# Signed releases (E-65): release.sh builds and signs one with a key made
# here, get.sh's release checks it.
rel=$tmp/rel
mkdir -p "$rel/repo/deploy" "$rel/srv/test/cell/releases/download/v9.9.9" "$rel/bin"
# A fake registry: every image of the commit is there, with NO_IMAGE none.
printf '#!/bin/sh\n[ -z "$NO_IMAGE" ] || exit 1\nprintf "Name:      %%s\\nDigest:    sha256:feed\\n" "$4"\n' >"$rel/bin/docker"
chmod +x "$rel/bin/docker"
ssh-keygen -q -t ed25519 -N '' -C test -f "$rel/key"
ssh-keygen -q -t ed25519 -N '' -C test -f "$rel/other"
signer() { printf 'cell-release namespaces="cell-release" %s' "$(cut -d' ' -f1,2 "$1")"; }
g() { git -C "$rel/repo" -c user.name=test -c user.email=test@example.invalid -c commit.gpgsign=false -c tag.gpgsign=false -c core.hooksPath=/dev/null -c init.defaultBranch=main "$@"; }
cp "$here/release.sh" "$rel/repo/deploy/"
placeholder='cell-release namespaces="cell-release" ssh-ed25519 PLACEHOLDER-no-release-key-yet'
echo "$placeholder" >"$rel/repo/deploy/release-signers"
echo hello >"$rel/repo/README"
echo PLATFORM_IMAGE=example.invalid/op >"$rel/repo/deploy/versions.env"
g init -q
g add -A
g commit -qm placeholder
g tag v9.9.8
signer "$rel/key.pub" >"$rel/repo/deploy/release-signers"
g commit -qam key
g tag v9.9.9
out=$(CELL_RELEASE_KEY=$rel/key "$rel/repo/deploy/release.sh" build v9.9.8 "$rel" 2>&1) && rc=0 || rc=$?
check "release.sh signs nothing with the placeholder key" "1:1" "$rc:$(grep -c 'holds no key yet' <<<"$out")"
mkdir "$rel/wrong"
out=$(PATH=$rel/bin:$PATH CELL_RELEASE_KEY=$rel/other "$rel/repo/deploy/release.sh" build v9.9.9 "$rel/wrong" 2>&1) && rc=0 || rc=$?
check "release.sh refuses a key the release does not carry" "1:1" "$rc:$(grep -c 'does not match' <<<"$out")"
mkdir "$rel/noimage"
out=$(PATH=$rel/bin:$PATH NO_IMAGE=1 CELL_RELEASE_KEY=$rel/key "$rel/repo/deploy/release.sh" build v9.9.9 "$rel/noimage" 2>&1) && rc=0 || rc=$?
check "release.sh refuses a commit without its platform image" "1:1" "$rc:$(grep -c 'no image example.invalid/op:' <<<"$out")"
pub=$rel/srv/test/cell/releases/download/v9.9.9
PATH=$rel/bin:$PATH CELL_RELEASE_KEY=$rel/key "$rel/repo/deploy/release.sh" build v9.9.9 "$pub" 2>&1 && rc=0 || rc=$?
check "release.sh signs a tagged release" "0:yes" "$rc:$([ -f "$pub/cell-v9.9.9.tar.gz" ] && [ -f "$pub/SHA256SUMS" ] && [ -f "$pub/SHA256SUMS.sig" ] && [ ! -e "$pub/signers" ] && echo yes)"
image=example.invalid/op:$(g rev-parse 'v9.9.9^{commit}')@sha256:feed
check "release.sh names the platform image of the commit by digest, signed" "$image:2" "$(cat "$pub/cell-v9.9.9.image"):$(grep -c 'cell-v9.9.9' "$pub/SHA256SUMS")"

# publish: the tag on the remote and the live installer's key checked, the
# four files handed to gh, nothing left behind.
git init -q --bare "$rel/origin.git"
g remote add origin "$rel/origin.git"
g push -q origin v9.9.9
mkdir -p "$rel/published" "$rel/pubtmp"
live() { printf '#!/bin/sh\nprintf "%%s\\n" %q %q\n' "signers='$1'" "${2-curl ... cell-\$v.image}" >"$rel/bin/curl"; }
live "$(grep -v '^#' "$rel/repo/deploy/release-signers")"
printf '#!/bin/sh\necho "$*" >"%s/gh-args"\nfor a; do [ -f "$a" ] && cp "$a" "%s/published/"; done\nexit 0\n' "$rel" "$rel" >"$rel/bin/gh"
chmod +x "$rel/bin/curl" "$rel/bin/gh"
out=$(PATH=$rel/bin:$PATH TMPDIR=$rel/pubtmp CELL_RELEASE_KEY=$rel/key "$rel/repo/deploy/release.sh" publish v9.9.9 2>&1) && rc=0 || rc=$?
check "release.sh publishes a tagged release and cleans up" "0:release create v9.9.9:4:" \
  "$rc:$(grep -o 'release create v9.9.9' "$rel/gh-args"):$(find "$rel/published" -type f | wc -l | tr -d ' '):$(ls "$rel/pubtmp")"
rm "$rel/gh-args"
live "$(signer "$rel/other.pub")"
out=$(PATH=$rel/bin:$PATH TMPDIR=$rel/pubtmp CELL_RELEASE_KEY=$rel/key "$rel/repo/deploy/release.sh" publish v9.9.9 2>&1) && rc=0 || rc=$?
check "release.sh publishes nothing the live installer would refuse" "1:1:no:" "$rc:$(grep -c 'another release key' <<<"$out"):$([ -e "$rel/gh-args" ] && echo yes || echo no):$(ls "$rel/pubtmp")"
live "$(grep -v '^#' "$rel/repo/deploy/release-signers")" ''
out=$(PATH=$rel/bin:$PATH TMPDIR=$rel/pubtmp CELL_RELEASE_KEY=$rel/key "$rel/repo/deploy/release.sh" publish v9.9.9 2>&1) && rc=0 || rc=$?
check "release.sh publishes nothing the live installer cannot install the image of" "1:1:no:" "$rc:$(grep -c 'does not install the platform image' <<<"$out"):$([ -e "$rel/gh-args" ] && echo yes || echo no):$(ls "$rel/pubtmp")"
unset -f live

check "get.sh carries the key of deploy/release-signers" "$(grep -v '^#' "$here/release-signers")" "$(sed -n "s/^signers='\(.*\)'$/\1/p" "$here/../get.sh")"
source <(sed -n '/^fail()/p; /^legacy()/,/^}/p; /^sha256()/p; /^release()/,/^}/p' "$here/../get.sh")
export repo=test/cell
# A fake GitHub: URLs below https://github.com/ are files below $rel/srv.
curl() {
  local o="" u f
  while [ $# -gt 0 ]; do case $1 in -o) o=$2; shift 2 ;; -*) shift ;; *) u=$1; shift ;; esac; done
  echo "$u" >>"$rel/urls"
  f=$rel/srv/${u#https://github.com/}
  [ -f "$f" ] || return 22
  if [ -n "$o" ]; then cp "$f" "$o"; else cat "$f"; fi
}
# installs <version> prints "<exit>:<README there?>" and keeps the output
# and the release's IMAGE.
installs() {
  local dl to
  dl=$(mktemp -d "$rel/dl.XXXXXX") to=$(mktemp -d "$rel/to.XXXXXX")
  (release "$1" "$dl" "$to") >"$rel/out" 2>&1 && rc=0 || rc=$?
  cat "$to/IMAGE" >"$rel/image" 2>/dev/null || rm -f "$rel/image"
  echo "$rc:$([ -f "$to/README" ] && echo yes || echo no)"
}
signers=$(signer "$rel/key.pub")
export signers
check "a signed release installs, with its platform image" "0:yes:$image" "$(installs v9.9.9):$(cat "$rel/image")"
# A signed release from before E-216 names no image: its installer builds one.
old=$rel/srv/test/cell/releases/download/v9.9.7
mkdir -p "$old"
cp "$pub/cell-v9.9.9.tar.gz" "$old/cell-v9.9.7.tar.gz"
printf '%s  cell-v9.9.7.tar.gz\n' "$(sha256 "$old/cell-v9.9.7.tar.gz")" >"$old/SHA256SUMS"
ssh-keygen -Y sign -q -f "$rel/key" -n cell-release "$old/SHA256SUMS"
check "a signed release without an image installs without IMAGE" "0:yes:no" "$(installs v9.9.7):$([ -f "$rel/image" ] && echo yes || echo no)"
check "a signed release leaves no download behind" "" "$(rm -rf "$rel"/dl.*; installs v9.9.9 >/dev/null; ls -d "$rel"/dl.* 2>/dev/null)"
cp "$pub/cell-v9.9.9.tar.gz" "$rel/good.tar.gz"
printf x >>"$pub/cell-v9.9.9.tar.gz"
check "a changed archive is refused" "1:no:1" "$(installs v9.9.9):$(grep -c 'does not match the signed checksums' "$rel/out")"
cp "$rel/good.tar.gz" "$pub/cell-v9.9.9.tar.gz"
cp "$pub/cell-v9.9.9.image" "$rel/good.image"
echo example.invalid/evil:1 >"$pub/cell-v9.9.9.image"
check "a changed image name is refused" "1:no:no:1" "$(installs v9.9.9):$([ -f "$rel/image" ] && echo yes || echo no):$(grep -c 'cell-v9.9.9.image does not match' "$rel/out")"
cp "$rel/good.image" "$pub/cell-v9.9.9.image"
mv "$pub/SHA256SUMS.sig" "$rel/sig"
check "a release without signature is refused" "1:no" "$(installs v9.9.9)"
mv "$rel/sig" "$pub/SHA256SUMS.sig"
check "a release under another name is refused" "1:no" "$(cp -R "$pub" "$pub/../v9.9.10" && mv "$pub/../v9.9.10/cell-v9.9.9.tar.gz" "$pub/../v9.9.10/cell-v9.9.10.tar.gz" && installs v9.9.10)"
signers=$(signer "$rel/other.pub")
check "a release signed with another key is refused" "1:no:1" "$(installs v9.9.9):$(grep -c 'does not match the release key' "$rel/out")"
signers=$placeholder
check "the placeholder key installs no signed release" "1:no:1" "$(installs v9.9.9):$(grep -c 'no release key yet' "$rel/out")"
# The releases from before signing come by commit, without a signature.
mkdir -p "$rel/old/cell-platform-x" "$rel/srv/test/cell/archive"
echo old >"$rel/old/cell-platform-x/README"
tar czf "$rel/srv/test/cell/archive/8ee23ea2f8b6c24f2ac59ec5e7ca26c578061dcc.tar.gz" -C "$rel/old" cell-platform-x
: >"$rel/urls"
check "v0.2.5 installs unsigned, by its commit" "0:yes:https://github.com/test/cell/archive/8ee23ea2f8b6c24f2ac59ec5e7ca26c578061dcc.tar.gz" "$(installs v0.2.5):$(cat "$rel/urls")"
check "v0.2.5 leaves no download behind" "" "$(rm -rf "$rel"/dl.*; installs v0.2.5 >/dev/null; ls -d "$rel"/dl.* 2>/dev/null)"
for v in v0.2.6 v0.2.05 v00.2.5 v0.2.5-rc1 v0.2.5.1 v0.10.0 v1.0.0; do
  check "$v needs a signature" "1:no:1" "$(installs "$v"):$(grep -c 'no release key yet' "$rel/out")"
done
unset -f curl fail

# get.sh's update (E-180), with fake releases in $upd: release <dir> <version>
# <exit> [command] makes one whose installer notes its run in $upd/runs, runs
# the command and ends so.
source <(sed -n '/^say()/,/^}/p; /^run_install()/p; /^update()/,/^}/p' "$here/../get.sh")
on_terminal() { false; }
upd=$(mktemp -d)
settings=$upd/install.env
release() {
  mkdir -p "$1/deploy"
  echo "$2" >"$1/VERSION"
  printf '#!/usr/bin/env bash\necho %s >>"%s/runs"\n%s\nexit %s\n' "$2" "$upd" "${4:-}" "$3" >"$1/deploy/install.sh"
  chmod +x "$1/deploy/install.sh"
}
# updates <version> <exit> [command] runs update to a new release as get.sh does and
# prints "<exit>:<release in cell>:<installer runs>:<what is left>".
updates() {
  local rc
  : >"$upd/runs"
  new=$(mktemp -d "$upd/cell.XXXXXX")
  release "$new" "$1" "$2" "${3:-}"
  set +e
  (set -e; dir=$upd/cell log=$upd/log version=$1; update) >"$upd/out" 2>&1
  rc=$?
  set -e
  echo "$rc:$(cat "$upd/cell/VERSION"):$(paste -sd, "$upd/runs"):$(cd "$upd" && ls -d cell* | paste -sd, -)"
}
release "$upd/cell" v1 0
check "a healthy update keeps no release before it" "0:v2:v2:cell" "$(updates v2 0)"
check "a failed update goes back and installs the release before again" "1:v2:v3,v2:cell" "$(updates v3 1)"
check "a failed update says where it went" "1:1:1" "$(grep -c 'the update to v3 failed: going back to v2' "$upd/out"):$(grep -c 'the cell runs v2 again' "$upd/out"):$(grep -c 'the cell runs v2 again' "$upd/log")"
release "$upd/cell" v2 1
check "going back that fails keeps the release before" "1:v2:v3,v2:cell" "$(updates v3 1)"
check "going back that fails says so" 1 "$(grep -c 'going back to v2 failed too' "$upd/out")"
rm -rf "$upd/cell"
check "a failed first install stays, with the installer's exit" "3:v1:v1:cell" "$(updates v1 3)"
release "$upd/cell" v1 0
check "a failed rerun of the same release does not go back to itself" "1:v1:v1:cell,cell.old" "$(updates v1 1)"
rm -rf "$upd"/cell*
release "$upd/cell.old" v1 0
release "$upd/cell" v2 1
check "after an update that did not finish, its release before is the way back" "1:v1:v3,v1:cell" "$(updates v3 1)"
release "$upd/cell.old" v1 0
release "$upd/cell" v2 1
check "an update that did not finish, run again, goes back on failure too" "1:v1:v2,v1:cell" "$(updates v2 1)"
release "$upd/cell.old" v1 0
release "$upd/cell" v2 1
check "an update that did not finish, run again, can come up" "0:v2:v2:cell" "$(updates v2 0)"
set +e
(set -e; dir=$upd/cell log=$upd/log version=v3 new=$upd/missing; update) >"$upd/out" 2>&1
rc=$?
set -e
check "a failed swap leaves the release that ran" "1:v2:cell" "$rc:$(cat "$upd/cell/VERSION"):$(cd "$upd" && ls -d cell* | paste -sd, -)"
check "a stopped installer (pkill) is no failure to go back from" "143:v3:v3:cell,cell.old" "$(updates v3 143)"
rm -rf "$upd"/cell*
release "$upd/cell" v1 0 "echo its first line; echo reached >$upd/seen"
: >"$upd/runs"
new=$(mktemp -d "$upd/cell.XXXXXX")
release "$new" v2 1
set +e
(set -e; dir=$upd/cell log=$upd/log version=v2; sleep 1; update) 2>&1 | (exec true)
set -e
check "a closed output pipe stops neither going back nor its installer" "v1:v2,v1:reached" "$(cat "$upd/cell/VERSION"):$(paste -sd, "$upd/runs"):$(cat "$upd/seen")"
: >"$upd/target"
ln -sf "$upd/target" "$upd/log"
updates v3 1 >/dev/null
check "going back writes no log through a link" "" "$(cat "$upd/target")"
rm -rf "$upd"/cell*
echo CELL_DOMAIN=a >"$settings"
release "$upd/cell" v1 0 "echo \"\${CELL_BACKUP_S3_ENDPOINT:-none} \$(cat $settings)\" >$upd/seen"
check "an update with new settings that fails goes back" "1:v1:v2,v1:cell" "$(export CELL_BACKUP_S3_ENDPOINT=https://rejected; updates v2 1 "echo CELL_DOMAIN=b >$settings")"
check "going back runs with the settings the release before ran with" "none CELL_DOMAIN=a" "$(cat "$upd/seen")"
check "going back leaves no copy of the settings in the release" no "$([ -e "$upd/cell/.install.env" ] && echo yes || echo no)"
rm -rf "$upd"/cell*
release "$upd/cell.old" v1 0
echo CELL_DOMAIN=a >"$upd/cell.old/.install.env"
release "$upd/cell" v2 1
echo CELL_DOMAIN=b >"$settings"
check "the release before, installed by hand after an update that did not finish, comes back" "0:v1:v1:cell" "$(updates v1 0 "cat $settings >$upd/seen")"
check "it comes back with the settings it ran with" CELL_DOMAIN=a "$(cat "$upd/seen")"
rm -rf "$upd"
unset -f on_terminal release say run_install update

# A target named again on a live cell goes through the operator (E-69).
# The fake cell's backup-target: one file per key in $tmp/bt.
kubectl() {
  local a=$* k
  case $a in
    *"get secret backup-target -o jsonpath="*)
      k=${a##*\{.data.} && k=${k%\}} && k=${k//\\/}
      [ "$k" != "${FAKE_FAIL:-}" ] || { echo "Unable to connect to the server" >&2; return 1; }
      [ ! -f "$tmp/bt/$k" ] || base64 <"$tmp/bt/$k"
      ;;
  esac
}
live_cell() { # conf, root, prefix
  rm -rf "$tmp/bt" && mkdir "$tmp/bt"
  printf gk >"$tmp/bt/gatewayKey" && printf pw >"$tmp/bt/password"
  printf '%s' "$1" >"$tmp/bt/rclone.conf" && printf '%s' "$2" >"$tmp/bt/root" && printf '%s' "$3" >"$tmp/bt/prefix"
  printf 'emptyDir: {}' >"$tmp/bt/localVolume"
}
s3a=$'[target]\ntype = s3\nendpoint = https://a' s3b=$'[target]\ntype = s3\nendpoint = https://b'
again() { # conf, root, prefix as bootstrap chose them from the environment; prints request|kept|conf|root|prefix
  (stored="" where=t conf=$1 root=$2 prefix=$3 BACKUP_LOCAL_VOLUME=${4:-"emptyDir: {}"}; : >"$CELL_STEP_FILE"
    keep_live_backup_target && echo "$backup_request|$backup_kept|$conf|$root|$prefix") 2>/dev/null || echo refused
}
live_cell "$s3a" bk/c.x c.x
check "the same S3 target again changes nothing" "|1|$s3a|bk/c.x|c.x" "$(CELL_BACKUP_S3_ENDPOINT=https://a again "$s3a" bk/c.x c.x)"
check "another S3 target keeps the stored one and asks the operator" "1|1|$s3a|bk/c.x|c.x" "$(CELL_BACKUP_S3_ENDPOINT=https://b again "$s3b" bk2/c.x c.x)"
check "another bucket alone asks the operator" "1|1|$s3a|bk/c.x|c.x" "$(CELL_BACKUP_S3_ENDPOINT=https://a again "$s3a" bk2/c.x c.x)"
live_cell "$s3a" bk/from/console from/console
check "without a prefix named, the cell's prefix counts" "|1|$s3a|bk/from/console|from/console" "$(CELL_BACKUP_S3_ENDPOINT=https://a again "$s3a" bk/c.x c.x)"
check "a prefix named counts" "1|1|$s3a|bk/from/console|from/console" "$(CELL_BACKUP_S3_ENDPOINT=https://a CELL_BACKUP_PREFIX=c.x again "$s3a" bk/c.x c.x)"
live_cell "" "" c.x
check "a cell without a target asks the operator for its first S3 one" "1|1|||c.x" "$(CELL_BACKUP_S3_ENDPOINT=https://b again "$s3b" bk/c.x c.x)"
rm -rf "$tmp/bt"
check "a fresh cell writes the target itself" "||$s3b|bk/c.x|c.x" "$(CELL_BACKUP_S3_ENDPOINT=https://b again "$s3b" bk/c.x c.x)"
live_cell "$s3a" bk/c.x c.x
check "an unreadable gateway key stops the run" "refused" "$(FAKE_FAIL=gatewayKey CELL_BACKUP_S3_ENDPOINT=https://b again "$s3b" bk/c.x c.x)"
check "an unreadable stored target stops the run" "refused" "$(FAKE_FAIL=root CELL_BACKUP_S3_ENDPOINT=https://b again "$s3b" bk2/c.x c.x)"
live_cell "$s3a" bk/c.x c.x
check "a target the environment does not name stays, unwritten" "|1|x|bk/c.x|c.x" "$( (stored=x conf=x root=bk/c.x prefix=c.x; keep_live_backup_target; echo "$backup_request|$backup_kept|$conf|$root|$prefix") )"
kept() { (: >"$CELL_STEP_FILE"; backup_password_kept) >/dev/null 2>&1 && echo kept || echo refused; }
check "the cell's backup key again is kept" "kept" "$(CELL_BACKUP_PASSWORD=pw kept)"
check "no backup key named is kept" "kept" "$(unset CELL_BACKUP_PASSWORD; kept)"
check "another backup key on a live cell is refused" "refused" "$(CELL_BACKUP_PASSWORD=other kept)"
rm -rf "$tmp/bt"
check "a fresh cell takes the backup key named" "kept" "$(CELL_BACKUP_PASSWORD=other kept)"

# The request: as the API writes it, through stdin; then the operator's result.
kubectl() {
  case "$*" in
    "create -f - -o jsonpath={.metadata.uid}")
      cat >"$tmp/request"
      [ -z "${FAKE_EXISTS:-}" ] || { echo 'Error from server (AlreadyExists): secrets "backup-target-request" already exists' >&2; return 1; }
      echo uid-1
      ;;
    *"get secret backup-target-request"*)
      polls=$(($(cat "$tmp/polls") + 1)) && echo "$polls" >"$tmp/polls"
      [ "$polls" -gt 2 ] || echo secret/backup-target-request
      ;;
    *"get configmap backup-target-status"*) printf '%s' "$FAKE_STATUS" ;;
    *) echo "unexpected: $*" >&2; return 1 ;;
  esac
}
sleep() { :; }
ask() { (: >"$CELL_STEP_FILE"; echo 0 >"$tmp/polls"; export CELL_BACKUP_S3_ENDPOINT=https://b CELL_BACKUP_S3_BUCKET=bk CELL_BACKUP_S3_ACCESS_KEY=AK CELL_BACKUP_S3_SECRET_KEY=plain-secret-key; [ $# -eq 0 ] || export "${@?}"; request_backup_target) 2>&1; }
b64() { printf '%s' "$1" | base64; }
status() { python3 -c 'import json, sys; print(json.dumps({"data": {"request": sys.argv[1], "target.json": sys.argv[2]}}))' "$@"; }
out=$(FAKE_STATUS=$(status uid-1 '{"configured":true,"check":{"state":"passed","by":"installer"}}') ask) && rc=0 || rc=$?
check "the operator's switch ends the request" "0:3" "$rc:$(cat "$tmp/polls")"
check "the request names the installer and the S3 target" "4" "$(grep -cE "requester: \"$(b64 installer)\"|privateNetwork: \"$(b64 false)\"|endpoint: \"$(b64 https://b)\"|requestedAt: \"" "$tmp/request")"
check "the request holds no key in plain text" "0" "$(grep -c plain-secret-key "$tmp/request" || true)"
out=$(FAKE_STATUS=$(status uid-1 '{"check":{"state":"passed","by":"installer"}}') ask CELL_BACKUP_S3_PRIVATE_NETWORK=true) && rc=0 || rc=$?
check "the request carries the private network asked for" "0:1" "$rc:$(grep -c "privateNetwork: \"$(b64 true)\"" "$tmp/request")"
out=$(FAKE_STATUS=$(status uid-1 '{"check":{"state":"failed","by":"installer","message":"403 Forbidden from the bucket"}}') ask) && rc=0 || rc=$?
check "a failed check stops the run with its reason" "1:1" "$rc:$(grep -c '403 Forbidden from the bucket' <<<"$out")"
out=$(FAKE_STATUS=$(status uid-1 '{"check":{"state":"failed","message":"passed"}}') ask) && rc=0 || rc=$?
check "a failed check is no success, whatever its message" "1" "$rc"
out=$(FAKE_STATUS=$(status uid-2 '{"check":{"state":"passed","by":"installer"}}') ask) && rc=0 || rc=$?
check "a later check's result is not taken for this one" "1:1" "$rc:$(grep -c 'another check answered last' <<<"$out")"
out=$(FAKE_EXISTS=1 ask) && rc=0 || rc=$?
check "a check running already stops the run" "1:1" "$rc:$(grep -c 'being checked already' <<<"$out")"
unset -f kubectl sleep

# A terminal that went away (closed fd) fails no step: notes, the log's end
# and plain lines are dropped, the run goes on.
gone=$(mktemp); echo "last line" >"$gone"
# Its own bash: errexit is off in a subshell on the left of ||.
out=$(CELL_UI_LOG=$gone bash -c '
  set -euo pipefail
  source "$1"
  exec 7>&-
  ui_fd=7 ui_tty=1
  note "queued"
  ui_notes
  ui_log_tail
  ui "line\n"
  echo survived
' _ "$here/ui.sh" 2>/dev/null | tail -n 1 || true)
check "a lost terminal does not stop the run" survived "$out"

gone=$(mktemp -d)
CELL_UI_LOG="" bash -c '
  set -euo pipefail
  source "$1"
  ui_start "$2/log"
  sleep 0.3 # the reader is gone
  ui "line\n"
  note "queued"
  ui_notes
  ui_log_tail
  # A script it runs (bootstrap.sh, node.sh) writes to the same pipe.
  bash -c "set -euo pipefail; source \"\$1\"; ui \"child\\n\"; note child; echo survived >\"\$2/child\"" _ "$1" "$2"
  echo survived >"$2/result"
' _ "$here/ui.sh" "$gone" | (exec true) || true
check "a closed output pipe does not stop a script the run starts" survived "$(cat "$gone/child" 2>/dev/null)"
check "a closed output pipe does not stop the run" survived "$(cat "$gone/result" 2>/dev/null)"
rm -rf "$gone"

lockdir=$(mktemp -d)
held=$(
  flock() { [ "$*" = "-n 8" ]; }
  exec 8>"$lockdir/other"
  hold_lock "$lockdir/lock" && fd8_is "$lockdir/lock" && echo lock
)
check "an inherited fd 8 on another file is not taken for the lock" lock "$held"
held=$(
  flock() { [ "$*" = "-n 8" ]; }
  exec 8>"$lockdir/lock"
  echo kept >"$lockdir/lock" # opening it again would empty it
  hold_lock "$lockdir/lock" && cat "$lockdir/lock"
)
check "the lock get.sh hands over is kept" kept "$held"
rm -rf "$lockdir"
rm -f "$gone"

[ "$fails" -eq 0 ]
