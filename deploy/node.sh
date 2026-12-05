#!/usr/bin/env bash
# Prepares an Ubuntu LTS machine and starts k3s on it: as the cell's server
# (install.sh) or as one more machine of a cell (the join command from the
# console, which the API builds from this file, E-44). Run as root.
# Idempotent: a second run with the same settings changes nothing.
#
#   K3S_VERSION        k3s release (versions.env)
#   K3S_INSTALL_SHA256, K3S_SHA256_AMD64, K3S_SHA256_ARM64
#                      its pinned install script and binaries (versions.env)
#   CELL_STORAGE       longhorn (default) | local-path
#   CELL_NODE_IP       address of this machine in the network of the cell's
#                      machines, one of its own (default: the source address
#                      of the route to the server, on the server the default
#                      route). Machines talk only there (E-57).
#   CELL_INGRESS_IP    on the server: the cell's address, where it takes 80,
#                      443, 3478 and udp/41478 (default: CELL_NODE_IP, E-53)
#   CELL_JOIN_SERVER   the server's address; set, this machine joins as agent
#   CELL_JOIN_TOKEN    join token (k3s secure format), with CELL_JOIN_SERVER
#
# Without them on a machine that joined, it updates that machine with the
# settings of its join: the platform runs it there on every update (E-213).
set -euo pipefail
# The join script carries ui.sh in front of this file.
# shellcheck source=ui.sh
declare -F step >/dev/null || source "$(dirname "${BASH_SOURCE[0]}")/ui.sh"
[ "$(id -u)" -eq 0 ] || die "run as root (sudo)"
# The machine's watchdog leaves k3s alone while this runs (watchdog_run).
echo $$ >/run/cell-node.updating
: "${K3S_VERSION:?K3S_VERSION must be set}" "${K3S_INSTALL_SHA256:?K3S_INSTALL_SHA256 must be set}" \
  "${K3S_SHA256_AMD64:?K3S_SHA256_AMD64 must be set}" "${K3S_SHA256_ARM64:?K3S_SHA256_ARM64 must be set}"
CELL_STORAGE=${CELL_STORAGE:-longhorn}
# join_settings <env file> <config> prints the server, key and address a
# machine joined with: k3s keeps the first two in its service's environment
# (its install script writes them again from what it gets), node.sh wrote the
# address. A new address would move the machine in the cell's network.
join_settings() {
  local K3S_URL='' K3S_TOKEN='' server
  # shellcheck source=/dev/null
  . "$1"
  [ -n "$K3S_URL" ] && [ -n "$K3S_TOKEN" ] || return 1
  server=${K3S_URL#https://}
  printf '%s %s %s\n' "${server%:*}" "$K3S_TOKEN" "$(awk '$1 == "node-ip:" {print $2}' "$2" 2>/dev/null)"
}
role=server joining=""
if [ -n "${CELL_JOIN_SERVER:-}" ]; then
  : "${CELL_JOIN_TOKEN:?CELL_JOIN_TOKEN must be set to join}"
  role=agent joining=1
elif [ -f /etc/systemd/system/k3s-agent.service.env ]; then
  settings=$(join_settings /etc/systemd/system/k3s-agent.service.env /etc/rancher/k3s/config.yaml) ||
    die "this machine joined, but k3s-agent.service.env lacks K3S_URL or K3S_TOKEN"
  read -r CELL_JOIN_SERVER CELL_JOIN_TOKEN joined_ip <<<"$settings"
  CELL_NODE_IP=${CELL_NODE_IP:-$joined_ip}
  role=agent
fi
CELL_NODE_IP=${CELL_NODE_IP:-$(ip -4 route get "${CELL_JOIN_SERVER:-1.1.1.1}" | awk '{for (i = 1; i < NF; i++) if ($i == "src") print $(i + 1)}')}
[ -n "$CELL_NODE_IP" ] || die "found no address of this machine: set CELL_NODE_IP=<address>"
CELL_INGRESS_IP=${CELL_INGRESS_IP:-$CELL_NODE_IP}
# node_iface prints the interface that holds an address (ip -o -4 addr on
# stdin). Flannel takes the default route's interface unless told, so
# WireGuard would leave through the public one (E-57).
node_iface() { awk -v ip="$1" '{split($4, a, "/"); if (a[1] == ip) {print $2; exit}}'; }
iface=$(ip -o -4 addr show | node_iface "$CELL_NODE_IP")
[ -n "$iface" ] || die "$CELL_NODE_IP is not an address of this machine (CELL_NODE_IP)"

# Joining: this script is all that runs, so it keeps its own log.
if [ -n "$joining" ] && [ -z "${CELL_UI_LOG:-}" ]; then
  ui '\n  %sJoining this machine to the cell%s %s%s%s\n\n' "$ui_bold" "$ui_off" "$ui_dim" "$K3S_VERSION" "$ui_off"
  ui_start /var/log/cell-install.log
  joined=1
fi

# Preflight on a first install or first join (E-354): what the machine has
# against what the cell needs, said up front instead of a failure deep in
# k3s or Longhorn. Total memory, not free: a running cell uses its own.
# The limits sit a little under the sizes the docs name, as a "6 GB" machine
# reports less than 6 GiB. Updates skip it: k3s is installed by then.
# os_untested prints the name of an OS (os-release on stdin) that is not
# tested; mem_short and disk_short print what a machine has (meminfo, or
# df -Pk, on stdin) when it is under the given MiB or GB.
os_untested() {
  local ID='' VERSION_ID='' PRETTY_NAME=''
  # shellcheck source=/dev/null
  . /dev/stdin
  case "$ID $VERSION_ID" in "ubuntu 24.04" | "ubuntu 26.04") ;; *) printf '%s' "${PRETTY_NAME:-unknown}" ;; esac
}
mem_short() { awk -v min="$1" '$1 == "MemTotal:" && $2 / 1024 < min {printf "%d MiB", $2 / 1024}'; }
disk_short() { awk -v min="$1" 'END {if ($4 / 1048576 < min) printf "%.0f GB", $4 / 1048576}'; }
if [ ! -e /etc/systemd/system/k3s.service ] && [ ! -e /etc/systemd/system/k3s-agent.service ]; then
  step "Checking the machine"
  if [ -n "$joining" ]; then min_mem=1800 min_disk=15 min_text="2 GB of memory and 15 GB of free disk"
  else min_mem=5500 min_disk=30 min_text="6 GB of memory (8 recommended) and 30 GB of free disk (80 recommended)"; fi
  for tool in apt-get dpkg systemctl; do
    command -v "$tool" >/dev/null && continue
    die "this machine has no $tool: the cell runs on Ubuntu 24.04 LTS (also tested: 26.04) or Debian. Create the machine again with Ubuntu 24.04"
  done
  [ -d /run/systemd/system ] || die "this machine does not run systemd: create it again with Ubuntu 24.04 LTS"
  untested=$(os_untested </etc/os-release)
  [ -z "$untested" ] || note "$untested is not tested: Ubuntu 24.04 LTS and 26.04 are. It should work on Ubuntu 22.04 and Debian 12 or 13; if the install fails, create the machine with Ubuntu 24.04"
  found=$(mem_short "$min_mem" </proc/meminfo)
  [ -z "$found" ] || die "this machine has $found of memory, the cell needs $min_text. Choose a bigger machine at the hoster, or add memory"
  found=$(df -Pk /var/lib | disk_short "$min_disk")
  [ -z "$found" ] || die "this machine has $found free on its disk, the cell needs $min_text. Choose a machine with a bigger disk, or free space"
fi

step "System packages"
export DEBIAN_FRONTEND=noninteractive
packages=(curl nftables)
[ "$CELL_STORAGE" = longhorn ] && packages+=(open-iscsi nfs-common)
missing=()
for p in "${packages[@]}"; do dpkg -s "$p" >/dev/null 2>&1 || missing+=("$p"); done
if [ "${#missing[@]}" -gt 0 ]; then
  progress "installing ${missing[*]}"
  apt-get update -q
  apt-get install -yq "${missing[@]}"
fi
# nfs-common pulls in rpcbind, which answers on port 111 from the internet.
# Longhorn mounts NFSv4 only, which needs no rpcbind: the cell runs no
# service it does not use.
! dpkg -s rpcbind >/dev/null 2>&1 || systemctl -q mask --now rpcbind.socket rpcbind.service
if [ "$CELL_STORAGE" = longhorn ]; then
  # Longhorn needs iSCSI; multipathd must not grab its block devices.
  systemctl enable --now iscsid >/dev/null 2>&1
  # A session whose instance manager died tries to reconnect forever by
  # default, and nothing can log it out meanwhile: its volume never attaches
  # on this machine again. iscsid gives up within about 20 minutes (E-242);
  # it reads the limit of running sessions when it starts, and its restart
  # keeps them.
  if ! grep -qx 'node.session.reopen_max = 150' /etc/iscsi/iscsid.conf; then
    sed -i '/^node\.session\.reopen_max/d' /etc/iscsi/iscsid.conf
    echo 'node.session.reopen_max = 150' >>/etc/iscsi/iscsid.conf
    ! iscsiadm -m node >/dev/null 2>&1 || iscsiadm -m node -o update -n node.session.reopen_max -v 150
    systemctl restart iscsid
  fi
  echo iscsi_tcp >/etc/modules-load.d/cell-longhorn.conf
  modprobe iscsi_tcp
  if systemctl is-active -q multipathd && ! grep -q 'cell: longhorn' /etc/multipath.conf 2>/dev/null; then
    printf '# cell: longhorn\nblacklist {\n  devnode "^sd[a-z0-9]+"\n}\n' >>/etc/multipath.conf
    systemctl restart multipathd
  fi
fi

# The cell's ports must be free on its address: never take them over.
# ports_taken prints the listeners (ss -Hl output on stdin) that hold one of
# the ports (a regex, default 80|443) on the address, on all addresses, or
# as an IPv4-mapped IPv6 address.
ports_taken() {
  sed -E 's/\[::ffff:([0-9.]+)\]/\1/' | awk -v ip="$1" -v ports="${2:-80|443}" '$4 ~ "^(" ip "|0\\.0\\.0\\.0|\\*|\\[::\\]):(" ports ")$" {print $4}' |
    sort -u | awk '{printf "%s%s", sep, $0; sep = " "}'
}
# taken_ports prints what holds the cell's ports on an address, nothing if
# they are free: 80/443 for the ingress, 3478 (tcp and udp) for the TURN
# server, udp/41478 for the mesh relay (E-252). The cell's own TURN server
# listens on the machine itself: on a rerun it is no other program.
taken_ports() {
  local tcp udp
  tcp=$(ss -Hltnp '( sport = :80 or sport = :443 or sport = :3478 )' | { grep -v '"turnserver"' || true; } | ports_taken "$1" '80|443|3478') || return
  udp=$(ss -Hlunp '( sport = :3478 or sport = :41478 )' | { grep -v '"turnserver"' || true; } | ports_taken "$1" '3478|41478') || return
  printf '%s' "$tcp${udp:+ udp $udp}"
}
if [ "$role" = server ]; then
  busy=$(taken_ports "$CELL_INGRESS_IP") || die "could not check ports 80, 443, 3478 and 41478 on $CELL_INGRESS_IP (ss failed)"
  [ -z "$busy" ] || die "ports 80/443 (tcp), 3478 (tcp, udp) or 41478 (udp) on $CELL_INGRESS_IP are taken by another program ($busy). Stop it, or give the cell an address of its own: CELL_INGRESS_IP=<address>"
fi

step "Kubernetes (k3s ${K3S_VERSION%%+*})"
# The machines talk on their node addresses only, in one network (E-57):
# pod traffic through WireGuard, images between machines through the embedded mirror, the
# platform's own under registry.cell.internal (E-42), the apps the cell builds
# under apps.cell.internal (E-188).
mkdir -p /etc/rancher/k3s
config=/etc/rancher/k3s/config.yaml
if [ "$role" = server ]; then
  # No ServiceLB: it takes 80 and 443 on every address of every machine;
  # the ingress takes them on CELL_INGRESS_IP alone (E-53). No metrics
  # server: it dials every machine's kubelet; the collectors of E-87 send.
  want=$(printf 'write-kubeconfig-mode: "600"\nnode-ip: %s\nflannel-iface: %s\nflannel-backend: wireguard-native\nembedded-registry: true\ndisable:\n  - servicelb\n  - metrics-server\n' "$CELL_NODE_IP" "$iface")
else
  want=$(printf 'node-ip: %s\nflannel-iface: %s\n' "$CELL_NODE_IP" "$iface")
fi
changed=0
if [ "$(cat "$config" 2>/dev/null)" != "$want" ]; then
  printf '%s\n' "$want" >"$config"
  changed=1
fi
# Ubuntu 26.04 restricts unconfined processes: k3s' runc then stacks the
# containers' AppArmor profile onto "unconfined", and containerd's profile
# denies the signals between a container's own processes (containerd#14485,
# E-83). The apparmor package gives /usr/sbin/runc a named profile against
# this; the same profile covers k3s' runc here, and the package's file is set
# aside so the two do not compete for the name.
# name_k3s_runc <dir> does that in the AppArmor directory dir. It loads the
# profile on every run: a load that failed is tried again.
name_k3s_runc() {
  local profile
  profile=$(sed 's#^profile runc /usr/{bin,sbin}/runc #profile runc /{usr/{bin,sbin},var/lib/rancher/k3s/data/*/bin}/runc #' "$1/runc")
  grep -q '^profile runc /{usr/{bin,sbin},var/lib/rancher/k3s/data/\*/bin}/runc ' <<<"$profile" ||
    die "$1/runc has an unknown form; containers on this machine would not get signals (containerd#14485)"
  [ "$(cat "$1/cell-runc" 2>/dev/null)" = "$profile" ] || printf '%s\n' "$profile" >"$1/cell-runc"
  mkdir -p "$1/disable"
  ln -sfn "$1/runc" "$1/disable/runc"
  apparmor_parser -r "$1/cell-runc"
}
if [ "$(sysctl -n kernel.apparmor_restrict_unprivileged_unconfined 2>/dev/null)" = 1 ] && [ -f /etc/apparmor.d/runc ]; then
  name_k3s_runc /etc/apparmor.d
fi
# The machines share the images of these registries (Spegel, E-42); ghcr.io
# holds the platform image (E-216). Apps the cell builds come from its own
# registry at a fixed address (deploy/base/build.yaml, A-28), in plain HTTP
# inside the cell.
mirrors=$(printf 'mirrors:\n  ghcr.io:\n  registry.cell.internal:\n  apps.cell.internal:\n    endpoint:\n      - http://10.43.0.50:5000\n')
if [ "$(cat /etc/rancher/k3s/registries.yaml 2>/dev/null)" != "$mirrors" ]; then
  printf '%s\n' "$mirrors" >/etc/rancher/k3s/registries.yaml
  changed=1
fi
# The kubelet keeps unused images until 85 % disk use, Longhorn stops at 75 %
# (25 % free) and faults volumes: images go earlier, and after a week unused
# (E-104). The age has no flag, so a drop-in, merged after k3s' own.
kubelet_images() { printf 'apiVersion: kubelet.config.k8s.io/v1beta1\nkind: KubeletConfiguration\nimageGCHighThresholdPercent: 65\nimageGCLowThresholdPercent: 55\nimageMaximumGCAge: 168h\n'; }
dropin=/var/lib/rancher/k3s/agent/etc/kubelet.conf.d/50-cell-images.conf
if [ "$(cat "$dropin" 2>/dev/null)" != "$(kubelet_images)" ]; then
  mkdir -p "${dropin%/*}"
  kubelet_images >"$dropin"
  changed=1
fi
# install_k3s <role> <dir> puts the pinned k3s binary into dir and runs
# k3s' pinned install script, which then only sets up the service (E-65).
# Both are downloaded and checked first: a failed download leaves the k3s
# in dir as it was, so a rerun tries again. The script sees the new binary
# as unchanged, so it is told to restart.
install_k3s() {
  local file sum script
  case $(uname -m) in
    x86_64) file=k3s sum=$K3S_SHA256_AMD64 ;;
    aarch64) file=k3s-arm64 sum=$K3S_SHA256_ARM64 ;;
    *) die "k3s has no pinned build for $(uname -m)" ;;
  esac
  script=$(fetch "https://raw.githubusercontent.com/k3s-io/k3s/$K3S_VERSION/install.sh" "$K3S_INSTALL_SHA256") || return
  fetch "https://github.com/k3s-io/k3s/releases/download/${K3S_VERSION/+/%2B}/$file" "$sum" >"$2/k3s.new" || return
  chmod 755 "$2/k3s.new"
  mv -f "$2/k3s.new" "$2/k3s"
  INSTALL_K3S_BIN_DIR=$2 INSTALL_K3S_SKIP_DOWNLOAD=binary INSTALL_K3S_FORCE_RESTART=true sh -s - "$1" <<<"$script"
}
service=k3s
[ "$role" = agent ] && service=k3s-agent
if [ "$(k3s --version 2>/dev/null | awk 'NR==1{print $3}')" != "$K3S_VERSION" ] || ! systemctl is-enabled -q "$service" 2>/dev/null; then
  progress "downloading and starting k3s"
  [ "$role" = server ] || export K3S_URL="https://$CELL_JOIN_SERVER:6443" K3S_TOKEN="$CELL_JOIN_TOKEN"
  install_k3s "$role" /usr/local/bin
elif [ "$changed" = 1 ]; then
  systemctl restart "$service"
fi

# The machine's watchdog (E-212): cell-watchdog.timer runs watchdog_run
# every minute, from 10 minutes after a boot on. It checks that k3s runs,
# the kubelet answers and the container runtime answers in time, and the
# mark the operator sets on the Node when the cell's health checks find pods
# there that do not stop (a runtime that lost track of its containers, which
# answers all the same): "<began> <checked>", renewed with every check, so a
# mark older than 5 minutes is no longer the operator's. It heals in steps: restart k3s; if that did not
# heal within 10 minutes, reboot. node.sh writes the watchdog from these
# functions; lib_test.sh tests watchdog_next.
#
# watchdog_next <now> <failures> <restarted> prints what the watchdog does
# about a problem <failures> checks in a row found: wait, restart, reboot, or
# stop when it rebooted within the hour or 3 times within the day (the reboot
# times, one per line, on stdin; one it cannot read stops it).
# <restarted> is when it restarted k3s for the problem, 0 before.
watchdog_next() {
  local counts
  if [ "$2" -lt 3 ]; then
    echo wait
  elif [ "$3" = 0 ]; then
    echo restart
  elif [ $(($1 - $3)) -lt 600 ]; then
    echo wait
  else
    counts=$(awk -v now="$1" 'now - $1 < 3600 {h++} now - $1 < 86400 {d++} END {print h + 0, d + 0}') || counts=
    case $counts in
      "0 0" | "0 1" | "0 2") echo reboot ;;
      *) echo stop ;;
    esac
  fi
}
# watchdog_kubectl reaches the API as this machine's kubelet: it reads and
# annotates its own Node, nothing else. On a machine that joined it goes to
# the server of watchdog_run directly: the kubelet's own address is a proxy
# of k3s-agent, gone while k3s-agent is.
watchdog_kubectl() { timeout 30 k3s kubectl --kubeconfig /var/lib/rancher/k3s/agent/kubelet.kubeconfig ${server:+--server "$server"} --request-timeout=20s "$@"; }
# watchdog_run <k3s service> [server] checks once and takes the next step.
# On a machine that joined, server is the k3s server's address: while it
# does not answer, a restart here cannot bring k3s back, and the server's
# machine heals itself. What it did (a reboot, or a stop at its limit) it
# leaves on its Node for the operator to mail (E-212). WATCHDOG_ROOT moves
# its files for lib_test.sh.
watchdog_run() {
  local service=$1 server=${2:-} root=${WATCHDOG_ROOT:-}
  local state=$root/var/lib/cell/watchdog run=$root/run/cell-watchdog
  local now node problem='' mark='' began checked failures restarted
  # node.sh restarts k3s itself while it runs; one that hangs for 15
  # minutes counts as over.
  if [ -n "$(find "$root/run/cell-node.updating" -mmin -15 2>/dev/null)" ] && kill -0 "$(cat "$root/run/cell-node.updating")" 2>/dev/null; then
    return 0
  fi
  mkdir -p "$state" "$run"
  now=$(date +%s)
  node=$(hostname | tr '[:upper:]' '[:lower:]')
  # Its reports wait in line until the operator mailed them, one at a time.
  if [ -s "$state/reports" ] && [ "$(watchdog_kubectl get node "$node" -o jsonpath='{.metadata.annotations.cell\.internal/watchdog-mailed}')" = "$(head -n 1 "$state/reports")" ]; then
    tail -n +2 "$state/reports" >"$state/reports.new" && mv "$state/reports.new" "$state/reports"
  fi
  [ ! -s "$state/reports" ] || watchdog_kubectl annotate --overwrite node "$node" "cell.internal/watchdog=$(head -n 1 "$state/reports")" >/dev/null
  # k3s a person turned off stays off.
  systemctl is-enabled -q "$service" || return 0
  # A joined machine waits for the server's API: k3s-agent needs it ready
  # to start, so a restart gets its 10 minutes from when the API is back.
  if [ -n "$server" ]; then
    if ! watchdog_kubectl get --raw /readyz >/dev/null 2>&1; then
      touch "$run/waited"
      return 0
    fi
    if [ -e "$run/waited" ]; then
      rm "$run/waited"
      [ ! -e "$run/restarted" ] || echo "$now" >"$run/restarted"
    fi
  fi
  if ! systemctl is-active -q "$service"; then
    problem="$service does not run"
  elif ! curl -fsS --max-time 10 -o /dev/null http://127.0.0.1:10248/healthz; then
    problem="the kubelet does not answer"
  elif ! timeout 30 k3s crictl --timeout 20s ps -q >/dev/null; then
    problem="the container runtime does not answer"
  elif [ -z "$server" ] && ! watchdog_kubectl get --raw /livez >/dev/null 2>&1; then
    # The server's own API; a joined machine leaves it to the server's
    # watchdog.
    problem="the API does not answer"
  else
    # Without the API it cannot tell: it keeps what it counted.
    mark=$(watchdog_kubectl get node "$node" -o jsonpath='{.metadata.annotations.cell\.internal/heal}') || return 0
    read -r began checked _ <<<"$mark"
    mark=''
    if [[ $began =~ ^[1-9][0-9]*$ && $checked =~ ^[1-9][0-9]*$ ]] && [ $((now - checked)) -lt 300 ] &&
      [ "$began" != "$(cat "$state/healed" 2>/dev/null)" ]; then
      problem="pods on it do not stop" mark=$began
    fi
  fi
  if [ -z "$problem" ]; then
    rm -f "$run/failures" "$run/restarted" "$run/stopped" "$run/mark"
    return 0
  fi
  # Stopped at its limits, it leaves the machine to a person until a check
  # passes.
  [ ! -e "$run/stopped" ] || return 0
  # A k3s that the restart for a mark took down hides the mark.
  if [ -n "$mark" ]; then echo "$mark" >"$run/mark"; else mark=$(cat "$run/mark" 2>/dev/null) || mark=; fi
  failures=$(($(cat "$run/failures" 2>/dev/null || echo 0) + 1))
  # The operator's checks saw it for 10 minutes already.
  [ -z "$mark" ] || [ "$failures" -ge 3 ] || failures=3
  echo "$failures" >"$run/failures"
  restarted=$(cat "$run/restarted" 2>/dev/null || echo 0)
  [ -e "$state/reboots" ] || : >"$state/reboots"
  case $(watchdog_next "$now" "$failures" "$restarted" <"$state/reboots") in
    restart)
      echo "$problem: restarting $service"
      echo "$now" >"$run/restarted"
      systemctl --no-block restart "$service"
      ;;
    reboot)
      # Without the record of this reboot, no reboot.
      { awk -v now="$now" 'now - $1 < 86400' "$state/reboots" && echo "$now"; } >"$state/reboots.new" &&
        mv "$state/reboots.new" "$state/reboots" && sync || return
      echo "$mark" >"$state/healed"
      echo "$now reboot $problem" >>"$state/reports"
      sync
      echo "$problem: restarting $service did not heal it, rebooting"
      # A shutdown that hangs: systemd forces the reboot after 30 minutes.
      systemctl reboot
      ;;
    stop)
      touch "$run/stopped"
      echo "$now stop $problem" >>"$state/reports"
      echo "$problem: no reboot, the machine rebooted within the hour or 3 times today"
      ;;
  esac
}
# watchdog_script prints the watchdog's program.
watchdog_script() {
  printf '#!/usr/bin/env bash\n# The machine'"'"'s watchdog (E-212), written by node.sh.\nset -uo pipefail\n'
  declare -f watchdog_next watchdog_kubectl watchdog_run
  printf 'watchdog_run "$@"\n'
}
step "Machine watchdog"
watch_args=$service
[ "$role" = server ] || watch_args="$service https://$CELL_JOIN_SERVER:6443"
reload=0
# put <file> <content> writes the file when its content changed.
put() { [ "$(cat "$1" 2>/dev/null)" = "$2" ] || { printf '%s\n' "$2" >"$1" && reload=1; }; }
put /usr/local/sbin/cell-watchdog "$(watchdog_script)"
chmod 755 /usr/local/sbin/cell-watchdog
put /etc/systemd/system/cell-watchdog.service "$(printf '[Unit]\nDescription=Machine watchdog of the cell\n\n[Service]\nType=oneshot\nTimeoutStartSec=5min\nEnvironment=HOME=/root\nExecStart=/usr/local/sbin/cell-watchdog %s\n' "$watch_args")"
put /etc/systemd/system/cell-watchdog.timer "$(printf '[Unit]\nDescription=Machine watchdog of the cell, every minute\n\n[Timer]\nOnBootSec=10min\nOnUnitActiveSec=1min\nAccuracySec=5s\n\n[Install]\nWantedBy=timers.target\n')"
# The TURN relay (E-252) sends from its ports on the cell's address. To any
# address of the machine it reaches only another relay port, never a service
# of the machine that the provider's firewall keeps from the internet (E-257). Apps'
# ports pass: kube-proxy rewrites them to their pods before this hook.
if [ "$role" = server ]; then
  fam=ip
  [[ $CELL_INGRESS_IP != *:* ]] || fam=ip6
  mkdir -p /etc/cell
  put /etc/cell/relay-guard.nft "$(printf 'table inet cell_relay\ndelete table inet cell_relay\ntable inet cell_relay {\n  chain input {\n    type filter hook input priority filter; policy accept;\n    %s saddr %s udp sport 49152-49407 fib daddr type local udp dport != 49152-49407 drop\n  }\n}' "$fam" "$CELL_INGRESS_IP")"
  put /etc/systemd/system/cell-relay-guard.service "$(printf '[Unit]\nDescription=Keeps the TURN relay of the cell off the machine'"'"'s own services\n\n[Service]\nType=oneshot\nRemainAfterExit=yes\nExecStart=/usr/sbin/nft -f /etc/cell/relay-guard.nft\n\n[Install]\nWantedBy=multi-user.target\n')"
  nft -f /etc/cell/relay-guard.nft
fi
[ "$reload" = 0 ] || systemctl daemon-reload
[ "$role" != server ] || systemctl enable -q cell-relay-guard.service
# On the server install.sh turns it on once the release passed its checks:
# the release an update goes back to would keep it.
[ "$role" = server ] || systemctl enable --now -q cell-watchdog.timer
rm -f /run/cell-node.updating
if [ "${joined:-}" = 1 ]; then
  step_end
  ui '\n  %s%s✓ Joined%s The machine shows up in the console under Machines in a few minutes.\n\n' "$ui_bold" "$ui_ok" "$ui_off"
fi
