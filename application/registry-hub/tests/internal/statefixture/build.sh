#!/bin/sh
set -eu

dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
exec "$dir/../../internal/fixtureimage/build.sh" state "$dir/build-job.yaml"
