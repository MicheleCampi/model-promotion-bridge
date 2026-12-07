# Copied unchanged from MicheleCampi/eks-llm-inference-platform scripts/check-staged.py at 57d31a4 (the staging the eks
# models bucket and its DR drill use): the e2e stages and signs weights the same way.
"""Publish the signature of a staged revision and check the bucket holds
exactly what was signed (ADR-0033 of vllm-coldstart-operator).

Run after stage-model.py and after `model_signing sign` wrote
OUT_DIR/model/model.sig. Uploads model.sig next to the weights (one PUT, S3
SHA-256 checksum), then compares the prefix with the signed directory
without downloading it: the same set of keys (nothing added, nothing
missing) and, for every object, the SHA-256 S3 computed on upload equal to
the SHA-256 of the signed file. A model pod verifies the same bytes again
with the signature before vLLM starts; this check catches a bad upload at
staging time instead of at the first cold start.

Usage: check-staged.py OUT_DIR [--endpoint URL]
"""
import argparse, json, os, sys
import boto3
from boto3.s3.transfer import TransferConfig
import importlib.util

_spec = importlib.util.spec_from_file_location("stage", os.path.join(os.path.dirname(os.path.abspath(__file__)), "stage-model.py"))
stage = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(stage)

a = argparse.ArgumentParser()
a.add_argument("out"); a.add_argument("--endpoint")
args = a.parse_args()
staged = json.load(open(os.path.join(args.out, "staged.json")))
bucket, prefix = staged["uri"][len("s3://"):].split("/", 1)
flat = os.path.join(args.out, "model")
sig = os.path.join(flat, "model.sig")
if not os.path.isfile(sig):
    sys.exit("no model.sig: sign the directory first")
want = {f: stage.sha256(os.path.join(flat, f)) for f in sorted(os.listdir(flat))}
if set(want) != set(staged["sha256"]) | {"model.sig"}:
    sys.exit(f"signed directory holds {sorted(want)}, staged {sorted(staged['sha256'])} + model.sig")

s3 = boto3.client("s3", endpoint_url=args.endpoint)
s3.upload_file(sig, bucket, f"{prefix}/model.sig", ExtraArgs={"ChecksumAlgorithm": "SHA256"},
               Config=TransferConfig(multipart_threshold=stage.SINGLE_PUT))

keys = []
for page in s3.get_paginator("list_objects_v2").paginate(Bucket=bucket, Prefix=f"{prefix}/"):
    keys += [o["Key"][len(prefix) + 1:] for o in page.get("Contents", [])]
bad = []
if sorted(keys) != sorted(want):
    bad.append(f"keys in the bucket {sorted(keys)} differ from the signed files {sorted(want)}")
for f, h in want.items():
    got = stage.s3_sha256(s3, bucket, f"{prefix}/{f}")
    if got != h:
        bad.append(f"{f}: S3 SHA-256 {got} differs from the signed file's {h}")
if bad:
    sys.exit("\n".join(bad))
print(f"{staged['uri']}: {len(want)} objects, the signed set and nothing else (S3 SHA-256 checked)")
