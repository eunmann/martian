// Command awsbatch-cdk provisions the minimal AWS infrastructure needed to run
// Martian's AWS Batch jobmodes (awsbatch_fargate, awsbatch_ec2) for real (Steps 1 & 2): a shared EFS filesystem,
// an AWS Batch on Fargate compute environment + queue + job definition, a small
// EC2 "head" node (where mrp runs) with EFS auto-mounted, and an S3 staging
// bucket for shipping the Martian build onto EFS.
//
// Cost-minded by design: public subnets only with NO NAT gateway (Batch Fargate
// jobs get public IPs to pull images), Fargate scales to zero, EFS is pay-per-GB,
// and everything lives in ONE stack so `cdk destroy` removes it all.
package main

import (
	"os"

	"github.com/aws/aws-cdk-go/awscdk/v2"
	"github.com/aws/aws-cdk-go/awscdk/v2/awsbatch"
	"github.com/aws/aws-cdk-go/awscdk/v2/awsec2"
	"github.com/aws/aws-cdk-go/awscdk/v2/awsecs"
	"github.com/aws/aws-cdk-go/awscdk/v2/awsefs"
	"github.com/aws/aws-cdk-go/awscdk/v2/awsiam"
	"github.com/aws/aws-cdk-go/awscdk/v2/awss3"
	"github.com/aws/constructs-go/constructs/v10"
	"github.com/aws/jsii-runtime-go"
)

// Mount path for EFS. MUST be identical on the head node and inside every Batch
// worker container, because Martian bakes absolute paths into the job script.
const efsMountPath = "/mnt/efs"

func NewMartianBatchStack(scope constructs.Construct, id string, props *awscdk.StackProps) awscdk.Stack {
	stack := awscdk.NewStack(scope, &id, props)

	// --- VPC: public subnets only, no NAT gateway (zero fixed network cost) ---
	vpc := awsec2.NewVpc(stack, jsii.String("Vpc"), &awsec2.VpcProps{
		MaxAzs:      jsii.Number(2),
		NatGateways: jsii.Number(0),
		SubnetConfiguration: &[]*awsec2.SubnetConfiguration{
			{
				Name:       jsii.String("public"),
				SubnetType: awsec2.SubnetType_PUBLIC,
				CidrMask:   jsii.Number(24),
			},
		},
	})

	// --- Security groups ---
	headSg := awsec2.NewSecurityGroup(stack, jsii.String("HeadSg"), &awsec2.SecurityGroupProps{
		Vpc:              vpc,
		AllowAllOutbound: jsii.Bool(true),
		Description:      jsii.String("Martian head node"),
	})
	taskSg := awsec2.NewSecurityGroup(stack, jsii.String("TaskSg"), &awsec2.SecurityGroupProps{
		Vpc:              vpc,
		AllowAllOutbound: jsii.Bool(true),
		Description:      jsii.String("Batch Fargate workers"),
	})

	// --- EFS: the shared filesystem Martian coordinates through ---
	fs := awsefs.NewFileSystem(stack, jsii.String("Efs"), &awsefs.FileSystemProps{
		Vpc:            vpc,
		VpcSubnets:     &awsec2.SubnetSelection{SubnetType: awsec2.SubnetType_PUBLIC},
		ThroughputMode: awsefs.ThroughputMode_ELASTIC,
		Encrypted:      jsii.Bool(true),
		RemovalPolicy:  awscdk.RemovalPolicy_DESTROY,
	})
	// Open NFS (2049) from the head node and the Fargate workers.
	fs.Connections().AllowDefaultPortFrom(headSg, jsii.String("head node NFS"))
	fs.Connections().AllowDefaultPortFrom(taskSg, jsii.String("Fargate worker NFS"))

	// --- S3 staging bucket: laptop -> S3 -> (SSM) -> EFS ---
	staging := awss3.NewBucket(stack, jsii.String("Staging"), &awss3.BucketProps{
		RemovalPolicy:     awscdk.RemovalPolicy_DESTROY,
		AutoDeleteObjects: jsii.Bool(true),
		BlockPublicAccess: awss3.BlockPublicAccess_BLOCK_ALL(),
	})

	// --- IAM roles ---
	// ECS task execution role: lets Fargate pull the image and write logs.
	execRole := awsiam.NewRole(stack, jsii.String("TaskExecRole"), &awsiam.RoleProps{
		AssumedBy: awsiam.NewServicePrincipal(jsii.String("ecs-tasks.amazonaws.com"), nil),
		ManagedPolicies: &[]awsiam.IManagedPolicy{
			awsiam.ManagedPolicy_FromAwsManagedPolicyName(
				jsii.String("service-role/AmazonECSTaskExecutionRolePolicy")),
		},
	})
	// Job role: the container's own AWS identity. Empty for hello-world
	// (EFS access is granted by security group, not IAM).
	jobRole := awsiam.NewRole(stack, jsii.String("JobRole"), &awsiam.RoleProps{
		AssumedBy: awsiam.NewServicePrincipal(jsii.String("ecs-tasks.amazonaws.com"), nil),
	})
	// Head instance role: SSM access + Batch submit/describe + read staging bucket.
	headRole := awsiam.NewRole(stack, jsii.String("HeadRole"), &awsiam.RoleProps{
		AssumedBy: awsiam.NewServicePrincipal(jsii.String("ec2.amazonaws.com"), nil),
		ManagedPolicies: &[]awsiam.IManagedPolicy{
			awsiam.ManagedPolicy_FromAwsManagedPolicyName(jsii.String("AmazonSSMManagedInstanceCore")),
		},
	})
	headRole.AddToPolicy(awsiam.NewPolicyStatement(&awsiam.PolicyStatementProps{
		Actions: jsii.Strings(
			"batch:SubmitJob", "batch:DescribeJobs", "batch:TerminateJob", "batch:ListJobs"),
		Resources: jsii.Strings("*"),
	}))
	staging.GrantRead(headRole, nil)

	// --- AWS Batch on Fargate (on-demand, scales to zero) ---
	ce := awsbatch.NewFargateComputeEnvironment(stack, jsii.String("Ce"), &awsbatch.FargateComputeEnvironmentProps{
		Vpc:            vpc,
		VpcSubnets:     &awsec2.SubnetSelection{SubnetType: awsec2.SubnetType_PUBLIC},
		SecurityGroups: &[]awsec2.ISecurityGroup{taskSg},
		MaxvCpus:       jsii.Number(4),
		Spot:           jsii.Bool(false),
	})
	queue := awsbatch.NewJobQueue(stack, jsii.String("Queue"), &awsbatch.JobQueueProps{
		ComputeEnvironments: &[]*awsbatch.OrderedComputeEnvironment{
			{ComputeEnvironment: ce, Order: jsii.Number(1)},
		},
		Priority: jsii.Number(1),
	})

	// EFS volume mounted into the worker container at the same path as the head.
	efsVol := awsbatch.NewEfsVolume(&awsbatch.EfsVolumeOptions{
		Name:                    jsii.String("efs"),
		FileSystem:              fs,
		ContainerPath:           jsii.String(efsMountPath),
		EnableTransitEncryption: jsii.Bool(true),
	})

	// Worker container: stock python image (bash + python3). Cpu/Memory and the
	// command are placeholders -- Martian overrides them per submit-job. Memory
	// uses a valid Fargate combo (1 vCPU -> 2 GiB).
	container := awsbatch.NewEcsFargateContainerDefinition(stack, jsii.String("Container"), &awsbatch.EcsFargateContainerDefinitionProps{
		Image:          awsecs.ContainerImage_FromRegistry(jsii.String("public.ecr.aws/docker/library/python:3.12"), nil),
		Cpu:            jsii.Number(1),
		Memory:         awscdk.Size_Mebibytes(jsii.Number(2048)),
		ExecutionRole:  execRole,
		JobRole:        jobRole,
		AssignPublicIp: jsii.Bool(true), // no NAT: workers reach ECR/ECS via public IP
		Volumes:        &[]awsbatch.EcsVolume{efsVol},
		Logging: awsecs.LogDrivers_AwsLogs(&awsecs.AwsLogDriverProps{
			StreamPrefix: jsii.String("martian-batch"),
		}),
		Command: &[]*string{jsii.String("bash"), jsii.String("-c"), jsii.String("echo placeholder")},
	})
	jobDef := awsbatch.NewEcsJobDefinition(stack, jsii.String("JobDef"), &awsbatch.EcsJobDefinitionProps{
		Container:     container,
		RetryAttempts: jsii.Number(1),
	})

	// --- Head EC2 node: runs mrp, EFS auto-mounted, SSM-accessible ---
	userData := awsec2.UserData_ForLinux(nil)
	fsID := *fs.FileSystemId()
	userData.AddCommands(
		jsii.String("set -euxo pipefail"),
		jsii.String("dnf install -y amazon-efs-utils awscli || yum install -y amazon-efs-utils awscli"),
		jsii.String("mkdir -p "+efsMountPath),
		jsii.String("echo '"+fsID+":/ "+efsMountPath+" efs _netdev,tls 0 0' >> /etc/fstab"),
		jsii.String("mount -a -t efs || mount -t efs "+fsID+":/ "+efsMountPath),
		jsii.String("mkdir -p "+efsMountPath+"/runs "+efsMountPath+"/pipelines "+efsMountPath+"/martian"),
	)
	instance := awsec2.NewInstance(stack, jsii.String("Head"), &awsec2.InstanceProps{
		Vpc:                      vpc,
		VpcSubnets:               &awsec2.SubnetSelection{SubnetType: awsec2.SubnetType_PUBLIC},
		InstanceType:             awsec2.InstanceType_Of(awsec2.InstanceClass_BURSTABLE3, awsec2.InstanceSize_SMALL),
		MachineImage:             awsec2.MachineImage_LatestAmazonLinux2023(nil),
		Role:                     headRole,
		SecurityGroup:            headSg,
		AssociatePublicIpAddress: jsii.Bool(true),
		UserData:                 userData,
	})

	// --- Outputs (feed these into the head node's env / scripts) ---
	// NB: CDK strips non-alphanumerics from output keys, so use camelCase ids
	// (the scripts query these exact OutputKeys).
	out := func(name string, value *string) {
		awscdk.NewCfnOutput(stack, jsii.String(name), &awscdk.CfnOutputProps{Value: value})
	}
	out("EfsId", fs.FileSystemId())
	out("MroBatchQueue", queue.JobQueueName())
	out("MroBatchJobDef", jobDef.JobDefinitionName())
	out("HeadInstanceId", instance.InstanceId())
	out("StagingBucket", staging.BucketName())
	out("SsmConnect", jsii.String("aws ssm start-session --target "+*instance.InstanceId()))

	// Optional EC2 tier (cpu/gpu x spot/on-demand) for the awsbatch_ec2 jobmode.
	// Off by default. Enable with: --context ec2=true
	if v := stack.Node().TryGetContext(jsii.String("ec2")); v != nil && v != false && v != "false" {
		addEc2Tier(stack, vpc, taskSg, fs, execRole, jobRole)
	}

	return stack
}

func main() {
	defer jsii.Close()
	app := awscdk.NewApp(nil)
	NewMartianBatchStack(app, "MartianAwsBatchStack", &awscdk.StackProps{
		Env: &awscdk.Environment{
			Account: jsii.String(os.Getenv("CDK_DEFAULT_ACCOUNT")),
			Region:  jsii.String(os.Getenv("CDK_DEFAULT_REGION")),
		},
	})
	app.Synth(nil)
}
