# SPDX-License-Identifier: Apache-2.0
ARG BASE_IMAGE
FROM ${BASE_IMAGE}

COPY deploy/aws-ecs/agentgw-demo.yaml /etc/agentgw/agentgw.yaml
