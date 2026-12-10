#!/usr/bin/env bash
# ==============================================================================
# LXM - Host route management End-to-End Test Suite (issue #46)
# ==============================================================================
# Exercises the fleet host-route provider against a REAL kernel FIB through the
# lxm CLI. The local-transport stages run inside a dedicated network namespace
# so they never touch the host routing table; the ssh-transport stage runs in
# the host namespace (an ssh login lands there) and is skipped when no
# non-interactive sshd/key setup exists.
#
# Stages (local transport, in a network namespace):
#   1. create:   `lxm apply` installs a proto-88 route; `lxm plan` converges.
#   1b. IPv6:     the same lifecycle on an IPv6 destination: the kernel assigns
#                 metric 1024, and plan must still converge (P0-1 regression).
#   2. update:   changing `via` plans update_route, apply leaves one route.
#   3. conflict: a foreign route on a declared destination is exit 3 unless
#                `override: true`, which replaces it with the lxm proto tag.
#   3b. override+metric: replacing a connected route with an explicit metric
#                must delete the connected route (FIB-key mismatch, P0-2).
#   3c. failed add: an override whose gateway is unreachable must exit 4 and
#                leave the connected route intact (two-phase add-first, R2-P1-2).
#   4. delete:   removing the declaration plans delete_route; apply removes only
#                the lxm route and leaves unrelated routes alone.
#   4b. plane-only: a `host_routes:` block with an explicit `members:` scope and
#                no entries still deletes the orphaned managed routes (P0-3;
#                R2-P1-1 bounded scope).
#   5. permission: an `ip` that fails with EPERM produces exit 4 with the
#                CAP_NET_ADMIN hint.
#   6. ssh:      `hosts: {lab: ssh://root@localhost}` installs the route on the
#                host (skipped gracefully without a usable sshd + key).
#
# Requirements: root, `ip` (iproute2 6.x), a reachable LXD or Incus daemon for
# `lxm apply` (host routes need no provider API, but apply's instance phases
# do), and a built lxm binary (LXM_BIN, ./bin/lxm, or PATH).
#
# This is a manual pre-release gate (Tier 2), not a CI workflow: it needs root,
# CAP_NET_ADMIN and a provider daemon.
#
# Usage:
#   sudo ./simulation/scripts/test-host-routes-e2e.sh
#   sudo LXM_BIN=/path/to/lxm ./simulation/scripts/test-host-routes-e2e.sh
# ==============================================================================
set -euo pipefail

GREEN='\033[0;32m'
RED='\033[0;31m'
YELLOW='\033[1;33m'
NC='\033[0m'

pass() { echo -e "${GREEN}[PASS]${NC} $1"; }
fail() { echo -e "${RED}[FAIL]${NC} $1"; exit 1; }
info() { echo -e "${YELLOW}==>${NC} $1"; }
skip() { echo -e "${YELLOW}[SKIP]${NC} $1"; }

[[ "${LXM_HOST_ROUTES_INSIDE_NETNS:-0}" == "1" ]] && INSIDE_NETNS=1 || INSIDE_NETNS=0

command -v ip >/dev/null 2>&1 || fail "'ip' (iproute2) is required"

# ------------------------------------------------------------------------------
# Root namespace driver: create the isolated netns, run the local stages there,
# then run the ssh stage in the host namespace.
# ------------------------------------------------------------------------------
if [[ "${INSIDE_NETNS}" == "0" ]]; then
  [[ "${EUID}" -eq 0 ]] || fail "must run as root (network namespaces + route changes need CAP_NET_ADMIN)"

  LXM_BIN="${LXM_BIN:-$(pwd)/bin/lxm}"
  if [[ ! -x "${LXM_BIN}" ]]; then
    if command -v lxm >/dev/null 2>&1; then
      LXM_BIN="$(command -v lxm)"
    fi
  fi
  [[ -x "${LXM_BIN}" ]] || fail "lxm binary not found (set LXM_BIN)"

  PROVIDER_CLI=""
  if command -v incus >/dev/null 2>&1 && incus info >/dev/null 2>&1; then
    PROVIDER_CLI="incus"
  elif command -v lxc >/dev/null 2>&1 && lxc info >/dev/null 2>&1; then
    PROVIDER_CLI="lxc"
  fi
  [[ -n "${PROVIDER_CLI}" ]] || fail "no reachable LXD/Incus daemon: 'lxm apply' needs a provider for its instance phases (try 'incus info' or 'lxc info')"

  NETNS="lxm-host-routes-e2e-$$"
  cleanup_outer() {
    ip netns del "${NETNS}" >/dev/null 2>&1 || true
  }
  trap cleanup_outer EXIT

  info "Creating network namespace ${NETNS} (host routes stay isolated)"
  ip netns add "${NETNS}"

  ip netns exec "${NETNS}" env \
    LXM_HOST_ROUTES_INSIDE_NETNS=1 \
    LXM_BIN="${LXM_BIN}" \
    PROVIDER_CLI="${PROVIDER_CLI}" \
    bash "$0" "$@"
  LOCAL_STATUS=$?
  [[ ${LOCAL_STATUS} -eq 0 ]] || exit ${LOCAL_STATUS}
  pass "Local-transport host-route stages passed."

  # ---------------------------------------------------------------------------
  # ssh transport stage (host namespace): a BatchMode ssh login runs in the
  # host network namespace, so the route is verified there.
  # ---------------------------------------------------------------------------
  if ! command -v ssh >/dev/null 2>&1; then
    skip "ssh transport stage: no ssh client"
    pass "All host-route E2E checks passed (ssh stage skipped)."
    exit 0
  fi
  if ! ssh -o BatchMode=yes -o ConnectTimeout=3 -o StrictHostKeyChecking=accept-new root@localhost true >/dev/null 2>&1; then
    skip "ssh transport stage: BatchMode ssh to root@localhost is not usable (no sshd or no key/known_hosts)"
    pass "All host-route E2E checks passed (ssh stage skipped)."
    exit 0
  fi

  info "ssh transport stage: installing a route on the host via ssh://root@localhost"
  SSH_IF="lxmrh-sshe2e0"
  SSH_LOCAL_IP="10.250.1.11"
  SSH_VIA="10.250.1.12"
  SSH_DEST="10.99.250.0/24"
  SSH_DIR="$(mktemp -d /tmp/e2e-host-routes-ssh.XXXXXX)"
  cleanup_ssh() {
    ip route del "${SSH_DEST}" proto 88 >/dev/null 2>&1 || true
    ip link del "${SSH_IF}" >/dev/null 2>&1 || true
    rm -rf "${SSH_DIR}"
  }
  trap 'cleanup_ssh; cleanup_outer' EXIT
  cleanup_ssh
  ip link add "${SSH_IF}" type dummy
  ip addr add "${SSH_LOCAL_IP}/24" dev "${SSH_IF}"
  ip link set "${SSH_IF}" up
  cat >"${SSH_DIR}/ssh.yaml" <<EOF
schema: lxm/config/v2
name: e2e-host-routes-anchor-ssh
status: absent
hosts:
  lab: ssh://root@localhost
host_routes:
  entries:
    - member: lab
      destination: ${SSH_DEST}
      via: ${SSH_VIA}
EOF
  "${LXM_BIN}" apply "${SSH_DIR}/ssh.yaml" >/dev/null
  ip route show proto 88 | grep -qF "${SSH_DEST}" || fail "ssh-transport route not installed on the host"
  pass "ssh transport installs the host route through BatchMode ssh."
  "${LXM_BIN}" apply "${SSH_DIR}/ssh.yaml" >/dev/null
  pass "ssh transport apply is idempotent."
  rm -f "${SSH_DIR}/ssh.yaml"
  cat >"${SSH_DIR}/ssh-delete.yaml" <<EOF
schema: lxm/config/v2
name: e2e-host-routes-anchor-ssh
status: absent
host_routes:
  proto: 88
  members:
    - lab
EOF
  "${LXM_BIN}" apply "${SSH_DIR}/ssh-delete.yaml" >/dev/null
  if ip route show proto 88 | grep -qF "${SSH_DEST}"; then
    fail "ssh transport did not remove the undeclared managed route (plane-only block)"
  fi
  pass "ssh transport removes the managed orphan even with an entries-less block."

  pass "All host-route E2E checks passed."
  exit 0
fi

# ------------------------------------------------------------------------------
# Inside the network namespace: local-transport stages.
# ------------------------------------------------------------------------------
LXM_BIN="${LXM_BIN:-}"
[[ -x "${LXM_BIN}" ]] || fail "LXM_BIN not propagated into the namespace"
PROVIDER_CLI="${PROVIDER_CLI:-}"
[[ -n "${PROVIDER_CLI}" ]] || fail "PROVIDER_CLI not propagated into the namespace"

TEST_DIR="$(mktemp -d /tmp/e2e_host_routes.XXXXXX)"
IFACE="lxmrh0"
LOCAL_IP="10.30.1.11"
VIA_A="10.30.1.12"
VIA_B="10.30.1.13"
DEST="10.99.13.0/24"
DEST_FOREIGN="10.99.14.0/24"
DEST6="2001:db8:99::/64"
VIA6_A="2001:db8:30::2"
VIA6_B="2001:db8:30::3"
DEST_OVERRIDE="10.99.40.0/24"
ANCHOR="e2e-host-routes-anchor"

cleanup() {
  ip route del "${DEST}" proto 88 >/dev/null 2>&1 || true
  ip route del "${DEST_FOREIGN}" proto 88 >/dev/null 2>&1 || true
  ip route del "${DEST_FOREIGN}" >/dev/null 2>&1 || true
  ip -6 route del "${DEST6}" proto 88 >/dev/null 2>&1 || true
  ip route del "${DEST_OVERRIDE}" proto 88 >/dev/null 2>&1 || true
  ip link del "${IFACE}" >/dev/null 2>&1 || true
  rm -rf "${TEST_DIR}"
}
trap cleanup EXIT

# A dummy interface makes the gateways on-link so the kernel accepts the routes
# without a real neighbour.
ip link add "${IFACE}" type dummy
ip addr add "${LOCAL_IP}/24" dev "${IFACE}"
ip link set "${IFACE}" up

if "${PROVIDER_CLI}" info "${ANCHOR}" >/dev/null 2>&1; then
  fail "instance ${ANCHOR} already exists; refusing to run the anchor-manifest stages"
fi

write_manifest() {
  # $1 = destination, $2 = via, $3 = extra entry lines (optional), $4 = override
  local destination="$1" via="$2" extra="${3:-}" override="${4:-false}"
  {
    echo 'schema: lxm/config/v2'
    echo "name: ${ANCHOR}"
    echo 'status: absent'
    echo 'hosts:'
    echo '  lab: local'
    echo 'host_routes:'
    echo '  entries:'
    echo '    - member: lab'
    echo "      destination: ${destination}"
    echo "      via: ${via}"
    if [[ -n "${extra}" ]]; then
      echo "${extra}"
    fi
    if [[ "${override}" == "true" ]]; then
      echo '      override: true'
    fi
  } >"${TEST_DIR}/fleet.yaml"
}

managed_route_count() { ip route show proto 88 2>/dev/null | wc -l | tr -d ' '; }

info "Stage 1: create + converge"
write_manifest "${DEST}" "${VIA_A}"
out="$("${LXM_BIN}" plan "${TEST_DIR}/fleet.yaml")"
echo "${out}" | grep -q "create_route ${DEST} on lab via ${VIA_A}" || fail "plan did not show create_route: ${out}"
echo "${out}" | grep -q "Host routes: .* on members lab" || fail "plan did not render the observation scope: ${out}"
"${LXM_BIN}" apply "${TEST_DIR}/fleet.yaml" >/dev/null
ip route show proto 88 | grep -qF "${DEST}" || fail "route not installed after apply"
pass "apply creates the managed route (proto 88)."
out="$("${LXM_BIN}" plan "${TEST_DIR}/fleet.yaml")"
if echo "${out}" | grep -q "create_route\|update_route\|delete_route"; then
  fail "second plan is not converged: ${out}"
fi
pass "re-plan converges (idempotent)."

info "Stage 1b: IPv6 create + converge (P0-1 regression)"
ip -6 link set "${IFACE}" up
ip -6 addr add 2001:db8:30::11/64 dev "${IFACE}" 2>/dev/null || true
write_manifest_v6() {
  # $1 = IPv6 via; the IPv4 route from stage 1 stays declared so only the IPv6
  # lifecycle is under test.
  local via6="$1"
  {
    echo 'schema: lxm/config/v2'
    echo "name: ${ANCHOR}"
    echo 'status: absent'
    echo 'hosts:'
    echo '  lab: local'
    echo 'host_routes:'
    echo '  entries:'
    echo '    - member: lab'
    echo "      destination: ${DEST}"
    echo "      via: ${VIA_A}"
    echo '    - member: lab'
    echo "      destination: ${DEST6}"
    echo "      via: ${via6}"
  } >"${TEST_DIR}/fleet.yaml"
}
write_manifest_v6 "${VIA6_A}"
out="$("${LXM_BIN}" plan "${TEST_DIR}/fleet.yaml")"
echo "${out}" | grep -q "create_route ${DEST6} on lab via ${VIA6_A}" || fail "plan did not show the IPv6 create_route: ${out}"
"${LXM_BIN}" apply "${TEST_DIR}/fleet.yaml" >/dev/null
ip -6 route show proto 88 | grep -qF "${DEST6}" || fail "IPv6 route not installed after apply"
out="$("${LXM_BIN}" plan "${TEST_DIR}/fleet.yaml")"
if echo "${out}" | grep -q "update_route ${DEST6}\|create_route ${DEST6}\|delete_route ${DEST6}"; then
  fail "IPv6 plan does not converge (kernel metric default regression): ${out}"
fi
pass "IPv6 applies and converges despite the kernel's metric 1024 default."
write_manifest_v6 "${VIA6_B}"
out="$("${LXM_BIN}" plan "${TEST_DIR}/fleet.yaml")"
echo "${out}" | grep -q "update_route ${DEST6} on lab via ${VIA6_B}" || fail "IPv6 update_route not planned: ${out}"
"${LXM_BIN}" apply "${TEST_DIR}/fleet.yaml" >/dev/null
[[ "$(ip -6 route show proto 88 | grep -cF "${DEST6}")" == "1" ]] || fail "expected exactly one IPv6 managed route after update"
pass "IPv6 update leaves exactly one managed route."

info "Stage 2: update via (and remove the last IPv6 declaration)"
write_manifest "${DEST}" "${VIA_B}"
out="$("${LXM_BIN}" plan "${TEST_DIR}/fleet.yaml")"
echo "${out}" | grep -q "update_route ${DEST} on lab via ${VIA_B}" || fail "plan did not show update_route: ${out}"
echo "${out}" | grep -q "delete_route ${DEST6}" || fail "dropping the last IPv6 declaration must plan delete_route: ${out}"
"${LXM_BIN}" apply "${TEST_DIR}/fleet.yaml" >/dev/null
count="$(managed_route_count)"
[[ "${count}" == "1" ]] || fail "expected exactly one managed route after update, got ${count}"
ip route show proto 88 | grep -qF "via ${VIA_B}" || fail "updated route does not use via ${VIA_B}"
if ip -6 route show proto 88 | grep -qF "${DEST6}"; then
  fail "the IPv6 orphan survived the removal of its family's last declaration"
fi
pass "update leaves exactly one managed route and removes the IPv6 orphan."

info "Stage 3b: override a connected route with an explicit metric (P0-2 regression)"
ip addr add 10.99.40.1/24 dev "${IFACE}" 2>/dev/null || true
write_manifest "${DEST_OVERRIDE}" "${VIA_A}" "      metric: 100" "true"
out="$("${LXM_BIN}" plan "${TEST_DIR}/fleet.yaml")"
echo "${out}" | grep -q "update_route ${DEST_OVERRIDE}" || fail "override+metric plan did not show update_route: ${out}"
"${LXM_BIN}" apply "${TEST_DIR}/fleet.yaml" >/dev/null
exact="$(ip route show exact "${DEST_OVERRIDE}")"
echo "${exact}" | grep -q "proto 88" || fail "override+metric did not install the managed route: ${exact}"
echo "${exact}" | grep -q "metric 100" || fail "override+metric did not install metric 100: ${exact}"
[[ "$(echo "${exact}" | grep -c .)" == "1" ]] || fail "the connected route must be gone after override: ${exact}"
pass "override+metric removes the connected route instead of leaving it winning."

info "Stage 3c: failed override add is non-destructive (R2-P1-2)"
DEST_FAILED_ADD="10.99.41.0/24"
ip addr add 10.99.41.1/24 dev "${IFACE}" 2>/dev/null || true
ip route del "${DEST_FAILED_ADD}" proto 88 >/dev/null 2>&1 || true
ip route del "${DEST_FAILED_ADD}" >/dev/null 2>&1 || true
before_connected="$(ip route show exact "${DEST_FAILED_ADD}")"
echo "${before_connected}" | grep -q "proto kernel" || fail "the connected route fixture is missing: ${before_connected}"
write_manifest "${DEST_FAILED_ADD}" "10.30.9.9" "" "true"
set +e
out="$("${LXM_BIN}" apply "${TEST_DIR}/fleet.yaml" 2>&1)"
status=$?
set -e
[[ "${status}" -eq 4 ]] || fail "a failed override add must exit 4, got ${status}: ${out}"
after_connected="$(ip route show exact "${DEST_FAILED_ADD}")"
echo "${after_connected}" | grep -q "proto kernel" || fail "the failed override add destroyed the connected route: ${after_connected}"
if ip route show exact "${DEST_FAILED_ADD}" | grep -q "proto 88"; then
  fail "a failed override add left an lxm-managed route behind: $(ip route show exact "${DEST_FAILED_ADD}")"
fi
pass "a failed override add leaves the connected route intact (add-first, no rollback needed)."
ip route del "${DEST_FAILED_ADD}" proto 88 >/dev/null 2>&1 || true
ip route del "${DEST_FAILED_ADD}" >/dev/null 2>&1 || true
# Restore the stage-2 declaration so later stages see the expected state.
write_manifest "${DEST}" "${VIA_B}"
"${LXM_BIN}" apply "${TEST_DIR}/fleet.yaml" >/dev/null

info "Stage 3: foreign route conflict and override"
ip route add "${DEST_FOREIGN}" via 10.30.1.99
write_manifest "${DEST_FOREIGN}" "${VIA_A}"
set +e
out="$("${LXM_BIN}" plan "${TEST_DIR}/fleet.yaml" 2>&1)"
status=$?
set -e
[[ "${status}" -eq 3 ]] || fail "foreign-route conflict must exit 3, got ${status}: ${out}"
echo "${out}" | grep -q "refusing to hijack a foreign route" || fail "conflict message missing: ${out}"
pass "a foreign route on a declared destination is CONFIG_ERROR (exit 3)."

write_manifest "${DEST_FOREIGN}" "${VIA_A}" "" "true"
out="$("${LXM_BIN}" plan "${TEST_DIR}/fleet.yaml")"
echo "${out}" | grep -q "update_route ${DEST_FOREIGN}" || fail "override plan did not show update_route: ${out}"
"${LXM_BIN}" apply "${TEST_DIR}/fleet.yaml" >/dev/null
ip route show exact "${DEST_FOREIGN}" | grep -q "proto 88" || fail "override did not replace the foreign route with proto 88"
pass "override: true replaces the foreign route with the lxm proto tag."

info "Stage 4: delete managed orphan, leave unrelated routes alone"
ip route add 10.99.200.0/24 via 10.30.1.250 2>/dev/null || true
write_manifest "${DEST}" "${VIA_B}"
out="$("${LXM_BIN}" plan "${TEST_DIR}/fleet.yaml")"
echo "${out}" | grep -q "delete_route ${DEST_FOREIGN}" || fail "plan did not show delete_route: ${out}"
"${LXM_BIN}" apply "${TEST_DIR}/fleet.yaml" >/dev/null
if ip route show proto 88 | grep -qF "${DEST_FOREIGN}"; then
  fail "managed orphan was not deleted"
fi
if ! ip route show | grep -qF "10.99.200.0/24"; then
  fail "unrelated route was deleted"
fi
ip route del 10.99.200.0/24 >/dev/null 2>&1 || true
pass "delete removes only the lxm-managed route."

info "Stage 4b: entries-less host_routes block still deletes managed orphans (P0-3 regression)"
cat >"${TEST_DIR}/orphans.yaml" <<EOF
schema: lxm/config/v2
name: ${ANCHOR}
status: absent
hosts:
  lab: local
host_routes:
  proto: 88
  members:
    - lab
EOF
out="$("${LXM_BIN}" plan "${TEST_DIR}/orphans.yaml")"
echo "${out}" | grep -q "delete_route ${DEST}" || fail "entries-less block did not plan the orphan delete: ${out}"
"${LXM_BIN}" apply "${TEST_DIR}/orphans.yaml" >/dev/null
if [[ "$(managed_route_count)" != "0" ]]; then
  fail "entries-less block left managed routes behind: $(ip route show proto 88)"
fi
pass "an entries-less host_routes block deletes the undeclared managed route."

info "Stage 4c: unrelated hosts/ovs.hosts keys are not route observation scope (R2-P1-1)"
cat >"${TEST_DIR}/scope.yaml" <<EOF
schema: lxm/config/v2
name: ${ANCHOR}
status: absent
hosts:
  lab: local
ovs:
  hosts:
    ghostbox: ssh://root@127.0.0.1:1
host_routes:
  members:
    - lab
EOF
if ! out="$("${LXM_BIN}" plan "${TEST_DIR}/scope.yaml" 2>&1)"; then
  fail "an unreachable unrelated ovs.hosts key aborted the route plan: ${out}"
fi
echo "${out}" | grep -q "Host routes: .* on members lab" || fail "plan did not bound its route scope to lab: ${out}"
if echo "${out}" | grep -q "ghostbox"; then
  fail "the unrelated OVS-only host must not be route scope: ${out}"
fi
pass "an unrelated unreachable ovs.hosts key does not affect the route plan."

info "Stage 5: permission error classification"
write_manifest 10.99.15.0/24 "${VIA_A}"
SHIM_DIR="${TEST_DIR}/shim"
REAL_IP="$(command -v ip)"
mkdir -p "${SHIM_DIR}"
cat >"${SHIM_DIR}/ip" <<EOF
#!/usr/bin/env bash
case " \$* " in
  *" route add "*|*" route del "*|*" route replace "*)
    echo "RTNETLINK answers: Operation not permitted" >&2
    exit 2
    ;;
esac
exec "${REAL_IP}" "\$@"
EOF
chmod +x "${SHIM_DIR}/ip"
set +e
out="$(PATH="${SHIM_DIR}:${PATH}" "${LXM_BIN}" apply "${TEST_DIR}/fleet.yaml" 2>&1)"
status=$?
set -e
[[ "${status}" -eq 4 ]] || fail "permission failure must exit 4, got ${status}: ${out}"
echo "${out}" | grep -q "CAP_NET_ADMIN" || fail "permission hint missing: ${out}"
pass "permission failure is PROVIDER_ERROR (exit 4) with a CAP_NET_ADMIN hint."

pass "All local-transport host-route E2E checks passed."
