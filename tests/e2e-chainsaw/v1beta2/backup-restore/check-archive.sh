#!/usr/bin/env bash
# check-archive.sh <redisbackup> <kind> <shards>
#
# Validates a RedisBackup's archive in the test namespace's MinIO:
#   - manifest.json describes a <shards>-shard <kind> backup,
#   - the bucket holds exactly the files the manifest inventories, each at its
#     recorded size,
#   - every shard taken with appendonly=yes carries its AOF directory,
#   - the backup wrote one prefix (a retry loop would leave several).
# Prints one line per shard, then "archive ok".
set -euo pipefail

name=$1 kind=$2 shards=$3
mc() { kubectl -n "$NAMESPACE" exec mc -- mc "$@"; }

location=$(kubectl -n "$NAMESPACE" get redisbackup "$name" -o jsonpath='{.status.backupLocation}')
prefix=local/${location#s3://}
manifest=$(mc cat "$prefix/manifest.json")

jq -e --arg k "$kind" --argjson n "$shards" \
  '.version == 1 and .kind == $k and .shards == $n and (.perShard | length) == $n' <<<"$manifest" >/dev/null ||
  { echo "manifest does not describe a $shards-shard $kind: $manifest"; exit 1; }

inventoried=$(jq -r '.files | to_entries[] | "\(.key) \(.value)"' <<<"$manifest" | sort)
stored=$(mc ls -r --json "$prefix/" |
  jq -r 'select(.type == "file" and .key != "manifest.json") | "\(.key) \(.size)"' | sort)
if [ -z "$inventoried" ] || [ "$inventoried" != "$stored" ]; then
  echo "bucket does not match the manifest inventory"
  diff <(echo "$inventoried") <(echo "$stored") || true
  exit 1
fi

for aof in $(jq -r '.perShard | to_entries[] | select(.value.appendOnly) | "shard-\(.key)/data/\(.value.appendDirname)/"' <<<"$manifest"); do
  grep -q "^$aof" <<<"$inventoried" || { echo "missing AOF $aof"; exit 1; }
done

runs=$(mc ls "$(dirname "$prefix")/" | grep -c "$name-" || true)
[ "$runs" = 1 ] || { echo "expected one prefix for $name, found $runs"; exit 1; }

jq -r '.perShard | to_entries[] |
  "shard-\(.key) pod=\(.value.sourcePod) keys=\(.value.dbSize) exact=\(.value.dbSizeExact) slots=\((.value.slots // []) | join(","))"' <<<"$manifest"
echo "files=$(wc -l <<<"$inventoried")"
echo "archive ok"
