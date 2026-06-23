# Martian on AWS Batch — minimal CDK (Go)

Provisions the smallest reasonable infrastructure to run Martian's AWS Batch
jobmodes (`awsbatch_fargate`, `awsbatch_ec2`) for real, and tear it all down with
one command. Built for the
`emu_dev` AWS SSO profile (a personal account).

## What it creates (one CloudFormation stack)

- **VPC** — public subnets only, **no NAT gateway** (cost saver).
- **EFS** — the shared POSIX filesystem the head node and all workers mount at
  `/mnt/efs`. Martian coordinates entirely through files here.
- **AWS Batch on Fargate** — compute environment (scales to zero), job queue, and
  an ECS Fargate job definition with the EFS volume and `assignPublicIp` enabled
  (so workers pull images without a NAT).
- **Head EC2** — a `t3.small` (Amazon Linux 2023) where `mrp` runs; EFS is
  auto-mounted via UserData; access via SSM Session Manager (no SSH keys).
- **S3 staging bucket** — conduit to copy the local Martian build onto EFS.
- **IAM** — task execution role, job role, and a head instance role
  (SSM + Batch submit/describe + read staging bucket).

## Why this shape

Martian's remote jobmodes coordinate through a shared filesystem, so the head
node and every Batch worker must see the **same absolute paths**. We install
Martian + the pipeline on EFS at `/mnt/efs/...` and mount EFS at `/mnt/efs` in
both places. The worker container is a stock `python:3.12` image (the Python
adapter is pure stdlib); Martian itself comes from EFS.

## Prerequisites

- **Node.js + AWS CDK CLI**: `npm i -g aws-cdk` (the Go app still needs the CLI
  to synth/deploy). `npx aws-cdk` also works.
- **Go 1.24+** (this module builds with the repo toolchain).
- **AWS CLI v2**, logged in (e.g. `aws sso login`) with a profile pointing at the
  account/region you want to deploy into. Note an `[sso-session]` is not itself a
  profile; use a `[profile …]` (or the `default` profile) that references it.
- Martian buildable locally (`make` at the repo root) on linux/amd64.

## Usage

```bash
cd deploy/awsbatch-cdk
# uses your default AWS profile (set AWS_PROFILE to deploy elsewhere)

# one-time per account/region
cdk bootstrap

# deploy the whole stack
cdk deploy            # prints outputs: MRO_BATCH_QUEUE, MRO_BATCH_JOBDEF, HeadInstanceId, ...

# --- Step 1: prove the infra works, no Martian ---
./scripts/smoke-test-batch.sh     # submits an EFS-writing job; reads it back from the head

# --- Step 2: real Martian run ---
./scripts/deploy-martian.sh       # build tarball -> S3 -> extract onto /mnt/efs
# then connect to the head node (command also printed as the SsmConnect output):
aws ssm start-session --target <HeadInstanceId>
#   on the head node:
export MRO_BATCH_QUEUE=<output> MRO_BATCH_JOBDEF=<output>
export PATH=/mnt/efs/martian/bin:$PATH MROPATH=/mnt/efs/pipelines/awsbatch
cd /mnt/efs/runs
mrp --jobmode=awsbatch_fargate --disable-ui /mnt/efs/pipelines/awsbatch/pipeline.mro HELLO_BATCH_real
#   expect: "loud: HELLO, AWS BATCH!" and a pipestance under /mnt/efs/runs

# --- TEAR DOWN (do this after every session) ---
cdk destroy
```

## Production tier: EC2 + GPU + spot/on-demand routing

The Fargate jobmode (`awsbatch_fargate`) is simple but capped at 16 vCPU / 120 GB and has
no GPUs. For production, deploy the **EC2 tier** and use the **`awsbatch_ec2`**
jobmode, which adds: arbitrary instance sizes (Batch picks best-fit), GPUs, and
**per-stage routing** to spot vs on-demand (and cpu vs gpu) queues — so e.g. a GPU
training stage runs on-demand (no interruption) while everything else uses cheap
spot (Martian retries reclaims; detection takes ~5-6 min, fine for long stages).

```bash
cdk deploy --context ec2=true      # adds cpu/gpu x spot/on-demand CEs + queues
```

Wire the new outputs into the head node's env, then run with `--jobmode=awsbatch_ec2`:

```bash
export MRO_BATCH_QUEUE=<MroBatchQueueEc2>        # cpu spot  (default)
export MRO_BATCH_QUEUE_OD=<MroBatchQueueEc2Od>   # cpu on-demand
export MRO_BATCH_QUEUE_GPU=<MroBatchQueueGpu>    # gpu spot
export MRO_BATCH_QUEUE_GPU_OD=<MroBatchQueueGpuOd>
export MRO_BATCH_JOBDEF=<MroBatchJobDefEc2>
export MRO_BATCH_JOBDEF_GPU=<MroBatchJobDefGpu>
# route stages by name -> resources value (semicolon-separated NAME:VALUE):
export MRO_JOBRESOURCES="train:gpu=1,ondemand;big:ondemand"
mrp --jobmode=awsbatch_ec2 ...
```

A stage opts into routing in its `.mro` with `using (special = "NAME")` (or a chunk
sets `__special` in `split()`); the template reads the mapped value and selects the
queue / job definition / GPU count. Tokens in the mapped value:
- `gpu=N` (or `gpu`) — request N GPUs (→ GPU queue + GPU job def)
- `ondemand` / `spot` — capacity (spot is the default)
- `queue=NAME` — route to `$MRO_BATCH_QUEUE_<NAME>` (any queue you provision)
- `image=NAME` / `jobdef=NAME` — use `$MRO_BATCH_JOBDEF_<NAME>` (selects the
  container image, hence its CUDA/toolchain, since Batch can't override the image at submit)

No `special` ⇒ default (cpu/spot) queue + default job def.

**Spot vs on-demand, dynamically.** Don't use a single queue with a spot→on-demand
fallback CE order — that only helps with *capacity*; a job already on spot can
still be reclaimed. Use **separate queues** and route the must-not-interrupt stages
(e.g. GPU training) to the on-demand queue; let the rest default to spot.

**GPU notes.** GPUs are EC2-only. The GPU CEs use the NVIDIA-optimized ECS AMI and
G5/G4DN instance classes; the GPU job def declares a GPU so the queue/AMI match. A
real GPU run needs a **G/P-family vCPU service-quota increase** (often 0 by default
on a new account) and a container image with CUDA userspace libs (the stock
`python:3.12` is fine for scheduling but has no CUDA runtime). The CDK + routing are
validated by `cdk synth` and the local fake test; the CPU spot/on-demand routing is
validated on real EC2.

## Cost notes

- **No NAT, no VPC endpoints** → no fixed networking cost.
- **Fargate on-demand** → pay only per vCPU-second while a job runs; idle = $0.
- **EFS** → pay per GB stored (pennies for tests).
- **The only idle cost is the `t3.small` head node** (~$0.02/hr). Stop it when
  not testing, or just `cdk destroy`.
- Everything is one stack with `RemovalPolicy=DESTROY` on EFS/S3, so
  **`cdk destroy` removes all billable resources.** `cdk bootstrap` leaves a
  separate, near-zero-cost `CDKToolkit` stack.

## Fargate sizing (gotcha)

Fargate only accepts specific CPU/memory pairs. The `awsbatch_fargate.template` overrides
the container's resources from `__MRO_THREADS__` / `__MRO_MEM_MB__`, so a stage
must request a **valid Fargate combo** or `submit-job` fails. `pipeline/` uses
`mem_gb = 2, threads = 1` → 1 vCPU / 2048 MiB (valid). Valid pairs: 0.25 vCPU →
0.5–2 GB; 0.5 → 1–4 GB; 1 → 2–8 GB; 2 → 4–16 GB; 4 → 8–30 GB.

## Notes / known risks

- First `cdk deploy` confirms `assignPublicIp` lets workers pull the public image
  with no NAT. If image pulls ever fail, the fallback is one NAT gateway (set
  `NatGateways: 1` and put Batch in private subnets in `main.go`).
- `pipeline/` is a copy of the Step-0 hello pipeline, resized for Fargate.
- The head node and workers are x86_64; build the Martian tarball on linux/amd64.
