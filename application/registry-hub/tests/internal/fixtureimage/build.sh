#!/bin/sh
set -eu

kind=$1
job_template=$2
dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
repo=$(git -C "$dir" rev-parse --show-toplevel)
app=application/registry-hub
revision=$(git -C "$repo" rev-parse --verify HEAD)
if [ -n "$(git -C "$repo" status --porcelain -- "$app/tests" "$app/src")" ]; then
    printf '%s\n' 'Commit fixture source changes before building.' >&2
    exit 1
fi
if [ "$(kubectl config current-context)" != develop ]; then
    printf '%s\n' 'Select the develop Kubernetes context before building.' >&2
    exit 1
fi
platform=$(printf '%s' "${REGISTRY_HUB_TEST_PLATFORM:-linux/amd64}" | tr -d '[:space:]')
case "$platform" in
    linux/amd64|linux/arm64) ;;
    *) printf 'Unsupported fixture platform: %s\n' "$platform" >&2; exit 1 ;;
esac
staging=$(mktemp -d)
trap 'rm -rf "$staging"' EXIT
mkdir "$staging/checkout" "$staging/context"
git -C "$repo" archive "$revision" "$app/tests" "$app/src" > "$staging/checkout.tar"
tar -xf "$staging/checkout.tar" -C "$staging/checkout"
image=$(REGISTRY_HUB_TEST_PLATFORM="$platform" go -C "$staging/checkout/$app/tests" run ./cmd/fixture-context \
    -kind "$kind" -repo "$staging/checkout" -output "$staging/context")
name="rh-$kind-build-$(printf %.12s "$revision")-$(date +%s)"
tar -czf "$staging/source.tar.gz" -C "$staging/context" .
python3 -I - "$job_template" "$staging/job.yaml" "$name" "$revision" "$image" "$platform" "${GOPROXY:-https://goproxy.cn,direct}" <<'PYJOB'
import json
from pathlib import Path
import sys

source, output, name, revision, image, platform, proxy = sys.argv[1:]
text = Path(source).read_text()
for key, value in dict(BUILD_NAME=name, BUILD_COMMIT=revision, BUILD_IMAGE=image,
                       BUILD_PLATFORM=platform, BUILD_GO_PROXY=json.dumps(proxy)).items():
    text = text.replace('${' + key + '}', value)
Path(output).write_text(text)
PYJOB
kubectl --context develop -n develop create configmap "$name" --from-file="source.tar.gz=$staging/source.tar.gz"
if ! uid=$(kubectl --context develop -n develop create -f "$staging/job.yaml" -o jsonpath='{.metadata.uid}'); then
    kubectl --context develop -n develop delete configmap "$name" --ignore-not-found
    exit 1
fi
if [ -z "$uid" ] || ! kubectl --context develop -n develop patch configmap "$name" --type=merge \
    -p "{\"metadata\":{\"ownerReferences\":[{\"apiVersion\":\"batch/v1\",\"kind\":\"Job\",\"name\":\"$name\",\"uid\":\"$uid\"}]}}"; then
    kubectl --context develop -n develop delete job "$name" --ignore-not-found
    kubectl --context develop -n develop delete configmap "$name" --ignore-not-found
    exit 1
fi
printf 'Job %s\nImage %s\nRevision %s\n' "$name" "$image" "$revision"
