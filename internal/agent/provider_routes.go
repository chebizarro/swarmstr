package agent

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// Each entry is an independently qualified Chat Completions route. There is no
// bare-provider model alias and no inferred model ID. Empty base means the
// operator must supply a region, resource or account-specific endpoint.
type documentedChatRoute struct {
	id, name, base, keyEnv, baseEnv string
}

var documentedChatRoutes = []documentedChatRoute{
	{"llama-cpp", "llama.cpp", "http://127.0.0.1:8080/v1", "LLAMA_CPP_API_KEY", "LLAMA_CPP_BASE_URL"},
	{"vllm", "vLLM", "http://127.0.0.1:8000/v1", "VLLM_API_KEY", "VLLM_BASE_URL"},
	{"sglang", "SGLang", "http://127.0.0.1:30000/v1", "SGLANG_API_KEY", "SGLANG_BASE_URL"},
	{"litellm", "LiteLLM", "http://127.0.0.1:4000", "LITELLM_API_KEY", "LITELLM_BASE_URL"},
	{"huggingface", "Hugging Face Inference Providers", "https://router.huggingface.co/v1", "HF_TOKEN", "HUGGINGFACE_BASE_URL"},
	{"nvidia", "NVIDIA NIM", "https://integrate.api.nvidia.com/v1", "NVIDIA_API_KEY", "NVIDIA_BASE_URL"},
	{"venice", "Venice", "https://api.venice.ai/api/v1", "VENICE_API_KEY", "VENICE_BASE_URL"},
	{"cloudflare-ai-gateway", "Cloudflare AI Gateway", "", "CLOUDFLARE_AI_GATEWAY_API_KEY", "CLOUDFLARE_AI_GATEWAY_BASE_URL"},
	{"microsoft-foundry", "Microsoft Foundry", "", "MICROSOFT_FOUNDRY_API_KEY", "MICROSOFT_FOUNDRY_BASE_URL"},
	{"bedrock-mantle", "Amazon Bedrock Mantle", "", "AWS_BEARER_TOKEN_BEDROCK", "BEDROCK_MANTLE_BASE_URL"},
	{"alibaba", "Alibaba Cloud Model Studio", "", "DASHSCOPE_API_KEY", "DASHSCOPE_BASE_URL"},
	{"arcee", "Arcee AI", "https://api.arcee.ai/api/v1", "ARCEE_API_KEY", "ARCEE_BASE_URL"},
	{"baseten", "Baseten Model APIs", "https://inference.baseten.co/v1", "BASETEN_API_KEY", "BASETEN_BASE_URL"},
	{"byteplus", "BytePlus ModelArk", "https://ark.ap-southeast.bytepluses.com/api/v3", "BYTEPLUS_API_KEY", "BYTEPLUS_BASE_URL"},
	{"volcengine", "Volcengine Ark", "https://ark.cn-beijing.volces.com/api/v3", "VOLCENGINE_API_KEY", "VOLCENGINE_BASE_URL"},
	{"chutes", "Chutes", "https://llm.chutes.ai/v1", "CHUTES_API_KEY", "CHUTES_BASE_URL"},
	{"featherless", "Featherless", "https://api.featherless.ai/v1", "FEATHERLESS_API_KEY", "FEATHERLESS_BASE_URL"},
	{"gmi", "GMI Cloud", "https://api.gmi-serving.com/v1", "GMI_API_KEY", "GMI_BASE_URL"},
	{"kilocode", "Kilo Gateway", "https://ai-gateway.kilo.ai/api/v1", "KILOCODE_API_KEY", "KILOCODE_BASE_URL"},
	{"kimi-coding", "Kimi Code (international)", "https://api.kimi.ai/coding/v1", "KIMI_CODING_API_KEY", "KIMI_CODING_BASE_URL"},
	{"liquid-ai", "Liquid AI", "https://api.liquid.ai/openai/v1", "LIQUID_API_KEY", "LIQUID_BASE_URL"},
	{"longcat", "LongCat", "https://api.longcat.chat/openai/v1", "LONGCAT_API_KEY", "LONGCAT_BASE_URL"},
	{"novita", "Novita AI", "https://api.novita.ai/openai/v1", "NOVITA_API_KEY", "NOVITA_BASE_URL"},
	{"opencode", "OpenCode Console", "https://opencode.ai/inference/openai/v1", "OPENCODE_API_KEY", "OPENCODE_BASE_URL"},
	{"qianfan", "Baidu Qianfan", "https://qianfan.baidubce.com/v2", "QIANFAN_API_KEY", "QIANFAN_BASE_URL"},
	{"requesty", "Requesty", "https://router.requesty.ai/v1", "REQUESTY_API_KEY", "REQUESTY_BASE_URL"},
	{"stepfun", "StepFun", "https://api.stepfun.com/v1", "STEPFUN_API_KEY", "STEPFUN_BASE_URL"},
	{"synthetic", "Synthetic", "https://api.synthetic.new/openai/v1", "SYNTHETIC_API_KEY", "SYNTHETIC_BASE_URL"},
	{"tencent", "Tencent Hunyuan", "https://api.hunyuan.cloud.tencent.com/v1", "HUNYUAN_API_KEY", "HUNYUAN_BASE_URL"},
	{"xiaomi", "Xiaomi MiMo", "https://api.xiaomimimo.com/v1", "MIMO_API_KEY", "MIMO_BASE_URL"},
	{"bifrost", "Bifrost", "http://127.0.0.1:8080/v1", "BIFROST_API_KEY", "BIFROST_BASE_URL"},
}

func documentedChatDescriptors() []ProviderDescriptor {
	out := make([]ProviderDescriptor, 0, len(documentedChatRoutes))
	for _, r := range documentedChatRoutes {
		desc := ProviderDescriptor{ID: r.id, Name: r.name, Prefixes: []string{r.id + "/"}, BaseURL: r.base, BaseURLEnv: r.baseEnv, APIKeyEnv: r.keyEnv, AuthMethods: []AuthMethod{AuthMethodAPIKey}, Capabilities: ProviderCapabilities{SupportsStreaming: true, InputModalities: "text", OutputModalities: "text", Transport: "openai-chat-sse", TokenAccounting: "provider_usage"}, documentedChatRoute: true}
		desc.Factory = func(model string, override ProviderOverride) (Provider, error) { return r.build(model, override, desc) }
		out = append(out, desc)
	}
	return out
}

func (r documentedChatRoute) build(model string, override ProviderOverride, desc ProviderDescriptor) (Provider, error) {
	if normalizeProviderModelID(model, desc) == "" {
		return nil, fmt.Errorf("%s requires a model after %s/", r.name, r.id)
	}
	base := strings.TrimSpace(override.BaseURL)
	if base == "" {
		base = desc.resolvedBaseURL()
	}
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && (u.Scheme != "http" || !isLocalBaseURL(base))) {
		return nil, fmt.Errorf("%s requires a valid HTTPS base URL (or local HTTP endpoint); set %s or provider base_url", r.name, r.baseEnv)
	}
	key := strings.TrimSpace(override.APIKey)
	if key == "" {
		key = strings.TrimSpace(os.Getenv(r.keyEnv))
	}
	if key == "" && (!strings.HasPrefix(r.base, "http://") || !isLocalBaseURL(base)) {
		return nil, fmt.Errorf("%s requires %s or provider api_key", r.name, r.keyEnv)
	}
	gateway := ""
	if r.id == "cloudflare-ai-gateway" {
		gateway = strings.TrimSpace(os.Getenv("CLOUDFLARE_AI_GATEWAY_ID"))
		if gateway == "" {
			return nil, fmt.Errorf("Cloudflare AI Gateway requires CLOUDFLARE_AI_GATEWAY_ID")
		}
	}
	// Do not forward ambient OpenAI credentials or tenant headers to another
	// provider. Use only the credential chosen by this route's factory.
	desc.PrepareRequest = func(req *http.Request) error {
		req.Header.Del("Authorization")
		req.Header.Del("OpenAI-Organization")
		req.Header.Del("OpenAI-Project")
		if key != "" {
			switch r.id {
			case "microsoft-foundry", "xiaomi":
				req.Header.Set("api-key", key)
			default:
				req.Header.Set("Authorization", "Bearer "+key)
			}
		}
		if r.id == "kimi-coding" {
			req.Header.Set("User-Agent", "metiq")
		}
		if gateway != "" {
			req.Header.Set("cf-aig-gateway-id", gateway)
		}
		return nil
	}
	override.BaseURL, override.APIKey = base, key
	p, err := buildOpenAICompatibleProvider(model, override, desc)
	if err != nil {
		return nil, err
	}
	// A redirect must never move a credential to a different origin (including
	// provider-specific headers that net/http does not treat as sensitive).
	chat := p.(*OpenAIChatProvider)
	chat.requireLegacyMaxTokens = r.id == "novita"
	chat.Client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return p, nil
}
