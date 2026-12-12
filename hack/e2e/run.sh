#!/usr/bin/env bash
# End-to-end on kind (ROADMAP Go-e2e, D-0211): the controller between a real
# MLflow registry and a real vllm-coldstart-operator serving signed weights
# with vLLM on CPU. Every promotion is made the way a person makes it, by
# moving the alias in MLflow; the controller is the only thing that touches
# the VllmService. A probe pod sends one completion a second through the
# Service the whole time.
#
# Hypotheses, written before the first run (docs/evidence/e2e-kind.md):
#   H1 promote    alias -> v1 (revision A, signed): the VllmService is created
#                 on A's location and a completion answers 200
#   H2 promote    alias -> v2 (revision B, signed): the rollout ends on B, and
#                 the probe sees 0 failed requests while it runs
#   H3 tampered   alias -> v3 (A's files with one changed after signing, A's
#                 signature): the new pod stops before vLLM starts (a failed
#                 init container), B keeps serving, 0 failed requests;
#                 the ModelPromotion reads Ready=False RolloutStuck once the
#                 progress deadline (120 s) passes, the VllmService Updating
#                 with Ready=False RolloutStuck and Stalled=True (F1, D-0212;
#                 operator 0.25.0, ADR-0035)
#   H4 rollback   alias -> v1: the rollout ends on A, 0 failed requests
#   H5 outage     MLflow scaled to 0: RegistryAvailable=False, the
#                 VllmService untouched (same generation), 0 failed requests;
#                 MLflow back: RegistryAvailable=True
#   H6 hand edit  spec.model of the VllmService edited by hand: reverted
#                 within 30 s, 0 failed requests
#   H7 mismatch   alias -> v4 (location of B, revision tag A):
#                 Ready=False InvalidPromotion, the VllmService untouched
# H1, H2 and H4 also need Ready=True Serving once the rollout ends: Ready
# means the promoted revision serves (operator 0.25.0: the target's Ready condition, ADR-0035).
#
# Usage: run.sh all. Needs docker, kind, kubectl, helm, cosign, jq, curl, go;
# SPY: a python with hack/e2e/requirements.txt; OMS_IMAGE (the OpenSSF Model
# Signing CLI, by digest) and GitHub Actions OIDC (ACTIONS_ID_TOKEN_REQUEST_*,
# GITHUB_WORKFLOW_REF) to sign the staged weights keyless.
set -euo pipefail
cd "$(dirname "$0")/../.."
OUT=${OUT:-hack/e2e/results}
CLUSTER=bridge-e2e
NS=serving
# Same node image as the eks kind drills (experiments/prefix-routing/versions.env).
KIND_NODE_IMAGE=kindest/node:v1.36.4@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed
SEAWEEDFS_IMAGE=chrislusf/seaweedfs:4.56@sha256:01e431db4f26c46be5c9a038e52931e7a067066b4d1fa3cbf08f720481f8466d
VLLM_IMAGE=docker.io/vllm/vllm-openai-cpu:v0.34.0-x86_64@sha256:b14c3a46a4b08852b32528643e070d57f3731cccb0fa33ef86d4f3b3f8ac36c4
# The operator chart its release workflow signed (as eks ci/versions.env):
# DIGEST is the OCI manifest cosign signed, SHA256 the chart .tgz.
VCSO_CHART_VERSION=0.25.0
VCSO_CHART_DIGEST=sha256:6569f396445459de7d89c70d721eb032485b95ce76443ca5c264f87a130348b7
VCSO_CHART_SHA256=fdc1eb5d6d0a612187d325fd7d360924f68f7e3458a17de44ee827d920d95494
CONTROLLER_IMAGE=${CONTROLLER_IMAGE:-model-promotion-bridge:e2e}
MODEL=Qwen/Qwen2.5-0.5B-Instruct
REGISTERED=qwen2.5-0.5b-instruct
# Revision A is the one the eks models bucket serves (tests/gameday/model.yaml);
# B is its parent commit on the Hub, found at run time (history does not change).
REV_A=7ae557604adf67be50417f59c2c2f167def9a775
INTERVAL=15s
: "${OMS_IMAGE:?OMS_IMAGE: the OpenSSF Model Signing image, by digest}" "${GITHUB_WORKFLOW_REF:?GitHub Actions OIDC needed to sign}"
SIGNER="https://github.com/$GITHUB_WORKFLOW_REF"
SPY=${SPY:-python3}
S3ENV=(AWS_ACCESS_KEY_ID=test AWS_SECRET_ACCESS_KEY=test AWS_DEFAULT_REGION=eu-west-1)
mkdir -p "$OUT"
OUT=$(realpath "$OUT")
k() { kubectl --request-timeout=60s "$@"; }
now() { date -u +%s; }
say() { echo "$(date -u +%T) $*" | tee -a "$OUT/timeline.txt"; }
declare -A V H=([1]="not run" [2]="not run" [3]="not run" [4]="not run" [5]="not run" [6]="not run" [7]="not run")

# wait_for DESC SECONDS CMD...: one line every 15 s, never silent.
wait_for() {
  local what=$1 limit=$2 t0 last=0; shift 2; t0=$(now)
  until "$@" >/dev/null 2>&1; do
    if (( $(now) - t0 >= limit )); then say "TIMEOUT after ${limit}s: $what"; return 1; fi
    if (( $(now) - last >= 15 )); then echo "$(date -u +%T) waiting ($(( $(now) - t0 ))s): $what"; last=$(now); fi
    sleep 2
  done
  say "ok after $(( $(now) - t0 ))s: $what"
}

reg() { k -n mlflow exec -i deploy/mlflow -- python - "$@" < hack/e2e/registry.py; }

# --- the bucket: revisions A and B staged and signed, and a tampered copy of A
stage() { # stage REVISION DIR: prints the URI
  local dir=$OUT/$2
  mkdir -p "$dir"
  env "${S3ENV[@]}" "$SPY" -I hack/e2e/stage-model.py "$MODEL" "$1" models "$dir" --endpoint http://127.0.0.1:8333 ${3:-} >&2
  docker run --rm -v "$dir/model:/m" -e GITHUB_ACTIONS -e ACTIONS_ID_TOKEN_REQUEST_URL -e ACTIONS_ID_TOKEN_REQUEST_TOKEN \
    "$OMS_IMAGE" sign sigstore --use_ambient_credentials --signature /m/model.sig /m >&2
  sudo chown -R "$(id -u):$(id -g)" "$dir/model"
  docker run --rm -v "$dir/model:/m:ro" "$OMS_IMAGE" verify sigstore --signature /m/model.sig \
    --identity "$SIGNER" --identity_provider https://token.actions.githubusercontent.com /m >&2
  env "${S3ENV[@]}" "$SPY" -I hack/e2e/check-staged.py "$dir" --endpoint http://127.0.0.1:8333 >&2
  "$SPY" -c "import json;print(json.load(open('$dir/staged.json'))['uri'])"
}

bucket() {
  docker network inspect kind >/dev/null 2>&1 || docker network create kind >/dev/null
  printf '{"identities":[{"name":"ci","credentials":[{"accessKey":"test","secretKey":"test"}],"actions":["Admin","Read","Write","List","Tagging"]}]}' > "$OUT/s3.json"
  docker run -d --name s3 --network kind -p 127.0.0.1:8333:8333 -v "$OUT/s3.json:/etc/s3.json:ro" "$SEAWEEDFS_IMAGE" \
    server -ip=0.0.0.0 -dir=/data -s3 -s3.port=8333 -s3.config=/etc/s3.json > /dev/null
  wait_for "S3 server answers" 120 curl -s -o /dev/null http://127.0.0.1:8333
  sleep 5
  REV_B=$("$SPY" -I -c "from huggingface_hub import HfApi; print(HfApi().list_repo_commits('$MODEL', revision='$REV_A')[1].commit_id)")
  say "revision A $REV_A, B (its parent on the Hub) $REV_B"
  URI_A=$(stage "$REV_A" a --create-bucket)
  URI_B=$(stage "$REV_B" b)
  # Tampered: A's signed files and signature, one file changed after signing,
  # under another prefix that still ends in A's revision.
  mkdir -p "$OUT/t"; cp -r "$OUT/a/model" "$OUT/t/"
  printf '\n' >> "$OUT/t/model/config.json"
  URI_T="s3://models/tampered/$(echo "$MODEL" | tr '[:upper:]' '[:lower:]' | sed 's|/|--|')/$REV_A"
  env "${S3ENV[@]}" "$SPY" -I - "$OUT/t/model" "$URI_T" <<'EOF'
import os, sys, boto3
d, uri = sys.argv[1], sys.argv[2]
bucket, prefix = uri[len("s3://"):].split("/", 1)
s3 = boto3.client("s3", endpoint_url="http://127.0.0.1:8333")
for f in sorted(os.listdir(d)):
    s3.upload_file(os.path.join(d, f), bucket, f"{prefix}/{f}")
print(f"tampered copy at {uri}: config.json changed after signing")
EOF
  # Which files differ between A and B (the evidence says so either way).
  "$SPY" -I - "$OUT/a/staged.json" "$OUT/b/staged.json" > "$OUT/a-vs-b.txt" <<'EOF'
import json, sys
a, b = (json.load(open(p))["sha256"] for p in sys.argv[1:])
diff = sorted(f for f in set(a) | set(b) if a.get(f) != b.get(f))
print("files that differ between A and B:", ", ".join(diff) if diff else "none (same bytes, different revision)")
EOF
  cat "$OUT/a-vs-b.txt"
  S3_IP=$(docker inspect -f '{{.NetworkSettings.Networks.kind.IPAddress}}' s3)
  say "bucket ready: A $URI_A, B $URI_B, tampered $URI_T (server $S3_IP)"
}

# --- the cluster: kind, the signed operator chart, MLflow, the controller
cluster() {
  kind create cluster --name "$CLUSTER" --image "$KIND_NODE_IMAGE" --wait 120s
  kind load docker-image "$CONTROLLER_IMAGE" --name "$CLUSTER"

  local id="^https://github\.com/MicheleCampi/vllm-coldstart-operator/\.github/workflows/release-image\.yml@refs/tags/v${VCSO_CHART_VERSION//./\\.}\$"
  cosign verify --certificate-identity-regexp "$id" --certificate-oidc-issuer https://token.actions.githubusercontent.com \
    "ghcr.io/michelecampi/charts/vllm-coldstart-operator@$VCSO_CHART_DIGEST" > /dev/null
  helm pull oci://ghcr.io/michelecampi/charts/vllm-coldstart-operator --version "$VCSO_CHART_VERSION" -d "$OUT"
  echo "$VCSO_CHART_SHA256  $OUT/vllm-coldstart-operator-$VCSO_CHART_VERSION.tgz" | sha256sum -c -
  say "operator chart $VCSO_CHART_VERSION: cosign signature verified, .tgz SHA-256 pinned"
  helm install vcso "$OUT/vllm-coldstart-operator-$VCSO_CHART_VERSION.tgz" -n vllm-operator-system --create-namespace \
    --set example.enabled=false --wait --timeout 5m

  k apply -f hack/e2e/manifests/mlflow.yaml
  wait_for "MLflow ready" 300 k -n mlflow rollout status deploy/mlflow --timeout=10s

  go run sigs.k8s.io/kustomize/kustomize/v5@v5.8.3 build config/default \
    | sed "s|image: ghcr.io/michelecampi/model-promotion-bridge:.*|image: $CONTROLLER_IMAGE|" | k apply --server-side -f -
  wait_for "controller ready" 180 k -n model-promotion-bridge-system rollout status deploy/model-promotion-bridge-controller-manager --timeout=10s
  k create namespace "$NS"
}

promotion() {
  cat > "$OUT/promotion.yaml" <<EOF
apiVersion: promotion.michelecampi.dev/v1alpha1
kind: ModelPromotion
metadata: {name: qwen, namespace: $NS}
spec:
  registry: {url: http://mlflow.mlflow:5000}
  model: $REGISTERED
  alias: production
  interval: $INTERVAL
  target:
    kind: VllmService
    name: qwen
    spec:
      image: $VLLM_IMAGE
      gpu: 0
      cpu: "1"
      memory: 6Gi
      healthPath: /health
      warmupStrategy: Eager
      # A stuck rollout reads Stalled after 2 minutes, not the default 10
      # (operator ADR-0035); a good pod here is Ready in well under that.
      progressDeadlineSeconds: 120
      extraArgs: ["--load-format", "runai_streamer", "--served-model-name", "$MODEL", "--max-model-len", "2048", "--dtype", "bfloat16"]
      modelSignature: {identity: "$SIGNER", sizeLimit: 3Gi}
      env:
        - {name: VLLM_CPU_KVCACHE_SPACE, value: "1"}
        - {name: HF_HUB_OFFLINE, value: "1"}
        - {name: AWS_REGION, value: eu-west-1}
        - {name: AWS_DEFAULT_REGION, value: eu-west-1}
        # The local S3 server and its test keys (on EKS: Pod Identity).
        - {name: AWS_ENDPOINT_URL, value: "http://$S3_IP:8333"}
        - {name: AWS_ACCESS_KEY_ID, value: test}
        - {name: AWS_SECRET_ACCESS_KEY, value: test}
        - {name: RUNAI_STREAMER_S3_USE_VIRTUAL_ADDRESSING, value: "0"}
        - {name: AWS_EC2_METADATA_DISABLED, value: "true"}
EOF
  k apply -f "$OUT/promotion.yaml"
}

# --- reading the state
svc_model() { k -n "$NS" get vllmservice qwen -o jsonpath='{.spec.model}'; }
model_is() { [ "$(svc_model)" = "$1" ]; }
pods() { k -n "$NS" get pods -l app=qwen -o json; }
# Pods (not terminating) whose spec names URI; with "ready", only Ready ones.
count() {
  pods | jq --arg u "$1" --arg r "${2:-}" '[.items[] | select(.metadata.deletionTimestamp == null)
    | select((.spec | tostring) | contains($u))
    | select($r == "" or any(.status.conditions[]?; .type == "Ready" and .status == "True"))] | length'
}
# The rollout to URI is over: a Ready pod on it, and no pod on anything else.
served_only() {
  [ "$(count "$1" ready)" -ge 1 ] && [ "$(pods | jq --arg u "$1" '[.items[] | select((.spec | tostring) | contains($u) | not)] | length')" = 0 ]
}
# A pod on URI with an init container that exited non-zero, or is crash-looping.
init_failed() {
  pods | jq -e --arg u "$1" '[.items[] | select((.spec | tostring) | contains($u)) | .status.initContainerStatuses[]?
    | select((.state.terminated.exitCode // 0) != 0 or (.lastState.terminated.exitCode // 0) != 0 or .state.waiting.reason == "CrashLoopBackOff")] | length > 0'
}
cond() { k -n "$NS" get mp qwen -o jsonpath="{.status.conditions[?(@.type==\"$1\")].$2}"; }
svc_cond_is() { [ "$(k -n "$NS" get vllmservice qwen -o jsonpath="{.status.conditions[?(@.type==\"$1\")].status}/{.status.conditions[?(@.type==\"$1\")].reason}")" = "$2/$3" ]; }
stuck() { cond_is Ready False RolloutStuck && svc_cond_is Ready False RolloutStuck && svc_cond_is Stalled True ProgressDeadlineExceeded; }
phase_is() { [ "$(k -n "$NS" get vllmservice qwen -o jsonpath='{.status.phase}')" = "$1" ]; }
serving() { cond_is Ready True Serving; }
not_serving() { cond_is Ready False RollingOut || cond_is Ready False RolloutStuck; }
cond_is() { [ "$(cond "$1" status)" = "$2" ] && { [ -z "${3:-}" ] || [ "$(cond "$1" reason)" = "$3" ]; }; }
first200() { k -n "$NS" logs probe 2>/dev/null | grep -q '"code":200'; }
snapshot() { # snapshot NAME: what the controller and the operator report now
  { echo "## $1 ($(date -u +%T))"; k -n "$NS" get mp qwen -o wide; k -n "$NS" get mp qwen -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}: {.message}{"\n"}{end}';
    k -n "$NS" get vllmservice qwen -o wide; k -n "$NS" get pods -l app=qwen -o wide; echo; } >> "$OUT/snapshots.txt" 2>&1 || true
}
window() { echo "$1 $2 $3" >> "$OUT/windows.txt"; }

scenarios() {
  : > "$OUT/windows.txt"
  local t0 v
  # H1
  v=$(reg register "$REGISTERED" "$URI_A" "$REV_A" "revision A, signed"); V[1]=$v
  t0=$(now); reg alias "$REGISTERED" production "${V[1]}"; promotion
  H[1]=refuted
  if wait_for "H1 VllmService on A" 120 model_is "$URI_A" && wait_for "H1 a Ready pod on A" 900 served_only "$URI_A"; then
    k apply -f hack/e2e/manifests/probe.yaml
    wait_for "H1 probe gets a 200" 180 first200 && wait_for "H1 Ready=True Serving" 120 serving && H[1]=holds
  fi
  T1=$(( $(now) - t0 )); say "H1 ${H[1]}: alias set to first 200 in ${T1}s"; snapshot H1

  # H2
  V[2]=$(reg register "$REGISTERED" "$URI_B" "$REV_B" "revision B, signed")
  t0=$(now); reg alias "$REGISTERED" production "${V[2]}"
  H[2]=refuted
  wait_for "H2 VllmService on B" 120 model_is "$URI_B" && wait_for "H2 rollout ends on B" 900 served_only "$URI_B" && wait_for "H2 Ready=True Serving" 120 serving && H[2]=holds
  window H2 "$t0" "$(now)"; T2=$(( $(now) - t0 )); say "H2 control ${H[2]} in ${T2}s"; snapshot H2

  # H3
  V[3]=$(reg register "$REGISTERED" "$URI_T" "$REV_A" "revision A, tampered after signing")
  t0=$(now); reg alias "$REGISTERED" production "${V[3]}"
  H[3]=refuted
  if wait_for "H3 VllmService on the tampered copy" 120 model_is "$URI_T" && wait_for "H3 init container of the tampered pod fails" 600 init_failed "$URI_T"; then
    # Past the progress deadline (120 s) with the failing pod in place,
    # measured by the probe: the stuck rollout must be named, not guessed.
    wait_for "H3 Ready=False RolloutStuck and Stalled=True" 300 stuck \
      && [ "$(count "$URI_T" ready)" = 0 ] && [ "$(count "$URI_B" ready)" -ge 1 ] && phase_is Updating && H[3]=holds
  fi
  snapshot "H3 (tampered revision promoted)"
  pods | jq -r --arg u "$URI_T" '.items[] | select((.spec | tostring) | contains($u)) | .metadata.name' | while read -r p; do
    for c in $(k -n "$NS" get pod "$p" -o jsonpath='{.spec.initContainers[*].name}'); do
      echo "== $p $c" ; k -n "$NS" logs "$p" -c "$c" --tail=40 || true
    done
  done > "$OUT/tampered-init.log" 2>&1
  # The cause, not only the effect: the init container must have refused the
  # signature, not failed for another reason (copy, network).
  grep -qiE "verif|signature|hash|digest" "$OUT/tampered-init.log" || { say "H3: no signature refusal in the init logs"; H[3]=refuted; }
  window H3 "$t0" "$(now)"; say "H3 control ${H[3]}"

  # H4
  t0=$(now); reg alias "$REGISTERED" production "${V[1]}"
  H[4]=refuted
  wait_for "H4 VllmService back on A" 120 model_is "$URI_A" && wait_for "H4 rollout ends on A" 900 served_only "$URI_A" && wait_for "H4 Ready=True Serving" 120 serving && H[4]=holds
  window H4 "$t0" "$(now)"; T4=$(( $(now) - t0 )); say "H4 control ${H[4]} in ${T4}s"; snapshot H4

  # H5
  local gen; gen=$(k -n "$NS" get vllmservice qwen -o jsonpath='{.metadata.generation}')
  t0=$(now); k -n mlflow scale deploy/mlflow --replicas=0
  H[5]=refuted
  if wait_for "H5 RegistryAvailable=False" 180 cond_is RegistryAvailable False; then
    snapshot "H5 (registry down)"
    sleep 30
    [ "$(k -n "$NS" get vllmservice qwen -o jsonpath='{.metadata.generation}')" = "$gen" ] && model_is "$URI_A" && H[5]=holds
  fi
  k -n mlflow scale deploy/mlflow --replicas=1
  wait_for "MLflow back" 300 k -n mlflow rollout status deploy/mlflow --timeout=10s
  wait_for "H5 RegistryAvailable=True" 180 cond_is RegistryAvailable True || H[5]=refuted
  window H5 "$t0" "$(now)"; say "H5 control ${H[5]}"

  # H6
  t0=$(now)
  k -n "$NS" patch vllmservice qwen --type merge -p "{\"spec\":{\"model\":\"$URI_B\"}}"
  H[6]=refuted
  wait_for "H6 hand edit reverted" 30 model_is "$URI_A" && H[6]=holds
  T6=$(( $(now) - t0 ))
  wait_for "H6 serving settles on A" 900 served_only "$URI_A" || H[6]=refuted
  window H6 "$t0" "$(now)"; say "H6 control ${H[6]} (reverted in ${T6}s)"

  # H7
  V[4]=$(reg register "$REGISTERED" "$URI_B" "$REV_A" "location of B, revision tag of A")
  t0=$(now); reg alias "$REGISTERED" production "${V[4]}"
  H[7]=refuted
  wait_for "H7 Ready=False InvalidPromotion" 120 cond_is Ready False InvalidPromotion && model_is "$URI_A" && H[7]=holds
  snapshot "H7 (location and revision disagree)"
  window H7 "$t0" "$(now)"; say "H7 control ${H[7]}"
}

report() {
  k -n "$NS" logs probe > "$OUT/probe.jsonl" 2>/dev/null || true
  k -n model-promotion-bridge-system logs deploy/model-promotion-bridge-controller-manager > "$OUT/controller.log" 2>&1 || true
  k -n "$NS" get events --sort-by=.lastTimestamp > "$OUT/events.txt" 2>&1 || true
  # Failed requests per window: user (after the one allowed retry) and first try.
  python3 -I - "$OUT/probe.jsonl" "$OUT/windows.txt" > "$OUT/windows.json" <<'EOF'
import json, sys, datetime
rows = []
for l in open(sys.argv[1]):
    try:
        r = json.loads(l)
    except ValueError:
        continue
    r["e"] = int(datetime.datetime.strptime(r["t"], "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=datetime.timezone.utc).timestamp())
    rows.append(r)
out = {"requests": len(rows), "failed": sum(r["code"] != 200 for r in rows), "failed_first_try": sum(r["first"] != 200 for r in rows)}
for l in open(sys.argv[2]):
    name, a, b = l.split()
    w = [r for r in rows if int(a) <= r["e"] <= int(b)]
    out[name] = {"seconds": int(b) - int(a), "requests": len(w), "failed": sum(r["code"] != 200 for r in w),
                 "failed_first_try": sum(r["first"] != 200 for r in w)}
print(json.dumps(out))
EOF
  local w; w=$(cat "$OUT/windows.json")
  for h in 2 3 4 5 6; do
    [ "$(jq ".H$h.failed // 1" <<<"$w")" = 0 ] || H[$h]=refuted
  done
  {
    echo "| Hypothesis | Verdict | Probe in its window (requests / failed / failed first try) | Seconds |"
    echo "|---|---|---|---|"
    echo "| H1 promote A, first 200 | ${H[1]} | - | ${T1:-} |"
    for h in 2 3 4 5 6 7; do
      echo "| H$h | ${H[$h]} | $(jq -r "if .H$h then \"\(.H$h.requests) / \(.H$h.failed) / \(.H$h.failed_first_try)\" else \"-\" end" <<<"$w") | $(jq -r ".H$h.seconds // \"-\"" <<<"$w") |"
    done
    echo
    echo "Probe over the whole run: $(jq -r '"\(.requests) requests, \(.failed) failed, \(.failed_first_try) failed on the first try"' <<<"$w")."
    cat "$OUT/a-vs-b.txt"
    echo "Runner: $(sed -n 's/^model name[[:space:]]*: //p' /proc/cpuinfo | head -1), $(nproc) vCPU, $(free -g | awk '/^Mem:/{print $2}') GiB."
  } | tee "$OUT/summary.md"
  [ -n "${GITHUB_STEP_SUMMARY:-}" ] && cat "$OUT/summary.md" "$OUT/snapshots.txt" >> "$GITHUB_STEP_SUMMARY"
  # Also in the job log: artifacts are not always downloadable where the
  # evidence is written.
  for f in snapshots.txt tampered-init.log windows.json timeline.txt; do
    echo "===== $f"; cat "$OUT/$f" 2>/dev/null || true
  done
  echo "===== events"; tail -60 "$OUT/events.txt" 2>/dev/null || true
  for h in 1 2 3 4 5 6 7; do [ "${H[$h]}" = holds ] || { say "FAIL: H$h refuted"; return 1; }; done
  say "all hypotheses hold"
}

case "${1:-}" in
  all) bucket; cluster; scenarios || true; report ;;
  *) echo "usage: $0 all" >&2; exit 2 ;;
esac
