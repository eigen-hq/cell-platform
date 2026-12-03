#!/usr/bin/env bash
# Installs the cell base services into the cluster of the current kubeconfig.
# Idempotent: a second run changes nothing. Shared by the local cell
# (local-up.sh) and the VM installer (install.sh).
#
# Configuration (environment):
#   CELL_DOMAIN        apps live under <subdomain>.CELL_DOMAIN (required)
#   CELL_TLS           selfsigned (default) | acme
#   CELL_ACME_EMAIL    required for acme
#   CELL_ACME_SERVER   default: Let's Encrypt production
#   CELL_INGRESS_IP    the only address the ingress takes 80/443 on (E-53;
#                      default 127.0.0.1: the local cell, where k3d forwards)
#   CELL_STORAGE       local-path (default) | longhorn
#   CELL_JOIN_SERVER   address more machines join the cell on (optional; without
#                      it, the cell takes no more machines, as the local one)
#   OPERATOR_IMAGE     operator and API image, already present on the node (required)
#   BRIDGE_IMAGE       loopback bridge image, needed for *.localhost cells
#   Backup target (optional; the console sets every kind, E-121):
#   CELL_BACKUP_S3_ENDPOINT, CELL_BACKUP_S3_BUCKET, CELL_BACKUP_S3_ACCESS_KEY,
#   CELL_BACKUP_S3_SECRET_KEY (CELL_BACKUP_S3_REGION optional)
#                      an S3 bucket, over https; plain http only with
#                      CELL_BACKUP_S3_PRIVATE_NETWORK=true and an IP address
#                      of a private network as the endpoint's host (E-68)
#   CELL_BACKUP_PASSWORD  encrypts the backups (default: the stored one, else
#                      a new one); keep it outside the cell, a restore into a
#                      new cell needs it
#   CELL_BACKUP_PREFIX path in the target (default: CELL_DOMAIN)
#   CELL_TLS=names     certificates through the naming service (E-55), with
#   CELL_NAMES_URL, CELL_NAMES_LABEL, CELL_NAMES_TOKEN  from the cell's
#                      registration (install.sh does it, CELL_NAME)
#   CELL_DNS01_RESOLVERS  resolvers for the DNS-01 check (default 1.1.1.1:53,9.9.9.9:53)
#   CELL_NAMES_ZONE, CELL_NAMES_DNS_TOKEN
#                      run the naming service in this cell for a zone in the
#                      Hetzner Cloud DNS (only the cell that serves others)
#   CELL_LLM_API_KEY   the customer's Anthropic key for the model gateway
#                      (optional; an admin can set a provider in the console,
#                      and without one agent tasks wait). Set, it replaces the
#                      provider on every run; unset, the provider stays.
#   CELL_AGENT_MODEL   the Anthropic model (default: claude-opus-5-5)
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=versions.env
source "$here/versions.env"

: "${CELL_DOMAIN:?CELL_DOMAIN must be set}"
: "${OPERATOR_IMAGE:?OPERATOR_IMAGE must be set}"
export BRIDGE_IMAGE=${BRIDGE_IMAGE:-}
case $CELL_DOMAIN in *.localhost | localhost) [ -n "$BRIDGE_IMAGE" ] || die "BRIDGE_IMAGE must be set for *.localhost cells" ;; esac
export CELL_JOIN_SERVER=${CELL_JOIN_SERVER:-}
export CELL_DOMAIN AUTHENTIK_CHART_VERSION LONGHORN_VERSION OPERATOR_IMAGE RESTIC_VERSION BARMAN_PLUGIN_VERSION RCLONE_VERSION AGENTGATEWAY_VERSION POSTGRES_VERSION AUTHENTIK_DIGEST STALWART_VERSION MAIL_IMAGE VICTORIAMETRICS_VERSION VALKEY_VERSION SPEECH_VERSION TTS_VERSION ZOT_VERSION BUILDKIT_VERSION RAILPACK_VERSION LLAMA_CPP_VERSION
export CELL_TLS=${CELL_TLS:-selfsigned}
export CELL_ACME_EMAIL=${CELL_ACME_EMAIL:-}
export CELL_ACME_SERVER=${CELL_ACME_SERVER:-https://acme-v02.api.letsencrypt.org/directory}
export CELL_INGRESS_IP=${CELL_INGRESS_IP:-127.0.0.1}
CELL_STORAGE=${CELL_STORAGE:-local-path}

BASE_DIR="$here/base"
# shellcheck source=lib.sh
source "$here/lib.sh"
# A target named here is checked before anything changes; a stored one,
# also one from before the gateway, stays as it is (E-68).
[ -z "${CELL_BACKUP_S3_ENDPOINT:-}" ] || s3_env_ok
[ -z "${CELL_BACKUP_PATH:-}${CELL_BACKUP_RCLONE_CONFIG:-}" ] ||
  die "CELL_BACKUP_PATH and CELL_BACKUP_RCLONE_CONFIG are gone (E-123): name an S3 bucket with CELL_BACKUP_S3_*, or set the target in the console under Backups"

# Namespaces first, with a label owned by our own field manager. Without an
# owned field, the next server-side apply would rewrite their managed fields.
for ns in cert-manager cnpg-system cell-system; do
  printf 'apiVersion: v1\nkind: Namespace\nmetadata:\n  name: %s\n  labels:\n    app.kubernetes.io/part-of: cell\n' "$ns"
  echo ---
done | kubectl apply --server-side --field-manager=cell-bootstrap -f - >/dev/null

step "Certificates and databases"
progress "downloading components"
cm=$(fetch "https://github.com/cert-manager/cert-manager/releases/download/$CERT_MANAGER_VERSION/cert-manager.yaml" "$CERT_MANAGER_SHA256" | pin_images strict)
if [ "$CELL_TLS" = names ]; then
  # DNS-01 checks ask public resolvers: the cluster DNS answers every cell
  # host with the ingress (below), also the challenge records.
  export CELL_DNS01_RESOLVERS=${CELL_DNS01_RESOLVERS:-1.1.1.1:53,9.9.9.9:53}
  cm=$(perl -pe 's{^(\s*)- --max-concurrent-challenges=60\n}{$1- --max-concurrent-challenges=60\n$1- --dns01-recursive-nameservers-only\n$1- --dns01-recursive-nameservers=$ENV{CELL_DNS01_RESOLVERS}\n}' <<<"$cm")
  grep -q -- '^ *- --dns01-recursive-nameservers-only$' <<<"$cm" || die "could not point cert-manager at public resolvers"
fi
kubectl apply --server-side -f - <<<"$cm" >/dev/null
fetch "https://github.com/cloudnative-pg/cloudnative-pg/releases/download/v$CNPG_VERSION/cnpg-$CNPG_VERSION.yaml" "$CNPG_SHA256" |
  pin_images strict | kubectl apply --server-side -f - >/dev/null
wait_ready cert-manager cert-manager 5
wait_ready CloudNativePG cnpg-system 5
# The databases' backups (barman-cloud plugin).
progress "database backup plugin"
# The plugin's sidecar image sits base64-encoded in a Secret and stays tag-pinned (E-76).
barman=$(fetch "https://github.com/cloudnative-pg/plugin-barman-cloud/releases/download/v$BARMAN_PLUGIN_VERSION/manifest.yaml" "$BARMAN_PLUGIN_SHA256" | pin_images strict)
# Each attempt applies the whole manifest again.
apply_barman() { kubectl apply --server-side -f - <<<"$barman" >/dev/null; }
retry apply_barman
wait_ready CloudNativePG cnpg-system 5

case $CELL_STORAGE in longhorn) step "Storage (Longhorn $LONGHORN_VERSION)" ;; *) step "Storage ($CELL_STORAGE)" ;; esac
case $CELL_STORAGE in
  local-path) ;; # k3s default StorageClass, no snapshots
  longhorn)
    progress "snapshot controller"
    kubectl apply -k "https://github.com/kubernetes-csi/external-snapshotter/client/config/crd?ref=$EXTERNAL_SNAPSHOTTER_COMMIT" >/dev/null
    # The kustomization sets the controller's image tag itself (v8.6.0 for v8.7.0).
    kubectl kustomize "https://github.com/kubernetes-csi/external-snapshotter/deploy/kubernetes/snapshot-controller?ref=$EXTERNAL_SNAPSHOTTER_COMMIT" |
      pin_images strict | kubectl -n kube-system apply -f - >/dev/null
    apply storage-longhorn.yaml
    wait_ready Longhorn longhorn-system 20
    retry apply storage-longhorn-classes.yaml
    # Longhorn is the default StorageClass; local-path stays for k3s internals.
    kubectl annotate storageclass local-path storageclass.kubernetes.io/is-default-class=false --overwrite >/dev/null
    ;;
  *) die "unknown CELL_STORAGE=$CELL_STORAGE" ;;
esac

kubectl apply -f - >/dev/null <<EOF
apiVersion: v1
kind: ConfigMap
metadata:
  name: cell-config
  namespace: cell-system
data:
  domain: "$CELL_DOMAIN"
  tls: "$CELL_TLS"
  storage: "$CELL_STORAGE"
EOF

# The backup target: an S3 bucket from the environment, or any kind from the
# console (the operator writes it here). A cell installed with a directory
# or an rclone remote keeps it until the console replaces it (E-123). Only the backup gateway holds it (E-47); apps get keys of their
# own. Without a target the secret still holds the password and the gateway
# key, and the gateway runs: setting a target then changes nothing else.
step "Backups"
s3_vars=(CELL_BACKUP_S3_ENDPOINT CELL_BACKUP_S3_BUCKET CELL_BACKUP_S3_ACCESS_KEY CELL_BACKUP_S3_SECRET_KEY)
backup_password_kept
stored_backup_target
s3_set=0
for v in "${s3_vars[@]}"; do [ -n "${!v:-}" ] && s3_set=$((s3_set + 1)); done
prefix=${CELL_BACKUP_PREFIX:-${CELL_BACKUP_S3_PREFIX:-$CELL_DOMAIN}}
conf="" root="" where=""
export BACKUP_LOCAL_VOLUME="emptyDir: {}"
if [ -n "$stored" ]; then
  where="the stored target"
  conf=$stored
  root=$(secret_value cell-system backup-target root)
  prefix=$(secret_value cell-system backup-target prefix)
  CELL_BACKUP_PASSWORD=$(secret_value cell-system backup-target password)
  BACKUP_LOCAL_VOLUME=$(secret_value cell-system backup-target localVolume)
  BACKUP_LOCAL_VOLUME=${BACKUP_LOCAL_VOLUME:-"emptyDir: {}"}
elif [ "$s3_set" -eq "${#s3_vars[@]}" ]; then
  where="$CELL_BACKUP_S3_ENDPOINT/$CELL_BACKUP_S3_BUCKET"
  conf=$(printf '[target]\ntype = s3\nprovider = Other\nendpoint = %s\naccess_key_id = %s\nsecret_access_key = %s\nregion = %s\ndirectory_markers = true\n' \
    "$CELL_BACKUP_S3_ENDPOINT" "$CELL_BACKUP_S3_ACCESS_KEY" "$CELL_BACKUP_S3_SECRET_KEY" "${CELL_BACKUP_S3_REGION:-us-east-1}")
  root="$CELL_BACKUP_S3_BUCKET/$prefix"
elif [ "$s3_set" -ne 0 ]; then
  die "an S3 backup target needs all of: ${s3_vars[*]}"
fi
# A cell with a gateway keeps its target; one named again goes through
# the operator's checked switch (E-69), below.
keep_live_backup_target
if [ -n "$conf" ]; then note "target: $where"; else note "no target yet: set one in the console under Backups"; fi
changed=unchanged
if [ -z "$backup_kept" ]; then
  # Without one given, the stored password, else a new one (install.sh shows
  # it once). A new password for an existing repository would lock it.
  [ -n "${CELL_BACKUP_PASSWORD:-}" ] || CELL_BACKUP_PASSWORD=$(secret_value cell-system backup-target password)
  [ -n "$CELL_BACKUP_PASSWORD" ] || CELL_BACKUP_PASSWORD=$(rand)
  # The gateway key derives every app's key: made once, kept.
  key=$(secret_value cell-system backup-target gatewayKey)
  [ -n "$key" ] || key=$(rand)
  changed=$(backup_target_manifest "$conf" root="$root" gatewayKey="$key" password="$CELL_BACKUP_PASSWORD" \
    prefix="$prefix" localVolume="$BACKUP_LOCAL_VOLUME" | apply_secret)
fi
gw=$(render backup-gateway.yaml | kubectl apply -f -)
# rclone keeps an app's backend while its key is in use (WAL archiving uses
# it every few seconds), so a new target or proxy script needs a restart.
if [[ $changed != *unchanged* ]] || configured "$gw" configmap/backup-gateway; then
  kubectl -n cell-system rollout restart deployment/backup-gateway >/dev/null
fi
kubectl -n cell-system rollout status deployment/backup-gateway --timeout=5m >/dev/null

if [ "$CELL_INGRESS_IP" != 127.0.0.1 ]; then
  step "Ingress"
  apply ingress-address.yaml
  ingress_on() { [ "$(kubectl -n kube-system get svc traefik -o jsonpath='{.spec.externalIPs[0]}')" = "$CELL_INGRESS_IP" ]; }
  retry ingress_on
fi

case $CELL_TLS in
  acme) step "Certificates from Let's Encrypt" ;;
  names) step "Certificates through the naming service" ;;
  *) step "Certificates (self-signed)" ;;
esac
case $CELL_TLS in
  selfsigned) retry apply issuer-selfsigned.yaml ;;
  acme)
    [ -n "$CELL_ACME_EMAIL" ] || die "CELL_TLS=acme needs CELL_ACME_EMAIL"
    retry apply issuer-acme.yaml
    ;;
  names)
    : "${CELL_NAMES_URL:?CELL_TLS=names needs CELL_NAMES_URL}" "${CELL_NAMES_LABEL:?CELL_TLS=names needs CELL_NAMES_LABEL}"
    : "${CELL_NAMES_TOKEN:?CELL_TLS=names needs CELL_NAMES_TOKEN}"
    export CELL_NAMES_URL CELL_NAMES_LABEL CELL_NAMES_TOKEN
    data_manifest cert-manager cell-names url="$CELL_NAMES_URL" label="$CELL_NAMES_LABEL" token="$CELL_NAMES_TOKEN" | apply_secret >/dev/null
    # ponytail: the operator adds app hosts to the same secret; a write of
    # it racing this one can drop an app's host until its next reconcile.
    accounts=$(names_accounts_manifest auth api console mcp mesh mail)
    apply_secret <<<"$accounts" >/dev/null
    retry apply issuer-names.yaml
    ;;
  *) die "unknown CELL_TLS=$CELL_TLS" ;;
esac

step "Identity (authentik $AUTHENTIK_CHART_VERSION)"
dbpw=$(secret_value cell-system identity-db-credentials password)
[ -n "$dbpw" ] || dbpw=$(rand)
ensure_secret cell-system identity-db-credentials kubernetes.io/basic-auth \
  username=authentik password="$dbpw"
ensure_secret cell-system identity Opaque \
  AUTHENTIK_SECRET_KEY="$(rand)$(rand)" \
  AUTHENTIK_POSTGRESQL__HOST=identity-db-rw \
  AUTHENTIK_POSTGRESQL__NAME=authentik \
  AUTHENTIK_POSTGRESQL__USER=authentik \
  AUTHENTIK_POSTGRESQL__PASSWORD="$dbpw" \
  AUTHENTIK_BOOTSTRAP_PASSWORD="$(rand)" \
  AUTHENTIK_BOOTSTRAP_TOKEN="$(rand)" \
  AUTHENTIK_BOOTSTRAP_EMAIL="admin@$CELL_DOMAIN" \
  AUTHENTIK_ERROR_REPORTING__ENABLED=false
# The platform's own token (E-77); created when missing, so a rerun moves an
# older cell off the bootstrap token.
ensure_secret cell-system identity-platform Opaque token="$(rand)"
retry apply identity.yaml
progress "starting its database"
retry kubectl -n cell-system wait cluster/identity-db --for=condition=Ready --timeout=10s >/dev/null
wait_ready authentik cell-system 10 authentik-server authentik-worker

step "Login page"
cacert=()
if [ "$CELL_TLS" = selfsigned ]; then
  ca=$(mktemp)
  trap 'rm -f "$ca"' EXIT
  ca_ready() { secret_value cert-manager cell-ca ca.crt >"$ca" && [ -s "$ca" ]; }
  retry ca_ready
  cacert=(--cacert "$ca")
fi
if [ "$CELL_TLS" = selfsigned ]; then
  progress "waiting for the login page"
else
  progress "certificate, then login page"
  # After a failed attempt cert-manager waits an hour before the next; a new
  # run (say after a firewall fix) tries at once. Ingresses recreate their
  # certificates; the foreground deletion also removes the old challenges.
  kubectl get certificate -A --no-headers \
    -o custom-columns=NS:.metadata.namespace,NAME:.metadata.name,OWNER:.metadata.ownerReferences[0].kind,FAILED:.status.lastFailureTime |
    awk '$3 == "Ingress" && $4 != "<none>" {print $1, $2}' |
    while read -r ns name; do kubectl -n "$ns" delete certificate "$name" --cascade=foreground --timeout=2m >/dev/null; done
fi
# The flow executor answers with the first login stage once the default flows exist.
login_ready() {
  curl -fsS -o /dev/null "${cacert[@]}" --resolve "auth.$CELL_DOMAIN:443:$CELL_INGRESS_IP" \
    "https://auth.$CELL_DOMAIN/api/v3/flows/executor/default-authentication-flow/"
}
for i in $(seq 72); do
  login_ready 2>/dev/null && break
  why=""
  # A failed query is tried again with the next round; its error is in the log.
  [ "$CELL_TLS" = selfsigned ] || why=$(acme_reason "auth.$CELL_DOMAIN") || why=""
  case $why in invalid:*) cert_failed "${why#invalid: }" ;; esac
  if [ "$i" -eq 72 ]; then
    [ -z "$why" ] || cert_failed "${why#*: }"
    login_ready || die "https://auth.$CELL_DOMAIN did not answer within 6 minutes: kubectl -n cell-system get pods,certificates"
  fi
  sleep 5
done
# The worker applies the platform's account from a blueprint in the
# background; operator and API wait for it, the installer checks it once.
# The header goes in on stdin, not the command line.
ptoken=$(secret_value cell-system identity-platform token)
[ -n "$ptoken" ] || die "secret cell-system/identity-platform has no token"
platform_ready() {
  local me
  me=$(printf 'header = "Authorization: Bearer %s"\n' "$ptoken" |
    curl -fsS -K - "${cacert[@]}" --resolve "auth.$CELL_DOMAIN:443:$CELL_INGRESS_IP" \
      "https://auth.$CELL_DOMAIN/api/v3/core/users/me/") || return
  [[ $me =~ \"username\":\ *\"cell-platform\" ]]
}
progress "the platform's account"
retry platform_ready || die "authentik does not accept the platform's token: kubectl -n cell-system logs deployment/authentik-worker"
step "App delivery (Flux $FLUX_VERSION)"
# Flux may write anywhere (cluster-admin), and namespace admins may write
# HelmReleases. A release that names no ServiceAccount therefore runs as its
# namespace's helm-deployer (only app namespaces have one, E-45), and
# releases use sources of their own namespace only.
flux=$(flux install --version="v$FLUX_VERSION" --components=source-controller,helm-controller --export |
  perl -0777 -pe 's{(- --enable-leader-election\n)((?:(?!\n---\n).)*?image: ghcr\.io/fluxcd/helm-controller:)}{$1        - --default-service-account=helm-deployer\n        - --no-cross-namespace-refs=true\n$2}s')
flux=$(pin_images strict <<<"$flux")
grep -q -- '^ *- --default-service-account=helm-deployer$' <<<"$flux" || die "could not lock helm-controller to the apps' deployers"
kubectl apply --server-side -f - <<<"$flux" >/dev/null
wait_ready Flux flux-system 5

step "Cluster DNS"
# Pods reach cell hosts (e.g. the OIDC issuer) through the ingress, like
# browsers do, without hairpin NAT or public DNS. Only addresses: the other
# records of the domain (the mail server's TXT, E-84) come from its DNS. The
# domain itself and www are a website elsewhere, never the cell (E-151).
domain_re=$(printf '%s' "$CELL_DOMAIN" | sed 's/[.]/\\./g')
# The PTR of a public cell address comes from public DNS, as receivers see
# it: k3s would answer it with the machine's name (NodeHosts), and the own
# mail server's record check (E-120) would never find its name.
ptr=
if ! private_ip "$CELL_INGRESS_IP" && [ "$CELL_INGRESS_IP" != 127.0.0.1 ]; then
  ptr="
    $(awk -F. '{print $4 "." $3 "." $2 "." $1}' <<<"$CELL_INGRESS_IP").in-addr.arpa:53 {
      errors
      forward . /etc/resolv.conf
      cache 30
    }"
fi
dns=$(kubectl apply -f - <<EOF
apiVersion: v1
kind: ConfigMap
metadata:
  name: coredns-custom
  namespace: kube-system
data:
  cell.server: |
    $CELL_DOMAIN:53 {
      view addresses {
        expr type() in ['A', 'AAAA'] && name() != 'mail.$CELL_DOMAIN.' && name() != '$CELL_DOMAIN.' && name() != 'www.$CELL_DOMAIN.'
      }
      errors
      rewrite name regex ^(.+\.)?$domain_re\.?$ traefik.kube-system.svc.cluster.local answer auto
      kubernetes cluster.local
      cache 30
    }
    $CELL_DOMAIN:53 {
      errors
      forward . /etc/resolv.conf
      cache 30
    }$ptr
EOF
)
case $dns in *unchanged*) ;; *) kubectl -n kube-system rollout restart deployment/coredns >/dev/null ;; esac
kubectl -n kube-system rollout status deployment/coredns --timeout=2m >/dev/null

# The registry the cell builds into and the builder's account (E-188). One
# password: cell-system holds it for the operator and the API, cell-build
# for the registry, which reads it only at start.
step "Registry (Zot $ZOT_VERSION)"
ensure_secret cell-system registry-builder Opaque password="$(rand)"
apply build.yaml
registry_pw=$(secret_value cell-system registry-builder password)
[ -n "$registry_pw" ] || die "secret cell-system/registry-builder holds no password"
changed=$(data_manifest cell-build registry-builder password="$registry_pw" | apply_secret)
unset registry_pw
case $changed in *unchanged*) ;; *) kubectl -n cell-build rollout restart deployment/cell-registry >/dev/null ;; esac
kubectl -n cell-build rollout status deployment/cell-registry --timeout=5m >/dev/null

step "Operator"
kubectl apply --server-side -f "$here/crd/" >/dev/null
apply operator.yaml
kubectl -n cell-system rollout status deployment/cell-operator --timeout=5m >/dev/null
[ -z "$backup_request" ] || request_backup_target

# Only a cell whose mail leaves from its own public address has its own mail
# server (E-122): receivers check that address (SPF, PTR). It is the route's
# source (pod traffic is masqueraded), not always the ingress address.
src=
[ "$CELL_INGRESS_IP" = 127.0.0.1 ] || src=$(ip -4 route get 1.1.1.1 2>/dev/null | awk '{for (i = 1; i < NF; i++) if ($i == "src") print $(i + 1)}') || src=
mail_ip=$(mail_address "$CELL_INGRESS_IP" "$src")
if [ -z "$mail_ip" ]; then
  if private_ip "$CELL_INGRESS_IP"; then
    echo "  No public address of its own (behind NAT): the cell sends mail through a server the admin sets." >&2
  elif [ "$CELL_INGRESS_IP" != 127.0.0.1 ]; then
    echo "  Mail leaves this server from $src, not from the cell's address $CELL_INGRESS_IP: the cell sends mail through a server the admin sets." >&2
  fi
  no_mail_server
else
  step "Mail server (Stalwart $STALWART_VERSION)"
  # The DKIM key is made once and never leaves the cell; the API shows the
  # DNS records from ConfigMap cell-mail-dns (E-84). The API sets the server
  # up with its recovery admin (E-120).
  ensure_secret cell-system cell-mail-admin Opaque password="$(rand)"
  if [ -z "$(secret_value cell-system cell-mail-dkim key)" ]; then
    key=$(openssl genrsa 2048 2>/dev/null) && [ -n "$key" ] || die "could not make the mail server's DKIM key"
    kubectl -n cell-system create secret generic cell-mail-dkim --from-file=key=<(printf '%s\n' "$key") >/dev/null
    unset key
  fi
  dkim=$(secret_value cell-system cell-mail-dkim key | openssl rsa -pubout -outform DER 2>/dev/null | base64 | tr -d '\n')
  [ -n "$dkim" ] || die "secret cell-system/cell-mail-dkim holds no RSA key"
  kubectl -n cell-system create configmap cell-mail-dns --from-literal=domain="$CELL_DOMAIN" \
    --from-literal=address="$mail_ip" --from-literal=selector=mail --from-literal=dkim="$dkim" \
    --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  # Its public ports (25, 465, 993) are on the address its mail leaves with.
  export CELL_MAIL_IP=$mail_ip
  drain_old_mail
  apply mail.yaml
  kubectl -n cell-system rollout status deployment/mail --timeout=5m >/dev/null
fi

# Every machine sends its load to the store; nothing dials the machines
# (E-87). node.sh turns off the metrics server k3s brings; a cell from
# before may still hold its API registration.
step "Metrics (VictoriaMetrics $VICTORIAMETRICS_VERSION)"
kubectl delete apiservice v1beta1.metrics.k8s.io --ignore-not-found >/dev/null
apply metrics.yaml
kubectl -n cell-system rollout status deployment/cell-metrics --timeout=5m >/dev/null
kubectl -n cell-system rollout status ds/cell-metrics-collector --timeout=5m >/dev/null

step "Platform database"
retry apply cell-db.yaml
retry kubectl -n cell-system wait cluster/cell-db --for=condition=Ready --timeout=10s >/dev/null

step "Platform API"
apply change-approval.yaml
# The mesh (E-56) only on a cell with an address of its own: its devices
# need the cell's relay. The API makes its login client at start.
mesh_new=0
if [ "$CELL_INGRESS_IP" != 127.0.0.1 ] && [ -z "$(secret_value cell-system mesh-oidc client_secret)" ]; then
  ensure_secret cell-system mesh-oidc Opaque client_secret="$(rand)"
  mesh_new=1
fi
apply api.yaml
[ "$mesh_new" = 0 ] || kubectl -n cell-system rollout restart deployment/cell-api >/dev/null
kubectl -n cell-system rollout status deployment/cell-api --timeout=5m >/dev/null

# The naming service, in the cell that runs it for others (E-55). A rerun
# without the settings keeps the stored ones; keys and secret stay.
names_zone=${CELL_NAMES_ZONE:-$(secret_value cell-system names NAMES_ZONE)}
if [ -n "$names_zone" ]; then
  step "Naming service"
  names_token=${CELL_NAMES_DNS_TOKEN:-$(secret_value cell-system names NAMES_DNS_TOKEN)}
  [ -n "$names_token" ] || die "the naming service needs CELL_NAMES_DNS_TOKEN (Hetzner Cloud API token for the zone)"
  names_keys=$(secret_value cell-system names NAMES_KEYS)
  [ -n "$names_keys" ] || names_keys=$(rand)
  names_secret=$(secret_value cell-system names NAMES_SECRET)
  [ -n "$names_secret" ] || names_secret=$(rand)$(rand)
  changed=$(data_manifest cell-system names NAMES_ZONE="$names_zone" NAMES_DNS_TOKEN="$names_token" \
    NAMES_KEYS="$names_keys" NAMES_SECRET="$names_secret" | kubectl apply -f -)
  apply names.yaml
  case $changed in *unchanged*) ;; *) kubectl -n cell-system rollout restart deployment/cell-names >/dev/null ;; esac
  kubectl -n cell-system rollout status deployment/cell-names --timeout=5m >/dev/null
fi

if [ "$CELL_INGRESS_IP" != 127.0.0.1 ]; then
  step "Mesh (Headscale $HEADSCALE_VERSION)"
  if [ "$CELL_TLS" = selfsigned ]; then
    kubectl -n cell-system create configmap cell-ca --from-file=ca.crt="$ca" --dry-run=client -o yaml |
      kubectl apply -f - >/dev/null
  fi
  export HEADSCALE_VERSION TAILSCALE_VERSION
  out=$(render mesh.yaml | kubectl apply -f -)
  # Headscale reads its configuration (relay address, policy) only at start.
  if configured "$out" configmap/cell-mesh; then kubectl -n cell-system rollout restart deployment/cell-mesh >/dev/null; fi
  kubectl -n cell-system rollout status deployment/cell-mesh --timeout=5m >/dev/null
  # A cell that moved to another domain (E-151): the router's state names
  # the old mesh address, and once logged in it never takes the new one.
  # It starts over: its node goes and it logs in with a new key.
  router_url=$(kubectl -n cell-system get secret mesh-router-state -o json | python3 -c '
import base64, json, sys
d = json.load(sys.stdin).get("data") or {}
p = base64.b64decode(d.get("_current-profile", "")).decode()
print(json.loads(base64.b64decode(d[p])).get("ControlURL", "") if p in d else "")')
  if [ -n "$router_url" ] && [ "$router_url" != "https://mesh.$CELL_DOMAIN" ]; then
    # Stopped first, so it cannot write its old state back.
    kubectl -n cell-system scale deployment/cell-mesh-router --replicas=0 >/dev/null
    kubectl -n cell-system delete pod -l app.kubernetes.io/name=cell-mesh-router --wait --timeout=2m >/dev/null
    for id in $(kubectl -n cell-system exec deployment/cell-mesh -c headscale -- headscale nodes list -o json |
      python3 -c 'import json, sys; print(*[n["id"] for n in json.load(sys.stdin) if "tag:cell" in (n.get("tags") or [])])'); do
      kubectl -n cell-system exec deployment/cell-mesh -c headscale -- headscale nodes delete --identifier "$id" --force >/dev/null
    done
    kubectl -n cell-system delete secret mesh-router >/dev/null
    kubectl -n cell-system patch secret mesh-router-state --type json -p '[{"op": "remove", "path": "/data"}]' >/dev/null
  fi
  # The router's first login: a one-time key, made once. Its state then
  # lives in mesh-router-state.
  # ponytail: a lost state needs the mesh-router secret deleted and a rerun.
  if [ -z "$(secret_value cell-system mesh-router authkey)" ]; then
    key=$(kubectl -n cell-system exec deployment/cell-mesh -- headscale preauthkeys create --tags tag:cell --expiration 1h) ||
      die "could not make the mesh router's key"
    [ -n "$key" ] || die "the mesh made an empty key for its router"
    data_manifest cell-system mesh-router authkey="$key" | kubectl apply -f - >/dev/null
  fi
  kubectl -n cell-system scale deployment/cell-mesh-router --replicas=1 >/dev/null
  kubectl -n cell-system rollout status deployment/cell-mesh-router --timeout=5m >/dev/null
  # Running is not joined: the cell is in the mesh once its route is served.
  mesh_joined() {
    kubectl -n cell-system exec deployment/cell-mesh -c headscale -- headscale nodes list-routes -o json |
      python3 -c 'import json, sys; sys.exit(not any(sys.argv[1] in (n.get("subnet_routes") or []) for n in json.load(sys.stdin)))' "$CELL_INGRESS_IP/32"
  }
  RETRY_ATTEMPTS=24 retry mesh_joined || die "the cell's router did not join the mesh: kubectl -n cell-system logs deployment/cell-mesh-router"
fi

step "Model gateway and ops agent"
if [ -n "${CELL_LLM_API_KEY:-}" ]; then
  # Replaced as a whole: an OpenAI-compatible provider an admin set in the
  # console must not keep its address for the Anthropic key. An agent's own
  # model is one of the provider's (E-201), as the API checks it too.
  # No address is Anthropic's own.
  provider=$(secret_value cell-system cell-agent-llm provider)
  address=$(secret_value cell-system cell-agent-llm baseUrl)
  [ "${provider:-anthropic}" = anthropic ] && [ "$address" = https://api.anthropic.com ] && address=
  if [ "${provider:-anthropic}/$address" != "anthropic/" ]; then
    own=$(kubectl get agents.cell.internal -o jsonpath='{range .items[*]}{.metadata.name}={.spec.model}{"\n"}{end}' |
      awk -F= '$2 != "" && $2 != "default" { printf "%s ", $1 }')
    [ -z "$own" ] || die "agents ${own% } use models of the provider set in the console; give them the cell's model under Agents, or install without CELL_LLM_API_KEY"
  fi
  llm_args=(provider=anthropic apiKey="$CELL_LLM_API_KEY")
  [ -n "${CELL_AGENT_MODEL:-}" ] && llm_args+=(model="$CELL_AGENT_MODEL")
  llm=$(secret_manifest cell-system cell-agent-llm Opaque "${llm_args[@]}")
  if kubectl -n cell-system get secret cell-agent-llm -o name >/dev/null 2>&1; then
    kubectl replace -f - <<<"$llm" >/dev/null
  else
    kubectl create -f - <<<"$llm" >/dev/null
  fi
fi
apply models.yaml
# Not waited for: speech in and out in the console work once they are up.
apply speech.yaml
apply agent.yaml
# Up only once the operator made the agents' accounts and Deployments and
# the gateway's configuration (Secrets cell-agent-<name>, cell-models). The
# gateway reloads its configuration and an agent asks for the provider: a
# new key needs no restart.
kubectl -n cell-system rollout status deployment/cell-models --timeout=5m >/dev/null
kubectl -n cell-system wait --for=create deployment/cell-agent-ops deployment/cell-agent-packer --timeout=5m >/dev/null
kubectl -n cell-system rollout status deployment/cell-agent-ops --timeout=5m >/dev/null
kubectl -n cell-system rollout status deployment/cell-agent-packer --timeout=5m >/dev/null

step "MCP gateway"
apply mcp.yaml
# Up once the operator wrote its configuration (ConfigMap cell-mcp).
kubectl -n cell-system rollout status deployment/cell-mcp --timeout=5m >/dev/null

# The machines that joined get this update's node.sh, one after the other
# (E-213); the same script as the join command's (deploy/deploy.go). Only
# now, once the server runs this update. Not waited for: a machine that is
# away must not stop the update; the health checks report it.
if [ -n "$CELL_JOIN_SERVER" ]; then
  step "Machines"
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
  # The scripts the DaemonSet's revisions name stay: pods that wait for
  # their turn start with them.
  revisions=$(kubectl -n cell-system get controllerrevisions -l app.kubernetes.io/name=cell-node -o yaml)
  kubectl -n cell-system get configmap -o name | sed 's,^configmap/,,' |
    awk 'NR == FNR { used[$0]; next } /^cell-node-/ && !($0 in used)' \
      <(echo "cell-node-$NODE_SCRIPT_CHECKSUM"; grep -o 'cell-node-[0-9a-f]\{64\}' <<<"$revisions") - |
    xargs -r kubectl -n cell-system delete configmap >/dev/null
fi
step_end
