"""What a person does in the MLflow registry during the e2e, through MLflow's
own Python client, run inside the MLflow pod (kubectl exec -i ... python -).

  register MODEL SOURCE REVISION NOTE   a new version; prints its number
  alias MODEL ALIAS VERSION             point ALIAS at VERSION (a promotion)
  show MODEL ALIAS                      the version ALIAS points at, as JSON
"""
import json
import sys

from mlflow import MlflowClient
from mlflow.exceptions import MlflowException

c = MlflowClient(tracking_uri="http://localhost:5000", registry_uri="http://localhost:5000")
cmd, args = sys.argv[1], sys.argv[2:]
if cmd == "register":
    model, source, revision, note = args
    try:
        c.create_registered_model(model)
    except MlflowException as e:
        if e.error_code != "RESOURCE_ALREADY_EXISTS":
            raise
    v = c.create_model_version(model, source, tags={"hf_revision": revision, "note": note})
    print(v.version)
elif cmd == "alias":
    model, alias, version = args
    c.set_registered_model_alias(model, alias, version)
    print(f"{model}@{alias} -> version {version}")
elif cmd == "show":
    model, alias = args
    v = c.get_model_version_by_alias(model, alias)
    print(json.dumps({"version": v.version, "source": v.source, "tags": v.tags}))
else:
    sys.exit(f"unknown command {cmd}")
