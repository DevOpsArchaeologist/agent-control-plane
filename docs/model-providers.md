# Model providers

agentgw speaks the OpenAI Chat Completions format to models. Anthropic,
Google Gemini, Amazon Bedrock and Azure OpenAI each offer an
OpenAI-compatible endpoint, so agentgw can route to them today with the
same run budgets, quotas, policy and ledger as a self-hosted model. This
page shows the configuration for each and what their compatibility layers
do not support.

Each provider's layer is a translation of its native API, with gaps. For
Anthropic, agentgw also speaks the native Messages API, which keeps
prompt caching and the full feature set, and for Bedrock the native
Converse API, which covers every model family on Bedrock.

## How a provider model is configured

Every provider uses the same model fields:

| Field | What it does |
|---|---|
| `backends` | The provider's OpenAI-compatible base URL. A trailing slash is fine. agentgw adds `/chat/completions`. |
| `upstream_model` | The model name the provider expects. Agents keep using the logical `name`. |
| `api_key_env` | The environment variable that holds the key. Never put keys in the file. |
| `api_key_header` | Where the key goes. Empty (the default) sends `Authorization: Bearer <key>`. Any other name, such as `api-key`, carries the bare key. |
| `headers` | Extra, non-secret headers for every request, such as `anthropic-workspace-id`. Authorization, content headers and `X-Agent-*` cannot be set here. |
| `external` | Set `true` for any hosted provider. Prompts are PII-redacted when `guardrails.redact_pii` is on, and run, agent and user IDs are not sent to it; only the W3C `traceparent` is. |
| `price_input_per_m`, `price_output_per_m` | What you pay per million tokens, so run budgets and quotas count dollars correctly. |

## Anthropic

agentgw can call Anthropic two ways. Use the native Messages API for
production; the compatibility endpoint is a quick way to try a model.

### Native Messages API (recommended)

```yaml
models:
  - name: claude
    upstream_model: claude-opus-5-5
    api: anthropic
    prompt_cache: true
    backends: ["https://api.anthropic.com/v1"]
    api_key_env: ANTHROPIC_API_KEY
    external: true
    price_input_per_m: 4
    price_output_per_m: 20
    price_cache_read_per_m: 0.20
    price_cache_write_per_m: 5     # 1.25x input, for the 5-minute cache
```

With `api: anthropic`, agents still send OpenAI chat completions. agentgw
translates each request to `POST /v1/messages` (API version `2026-10-21`,
key in `x-api-key`), and the response and stream back to the OpenAI
format, so run budgets, guardrails, the response cache and the ledger work
as for any model.

- **Prompt caching.** `prompt_cache: true` caches the system prompt and
  the conversation so far, so each turn of an agent loop rereads it at
  the cache price. The ledger records `cache_read_tokens` and
  `cache_write_tokens`, and the cost uses `price_cache_read_per_m` and
  `price_cache_write_per_m`. Without them, reads default to 0.1x and
  writes to 1.25x the input price; set them to your model's prices, since
  reads on Claude Opus 5.5 are 0.05x.
- **What is translated.** System and developer messages become the system
  prompt. Tool calls, tool results (parallel results go in one message),
  images (base64 data URLs and plain URLs), `tools`, `tool_choice`,
  `parallel_tool_calls`, `stop`, `max_tokens` / `max_completion_tokens`,
  `reasoning_effort` (as effort) and a `json_schema` `response_format`
  (as structured output) all map across. `strict` on a tool is kept.
  Anthropic-native `thinking` and `output_config` fields sent by the agent
  are passed through.
- **Dropped:** `temperature`, `top_p` and `top_k`, because API version
  `2026-10-21` rejects them on every model. agentgw leaves them out, lists
  them in the `X-Agent-Dropped-Params` response header and records them
  as `dropped_params` in the ledger.
- **Refused with a 400:** `n` other than 1, a `response_format` other
  than `json_schema` or `text`, audio or file content, and non-function
  tools.
- **Defaults:** the Messages API needs `max_tokens`, so agentgw sends
  16,000, or 64,000 when streaming, if the agent sets none.
- **Not returned:** thinking, which the OpenAI format has no place for.
  Finish reasons map as `end_turn` to `stop`, `max_tokens` to `length`,
  `tool_use` to `tool_calls` and `refusal` to `content_filter`.
- A context-length error from Anthropic is recognized, including its
  token limit, so `context_overflow` trimming and fallback work.

### OpenAI-compatible endpoint

```yaml
models:
  - name: claude-compat
    upstream_model: claude-opus-5-5
    backends: ["https://api.anthropic.com/v1/"]
    api_key_env: ANTHROPIC_API_KEY
    # Only for a personal or service-account key not scoped to a workspace:
    # headers: {anthropic-workspace-id: wrkspc_...}
    external: true
    price_input_per_m: 4
    price_output_per_m: 20
```

Anthropic describes this compatibility layer as meant for testing and
comparing models, not as a long-term production path. Through it, prompt
caching is not available, `strict` on tools is ignored, thinking is not
returned, `n` must be 1 and `response_format` accepts only `json_schema`
with `strict: true`. Most other unsupported fields are silently ignored.

Sources: Anthropic's [Messages API](https://platform.claude.com/docs/en/api/messages),
[prompt caching](https://platform.claude.com/docs/en/build-with-claude/prompt-caching),
[API version 2026-10-21](https://platform.claude.com/docs/en/api/migration-2026-10-21) and
[OpenAI SDK compatibility](https://platform.claude.com/docs/en/api/openai-sdk) pages.

## Google Gemini

```yaml
models:
  - name: gemini
    upstream_model: gemini-model-name     # the Gemini model ID you use
    backends: ["https://generativelanguage.googleapis.com/v1beta/openai/"]
    api_key_env: GEMINI_API_KEY
    external: true
    price_input_per_m: 0                  # set to your price
    price_output_per_m: 0
```

Google labels the compatibility layer beta. Parameters it does not
support are dropped without an error, so check behavior that depends on
them. Gemini-specific settings go in the request's `extra_body`, which
agentgw passes through unchanged.

Source: Google's [OpenAI compatibility](https://ai.google.dev/gemini-api/docs/openai) page.

## Amazon Bedrock

agentgw can call Bedrock two ways. Use the native Converse API for most
models; it works the same way for every model family on Bedrock.

### Native Converse API (recommended)

```yaml
models:
  - name: bedrock-claude
    upstream_model: us.anthropic.claude-opus-5-5   # model ID, inference profile or ARN
    api: bedrock
    prompt_cache: true                             # for models that support caching
    backends: ["https://bedrock-runtime.us-east-1.amazonaws.com"]
    api_key_env: BEDROCK_API_KEY                   # a Bedrock API key
    external: true
    price_input_per_m: 0                           # set to your prices
    price_output_per_m: 0
    price_cache_read_per_m: 0
    price_cache_write_per_m: 0
```

With `api: bedrock`, agents still send OpenAI chat completions. agentgw
calls `POST /model/{model}/converse`, or `converse-stream` when the agent
streams, and translates the response and the event stream back to the
OpenAI format. The model ID goes in the URL, escaped, so inference profile
ARNs work.

- **Prompt caching.** `prompt_cache: true` adds a cache point after the
  system prompt and at the end of the conversation. Only some models
  cache; check the model card. Usage counts cached tokens in the prompt
  total, and the cost uses the cache prices, as for Anthropic.
- **What is translated.** System and developer messages, tool calls and
  tool results, `tools` (with `strict`), `tool_choice` (`auto`,
  `required`, a named tool), `max_tokens` / `max_completion_tokens`,
  `temperature`, `top_p`, `stop`, `reasoning_effort` (as effort) and a
  `json_schema` `response_format` (as structured output) all map across.
  `thinking` sent by the agent goes in `additionalModelRequestFields`.
- **Dropped,** and listed in `X-Agent-Dropped-Params` and the ledger:
  `top_k`, which is model-specific on Bedrock, and `parallel_tool_calls`,
  which Converse has no setting for. Converse has no "none" tool choice:
  agentgw leaves the tools out when the conversation has no tool calls
  yet, which has the same effect, and otherwise drops the choice.
- **Refused with a 400:** images given as links (Converse takes image
  bytes, so send base64 data URLs in png, jpeg, gif or webp), `n` other
  than 1, a `response_format` other than `json_schema` or `text`, audio or
  file content, and non-function tools.
- **Not returned:** reasoning content. Finish reasons map as `end_turn` to
  `stop`, `max_tokens` to `length`, `tool_use` to `tool_calls`, and
  `guardrail_intervened` and `content_filtered` to `content_filter`.
- **Authentication** is either a Bedrock API key in `api_key_env`, sent
  as a bearer token, or AWS credentials with `aws_auth: sigv4`; see the
  next section.

### Signing with AWS credentials

```yaml
models:
  - name: bedrock-claude
    upstream_model: us.anthropic.claude-opus-5-5
    api: bedrock
    aws_auth: sigv4                 # instead of api_key_env
    # aws_region: us-east-1         # read from the backend host when unset
    backends: ["https://bedrock-runtime.us-east-1.amazonaws.com"]
    external: true
```

With `aws_auth: sigv4`, agentgw signs each request with AWS Signature
Version 4. It finds credentials the way AWS SDKs do, in this order:

1. `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, with
   `AWS_SESSION_TOKEN` for temporary keys.
2. An EKS service-account role (IRSA): `AWS_ROLE_ARN` and
   `AWS_WEB_IDENTITY_TOKEN_FILE`, which EKS sets when the service account
   is annotated with `eks.amazonaws.com/role-arn`. agentgw exchanges the
   token through STS `AssumeRoleWithWebIdentity`, using the regional STS
   endpoint when `AWS_REGION` is set.
3. EKS Pod Identity or an ECS task role: `AWS_CONTAINER_CREDENTIALS_FULL_URI`
   (or `_RELATIVE_URI`) with its authorization token.

Temporary credentials are cached and renewed five minutes before they
expire, and the rotated token file is read again on each renewal. If no
credentials are found or AWS refuses them, the agent gets 503
`credentials_unavailable` and the reason is logged. EC2 instance profiles
are not read.

On EKS with the Helm chart, give agentgw's service account a role that
allows `bedrock:InvokeModel` and `bedrock:InvokeModelWithResponseStream`
on the models it uses:

```yaml
serviceAccount:
  annotations:
    eks.amazonaws.com/role-arn: arn:aws:iam::123456789012:role/agentgw-bedrock
```

For EKS Pod Identity, create a pod identity association for the service
account instead; no annotation is needed. The chart turns off the default
service-account token, which does not affect either method: EKS mounts its
own token for them.

### OpenAI-compatible endpoint

```yaml
models:
  - name: bedrock-gpt-oss
    upstream_model: openai.gpt-oss-120b-1:0   # from the model's Bedrock model card
    backends: ["https://bedrock-runtime.us-east-1.amazonaws.com/openai/v1"]
    api_key_env: BEDROCK_API_KEY
    external: true
    price_input_per_m: 0                      # set to your price
    price_output_per_m: 0
```

Chat Completions support differs by model, and some model IDs need a
cross-Region prefix such as `us.` or `global.`. Check the model's Bedrock
model card for the endpoint and ID before configuring it.

Sources: AWS's [Converse](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html),
[ConverseStream](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ConverseStream.html),
[prompt caching](https://docs.aws.amazon.com/bedrock/latest/userguide/prompt-caching.html) and
[Chat Completions API](https://docs.aws.amazon.com/bedrock/latest/userguide/inference-chat-completions-mantle.html) pages.

## Azure OpenAI

```yaml
models:
  - name: azure-gpt
    upstream_model: my-deployment-name   # the deployment name in your resource
    backends: ["https://my-resource.openai.azure.com/openai/v1/"]
    api_key_env: AZURE_OPENAI_API_KEY
    api_key_header: api-key
    external: true
    price_input_per_m: 0                 # set to your price
    price_output_per_m: 0
```

- This is Azure's v1 API, which takes no `api-version` parameter; a
  request that adds one is rejected.
- API keys go in the `api-key` header, hence `api_key_header: api-key`.
  Microsoft Entra ID tokens expire and agentgw does not refresh them, so
  use a key.

Source: Microsoft's [API version lifecycle](https://learn.microsoft.com/azure/foundry/openai/api-version-lifecycle) page.

## What was tested

agentgw's tests run stand-in servers that accept a request only with the
provider's path and key header: the Messages API with `x-api-key` and the
API version, in regular and streaming form (native Anthropic); the
Converse paths with a bearer key, including AWS event-stream frames and
mid-stream exceptions (native Bedrock), with the frame decoder checked
against AWS's published test vectors; a bearer key and workspace header on a
base URL ending in a slash (Anthropic), and an `api-key` header (Azure).
They also check that external models never receive run, agent or user
IDs. These tests do not call the real providers; try each provider with
your own key before sending production traffic through it.
