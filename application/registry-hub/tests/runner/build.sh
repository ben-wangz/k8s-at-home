#!/bin/sh
set -eu

runner_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
repo=$(git -C "$runner_dir" rev-parse --show-toplevel)
commit=$(git -C "$repo" rev-parse --verify "${1:-HEAD}^{commit}")
name="rh-runner-build-$(printf %.12s "$commit")"
image="container-registry.internal.home.geekcity.tech:32443/registry-hub/case-runner:dev-$(printf %.12s "$commit")"
app=application/registry-hub
staging=$(mktemp -d)
trap 'rm -rf "$staging"' EXIT
repository_chart="$repo/$app/chart/charts"
test -d "$repository_chart"
git -C "$repo" archive "$commit" "$app/tests" "$app/chart" "$app/container/Containerfile" > "$staging/source.tar"
tar -rf "$staging/source.tar" -C "$repo" "$app/chart/charts"
gzip "$staging/source.tar"
python3 - "$runner_dir/build-job.yaml" "$staging/job.yaml" "$name" "$commit" "$image" "${GOPROXY:-https://goproxy.cn,direct}" <<'PY'
import json
from pathlib import Path
import sys

source, output, name, commit, image, proxy = sys.argv[1:]
text = Path(source).read_text()
for key, value in dict(BUILD_NAME=name, BUILD_COMMIT=commit, BUILD_IMAGE=image, BUILD_GO_PROXY=json.dumps(proxy)).items():
    text = text.replace('${' + key + '}', value)
Path(output).write_text(text)
PY
kubectl -n develop create configmap "$name" --from-file="source.tar.gz=$staging/source.tar.gz"
if ! kubectl -n develop create -f "$staging/job.yaml"; then
    kubectl -n develop delete configmap "$name" --ignore-not-found
    exit 1
fi
uid=$(kubectl -n develop get job "$name" -o jsonpath='{.metadata.uid}') || {
    kubectl -n develop delete job "$name" --ignore-not-found
    kubectl -n develop delete configmap "$name" --ignore-not-found
    exit 1
}
if [ -z "$uid" ] || ! kubectl -n develop patch configmap "$name" --type=merge -p "{\"metadata\":{\"ownerReferences\":[{\"apiVersion\":\"batch/v1\",\"kind\":\"Job\",\"name\":\"$name\",\"uid\":\"$uid\",\"blockOwnerDeletion\":false}]}}"; then
    kubectl -n develop delete job "$name" --ignore-not-found
    kubectl -n develop delete configmap "$name" --ignore-not-found
    exit 1
fi
printf 'Job %s\nImage %s\n' "$name" "$image"
