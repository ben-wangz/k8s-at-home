#!/bin/sh
set -eu

dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
exec "$dir/../../../internal/fixtureimage/build.sh" upstream "$dir/build-job.yaml"
