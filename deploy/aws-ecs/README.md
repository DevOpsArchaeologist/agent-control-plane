# Agentgw demo on AWS ECS

This deployment runs a single stand-in agentgw demo on Fargate. It uses the
repository's fake upstream server; it does not deploy NVIDIA NIM, a GPU model,
or any live inference provider.

## Current AWS blocker

The active `agentgw-deploy` IAM principal is explicitly denied
`ecs:ListClusters` by AWS Organizations. ECS discovery and deployment will fail
until the AWS administrator adds ECS/ECR/CloudFormation permissions for this
role or supplies a principal that is not denied.

## Prerequisites

- Docker
- AWS CLI with a permitted principal
- One VPC
- Public subnets if the demo task will receive a public IP

## Deploy

```bash
export AWS_REGION=us-east-1
export VPC_ID=vpc-xxxxxxxx
export SUBNET_IDS=subnet-xxxxxxxx,subnet-yyyyyyyy
export AGENT_SUPPORT_KEY="$(openssl rand -hex 24)"
deploy/aws-ecs/deploy-demo.sh
```

The CloudFormation stack creates a small ECS cluster, one Fargate task,
CloudWatch logs, an execution role, a task role and a public-port security
group.

Find the task public IP:

```bash
aws ecs list-tasks --cluster agentgw-demo --service-name agentgw-demo \
  --region us-east-1 --query 'taskArns[0]' --output text
```

Then describe the task and read the `publicIp` field from
`attachments[].details`.

Send a demo request:

```bash
curl "http://PUBLIC_IP:8080/v1/chat/completions" \
  -H "Authorization: Bearer $AGENT_SUPPORT_KEY" \
  -H "X-Agent-Run-ID: ecs-demo-1" \
  -H "Content-Type: application/json" \
  -d '{"model":"main","messages":[{"role":"user","content":"hello"}]}'
```
