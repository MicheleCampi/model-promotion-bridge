# model-promotion-bridge

[![ci](https://github.com/MicheleCampi/model-promotion-bridge/actions/workflows/ci.yml/badge.svg)](https://github.com/MicheleCampi/model-promotion-bridge/actions/workflows/ci.yml) [![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/MicheleCampi/model-promotion-bridge/badge)](https://scorecard.dev/viewer/?uri=github.com/MicheleCampi/model-promotion-bridge)

A Kubernetes controller, in Go on controller-runtime, that keeps a served model
on the revision a model registry promoted. MLflow decides *which* version is in
production; the controller pins that exact revision on the
[vllm-coldstart-operator](https://github.com/MicheleCampi/vllm-coldstart-operator)
resource that serves it, and keeps it pinned.

```yaml
apiVersion: promotion.michelecampi.dev/v1alpha1
kind: ModelPromotion
metadata: {name: qwen-7b, namespace: team-demo}
spec:
  registry: {url: http://mlflow.mlflow:5000}
  model: qwen2.5-7b-instruct
  alias: production          # follow this alias
  target:
    kind: FleetService       # or VllmService
    name: qwen-7b-fleet
    spec: {replicas: 1, template: {gpu: 1, cpu: "3", memory: 11Gi}}
```

```
$ kubectl get mp -n team-demo
NAME      MODEL                 ALIAS        VERSION   TARGET   READY   AGE
qwen-7b   qwen2.5-7b-instruct   production   2         Ready    True    3d
```

When someone moves the `production` alias in MLflow, the controller re-pins the
FleetService within one interval and records a `Promoted` event naming the old
and the new revision.

## The gap this closes

A GPU session on 2026-07-04 left a
[provenance file](https://github.com/MicheleCampi/vllm-coldstart-operator/blob/17cfcbb11aca9813d5110aad1b89aae6baa1949b/hack/gpu-session/runs/2026-07-04/PROVENANCE-session.txt)
with the container image pinned by digest and the model snapshot added by hand
as a bare commit SHA: the manifest had declared only
`model: Qwen/Qwen2.5-7B-Instruct`, a name and not a revision. One artefact in
the pod was reproducible and the other was not. Here the registry owns the
revision, and the cluster serves exactly it.

## How it works

| Step | What happens |
|---|---|
| Resolve | `GET /api/2.0/mlflow/registered-models/alias` for `model@alias`; the revision is the version's `hf_revision` tag (`spec.revisionTag`) |
| Build | the target's spec from `spec.target.spec`, plus `model` from the version's source and `--revision <sha>` in `extraArgs`; provenance annotations `model.michelecampi.dev/*` |
| Apply | server-side apply, field owner `model-promotion-bridge`, owner reference to the ModelPromotion; the operator's own CRD validates the result |
| Report | conditions `Ready` (`True` only once the promoted revision serves: the operator reports phase Ready for the generation just applied; else `RollingOut` or `RolloutStuck`), `Resolved`, `RegistryAvailable`; `status.version`, `status.revision`, `status.targetPhase` (the operator's phase); an Event on each promotion |

The controller watches the targets it owns, so a hand edit of the pin is
reverted at once, not at the next poll.

**Signed weights from a bucket.** A version whose source is an `s3://`
location (weights staged at `<bucket>/<model>/<revision>`, as the
[eks models bucket](https://github.com/MicheleCampi/eks-llm-inference-platform)
is) is served from that location, without `--revision`: the location is the
pin, and it must end in the version's revision tag or the promotion is refused
(`Ready=False InvalidPromotion`, target untouched). It is served only by a
`VllmService` with `modelSignature`, so the pod verifies the weights against
their OpenSSF Model Signing signature before vLLM starts: no signature, no
deployment.

## Decisions worth arguing about

**An outage is never reported as "nothing promoted".** MLflow answers a missing
alias with `INVALID_PARAMETER_VALUE` and a missing model with
`RESOURCE_DOES_NOT_EXIST` (recorded from a real MLflow 3.15.1 in
[`internal/mlflow/testdata`](internal/mlflow/testdata)). Only those two codes
mean "nothing to serve". Any other answer, a proxy's bare 404 included, is an
outage: `RegistryAvailable=False`, retried with backoff. In both cases the
target is left as it is: what is serving keeps serving.

**No pin, no deployment.** A promoted version without the revision tag is
refused rather than served from the model repo's default branch, and the alias
`latest` is refused at admission (a CEL rule in the CRD): MLflow resolves it to
the newest registration, not to a promotion. A `--revision` or
`--tokenizer-revision` in the target's arguments is refused, because it would
compete with the pin.

**The operator does not know MLflow exists.** The registry decides, this
controller pins, the operator serves. Swapping the registry touches one package.

**Secrets are read uncached.** Credentials (`spec.registry.credentialsSecretRef`,
a `token` or `username`/`password`) are read straight from the API server: through
the cache, the manager would list, watch and hold every Secret of the cluster.

## What is not standard, said up front

- **It writes to the cluster, not to git.** Git holds the intent (which alias a
  service follows); the registry holds the decision; the applied revision shows
  in `status` and Events rather than in a git diff. The standard alternative is
  a git write-back, as Flux image-update-automation does, at the price of git
  credentials in the cluster.
- **It polls the registry** (`spec.interval`, default 5m). That is the usual
  shape for this pattern (Flux's image reflector polls too); MLflow webhooks
  would cut the delay and are not used yet.
- **The revision travels in `extraArgs`**, because the operator has no field
  for it. A first-class `spec.modelRevision` in the operator would be the
  standard fix.
- **The ClusterRole can read any Secret** (`get` only). Installed per namespace,
  a Role would narrow it; not done yet.

## Tests and CI

```
make test       # unit tests + envtest: a real kube-apiserver and etcd
```

- `internal/mlflow`: the HTTP client against answers recorded from a real MLflow
  3.15.1, plus the outages (refused connection, 5xx, bare 404, unknown code).
- `internal/controller`: envtest with this CRD **and the CRDs of
  vllm-coldstart-operator v0.25.0** (checked by SHA-256 in CI), on Kubernetes
  1.34 and 1.37. A target with a field the operator does not know is refused by
  the operator's own schema, and the reason reaches the ModelPromotion's status.
  Each test was checked to fail with the behaviour it guards removed.
- **End to end on kind** ([evidence](docs/evidence/e2e-kind-2026-12-07.md),
  workflow [`e2e`](.github/workflows/e2e.yml), on every pull request that
  touches the code, on tags and monthly): a real MLflow 3.15.1, the signed
  operator chart 0.25.0, this controller, vLLM v0.34.0 on CPU serving signed
  weights. Seven hypotheses written before the first run, all hold: a
  promotion rolls out, a tampered revision is stopped by its signature check
  while the previous one keeps serving, the alias moved back rolls back, a
  registry outage leaves the target alone, a hand edit is reverted in 3 s, a
  version whose location and revision disagree is refused; a probe saw 314
  requests and 0 failures across all of it. Finding F1 of that run: while the
  tampered revision could not start, every status still said `Ready`; fixed
  in v0.3.0 with operator 0.24.0 (`Ready=False RollingOut`, VllmService
  `Updating`), and the e2e now requires it
  ([evidence](docs/evidence/e2e-kind-f1-2026-12-07.md): 7 of 7 hold, 313
  requests, 0 failed). From v0.4.0 `Ready` follows the operator's standard
  `Ready` condition (operator 0.25.0) and the e2e requires the tampered
  revision to read `RolloutStuck`, with the VllmService `Stalled=True`
  ([evidence](docs/evidence/e2e-kind-rollout-stuck-2026-12-12.md): 7 of 7
  hold, 416 requests, 0 failed).
- CI also runs golangci-lint, govulncheck, a check that the CRD and RBAC match
  the Go markers, gitleaks on the full history and actionlint.

## Supply chain

On a `v*` tag the [release workflow](.github/workflows/release.yml) builds a
distroless, non-root, static image for amd64 and arm64, signs it with cosign
keyless and attests its build provenance (SLSA Build L2). Verify:

```
cosign verify ghcr.io/michelecampi/model-promotion-bridge:v0.4.0 \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity https://github.com/MicheleCampi/model-promotion-bridge/.github/workflows/release.yml@refs/tags/v0.4.0
gh attestation verify oci://ghcr.io/michelecampi/model-promotion-bridge:v0.4.0 --repo MicheleCampi/model-promotion-bridge
```

## Install

Needs the CRDs of vllm-coldstart-operator v0.24.0 or later in the cluster;
from 0.25.0 `Ready` follows the target's standard `Ready` condition
(ADR-0035), and a rollout past its progress deadline reads `RolloutStuck`.
With an operator before 0.24.0 `Ready` follows the target's phase alone,
which reads Ready while a new revision cannot start (F1).

```
kubectl apply -k config/default
kubectl apply -f config/samples/fleet.yaml
```

## History

Until v0.1.0 this repository was a Python CLI that rendered the same manifest
as YAML for GitOps; it produced `teams/demo/qwen-7b-fleet.yaml` in
[gke-llm-inference-platform](https://github.com/MicheleCampi/gke-llm-inference-platform).
That version is at commit
[`20fd796`](https://github.com/MicheleCampi/model-promotion-bridge/tree/20fd796).
