#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/../.."

check_pdb() {
  local chart=$1 values=$2 assertion=$3
  helm template test "charts/$chart" --show-only "templates/$chart.yaml" --set "$values" |
    yq -o=json | jq -e "$assertion" >/dev/null || {
      echo "Unexpected PDB for $chart with $values" >&2
      return 1
    }
}

roles="redisCluster.leader.pdb.enabled=true,redisCluster.follower.pdb.enabled=true"
check_pdb redis-cluster "$roles" \
  '.spec.redisLeader.pdb == {"enabled": true, "maxUnavailable": 1} and .spec.redisFollower.pdb == {"enabled": true, "maxUnavailable": 1}'
check_pdb redis-cluster "$roles,redisCluster.leader.pdb.maxUnavailable=0,redisCluster.follower.pdb.minAvailable=3" \
  '.spec.redisLeader.pdb == {"enabled": true, "maxUnavailable": 0} and .spec.redisFollower.pdb == {"enabled": true, "minAvailable": 3}'
check_pdb redis-cluster "$roles,redisCluster.leader.pdb.minAvailable=0,redisCluster.follower.pdb.maxUnavailable=1" \
  '.spec.redisLeader.pdb == {"enabled": true, "minAvailable": 0} and .spec.redisFollower.pdb == {"enabled": true, "maxUnavailable": 1}'

for chart in redis-replication redis-sentinel; do
  check_pdb "$chart" pdb.enabled=true '.spec.pdb == {"enabled": true, "minAvailable": 1}'
  check_pdb "$chart" pdb.enabled=true,pdb.maxUnavailable=0 '.spec.pdb == {"enabled": true, "maxUnavailable": 0}'
  check_pdb "$chart" pdb.enabled=true,pdb.minAvailable=null,pdb.maxUnavailable=null '.spec.pdb == {"enabled": true}'
  check_pdb "$chart" pdb.enabled=true,pdb.minAvailable=0 '.spec.pdb == {"enabled": true, "minAvailable": 0}'
done
