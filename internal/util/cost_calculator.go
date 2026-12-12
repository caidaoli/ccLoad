package util

import (
	"log"
	"strings"
	"time"
)

// ============================================================================
// AI API 成本计算器（Claude + OpenAI）
// ============================================================================

// ImageGenerationToolUsage 是 Responses image_generation 工具返回的 token 用量。
type ImageGenerationToolUsage struct {
	InputTokens       int
	OutputTokens      int
	TextInputTokens   int
	TextCachedTokens  int
	ImageInputTokens  int
	ImageCachedTokens int
	ImageOutputTokens int
}

// CostComponent 是一项标准 Token 成本的可展示计算过程。
// PricePerMillion 单位为美元/百万 Token，Cost 单位为美元。
type CostComponent struct {
	PricePerMillion float64 `json:"price_per_million"`
	Quantity        int     `json:"quantity"`
	Cost            float64 `json:"cost"`
}

// StandardCostBreakdown 是请求标准成本的 Token 计费明细。
// CacheWrite 将 5m/1h 两种缓存创建费用合并为一项；两者同时存在时，
// PricePerMillion 为按 Token 数加权后的实际单价。
type StandardCostBreakdown struct {
	Input                 CostComponent `json:"input"`
	Output                CostComponent `json:"output"`
	CacheRead             CostComponent `json:"cache_read"`
	CacheWrite            CostComponent `json:"cache_write"`
	Total                 float64       `json:"total"`
	ServiceTierMultiplier float64       `json:"service_tier_multiplier,omitempty"`
}

func newCostComponent(quantity int, pricePerMillion float64) CostComponent {
	return CostComponent{
		PricePerMillion: pricePerMillion,
		Quantity:        quantity,
		Cost:            float64(quantity) * pricePerMillion / 1_000_000,
	}
}

/**
 * @brief 合并各提供商独立缓存写入时长的费用与平均单价。
 * @param cache5mTokens Anthropic 5m 或无明细的通用写入量。
 * @param cache1hTokens Anthropic 1h 写入量。
 * @param cache30mTokens OpenAI 30m 写入量。
 * @param cache12hTokens OpenAI 12h 写入量。
 * @param inputPricePerMillion 生效上下文档的输入单价。
 * @param explicit5mPricePerMillion 通用短时写入单价。
 * @param hasExplicit5mPrice 是否采用显式通用写入价，包括 0。
 * @param cache12hPrice 生效 OpenAI 12h 单价。
 * @return 全部写入时长的合计费用；无写入时平均单价为 0。
 */
func newCacheWriteCostComponent(cache5mTokens, cache1hTokens, cache30mTokens, cache12hTokens int, inputPricePerMillion, explicit5mPricePerMillion float64, hasExplicit5mPrice bool, cache12hPrice float64) CostComponent {
	quantity := cache5mTokens + cache1hTokens + cache30mTokens + cache12hTokens
	cache5mPrice := inputPricePerMillion * cacheWrite5mMultiplier
	if hasExplicit5mPrice {
		cache5mPrice = explicit5mPricePerMillion
	}
	cache1hPrice := inputPricePerMillion * cacheWrite1hMultiplier
	cost := (float64(cache5mTokens+cache30mTokens)*cache5mPrice + float64(cache1hTokens)*cache1hPrice + float64(cache12hTokens)*cache12hPrice) / 1_000_000
	pricePerMillion := 0.0
	if quantity > 0 {
		pricePerMillion = cost * 1_000_000 / float64(quantity)
	}
	return CostComponent{
		PricePerMillion: pricePerMillion,
		Quantity:        quantity,
		Cost:            cost,
	}
}

func scaleCostBreakdown(breakdown StandardCostBreakdown, multiplier float64) StandardCostBreakdown {
	if multiplier == 1 {
		return breakdown
	}
	components := []*CostComponent{
		&breakdown.Input,
		&breakdown.Output,
		&breakdown.CacheRead,
		&breakdown.CacheWrite,
	}
	for _, component := range components {
		component.PricePerMillion *= multiplier
		component.Cost *= multiplier
	}
	breakdown.Total *= multiplier
	return breakdown
}

type imageGenerationToolPricing = ImageGenerationPricing
type imageGenerationFallbackPricing = ImageGenerationFallbackPricing

/**
 * @brief 已核实的图像生成文字与图片分项费率，单位为美元每百万 token
 */
var imageGenerationToolPricingByModel = map[string]imageGenerationToolPricing{
	// 来源: https://openai.com/api/pricing/ (GPT Image 2, per 1M tokens)
	"gpt-image-2": {
		TextInputPrice: 5.00, TextCachedPrice: 1.25,
		ImageInputPrice: 8.00, ImageCachedPrice: 2.00, ImageOutputPrice: 30.00,
	},
	// https://developers.openai.com/api/docs/models/gpt-image-2.5-flare
	"gpt-image-2.5-flare": {
		TextInputPrice: 5.00, TextCachedPrice: 1.25,
		ImageInputPrice: 8.00, ImageCachedPrice: 2.00, ImageOutputPrice: 30.00,
	},
	// https://developers.openai.com/api/docs/models/gpt-image-2.5-sunburst
	"gpt-image-2.5-sunburst": {
		TextInputPrice: 5.00, TextCachedPrice: 1.25,
		ImageInputPrice: 8.00, ImageCachedPrice: 2.00, ImageOutputPrice: 30.00,
	},
	// https://developers.openai.com/api/docs/models/gpt-image-2.6-flare
	"gpt-image-2.6-flare": {
		TextInputPrice: 5.00, TextCachedPrice: 1.25,
		ImageInputPrice: 8.00, ImageCachedPrice: 2.00, ImageOutputPrice: 30.00,
	},
	// https://developers.openai.com/api/docs/models/gpt-image-2.6-sunburst
	"gpt-image-2.6-sunburst": {
		TextInputPrice: 5.00, TextCachedPrice: 1.25,
		ImageInputPrice: 8.00, ImageCachedPrice: 2.00, ImageOutputPrice: 30.00,
	},
}

var imageGenerationFallbackCostByModel = map[string]imageGenerationFallbackPricing{
	// 来源: https://developers.openai.com/api/docs/guides/image-generation#calculating-costs
	"gpt-image-2": {
		"low": {
			"1024x1024": 0.006,
			"1024x1536": 0.005,
			"1536x1024": 0.005,
		},
		"medium": {
			"1024x1024": 0.053,
			"1024x1536": 0.041,
			"1536x1024": 0.041,
		},
		"high": {
			"1024x1024": 0.211,
			"1024x1536": 0.165,
			"1536x1024": 0.165,
		},
	},
}

const (
	// cacheReadMultiplierClaude Claude Sonnet/Haiku 缓存读取价格倍数
	// Cache Read = Input Price × 0.1 (90%节省)
	// 适用于Claude Sonnet/Haiku和Gemini模型
	// 例如：Claude Sonnet input=$3.00/1M → cached=$0.30/1M
	cacheReadMultiplierClaude = 0.1

	// cacheReadMultiplierOpus Claude Opus 缓存读取价格倍数
	// Cache Read = Input Price × 0.1 (90%折扣)
	// 适用于Claude Opus系列模型（Opus 4.5, 4.1, 4.0, 3）
	// 例如：Claude Opus 4.5 input=$5.00/1M → cached=$0.50/1M
	// 参考：https://docs.claude.com/en/docs/about-claude/pricing
	cacheReadMultiplierOpus = 0.1

	// cacheWrite5mMultiplier 缓存写入价格倍数（相对于基础input价格）
	// Cache Write = Input Price × 1.25 (25%溢价)
	// 适用于 Anthropic 5m cache write 和 OpenAI cache_creation_input_tokens。
	// 参考：https://platform.claude.com/docs/en/build-with-claude/prompt-caching
	cacheWrite5mMultiplier = 1.25

	// cacheWrite1hMultiplier 1小时缓存写入价格倍数（相对于基础input价格）
	// 1h Cache Write = Input Price × 2.0 (100%溢价)
	// 仅适用于 Anthropic 1h 写入；OpenAI 12h 使用独立倍率。
	// 参考：https://platform.claude.com/docs/en/build-with-claude/prompt-caching
	cacheWrite1hMultiplier = 2.0

	cacheWrite12hMultiplier = 2.5 ///< OpenAI 12h 写入，官方 prompt-caching 计费规则。

	// geminiLongContextThreshold Gemini长上下文阈值（tokens）
	// 超过此阈值的请求将使用InputPriceHigh/OutputPriceHigh定价
	// 参考：https://ai.google.dev/gemini-api/docs/pricing
	geminiLongContextThreshold = 200_000

	// qwenPlusTierThreshold Qwen Plus 系列分档阈值（tokens）
	// 参考用户提供的价格表：0<Tokens<=256K 与 256K<Tokens<=1M
	qwenPlusTierThreshold = 256_000

	// gpt54TierThreshold GPT-5.4 系列分档阈值（tokens）
	// 参考：<=272K 与 >272K context length
	gpt54TierThreshold = 272_000

	// minimaxM3TierThreshold MiniMax-M3 分档阈值（tokens）
	// 参考：<=512K 与 >512K input tokens
	minimaxM3TierThreshold = 512_000
)

func getTierThresholdForModel(model string) int {
	lowerModel := strings.ToLower(model)
	switch {
	case strings.HasPrefix(lowerModel, "claude-haiku-5-5"):
		return 100_000
	case strings.HasPrefix(lowerModel, "gpt-6"),
		strings.HasPrefix(lowerModel, "gpt-5.6"),
		strings.HasPrefix(lowerModel, "gpt-5.5"),
		strings.HasPrefix(lowerModel, "gpt-5.4"):
		return gpt54TierThreshold
	case strings.HasPrefix(lowerModel, "minimax-m3"):
		return minimaxM3TierThreshold
	case strings.HasPrefix(lowerModel, "qwen3.5-plus"),
		strings.HasPrefix(lowerModel, "qwen-3.5-plus"),
		strings.HasPrefix(lowerModel, "qwen3.6-plus"),
		strings.HasPrefix(lowerModel, "qwen-3.6-plus"),
		strings.HasPrefix(lowerModel, "qwen-plus"),
		strings.HasPrefix(lowerModel, "mimo-"):
		return qwenPlusTierThreshold
	default:
		return geminiLongContextThreshold
	}
}

func selectTokenPricingTier(tiers []TokenPricingTier, inputTokens int) TokenPricingTier {
	if len(tiers) == 0 {
		return TokenPricingTier{}
	}
	for _, tier := range tiers {
		if tier.MaxInputTokens == 0 || inputTokens <= tier.MaxInputTokens {
			return tier
		}
	}
	return tiers[len(tiers)-1]
}

// CalculateCostDetailed 计算单次请求的成本（美元）- 详细版本，支持5m和1h缓存分别计费
// 参数：
//   - model: 模型名称（如"claude-sonnet-4-5-20250929"或"gpt-5.1-codex"）
//   - inputTokens: 输入token数量（已归一化为可计费token）
//   - outputTokens: 输出token数量
//   - cacheReadTokens: 缓存读取token数量（Claude: cache_read_input_tokens, OpenAI: cached_tokens）
//   - cache5mTokens: 5分钟缓存创建token数量（Claude: ephemeral_5m_input_tokens）
//   - cache1hTokens: 1小时缓存创建token数量（Claude: ephemeral_1h_input_tokens）
//
// 重要: inputTokens应为"可计费输入token"，由解析层（proxy_sse_parser.go）负责归一化：
//   - OpenAI: 解析层已自动扣除cached_tokens（prompt_tokens - cached_tokens）
//   - Claude/Gemini: 解析层直接返回input_tokens（本身就是非缓存部分）
//
// 设计原则: 平台语义差异在解析层处理，计费层无需关心（SRP原则）
//
// 返回：总成本（美元），如果模型未知则返回0.0
func CalculateCostDetailed(model string, inputTokens, outputTokens, cacheReadTokens, cache5mTokens, cache1hTokens int) float64 {
	return CalculateCostDetailedWithPrice(model, nil, inputTokens, outputTokens, cacheReadTokens, cache5mTokens, cache1hTokens)
}

// CalculateCostDetailedWithPrice 与 CalculateCostDetailed 相同；price 非空时整份替换模型价格。
func CalculateCostDetailedWithPrice(model string, price *CustomModelPrice, inputTokens, outputTokens, cacheReadTokens, cache5mTokens, cache1hTokens int) float64 {
	return calculateCostBreakdownDetailed(
		model, resolveModelPriceOverride(model, price),
		inputTokens, outputTokens, cacheReadTokens, cache5mTokens, cache1hTokens, 0, 0,
	).Total
}

/**
 * @brief 按上下文分档与统一服务倍率计算真实 token 费用明细。
 * @param model 计费模型名称。
 * @param serviceTier 上游实际 service_tier 或 speed。
 * @param rateCard API 或 Codex OAuth 的倍率价目。
 * @param billedAt 计费时刻，决定限时 service_tier 倍率；看板重算传日志时间。
 * @param price 渠道价格覆盖，nil 时沿用全局或系统目录。
 * @param inputTokens 已归一化的普通输入量。
 * @param outputTokens 输出量。
 * @param cacheReadTokens 缓存读取量。
 * @param cache5mTokens Anthropic 5m 或无明细的通用写入量。
 * @param cache1hTokens Anthropic 1h 写入量。
 * @param cache30mTokens OpenAI 30m 写入量。
 * @param cache12hTokens OpenAI 12h 写入量。
 * @return 各费用分项与合计；模型无价格时返回零费用。
 */
func CalculateStandardCostBreakdownWithPrice(
	model, serviceTier string,
	rateCard OpenAIRateCard,
	billedAt time.Time,
	price *CustomModelPrice,
	inputTokens, outputTokens, cacheReadTokens, cache5mTokens, cache1hTokens, cache30mTokens, cache12hTokens int,
) StandardCostBreakdown {
	override := resolveModelPriceOverride(model, price)
	if serviceTier == "fast" && IsFastModeModel(model) {
		if override == nil {
			return calculateFastModeCostBreakdown(model, inputTokens, outputTokens, cacheReadTokens, cache5mTokens, cache1hTokens)
		}
		breakdown := calculateCostBreakdownDetailed(
			model, override, inputTokens, outputTokens, cacheReadTokens, cache5mTokens, cache1hTokens, cache30mTokens, cache12hTokens,
		)
		return scaleFastModeCostBreakdown(breakdown)
	}
	breakdown := calculateCostBreakdownDetailed(
		model,
		override,
		inputTokens,
		outputTokens,
		cacheReadTokens,
		cache5mTokens,
		cache1hTokens, cache30mTokens, cache12hTokens,
	)
	return scaleOpenAICostBreakdown(breakdown, model, serviceTier, rateCard, billedAt)
}

/**
 * @brief 已归一化的单轮计费用量；缓存写入未细分时采用通用短写费率。
 */
type TokenCostUsage struct {
	InputTokens      int ///< 不含缓存的输入量。
	OutputTokens     int ///< 输出量，包含思考 Token。
	CacheReadTokens  int ///< 读取缓存的输入量。
	CacheWriteTokens int ///< 未细分时长的缓存写入量。
}

/**
 * @brief 对同一请求内的已知上游用量轮次分别选档并汇总费用。
 * @param model 计费模型名称。
 * @param serviceTier 请求使用的统一服务档位。
 * @param rateCard API 或 Codex OAuth 的倍率价目。
 * @param billedAt 计费时刻，用于限时倍率。
 * @param price 渠道价格覆盖，nil 时沿用全局或系统目录。
 * @param increments 互不重叠的真实计费用量，缺少轮次边界的终态余量保持为一个分项。
 * @return 合计费用和各项加权单价；未知模型返回零费用，固定费用最多收取一次。
 */
func CalculateIncrementalCostBreakdownWithPrice(
	model, serviceTier string, rateCard OpenAIRateCard, billedAt time.Time,
	price *CustomModelPrice, increments []TokenCostUsage,
) StandardCostBreakdown {
	override := resolveModelPriceOverride(model, price)
	fast := serviceTier == "fast" && IsFastModeModel(model)
	var pricing ModelPricing
	var ok bool
	if fast && override == nil {
		pricing, ok = LookupSystemModelPricing(model)
	} else {
		pricing, ok = resolveCostPricing(model, override)
	}
	if !ok {
		return StandardCostBreakdown{}
	}
	sum := calculateIncrementalCostBreakdown(model, pricing, increments)
	if fast {
		return scaleFastModeCostBreakdown(sum)
	}
	return scaleOpenAICostBreakdown(sum, model, serviceTier, rateCard, billedAt)
}

/**
 * @brief 按同一价目分别计算各上游轮次并累加分项。
 * @param model 决定隐式费率和默认分档阈值的计费模型。
 * @param pricing 已选中的价目。
 * @param increments 本次请求收到的互不重叠真实用量。
 * @return 合计费用和各分项加权单价；固定费用每次请求最多收取一次。
 */
func calculateIncrementalCostBreakdown(model string, pricing ModelPricing, increments []TokenCostUsage) StandardCostBreakdown {
	fixedCost := pricing.FixedCostPerRequest
	pricing.FixedCostPerRequest = 0
	var sum StandardCostBreakdown
	add := func(dst *CostComponent, src CostComponent) {
		dst.Quantity += src.Quantity
		dst.Cost += src.Cost
	}
	for _, usage := range increments {
		breakdown := calculateCostBreakdownDetailed(model, &pricing,
			usage.InputTokens, usage.OutputTokens, usage.CacheReadTokens, usage.CacheWriteTokens, 0, 0, 0)
		add(&sum.Input, breakdown.Input)
		add(&sum.Output, breakdown.Output)
		add(&sum.CacheRead, breakdown.CacheRead)
		add(&sum.CacheWrite, breakdown.CacheWrite)
	}
	components := []*CostComponent{&sum.Input, &sum.Output, &sum.CacheRead, &sum.CacheWrite}
	for _, component := range components {
		if component.Quantity > 0 {
			component.PricePerMillion = component.Cost * 1_000_000 / float64(component.Quantity)
		}
		sum.Total += component.Cost
	}
	if sum.Total == 0 && fixedCost > 0 {
		sum.Total = fixedCost
	}
	return sum
}

/**
 * @brief 按 OpenAI 价目卡对整个请求应用统一服务倍率。
 * @param breakdown 已选上下文档位的分项费用。
 * @param model 计费模型名称。
 * @param serviceTier 请求使用的服务档位。
 * @param rateCard API 或 Codex OAuth 的倍率价目。
 * @param billedAt 计费时刻，用于限时倍率。
 * @return 含实际服务倍率的成本明细。
 */
func scaleOpenAICostBreakdown(breakdown StandardCostBreakdown, model, serviceTier string, rateCard OpenAIRateCard, billedAt time.Time) StandardCostBreakdown {
	multiplier := OpenAIServiceTierMultiplier(model, serviceTier, rateCard, billedAt)
	if multiplier != 1 {
		breakdown.ServiceTierMultiplier = multiplier
	}
	return scaleCostBreakdown(breakdown, multiplier)
}

/**
 * @brief 取得用于计算的原始价格，按覆盖、目录和模糊匹配的顺序查找。
 * @param model 计费模型名称。
 * @param override 已解析的渠道模型价格；nil 时查目录。
 * @return 模型价目。
 * @return 是否找到可用价格。
 */
func resolveCostPricing(model string, override *ModelPricing) (ModelPricing, bool) {
	if override != nil {
		return *override, true
	}
	if pricing, ok := getPricing(model); ok {
		return pricing, true
	}
	return fuzzyMatchModel(model)
}

// resolveModelPriceOverride 把渠道模型价格转换为计费价目。自定义只替换价目，
// 缓存读是否参与分档仍由系统目录中该计费模型的语义决定（与全局自定义价格一致）。
func resolveModelPriceOverride(model string, price *CustomModelPrice) *ModelPricing {
	if price.IsEmpty() {
		return nil
	}
	pricing, err := price.ModelPricing()
	if err != nil {
		// 写库前已校验；这里只可能是绕过校验的脏数据，回退目录价格而不是按 0 计费。
		log.Printf("[ERROR] 忽略无效的模型价格覆盖（model=%s）: %v", model, err)
		return nil
	}
	if snapshot := activeModelPricing.Load(); snapshot != nil {
		if system, ok := lookupModelPricingWithFallback(
			snapshot.systemPricing, snapshot.systemAliases, snapshot.systemPrefixBuckets, model,
		); ok {
			pricing.CacheReadCountsTowardTier = system.CacheReadCountsTowardTier
		}
	}
	return &pricing
}

/**
 * @brief 按普通输入、缓存及上下文分档生成标准费用。
 * @param model 计费模型名称。
 * @param override 显式价目，nil 时查找目录。
 * @param inputTokens 已归一化的普通输入量。
 * @param outputTokens 输出量。
 * @param cacheReadTokens 缓存读取量。
 * @param cache5mTokens Anthropic 5m 或无明细的通用写入量。
 * @param cache1hTokens Anthropic 1h 写入量。
 * @param cache30mTokens OpenAI 30m 写入量。
 * @param cache12hTokens OpenAI 12h 写入量。
 * @return 费用明细；未知模型或负 token 数返回零费用。
 */
func calculateCostBreakdownDetailed(model string, override *ModelPricing, inputTokens, outputTokens, cacheReadTokens, cache5mTokens, cache1hTokens, cache30mTokens, cache12hTokens int) StandardCostBreakdown {
	if inputTokens < 0 || outputTokens < 0 || cacheReadTokens < 0 || cache5mTokens < 0 || cache1hTokens < 0 || cache30mTokens < 0 || cache12hTokens < 0 {
		log.Printf("[ERROR] 检测到负数 token（model=%s）: input=%d output=%d cache_read=%d cache_5m=%d cache_1h=%d",
			model, inputTokens, outputTokens, cacheReadTokens, cache5mTokens, cache1hTokens)
		return StandardCostBreakdown{}
	}

	pricing, ok := resolveCostPricing(model, override)
	if !ok {
		return StandardCostBreakdown{}
	}

	breakdown := StandardCostBreakdown{}

	// 分段定价逻辑（当前用于 Claude / Gemini / Qwen / MiMo / MiniMax-M3 系列）
	// 默认仅按非缓存输入判断；按完整 prompt 分档的模型（CacheReadCountsTowardTier=true，
	// 如 Claude 长上下文、OpenAI context tier、MiMo）把缓存读与缓存写一并计入。
	// Gemini 长上下文只看非缓存 prompt size，缓存读不得推高分档（否则 256K 缓存读会误触高档 input 价）。
	tierThreshold := pricing.tierThreshold
	if tierThreshold == 0 {
		tierThreshold = getTierThresholdForModel(model)
	}
	tierInputTokens := inputTokens
	if pricing.CacheReadCountsTowardTier {
		tierInputTokens += cacheReadTokens + cache5mTokens + cache1hTokens + cache30mTokens + cache12hTokens
	}

	// 选择适用的价格
	inputPricePerM := pricing.InputPrice
	outputPricePerM := pricing.OutputPrice
	selectedTier := TokenPricingTier{}
	hasSelectedTier := false
	useHighPricing := false
	if len(pricing.TokenPricingTiers) > 0 {
		selectedTier = selectTokenPricingTier(pricing.TokenPricingTiers, tierInputTokens)
		hasSelectedTier = true
		inputPricePerM = selectedTier.InputPrice
		outputPricePerM = selectedTier.OutputPrice
	} else if (pricing.HasInputPriceHigh || pricing.InputPriceHigh > 0) && tierInputTokens > tierThreshold {
		useHighPricing = true
		inputPricePerM = pricing.InputPriceHigh
		outputPricePerM = pricing.OutputPriceHigh // 分段定价同时影响输入和输出
	}

	// 1. 基础输入token成本（inputTokens已由解析层归一化，无需再处理平台差异）
	breakdown.Input = newCostComponent(inputTokens, inputPricePerM)

	// 2. 输出token成本
	breakdown.Output = newCostComponent(outputTokens, outputPricePerM)

	// 3. 缓存读取成本（OpenAI按模型系列有不同折扣率）
	cacheReadPrice := pricing.CacheReadPrice
	if hasSelectedTier && selectedTier.HasCacheReadPrice {
		cacheReadPrice = selectedTier.CacheReadPrice
	} else if useHighPricing && (pricing.HasCacheReadPriceHigh || pricing.CacheReadPriceHigh > 0) {
		cacheReadPrice = pricing.CacheReadPriceHigh
	} else if !pricing.HasCacheReadPrice {
		cacheMultiplier := cacheReadMultiplierClaude // Claude全系/Gemini: 10%折扣
		if isOpenAIModel(model) {
			// OpenAI缓存折扣率按模型系列区分（2025-12官方定价）
			cacheMultiplier = getOpenAICacheMultiplier(model)
		} else if isOpusModel(model) {
			cacheMultiplier = cacheReadMultiplierOpus // Opus: 10%折扣
		}
		cacheReadPrice = inputPricePerM * cacheMultiplier
	}
	breakdown.CacheRead = newCostComponent(cacheReadTokens, cacheReadPrice)

	// 4/5. 缓存创建成本。日志 UI 只展示一行，因此按 Token 数合并为实际加权单价。
	// 高上下文缓存创建价留空时按「生效输入价（此时已是高上下文价）× 倍率」回退。
	cacheWritePrice := pricing.CacheWritePrice
	hasCacheWritePrice := pricing.HasCacheWritePrice
	if useHighPricing && (pricing.HasCacheWritePriceHigh || pricing.CacheWritePriceHigh > 0) {
		cacheWritePrice = pricing.CacheWritePriceHigh
		hasCacheWritePrice = true
	}
	cache12hPrice := inputPricePerM * cacheWrite12hMultiplier
	if pricing.HasCacheWrite12hPrice {
		cache12hPrice = pricing.CacheWrite12hPrice
	}
	if useHighPricing && pricing.HasCacheWrite12hPriceHigh {
		cache12hPrice = pricing.CacheWrite12hPriceHigh
	}
	breakdown.CacheWrite = newCacheWriteCostComponent(
		cache5mTokens, cache1hTokens, cache30mTokens, cache12hTokens, inputPricePerM, cacheWritePrice, hasCacheWritePrice, cache12hPrice,
	)

	breakdown.Total = breakdown.Input.Cost + breakdown.Output.Cost +
		breakdown.CacheRead.Cost + breakdown.CacheWrite.Cost

	// 6. 固定按次计费（图像生成等非token计费模型）
	// 当token成本为0但模型有固定费用时，使用每次请求成本
	if breakdown.Total == 0 && pricing.FixedCostPerRequest > 0 {
		breakdown.Total = pricing.FixedCostPerRequest
	}

	return breakdown
}

// anthropicWebSearchCostPerRequest 是 Anthropic web_search 服务端工具的官方按次价
// （$10 / 1K 次，与模型无关），不含搜索结果进入上下文后照常计费的 token。
const anthropicWebSearchCostPerRequest = 10.0 / 1000

// CalculateWebSearchToolCost 计算 Anthropic usage.server_tool_use.web_search_requests 的费用。
func CalculateWebSearchToolCost(requests int) float64 {
	if requests <= 0 {
		return 0
	}
	return float64(requests) * anthropicWebSearchCostPerRequest
}

// CalculateImageGenerationToolCost 计算 Responses image_generation 工具费用。
func CalculateImageGenerationToolCost(model string, usage ImageGenerationToolUsage) float64 {
	if usage.InputTokens < 0 || usage.OutputTokens < 0 ||
		usage.TextInputTokens < 0 || usage.TextCachedTokens < 0 ||
		usage.ImageInputTokens < 0 || usage.ImageCachedTokens < 0 || usage.ImageOutputTokens < 0 {
		return 0
	}

	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" {
		model = "gpt-image-2"
	}
	// 图像专项费率只由系统目录维护：自定义价格不提供图像字段，
	// 若此处保留自定义分支，任何自定义覆盖都会把图像成本静默归零。
	pricing, ok := imageGenerationToolPricingByModel[model]
	if !ok {
		pricing, ok = imageGenerationToolPricingByModel[strings.TrimSuffix(model, "-2026-09-08")]
	}
	if !ok {
		return 0
	}
	return calculateImageGenerationToolCost(pricing, usage)
}

func calculateImageGenerationToolCost(pricing imageGenerationToolPricing, usage ImageGenerationToolUsage) float64 {

	textInput := usage.TextInputTokens
	textCached := usage.TextCachedTokens
	imageInput := usage.ImageInputTokens
	imageCached := usage.ImageCachedTokens
	imageOutput := usage.ImageOutputTokens

	knownInput := textInput + textCached + imageInput + imageCached
	if usage.InputTokens > knownInput {
		imageInput += usage.InputTokens - knownInput
	}
	if imageOutput == 0 && usage.OutputTokens > 0 {
		imageOutput = usage.OutputTokens
	} else if usage.OutputTokens > imageOutput {
		imageOutput += usage.OutputTokens - imageOutput
	}

	return (float64(textInput)*pricing.TextInputPrice +
		float64(textCached)*pricing.TextCachedPrice +
		float64(imageInput)*pricing.ImageInputPrice +
		float64(imageCached)*pricing.ImageCachedPrice +
		float64(imageOutput)*pricing.ImageOutputPrice) / 1_000_000
}

// CalculateImageGenerationToolFallbackCost returns the fixed image output cost
// when OpenAI Responses image_generation succeeds but omits tool_usage.
// 费率同样只来自系统目录，自定义价格不参与图像计费。
func CalculateImageGenerationToolFallbackCost(model, quality, size string) float64 {
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" {
		model = "gpt-image-2"
	}
	quality = strings.ToLower(strings.TrimSpace(quality))
	size = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(size), " ", ""))

	byQuality, ok := imageGenerationFallbackCostByModel[model]
	if !ok {
		return 0
	}
	bySize, ok := byQuality[quality]
	if !ok {
		return 0
	}
	return bySize[size]
}

// isOpenAIModel 判断是否为OpenAI模型
// OpenAI模型包括：gpt-*, o*, chatgpt-*, davinci-*, babbage-*, computer-use-preview, codex-*
func isOpenAIModel(model string) bool {
	lowerModel := strings.ToLower(model)
	return strings.HasPrefix(lowerModel, "gpt-") ||
		strings.HasPrefix(lowerModel, "o1") ||
		strings.HasPrefix(lowerModel, "o3") ||
		strings.HasPrefix(lowerModel, "o4") ||
		strings.HasPrefix(lowerModel, "chatgpt-") ||
		strings.HasPrefix(lowerModel, "davinci-") ||
		strings.HasPrefix(lowerModel, "babbage-") ||
		strings.HasPrefix(lowerModel, "codex-") ||
		lowerModel == "computer-use-preview"
}

// serviceTierModels 列出支持 priority/flex service_tier 的 OpenAI 模型。
// 来源：OpenAI 官方 Pricing 页 Priority 表；GPT-6 模型页另明确支持 Fast/Flex。
// 注意：gpt-5.4-pro 虽在表中出现但价格列为空，不算支持。
var serviceTierModels = map[string]bool{
	"gpt-6.3-astra":     true,
	"gpt-6.2-astra":     true,
	"gpt-6.2-sol":       true,
	"gpt-6-astra":       true,
	"gpt-6.1-sol":       true,
	"gpt-6.1-terra":     true,
	"gpt-6-sol":         true,
	"gpt-6-luna":        true,
	"gpt-5.6":           true,
	"gpt-5.6-sol":       true,
	"gpt-5.6-terra":     true,
	"gpt-5.6-luna":      true,
	"gpt-5.5":           true,
	"gpt-5.4":           true,
	"gpt-5.4-mini":      true,
	"gpt-5.4-nano":      true,
	"gpt-5.3-codex":     true,
	"gpt-5.2":           true,
	"gpt-5.2-codex":     true,
	"gpt-5.1":           true,
	"gpt-5.1-codex-max": true,
	"gpt-5.1-codex":     true,
	"gpt-5":             true,
	"gpt-5-mini":        true,
	"gpt-5-codex":       true,
	"gpt-4.1":           true,
	"gpt-4.1-mini":      true,
	"gpt-4.1-nano":      true,
	"gpt-4o":            true,
	"gpt-4o-2024-05-13": true,
	"gpt-4o-mini":       true,
	"o3":                true,
	"o4-mini":           true,
}

// modelSupportsTier 检查模型是否在 service_tier 白名单中。
// 支持日期后缀变体：gpt-5.4-2026-03-01 匹配 gpt-5.4。
// 非日期后缀（如 -pro、-nano）不会误匹配。
func modelSupportsTier(model string) bool {
	m := strings.ToLower(model)
	if serviceTierModels[m] {
		return true
	}
	// 逐段剥离日期后缀（纯数字段），尝试匹配白名单
	for {
		idx := strings.LastIndex(m, "-")
		if idx <= 0 {
			break
		}
		suffix := m[idx+1:]
		if len(suffix) == 0 || suffix[0] < '0' || suffix[0] > '9' {
			break // 非日期后缀，停止
		}
		m = m[:idx]
		if serviceTierModels[m] {
			return true
		}
	}
	return false
}

// OpenAIRateCard 是 OpenAI service_tier 倍率依据的价目。
type OpenAIRateCard uint8

const (
	// OpenAIRateCardAPI 是 API token 价目（含 API Key 渠道与中转）。
	OpenAIRateCardAPI OpenAIRateCard = iota
	// OpenAIRateCardCodexAllowance 是 Codex 订阅内额度，Fast 和 Ultrafast 的倍率随模型变化。
	OpenAIRateCardCodexAllowance
	// OpenAIRateCardCodexCredits 是 Codex 购买积分/Enterprise PAYG：Fast 2x、Ultrafast 6x。
	OpenAIRateCardCodexCredits
)

/**
 * @brief 返回 OpenAI service_tier 的费用倍率
 * @param model 计费模型名，可带日期快照后缀
 * @param serviceTier 上游响应的 service_tier；default/standard/空为标准价
 * @param rateCard API 或 Codex OAuth 的倍率价目
 * @param billedAt 计费时刻，仅用于判定 API Ultrafast 优惠期
 * @return 倍率；白名单外模型或标准档返回 1
 * @details Codex 的 auto 按 Fast 计费；priority 与 fast 使用相同官方倍率；flex=0.5x。
 * API 价目的 Ultrafast 默认 6x，GPT-6.2 优惠期内为 3x；项目约定 GPT-6.3 Astra 沿用 GPT-6.2 Astra 的全部倍率。
 * GPT-6.2 Astra/Sol 的订阅内 Fast 和 Ultrafast 分别为 2x、6x（https://learn.chatgpt.com/docs/pricing#speed-multipliers）。
 * https://developers.openai.com/codex/speed （2026-10-12）、
 * https://developers.openai.com/api/docs/pricing （2026-11-18）
 */
func OpenAIServiceTierMultiplier(model, serviceTier string, rateCard OpenAIRateCard, billedAt time.Time) float64 {
	serviceTier = strings.ToLower(strings.TrimSpace(serviceTier))
	if serviceTier == "" || serviceTier == "default" {
		return 1.0
	}
	if !modelSupportsTier(model) {
		return 1.0
	}
	lowerModel := strings.ToLower(model)
	usesGPT62Rates := strings.HasPrefix(lowerModel, "gpt-6.2-") || strings.HasPrefix(lowerModel, "gpt-6.3-astra")
	switch serviceTier {
	case "ultrafast":
		switch {
		case rateCard == OpenAIRateCardCodexAllowance && !usesGPT62Rates:
			return 8.0
		case rateCard == OpenAIRateCardAPI && usesGPT62Rates && billedAt.Before(gpt62UltrafastPromoEnd):
			return 3.0
		}
		return 6.0
	case "auto", "priority", "fast":
		switch rateCard {
		case OpenAIRateCardCodexAllowance:
			if usesGPT62Rates {
				return 2.0
			}
			return 2.5
		case OpenAIRateCardCodexCredits:
			return 2.0
		}
		return openAIFastModeMultiplier(model)
	case "flex":
		return 0.5
	default:
		return 1.0
	}
}

/**
 * @brief GPT-6.2 API Ultrafast 优惠截止时刻（不含），官方 "through February 28, 2027"，按 UTC 日界
 */
var gpt62UltrafastPromoEnd = time.Date(2027, time.March, 1, 0, 0, 0, 0, time.UTC)

/**
 * @brief 限定服务档位只匹配指定模型及其日期快照。
 * @param model 实际上游模型名。
 * @param base 小写基础模型名。
 * @return 其他衍生型号或无效日期返回 false。
 */
func IsOpenAIModelOrSnapshot(model, base string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	if model == base {
		return true
	}
	date, ok := strings.CutPrefix(model, base+"-")
	if !ok {
		return false
	}
	_, err := time.Parse("2006-01-02", date)
	return err == nil
}

// 调用方已通过模型白名单过滤；日期快照沿用对应模型的 Fast 费率。
// https://developers.openai.com/api/docs/pricing （2026-10-08）
func openAIFastModeMultiplier(model string) float64 {
	lowerModel := strings.ToLower(model)
	switch {
	case strings.HasPrefix(lowerModel, "gpt-5.5"):
		return 2.5
	case strings.HasPrefix(lowerModel, "gpt-5-mini"):
		return 1.8
	case strings.HasPrefix(lowerModel, "gpt-4o-2024-05-13"):
		return 1.75
	case strings.HasPrefix(lowerModel, "gpt-4o-mini"):
		return 5.0 / 3.0
	case strings.HasPrefix(lowerModel, "gpt-4o"):
		return 1.7
	case strings.HasPrefix(lowerModel, "gpt-4.1-nano"):
		return 2.0
	case strings.HasPrefix(lowerModel, "gpt-4.1"):
		return 1.75
	default:
		return 2.0
	}
}

// isOpusModel 判断是否为Claude Opus系列模型
// Opus模型缓存定价与Sonnet/Haiku不同：无折扣(100%基础输入价格)
// 参考：https://docs.claude.com/en/docs/about-claude/pricing
func isOpusModel(model string) bool {
	lowerModel := strings.ToLower(model)
	return strings.Contains(lowerModel, "opus")
}

/**
 * @brief 判断模型是否支持 Anthropic fast 模式计费。
 * @param model 模型名称，可带版本或思考等级后缀。
 * @return 已支持的 Opus 系列、Fable 5.2 或 Mythos 5.2 返回 true，其他模型返回 false。
 */
func IsFastModeModel(model string) bool {
	lowerModel := strings.ToLower(model)
	return strings.HasPrefix(lowerModel, "claude-opus-5") ||
		strings.HasPrefix(lowerModel, "claude-opus-4-8") ||
		strings.HasPrefix(lowerModel, "claude-fable-5-2") ||
		strings.HasPrefix(lowerModel, "claude-mythos-5-2")
}

// anthropicFastModeMultiplier 是 fast 模式全部 token 费用相对标准价的倍率。
const anthropicFastModeMultiplier = 2.0

// scaleFastModeCostBreakdown 将输入、输出及缓存读写统一换算为 fast 价格。
func scaleFastModeCostBreakdown(breakdown StandardCostBreakdown) StandardCostBreakdown {
	breakdown = scaleCostBreakdown(breakdown, anthropicFastModeMultiplier)
	breakdown.ServiceTierMultiplier = anthropicFastModeMultiplier
	return breakdown
}

// calculateFastModeCostBreakdown 计算 Anthropic fast mode 费用明细。
// Fast mode 的 input/output 使用全上下文统一定价（无 >200K 加价）。
// 缓存倍率叠加在 fast 价格上，包括显式缓存读价和两种缓存写入时长。
// 参考: https://platform.claude.com/docs/en/build-with-claude/fast-mode#pricing
func calculateFastModeCostBreakdown(model string, inputTokens, outputTokens, cacheReadTokens, cache5mTokens, cache1hTokens int) StandardCostBreakdown {
	if inputTokens < 0 || outputTokens < 0 || cacheReadTokens < 0 || cache5mTokens < 0 || cache1hTokens < 0 {
		return StandardCostBreakdown{}
	}
	pricing, ok := LookupSystemModelPricing(model)
	if !ok {
		return StandardCostBreakdown{}
	}
	breakdown := calculateCostBreakdownDetailed(
		model, &pricing, inputTokens, outputTokens, cacheReadTokens, cache5mTokens, cache1hTokens, 0, 0,
	)
	return scaleFastModeCostBreakdown(breakdown)
}

// getOpenAICacheMultiplier 获取OpenAI模型的缓存价格倍数
// OpenAI缓存定价策略（2025-12官方）：
//   - GPT-5系列: 90%折扣（缓存=$0.125/1M, input=$1.25/1M → 0.1倍）
//   - GPT-4.1/o3/o4系列: 75%折扣（缓存=$0.50/1M, input=$2.00/1M → 0.25倍）
//   - GPT-4o/o1系列: 50%折扣（缓存=$1.25/1M, input=$2.50/1M → 0.5倍）
//
// 参考: https://openai.com/api/pricing/
func getOpenAICacheMultiplier(model string) float64 {
	lowerModel := strings.ToLower(model)

	// GPT-5系列: 90%折扣 (0.1倍)
	if strings.HasPrefix(lowerModel, "gpt-5") {
		return 0.1
	}

	// GPT-4.1系列: 75%折扣 (0.25倍)
	if strings.HasPrefix(lowerModel, "gpt-4.1") {
		return 0.25
	}

	// o3/o4系列（除o3-mini外）: 75%折扣 (0.25倍)
	if strings.HasPrefix(lowerModel, "o3") && !strings.Contains(lowerModel, "mini") {
		return 0.25
	}
	if strings.HasPrefix(lowerModel, "o4") {
		return 0.25
	}

	// codex-mini-latest: 75%折扣 (0.25倍)
	if strings.HasPrefix(lowerModel, "codex-mini") {
		return 0.25
	}

	// GPT-4o系列/o1系列/o3-mini/o1-mini: 50%折扣 (0.5倍)
	// 这是默认值，涵盖:
	//   - gpt-4o, gpt-4o-mini
	//   - o1, o1-mini, o1-pro
	//   - o3-mini
	return 0.5
}
