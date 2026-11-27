#!/usr/bin/env bash
# Creates, watches and deletes a batch of test clusters through the vmk-engine API.
#
# Usage:
#   hack/load-test-clusters.sh create --start-ip 10.0.0.100 [--mocks N] [options]
#   hack/load-test-clusters.sh mock --source lt-000 [options]
#   hack/load-test-clusters.sh scale --run-id ID [--count N] [--mocks N] [--start-ip IP]
#   hack/load-test-clusters.sh status [--run-id ID]
#   hack/load-test-clusters.sh delete [--run-id ID]
#
# Every cluster is tagged `loadtest=<run id>` so that status and delete only touch
# the clusters of this test. Each cluster needs its own control plane IP: the IPs
# are allocated consecutively from --start-ip.
#
# `mock` copies one real cluster into paused CAPI objects instead of creating VMs:
# the mocks reuse its kubeconfig, so every workload read reaches the real cluster.
# `create --mocks N` does both: --count real clusters, then N mocks spread over them.

set -Eeuo pipefail

VMK_URL="${VMK_URL:-http://127.0.0.1:8080}"
COUNT=""
PREFIX=""
RUN_ID="${RUN_ID:-}"
SOURCE=""
MOCKS=""
WAIT_TIMEOUT=1800
NAMESPACE="default"
MOCK_RUN_LABEL="vmk.vates.tech/mock-run"
MOCK_OF_LABEL="vmk.vates.tech/mock-of"
START_IP=""
K8S_VERSION=""
CP_REPLICAS=""
WORKER_REPLICAS=""
PARALLEL=10
BATCH=50
BATCH_PAUSE=5
DRY_RUN=false
TAG_NAME="loadtest"
# vmk names the VMs <prefix><cluster>-cp-<id> and <prefix><cluster>-worker-<id>.
VM_NAME_PREFIX="loadtest-"

usage() {
  cat >&2 <<EOF
Usage: $0 <create|mock|scale|status|delete> [options]

Commands:
  create                create --count real clusters through the vmk-engine API, then
                        --mocks mocks of them
  mock                  copy --source into paused clusters with kubectl, without VMs
  scale                 set the number of real clusters (--count) and mocks (--mocks) of
                        --run-id, keeping the mocks spread evenly over the real clusters
  status                follow the test clusters through the vmk-engine API
  delete                delete the test clusters through the vmk-engine API

Options:
  --url URL             vmk-engine base URL (default: \$VMK_URL or $VMK_URL)
  --count N             number of real clusters, or of mocks for mock (default: 100,
                        unchanged for scale)
  --mocks N             mocks spread evenly over the real clusters (default: 0,
                        unchanged for scale)
  --prefix NAME         cluster name prefix: <prefix>-000, <prefix>-001… (default: lt,
                        or mock for mock, or the run's for scale)
  --run-id ID           value of the '$TAG_NAME' tag (default: the source's for mock,
                        date for create, all runs otherwise)
  --source NAME         real cluster copied by mock (required for mock)
  --namespace NS        namespace of the CAPI resources (default: $NAMESPACE)
  --start-ip IP         first control plane IP, incremented for each new real cluster
                        (required for create, and for scale when it adds real clusters)
  --version X.Y.Z       Kubernetes version (default: latest available, or the run's for scale)
  --cp-replicas N       control plane machines per cluster (default: 1, or the run's for scale)
  --worker-replicas N   worker machines per cluster (default: 1, or the run's for scale)
  --parallel N          concurrent API requests (default: $PARALLEL)
  --batch N             mocks written per kubectl request (default: $BATCH)
  --batch-pause SEC     pause between two batches of mocks, for etcd (default: $BATCH_PAUSE)
  --wait-timeout SEC    wait for new real clusters before mocking them (default: $WAIT_TIMEOUT)
  --dry-run             print the requests or manifests without sending them
EOF
  exit 1
}

die() {
  echo "$*" >&2
  exit 1
}

require_command() {
  command -v "$1" >/dev/null 2>&1 || die "Required command not found: $1"
}

require_positive_int() {
  [[ "$2" =~ ^[1-9][0-9]*$ ]] || die "$1 must be a positive integer, got '$2'."
}

ip_to_int() {
  local a b c d octet
  [[ "$1" =~ ^[0-9]{1,3}(\.[0-9]{1,3}){3}$ ]] || die "Invalid IPv4 address: '$1'."
  IFS=. read -r a b c d <<<"$1"
  for octet in "$a" "$b" "$c" "$d"; do
    ((10#$octet <= 255)) || die "Invalid IPv4 address: '$1'."
  done
  # 10# forces base 10, otherwise an octet such as 010 is read as octal.
  local value=$((10#$a * 256 ** 3 + 10#$b * 256 ** 2 + 10#$c * 256 + 10#$d))
  echo "$value"
}

int_to_ip() {
  local value=$1
  local a=$((value / 256 ** 3 % 256))
  local b=$((value / 256 ** 2 % 256))
  local c=$((value / 256 % 256))
  local d=$((value % 256))
  echo "$a.$b.$c.$d"
}

# Prints the HTTP status code on stdout and the body in the file given as $1.
api() {
  local body_file=$1 method=$2 path=$3
  shift 3
  curl --silent --show-error --connect-timeout 10 --max-time 120 \
    --output "$body_file" --write-out '%{http_code}' --request "$method" "${VMK_URL}${path}" "$@"
}

latest_version() {
  curl --silent --show-error --fail "${VMK_URL}/kubernetes/versions-available" |
    jq -r '[.[].releases[]] | .[]' | sort -V | tail -n 1
}

# Prints the UUID v5 of the name $2 in the namespace UUID $1, as gofrs/uuid does.
uuid_v5() {
  local hex
  # shellcheck disable=SC2059 # the format is the namespace bytes as \x escapes
  hex=$({ printf "$(sed 's/-//g; s/../\\x&/g' <<<"$1")"; printf '%s' "$2"; } | sha1sum)
  hex=$(printf '%s%02x%s%02x%s' "${hex:0:12}" $((0x${hex:12:2} & 0x0f | 0x50)) "${hex:14:2}" \
    $((0x${hex:16:2} & 0x3f | 0x80)) "${hex:18:14}")
  echo "${hex:0:8}-${hex:8:4}-${hex:12:4}-${hex:16:4}-${hex:20:12}"
}

# Prints the ID vmk gives the cluster $1 (pkg/helpers/uuids), so that no request
# needs the cluster list: vmk runs out of memory listing about 1,000 clusters.
cluster_id() {
  [[ -n "${VMK_ROOT_UUID:-}" ]] || VMK_ROOT_UUID=$(uuid_v5 6ba7b810-9dad-11d1-80b4-00c04fd430c8 vmk-engine.vates.tech)
  uuid_v5 "$VMK_ROOT_UUID" "$1"
}

# Lists "name mock|real" of the test clusters, filtered on the run id when given.
# The list comes from kubectl, the deletions still go through vmk.
list_test_clusters() {
  require_command kubectl
  local selector="tags.vmk.vates.tech/$TAG_NAME${RUN_ID:+=$RUN_ID}"
  retry kubectl get clusters --namespace "$NAMESPACE" --selector "$selector" --output json |
    jq -r --arg label "$MOCK_OF_LABEL" \
      '.items[] | "\(.metadata.name) \(if .metadata.labels[$label] then "mock" else "real" end)"' |
    sort -V
}

create_one() {
  local name=$1 ip=$2 payload code body
  payload=$(jq -nc \
    --arg name "$name" --arg ip "$ip" --arg version "$K8S_VERSION" \
    --arg tag "$TAG_NAME" --arg run "$RUN_ID" --arg vmPrefix "$VM_NAME_PREFIX" \
    --argjson cp "$CP_REPLICAS" --argjson workers "$WORKER_REPLICAS" \
    '{name: $name, kubernetes_version: $version, control_plane_replicas: $cp,
      worker_replicas: $workers, control_plane_ip: $ip, vm_name_prefix: $vmPrefix,
      description: "Load test \($run)", tags: {($tag): $run}}')

  if $DRY_RUN; then
    echo "POST /kubernetes/clusters $payload"
    return 0
  fi

  body=$(mktemp -p "$WORKDIR")
  code=$(api "$body" POST /kubernetes/clusters \
    --header 'Content-Type: application/json' --data "$payload") || code=000
  case "$code" in
    200 | 201) record "OK      $name ($ip)" ;;
    409) record "EXISTS  $name ($ip)" ;;
    *) record "FAILED  $name ($ip): HTTP $code $(jq -r '.detail // empty' "$body" 2>/dev/null)" ;;
  esac
  rm -f -- "$body"
}

delete_one() {
  local name=$1 id code
  id=$(cluster_id "$name")
  if $DRY_RUN; then
    echo "DELETE /kubernetes/clusters/$id ($name)"
    return 0
  fi
  code=$(api /dev/null DELETE "/kubernetes/clusters/$id") || code=000
  case "$code" in
    204) record "DELETED $name" ;;
    404) record "GONE    $name" ;;
    *) record "FAILED  $name: HTTP $code" ;;
  esac
}

# Records one result line; appends are atomic, so parallel jobs can share the file.
record() {
  echo "$1" | tee -a "$RESULTS"
}

# Prints how many requests ended in each state and fails if any request failed.
summarize() {
  echo "Summary:"
  awk '{ count[$1]++ } END { for (state in count) printf "  %s: %d\n", state, count[state] }' "$RESULTS"
  ! grep -q '^FAILED' "$RESULTS"
}

# Runs at most $PARALLEL background jobs at once.
throttle() {
  while (($(jobs -rp | wc -l) >= PARALLEL)); do
    wait -n || true
  done
}

# Waits until vmk reports the cluster available before the deadline, in $SECONDS,
# printing its state when it changes.
wait_until_available() {
  local name=$1 deadline=$2 state previous=""
  while ((SECONDS < deadline)); do
    state=$(api "$WORKDIR/$name.json" GET "/kubernetes/clusters/$(cluster_id "$name")") || state=000
    case "$state" in
      200) state=$(jq -r '"\(.phase // "unknown"), available=\(.is_available // false)"' "$WORKDIR/$name.json") ;;
      404) state="not found" ;;
      *) state="API unreachable (HTTP $state)" ;;
    esac
    [[ "$state" == "$previous" ]] || echo "  $(date +%H:%M:%S) $name: $state"
    previous=$state
    [[ "$state" == *"available=true" ]] && return 0
    sleep 15
  done
  die "$name is not available after ${WAIT_TIMEOUT}s; no mock was created."
}

cmd_create() {
  if [[ -z "$START_IP" ]]; then
    echo "--start-ip is required for create." >&2
    usage
  fi
  COUNT=${COUNT:-100} MOCKS=${MOCKS:-0} CP_REPLICAS=${CP_REPLICAS:-1} WORKER_REPLICAS=${WORKER_REPLICAS:-1}
  require_positive_int --count "$COUNT"
  [[ "$MOCKS" == 0 ]] || require_positive_int --mocks "$MOCKS"
  require_positive_int --wait-timeout "$WAIT_TIMEOUT"
  require_positive_int --cp-replicas "$CP_REPLICAS"
  require_positive_int --worker-replicas "$WORKER_REPLICAS"
  [[ -n "$RUN_ID" ]] || RUN_ID=$(date +%Y%m%d-%H%M%S)
  [[ -n "$K8S_VERSION" ]] || K8S_VERSION=$(latest_version)
  [[ -n "$K8S_VERSION" ]] || die "No Kubernetes version available."

  local first last
  first=$(ip_to_int "$START_IP")
  last=$((first + COUNT - 1))
  ((last <= 4294967295)) || die "Not enough IPv4 addresses after $START_IP for $COUNT clusters."
  echo "Real clusters to create: $COUNT, then $MOCKS mocks (run $RUN_ID, Kubernetes $K8S_VERSION)"
  echo "Control plane IPs: $START_IP - $(int_to_ip "$last")"
  echo "Machines: $((COUNT * (CP_REPLICAS + WORKER_REPLICAS))) VMs in total"

  local i reals=()
  for ((i = 0; i < COUNT; i++)); do
    reals+=("$(printf '%s-%03d' "$PREFIX" "$i")")
    throttle
    create_one "${reals[i]}" "$(int_to_ip $((first + i)))" &
  done
  wait

  # Mocks are numbered after the real clusters and dealt to them in turn, so each
  # real cluster gets MOCKS / COUNT of them, give or take one.
  local -A mocks_of=()
  for ((i = 0; i < MOCKS; i++)); do
    mocks_of[${reals[i % COUNT]}]+=" $(printf '%s-%03d' "$PREFIX" $((COUNT + i)))"
  done

  local source names
  if $DRY_RUN; then
    for source in "${reals[@]}"; do
      read -r -a names <<<"${mocks_of[$source]:-}"
      ((${#names[@]} == 0)) || echo "Then mock $source as ${#names[@]} clusters: ${names[*]}"
    done
    return 0
  fi
  if ((MOCKS == 0)); then
    echo "Follow progress with: $0 status --run-id $RUN_ID"
    summarize
    return
  fi

  summarize || die "A real cluster could not be created; no mock was created."
  local deadline=$((SECONDS + WAIT_TIMEOUT))
  echo "Waiting up to ${WAIT_TIMEOUT}s for the real clusters to become available..."
  for source in "${reals[@]}"; do
    wait_until_available "$source" "$deadline"
  done
  for source in "${reals[@]}"; do
    read -r -a names <<<"${mocks_of[$source]:-}"
    ((${#names[@]} == 0)) || mock_cluster "$source" "${names[@]}"
  done
  echo "Follow them with: $0 status --run-id $RUN_ID"
}

# Mocks are paused Clusters whose references name objects that do not exist, and
# whose Machines have no providerID or nodeRef. When vmk deletes a mock, it unpauses
# it and CAPI cleans it up, except the control plane Machines that delete releases:
# these choices keep CAPI from draining, deleting or adopting anything that belongs
# to the source cluster.
cmd_mock() {
  if [[ -z "$SOURCE" ]]; then
    echo "--source is required for mock." >&2
    usage
  fi
  COUNT=${COUNT:-100}
  require_positive_int --count "$COUNT"

  local i names=()
  for ((i = 0; i < COUNT; i++)); do
    names+=("$(printf '%s-%03d' "$PREFIX" "$i")")
  done
  mock_cluster "$SOURCE" "${names[@]}"
  $DRY_RUN || echo "Follow them with: $0 status --run-id $RUN_ID"
}

# Runs "$@" up to 5 times, waiting longer after each failure, and prints its
# output. An overloaded etcd times out writes that may still succeed, so every
# write retried here must be idempotent.
retry() {
  local attempt output
  for attempt in 1 2 3 4 5; do
    if output=$("$@"); then
      printf '%s\n' "$output"
      return 0
    fi
    ((attempt < 5)) || break
    echo "Retrying in $((attempt * 10))s..." >&2
    sleep $((attempt * 10))
  done
  return 1
}

# Writes the objects of the file $1 with server-side apply, which creates them or
# updates them in place: a retry or a rerun does not fail on existing mocks.
apply_file() {
  retry kubectl apply --server-side --force-conflicts --field-manager vmk-load-test \
    --filename "$1" --output json
}

# Copies the real cluster $1 into one mock per following argument, $BATCH mocks
# per request with a pause in between, so that etcd keeps up.
mock_cluster() {
  local SOURCE=$1
  shift
  require_command kubectl

  local source_cluster source_machines source_secret
  source_cluster=$(kubectl get cluster "$SOURCE" --namespace "$NAMESPACE" --output json)
  if jq --exit-status --arg label "$MOCK_OF_LABEL" '.metadata.labels[$label]' <<<"$source_cluster" >/dev/null; then
    die "$SOURCE is a mock; use a real cluster as source."
  fi
  source_machines=$(kubectl get machines --namespace "$NAMESPACE" --output json \
    --selector "cluster.x-k8s.io/cluster-name=$SOURCE")
  source_secret=$(kubectl get secret "$SOURCE-kubeconfig" --namespace "$NAMESPACE" --output json)

  # Reusing the source's run ID lets one delete remove the source and its mocks.
  [[ -n "$RUN_ID" ]] || RUN_ID=$(jq -r --arg label "tags.vmk.vates.tech/$TAG_NAME" \
    '.metadata.labels[$label] // empty' <<<"$source_cluster")
  [[ -n "$RUN_ID" ]] || RUN_ID=$(date +%Y%m%d-%H%M%S)

  echo "Mocking $SOURCE as $# clusters of $(jq '.items | length' <<<"$source_machines") machines" \
    "in $NAMESPACE (run $RUN_ID, context $(kubectl config current-context))"
  if $DRY_RUN; then
    mock_clusters_manifest "$@"
    return 0
  fi

  local names=("$@") written=0
  while ((written < ${#names[@]})); do
    mock_batch "${names[@]:written:BATCH}" ||
      die "Mocking $SOURCE failed; rerun the same command to resume."
    written=$((written + BATCH < ${#names[@]} ? written + BATCH : ${#names[@]}))
    echo "  $SOURCE: $written/${#names[@]} mocks"
    ((written == ${#names[@]})) || sleep "$BATCH_PAUSE"
  done
}

# Prints the Clusters of the mocks named in $@, from mock_cluster's source.
mock_clusters_manifest() {
  printf '%s\n' "$@" | jq -R . | jq -s . |
    jq --slurpfile source <(printf '%s' "$source_cluster") --arg run "$RUN_ID" \
      --arg tagLabel "tags.vmk.vates.tech/$TAG_NAME" --arg runLabel "$MOCK_RUN_LABEL" --arg ofLabel "$MOCK_OF_LABEL" '
    . as $names | $source[0] as $source
    | {apiVersion: "v1", kind: "List", items: [$names[] as $name | {
        apiVersion: $source.apiVersion,
        kind: "Cluster",
        metadata: {
          name: $name,
          namespace: $source.metadata.namespace,
          labels: {
            "cluster.x-k8s.io/cluster-name": $name,
            ($tagLabel): $run,
            ($runLabel): $run,
            ($ofLabel): $source.metadata.name
          },
          annotations: {"vmk.vates.tech/description": "Mock of \($source.metadata.name)"}
        },
        spec: ($source.spec
          | del(.topology)
          | .paused = true
          | if .controlPlaneRef then .controlPlaneRef.name = "\($name)-mock" else . end
          | if .infrastructureRef then .infrastructureRef.name = "\($name)-mock" else . end)
      }]}'
}

# Creates the mocks named in $@, from mock_cluster's source, in three writes.
mock_batch() {
  local file="$WORKDIR/mocks.json" created mocks
  mock_clusters_manifest "$@" >"$file"
  created=$(apply_file "$file") || return 1

  # Machines and Secrets are owned by their Cluster, which needs its UID first.
  jq --argjson machines "$source_machines" --argjson secret "$source_secret" \
    --arg source "$SOURCE" --arg run "$RUN_ID" --arg runLabel "$MOCK_RUN_LABEL" --arg ofLabel "$MOCK_OF_LABEL" '
    {apiVersion: "v1", kind: "List", items: [
      (if .kind == "List" then .items[] else . end) as $cluster
      | $cluster.metadata.name as $name
      | [{apiVersion: $cluster.apiVersion, kind: "Cluster", name: $name, uid: $cluster.metadata.uid}] as $owner
      | (
          {
            apiVersion: "v1",
            kind: "Secret",
            type: $secret.type,
            metadata: {
              name: "\($name)-kubeconfig",
              namespace: $cluster.metadata.namespace,
              labels: {"cluster.x-k8s.io/cluster-name": $name, ($runLabel): $run},
              ownerReferences: $owner
            },
            data: {value: $secret.data.value}
          },
          ($machines.items[] as $machine
            | $machine.metadata.name as $sourceName
            | (if ($sourceName | startswith($source)) then $name + ($sourceName | ltrimstr($source))
               else "\($name)-\($sourceName)" end) as $machineName
            | {
                apiVersion: $machine.apiVersion,
                kind: "Machine",
                metadata: {
                  name: $machineName,
                  namespace: $machine.metadata.namespace,
                  labels: ({"cluster.x-k8s.io/cluster-name": $name, ($runLabel): $run, ($ofLabel): $sourceName}
                    + ($machine.metadata.labels | with_entries(select(.key == "cluster.x-k8s.io/control-plane")))),
                  ownerReferences: $owner
                },
                spec: ($machine.spec
                  | .clusterName = $name
                  | del(.providerID)
                  | .infrastructureRef.name = "\($machineName)-mock"
                  | .bootstrap = {dataSecretName: "\($machineName)-mock"})
              })
        )
    ]}' <<<"$created" >"$file"
  apply_file "$file" >/dev/null || return 1

  # Copy the source status so the mocks look provisioned. Conditions take the
  # mock generation, otherwise vmk ignores them as stale. Only this batch is
  # selected: the status comes from this source's Machines.
  mocks=$(retry kubectl get clusters,machines --namespace "$NAMESPACE" --output json \
    --selector "cluster.x-k8s.io/cluster-name in ($(IFS=,; echo "$*"))") || return 1
  jq --argjson cluster "$source_cluster" --argjson machines "$source_machines" --arg ofLabel "$MOCK_OF_LABEL" '
    ($machines.items | map({key: .metadata.name, value: .status}) | from_entries) as $machineStatus
    | .items |= map(
        .metadata.generation as $generation
        | del(.metadata.resourceVersion)
        | .status = (if .kind == "Cluster" then $cluster.status
                     else ($machineStatus[.metadata.labels[$ofLabel]] // {} | del(.nodeRef)) end)
        | .status.observedGeneration = $generation
        | .status.conditions |= map(.observedGeneration = $generation))' <<<"$mocks" >"$file"
  # Without a resourceVersion, replace overwrites the status: retrying it is safe.
  retry kubectl replace --subresource status --filename "$file" >/dev/null
}

# The helpers below work on cmd_scale's plan: mocks_of (existing mocks of each
# real cluster, oldest first), added (new mocks of each real cluster) and
# removed_mocks, and number new clusters from next with prefix.

mock_count() {
  local existing new
  read -r -a existing <<<"${mocks_of[$1]:-}"
  read -r -a new <<<"${added[$1]:-}"
  echo $((${#existing[@]} + ${#new[@]}))
}

# Prints the cluster in $@ with the fewest (or, with --most, the most) mocks;
# ties go to the first one.
pick_source() {
  local most=false
  if [[ "$1" == --most ]]; then
    most=true
    shift
  fi
  local source best="" best_count=-1 count
  for source in "$@"; do
    count=$(mock_count "$source")
    if ((best_count < 0)) || { $most && ((count > best_count)); } || { ! $most && ((count < best_count)); }; then
      best=$source
      best_count=$count
    fi
  done
  echo "$best"
}

# Plans the removal of the newest existing mock of $1.
remove_newest_mock() {
  local names
  read -r -a names <<<"${mocks_of[$1]}"
  removed_mocks+=("${names[-1]}")
  unset 'names[-1]'
  mocks_of[$1]="${names[*]}"
}

# Plans one new mock of $1.
add_mock() {
  added[$1]+=" $(printf '%s-%03d' "$prefix" "$next")"
  next=$((next + 1))
}

# Deletes the clusters named in $@ through vmk.
delete_clusters() {
  local name
  for name in "$@"; do
    throttle
    delete_one "$name" &
  done
  wait
}

# Removes the finalizers of the Machines matching the selector $1. A Machine
# that disappears in the meantime is not an error.
remove_machine_finalizers() {
  local machines machine output
  machines=$(kubectl get machines --namespace "$NAMESPACE" --selector "$1" --output name) || return 1
  for machine in $machines; do
    output=$(kubectl patch --namespace "$NAMESPACE" "$machine" --type merge \
      --patch '{"metadata":{"finalizers":null}}' 2>&1) && continue
    [[ "$output" == *NotFound* ]] || { echo "$output" >&2; return 1; }
  done
}

# Deletes the mock Machines matching the selector $1 and removes their finalizers.
# CAPI would wait forever for the control plane to delete them, and the control
# plane of a mock does not exist. Safe: these Machines own no VM and no Node.
release_mock_machines() {
  if ! retry kubectl delete machines --namespace "$NAMESPACE" --selector "$MOCK_RUN_LABEL,$1" \
    --wait=false --ignore-not-found >/dev/null ||
    ! retry remove_machine_finalizers "$MOCK_RUN_LABEL,$1" >/dev/null; then
    die "Releasing the mock Machines failed; rerun delete."
  fi
}

# Releases the Machines of the deleted mocks named in $@, $BATCH mocks at a time.
release_machines_of() {
  local names=("$@") released=0
  echo "Releasing the Machines of ${#names[@]} deleted mocks..."
  while ((released < ${#names[@]})); do
    release_mock_machines "cluster.x-k8s.io/cluster-name in ($(IFS=,; echo "${names[*]:released:BATCH}"))"
    released=$((released + BATCH < ${#names[@]} ? released + BATCH : ${#names[@]}))
    ((released == ${#names[@]})) || sleep "$BATCH_PAUSE"
  done
}

cmd_scale() {
  [[ -n "$RUN_ID" ]] || die "--run-id is required for scale."
  [[ -z "$COUNT" ]] || require_positive_int --count "$COUNT"
  [[ -z "$MOCKS" || "$MOCKS" == 0 ]] || require_positive_int --mocks "$MOCKS"
  require_positive_int --wait-timeout "$WAIT_TIMEOUT"
  require_command kubectl

  local listing reals=()
  listing=$(kubectl get clusters --namespace "$NAMESPACE" --output json \
    --selector "tags.vmk.vates.tech/$TAG_NAME=$RUN_ID")
  mapfile -t reals < <(jq -r --arg label "$MOCK_OF_LABEL" \
    '.items[] | select(.metadata.labels[$label] == null) | .metadata.name' <<<"$listing" | sort -V)
  ((${#reals[@]} > 0)) || die "No real cluster in run $RUN_ID."

  local -A mocks_of=() added=()
  local name source current=0
  while read -r name source; do
    mocks_of[$source]+=" $name"
    current=$((current + 1))
  done < <(jq -r --arg label "$MOCK_OF_LABEL" \
    '.items[] | select(.metadata.labels[$label] != null) | "\(.metadata.name) \(.metadata.labels[$label])"' \
    <<<"$listing" | sort -V)

  local target_reals=${COUNT:-${#reals[@]}} target_mocks=${MOCKS:-$current}
  echo "Run $RUN_ID: ${#reals[@]} real clusters and $current mocks;" \
    "target $target_reals real clusters and $target_mocks mocks"

  local prefix=${PREFIX:-${reals[0]%-*}} next
  next=$(jq '[.items[].metadata.name | capture("-(?<n>[0-9]+)$").n | tonumber] | max + 1' <<<"$listing")

  # The newest real clusters go first, with their mocks: kept, their mocks would
  # read a kubeconfig whose API server is gone.
  local i names final=() removed_reals=() added_reals=() removed_mocks=()
  for ((i = 0; i < ${#reals[@]}; i++)); do
    if ((i < target_reals)); then
      final+=("${reals[i]}")
    else
      removed_reals+=("${reals[i]}")
    fi
  done
  for source in "${!mocks_of[@]}"; do
    [[ " ${final[*]} " == *" $source "* ]] && continue
    read -r -a names <<<"${mocks_of[$source]}"
    removed_mocks+=("${names[@]}")
    unset "mocks_of[$source]"
  done
  for ((i = ${#reals[@]}; i < target_reals; i++)); do
    name=$(printf '%s-%03d' "$prefix" "$next")
    next=$((next + 1))
    added_reals+=("$name")
    final+=("$name")
  done

  # Drop the surplus from the most loaded clusters or fill up the least loaded
  # ones, then move the newest mocks of the most loaded clusters to the least
  # loaded ones until the spread is even.
  local total=0 most fewest
  for source in "${final[@]}"; do
    total=$((total + $(mock_count "$source")))
  done
  while ((total > target_mocks)); do
    remove_newest_mock "$(pick_source --most "${final[@]}")"
    total=$((total - 1))
  done
  while ((total < target_mocks)); do
    add_mock "$(pick_source "${final[@]}")"
    total=$((total + 1))
  done
  while true; do
    most=$(pick_source --most "${final[@]}")
    fewest=$(pick_source "${final[@]}")
    (($(mock_count "$most") - $(mock_count "$fewest") > 1)) || break
    remove_newest_mock "$most"
    add_mock "$fewest"
  done

  local first=""
  if ((${#added_reals[@]} > 0)); then
    [[ -n "$START_IP" ]] || die "--start-ip is required to add real clusters."
    first=$(ip_to_int "$START_IP")
    # New real clusters look like the run's first one unless told otherwise.
    local model
    model=$(jq --arg name "${reals[0]}" '.items[] | select(.metadata.name == $name)' <<<"$listing")
    [[ -n "$K8S_VERSION" ]] || K8S_VERSION=$(jq -r \
      '(.status.controlPlane.versions[0].version // .spec.topology.version // "") | ltrimstr("v")' <<<"$model")
    [[ -n "$K8S_VERSION" ]] || K8S_VERSION=$(latest_version)
    [[ -n "$CP_REPLICAS" ]] || CP_REPLICAS=$(jq '.status.controlPlane.desiredReplicas // 1' <<<"$model")
    [[ -n "$WORKER_REPLICAS" ]] || WORKER_REPLICAS=$(jq '.status.workers.desiredReplicas // 1' <<<"$model")
    require_positive_int --cp-replicas "$CP_REPLICAS"
    require_positive_int --worker-replicas "$WORKER_REPLICAS"
    echo "Real clusters to add (${#added_reals[@]}, Kubernetes $K8S_VERSION, $CP_REPLICAS control planes," \
      "$WORKER_REPLICAS workers): ${added_reals[*]}"
  fi
  for source in "${final[@]}"; do
    read -r -a names <<<"${added[$source]:-}"
    ((${#names[@]} == 0)) || echo "Mocks of $source to add (${#names[@]}): ${names[*]}"
  done
  ((${#removed_mocks[@]} == 0)) || echo "Mocks to delete (${#removed_mocks[@]}): ${removed_mocks[*]}"
  ((${#removed_reals[@]} == 0)) || echo "Real clusters to delete (${#removed_reals[@]}): ${removed_reals[*]}"
  $DRY_RUN && return 0

  # Create before deleting: if a creation fails, nothing has been deleted yet.
  if ((${#added_reals[@]} > 0)); then
    for ((i = 0; i < ${#added_reals[@]}; i++)); do
      throttle
      create_one "${added_reals[i]}" "$(int_to_ip $((first + i)))" &
    done
    wait
    summarize || die "A real cluster could not be created; no mock was changed."
    local deadline=$((SECONDS + WAIT_TIMEOUT))
    echo "Waiting up to ${WAIT_TIMEOUT}s for the new real clusters to become available..."
    for name in "${added_reals[@]}"; do
      wait_until_available "$name" "$deadline"
    done
  fi
  for source in "${final[@]}"; do
    read -r -a names <<<"${added[$source]:-}"
    ((${#names[@]} == 0)) || mock_cluster "$source" "${names[@]}"
  done
  if ((${#removed_mocks[@]} + ${#removed_reals[@]} > 0)); then
    delete_clusters "${removed_mocks[@]}" "${removed_reals[@]}"
    ((${#removed_mocks[@]} == 0)) || release_machines_of "${removed_mocks[@]}"
  fi
  [[ ! -s "$RESULTS" ]] || summarize
}

cmd_status() {
  curl --silent --show-error --fail \
    "${VMK_URL}/kubernetes/clusters?fields=name,phase,is_available,tags" |
    jq -r --arg tag "$TAG_NAME" --arg run "$RUN_ID" '
      [.[] | select(.tags[$tag] != null and ($run == "" or .tags[$tag] == $run))] as $c
      | "Clusters: \($c | length)",
        "Available: \([$c[] | select(.is_available == true)] | length)",
        "By phase:",
        ($c | group_by(.phase) | .[] | "  \(.[0].phase // "unknown"): \(length)")'
}

cmd_delete() {
  local listing entries answer
  # A process substitution would hide a listing failure and report no cluster.
  listing=$(list_test_clusters)
  mapfile -t entries < <(printf '%s' "$listing" | grep .)
  if ((${#entries[@]} == 0)); then
    echo "No test cluster found."
    $DRY_RUN || release_run_machines
    return 0
  fi

  local entry name kind names=() mocks=()
  for entry in "${entries[@]}"; do
    read -r name kind <<<"$entry"
    names+=("$name")
    [[ "$kind" == real ]] || mocks+=("$name")
  done
  echo "Deleting ${#names[@]} clusters tagged $TAG_NAME${RUN_ID:+=$RUN_ID}" \
    "($((${#names[@]} - ${#mocks[@]})) real, ${#mocks[@]} mocks) in $NAMESPACE"
  if ! $DRY_RUN; then
    read -r -p "Confirm? [y/N] " answer || answer=""
    [[ "$answer" == [yY] ]] || die "Aborted."
  fi

  # Mocks first: they read the kubeconfig of the real clusters.
  local reals=()
  for name in "${names[@]}"; do
    [[ " ${mocks[*]} " == *" $name "* ]] || reals+=("$name")
  done
  delete_clusters "${mocks[@]}" "${reals[@]}"
  $DRY_RUN && return 0
  release_run_machines
  summarize
}

# Releases every mock Machine left by the run, or by all runs without --run-id,
# including those of an earlier delete that stopped halfway.
release_run_machines() {
  local count
  count=$(retry kubectl get machines --namespace "$NAMESPACE" --output name \
    --selector "$MOCK_RUN_LABEL${RUN_ID:+=$RUN_ID}" | grep -c .) || true
  ((count > 0)) || return 0
  echo "Releasing $count mock Machines..."
  release_mock_machines "$MOCK_RUN_LABEL${RUN_ID:+=$RUN_ID}"
}

COMMAND="${1:-}"
[[ -n "$COMMAND" ]] || usage
shift

while (($# > 0)); do
  case "$1" in
    --url) VMK_URL=$2; shift 2 ;;
    --count) COUNT=$2; shift 2 ;;
    --prefix) PREFIX=$2; shift 2 ;;
    --run-id) RUN_ID=$2; shift 2 ;;
    --start-ip) START_IP=$2; shift 2 ;;
    --version) K8S_VERSION=$2; shift 2 ;;
    --cp-replicas) CP_REPLICAS=$2; shift 2 ;;
    --worker-replicas) WORKER_REPLICAS=$2; shift 2 ;;
    --parallel) PARALLEL=$2; shift 2 ;;
    --batch) BATCH=$2; shift 2 ;;
    --batch-pause) BATCH_PAUSE=$2; shift 2 ;;
    --source) SOURCE=$2; shift 2 ;;
    --namespace) NAMESPACE=$2; shift 2 ;;
    --mocks) MOCKS=$2; shift 2 ;;
    --wait-timeout) WAIT_TIMEOUT=$2; shift 2 ;;
    --dry-run) DRY_RUN=true; shift ;;
    *) usage ;;
  esac
done

# scale reuses the prefix of the run's clusters.
if [[ -z "$PREFIX" && "$COMMAND" != scale ]]; then
  PREFIX=$([[ "$COMMAND" == mock ]] && echo mock || echo lt)
fi

require_command curl
require_command jq
require_positive_int --parallel "$PARALLEL"
require_positive_int --batch "$BATCH"
[[ "$BATCH_PAUSE" =~ ^[0-9]+$ ]] || die "--batch-pause must be a number of seconds, got '$BATCH_PAUSE'."

WORKDIR=$(mktemp -d)
RESULTS="$WORKDIR/results"
# On Ctrl-C, stop the pending requests too; requests already sent are not undone.
trap 'kill $(jobs -p) 2>/dev/null || true; rm -rf -- "$WORKDIR"' EXIT
trap 'exit 130' INT TERM

case "$COMMAND" in
  create) cmd_create ;;
  status) cmd_status ;;
  mock) cmd_mock ;;
  scale) cmd_scale ;;
  delete) cmd_delete ;;
  *) usage ;;
esac
