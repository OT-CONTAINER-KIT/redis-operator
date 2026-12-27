#!/usr/bin/env bash
# Renders the redis-operator Helm chart and asserts that the pdb values
# produce a valid PodDisruptionBudget, only when enabled with more than one
# replica. Requires only `helm` (no cluster needed).
set -euo pipefail

CHART_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../charts/redis-operator" && pwd)"
PDB_TEMPLATE="templates/poddisruptionbudget.yaml"

fail() { echo "FAIL: $1" >&2; exit 1; }
pass() { echo "PASS: $1"; }

render_pdb() {
  helm template pdb "$CHART_DIR" --namespace redis-operator --show-only "$PDB_TEMPLATE" "$@"
}

# Asserts the PDB template is skipped; any helm error other than
# "template not rendered" is a real failure.
assert_not_rendered() {
  local desc="$1"; shift
  local out
  if out="$(render_pdb "$@" 2>&1)"; then
    fail "PDB should not render: $desc"
  fi
  echo "$out" | grep -q "could not find template $PDB_TEMPLATE" \
    || fail "unexpected helm error ($desc): $out"
}

# --- PDB is not rendered unless enabled with more than one replica ---
assert_not_rendered "default values"
assert_not_rendered "pdb.enabled=true with a single replica" --set pdb.enabled=true
assert_not_rendered "replicas=2 without pdb.enabled" --set replicas=2
assert_not_rendered "pdb.enabled=false with replicas=2" --set pdb.enabled=false --set replicas=2
pass "PDB is skipped unless pdb.enabled=true and replicas > 1"

# --- enabled with more than one replica -> PDB with minAvailable: 1 by default ---
default_out="$(render_pdb --set pdb.enabled=true --set replicas=2)"
echo "$default_out" | grep -q '^kind: PodDisruptionBudget$'      || fail "should render a PodDisruptionBudget"
echo "$default_out" | grep -q '^apiVersion: policy/v1$'          || fail "PDB should use policy/v1"
echo "$default_out" | grep -q '^  namespace: redis-operator$'    || fail "PDB should set metadata.namespace"
echo "$default_out" | grep -q '^    matchLabels:'                || fail "PDB should define a selector"
echo "$default_out" | grep -q '^  minAvailable: 1$'              || fail "PDB should default to minAvailable: 1"
echo "$default_out" | grep -q 'maxUnavailable'                   && fail "default PDB must not set maxUnavailable" || true
echo "$default_out" | grep -q 'unhealthyPodEvictionPolicy'       && fail "default PDB must not set unhealthyPodEvictionPolicy" || true
pass "enabled PDB defaults to minAvailable: 1"

# --- selector matches the operator Deployment pod labels ---
deploy_out="$(helm template pdb "$CHART_DIR" --namespace redis-operator --set replicas=2 \
  --show-only templates/operator-deployment.yaml)"
selector="$(echo "$default_out" | awk '/^    matchLabels:/{f=1; next} f && /^      /{print; next} {f=0}' | sed 's/^ *//')"
[ -n "$selector" ] || fail "PDB selector should not be empty"
while IFS= read -r label; do
  echo "$deploy_out" | grep -qF "$label" || fail "PDB selector label '$label' not found on the operator Deployment"
done <<< "$selector"
pass "PDB selector matches the operator Deployment labels"

# --- custom minAvailable (integer, percentage, zero) ---
for v in 2 50% 0; do
  out="$(render_pdb --set pdb.enabled=true --set replicas=3 --set pdb.minAvailable="$v")"
  [ "$(echo "$out" | grep -c 'minAvailable')" -eq 1 ] || fail "minAvailable=$v should appear exactly once"
  echo "$out" | grep -q "^  minAvailable: $v\$"      || fail "minAvailable=$v should be rendered as-is"
  echo "$out" | grep -q 'maxUnavailable'             && fail "minAvailable=$v must not set maxUnavailable" || true
done
pass "custom minAvailable (integer, percentage, zero) is rendered as-is"

# --- custom maxUnavailable replaces the minAvailable default ---
for v in 1 25%; do
  out="$(render_pdb --set pdb.enabled=true --set replicas=3 --set pdb.maxUnavailable="$v")"
  echo "$out" | grep -q "^  maxUnavailable: $v\$" || fail "maxUnavailable=$v should be rendered as-is"
  echo "$out" | grep -q 'minAvailable'            && fail "maxUnavailable=$v must not set minAvailable" || true
done
pass "custom maxUnavailable is rendered without minAvailable"

# --- minAvailable and maxUnavailable together are rejected ---
if both_out="$(render_pdb --set pdb.enabled=true --set replicas=2 \
  --set pdb.minAvailable=1 --set pdb.maxUnavailable=1 2>&1)"; then
  fail "setting both minAvailable and maxUnavailable should make templating fail"
fi
echo "$both_out" | grep -q "You can't define both pdb.minAvailable and pdb.maxUnavailable" \
  || fail "unexpected helm error when setting both: $both_out"
pass "minAvailable and maxUnavailable together are rejected"

# --- unhealthyPodEvictionPolicy ---
for v in IfHealthyBudget AlwaysAllow; do
  out="$(render_pdb --set pdb.enabled=true --set replicas=2 --set pdb.unhealthyPodEvictionPolicy="$v")"
  echo "$out" | grep -q "^  unhealthyPodEvictionPolicy: $v\$" || fail "unhealthyPodEvictionPolicy=$v should be rendered"
done
pass "unhealthyPodEvictionPolicy is rendered when set"

echo "All PDB assertions passed."
