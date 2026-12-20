# Phase 1.5 provider routes

Select a route with `<route>/<upstream-model-id>`. Only the first prefix is removed; the upstream model ID is case-preserving and can contain slashes. There are no bare-provider model aliases. The qualification here is Chat Completions text and SSE, not a claim about every model, tool mode, or native API the vendor offers. No speculative model catalog is advertised.

Run an individual opt-in check with `METIQ_LIVE_PROVIDER_ROUTES=1 go test ./internal/agent -run '^TestLiveDocumentedProviderRoutes$/^<route>$' -count=1 -v`. Also set the route key, the route base URL where required, and `METIQ_LIVE_<UPPERCASE_ROUTE_WITH_UNDERSCORES>_MODEL` to a model you can call. Ordinary tests make no vendor requests. Opt-in calls may incur charges. Check the status of the individual subtest: a `SKIP` for missing prerequisites is not a live pass even if `go test` exits zero.

## Registered routes

| Route | Key environment variable | Endpoint contract |
| --- | --- | --- |
| `llama-cpp` | `LLAMA_CPP_API_KEY` | [llama.cpp server](https://github.com/ggml-org/llama.cpp/blob/master/tools/server/README.md), `/v1` on port 8080 |
| `vllm` | `VLLM_API_KEY` | [vLLM server](https://docs.vllm.ai/en/v0.8.1/serving/openai_compatible_server.html), `/v1` on port 8000 |
| `sglang` | `SGLANG_API_KEY` | [SGLang OpenAI APIs](https://docs.sglang.io/docs/basic_usage/openai_api_completions), `/v1` on port 30000 |
| `litellm` | `LITELLM_API_KEY` | [LiteLLM proxy](https://docs.litellm.ai/docs/simple_proxy), proxy root on port 4000 |
| `huggingface` | `HF_TOKEN` | [Inference Providers router](https://huggingface.co/docs/inference-providers/index) |
| `nvidia` | `NVIDIA_API_KEY` | [NVIDIA hosted NIM](https://docs.api.nvidia.com/nim/reference/llm-apis) |
| `venice` | `VENICE_API_KEY` | [Venice Chat Completions](https://docs.venice.ai/models/gemini-3-8-flash) |
| `cloudflare-ai-gateway` | `CLOUDFLARE_AI_GATEWAY_API_KEY` | [Cloudflare REST API](https://developers.cloudflare.com/ai-gateway/configuration/authentication/), set `CLOUDFLARE_AI_GATEWAY_BASE_URL` to `https://api.cloudflare.com/client/v4/accounts/<account>/ai/v1` and set `CLOUDFLARE_AI_GATEWAY_ID`. Not the provider-native `/compat` endpoint. |
| `microsoft-foundry` | `MICROSOFT_FOUNDRY_API_KEY` | [Foundry Azure OpenAI v1](https://learn.microsoft.com/en-us/rest/api/microsoft-foundry/azureopenai/chat), set `MICROSOFT_FOUNDRY_BASE_URL` to the resource `/openai/v1` base and use the deployment name. API key only; not Entra ID. |
| `bedrock-mantle` | `AWS_BEARER_TOKEN_BEDROCK` | [Bedrock Chat Completions](https://docs.aws.amazon.com/bedrock/latest/userguide/inference-chat-completions.html), set `BEDROCK_MANTLE_BASE_URL` to `https://bedrock-mantle.<region>.api.aws/v1`. Not SigV4 or Bedrock Converse. |
| `alibaba` | `DASHSCOPE_API_KEY` | [Alibaba Cloud Model Studio](https://docs.modelstudio.console.alibabacloud.com/en/model-studio/compatibility-of-openai-with-dashscope), set `DASHSCOPE_BASE_URL` to the workspace/region `/compatible-mode/v1` base. The existing Qwen route remains unchanged. |
| `arcee` | `ARCEE_API_KEY` | [Arcee Chat Completions](https://docs.arcee.ai/api-reference/chat-completion) |
| `baseten` | `BASETEN_API_KEY` | [Baseten Model APIs](https://docs.baseten.co/reference/inference-api/chat-completions) |
| `byteplus` | `BYTEPLUS_API_KEY` | [International ModelArk](https://docs.byteplus.com/en/docs/modelark/compatible-with-openai-sdk) |
| `volcengine` | `VOLCENGINE_API_KEY` | [China Ark API](https://docs.volcengine.com/docs/ark/chat-api?lang=en), distinct endpoint and credential from BytePlus |
| `chutes` | `CHUTES_API_KEY` | [Chutes Chat Completions](https://chutes.ai/docs/inference/chat-completions/) |
| `featherless` | `FEATHERLESS_API_KEY` | [Featherless quickstart](https://featherless.ai/docs/quickstart-guide) |
| `gmi` | `GMI_API_KEY` | [GMI developer API](https://www.gmicloud.ai/en/developers) |
| `kilocode` | `KILOCODE_API_KEY` | [Kilo Gateway API](https://kilo.ai/docs/gateway/api-reference) |
| `kimi-coding` | `KIMI_CODING_API_KEY` | [Kimi Code](https://www.kimi.com/en/help/kimi-code/membership-guide), international Chat Completions endpoint, not the existing Moonshot account route |
| `liquid-ai` | `LIQUID_API_KEY` | [Liquid AI developer quickstart](https://docs.liquid.ai/api/quickstart), hosted OpenAI-compatible chat only |
| `longcat` | `LONGCAT_API_KEY` | [LongCat Chat Completions](https://longcat.ai/platform/docs/api/chat) |
| `novita` | `NOVITA_API_KEY` | [Novita OpenAI-compatible API](https://blogs.novita.ai/openai-compatible-api/) |
| `opencode` | `OPENCODE_API_KEY` | [OpenCode Console](https://opencode.ai/docs/console/models/), only models listed for `/inference/openai/v1/chat/completions` |
| `qianfan` | `QIANFAN_API_KEY` | [Baidu Qianfan v2 Chat](https://cloud.baidu.com/doc/qianfan-docs/s/Fm9l6ocai) |
| `requesty` | `REQUESTY_API_KEY` | [Requesty inference API](https://docs.requesty.ai/api-reference/inference-apis) |
| `stepfun` | `STEPFUN_API_KEY` | [StepFun Chat Completions](https://platform.stepfun.com/cookbook/step-5-reasoning), China default; configure `STEPFUN_BASE_URL` for a different region |
| `synthetic` | `SYNTHETIC_API_KEY` | [Synthetic Chat Completions](https://dev.synthetic.new/docs/openai/chat-completions) |
| `tencent` | `HUNYUAN_API_KEY` | [Tencent Hunyuan OpenAI compatibility](https://cloud.tencent.com/document/product/1729/111007) |
| `xiaomi` | `MIMO_API_KEY` | [Xiaomi MiMo first API call](https://mimo.mi.com/docs/en-US/quick-start/summary/first-api-call), `api-key` header |
| `bifrost` | `BIFROST_API_KEY` | [Bifrost OpenAI-compatible gateway](https://github.com/maximhq/bifrost/blob/dev/docs/quickstart/gateway/setting-up.mdx), `/v1` on port 8080 |

Local routes may run without auth when the endpoint accepts local requests without a key. For live tests set the route key explicitly; use a server configured for that key or a test sentinel for a keyless local server. To override a built-in base URL use the `base_url` provider setting or the corresponding `*_BASE_URL` (e.g. `LLAMA_CPP_BASE_URL`); Hugging Face uses `HUGGINGFACE_BASE_URL`, Xiaomi uses `MIMO_BASE_URL`, and Mantle uses `BEDROCK_MANTLE_BASE_URL`. Route transports do not forward ambient OpenAI credentials or follow redirects.

## Not registered

- **Codex OAuth:** the [pinned OpenClaw ACPX bridge](https://github.com/openclaw/openclaw/blob/6462ce248/extensions/acpx/src/codex-auth-bridge.ts) launches a configured Codex ACP process and can write an API-key auth record into its isolated home. OpenClaw's [`openai-chatgpt-responses` adapter](https://github.com/openclaw/openclaw/blob/main/packages/ai/src/providers/openai-chatgpt-responses.ts) is evidence of a distinct upstream implementation, not authorization for Metiq to reuse Codex CLI tokens or its OAuth client. The Phase 0 baseline pins source; it does not confirm a Metiq registration or token audience. OpenAI now documents [Sign in with ChatGPT for OSS](https://developers.openai.com/siwc/token-sharing-open-source) and [using the resulting plan-authorized token with Codex app-server](https://developers.openai.com/siwc/token-sharing-open-source/codex-app-server). A Metiq-owned registration/consent flow, proper token storage and refresh, and qualification against the documented Responses audience are prerequisites. No synthetic `codex`, `openai-codex`, or `openai-chatgpt-responses` route was added.
- **DeepInfra:** already registered as `deepinfra/`; no parallel route or new alias.
- **ClawRouter and Copilot Proxy:** no payment/wallet integration or new credential-exchange route. These are not interchangeable with the stock direct-key inference profiles. The existing Copilot routes are unchanged.
- **`apple-fm`, `omlx`, `onnx`:** not added as generic HTTP aliases. Native or separately hosted runtimes need their own installation, model and live qualification.
