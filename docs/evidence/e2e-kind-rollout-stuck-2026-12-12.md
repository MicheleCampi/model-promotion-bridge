# e2e on kind: the standard Ready condition and a stuck rollout, 2026-12-12

Workflow `e2e`, run 49002713428 (job 150723074408), PR #12 head f14c490.
Runner AMD EPYC 7763, 4 vCPU, 15 GiB. Same protocol as
`e2e-kind-2026-12-07.md` (H1-H7, written before the first run), with two
changes made before this run and stated in `hack/e2e/run.sh`:

- operator chart **0.25.0** (signed; digest `sha256:6569f396…`, .tgz
  `fdc1eb5d…`, release run 49000393040), whose VllmService carries the
  standard `Ready`, `Reconciling` and `Stalled` conditions (operator ADR-0035);
  the target sets `progressDeadlineSeconds: 120`;
- **H3 is stricter**: the tampered revision must make the ModelPromotion read
  `Ready=False RolloutStuck` and the VllmService `Ready=False RolloutStuck`
  with `Stalled=True`. Until v0.3.0, "RollingOut or RolloutStuck" passed, and
  RolloutStuck had been shown only in envtest.

## Result: 7 of 7 hold, 416 requests, 0 failed

| Hypothesis | Verdict | Probe in its window (requests / failed) | Seconds |
|---|---|---|---|
| H1 promote A, first 200 | holds | (before the probe) | 261 |
| H2 promote B, rollout | holds | 155 / 0 | 491 |
| H3 tampered revision | holds | 61 / 0 | 139 |
| H4 roll back to A | holds | 154 / 0 | 488 |
| H5 registry outage | holds | 38 / 0 | 88 |
| H6 hand edit | holds (reverted in 0 s) | 2 / 0 | 3 |
| H7 location and revision disagree | holds | 5 / 0 | 13 |

H3 in detail: the tampered pod's `model-verify` init container refused the
weights 13 s after the promotion ("Signature mismatch: Hash mismatch for
'config.json'"); 110 s later, past the 120 s progress deadline counted from
the rollout's start, both resources named the stuck rollout:

```
ModelPromotion  Ready=False RolloutStuck: VllmService qwen pinned to revision 7ae55760…;
                target Ready=False RolloutStuck: 1/1 replicas ready; rollout of the current
                spec not complete: 1 replica of the previous spec still running;
                rollout stuck (ProgressDeadlineExceeded)
VllmService     Updating  (same message)
```

The previous revision served throughout (61 requests, 0 failed). The
message no longer says "1/1 on the current spec" for a pod that never
started (the limit stated in `e2e-kind-f1-2026-12-07.md`).
