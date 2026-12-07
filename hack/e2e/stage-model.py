# Copied unchanged from MicheleCampi/eks-llm-inference-platform scripts/stage-model.py at 57d31a4 (the staging the eks
# models bucket and its DR drill use): the e2e stages and signs weights the same way.
"""Stage a Hugging Face model revision into S3, for vLLM's Run:ai Model
Streamer (--load-format runai_streamer, model s3://...).

The revision is resolved to its Hub commit sha and the files go to
s3://BUCKET/<model, lower case, "/" -> "--">/<sha>/, so a URI names exactly one
set of weights. Every downloaded file is checked against the Hub's own
digest of that revision (SHA-256 for LFS files, the git blob id for the
others) before anything is uploaded. Each object is uploaded in one PUT with
an S3 SHA-256 checksum, which S3 computes and checks on its side; an object
already there with the same SHA-256 is kept (re-running is cheap and never
rewrites a revision). The files are also copied, symlinks resolved, to
OUT_DIR/model: the directory the staging workflow signs (OpenSSF Model
Signing, ADR-0033 of vllm-coldstart-operator) and scripts/check-staged.py
compares with the bucket. Writes OUT_DIR/staged.json with the URI.
Used by workflow models-stage (real bucket, OIDC role) and by
experiments/weights-s3 and tests/dr-rebuild (S3-compatible server on the
runner, --endpoint).

Usage: stage-model.py MODEL REVISION BUCKET OUT_DIR [--endpoint URL] [--create-bucket]
"""
import argparse, base64, hashlib, json, os, shutil, sys
import boto3
from boto3.s3.transfer import TransferConfig
from botocore.exceptions import ClientError
from huggingface_hub import HfApi, snapshot_download

PATTERNS = ["*.json", "*.safetensors", "*.txt", "*.model"]
# One PUT per object, so S3's ChecksumSHA256 is the SHA-256 of the whole
# file (a multipart upload gets a checksum of part checksums). 5 GB is S3's
# limit for one PUT; a larger file is refused here (ADR-0033: out of scope).
SINGLE_PUT = 5 * 1024**3


def sha256(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for b in iter(lambda: f.read(1 << 20), b""):
            h.update(b)
    return h.hexdigest()


def git_blob_id(path):
    with open(path, "rb") as f:
        data = f.read()
    return hashlib.sha1(b"blob %d\0" % len(data) + data).hexdigest()


def s3_sha256(s3, bucket, key):
    """Hex SHA-256 S3 holds for the object, None if absent or not a full-object SHA-256."""
    try:
        h = s3.head_object(Bucket=bucket, Key=key, ChecksumMode="ENABLED")
    except ClientError as e:
        if e.response["Error"]["Code"] in ("404", "NoSuchKey", "NotFound"):
            return None
        raise
    c = h.get("ChecksumSHA256")
    if not c or "-" in c:
        return None
    return base64.b64decode(c).hex()


def main():
    a = argparse.ArgumentParser()
    a.add_argument("model"); a.add_argument("revision"); a.add_argument("bucket"); a.add_argument("out")
    a.add_argument("--endpoint"); a.add_argument("--create-bucket", action="store_true")
    args = a.parse_args()

    api = HfApi()
    info = api.model_info(args.model, revision=args.revision, files_metadata=True)
    sha = info.sha
    hub = {s.rfilename: s for s in info.siblings}
    d = snapshot_download(args.model, revision=sha, allow_patterns=PATTERNS)
    flat = os.path.join(args.out, "model")
    shutil.rmtree(flat, ignore_errors=True)
    os.makedirs(flat)

    files = []
    for f in sorted(os.listdir(d)):
        p = os.path.join(d, f)
        s = hub.get(f)
        if s is None:
            sys.exit(f"{f}: not in the Hub's file list of {sha}")
        digest = sha256(p)
        if s.lfs:
            if digest != s.lfs.sha256:
                sys.exit(f"{f}: SHA-256 {digest} differs from the Hub's {s.lfs.sha256}")
        elif git_blob_id(p) != s.blob_id:
            sys.exit(f"{f}: git blob id differs from the Hub's {s.blob_id}")
        size = os.path.getsize(p)
        if size >= SINGLE_PUT:
            sys.exit(f"{f}: {size} bytes, above one S3 PUT (5 GB)")
        shutil.copyfile(p, os.path.join(flat, f))
        files.append((f, size, digest))
    print(f"{len(files)} files match the Hub's digests of {args.model}@{sha}")

    s3 = boto3.client("s3", endpoint_url=args.endpoint)
    if args.create_bucket:
        s3.create_bucket(Bucket=args.bucket, CreateBucketConfiguration={"LocationConstraint": s3.meta.region_name})
    prefix = f"{args.model.lower().replace('/', '--')}/{sha}"
    one_put = TransferConfig(multipart_threshold=SINGLE_PUT)
    uploaded = 0
    for f, size, digest in files:
        key = f"{prefix}/{f}"
        if s3_sha256(s3, args.bucket, key) == digest:
            continue
        s3.upload_file(os.path.join(flat, f), args.bucket, key,
                       ExtraArgs={"ChecksumAlgorithm": "SHA256"}, Config=one_put)
        uploaded += 1
    uri = f"s3://{args.bucket}/{prefix}"
    json.dump({"model": args.model, "revision": sha, "uri": uri, "files": [[f, s] for f, s, _ in files],
               "sha256": {f: h for f, _, h in files}},
              open(f"{args.out}/staged.json", "w"), indent=1)
    print(f"staged {args.model}@{sha} to {uri}: {len(files)} files ({uploaded} uploaded), {sum(s for _, s, _ in files)/1e9:.2f} GB")


if __name__ == "__main__":
    main()
