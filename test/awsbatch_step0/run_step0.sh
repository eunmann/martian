#!/usr/bin/env bash
#
# Step 0: run the awsbatch_fargate jobmode end-to-end on this machine, with NO real AWS.
#
# The `fake-aws` stub stands in for the AWS CLI: `submit-job` runs each stage
# chunk locally in the background and `describe-jobs` reports liveness, so the
# full Martian remote-jobmode contract (render template -> submit -> parse
# jobid -> poll queue -> detect completion) is exercised exactly as it will be
# against real AWS Batch. Only the `aws` binary differs between here and prod.
#
set -euo pipefail

cd "$(dirname "$0")"
HERE=$PWD
REPO=$(cd ../.. && pwd)

# On exit, reap any detached worker processes fake-aws left behind.
reap() {
    [ -d "$HERE/.fake_batch" ] || return 0
    for m in "$HERE"/.fake_batch/fake-*; do
        case "$m" in *.rc) continue;; esac
        [ -f "$m" ] && kill "$(cat "$m")" 2>/dev/null || true
    done
}
trap reap EXIT

# Shadow the real `aws` with our stub (the template calls `aws`, not
# `fake-aws`), then add the freshly built martian binaries.
mkdir -p "$HERE/fakebin"
ln -sf "$HERE/fake-aws" "$HERE/fakebin/aws"
export PATH="$HERE/fakebin:$REPO/bin:$PATH"
export MROPATH="$HERE"

export FAKE_BATCH_STATE="$HERE/.fake_batch"
rm -rf "$FAKE_BATCH_STATE" HELLO_BATCH_step0 ROUTING

# These are validated at startup (config.json "envs"); values are dummies here.
export MRO_BATCH_QUEUE="fake-queue"
export MRO_BATCH_JOBDEF="fake-jobdef"

echo "aws -> $(command -v aws)"
echo "mrp -> $(command -v mrp)"
echo

echo "== awsbatch_fargate happy path =="
mrp --jobmode=awsbatch_fargate --disable-ui --maxjobs=4 \
    pipeline.mro HELLO_BATCH_step0

# --- awsbatch_ec2 per-stage routing (regression cover for the token parser) ---
echo
echo "== awsbatch_ec2 routing =="
export FAKE_AWS_LOG="$HERE/.route.log"
export MRO_BATCH_QUEUE_GPU=gpu-spot MRO_BATCH_QUEUE_GPU_OD=gpu-od
export MRO_BATCH_JOBDEF_GPU=def-gpu MRO_BATCH_QUEUE_HIGHMEM=highmem-spot
export MRO_JOBRESOURCES="od:queue=highmem;train:gpu=2,ondemand"
rm -rf ROUTING "$FAKE_AWS_LOG"
mrp --jobmode=awsbatch_ec2 --disable-ui --maxjobs=4 routing.mro ROUTING

# Assert each stage routed to the expected queue/jobdef/resources.
assert_route() {  # $1=stage substring  $2=expected fragment
    grep -q "ROUTE name=ID_ROUTING_ROUTING_$1.*$2" "$FAKE_AWS_LOG" \
        || { echo "ROUTING ASSERTION FAILED: $1 expected '$2'"; grep ROUTE "$FAKE_AWS_LOG"; exit 1; }
}
assert_route CPU      "queue=fake-queue jobdef=fake-jobdef rr=\[VCPU=1,MEMORY=2048\]"
assert_route ONDEMAND "queue=highmem-spot"
assert_route GPU      "queue=gpu-od jobdef=def-gpu rr=\[VCPU=4,MEMORY=4096,GPU=2\]"
echo "routing assertions passed"
