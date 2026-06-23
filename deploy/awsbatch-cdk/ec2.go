package main

import (
	"github.com/aws/aws-cdk-go/awscdk/v2"
	"github.com/aws/aws-cdk-go/awscdk/v2/awsbatch"
	"github.com/aws/aws-cdk-go/awscdk/v2/awsec2"
	"github.com/aws/aws-cdk-go/awscdk/v2/awsecs"
	"github.com/aws/aws-cdk-go/awscdk/v2/awsefs"
	"github.com/aws/aws-cdk-go/awscdk/v2/awsiam"
	"github.com/aws/jsii-runtime-go"
)

// addEc2Tier provisions the production-shaped EC2 Batch tier used by the
// `awsbatch_ec2` jobmode: cpu/gpu x spot/on-demand compute environments + one
// job queue each, plus a CPU and a GPU job definition. Gated behind
// `cdk deploy --context ec2=true` so the default (Fargate-only) stack stays
// cheap. EC2 instances run in public subnets (public IP, no NAT) like Fargate.
//
// Routing: the awsbatch_ec2 template picks a queue/jobdef per stage from
// MRO_JOBRESOURCES. Wire the CfnOutputs below to env vars on the head node:
//   MRO_BATCH_QUEUE=<MroBatchQueueEc2>       (cpu spot, default)
//   MRO_BATCH_QUEUE_OD=<MroBatchQueueEc2Od>
//   MRO_BATCH_QUEUE_GPU=<MroBatchQueueGpu>
//   MRO_BATCH_QUEUE_GPU_OD=<MroBatchQueueGpuOd>
//   MRO_BATCH_JOBDEF=<MroBatchJobDefEc2>
//   MRO_BATCH_JOBDEF_GPU=<MroBatchJobDefGpu>
func addEc2Tier(stack awscdk.Stack, vpc awsec2.IVpc, taskSg awsec2.ISecurityGroup,
	fs awsefs.IFileSystem, execRole awsiam.IRole, jobRole awsiam.IRole) {

	pub := &awsec2.SubnetSelection{SubnetType: awsec2.SubnetType_PUBLIC}
	sgs := &[]awsec2.ISecurityGroup{taskSg}

	mkCE := func(id string, spot, gpu bool, alloc awsbatch.AllocationStrategy,
		maxv float64, classes *[]awsec2.InstanceClass) awsbatch.ManagedEc2EcsComputeEnvironment {
		props := &awsbatch.ManagedEc2EcsComputeEnvironmentProps{
			Vpc:                vpc,
			VpcSubnets:         pub,
			SecurityGroups:     sgs,
			Spot:               jsii.Bool(spot),
			MaxvCpus:           jsii.Number(maxv),
			AllocationStrategy: alloc,
		}
		if classes != nil {
			props.InstanceClasses = classes
			// Restrict to these classes; the default would also add the
			// non-GPU "optimal" families.
			props.UseOptimalInstanceClasses = jsii.Bool(false)
		} else {
			props.UseOptimalInstanceClasses = jsii.Bool(true)
		}
		if gpu {
			// GPU-optimized ECS AMI (ships the NVIDIA driver + container runtime).
			props.Images = &[]*awsbatch.EcsMachineImage{
				{ImageType: awsbatch.EcsMachineImageType_ECS_AL2023_NVIDIA},
			}
		}
		return awsbatch.NewManagedEc2EcsComputeEnvironment(stack, jsii.String(id), props)
	}

	mkQueue := func(id string, ce awsbatch.ManagedEc2EcsComputeEnvironment) awsbatch.JobQueue {
		return awsbatch.NewJobQueue(stack, jsii.String(id), &awsbatch.JobQueueProps{
			ComputeEnvironments: &[]*awsbatch.OrderedComputeEnvironment{
				{ComputeEnvironment: ce, Order: jsii.Number(1)},
			},
			Priority: jsii.Number(1),
		})
	}

	efsVol := func(id string) awsbatch.EcsVolume {
		return awsbatch.NewEfsVolume(&awsbatch.EfsVolumeOptions{
			Name:                    jsii.String(id),
			FileSystem:              fs,
			ContainerPath:           jsii.String(efsMountPath),
			EnableTransitEncryption: jsii.Bool(true),
		})
	}
	img := func() awsecs.ContainerImage {
		// Stock image is fine for CPU and for GPU *scheduling*; real GPU compute
		// needs an image with the CUDA userspace libs.
		return awsecs.ContainerImage_FromRegistry(
			jsii.String("public.ecr.aws/docker/library/python:3.12"), nil)
	}
	vols := func(id string) *[]awsbatch.EcsVolume {
		return &[]awsbatch.EcsVolume{efsVol(id)}
	}

	gpuClasses := &[]awsec2.InstanceClass{awsec2.InstanceClass_G5, awsec2.InstanceClass_G4DN}

	// Compute environments (all scale from zero -> no idle cost).
	cpuSpot := mkCE("CpuSpotCe", true, false, awsbatch.AllocationStrategy_SPOT_PRICE_CAPACITY_OPTIMIZED, 16, nil)
	cpuOd := mkCE("CpuOdCe", false, false, awsbatch.AllocationStrategy_BEST_FIT_PROGRESSIVE, 16, nil)
	gpuSpot := mkCE("GpuSpotCe", true, true, awsbatch.AllocationStrategy_SPOT_PRICE_CAPACITY_OPTIMIZED, 8, gpuClasses)
	gpuOd := mkCE("GpuOdCe", false, true, awsbatch.AllocationStrategy_BEST_FIT_PROGRESSIVE, 8, gpuClasses)

	qCpuSpot := mkQueue("CpuSpotQueue", cpuSpot)
	qCpuOd := mkQueue("CpuOdQueue", cpuOd)
	qGpuSpot := mkQueue("GpuSpotQueue", gpuSpot)
	qGpuOd := mkQueue("GpuOdQueue", gpuOd)

	// CPU job definition (vCPU/MEMORY overridden per submit).
	cpuDef := awsbatch.NewEcsJobDefinition(stack, jsii.String("Ec2JobDef"), &awsbatch.EcsJobDefinitionProps{
		Container: awsbatch.NewEcsEc2ContainerDefinition(stack, jsii.String("Ec2Container"),
			&awsbatch.EcsEc2ContainerDefinitionProps{
				Image:         img(),
				Cpu:           jsii.Number(1),
				Memory:        awscdk.Size_Mebibytes(jsii.Number(2048)),
				ExecutionRole: execRole,
				JobRole:       jobRole,
				Volumes:       vols("efs"),
				Command:       &[]*string{jsii.String("bash"), jsii.String("-c"), jsii.String("echo placeholder")},
			}),
		RetryAttempts: jsii.Number(1),
	})
	// GPU job definition: declares 1 GPU so it is GPU-capable; the template
	// overrides the GPU count per submit.
	gpuDef := awsbatch.NewEcsJobDefinition(stack, jsii.String("GpuJobDef"), &awsbatch.EcsJobDefinitionProps{
		Container: awsbatch.NewEcsEc2ContainerDefinition(stack, jsii.String("GpuContainer"),
			&awsbatch.EcsEc2ContainerDefinitionProps{
				Image:         img(),
				Cpu:           jsii.Number(4),
				Memory:        awscdk.Size_Mebibytes(jsii.Number(8192)),
				Gpu:           jsii.Number(1),
				ExecutionRole: execRole,
				JobRole:       jobRole,
				Volumes:       vols("efsgpu"),
				Command:       &[]*string{jsii.String("bash"), jsii.String("-c"), jsii.String("echo placeholder")},
			}),
		RetryAttempts: jsii.Number(1),
	})

	out := func(name string, v *string) {
		awscdk.NewCfnOutput(stack, jsii.String(name), &awscdk.CfnOutputProps{Value: v})
	}
	out("MroBatchQueueEc2", qCpuSpot.JobQueueName())
	out("MroBatchQueueEc2Od", qCpuOd.JobQueueName())
	out("MroBatchQueueGpu", qGpuSpot.JobQueueName())
	out("MroBatchQueueGpuOd", qGpuOd.JobQueueName())
	out("MroBatchJobDefEc2", cpuDef.JobDefinitionName())
	out("MroBatchJobDefGpu", gpuDef.JobDefinitionName())
}
