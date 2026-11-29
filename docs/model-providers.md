# Model providers

agentgw speaks the OpenAI Chat Completions format to models. Anthropic,
Google Gemini, Amazon Bedrock and Azure OpenAI each offer an
OpenAI-compatible endpoint, so agentgw can route to them today with the
same run budgets, quotas, policy and ledger as a self-hosted model. This
page shows the configuration for each and what their compatibility layers
do not support.

Each provider's layer is a translation of its native API, with gaps. For
features a layer does not carry, such as Anthropic prompt caching, a
native adapter in agentgw is on the roadmap.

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

```yaml
models:
  - name: claude
    upstream_model: claude-opus-5-5
    backends: ["https://api.anthropic.com/v1/"]
    api_key_env: ANTHROPIC_API_KEY
    # Only for a personal or service-account key not scoped to a workspace:
    # headers: {anthropic-workspace-id: wrkspc_...}
    external: true
    price_input_per_m: 4
    price_output_per_m: 20
```

Anthropic describes its OpenAI SDK compatibility layer as meant for
testing and comparing models, not as a long-term production path. Through
it:

- Token usage is reported, so agentgw counts cost and tokens as usual,
  including when streaming.
- Tool calls and streaming work.
- **Prompt caching is not available**, which matters for cost on long
  agent conversations.
- `strict` on tools is ignored, so tool arguments are not guaranteed to
  match the schema.
- Thinking is not returned in the response.
- `n` must be 1, and `response_format` accepts only `json_schema` with
  `strict: true`. Other values return a 400, which agentgw passes to the
  agent unchanged.
- Most other unsupported fields are silently ignored.

Use it to bring Claude models under agentgw's controls now. For
production traffic that needs prompt caching or the full feature set, use
the native adapter once it lands, or call the Anthropic API directly for
those workloads.

Source: Anthropic's [OpenAI SDK compatibility](https://platform.claude.com/docs/en/api/openai-sdk) page.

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

```yaml
models:
  - name: bedrock-gpt-oss
    upstream_model: openai.gpt-oss-120b-1:0   # from the model's Bedrock model card
    backends: ["https://bedrock-runtime.us-east-1.amazonaws.com/openai/v1"]
    api_key_env: BEDROCK_API_KEY              # a Bedrock API key
    external: true
    price_input_per_m: 0                      # set to your price
    price_output_per_m: 0
```

- Authentication is a Bedrock API key sent as a bearer token. agentgw
  sends a static key, so short-term keys that expire need to be rotated
  in the environment; signing requests with IAM credentials (SigV4) is
  not supported.
- Chat Completions support differs by model, and some model IDs need a
  cross-Region prefix such as `us.` or `global.`. Check the model's
  Bedrock model card for the endpoint and ID before configuring it.

Source: AWS's [Chat Completions API](https://docs.aws.amazon.com/bedrock/latest/userguide/inference-chat-completions-mantle.html) guide.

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
provider's path and key header: a bearer key and workspace header on a
base URL ending in a slash (Anthropic), and an `api-key` header (Azure).
They also check that external models never receive run, agent or user
IDs. These tests do not call the real providers; try each provider with
your own key before sending production traffic through it.
