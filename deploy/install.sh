#!/usr/bin/env bash
# Turns a fresh Ubuntu LTS machine into a cell, or updates it. Customers run
# it through get.sh (one command, the latest release); from a clone of the
# repo, run it as root directly:
#
#   CELL_DOMAIN=cell.example.com CELL_ACME_EMAIL=ops@example.com deploy/install.sh
#
# In a terminal it asks for the domain and the email when they are not set.
# Defaults: CELL_STORAGE=longhorn; CELL_TLS=acme with CELL_ACME_EMAIL, else
# selfsigned. CELL_INGRESS_IP is the cell's address for browsers and devices
# (default: the source address of the default route); CELL_NODE_IP the
# address other machines join on, in the network the machines share
# (default: CELL_INGRESS_IP; with a private network, its address there,
# E-57). CELL_PUBLIC_IP (bootstrap.sh): a router's address that forwards
# the apps' ports here. All other settings as in bootstrap.sh and node.sh.
#
# The platform image comes from ghcr.io (E-216): a release names it with its
# digest in IMAGE, a clone uses the image of its commit. OPERATOR_IMAGE
# names another one by digest; with OPERATOR_IMAGE_TAR (an image archive, docker save)
# it is imported instead of pulled. Idempotent: a second run changes nothing.
#
# The settings above (not the secrets) are kept in /etc/cell/install.env: a
# later run, as an update, needs none of them again. Command output goes to
# /var/log/cell-install.log; the terminal shows the steps.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/.." && pwd)
source "$here/versions.env"
source "$here/lib.sh"
[ "$(id -u)" -eq 0 ] || die "run as root (sudo)"
# One run at a time: a second one would change the cell under the first.
hold_lock /run/cell-install.lock || die "another installation is running: follow it with sudo tail -f /var/log/cell-install.log, or stop it with sudo pkill -f 'deploy/(install|bootstrap).sh' and run again"
settings=/etc/cell/install.env
saved=(CELL_DOMAIN CELL_TLS CELL_ACME_EMAIL CELL_ACME_SERVER CELL_STORAGE CELL_NODE_IP CELL_INGRESS_IP CELL_PUBLIC_IP)
if [ -f "$settings" ]; then
  # Saved settings fill in what this run does not set.
  while IFS='=' read -r key value; do
    [ -n "${!key:-}" ] || export "$key=$value"
  done <"$settings"
fi
# get.sh writes the release into VERSION; a clone names its commit.
version=$(cat "$repo/VERSION" 2>/dev/null || git -c safe.directory="$repo" -C "$repo" describe --tags --always --dirty 2>/dev/null || echo dev)
[ -f "$settings" ] && action=Updating || action=Installing
ui '\n  %s%s the cell%s %s%s%s\n\n' "$ui_bold" "$action" "$ui_off" "$ui_dim" "$version" "$ui_off"

: "${CELL_DOMAIN:=}"
domain_re='^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$'
if [ -t 0 ]; then
  for q in $(questions /etc/cell/names.env); do
    case $q in
      domain)
        until [[ $CELL_DOMAIN =~ $domain_re ]]; do
          read -rp "  Domain of the cell, e.g. cell.example.com: " CELL_DOMAIN
          CELL_DOMAIN=$(printf '%s' "$CELL_DOMAIN" | tr '[:upper:]' '[:lower:]' | tr -d ' ')
        done
        ;;
      email)
        read -rp "  Email for Let's Encrypt (empty: self-signed certificates): " CELL_ACME_EMAIL
        until [ -z "$CELL_ACME_EMAIL" ] || [[ $CELL_ACME_EMAIL == ?*@?*.?* ]]; do
          read -rp "  That is not an email address. Email (or empty): " CELL_ACME_EMAIL
        done
        ;;
    esac
  done
  ui '\n'
fi
[ -n "$CELL_DOMAIN" ] || [ -n "${CELL_NAME:-}" ] || [ -f /etc/cell/names.env ] ||
  die "no domain: run in a terminal to be asked, or set CELL_DOMAIN=<domain>"
[ -z "$CELL_DOMAIN" ] || [[ $CELL_DOMAIN =~ $domain_re ]] || die "CELL_DOMAIN=$CELL_DOMAIN is not a domain (lowercase, e.g. cell.example.com)"
[ -n "${CELL_ACME_EMAIL:-}" ] && : "${CELL_TLS:=acme}"
export CELL_DOMAIN CELL_ACME_EMAIL CELL_STORAGE=${CELL_STORAGE:-longhorn} CELL_TLS=${CELL_TLS:-selfsigned}
start=$(date +%s)

# The cell's own address (E-53) and the one other machines join on (E-44, E-57).
export CELL_INGRESS_IP=${CELL_INGRESS_IP:-$(ip -4 route get 1.1.1.1 | awk '{for (i = 1; i < NF; i++) if ($i == "src") print $(i + 1)}')}
if [ -z "${CELL_NODE_IP:-}" ] && ! private_ip "$CELL_INGRESS_IP"; then
  # A public address and one private network next to it: the machines talk
  # in the private one.
  mapfile -t private < <(ip -o -4 addr show | private_addrs /sys/class/net)
  [ "${#private[@]}" -ne 1 ] || CELL_NODE_IP=${private[0]}
fi
export CELL_NODE_IP=${CELL_NODE_IP:-$CELL_INGRESS_IP}

row() { ui '  %s%-13s%s %s\n' "$ui_dim" "$1" "$ui_off" "$2"; }
[ -z "$CELL_DOMAIN" ] || row Domain "$CELL_DOMAIN"
row Address "$CELL_INGRESS_IP"
[ "$CELL_NODE_IP" = "$CELL_INGRESS_IP" ] || row Machines "$CELL_NODE_IP (private network)"
case $CELL_TLS in
  acme) row Certificates "Let's Encrypt ($CELL_ACME_EMAIL)" ;;
  selfsigned) row Certificates "self-signed" ;;
esac
row Log /var/log/cell-install.log
ui '\n'
ui_start /var/log/cell-install.log

if [ "$CELL_TLS" = acme ] && [ -n "$CELL_DOMAIN" ]; then
  step "DNS record"
  # Let's Encrypt asks for each host of the cell: without the wildcard the
  # install would wait on certificates that never come. Another address is
  # fine behind a router that forwards the ports.
  got=$(getent ahostsv4 "dns-check.$CELL_DOMAIN" | awk 'NR == 1 {print $1}') || true
  [ -n "$got" ] || die "*.$CELL_DOMAIN has no DNS record. Add the record *.$CELL_DOMAIN A $CELL_INGRESS_IP at your DNS provider, wait a few minutes and run again."
  # A proxy (Cloudflare) passes only the web ports: only a router that
  # forwards the apps' ports too may be the address apps announce (E-214).
  [ "$got" = "$CELL_INGRESS_IP" ] || [ "$got" = "${CELL_PUBLIC_IP:-}" ] ||
    note "points to $got, not $CELL_INGRESS_IP: fine only if $got forwards ports 80 and 443 here. Is it a router that forwards the apps' ports too? Run again with CELL_PUBLIC_IP=$got"
fi

# The image of this release or commit (E-216). Only main and release tags
# are built by themselves; another commit needs the workflow run by hand.
if [ -n "${OPERATOR_IMAGE:-}" ]; then
  # A tag may name another image later, which a rerun would not roll out.
  [ -n "${OPERATOR_IMAGE_TAR:-}" ] || [[ $OPERATOR_IMAGE == *@sha256:* ]] ||
    die "OPERATOR_IMAGE needs a digest (name@sha256:...), as a pulled tag may change"
else
  [ -z "${OPERATOR_IMAGE_TAR:-}" ] || die "OPERATOR_IMAGE_TAR needs OPERATOR_IMAGE, the name of the image in it"
  if [ -f "$repo/IMAGE" ]; then
    OPERATOR_IMAGE=$(cat "$repo/IMAGE")
  else
    commit=$(git -c safe.directory="$repo" -C "$repo" rev-parse HEAD 2>/dev/null) ||
      die "$repo is neither a release (no IMAGE file) nor a git clone: install with get.sh, or set OPERATOR_IMAGE"
    [ -z "$(git -c safe.directory="$repo" -C "$repo" status --porcelain)" ] ||
      die "the clone has uncommitted changes, which the image of commit ${commit:0:12} does not hold: commit and push them, or set OPERATOR_IMAGE"
    OPERATOR_IMAGE=$PLATFORM_IMAGE:$commit
  fi
fi
export OPERATOR_IMAGE

step "Installer tools"
export DEBIAN_FRONTEND=noninteractive
missing=()
for p in curl git openssl perl python3; do dpkg -s "$p" >/dev/null 2>&1 || missing+=("$p"); done
if [ "${#missing[@]}" -gt 0 ]; then
  progress "installing ${missing[*]}"
  apt-get update -q
  apt-get install -yq "${missing[@]}"
fi
if [ "$(flux version --client 2>/dev/null | awk '{print $2}')" != "v$FLUX_VERSION" ]; then
  progress "downloading the Flux CLI"
  arch=$(dpkg --print-architecture)
  case $arch in
    amd64) flux_sum=$FLUX_SHA256_AMD64 ;;
    arm64) flux_sum=$FLUX_SHA256_ARM64 ;;
    *) die "the Flux CLI has no pinned build for $arch" ;;
  esac
  fetch "https://github.com/fluxcd/flux2/releases/download/v$FLUX_VERSION/flux_${FLUX_VERSION}_linux_$arch.tar.gz" "$flux_sum" |
    tar xz -C /usr/local/bin flux
fi


# An address from the naming service (E-55): registered once, kept in
# /etc/cell/names.env (root only); every run points it at this machine.
names=/etc/cell/names.env
if [ -z "$CELL_DOMAIN" ] && [ ! -f "$names" ]; then
  : "${CELL_NAMES_URL:?CELL_NAME needs CELL_NAMES_URL}" "${CELL_NAMES_KEY:?CELL_NAME needs CELL_NAMES_KEY (a registration key)}"
  [[ $CELL_NAME =~ ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ ]] || die "CELL_NAME: lowercase letters, digits and inner dashes"
  step "Cell address $CELL_NAME from $CELL_NAMES_URL"
  reg=$(curl -fsS -H @<(printf 'Authorization: Bearer %s\n' "$CELL_NAMES_KEY") -H 'Content-Type: application/json' \
    -d "{\"name\":\"$CELL_NAME\",\"address\":\"$CELL_INGRESS_IP\"}" "$CELL_NAMES_URL/v0/cells") || die "the naming service refused the registration"
  mkdir -p /etc/cell
  # The answer becomes a file that later runs source as root: only checked
  # values, quoted.
  (umask 077 && exec python3 -c 'import json, re, shlex, sys
r = json.load(sys.stdin)
r["url"] = sys.argv[1]
want = {"url": r"https://[A-Za-z0-9.:/-]+", "label": r"[a-z0-9-]+", "domain": r"[a-z0-9.-]+", "token": r"[0-9a-f]{64}"}
for k, pattern in want.items():
    if not isinstance(r.get(k), str) or not re.fullmatch(pattern, r[k]):
        sys.exit("the naming service answered an invalid " + k)
    print("CELL_NAMES_" + k.upper() + "=" + shlex.quote(r[k]))' "$CELL_NAMES_URL" <<<"$reg" >"$names.new") ||
    die "could not keep the registration (see the line above)"
  mv "$names.new" "$names" || die "could not keep the registration in $names"
fi
if [ -f "$names" ]; then
  # shellcheck source=/dev/null
  source "$names"
  export CELL_NAMES_URL CELL_NAMES_LABEL CELL_NAMES_TOKEN CELL_DOMAIN=$CELL_NAMES_DOMAIN CELL_TLS=names
  step "Cell address $CELL_DOMAIN"
  curl -fsS -o /dev/null -X PUT -H @<(printf 'Authorization: Bearer %s\n' "$CELL_NAMES_TOKEN") -H 'Content-Type: application/json' \
    -d "{\"address\":\"$CELL_INGRESS_IP\"}" "$CELL_NAMES_URL/v0/cells/$CELL_NAMES_LABEL" || die "the naming service did not take this machine's address"
fi
K3S_VERSION=$K3S_VERSION K3S_INSTALL_SHA256=$K3S_INSTALL_SHA256 K3S_SHA256_AMD64=$K3S_SHA256_AMD64 K3S_SHA256_ARM64=$K3S_SHA256_ARM64 "$here/node.sh"
mkdir -p /etc/cell
for key in "${saved[@]}"; do printf '%s=%s\n' "$key" "${!key:-}"; done >"$settings"
export KUBECONFIG=/etc/rancher/k3s/k3s.yaml
progress "waiting for the machine"
retry kubectl wait node --all --for=condition=Ready --timeout=10s >/dev/null

step "Platform image in the cluster"
images=/var/lib/rancher/k3s/agent/images
if [ -n "${OPERATOR_IMAGE_TAR:-}" ]; then
  # k3s imports archives from its images folder, also while it runs, and
  # shares them with the other machines of the cell (E-42); an image loaded
  # with ctr import alone is not shared.
  mkdir -p "$images"
  cmp -s "$OPERATOR_IMAGE_TAR" "$images/cell-operator.tar" || cp "$OPERATOR_IMAGE_TAR" "$images/cell-operator.tar"
  # containerd lists short names in full (cell-operator:x is
  # docker.io/library/cell-operator:x).
  full=$OPERATOR_IMAGE
  first=${full%%/*}
  if [ "$first" = "$full" ]; then full=docker.io/library/$full
  elif [[ $first != *[.:]* && $first != localhost ]]; then full=docker.io/$full; fi
  has_image() { k3s ctr -n k8s.io images ls -q | grep -qxF "$full"; }
  retry has_image
else
  # An archive of the image an earlier release built here (E-42) would be
  # imported, and pinned, again at every start of k3s.
  rm -f "$images/cell-operator.tar" /var/lib/cell/cell-operator.tar
  # Here already (a rerun, going back to the release before): no registry
  # needed. Else the workflow builds a new commit of main in a few minutes:
  # wait for it, 30 minutes at most, the pulls included.
  if ! k3s crictl inspecti "$OPERATOR_IMAGE" >/dev/null 2>&1; then
    progress "pulling ${OPERATOR_IMAGE%@*}"
    pull_until=$((SECONDS + 1800))
    # crictl ends with 1 on Ctrl-C: the trap makes it a stop, no new attempt.
    trap 'exit 130' INT
    until k3s crictl pull --pull-timeout "$((pull_until - SECONDS))s" "$OPERATOR_IMAGE" >/dev/null; do
      # A last attempt gets 30 s at least (0 s would mean no limit).
      [ "$((pull_until - SECONDS))" -gt 60 ] ||
        die "could not pull $OPERATOR_IMAGE for 30 minutes. Is the commit pushed, and did the workflow platform-image build it (the repository's Actions on GitHub)?"
      sleep 30
    done
    trap - INT
  fi
fi

# The ingress takes the cell's address, which node.sh checked.
CELL_JOIN_SERVER=$CELL_NODE_IP "$here/bootstrap.sh"
# k3s pins the images it imports, so the kubelet never removes the platform
# images of earlier releases (E-104); pulled ones it removes once unused.
# Only now: until the bootstrap rolled out this one, the pods of the release
# before ran on theirs.
if [ -n "${OPERATOR_IMAGE_TAR:-}" ]; then
  k3s crictl images --no-trunc | old_images "${full%:*}" "${full##*:}" | xargs -r k3s crictl rmi >/dev/null
elif [[ $OPERATOR_IMAGE != registry.cell.internal/cell-operator:* ]]; then
  # Images an earlier release built and imported here, and Docker's copies.
  k3s crictl images --no-trunc | awk '$1 == "registry.cell.internal/cell-operator" {print $3}' | sort -u | xargs -r k3s crictl rmi >/dev/null
  if command -v docker >/dev/null && docker info >/dev/null 2>&1; then
    docker images --format '{{.Repository}}:{{.Tag}}' registry.cell.internal/cell-operator | awk '!/:<none>$/' | xargs -r docker rmi >/dev/null
  fi
fi
step_end

ui '\n  %s%s✓ Cell ready%s %sin %s%s\n\n' "$ui_bold" "$ui_ok" "$ui_off" "$ui_dim" "$(duration $(($(date +%s) - start)))" "$ui_off"
ui '  %-11s %s\n' Console "https://console.$CELL_DOMAIN"
# Each password is shown once, after the first run that completes with it.
[ -f /etc/cell/login-shown ] || ui '  %-11s %s\n' User akadmin
show_once /etc/cell/login-shown Password cell-system identity AUTHENTIK_BOOTSTRAP_PASSWORD \
  "Shown only now. Change it after the first login." ||
  die "could not read the first login password (Secret cell-system/identity)"
target=$(secret_value cell-system backup-target rclone.conf) || die "could not read the backup target (Secret cell-system/backup-target)"
if [ -n "$target" ]; then
  ui '  %-11s %s\n' Backups "on, to $(secret_value cell-system backup-target root)"
else
  ui '  %-11s %s\n' Backups "${ui_err}not set up yet${ui_off}: add a target in the console under Backups"
fi
show_once /etc/cell/backup-shown "Backup key" cell-system backup-target password \
  "Shown only now. Keep it outside the cell: a restore into a new cell needs it." ||
  die "could not read the backup key (Secret cell-system/backup-target)"
# The machines that joined get this update's node.sh, one after the other
# (E-213); the same script as the join command's (deploy/deploy.go). Only
# now, once the release passed all its checks: an update that goes back to
# the release before leaves them as they were, so their k3s is never newer
# than the server's and their watchdog (E-212) never runs under an operator
# that does not mail what it did. Not waited for: a machine that is away
# must not stop the update; the health checks report it.
step "Machines"
BASE_DIR=$here/base
node_script() { cat "$here/versions.env" "$here/ui.sh" "$here/node.sh"; }
NODE_SCRIPT_CHECKSUM=$(node_script | sha256sum | cut -d' ' -f1)
export NODE_SCRIPT_CHECKSUM BUSYBOX_VERSION NODE_SCRIPT_RUN=yes
{ kubectl -n cell-system create configmap "cell-node-$NODE_SCRIPT_CHECKSUM" --from-file=node.sh=<(node_script) --dry-run=client -o yaml
  echo 'immutable: true'; } | kubectl apply --server-side -f - >/dev/null
# A new DaemonSet starts on all machines at once, and Kubernetes replaces
# pods that are not ready all at once too. So it starts with pods that
# only wait, and runs the script only once all of them are ready; until
# then the health checks report the machine and the next update tries
# again.
run=$(kubectl -n cell-system get ds cell-node --ignore-not-found -o jsonpath='{.metadata.annotations.cell\.internal/node-script-run}')
if [ "$run" != yes ]; then
  NODE_SCRIPT_RUN=no apply node-update.yaml
  kubectl -n cell-system rollout status ds/cell-node --timeout=2m >/dev/null ||
    { NODE_SCRIPT_RUN=no; note "a machine is not ready: the machines get node.sh with the next update"; }
fi
apply node-update.yaml
# From here on the machines take this release: nothing may fail the update
# and send the server back. The scripts the DaemonSet's revisions name
# stay: pods that wait for their turn start with them.
{ revisions=$(kubectl -n cell-system get controllerrevisions -l app.kubernetes.io/name=cell-node -o yaml) &&
  kubectl -n cell-system get configmap -o name | sed 's,^configmap/,,' |
  awk 'NR == FNR { used[$0]; next } /^cell-node-/ && !($0 in used)' \
    <(echo "cell-node-$NODE_SCRIPT_CHECKSUM"; grep -o 'cell-node-[0-9a-f]\{64\}' <<<"$revisions") - |
    xargs -r kubectl -n cell-system delete configmap >/dev/null; } ||
  note "could not remove the scripts of earlier releases: the next update tries again"
# The machine's watchdog (node.sh) only with a release that passed all its
# checks: under the release an update goes back to, nobody mails what it did
# (E-212).
systemctl enable --now -q cell-watchdog.timer || note "could not turn on the watchdog: the next update tries again"
step_end
ui '\n'
