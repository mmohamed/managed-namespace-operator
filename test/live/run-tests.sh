#!/usr/bin/env bash
#
# Live test suite for the managed-namespace operator.
#
# Runs against a real Kubernetes cluster (default: current kubectl context,
# e.g. docker-desktop) and exercises every feature end-to-end: validating
# webhook, namespace lifecycle, resource application, PSS strictest-wins,
# callbacks (delivery, retries, timeout, only-once), configuration propagation,
# suspended configs, unmanaged resource detection, ignoreOnError best-effort
# resources, finalizer cleanup and metrics.
#
# Usage:
#   ./test/live/run-tests.sh
#   KUBE_CONTEXT=docker-desktop ./test/live/run-tests.sh
#
# See test/live/README.md for prerequisites and scenario details.
#
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
FIXTURES="${SCRIPT_DIR}/fixtures"
OPERATOR_NS="${OPERATOR_NS:-managed-namespace-system}"
MN_CR="managednamespace.operator.medinvention.io"
SINK_URL="http://callback-sink.${OPERATOR_NS}.svc.cluster.local:8080"
CLIENT_POD="mn-sink-client"

if [ -n "${KUBE_CONTEXT:-}" ]; then
  KUBECTL=(kubectl --context "${KUBE_CONTEXT}")
else
  KUBECTL=(kubectl)
fi

PASS=0
FAIL=0
FAILED_SCENARIOS=()

# ----- output helpers -----------------------------------------------------
c_green()  { printf '\033[32m%s\033[0m\n' "$1"; }
c_red()    { printf '\033[31m%s\033[0m\n' "$1"; }
c_blue()   { printf '\033[34m%s\033[0m\n' "$1"; }
c_yellow() { printf '\033[33m%s\033[0m\n' "$1"; }
pass() { PASS=$((PASS+1)); c_green "  PASS: $1"; }
fail() { FAIL=$((FAIL+1)); FAILED_SCENARIOS+=("$1"); c_red "  FAIL: $1"; [ -n "${2:-}" ] && c_red "        $2"; }
section() { c_blue ""; c_blue "== $1 =="; }

# ----- kubectl helpers ----------------------------------------------------
mn_condition() { # <name> <type> -> status string or empty
  "${KUBECTL[@]}" get "$MN_CR" "$1" -o jsonpath="{.status.conditions[?(@.type=='$2')].status}" 2>/dev/null || true
}
mn_exists()  { "${KUBECTL[@]}" get "$MN_CR" "$1" >/dev/null 2>&1; }
ns_exists()  { "${KUBECTL[@]}" get namespace "$1" >/dev/null 2>&1; }
obj_exists() { # <kind> <name> [namespace]  (empty namespace => cluster-scoped)
  local ns="${3:-default}"
  if [ -z "$ns" ]; then
    "${KUBECTL[@]}" get "$1" "$2" >/dev/null 2>&1
  else
    "${KUBECTL[@]}" get "$1" "$2" -n "$ns" >/dev/null 2>&1
  fi
}

# wait until a poll predicate (bash expression evaluated via eval) is true
poll() { # <timeout_s> <interval_s> <bash-expression>
  local timeout="$1" interval="$2" expr="$3"
  local deadline=$(( $(date +%s) + timeout ))
  while [ "$(date +%s)" -lt "$deadline" ]; do
    if eval "$expr" >/dev/null 2>&1; then return 0; fi
    sleep "$interval"
  done
  return 1
}

# wait until an MN status condition equals the expected value
wait_condition() { # <name> <type> <expected> [timeout]
  local name="$1" type="$2" want="$3" timeout="${4:-80}" interval=2
  local deadline=$(( $(date +%s) + timeout ))
  while [ "$(date +%s)" -lt "$deadline" ]; do
    [ "$(mn_condition "$name" "$type")" = "$want" ] && return 0
    sleep "$interval"
  done
  return 1
}

# wait until the sink reports the expected count for a path
wait_sink_count() { # <path> <expected> [timeout]
  local path="$1" want="$2" timeout="${3:-60}" interval=2
  local deadline=$(( $(date +%s) + timeout ))
  while [ "$(date +%s)" -lt "$deadline" ]; do
    [ "$(sink_count "$path")" = "$want" ] && return 0
    sleep "$interval"
  done
  return 1
}

apply_ok() { # <desc> <file>
  local err
  if err="$("${KUBECTL[@]}" apply -f "$2" 2>&1)"; then pass "$1"; else fail "$1" "$(echo "$err" | head -c 240 | tr '\n' ' ')"; fi
}
apply_rejected() { # <desc> <file>
  local err
  if err="$("${KUBECTL[@]}" apply -f "$2" 2>&1)"; then
    fail "$1" "expected admission rejection, but apply succeeded"
    "${KUBECTL[@]}" delete -f "$2" --ignore-not-found >/dev/null 2>&1 || true
  else
    pass "$1"
  fi
}

delete_all_mns() { "${KUBECTL[@]}" delete "$MN_CR" --all >/dev/null 2>&1 || true; }
wait_no_mns() {
  if ! poll 120 2 "! ${KUBECTL[*]} get $MN_CR --all -o name 2>/dev/null | grep -q ."; then
    c_red "  WARNING: ManagedNamespaces did not drain; residual state may affect count-sensitive tests"
    "${KUBECTL[@]}" get "$MN_CR" 2>/dev/null || true
    return 1
  fi
  return 0
}

sink_count() { # <path>
  local out
  out="$("${KUBECTL[@]}" exec -n "${OPERATOR_NS}" "$CLIENT_POD" -- curl -s "${SINK_URL}/count" 2>/dev/null || true)"
  local v
  v="$(echo "$out" | grep -E "^$1=" | cut -d= -f2 | head -1)"
  echo "${v:-0}"
}
sink_reset() { "${KUBECTL[@]}" exec -n "${OPERATOR_NS}" "$CLIENT_POD" -- curl -s "${SINK_URL}/reset" >/dev/null 2>&1 || true; }

# ---------------------------------------------------------------------------
preflight() {
  section "Pre-flight"
  if ! "${KUBECTL[@]}" cluster-info >/dev/null 2>&1; then
    c_red "Cannot reach a Kubernetes cluster. Aborting."; exit 2
  fi
  c_yellow "kubectl context: $("${KUBECTL[@]}" config current-context 2>/dev/null)"
  if ! "${KUBECTL[@]}" get deployment managed-namespace-controller-manager -n "${OPERATOR_NS}" >/dev/null 2>&1; then
    c_red "Operator not deployed in '${OPERATOR_NS}'. Run: make deploy IMG=medinvention/managed-namespace:dev"; exit 2
  fi
  "${KUBECTL[@]}" apply -f "${SCRIPT_DIR}/../../docs/least-privilege-rbac.yaml" >/dev/null 2>&1 || true
  "${KUBECTL[@]}" apply -f "${FIXTURES}/metrics-reader-binding.yaml" >/dev/null 2>&1 || true
  pass "cluster reachable, operator deployed, test RBAC applied"
}

phase_sink() {
  section "Phase 1: callback sink + client"
  # Rebuild the sink image so the runner always tests against current sink code.
  if command -v docker >/dev/null 2>&1; then
    if docker build -q -t mn-callback-sink:live -f "${SCRIPT_DIR}/sink/Dockerfile" "${SCRIPT_DIR}/sink" >/dev/null 2>&1; then
      c_yellow "  (sink image rebuilt)"
      SINK_REBUILT=1
    fi
  fi
  "${KUBECTL[@]}" apply -f "${FIXTURES}/callback-sink.yaml" >/dev/null
  if [ "${SINK_REBUILT:-0}" = "1" ]; then
    "${KUBECTL[@]}" rollout restart deployment/callback-sink -n "${OPERATOR_NS}" >/dev/null 2>&1 || true
  fi
  poll 120 2 "${KUBECTL[*]} wait --for=condition=Available deployment/callback-sink -n ${OPERATOR_NS} --timeout=100s" \
    && pass "callback sink available" || fail "callback sink available"
  # persistent curl client used to query the sink
  "${KUBECTL[@]}" delete pod -n "${OPERATOR_NS}" "$CLIENT_POD" --ignore-not-found >/dev/null 2>&1 || true
  "${KUBECTL[@]}" run "$CLIENT_POD" -n "${OPERATOR_NS}" --image=curlimages/curl:latest --restart=Never --command -- sleep 36000 >/dev/null 2>&1
  poll 120 2 "${KUBECTL[*]} wait --for=condition=Ready pod/${CLIENT_POD} -n ${OPERATOR_NS} --timeout=100s" \
    && pass "curl client pod ready" || fail "curl client pod ready"
}

phase_webhook() {
  section "Phase 2: validating webhook (admission)"
  apply_rejected "webhook rejects invalid YAML content" "${FIXTURES}/mnc-invalid-yaml.yaml"
  apply_rejected "webhook rejects invalid PSS level"    "${FIXTURES}/mnc-invalid-pss.yaml"
  apply_rejected "webhook rejects non-HTTP callback URI" "${FIXTURES}/mnc-invalid-uri.yaml"
  apply_ok       "webhook accepts a valid configuration"  "${FIXTURES}/mnc-basic.yaml"
}

phase_core_lifecycle() {
  section "Phase 3: core lifecycle"
  delete_all_mns; wait_no_mns
  "${KUBECTL[@]}" apply -f "${FIXTURES}/mn-basic.yaml" >/dev/null
  "${KUBECTL[@]}" apply -f "${FIXTURES}/mnc-pss-conflict.yaml" >/dev/null

  wait_condition live-alice Available True && pass "ManagedNamespace live-alice -> Available" || fail "ManagedNamespace live-alice -> Available"
  poll 60 2 "ns_exists live-alice" && pass "Namespace live-alice created" || fail "Namespace live-alice created"

  local referred
  referred="$("${KUBECTL[@]}" get namespace live-alice -o jsonpath='{.metadata.annotations.managednamespace\.operator\.medinvention\.io/referred-to}' 2>/dev/null)"
  [ "$referred" = "live-alice" ] && pass "namespace referred-to annotation" || fail "namespace referred-to annotation (got '${referred}')"

  local fin
  fin="$("${KUBECTL[@]}" get "$MN_CR" live-alice -o jsonpath='{.metadata.finalizers}' 2>/dev/null)"
  echo "$fin" | grep -q finalizer && pass "ManagedNamespace finalizer present" || fail "ManagedNamespace finalizer present (got '$fin')"

  local enforce
  enforce="$("${KUBECTL[@]}" get namespace live-alice -o jsonpath='{.metadata.labels.pod-security\.kubernetes\.io/enforce}' 2>/dev/null)"
  [ "$enforce" = "restricted" ] && pass "PSS strictest level wins (enforce=restricted)" || fail "PSS strictest level wins (enforce='${enforce}')"

  # the controller labels managed namespaces so the operator's NetworkPolicy
  # can deny ingress from user namespaces
  local userNs
  userNs="$("${KUBECTL[@]}" get namespace live-alice -o jsonpath='{.metadata.labels.managednamespace\.operator\.medinvention\.io/user-namespace}' 2>/dev/null)"
  [ "$userNs" = "true" ] && pass "managed namespace labeled user-namespace=true" || fail "managed namespace labeled user-namespace=true (got '${userNs}')"

  poll 60 2 "obj_exists rolebinding admin-rolebinding-live-alice live-alice live-alice" \
    && pass "managed RoleBinding created" || fail "managed RoleBinding created"
  poll 60 2 "obj_exists clusterrole mn-node-role-live-alice '' ''" \
    && pass "managed cluster-scoped ClusterRole created" || fail "managed cluster-scoped ClusterRole created"

  local dbname
  dbname="$("${KUBECTL[@]}" get configmap mn-configmap-live-alice -n default -o jsonpath='{.data.dbname}' 2>/dev/null)"
  [ "$dbname" = "dbname-live-alice" ] && pass "__TARGET__ slug substituted" || fail "__TARGET__ slug substituted (got '${dbname}')"

  local owner
  owner="$("${KUBECTL[@]}" get configmap mn-configmap-live-alice -n default -o jsonpath='{.metadata.ownerReferences[0].kind}' 2>/dev/null)"
  [ "$owner" = "ManagedNamespace" ] && pass "managed resource ownerReference set" || fail "managed resource ownerReference set (got '${owner}')"

  # suspended configuration must be ignored
  "${KUBECTL[@]}" apply -f "${FIXTURES}/mnc-suspended.yaml" >/dev/null
  poll 40 2 "! obj_exists configmap should-not-exist-live-alice live-alice live-alice" \
    && pass "suspended configuration ignored" || fail "suspended configuration ignored"
  "${KUBECTL[@]}" delete -f "${FIXTURES}/mnc-suspended.yaml" >/dev/null 2>&1 || true
}

phase_propagation() {
  section "Phase 4: configuration propagation (MNC watch)"
  "${KUBECTL[@]}" delete -f "${FIXTURES}/mnc-propagation.yaml" --ignore-not-found >/dev/null 2>&1 || true
  poll 40 2 "! obj_exists configmap propagated-live-alice live-alice live-alice"
  "${KUBECTL[@]}" apply -f "${FIXTURES}/mnc-propagation.yaml" >/dev/null
  poll 90 2 "obj_exists configmap propagated-live-alice live-alice live-alice" \
    && pass "new MNC propagates to existing ManagedNamespace" || fail "new MNC propagates to existing ManagedNamespace"
  local target
  target="$("${KUBECTL[@]}" get configmap propagated-live-alice -n live-alice -o jsonpath='{.data.target}' 2>/dev/null)"
  [ "$target" = "live-alice" ] && pass "propagated resource __TARGET__ substituted" || fail "propagated resource __TARGET__ substituted (got '${target}')"
}

phase_callbacks() {
  section "Phase 5: callback behaviors"
  delete_all_mns; wait_no_mns

  # 5a only-once
  sink_reset
  "${KUBECTL[@]}" apply -f "${FIXTURES}/mnc-callback-only-once.yaml" >/dev/null
  "${KUBECTL[@]}" apply -f - <<'EOF' >/dev/null
apiVersion: operator.medinvention.io/v1alpha1
kind: ManagedNamespace
metadata:
  name: live-cb-once
  labels: {live-test: cb}
EOF
  wait_sink_count /once 1 60 && pass "onlyOnChange fired once" || fail "onlyOnChange fired once (count=$(sink_count /once))"
  local i
  for i in 1 2 3; do "${KUBECTL[@]}" label "$MN_CR" live-cb-once touch="$i" --overwrite >/dev/null 2>&1 || true; sleep 2; done
  sleep 3
  [ "$(sink_count /once)" = "1" ] && pass "onlyOnChange stays at 1 after re-reconciles" || fail "onlyOnChange stays at 1 (count=$(sink_count /once))"
  "${KUBECTL[@]}" delete "$MN_CR" live-cb-once >/dev/null 2>&1 || true
  "${KUBECTL[@]}" delete -f "${FIXTURES}/mnc-callback-only-once.yaml" >/dev/null 2>&1 || true

  # 5b flaky retries
  delete_all_mns; wait_no_mns
  sink_reset
  "${KUBECTL[@]}" apply -f "${FIXTURES}/mnc-callback-flaky.yaml" >/dev/null
  "${KUBECTL[@]}" apply -f - <<'EOF' >/dev/null
apiVersion: operator.medinvention.io/v1alpha1
kind: ManagedNamespace
metadata:
  name: live-cb-flaky
  labels: {live-test: cb}
EOF
  wait_condition live-cb-flaky Available True 90 && pass "flaky callback retried -> MN Available" || fail "flaky callback retried -> MN Available"
  # The sink fails the first 2 requests to /flaky; a successful MN therefore
  # proves at least 3 attempts occurred. The exact count depends on how many
  # reconciliations happened (callbacks fire on every reconciliation by design).
  local flaky
  flaky="$(sink_count /flaky)"
  [ "$flaky" -ge 3 ] 2>/dev/null && pass "flaky endpoint got >= 3 attempts (count=$flaky)" || fail "flaky endpoint got >= 3 attempts (count=$flaky)"
  "${KUBECTL[@]}" delete "$MN_CR" live-cb-flaky >/dev/null 2>&1 || true
  "${KUBECTL[@]}" delete -f "${FIXTURES}/mnc-callback-flaky.yaml" >/dev/null 2>&1 || true

  # 5c failing callback -> Degraded -> recovery
  delete_all_mns; wait_no_mns
  "${KUBECTL[@]}" apply -f "${FIXTURES}/mnc-callback-fail.yaml" >/dev/null
  "${KUBECTL[@]}" apply -f - <<'EOF' >/dev/null
apiVersion: operator.medinvention.io/v1alpha1
kind: ManagedNamespace
metadata:
  name: live-cb-fail
  labels: {live-test: cb}
EOF
  wait_condition live-cb-fail Degraded True 60 && pass "failing callback -> MN Degraded" || fail "failing callback -> MN Degraded (cond='$(mn_condition live-cb-fail Degraded)')"
  "${KUBECTL[@]}" delete -f "${FIXTURES}/mnc-callback-fail.yaml" >/dev/null 2>&1 || true
  wait_condition live-cb-fail Available True 90 && pass "MN recovers -> Available after config removed" || fail "MN recovers -> Available after config removed"
  [ -z "$(mn_condition live-cb-fail Degraded)" ] && pass "stale Degraded cleared on recovery" || fail "stale Degraded cleared (still '$(mn_condition live-cb-fail Degraded)')"
  "${KUBECTL[@]}" delete "$MN_CR" live-cb-fail >/dev/null 2>&1 || true

  # 5d timeout
  delete_all_mns; wait_no_mns
  "${KUBECTL[@]}" apply -f "${FIXTURES}/mnc-callback-timeout.yaml" >/dev/null
  "${KUBECTL[@]}" apply -f - <<'EOF' >/dev/null
apiVersion: operator.medinvention.io/v1alpha1
kind: ManagedNamespace
metadata:
  name: live-cb-timeout
  labels: {live-test: cb}
EOF
  wait_condition live-cb-timeout Degraded True 60 && pass "callback timeout -> MN Degraded" || fail "callback timeout -> MN Degraded"
  "${KUBECTL[@]}" delete "$MN_CR" live-cb-timeout >/dev/null 2>&1 || true
  "${KUBECTL[@]}" delete -f "${FIXTURES}/mnc-callback-timeout.yaml" >/dev/null 2>&1 || true
}

phase_unmanaged() {
  section "Phase 6: unmanaged resource detection"
  delete_all_mns; wait_no_mns
  "${KUBECTL[@]}" apply -f "${FIXTURES}/unmanaged-clusterrole.yaml" >/dev/null
  "${KUBECTL[@]}" apply -f "${FIXTURES}/mnc-unmanaged.yaml" >/dev/null
  "${KUBECTL[@]}" apply -f - <<'EOF' >/dev/null
apiVersion: operator.medinvention.io/v1alpha1
kind: ManagedNamespace
metadata:
  name: live-unmanaged
  labels: {live-test: unmanaged}
EOF
  wait_condition live-unmanaged Degraded True 60 && pass "foreign resource detected -> Degraded" || fail "foreign resource detected -> Degraded (cond='$(mn_condition live-unmanaged Degraded)')"
  "${KUBECTL[@]}" delete "$MN_CR" live-unmanaged >/dev/null 2>&1 || true
  "${KUBECTL[@]}" delete -f "${FIXTURES}/mnc-unmanaged.yaml" >/dev/null 2>&1 || true
  "${KUBECTL[@]}" delete -f "${FIXTURES}/unmanaged-clusterrole.yaml" >/dev/null 2>&1 || true

  # 6b: an MN whose name matches an existing unmanaged namespace must surface
  # the conflict in its status (Degraded) instead of being silently ignored
  "${KUBECTL[@]}" create namespace live-shadow >/dev/null 2>&1 || true
  "${KUBECTL[@]}" apply -f - <<'EOF' >/dev/null
apiVersion: operator.medinvention.io/v1alpha1
kind: ManagedNamespace
metadata:
  name: live-shadow
  labels: {live-test: shadow}
EOF
  wait_condition live-shadow Degraded True 60 && pass "MN shadowing an unmanaged namespace -> Degraded" || fail "MN shadowing an unmanaged namespace -> Degraded (cond='$(mn_condition live-shadow Degraded)')"
  # guard: deleting the shadowing MN must complete (finalizer removed) but
  # must NOT delete the foreign namespace
  "${KUBECTL[@]}" delete "$MN_CR" live-shadow >/dev/null 2>&1 || true
  poll 90 2 "! mn_exists live-shadow" && pass "shadowing MN deletion completes (finalizer removed)" || fail "shadowing MN deletion completes (finalizer removed)"
  poll 10 1 "ns_exists live-shadow" && pass "foreign namespace survives MN deletion" || fail "foreign namespace survives MN deletion"
  # recovery: recreate the MN, then remove the foreign namespace so the
  # operator takes over
  "${KUBECTL[@]}" apply -f - <<'EOF' >/dev/null
apiVersion: operator.medinvention.io/v1alpha1
kind: ManagedNamespace
metadata:
  name: live-shadow
  labels: {live-test: shadow}
EOF
  "${KUBECTL[@]}" delete namespace live-shadow >/dev/null 2>&1 || true
  wait_condition live-shadow Available True 90 && pass "foreign namespace removed -> MN recovers -> Available" || fail "foreign namespace removed -> MN recovers -> Available (cond='$(mn_condition live-shadow Available)')"
  [ -z "$(mn_condition live-shadow Degraded)" ] && pass "stale Degraded cleared on recovery" || fail "stale Degraded cleared on recovery (still '$(mn_condition live-shadow Degraded)')"
  "${KUBECTL[@]}" delete "$MN_CR" live-shadow >/dev/null 2>&1 || true
  poll 90 2 "! ns_exists live-shadow" && pass "namespace removed after MN deletion" || fail "namespace removed after MN deletion"
}

phase_ignore_on_error() {
  section "Phase 7: ignoreOnError (best-effort resources)"
  delete_all_mns; wait_no_mns
  "${KUBECTL[@]}" delete -f "${FIXTURES}/mnc-ignore-on-error.yaml" --ignore-not-found >/dev/null 2>&1 || true
  "${KUBECTL[@]}" apply -f "${FIXTURES}/mnc-ignore-on-error.yaml" >/dev/null
  "${KUBECTL[@]}" apply -f - <<'EOF' >/dev/null
apiVersion: operator.medinvention.io/v1alpha1
kind: ManagedNamespace
metadata:
  name: live-ignore
  labels: {live-test: ignore}
EOF
  wait_condition live-ignore Available True 90 && pass "MN with an unappliable resource -> Available" || fail "MN with an unappliable resource -> Available (cond='$(mn_condition live-ignore Available)')"
  [ -z "$(mn_condition live-ignore Degraded)" ] && pass "error absorbed: no Degraded condition" || fail "error absorbed: no Degraded condition (still '$(mn_condition live-ignore Degraded)')"
  local ready
  ready="$("${KUBECTL[@]}" get "$MN_CR" live-ignore -o jsonpath='{.status.resourcesReady}' 2>/dev/null)"
  [ "${ready:-0}" -ge 1 ] 2>/dev/null && pass "resourcesReady counts applied resources only (=$ready)" || fail "resourcesReady counts applied resources only (got '${ready:-}')"
  poll 60 2 "obj_exists configmap mn-ignore-cm-live-ignore live-ignore live-ignore" \
    && pass "valid sibling resource still applied" || fail "valid sibling resource still applied"
  poll 60 2 "${KUBECTL[*]} -n ${OPERATOR_NS} get events --field-selector involvedObject.name=live-ignore,reason=ResourceIgnored -o name 2>/dev/null | grep -q ." \
    && pass "Warning ResourceIgnored event emitted in the operator namespace" || fail "Warning ResourceIgnored event emitted in the operator namespace"
  "${KUBECTL[@]}" delete "$MN_CR" live-ignore >/dev/null 2>&1 || true
  "${KUBECTL[@]}" delete -f "${FIXTURES}/mnc-ignore-on-error.yaml" >/dev/null 2>&1 || true
}

phase_deletion() {
  section "Phase 8: deletion / finalizer / GC"
  delete_all_mns; wait_no_mns
  "${KUBECTL[@]}" apply -f "${FIXTURES}/mn-basic.yaml" >/dev/null
  poll 60 2 "ns_exists live-alice"
  "${KUBECTL[@]}" delete "$MN_CR" live-alice >/dev/null 2>&1 || true
  poll 90 2 "! ns_exists live-alice" && pass "namespace removed after MN deletion" || fail "namespace removed after MN deletion"
  poll 60 2 "! obj_exists clusterrole mn-node-role-live-alice '' ''" && pass "managed ClusterRole GC'd" || fail "managed ClusterRole GC'd"
  "${KUBECTL[@]}" delete -f "${FIXTURES}/mn-basic.yaml" --ignore-not-found >/dev/null 2>&1 || true
}

phase_metrics() {
  section "Phase 9: metrics endpoint"
  local token body pf_pid
  token="$("${KUBECTL[@]}" create token managed-namespace-controller-manager -n "${OPERATOR_NS}" 2>/dev/null)"
  if [ -z "$token" ]; then fail "metrics: cannot create SA token"; return; fi
  "${KUBECTL[@]}" -n "${OPERATOR_NS}" port-forward svc/managed-namespace-controller-manager-metrics-service 28443:8443 >/dev/null 2>&1 &
  pf_pid=$!
  sleep 4
  body="$(curl -sk -H "Authorization: Bearer ${token}" https://127.0.0.1:28443/metrics 2>/dev/null)"
  kill "$pf_pid" >/dev/null 2>&1 || true
  echo "$body" | grep -q "managednamespace_reconcile_total" && pass "metrics: reconcile_total exposed" || fail "metrics: reconcile_total exposed"
  echo "$body" | grep -q "managednamespace_callbacks_total" && pass "metrics: callbacks_total exposed" || fail "metrics: callbacks_total exposed"
}

phase_networkpolicy() {
  section "Phase 10: network isolation (NetworkPolicy)"
  # Structural check: the chart deploys a NetworkPolicy (networkPolicy.enable,
  # default true) denying ingress from user namespaces. Enforcement depends on
  # the CNI (Docker Desktop and kind before v0.24 do not enforce it), so this
  # phase verifies the policy object itself, not the enforcement.
  local np="managed-namespace-deny-user-namespace-ingress"
  if "${KUBECTL[@]}" -n "${OPERATOR_NS}" get networkpolicy "$np" >/dev/null 2>&1; then
    pass "NetworkPolicy ${np} present in ${OPERATOR_NS}"
  else
    fail "NetworkPolicy ${np} present in ${OPERATOR_NS}"
    return
  fi

  local ptypes
  ptypes="$("${KUBECTL[@]}" -n "${OPERATOR_NS}" get networkpolicy "$np" -o jsonpath='{.spec.policyTypes[*]}' 2>/dev/null)"
  echo "$ptypes" | grep -qw "Ingress" && pass "policyTypes includes Ingress" || fail "policyTypes includes Ingress (got '${ptypes}')"

  # allow-list semantics: ingress is allowed from namespaces that do NOT carry
  # the user-namespace label (monitoring and system namespaces are kept)
  local key operator
  key="$("${KUBECTL[@]}" -n "${OPERATOR_NS}" get networkpolicy "$np" -o jsonpath='{.spec.ingress[0].from[0].namespaceSelector.matchExpressions[0].key}' 2>/dev/null)"
  operator="$("${KUBECTL[@]}" -n "${OPERATOR_NS}" get networkpolicy "$np" -o jsonpath='{.spec.ingress[0].from[0].namespaceSelector.matchExpressions[0].operator}' 2>/dev/null)"
  if [ "$key" = "managednamespace.operator.medinvention.io/user-namespace" ] && [ "$operator" = "DoesNotExist" ]; then
    pass "ingress allow-list: namespaces without the user-namespace label"
  else
    fail "ingress allow-list: namespaces without the user-namespace label (key='${key}' operator='${operator}')"
  fi

  # the API server and the kubelet have no namespace: the webhook and health
  # ports need their own rule, which must never open the metrics port
  local ports
  ports="$("${KUBECTL[@]}" -n "${OPERATOR_NS}" get networkpolicy "$np" -o jsonpath='{.spec.ingress[1].ports[*].port}' 2>/dev/null)"
  [ "$ports" = "9443 8081" ] && pass "webhook and health ports reachable by the API server and the kubelet" || fail "webhook and health ports reachable by the API server and the kubelet (got '${ports}')"

  # the controller must label the namespaces it creates: the policy selector
  # relies on it. Create a throwaway ManagedNamespace and check its namespace.
  "${KUBECTL[@]}" apply -f - <<'EOF' >/dev/null 2>&1
apiVersion: operator.medinvention.io/v1alpha1
kind: ManagedNamespace
metadata:
  name: live-netpol
  labels: {live-test: netpol}
EOF
  poll 40 2 "${KUBECTL[*]} get namespace live-netpol -o jsonpath='{.metadata.labels.managednamespace\.operator\.medinvention\.io/user-namespace}' 2>/dev/null | grep -q '^true$'" \
    && pass "namespace created by the controller is labeled user-namespace=true" || fail "namespace created by the controller is labeled user-namespace=true"
  "${KUBECTL[@]}" delete "$MN_CR" live-netpol --ignore-not-found >/dev/null 2>&1 || true
}

cleanup() {
  "${KUBECTL[@]}" delete pod -n "${OPERATOR_NS}" "$CLIENT_POD" --ignore-not-found >/dev/null 2>&1 || true
  delete_all_mns
  # remove the cluster-scoped configurations applied by the suite
  "${KUBECTL[@]}" delete mnc live-basic live-pss-privileged live-pss-restricted live-propagation live-ignore --ignore-not-found >/dev/null 2>&1 || true
}

main() {
  c_blue "=================================================="
  c_blue " managed-namespace operator - live test suite"
  c_blue "=================================================="
  preflight
  phase_sink
  phase_webhook
  phase_core_lifecycle
  phase_propagation
  phase_callbacks
  phase_unmanaged
  phase_ignore_on_error
  phase_deletion
  phase_metrics
  phase_networkpolicy
  cleanup

  c_blue ""
  c_yellow " RESULTS: ${PASS} passed, ${FAIL} failed"
  if [ "$FAIL" -gt 0 ]; then
    c_red " Failed scenarios:"
    local s
    for s in "${FAILED_SCENARIOS[@]}"; do c_red "   - $s"; done
    c_blue "=================================================="
    exit 1
  fi
  c_green " ALL LIVE TESTS PASSED"
  c_blue "=================================================="
}

main "$@"
