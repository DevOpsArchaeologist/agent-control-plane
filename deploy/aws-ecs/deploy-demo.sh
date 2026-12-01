#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

region="${AWS_REGION:-us-east-1}"
repo="${AGENTGW_ECR_REPOSITORY:-agentgw-demo}"
stack="${AGENTGW_STACK_NAME:-agentgw-demo}"

if [[ -z "${VPC_ID:-}" || -z "${SUBNET_IDS:-}" ]]; then
  echo "Set VPC_ID and SUBNET_IDS (comma-separated public subnets)." >&2
  exit 2
fi

if [[ -z "${AGENT_SUPPORT_KEY:-}" ]]; then
  echo "Set AGENT_SUPPORT_KEY to a strong demo API key." >&2
  exit 2
fi

account="$(aws sts get-caller-identity --query Account --output text)"
registry="${account}.dkr.ecr.${region}.amazonaws.com"
gateway_uri="${registry}/${repo}:gateway"
fake_uri="${registry}/${repo}:fake"

aws ecr describe-repositories --repository-names "$repo" --region "$region" >/dev/null 2>&1 ||
  aws ecr create-repository --repository-name "$repo" --region "$region" >/dev/null

aws ecr get-login-password --region "$region" |
  docker login --username AWS --password-stdin "$registry"

docker build --build-arg VERSION="$(git describe --tags --always --dirty)" -t "$gateway_uri" .
docker build -f deploy/aws-ecs/fake-upstreams.Dockerfile -t "$fake_uri" .
docker build --build-arg BASE_IMAGE="$gateway_uri" \
  -f deploy/aws-ecs/ecs-demo.Dockerfile -t "$gateway_uri" .

docker push "$gateway_uri"
docker push "$fake_uri"

aws cloudformation deploy \
  --region "$region" \
  --stack-name "$stack" \
  --template-file deploy/aws-ecs/ecs-demo.yaml \
  --capabilities CAPABILITY_IAM \
  --parameter-overrides \
    AgentgwImage="$gateway_uri" \
    FakeUpstreamImage="$fake_uri" \
    VpcId="$VPC_ID" \
    SubnetIds="$SUBNET_IDS" \
    AgentKey="$AGENT_SUPPORT_KEY"
