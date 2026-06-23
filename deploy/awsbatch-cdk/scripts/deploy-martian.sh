#!/usr/bin/env bash
#
# Step 2 helper: ship the locally-built Martian + the test pipeline onto EFS,
# via the S3 staging bucket and an SSM run-command on the head node.
#
# The laptop can't mount EFS directly, so the path is:
#   local `make tarball`  ->  s3://<staging>  ->  (SSM) head node untars to /mnt/efs
#
# Usage:  AWS_PROFILE=emu_dev ./scripts/deploy-martian.sh
# Requires: aws CLI logged in (aws sso login --profile emu_dev), the CDK stack
# already deployed, and being run from deploy/awsbatch-cdk/.
set -euo pipefail

STACK=${STACK:-MartianAwsBatchStack}
PROFILE_ARGS=()
[ -n "${AWS_PROFILE:-}" ] && PROFILE_ARGS=(--profile "$AWS_PROFILE")
REPO_ROOT=$(cd "$(dirname "$0")/../../.." && pwd)
HERE=$(cd "$(dirname "$0")/.." && pwd)

out() { aws "${PROFILE_ARGS[@]}" cloudformation describe-stacks --stack-name "$STACK" \
  --query "Stacks[0].Outputs[?OutputKey=='$1'].OutputValue" --output text; }

BUCKET=$(out StagingBucket)
HEAD=$(out HeadInstanceId)
echo "staging bucket : $BUCKET"
echo "head instance  : $HEAD"

echo "==> building martian binaries (linux/amd64)"
make -C "$REPO_ROOT" mrp mrjob mro >/dev/null
# Package only what the head node + workers need: binaries, the python adapter,
# and jobmanagers (config.json + awsbatch_fargate.template + awsbatch_queue.py). We skip
# the web UI on purpose (we run mrp with --disable-ui), which also avoids the
# node/yarn build that `make tarball` would trigger. Extract layout keeps bin/
# and jobmanagers/ as siblings so util.RelPath resolves correctly.
tar -C "$REPO_ROOT" -czf /tmp/martian-min.tar.gz bin/mrp bin/mrjob bin/mro adapters jobmanagers

echo "==> uploading to s3"
aws "${PROFILE_ARGS[@]}" s3 cp /tmp/martian-min.tar.gz "s3://$BUCKET/martian.tar.gz"
# Pipeline (.mro + stages) as a second tarball.
tar -C "$HERE" -czf /tmp/awsbatch-pipeline.tar.gz pipeline
aws "${PROFILE_ARGS[@]}" s3 cp /tmp/awsbatch-pipeline.tar.gz "s3://$BUCKET/pipeline.tar.gz"

echo "==> extracting onto EFS via SSM (strips the top-level martian-<ver> dir)"
CMD_ID=$(aws "${PROFILE_ARGS[@]}" ssm send-command \
  --instance-ids "$HEAD" \
  --document-name "AWS-RunShellScript" \
  --comment "deploy martian to EFS" \
  --parameters commands="[
    \"set -euxo pipefail\",
    \"aws s3 cp s3://$BUCKET/martian.tar.gz /tmp/martian.tar.gz\",
    \"aws s3 cp s3://$BUCKET/pipeline.tar.gz /tmp/pipeline.tar.gz\",
    \"rm -rf /mnt/efs/martian && mkdir -p /mnt/efs/martian\",
    \"tar xzf /tmp/martian.tar.gz -C /mnt/efs/martian\",
    \"rm -rf /mnt/efs/pipelines/awsbatch && mkdir -p /mnt/efs/pipelines/awsbatch\",
    \"tar xzf /tmp/pipeline.tar.gz -C /mnt/efs/pipelines/awsbatch --strip-components=1\",
    \"ls -R /mnt/efs/martian/bin /mnt/efs/martian/jobmanagers | head\"
  ]" \
  --query "Command.CommandId" --output text)
echo "    SSM command: $CMD_ID"
echo "==> waiting for completion"
aws "${PROFILE_ARGS[@]}" ssm wait command-executed --command-id "$CMD_ID" --instance-id "$HEAD" || true
aws "${PROFILE_ARGS[@]}" ssm get-command-invocation --command-id "$CMD_ID" --instance-id "$HEAD" \
  --query "{Status:Status,Out:StandardOutputContent,Err:StandardErrorContent}" --output text

cat <<EOF

Done. Now connect and run mrp:
  $(out SsmConnect)
  # on the head node:
  export MRO_BATCH_QUEUE=$(out MroBatchQueue) MRO_BATCH_JOBDEF=$(out MroBatchJobDef)
  export PATH=/mnt/efs/martian/bin:\$PATH MROPATH=/mnt/efs/pipelines/awsbatch
  cd /mnt/efs/runs
  mrp --jobmode=awsbatch_fargate --disable-ui /mnt/efs/pipelines/awsbatch/pipeline.mro HELLO_BATCH_real
EOF
