# Run agentgw without Kubernetes

agentgw runs as a single container on any Docker host, such as a VM or a
workstation. Use this to pilot agentgw before you have a cluster. For
production on Kubernetes, use the [Helm chart](../charts/agentgw/).

Everything here uses [examples/docker](../examples/docker/): a Compose
file and a starter config.

## Try it with a stand-in model

This needs Docker with Compose, and no GPU or API key. The `try` profile
starts a stand-in OpenAI-compatible model from the demo.

```bash
cd examples/docker
export AGENT_SUPPORT_KEY=$(openssl rand -hex 24)   # the key your agent sends
docker compose --profile try up --build -d
```

The first start builds the image from this repository, which takes a
minute or two. When it is up, `/readyz` returns 200:

```bash
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8080/readyz
```

Send a model call as the agent, with a run ID:

```bash
curl -s http://127.0.0.1:8080/v1/chat/completions \
  -H "Authorization: Bearer $AGENT_SUPPORT_KEY" \
  -H "X-Agent-Run-ID: run-1" \
  -H "Content-Type: application/json" \
  -d '{"model":"main","messages":[{"role":"user","content":"hello"}]}'
```

The answer comes from the stand-in model. The response headers carry
`X-Agent-Run-Id` and `X-Agent-Step`.

### See a budget stop a run

The starter config gives each run a $1.00 budget. The stand-in reports
very large token usage for prompts that contain `[bulk]`, so each such
call costs about $0.20:

```bash
for i in 1 2 3 4 5 6 7; do
  curl -s -o /dev/null -w "call $i: %{http_code}\n" http://127.0.0.1:8080/v1/chat/completions \
    -H "Authorization: Bearer $AGENT_SUPPORT_KEY" -H "X-Agent-Run-ID: run-2" \
    -H "Content-Type: application/json" \
    -d "{\"model\":\"main\",\"messages\":[{\"role\":\"user\",\"content\":\"[bulk] part $i\"}]}"
done
```

Calls 1 to 6 return 200. The sixth crosses $1.00 and still finishes,
because a call's cost is known only when it answers. Call 7 returns 429
with `run run-2 halted: max_cost_usd exceeded`.

Each prompt above is different on purpose. Sending the same call three
times in one run trips loop detection first.

### Read the ledger

The starter config writes the ledger to standard output, one JSON object
per line:

```bash
docker compose logs agentgw | grep '"ts"'
```

Stop everything with `docker compose --profile try down`.

## Use your own model

Edit `agentgw.yaml`:

1. Point `models[0].backends` at your model server's OpenAI-compatible
   base URL, such as a vLLM or NVIDIA NIM server at `http://10.0.0.5:8000/v1`.
   The address must be reachable from inside the container.
2. Set `upstream_model` to the model name that server expects, and the two
   prices to what you pay per million tokens.
3. For a hosted model that needs a key, uncomment `api_key_env:
   MODEL_API_KEY` in `agentgw.yaml` and `MODEL_API_KEY` in `compose.yaml`,
   then export the key before starting.

Then start without the stand-in:

```bash
docker compose up --build -d
```

Agents change one thing: their OpenAI client's base URL becomes
`http://<docker-host>:8080/v1`, with their agent key and an
`X-Agent-Run-ID` header. The [main README](../README.md) shows the
client code. Add agents, models, tools and limits with the same
configuration as on Kubernetes; [examples/agentgw.yaml](../examples/agentgw.yaml)
shows every option.

## Defaults worth knowing

- **Port 8080 listens on 127.0.0.1 only.** To serve agents on other
  machines, change the port mapping in `compose.yaml` to `8080:8080` and
  put TLS in front, such as a reverse proxy. Agent keys travel in the
  `Authorization` header.
- **The container is locked down:** non-root, read-only root filesystem,
  no capabilities, `no-new-privileges`. The image has no shell.
- **The admin API** listens on loopback inside the container, so you
  cannot reach it from the host, and `docker exec` has no shell to use.
  To use it, set `admin_listen: ":9090"` and `admin_token_env:
  AGENTGW_ADMIN_TOKEN` in `agentgw.yaml`, pass `AGENTGW_ADMIN_TOKEN` in
  `compose.yaml`, and publish `127.0.0.1:9090:9090`. agentgw refuses a
  non-loopback admin address without a token.
- **Run state is in memory.** A restart resets live budgets, and one
  container is one replica.

## More than one replica

Shared state needs Redis. Uncomment the `state` block in `agentgw.yaml`,
uncomment `AGENTGW_REDIS_URL` in `compose.yaml`, and start with the
`redis` profile:

```bash
docker compose --profile redis up --build -d
```

Run budgets, approvals, replay of side-effecting tools and quotas are
then shared through Redis; the [Limits](../README.md#limits) section of the
README lists exactly what is shared. To run several replicas, put a load balancer
in front, and give Redis TLS, a password and persistence. The Redis in
`compose.yaml` is for trying this out, not for production.
