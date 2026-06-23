#!/usr/bin/env bash
#
# Step 1: prove the cloud plumbing WITHOUT Martian. Submit a Batch job that
# mounts EFS and writes a file, then read that file back from the head node over
# SSM. If both succeed, EFS + Batch + image pull (no NAT) + IAM + the shared-path
# assumption all work, and Step 2 (real Martian) can proceed.
#
# Usage:  AWS_PROFILE=emu_dev ./scripts/smoke-test-batch.sh
set -euo pipefail

STACK=${STACK:-MartianAwsBatchStack}
PROFILE_ARGS=()
[ -n "${AWS_PROFILE:-}" ] && PROFILE_ARGS=(--profile "$AWS_PROFILE")

out() { aws "${PROFILE_ARGS[@]}" cloudformation describe-stacks --stack-name "$STACK" \
  --query "Stacks[0].Outputs[?OutputKey=='$1'].OutputValue" --output text; }

QUEUE=$(out MroBatchQueue)
JOBDEF=$(out MroBatchJobDef)
HEAD=$(out HeadInstanceId)
STAMP="smoke-$(date +%s)"
echo "queue=$QUEUE jobdef=$JOBDEF head=$HEAD stamp=$STAMP"

echo "==> submitting a job that writes /mnt/efs/$STAMP"
JOB_ID=$(aws "${PROFILE_ARGS[@]}" batch submit-job \
  --job-name "$STAMP" \
  --job-queue "$QUEUE" \
  --job-definition "$JOBDEF" \
  --container-overrides '{
    "command": ["bash","-c","echo hello-from-batch > /mnt/efs/'"$STAMP"'; ls -l /mnt/efs/'"$STAMP"'"]
  }' \
  --query jobId --output text)
echo "    jobId=$JOB_ID"

echo "==> waiting for job to finish (RUNNABLE->...->SUCCEEDED can take ~1-2 min cold)"
while :; do
  ST=$(aws "${PROFILE_ARGS[@]}" batch describe-jobs --jobs "$JOB_ID" \
        --query "jobs[0].status" --output text)
  echo "    status=$ST"
  case "$ST" in SUCCEEDED|FAILED) break;; esac
  sleep 10
done
[ "$ST" = SUCCEEDED ] || { echo "job did not succeed"; exit 1; }

echo "==> reading the file back from the head node via SSM"
CMD_ID=$(aws "${PROFILE_ARGS[@]}" ssm send-command --instance-ids "$HEAD" \
  --document-name AWS-RunShellScript \
  --parameters commands="[\"cat /mnt/efs/$STAMP\"]" \
  --query "Command.CommandId" --output text)
aws "${PROFILE_ARGS[@]}" ssm wait command-executed --command-id "$CMD_ID" --instance-id "$HEAD" || true
RESULT=$(aws "${PROFILE_ARGS[@]}" ssm get-command-invocation --command-id "$CMD_ID" \
  --instance-id "$HEAD" --query "StandardOutputContent" --output text)
echo "    head sees: $RESULT"
[ "$RESULT" = "hello-from-batch" ] && echo "SMOKE TEST PASSED" || { echo "MISMATCH"; exit 1; }
