package util

import (
	"encoding/json"
	"math"
	"testing"
	"time"
)

/**
 * @brief 验证同一个 HTTP 请求的固定费只取一次。
 * @param t 测试上下文。
 */
func TestCalculateIncrementalCostBreakdownChargesFixedCostOnce(t *testing.T) {
	breakdown := CalculateIncrementalCostBreakdownWithPrice("grok-2-image-1212", "", OpenAIRateCardAPI, time.Time{}, nil,
		[]TokenCostUsage{{InputTokens: 100}, {InputTokens: 200, OutputTokens: 50}})
	if breakdown.Total != 0.07 || breakdown.Input.Quantity != 300 || breakdown.Output.Quantity != 50 {
		t.Fatalf("incremental breakdown=%+v, want a single $0.07 fee and aggregate tokens", breakdown)
	}
}

/**
 * @brief 按 Cursor 价目验证不同速度、256K 档位与渠道价格覆盖。
 * @param t 测试上下文。
 */
func TestCalculateCursorCostBreakdown(t *testing.T) {
	usage := TokenCostUsage{InputTokens: 1_000, OutputTokens: 1_000, CacheReadTokens: 1_000}
	for _, tc := range []struct {
		model string
		want  float64
	}{
		{"composer-2.5-slow", 0.0032},
		{"composer-2.5-fast", 0.0185},
		{"grok-4.6", 0.0085},
		{"grok-4.6-fast", 0.017},
		{"grok-4.7@500k-slow", 0.0085},
		{"Grok-4.7@500k-Fast", 0.017},
		{"grok-4.7-fast@500k", 0.017},
	} {
		t.Run(tc.model, func(t *testing.T) {
			got, ok := CalculateCursorCostBreakdown(tc.model, CursorPricingModel(tc.model), nil, []TokenCostUsage{usage})
			if !ok || math.Abs(got.Total-tc.want) > 1e-12 {
				t.Fatalf("Cursor cost=%g, found=%v, want %g", got.Total, ok, tc.want)
			}
		})
	}
	short := TokenCostUsage{InputTokens: 220_000, CacheReadTokens: 36_000, OutputTokens: 1_000}
	long := short
	long.CacheReadTokens++
	got, ok := CalculateCursorCostBreakdown("grok-4.7@500k", "grok-4.7-fast", nil, []TokenCostUsage{short, long})
	want := (220_000*4.0 + 36_000*1.0 + 1_000*12.0 + 220_000*6.0 + 36_001*1.5 + 1_000*18.0) / 1_000_000
	if !ok || math.Abs(got.Total-want) > 1e-12 {
		t.Fatalf("Cursor incremental cost=%g, found=%v, want %g", got.Total, ok, want)
	}
	input, output, cache := 0.4, 1.2, 0.0
	custom := &CustomModelPrice{InputPrice: &input, OutputPrice: &output, CacheReadPrice: &cache}
	got, ok = CalculateCursorCostBreakdown("grok-4.7@500k-fast", "grok-4.7-fast", custom, []TokenCostUsage{usage})
	if !ok || math.Abs(got.Total-0.0016) > 1e-12 || got.CacheRead.Cost != 0 {
		t.Fatalf("Cursor channel override=%+v, found=%v, want $0.0016 with free cache read", got, ok)
	}
	if _, ok := CalculateCursorCostBreakdown("gpt-6-luna", "gpt-6-luna", nil, []TokenCostUsage{usage}); ok {
		t.Fatal("Cursor reference pricing matched a third-party model")
	}
	if err := InstallCustomModelPricing(map[string]ModelPricing{"composer-2.5": {
		InputPrice: 0.70, OutputPrice: 0.80, HasCacheReadPrice: true,
	}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = InstallCustomModelPricing(nil) })
	got, ok = CalculateCursorCostBreakdown("composer-2.5", "composer-2.5-fast", nil, []TokenCostUsage{usage})
	if !ok || math.Abs(got.Total-0.0015) > 1e-12 {
		t.Fatalf("Cursor global override=%+v, found=%v, want $0.0015", got, ok)
	}
}

// ============================================================================
// 成本计算器测试
// ============================================================================

func TestCalculateCost_Sonnet45(t *testing.T) {
	// 场景：Claude Sonnet 4.5正常请求
	// 重要：Claude API的input_tokens不包含缓存，直接就是非缓存部分
	// Input: 12 tokens (非缓存), Output: 73 tokens
	// Cache Read: 17558 tokens, Cache Creation: 278 tokens
	cost := CalculateCostDetailed("claude-sonnet-4-5-20250929", 12, 73, 17558, 278, 0)

	// 预期计算：
	// Input: 12 × $3.00 / 1M = $0.000036
	// Output: 73 × $15.00 / 1M = $0.001095
	// Cache Read: 17558 × ($3.00 × 0.1) / 1M = $0.005267
	// Cache Creation: 278 × ($3.00 × 1.25) / 1M = $0.001043
	// Total: $0.007441
	expected := 0.007441
	if !floatEquals(cost, expected, 0.000001) {
		t.Errorf("Sonnet 4.5成本 = %.6f, 期望 %.6f", cost, expected)
	}
}

func TestCalculateStandardCostBreakdown_ExposesFormulaComponents(t *testing.T) {
	breakdown := CalculateStandardCostBreakdownWithPrice(
		"claude-sonnet-4-5-20250929", "", OpenAIRateCardAPI, time.Time{}, nil,
		12, 73, 17_558, 278, 100, 0, 0,
	)

	tests := []struct {
		name      string
		component CostComponent
		quantity  int
		pricePerM float64
	}{
		{name: "input", component: breakdown.Input, quantity: 12, pricePerM: 3},
		{name: "output", component: breakdown.Output, quantity: 73, pricePerM: 15},
		{name: "cache read", component: breakdown.CacheRead, quantity: 17_558, pricePerM: 0.3},
		{name: "cache write", component: breakdown.CacheWrite, quantity: 378, pricePerM: (278*3.75 + 100*6.0) / 378},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.component.Quantity != tt.quantity {
				t.Fatalf("quantity=%d, want %d", tt.component.Quantity, tt.quantity)
			}
			if !floatEquals(tt.component.PricePerMillion, tt.pricePerM, 1e-12) {
				t.Fatalf("price_per_million=%v, want %v", tt.component.PricePerMillion, tt.pricePerM)
			}
			wantCost := float64(tt.quantity) * tt.pricePerM / 1_000_000
			if !floatEquals(tt.component.Cost, wantCost, 1e-12) {
				t.Fatalf("cost=%v, want %v", tt.component.Cost, wantCost)
			}
		})
	}

	wantTotal := CalculateCostDetailed("claude-sonnet-4-5-20250929", 12, 73, 17_558, 278, 100)
	if !floatEquals(breakdown.Total, wantTotal, 1e-12) {
		t.Fatalf("total=%v, want CalculateCostDetailed=%v", breakdown.Total, wantTotal)
	}
}

func TestCalculateCost_Haiku45(t *testing.T) {
	// 场景：Claude Haiku 4.5轻量请求
	cost := CalculateCostDetailed("claude-haiku-4-5", 100, 50, 0, 0, 0)

	// 预期计算：
	// Input: 100 × $1.00 / 1M = $0.0001
	// Output: 50 × $5.00 / 1M = $0.00025
	// Total: $0.00035
	expected := 0.00035
	if !floatEquals(cost, expected, 0.000001) {
		t.Errorf("Haiku 4.5成本 = %.6f, 期望 %.6f", cost, expected)
	}
}

/**
 * @brief 决策模型仅收输入费用，免费模型仍能查到已知系统价格
 * @param t 测试上下文
 */
func TestCalculateCost_SystemOneInputOnly(t *testing.T) {
	// System One 模型只按输入计费，输出免费。
	for model, expected := range map[string]float64{
		"jev-latest": 0.042, "jev-preview": 0.042, "jev-1.13.0": 0.042, "jev-1.14.0": 0.042,
		"drex-latest": 0.04, "nacedm-latest": 0.04, "drex-max-v2": 0.04, "drex-max-v1.2": 0.04,
		"drex-max-finance": 0.03, "drex-v1.5": 0.04, "drex-v1.1": 0.04,
		"subq-snap-1.3": 0.04, "subq-snap-latest": 0.04, "subq-snap-1.2": 0.04,
		"subq-snap-1.1": 0.04, "subq-snap-preview": 0.04,
		"gemini-decision-1": 0.10, "gemini-decision-1-preview": 0.10,
		"decision-model":   0.042,
		"vllm-sr/d3-ultra": 0, "vllm-sr/d3-turbo": 0, "vllm-sr/d3": 0,
		"vllm-sr/d3-flash": 0, "vllm-sr/vela3-turbo": 0, "vllm-sr/vela3-flash": 0,
	} {
		pricing, found := LookupSystemModelPricing(model)
		if !found || pricing.InputPrice != expected || pricing.OutputPrice != 0 {
			t.Errorf("%s 系统价格 = %+v, found = %t, 期望输入 %.3f、输出免费", model, pricing, found, expected)
		}
		cost := CalculateCostDetailed(model, 1_000_000, 500_000, 0, 0, 0)
		if !floatEquals(cost, expected, 0.0000001) {
			t.Errorf("%s 成本 = %.7f, 期望 %.3f", model, cost, expected)
		}
	}
	if _, found := LookupSystemModelPricing("decision-model-other"); found || HasModelPricing("decision-model-other") {
		t.Error("未定价的阿里云决策模型不应套用正式版价格")
	}
	for _, model := range []string{"subq-snap-1.30", "subq-snap-1.4", "subq-snap-preview-other"} {
		if _, found := LookupSystemModelPricing(model); found || HasModelPricing(model) {
			t.Errorf("未定价的 %s 不应套用 SubQ Snap 1.3 价格", model)
		}
	}
	// Drex 文档示例：106 输入 token × 40 nUSD = $0.00000424
	if cost := CalculateCostDetailed("drex-max-v2", 106, 212, 0, 0, 0); !floatEquals(cost, 0.00000424, 1e-12) {
		t.Errorf("drex 示例成本 = %.10f, 期望 0.00000424", cost)
	}
}

func TestCalculateCost_Haiku55(t *testing.T) {
	for _, model := range []string{"claude-haiku-5-5", "claude-haiku-5-5-latest"} {
		for _, tc := range []struct {
			name                    string
			input, read, five, hour int
			high                    bool
		}{
			{name: "below", input: 99_999},
			{name: "boundary", input: 100_000},
			{name: "above", input: 100_001, high: true},
			{name: "cached_boundary", input: 1_000, read: 60_000, five: 20_000, hour: 19_000},
			{name: "read_crosses", input: 1_000, read: 60_001, five: 20_000, hour: 19_000, high: true},
			{name: "five_crosses", input: 1_000, read: 60_000, five: 20_001, hour: 19_000, high: true},
			{name: "hour_crosses", input: 1_000, read: 60_000, five: 20_000, hour: 19_001, high: true},
		} {
			t.Run(model+"/"+tc.name, func(t *testing.T) {
				input, output, read, five, hour := 0.10, 0.50, 0.01, 0.125, 0.20
				if tc.high {
					input, output, read, five, hour = 0.50, 2.50, 0.05, 0.625, 1.00
				}
				// 输出不参与阈值；缓存读和两种时长的缓存写均参与。
				got := CalculateStandardCostBreakdownWithPrice(model, "", OpenAIRateCardAPI, time.Time{}, nil, tc.input, 2_000, tc.read, tc.five, tc.hour, 0, 0)
				wantInput := float64(tc.input) * input / 1_000_000
				wantOutput := 2_000 * output / 1_000_000
				wantRead := float64(tc.read) * read / 1_000_000
				wantWrite := (float64(tc.five)*five + float64(tc.hour)*hour) / 1_000_000
				if !floatEquals(got.Input.Cost, wantInput, 1e-12) ||
					!floatEquals(got.Output.Cost, wantOutput, 1e-12) ||
					!floatEquals(got.CacheRead.Cost, wantRead, 1e-12) ||
					!floatEquals(got.CacheWrite.Cost, wantWrite, 1e-12) ||
					!floatEquals(got.Total, wantInput+wantOutput+wantRead+wantWrite, 1e-12) {
					t.Fatalf("Haiku 5.5 breakdown = %+v, want input/output/read/write = %v/%v/%v/%v", got, wantInput, wantOutput, wantRead, wantWrite)
				}
			})
		}
	}
}

func TestCalculateCost_Fable51(t *testing.T) {
	breakdown := CalculateStandardCostBreakdownWithPrice(
		"claude-fable-5-1", "", OpenAIRateCardAPI, time.Time{}, nil,
		1_000, 2_000, 4_000, 500, 250, 0, 0,
	)
	for _, test := range []struct {
		name      string
		component CostComponent
		pricePerM float64
	}{
		{name: "input", component: breakdown.Input, pricePerM: 10.00},
		{name: "output", component: breakdown.Output, pricePerM: 50.00},
		{name: "cache read", component: breakdown.CacheRead, pricePerM: 0.25},
		{name: "cache write", component: breakdown.CacheWrite, pricePerM: 15.00},
	} {
		t.Run(test.name, func(t *testing.T) {
			if !floatEquals(test.component.PricePerMillion, test.pricePerM, 1e-12) {
				t.Fatalf("price_per_million=%v, want %v", test.component.PricePerMillion, test.pricePerM)
			}
		})
	}
	if !floatEquals(breakdown.Total, 0.12225, 1e-12) {
		t.Fatalf("total=%v, want 0.12225", breakdown.Total)
	}
}

/**
 * @brief 验证 Fable/Mythos 5.2 标准及 fast 价格，包括长上下文和两种缓存写入时长。
 * @param t 测试上下文。
 */
func TestCalculateCost_FableMythos52(t *testing.T) {
	for _, name := range []string{
		"claude-fable-5-2", "claude-fable-5-2-high",
		"claude-mythos-5-2", "claude-mythos-5-2-high", "claude-mythos-5-2-20261109",
	} {
		for _, tier := range []string{"", "fast"} {
			t.Run(name+"/"+tier, func(t *testing.T) {
				multiplier := 1.0
				if tier == "fast" {
					multiplier = 2
				}
				got := CalculateStandardCostBreakdownWithPrice(name, tier, OpenAIRateCardAPI, time.Time{}, nil, 250_000, 2_000, 4_000, 500, 250, 0, 0)
				for _, component := range []struct {
					got  float64
					want float64
				}{
					{got.Input.Cost, 2}, {got.Output.Cost, 0.08},
					{got.CacheRead.Cost, 0.0008}, {got.CacheWrite.Cost, 0.009},
					{got.Total, 2.0898},
				} {
					if !floatEquals(component.got, component.want*multiplier, 1e-12) {
						t.Fatalf("cost=%v, want %v; breakdown=%+v", component.got, component.want*multiplier, got)
					}
				}
			})
		}
	}
}

func TestCalculateCost_Opus55(t *testing.T) {
	for _, test := range []struct {
		name                  string
		serviceTier           string
		wantInputPrice        float64
		wantOutputPrice       float64
		wantCacheReadPrice    float64
		wantCacheWritePrice   float64
		wantServiceMultiplier float64
	}{
		{name: "standard", wantInputPrice: 4, wantOutputPrice: 20, wantCacheReadPrice: 0.2, wantCacheWritePrice: 5},
		{name: "fast", serviceTier: "fast", wantInputPrice: 8, wantOutputPrice: 40, wantCacheReadPrice: 0.4, wantCacheWritePrice: 10, wantServiceMultiplier: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			breakdown := CalculateStandardCostBreakdownWithPrice("claude-opus-5-5", test.serviceTier, OpenAIRateCardAPI, time.Time{}, nil, 1_000, 1_000, 1_000, 1_000, 0, 0, 0)
			if breakdown.Input.PricePerMillion != test.wantInputPrice ||
				breakdown.Output.PricePerMillion != test.wantOutputPrice ||
				breakdown.CacheRead.PricePerMillion != test.wantCacheReadPrice ||
				breakdown.CacheWrite.PricePerMillion != test.wantCacheWritePrice ||
				breakdown.ServiceTierMultiplier != test.wantServiceMultiplier {
				t.Fatalf("breakdown=%#v", breakdown)
			}
		})
	}
}

func TestCalculateCost_Sonnet5Pricing(t *testing.T) {
	for _, test := range []struct {
		model          string
		cacheReadPrice float64
	}{
		{model: "claude-sonnet-5-5", cacheReadPrice: 0.1},
		{model: "claude-sonnet-5-5-20260928", cacheReadPrice: 0.1},
		{model: "claude-sonnet-5", cacheReadPrice: 0.2},
		{model: "claude-sonnet-5-20260827", cacheReadPrice: 0.2},
	} {
		t.Run(test.model, func(t *testing.T) {
			breakdown := CalculateStandardCostBreakdownWithPrice(test.model, "", OpenAIRateCardAPI, time.Time{}, nil, 1_000, 1_000, 1_000, 1_000, 0, 0, 0)
			if breakdown.Input.PricePerMillion != 2 ||
				breakdown.Output.PricePerMillion != 10 ||
				breakdown.CacheRead.PricePerMillion != test.cacheReadPrice ||
				breakdown.CacheWrite.PricePerMillion != 2.5 {
				t.Fatalf("breakdown=%#v", breakdown)
			}
			// 超过 200K 的完整 prompt 仍使用标准价，包含 5 分钟和 1 小时缓存写入。
			cost := CalculateCostDetailed(test.model, 250_000, 1_000, 100_000, 1_000, 1_000)
			want := 0.5 + 0.01 + test.cacheReadPrice*0.1 + 0.0025 + 0.004
			if !floatEquals(cost, want, 1e-12) {
				t.Fatalf("cost=%v, want %v", cost, want)
			}
		})
	}
}

func TestCalculateCost_Opus41(t *testing.T) {
	// 场景：Claude Opus 4.1高端请求
	cost := CalculateCostDetailed("claude-opus-4-1-20250805", 1000, 2000, 0, 0, 0)

	// 预期计算：
	// Input: 1000 × $15.00 / 1M = $0.015
	// Output: 2000 × $75.00 / 1M = $0.150
	// Total: $0.165
	expected := 0.165
	if !floatEquals(cost, expected, 0.000001) {
		t.Errorf("Opus 4.1成本 = %.6f, 期望 %.6f", cost, expected)
	}
}

func TestCalculateCost_Opus46(t *testing.T) {
	// 场景：Claude Opus 4.6 标准上下文（<=200k）
	cost := CalculateCostDetailed("claude-opus-4-6", 1000, 2000, 0, 0, 0)

	// 预期计算：
	// Input: 1000 × $5.00 / 1M = $0.005
	// Output: 2000 × $25.00 / 1M = $0.050
	// Total: $0.055
	expected := 0.055
	if !floatEquals(cost, expected, 0.000001) {
		t.Errorf("Opus 4.6 标准上下文成本 = %.6f, 期望 %.6f", cost, expected)
	}
}

func TestCalculateCost_Opus46HighContext(t *testing.T) {
	// 场景：Claude Opus 4.6 长上下文（>200k）+ 缓存
	// Opus 4.6 全1M窗口统一价格，无分段定价
	cost := CalculateCostDetailed("claude-opus-4-6", 250000, 2000, 10000, 10000, 0)

	// 预期计算（统一价格 $5/$25）：
	// Input: 250000 × $5.00 / 1M = $1.250000
	// Output: 2000 × $25.00 / 1M = $0.050000
	// Cache Read: 10000 × ($5.00 × 0.1) / 1M = $0.005000
	// Cache Creation(5m): 10000 × ($5.00 × 1.25) / 1M = $0.062500
	// Total: $1.367500
	expected := 1.3675
	if !floatEquals(cost, expected, 0.000001) {
		t.Errorf("Opus 4.6 长上下文成本 = %.6f, 期望 %.6f", cost, expected)
	}
}

func TestCalculateCost_CacheOnly(t *testing.T) {
	// 场景：纯缓存读取（cache hit）
	cost := CalculateCostDetailed("claude-sonnet-4-5", 0, 100, 10000, 0, 0)

	// 预期计算：
	// Input: 0
	// Output: 100 × $15.00 / 1M = $0.0015
	// Cache Read: 10000 × ($3.00 × 0.1) / 1M = $0.003
	// Total: $0.0045
	expected := 0.0045
	if !floatEquals(cost, expected, 0.000001) {
		t.Errorf("缓存读取成本 = %.6f, 期望 %.6f", cost, expected)
	}
}

func TestCalculateCost_LegacyModel(t *testing.T) {
	// 测试遗留模型（Claude 3.0系列）
	testCases := []struct {
		model    string
		expected float64
	}{
		{"claude-3-opus-20240229", 0.165},    // 1000×$15/1M + 2000×$75/1M = 0.015 + 0.15
		{"claude-3-sonnet-20240229", 0.033},  // 1000×$3/1M + 2000×$15/1M = 0.003 + 0.03
		{"claude-3-haiku-20240307", 0.00275}, // 1000×$0.25/1M + 2000×$1.25/1M = 0.00025 + 0.0025
	}

	for _, tc := range testCases {
		cost := CalculateCostDetailed(tc.model, 1000, 2000, 0, 0, 0)
		if !floatEquals(cost, tc.expected, 0.000001) {
			t.Errorf("%s成本 = %.6f, 期望 %.6f", tc.model, cost, tc.expected)
		}
	}
}

func TestCalculateCost_ModelAlias(t *testing.T) {
	// 测试模型别名
	testCases := []string{
		"claude-sonnet-4-5",
		"claude-haiku-4-5",
		"claude-opus-4-6",
		"claude-opus-4-1",
		"claude-3-5-sonnet-latest",
		"claude-3-opus-latest",
	}

	for _, model := range testCases {
		cost := CalculateCostDetailed(model, 1000, 1000, 0, 0, 0)
		if cost == 0.0 {
			t.Errorf("模型别名 %s 未识别", model)
		}
	}
}

func TestCalculateCost_CerebrasModelIDs(t *testing.T) {
	testCases := []struct {
		model    string
		expected float64
	}{
		{"zai-glm-4.7", 0.005},
		{"gemma-4-31b", 0.00248},
		{"cerebras-gpt-oss-120b", 0.00110},
	}

	for _, tc := range testCases {
		cost := CalculateCostDetailed(tc.model, 1000, 1000, 0, 0, 0)
		if !floatEquals(cost, tc.expected, 0.000001) {
			t.Errorf("%s成本 = %.6f, 期望 %.6f", tc.model, cost, tc.expected)
		}
	}
}

// Ollama/OpenRouter 上游常用 gpt-oss:120b 写法；渠道「重定向目标」会落到此 ID。
// 定价表 canonical 为 gpt-oss-120b，冒号变体必须能命中，否则 cost=0 且触发定价缺失告警。
func TestCalculateCost_GPTOSSColonAlias(t *testing.T) {
	base := CalculateCostDetailed("gpt-oss-120b", 156, 131, 0, 0, 0)
	if base <= 0 {
		t.Fatalf("canonical gpt-oss-120b 应有定价, got %v", base)
	}
	for _, model := range []string{"GPT-OSS:120b", "gpt-oss:20b"} {
		cost := CalculateCostDetailed(model, 156, 131, 0, 0, 0)
		if cost <= 0 {
			t.Errorf("%s 应继承连字符定价, got %v", model, cost)
		}
	}
	// 120b 冒号变体与 canonical 同价
	got := CalculateCostDetailed("gpt-oss:120b", 156, 131, 0, 0, 0)
	if got <= 0 || !floatEquals(got, base, 1e-12) {
		t.Fatalf("gpt-oss:120b cost=%v want positive and same as gpt-oss-120b %v", got, base)
	}
	// 精确条目 gpt-oss-120b:exacto 不得被冒号归一化破坏
	exacto := CalculateCostDetailed("gpt-oss-120b:exacto", 1000, 1000, 0, 0, 0)
	canonical := CalculateCostDetailed("gpt-oss-120b", 1000, 1000, 0, 0, 0)
	if floatEquals(exacto, canonical, 1e-12) {
		t.Fatalf("gpt-oss-120b:exacto 应保留独立定价, got same as canonical %v", exacto)
	}
	if exacto <= 0 {
		t.Fatalf("gpt-oss-120b:exacto 应有定价, got %v", exacto)
	}
}

func TestResolveBillingModel_FallsBackToRequestWhenActualUnpriced(t *testing.T) {
	// 上游 ID 无定价、客户端请求名有定价时，按第一列（请求模型）计费
	got := ResolveBillingModel("upstream-local-tag-xyz", "gpt-oss-120b")
	if got != "gpt-oss-120b" {
		t.Fatalf("ResolveBillingModel = %q, want gpt-oss-120b", got)
	}
	// 上游有定价时优先上游（重定向可能换价）
	got = ResolveBillingModel("gpt-oss-120b", "claude-sonnet-4-5")
	if got != "gpt-oss-120b" {
		t.Fatalf("priced actual should win, got %q", got)
	}
	// 仅 actual
	got = ResolveBillingModel("gpt-oss-120b", "")
	if got != "gpt-oss-120b" {
		t.Fatalf("got %q", got)
	}
	// actual 空则 request
	got = ResolveBillingModel("", "gpt-oss-120b")
	if got != "gpt-oss-120b" {
		t.Fatalf("got %q", got)
	}
}

// 渠道「模型配置」常见短名 + Ollama 冒号重定向目标，必须与 canonical 定价一致。
// 截图场景：第一列请求名 / 第二列 redirect_model 都会被拿去计费。
func TestCalculateCost_ChannelRedirectModelAliases(t *testing.T) {
	const in, out = 1000, 1000
	cases := []struct {
		name      string
		variants  []string
		canonical string
	}{
		{
			name:      "qwen3-vl-235b",
			variants:  []string{"qwen3-vl-235b", "qwen3-vl:235b"},
			canonical: "qwen3-vl-235b-a22b-instruct",
		},
		{
			name:      "qwen3-coder-480b",
			variants:  []string{"qwen3-coder-480b", "qwen3-coder:480b"},
			canonical: "qwen3-coder-480b-a35b-instruct",
		},
		{
			name:      "qwen3-vl-235b-instruct",
			variants:  []string{"qwen3-vl-235b-instruct", "qwen3-vl:235b-instruct"},
			canonical: "qwen3-vl-235b-a22b-instruct",
		},
		{
			name:      "qwen3-coder-next",
			variants:  []string{"qwen3-coder-next", "qwen3-coder:next"},
			canonical: "qwen3-coder-next",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := CalculateCostDetailed(tc.canonical, in, out, 0, 0, 0)
			if want <= 0 {
				t.Fatalf("canonical %s 应有定价, got %v", tc.canonical, want)
			}
			for _, model := range tc.variants {
				got := CalculateCostDetailed(model, in, out, 0, 0, 0)
				if !floatEquals(got, want, 1e-12) {
					t.Errorf("%s cost=%v want %v (canonical %s)", model, got, want, tc.canonical)
				}
			}
		})
	}
}

func TestCalculateCost_UnknownModel(t *testing.T) {
	// 未知模型应返回0
	cost := CalculateCostDetailed("unknown-model-xyz", 1000, 1000, 0, 0, 0)
	if cost != 0.0 {
		t.Errorf("未知模型应返回0，实际 = %.6f", cost)
	}
}

func TestCalculateCost_FuzzyMatch(t *testing.T) {
	// 测试模糊匹配
	testCases := []struct {
		model       string
		shouldMatch bool
	}{
		{"claude-3-opus-extended", true},
		{"claude-3-sonnet-custom", true},
		{"claude-sonnet-4-5-custom", true},
		{"claude-opus-4-6-custom", true},
		{"gpt-4-turbo", true},          // 现在支持OpenAI模型
		{"gpt-4o-2024-12-01", true},    // 模糊匹配到gpt-4o
		{"gpt-5.1-codex-custom", true}, // 模糊匹配到gpt-5.1-codex
		{"unknown-model", false},
	}

	for _, tc := range testCases {
		cost := CalculateCostDetailed(tc.model, 1000, 1000, 0, 0, 0)
		matched := cost > 0
		if matched != tc.shouldMatch {
			t.Errorf("模糊匹配 %s: 期望%v，实际%v", tc.model, tc.shouldMatch, matched)
		}
	}
}

func TestCalculateCost_ZeroTokens(t *testing.T) {
	// 全0 tokens应返回0
	cost := CalculateCostDetailed("claude-sonnet-4-5", 0, 0, 0, 0, 0)
	if cost != 0.0 {
		t.Errorf("全0 tokens成本应为0，实际 = %.6f", cost)
	}
}

/**
 * @brief 验证 GPT-6 Chat Thinking 使用确认的内部参考价且不增加长上下文费用
 * @param t 测试上下文
 */
func TestCalculateCost_GPT6ChatThinkingReferencePricing(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		input, output, cache int
		want                 float64
	}{
		{name: "input", input: 1000, want: 0.004},
		{name: "output", output: 1000, want: 0.020},
		{name: "cached input", cache: 1000, want: 0.0004},
		{name: "272K boundary", input: 272000, output: 1000, want: 1.108},
		{name: "above 272K", input: 272001, output: 1000, want: 1.108004},
		{name: "cache crosses 272K", input: 100000, output: 1000, cache: 200000, want: 0.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := CalculateCostDetailed("gpt-6-chat-thinking", tc.input, tc.output, tc.cache, 0, 0)
			if !floatEquals(got, tc.want, 0.000000001) {
				t.Fatalf("cost = %.9f, want %.9f", got, tc.want)
			}
		})
	}
}

func TestCalculateCost_OpenAIModels(t *testing.T) {
	// 测试OpenAI模型费用计算
	// [INFO] 重构后：inputTokens应为归一化后的可计费token（已由解析层扣除缓存）
	testCases := []struct {
		model        string
		inputTokens  int // 归一化后的可计费输入token
		outputTokens int
		cacheRead    int
		expectedCost float64
	}{
		// OpenAI GPT 系列（Standard 层级 - 官方定价）
		// inputTokens已归一化: 原始10309-缓存6016=4293
		// 2025-12更新: OpenAI缓存改为90%折扣（0.1倍，不是50%折扣）
		{"gpt-6.3-astra", 1000, 1000, 1000, 0.0484},
		{"gpt-6-astra", 1000, 1000, 0, 0.06},                // $10.00/1M input, $50.00/1M output
		{"gpt-6-astra", 1000, 1000, 1000, 0.061},            // 缓存读取 $1.00/1M
		{"gpt-6.2-astra", 1000, 1000, 1000, 0.0484},         // $8.00/1M input, $40.00/1M output, 缓存读取 $0.40/1M
		{"gpt-6.2-sol", 1000, 1000, 1000, 0.0121},           // 与 gpt-6.1-sol 同价
		{"gpt-6.1-sol", 1000, 1000, 0, 0.012},               // $2.00/1M input, $10.00/1M output
		{"gpt-6.1-sol", 1000, 1000, 1000, 0.0121},           // 缓存读取 $0.10/1M
		{"gpt-6.1-terra", 1000, 1000, 0, 0.006},             // $1.00/1M input, $5.00/1M output
		{"gpt-6.1-terra", 1000, 1000, 1000, 0.00605},        // 缓存读取 $0.05/1M
		{"gpt-6-sol", 1000, 1000, 0, 0.012},                 // $2.00/1M input, $10.00/1M output
		{"gpt-6-sol", 1000, 1000, 1000, 0.0122},             // 缓存读取 $0.20/1M
		{"gpt-6-luna", 1000, 1000, 0, 0.0006},               // $0.10/1M input, $0.50/1M output
		{"gpt-6-luna", 1000, 1000, 1000, 0.00061},           // 缓存读取 $0.01/1M
		{"gpt-5.6", 1000, 1000, 0, 0.024},                   // GPT-5.6裸模型名按Sol价格兜底
		{"gpt-5.6-sol", 1000, 1000, 0, 0.024},               // $4.00/1M input, $20/1M output
		{"gpt-5.6-terra", 1000, 1000, 0, 0.014},             // $2.00/1M input, $12/1M output
		{"gpt-5.6-terra", 1000, 1000, 1000, 0.0142},         // 缓存读取 $0.20/1M
		{"gpt-5.6-luna", 1000, 1000, 0, 0.0014},             // $0.20/1M input, $1.20/1M output
		{"gpt-5.6-luna", 1000, 1000, 1000, 0.00142},         // 缓存读取 $0.02/1M
		{"gpt-5.6-sol-2026-06-26", 1000, 1000, 0, 0.024},    // 模糊匹配到gpt-5.6-sol
		{"gpt-5.6-sol", 1000, 1000, 1000, 0.0244},           // 缓存读取90%折扣：1000×($4×0.1)/1M
		{"gpt-5.5", 1000, 1000, 0, 0.035},                   // $5.00/1M input, $30/1M output (<=272K); 2× gpt-5.4
		{"gpt-5.5", 300000, 1000, 0, 3.045},                 // $10.00/1M input, $45/1M output (>272K); 2× gpt-5.4
		{"gpt-5.4", 1000, 1000, 0, 0.0175},                  // $2.50/1M input, $15/1M output (<=272K)
		{"gpt-5.4", 300000, 1000, 0, 1.5225},                // $5.00/1M input, $22.50/1M output (>272K)
		{"gpt-5.4-pro", 1000, 1000, 0, 0.21},                // $30/1M input, $180/1M output (<=272K)
		{"gpt-5.4-pro", 300000, 1000, 0, 18.27},             // $60/1M input, $270/1M output (>272K)
		{"gpt-5.4-custom", 1000, 1000, 0, 0.0175},           // 模糊匹配到gpt-5.4
		{"gpt-5.4-mini", 1000, 1000, 0, 0.00525},            // $0.75/1M input, $4.50/1M output
		{"gpt-5.4-nano", 1000, 1000, 0, 0.00145},            // $0.20/1M input, $1.25/1M output
		{"gpt-5.4-mini-2026-03-18", 1000, 1000, 0, 0.00525}, // 模糊匹配到gpt-5.4-mini
		{"gpt-5.3-codex-spark", 4293, 17, 6016, 0.00880355}, // 4293×1.75/1M + 17×14/1M + 6016×(1.75×0.1)/1M
		{"gpt-5.3-codex", 4293, 17, 6016, 0.00880355},       // 4293×1.75/1M + 17×14/1M + 6016×(1.75×0.1)/1M
		{"gpt-5.3", 1000, 1000, 0, 0.01575},                 // $1.75/1M input, $14/1M output
		{"gpt-5.1-codex", 4293, 17, 6016, 0.006288},         // 4293×1.25/1M + 17×10/1M + 6016×(1.25×0.1)/1M
		{"gpt-5", 1000, 1000, 0, 0.01125},                   // $1.25/1M input, $10/1M output
		{"gpt-5-mini", 10000, 5000, 0, 0.0125},              // $0.25/1M input, $2/1M output
		{"gpt-5-nano", 100000, 50000, 0, 0.025},             // $0.05/1M input, $0.4/1M output
		{"gpt-5-pro", 1000, 1000, 0, 0.135},                 // $15/1M input, $120/1M output

		{"gpt-5.5-pro", 1000, 1000, 0, 0.21},
		{"gpt-5.5-pro", 272_001, 1000, 0, 16.59006},
		{"gpt-5.6-cyber", 300_000, 1000, 1000, 3.82625},
		{"gpt-5.5-cyber", 300_000, 1000, 1000, 3.82625},
		{"gpt-3.5-turbo-1106", 1_000_000, 1_000_000, 0, 3.00},

		// GPT-4.1 系列（新）
		{"gpt-4.1", 1000, 1000, 0, 0.01},         // $2.00/1M input, $8/1M output
		{"gpt-4.1-mini", 10000, 5000, 0, 0.012},  // $0.40/1M input, $1.60/1M output
		{"gpt-4.1-nano", 100000, 50000, 0, 0.03}, // $0.10/1M input, $0.40/1M output

		// GPT-4o 系列
		{"gpt-4o", 1000, 1000, 0, 0.0125},       // $2.50/1M input, $10/1M output
		{"gpt-4o-mini", 10000, 5000, 0, 0.0045}, // $0.15/1M input, $0.60/1M output

		// o系列（推理模型）
		{"o1", 1000, 1000, 0, 0.075},       // $15/1M input, $60/1M output
		{"o1-mini", 10000, 5000, 0, 0.033}, // $1.10/1M input, $4.40/1M output
		{"o3", 1000, 1000, 0, 0.01},        // $2.00/1M input, $8/1M output
		{"o3-mini", 10000, 5000, 0, 0.033}, // $1.10/1M input, $4.40/1M output

		// Legacy模型
		{"gpt-4-turbo", 1000, 1000, 0, 0.04},      // $10/1M input, $30/1M output
		{"gpt-3.5-turbo", 10000, 5000, 0, 0.0125}, // $0.50/1M input, $1.50/1M output
		{"chatgpt-4o-latest", 1_000_000, 1_000_000, 0, 20.00},
		{"gpt-4o-2024-05-13", 1_000_000, 1_000_000, 0, 20.00},

		// 缓存输入已在解析层扣除，单独验证各模型的缓存价格与零未缓存输入。
		{"gpt-4o", 0, 1_000_000, 1_000_000, 11.25},
		{"gpt-4o", 0, 100_000, 800_000, 2.00},
		{"gpt-5", 0, 1_000_000, 1_000_000, 10.125},
		{"gpt-5.1-codex-max", 997, 619, 51_200, 0.01383625},
		{"gpt-4.1", 0, 1_000_000, 1_000_000, 8.50},
		{"o3", 0, 1_000_000, 1_000_000, 8.50},
	}

	for _, tc := range testCases {
		cost := CalculateCostDetailed(tc.model, tc.inputTokens, tc.outputTokens, tc.cacheRead, 0, 0)
		if !floatEquals(cost, tc.expectedCost, 0.000001) {
			t.Errorf("%s: 成本 = %.6f, 期望 %.6f", tc.model, cost, tc.expectedCost)
		}
	}
}

// 多模态模型这里只校验目录中的文本 token 费率。
func TestCalculateCostOpenAIMultimodalTextPrices(t *testing.T) {
	for _, test := range []struct {
		model                string
		input, output, cache float64
	}{
		{"gpt-realtime", 4, 16, 0.4},
		{"gpt-realtime-mini", 0.6, 2.4, 0.06},
		{"gpt-realtime-1.5", 4, 16, 0.4},
		{"gpt-realtime-2", 4, 24, 0.4},
		{"gpt-realtime-2.1", 4, 24, 0.4},
		{"gpt-realtime-2.1-mini", 0.6, 2.4, 0.06},
		{"gpt-image-1.5", 5, 10, 1.25},
		{"chatgpt-image-latest", 5, 10, 1.25},
		{"gpt-image-1", 5, 0, 1.25},
		{"gpt-image-1-mini", 2, 0, 0.2},
	} {
		t.Run(test.model, func(t *testing.T) {
			got := CalculateCostDetailed(test.model, 1000, 1000, 1000, 0, 0)
			want := (test.input + test.output + test.cache) / 1000
			if !floatEquals(got, want, 1e-12) {
				t.Fatalf("cost=%v, want %v", got, want)
			}
		})
	}
}

// GPT-5.6/GPT-6 等长上下文模型的分段计费：>272K 整段改用高价。
// 这些模型用 InputPriceHigh/OutputPriceHigh 表达（而非 TokenPricingTiers），
// 以便自定义价格能整份替换；本测试断言的是分段行为本身，与表达方式无关。
func TestCalculateCost_OpenAIContextTieredPricing(t *testing.T) {
	RestoreEmbeddedModelCatalog()
	t.Cleanup(RestoreEmbeddedModelCatalog)

	testCases := []struct {
		name         string
		model        string
		inputTokens  int
		outputTokens int
		cacheRead    int
		cacheWrite   int
		expected     float64
	}{
		{name: "astra boundary", model: "gpt-6-astra", inputTokens: 272_000, outputTokens: 1_000, expected: 2.77},
		{name: "astra above boundary", model: "gpt-6-astra", inputTokens: 272_001, outputTokens: 1_000, expected: 5.51502},
		{name: "astra cache crosses boundary", model: "gpt-6-astra", inputTokens: 100_000, outputTokens: 1_000, cacheRead: 200_000, expected: 2.475},
		{name: "sol boundary", model: "gpt-5.6-sol", inputTokens: 272_000, outputTokens: 1_000, expected: 1.108},
		{name: "sol above boundary", model: "gpt-5.6", inputTokens: 272_001, outputTokens: 1_000, expected: 2.206008},
		{name: "bare name boundary", model: "gpt-5.6", inputTokens: 272_000, outputTokens: 1_000, expected: 1.108},
		{name: "gpt-6.2 astra above boundary", model: "gpt-6.2-astra", inputTokens: 272_001, outputTokens: 1_000, expected: 4.412016},
		{name: "gpt-6.3 astra cache crosses boundary", model: "gpt-6.3-astra", inputTokens: 100_000, outputTokens: 1_000, cacheRead: 200_000, cacheWrite: 1_000, expected: 1.84},
		{name: "astra base row", model: "gpt-6-astra", inputTokens: 1000, outputTokens: 1000, expected: 0.06},
		{name: "gpt-6 sol boundary", model: "gpt-6-sol", inputTokens: 272_000, outputTokens: 1_000, expected: 0.554},
		{name: "gpt-6 sol above boundary", model: "gpt-6-sol", inputTokens: 272_001, outputTokens: 1_000, expected: 1.103004},
		{name: "gpt-6.1 terra boundary", model: "gpt-6.1-terra", inputTokens: 272_000, outputTokens: 1_000, expected: 0.277},
		{name: "gpt-6.1 terra above boundary", model: "gpt-6.1-terra", inputTokens: 272_001, outputTokens: 1_000, expected: 0.551502},
		{name: "gpt-6.1 terra cache crosses boundary and write uses high tier", model: "gpt-6.1-terra", inputTokens: 100_000, cacheRead: 200_000, cacheWrite: 1_000, expected: 0.2225},
		{name: "gpt-6 luna boundary", model: "gpt-6-luna", inputTokens: 272_000, outputTokens: 1_000, expected: 0.0277},
		{name: "gpt-6 luna above boundary", model: "gpt-6-luna", inputTokens: 272_001, outputTokens: 1_000, expected: 0.0551502},
		{name: "terra boundary", model: "gpt-5.6-terra", inputTokens: 272_000, outputTokens: 1_000, expected: 0.556},
		{name: "terra above boundary", model: "gpt-5.6-terra", inputTokens: 272_001, outputTokens: 1_000, expected: 1.106004},
		{name: "luna boundary", model: "gpt-5.6-luna", inputTokens: 272_000, outputTokens: 1_000, expected: 0.0556},
		{name: "luna above boundary", model: "gpt-5.6-luna", inputTokens: 272_001, outputTokens: 1_000, expected: 0.1106004},
		{name: "sol cache crosses boundary", model: "gpt-5.6-sol", inputTokens: 100_000, outputTokens: 1_000, cacheRead: 200_000, expected: 0.99},
		{name: "terra cache crosses boundary", model: "gpt-5.6-terra", inputTokens: 100_000, outputTokens: 1_000, cacheRead: 200_000, expected: 0.498},
		{name: "luna cache crosses boundary and write uses high tier", model: "gpt-5.6-luna", inputTokens: 100_000, cacheRead: 200_000, cacheWrite: 1_000, expected: 0.0485},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cost := CalculateCostDetailed(tc.model, tc.inputTokens, tc.outputTokens, tc.cacheRead, tc.cacheWrite, 0)
			if !floatEquals(cost, tc.expected, 0.000001) {
				t.Fatalf("cost = %.6f, expected %.6f", cost, tc.expected)
			}
		})
	}
}

func TestCalculateCostGPT54And55CachedInputTierBoundary(t *testing.T) {
	for _, model := range []string{"gpt-5.4", "gpt-5.4-2026-03-05", "gpt-5.5"} {
		t.Run(model, func(t *testing.T) {
			inputPrice, outputPrice, cachePrice := 2.5, 15.0, 0.25
			if model == "gpt-5.5" {
				inputPrice, outputPrice, cachePrice = 5, 30, 0.5
			}
			for _, cached := range []int{172_000, 172_001} {
				in, out, cache := inputPrice, outputPrice, cachePrice
				if cached == 172_001 {
					in, out, cache = in*2, out*1.5, cache*2
				}
				got := CalculateCostDetailed(model, 100_000, 1000, cached, 0, 0)
				want := (100_000*in + 1000*out + float64(cached)*cache) / 1e6
				if !floatEquals(got, want, 1e-12) {
					t.Fatalf("cached=%d cost=%v, want %v", cached, got, want)
				}
			}
		})
	}
}

func TestCalculateCostOpenAIFastPrices(t *testing.T) {
	for _, test := range []struct {
		model                string
		input, output, cache float64
	}{
		{"gpt-6-astra", 20, 100, 2},
		{"gpt-5.6-sol", 8, 40, 0.8},
		{"gpt-5.6-terra", 4, 24, 0.4},
		{"gpt-5.6-luna", 0.4, 2.4, 0.04},
		{"gpt-5-mini", 0.45, 3.6, 0.045},
		{"gpt-4.1", 3.5, 14, 0.875},
		{"gpt-4.1-mini", 0.7, 2.8, 0.175},
		{"gpt-4.1-nano", 0.2, 0.8, 0.05},
		{"gpt-4o", 4.25, 17, 2.125},
		{"gpt-4o-mini", 0.25, 1, 0.125},
	} {
		t.Run(test.model, func(t *testing.T) {
			for _, tier := range []string{"fast", "priority", "auto"} {
				got := CalculateStandardCostBreakdownWithPrice(test.model, tier, OpenAIRateCardAPI, time.Time{}, nil, 1000, 1000, 1000, 0, 0, 0, 0)
				want := (test.input + test.output + test.cache) / 1000
				if !floatEquals(got.Total, want, 1e-12) || !floatEquals(got.CacheRead.PricePerMillion, test.cache, 1e-12) {
					t.Fatalf("tier=%s breakdown=%+v, want total %v", tier, got, want)
				}
			}
		})
	}
}

func TestCalculateCost_GPT56CacheWrite(t *testing.T) {
	cost := CalculateCostDetailed("gpt-5.6-luna", 0, 0, 0, 1000, 0)
	expected := 1000 * 0.20 * cacheWrite5mMultiplier / 1_000_000
	if !floatEquals(cost, expected, 0.000001) {
		t.Errorf("gpt-5.6-luna 缓存写入成本 = %.6f, 期望 %.6f", cost, expected)
	}
}

func TestCalculateCostGPT6CacheWrite(t *testing.T) {
	tests := []struct {
		model      string
		inputPrice float64
	}{
		{model: "gpt-6-sol", inputPrice: 2.00},
		{model: "gpt-6-luna", inputPrice: 0.10},
	}
	for _, tc := range tests {
		t.Run(tc.model, func(t *testing.T) {
			got := CalculateCostDetailed(tc.model, 0, 0, 0, 1000, 0)
			want := 1000 * tc.inputPrice * cacheWrite5mMultiplier / 1_000_000
			if !floatEquals(got, want, 0.000001) {
				t.Errorf("%s 缓存写入成本 = %.9f, 期望 %.9f", tc.model, got, want)
			}
		})
	}
}

func TestOpenAIServiceTierMultiplier(t *testing.T) {
	// gpt-5 standard: input $1.25/1M, output $10/1M → 1000 tokens each = $0.01125
	baseCost := CalculateCostDetailed("gpt-5", 1000, 1000, 0, 0, 0)

	// 白名单内模型 + 不同 tier
	testCases := []struct {
		model      string
		tier       string
		multiplier float64
	}{
		{"gpt-6-astra", "fast", 2.0},
		{"gpt-6.3-astra", "priority", 2.0},
		{"gpt-6-astra", "ultrafast", 6.0},
		{"gpt-6-astra-2026-09-24", "ultrafast", 6.0},
		{"GPT-6-ASTRA", " ULTRAFAST ", 6.0},
		{"gpt-6-astra", "flex", 0.5},
		{"gpt-6-sol", "fast", 2.0},
		{"gpt-6-sol", "priority", 2.0},
		{"gpt-6-sol", "ultrafast", 6.0},
		{"gpt-6-luna", "fast", 2.0},
		{"gpt-6-luna", "flex", 0.5},
		{"gpt-6.1-terra", "fast", 2.0},
		{"gpt-6.1-terra", "flex", 0.5},
		{"gpt-5.6", "priority", 2.0},
		{"gpt-5.6", "auto", 2.0},
		{"gpt-5.6", "ultrafast", 6.0},
		{"gpt-5.6-sol", "priority", 2.0},
		{"gpt-5.6-sol", "auto", 2.0},
		{"gpt-5.6-terra", "flex", 0.5},
		{"gpt-5.6-luna-2026-06-26", "priority", 2.0},
		{"gpt-5.6", "fast", 2.0},
		{"gpt-5.5", "priority", 2.5},
		{"gpt-5.5", "fast", 2.5},
		{"gpt-5.5", "flex", 0.5},
		{"gpt-5", "priority", 2.0},
		{"gpt-5", "flex", 0.5},
		{"gpt-5", "default", 1.0},
		{"gpt-5", "", 1.0},
		{"gpt-5", "auto", 2.0},
		{"gpt-4o", "priority", 1.7},
		{"gpt-4.1-mini", "flex", 0.5},
		{"o3", "priority", 2.0},
		{"o4-mini", "flex", 0.5},
		// 日期后缀变体
		{"gpt-5.5-2026-04-01", "fast", 2.5},
		{"gpt-5.4-2026-03-01", "priority", 2.0},
		{"gpt-5.4-2026-03-01", "fast", 2.0},
		{"gpt-5.4-mini", "priority", 2.0},
		{"gpt-5.4-nano", "flex", 0.5},
		{"gpt-4o-2024-05-13", "priority", 1.75},
		{"o3-2026-01", "flex", 0.5},
	}

	for _, tc := range testCases {
		m := OpenAIServiceTierMultiplier(tc.model, tc.tier, OpenAIRateCardAPI, time.Time{})
		if m != tc.multiplier {
			t.Errorf("model=%q tier=%q: multiplier = %.1f, 期望 %.1f", tc.model, tc.tier, m, tc.multiplier)
		}
	}

	// 白名单外模型：即使响应带 service_tier 也不应用倍率
	unsupportedCases := []struct {
		model string
		tier  string
	}{
		{"gpt-5-pro", "priority"},
		{"gpt-6-astra-pro", "ultrafast"},
		{"gpt-6.3-astra-pro", "ultrafast"},
		{"gpt-6-astra-preview", "ultrafast"},
		{"gpt-5-nano", "priority"},
		{"gpt-5.4-pro", "priority"},
		{"gpt-5.3-codex-spark", "priority"},
		{"o1", "priority"},
		{"o1-pro", "priority"},
		{"o3-pro", "priority"},
		{"o3-mini", "priority"},
		{"claude-sonnet-4-5", "priority"},
		{"deepseek-r1", "priority"},
	}
	for _, tc := range unsupportedCases {
		m := OpenAIServiceTierMultiplier(tc.model, tc.tier, OpenAIRateCardAPI, time.Time{})
		if m != 1.0 {
			t.Errorf("不支持的model=%q tier=%q: multiplier = %.1f, 期望 1.0", tc.model, tc.tier, m)
		}
	}

	// Codex 订阅额度与购买积分按各自价目计费。
	codexCases := []struct {
		model      string
		tier       string
		rateCard   OpenAIRateCard
		multiplier float64
	}{
		{"gpt-6-astra", "fast", OpenAIRateCardCodexAllowance, 2.5},
		{"gpt-6.2-astra", "fast", OpenAIRateCardCodexAllowance, 2.0},
		{"GPT-6.3-ASTRA-2026-12-12", "fast", OpenAIRateCardCodexAllowance, 2.0},
		{"gpt-6.2-sol", "auto", OpenAIRateCardCodexAllowance, 2.0},
		{"GPT-6.2-ASTRA-2026-11-18", "priority", OpenAIRateCardCodexAllowance, 2.0},
		{"gpt-5.6-sol", "auto", OpenAIRateCardCodexAllowance, 2.5},
		{"gpt-6-astra", "priority", OpenAIRateCardCodexCredits, 2.0},
		{"gpt-5.5", "priority", OpenAIRateCardCodexCredits, 2.0},
		{"gpt-6-astra", "ultrafast", OpenAIRateCardCodexAllowance, 8.0},
		{"gpt-6.1-sol", "ultrafast", OpenAIRateCardCodexCredits, 6.0},
		{"gpt-6-astra", "default", OpenAIRateCardCodexAllowance, 1.0},
		{"gpt-5-pro", "priority", OpenAIRateCardCodexAllowance, 1.0},
	}
	for _, tc := range codexCases {
		m := OpenAIServiceTierMultiplier(tc.model, tc.tier, tc.rateCard, time.Time{})
		if m != tc.multiplier {
			t.Errorf("model=%q tier=%q rateCard=%d: multiplier = %.1f, 期望 %.1f", tc.model, tc.tier, tc.rateCard, m, tc.multiplier)
		}
	}

	// GPT-6.2 API Ultrafast 至 2027-02-28（UTC）为 3x，之后恢复 6x；Codex 价目不受影响。
	promoEnd := time.Date(2027, time.March, 1, 0, 0, 0, 0, time.UTC)
	promoCases := []struct {
		model      string
		rateCard   OpenAIRateCard
		billedAt   time.Time
		multiplier float64
	}{
		{"gpt-6.2-sol", OpenAIRateCardAPI, promoEnd.Add(-time.Nanosecond), 3.0},
		{"gpt-6.2-astra", OpenAIRateCardAPI, promoEnd.Add(-time.Nanosecond), 3.0},
		{"gpt-6.2-astra", OpenAIRateCardAPI, promoEnd, 6.0},
		{"gpt-6.3-astra", OpenAIRateCardAPI, promoEnd.Add(-time.Nanosecond), 3.0},
		{"gpt-6.3-astra", OpenAIRateCardAPI, promoEnd, 6.0},
		{"gpt-6.3-astra", OpenAIRateCardCodexAllowance, promoEnd.Add(-time.Nanosecond), 6.0},
		{"gpt-6.3-astra", OpenAIRateCardCodexCredits, promoEnd.Add(-time.Nanosecond), 6.0},
		{"gpt-6.1-sol", OpenAIRateCardAPI, promoEnd.Add(-time.Nanosecond), 6.0},
		{"gpt-6.2-sol", OpenAIRateCardCodexCredits, promoEnd.Add(-time.Nanosecond), 6.0},
		{"gpt-6.2-sol", OpenAIRateCardCodexAllowance, promoEnd.Add(-time.Nanosecond), 6.0},
		{"gpt-6.2-astra", OpenAIRateCardCodexAllowance, promoEnd, 6.0},
	}
	for _, tc := range promoCases {
		if m := OpenAIServiceTierMultiplier(tc.model, "ultrafast", tc.rateCard, tc.billedAt); m != tc.multiplier {
			t.Errorf("model=%q rateCard=%d billedAt=%s: multiplier = %.1f, 期望 %.1f", tc.model, tc.rateCard, tc.billedAt, m, tc.multiplier)
		}
	}
	promo := CalculateStandardCostBreakdownWithPrice("gpt-6.2-sol", "ultrafast", OpenAIRateCardAPI, promoEnd.Add(-time.Hour), nil, 1000, 1000, 0, 0, 0, 0, 0)
	if math.Abs(promo.Total-0.036) > 1e-9 || promo.ServiceTierMultiplier != 3.0 {
		t.Errorf("gpt-6.2-sol ultrafast promo breakdown = %+v, 期望 Total 0.036 与倍率 3", promo)
	}

	// 验证 gpt-5 priority 具体数值: input $2.50/1M, output $20/1M
	priorityCost := baseCost * OpenAIServiceTierMultiplier("gpt-5", "priority", OpenAIRateCardAPI, time.Time{})
	expectedPriority := (2.50*1000 + 20.0*1000) / 1_000_000
	if !floatEquals(priorityCost, expectedPriority, 0.000001) {
		t.Errorf("gpt-5 priority: cost = %.6f, 期望 %.6f", priorityCost, expectedPriority)
	}

	// 验证 gpt-5 flex 具体数值: input $0.625/1M, output $5/1M
	flexCost := baseCost * OpenAIServiceTierMultiplier("gpt-5", "flex", OpenAIRateCardAPI, time.Time{})
	expectedFlex := (0.625*1000 + 5.0*1000) / 1_000_000
	if !floatEquals(flexCost, expectedFlex, 0.000001) {
		t.Errorf("gpt-5 flex: cost = %.6f, 期望 %.6f", flexCost, expectedFlex)
	}
}

func TestCalculateCost_UltrafastWithCustomPrices(t *testing.T) {
	t.Cleanup(func() { _ = InstallCustomModelPricing(nil) })
	if err := InstallCustomModelPricingJSON(`{"gpt-5.6-sol":{"input_price":7,"output_price":11,"cache_read_price":0.7,"cache_write_price":8}}`); err != nil {
		t.Fatal(err)
	}
	price := &CustomModelPrice{}
	if err := json.Unmarshal([]byte(`{"input_price":3,"output_price":5,"cache_read_price":0.3,"cache_write_price":4}`), price); err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []struct {
		name  string
		price *CustomModelPrice
		want  float64
	}{
		{name: "global", want: 6 * (7 + 11 + 0.7 + 8 + 14) / 1000},
		{name: "channel", price: price, want: 6 * (3 + 5 + 0.3 + 4 + 6) / 1000},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			got := CalculateStandardCostBreakdownWithPrice("gpt-5.6-sol", "ultrafast", OpenAIRateCardAPI, time.Time{}, scenario.price, 1000, 1000, 1000, 1000, 1000, 0, 0)
			if !floatEquals(got.Total, scenario.want, 1e-12) || got.ServiceTierMultiplier != 6 ||
				!floatEquals(got.Input.Cost+got.Output.Cost+got.CacheRead.Cost+got.CacheWrite.Cost, got.Total, 1e-12) {
				t.Fatalf("Ultrafast breakdown = %+v, want total %v and 6x", got, scenario.want)
			}
		})
	}
}

// 已退役的 1M beta 不再提供内置高价；自定义分档仍按完整 prompt 判断。
func TestCalculateCost_SonnetRetiredLongContextPricing(t *testing.T) {
	for _, model := range []string{"claude-sonnet-4-5-20250929", "claude-sonnet-4-20250514"} {
		t.Run(model, func(t *testing.T) {
			got := CalculateCostDetailed(model, 1_000, 1_000, 150_000, 40_000, 20_000)
			want := (1_000*3.0 + 1_000*15.0 + 150_000*0.3 + 40_000*3.75 + 20_000*6.0) / 1_000_000
			if !floatEquals(got, want, 1e-12) {
				t.Fatalf("cost=%v, want %v", got, want)
			}
			input, output, highInput, highOutput := 3.0, 15.0, 6.0, 22.5
			price := &CustomModelPrice{InputPrice: &input, OutputPrice: &output, InputPriceHigh: &highInput, OutputPriceHigh: &highOutput}
			got = CalculateCostDetailedWithPrice(model, price, 1_000, 1_000, 150_000, 40_000, 20_000)
			want = (1_000*6.0 + 1_000*22.5 + 150_000*0.6 + 40_000*7.5 + 20_000*12.0) / 1_000_000
			if !floatEquals(got, want, 1e-12) {
				t.Fatalf("custom cost=%v, want %v", got, want)
			}
		})
	}
}

// P1-2 回归：Gemini 长上下文分档只看非缓存 prompt size，缓存读 token 不得推高分档。
// 修复前 cacheRead 被无条件加进 tierInputTokens（条件 CacheReadPriceHigh>0 过宽），
// 256K 纯缓存读会误触 200K 高档，把 0.20 低档缓存价算成 0.40 高档价。
func TestCalculateCost_GeminiCacheReadNotInTier(t *testing.T) {
	// 纯 256K 缓存读、零 input：不得触发高档，缓存价应为低档 0.20。
	cacheOnly := CalculateCostDetailed("gemini-3.1-pro", 0, 0, 256_000, 0, 0)
	expectedCacheOnly := 256_000 * 0.20 / 1_000_000
	if !floatEquals(cacheOnly, expectedCacheOnly, 0.000001) {
		t.Errorf("gemini-3.1-pro 纯缓存读成本 = %.6f, 期望低档 %.6f（缓存读不应推高分档）", cacheOnly, expectedCacheOnly)
	}

	// 真正的大 input（>200K）仍触发高档：input 走 4.00，此时缓存读才走高档缓存价 0.40。
	highInput := CalculateCostDetailed("gemini-3.1-pro", 256_000, 0, 100_000, 0, 0)
	expectedHighInput := 256_000*4.00/1_000_000 + 100_000*0.40/1_000_000
	if !floatEquals(highInput, expectedHighInput, 0.000001) {
		t.Errorf("gemini-3.1-pro 大 input 高档成本 = %.6f, 期望 %.6f", highInput, expectedHighInput)
	}

	// 对照：MiMo 系列按 input+cache_read 总量分档（CacheReadCountsTowardTier=true），
	// 纯缓存读超 256K 仍应推高分档，缓存价走高档 0.40——此语义需保留。
	mimoCacheHigh := CalculateCostDetailed("mimo-v2.5-pro", 0, 0, 256_001, 0, 0)
	expectedMimoHigh := 256_001 * 0.40 / 1_000_000
	if !floatEquals(mimoCacheHigh, expectedMimoHigh, 0.000001) {
		t.Errorf("mimo-v2.5-pro 纯缓存读成本 = %.6f, 期望高档 %.6f（缓存读应推高分档）", mimoCacheHigh, expectedMimoHigh)
	}
}

func TestCalculateCost_MimoModels(t *testing.T) {
	testCases := []struct {
		model          string
		inputPrice     float64
		outputPrice    float64
		cacheReadPrice float64
	}{
		{"mimo-v2.5-pro", 1.00, 3.00, 0.20},
		{"mimo-v2-pro", 1.00, 3.00, 0.20},
		{"mimo-v2.5", 0.40, 2.00, 0.08},
		{"mimo-v2-omni", 0.40, 2.00, 0.08},
		{"mimo-v2.5-flash", 0.10, 0.30, 0.01},
	}

	for _, tc := range testCases {
		fullCost := CalculateCostDetailed(tc.model, 256_000, 1_000_000, 0, 0, 0)
		expectedFullCost := 256_000*tc.inputPrice/1_000_000 + tc.outputPrice
		if !floatEquals(fullCost, expectedFullCost, 0.000001) {
			t.Errorf("%s 输入+输出成本 = %.6f, 期望 %.6f", tc.model, fullCost, expectedFullCost)
		}

		cacheCost := CalculateCostDetailed(tc.model, 0, 0, 256_000, 0, 0)
		expectedCacheCost := 256_000 * tc.cacheReadPrice / 1_000_000
		if !floatEquals(cacheCost, expectedCacheCost, 0.000001) {
			t.Errorf("%s 缓存读取成本 = %.6f, 期望 %.6f", tc.model, cacheCost, expectedCacheCost)
		}
	}

	highCost := CalculateCostDetailed("mimo-v2.5-pro", 256_001, 1_000_000, 0, 0, 0)
	expectedHighCost := 256_001*2.00/1_000_000 + 6.00
	if !floatEquals(highCost, expectedHighCost, 0.000001) {
		t.Errorf("mimo-v2.5-pro 高档: 成本 = %.6f, 期望 %.6f", highCost, expectedHighCost)
	}

	highCacheCost := CalculateCostDetailed("mimo-v2.5", 0, 0, 256_001, 0, 0)
	expectedHighCacheCost := 256_001 * 0.16 / 1_000_000
	if !floatEquals(highCacheCost, expectedHighCacheCost, 0.000001) {
		t.Errorf("mimo-v2.5 高档缓存读取: 成本 = %.6f, 期望 %.6f", highCacheCost, expectedHighCacheCost)
	}

	highCachedOutputCost := CalculateCostDetailed("mimo-v2.5-pro", 0, 1_000_000, 256_001, 0, 0)
	expectedHighCachedOutputCost := 256_001*0.40/1_000_000 + 6.00
	if !floatEquals(highCachedOutputCost, expectedHighCachedOutputCost, 0.000001) {
		t.Errorf("mimo-v2.5-pro 高档缓存输入+输出: 成本 = %.6f, 期望 %.6f", highCachedOutputCost, expectedHighCachedOutputCost)
	}

	fuzzyCost := CalculateCostDetailed("mimo-v2.5-pro-20260429", 300_000, 1_000_000, 0, 0, 0)
	expectedFuzzyCost := 300_000*2.00/1_000_000 + 6.00
	if !floatEquals(fuzzyCost, expectedFuzzyCost, 0.000001) {
		t.Errorf("mimo-v2.5-pro 模糊匹配: 成本 = %.6f, 期望 %.6f", fuzzyCost, expectedFuzzyCost)
	}
}

/**
 * @brief 验证已核实 GPT Image 模型的文字、图片及缓存 token 分项费率
 * @param t 测试上下文
 */
func TestCalculateImageGenerationToolCost_GPTImage2(t *testing.T) {
	for _, model := range []string{"gpt-image-2", "gpt-image-2.5-flare", "gpt-image-2.5-sunburst", "gpt-image-2.5-flare-2026-09-08", "gpt-image-2.5-sunburst-2026-09-08", "gpt-image-2.6-flare", "gpt-image-2.6-sunburst"} {
		cost := CalculateImageGenerationToolCost(model, ImageGenerationToolUsage{
			TextInputTokens:   10,
			TextCachedTokens:  4,
			ImageInputTokens:  20,
			ImageCachedTokens: 6,
			ImageOutputTokens: 30,
		})

		// gpt-image-2:
		// text input $5/M, text cached $1.25/M,
		// image input $8/M, image cached $2/M, image output $30/M.
		expected := (10*5.00 + 4*1.25 + 20*8.00 + 6*2.00 + 30*30.00) / 1_000_000
		if !floatEquals(cost, expected, 0.000001) {
			t.Errorf("%s tool成本 = %.6f, 期望 %.6f", model, cost, expected)
		}
	}
}

/**
 * @brief 验证 GPT Image 2.6 文本价格可查询且未发布基础模型专项费率
 * @param t 测试上下文
 */
func TestCalculateImageGenerationToolCost_GPTImage26Catalog(t *testing.T) {
	for _, model := range []string{"gpt-image-2.6-flare", "gpt-image-2.6-sunburst"} {
		price, ok := LookupSystemModelPricing(model)
		if !ok || price.InputPrice != 5 || !price.HasCacheReadPrice || price.CacheReadPrice != 1.25 {
			t.Errorf("%s text pricing=%+v, found=%v", model, price, ok)
		}
	}
	if HasModelPricing("gpt-image-2.6") {
		t.Fatal("unpublished base model unexpectedly has token pricing")
	}
	if cost := CalculateImageGenerationToolCost("gpt-image-2.6", ImageGenerationToolUsage{ImageOutputTokens: 1_000_000}); cost != 0 {
		t.Fatalf("unpublished base model image price=%g", cost)
	}
}

func TestCalculateImageGenerationToolCost_DefaultsUnknownInputToImageTokens(t *testing.T) {
	cost := CalculateImageGenerationToolCost("gpt-image-2", ImageGenerationToolUsage{
		InputTokens:  54,
		OutputTokens: 1372,
	})

	expected := (54*8.00 + 1372*30.00) / 1_000_000
	if !floatEquals(cost, expected, 0.000001) {
		t.Errorf("gpt-image-2 unknown-detail tool成本 = %.6f, 期望 %.6f", cost, expected)
	}
}

func TestCalculateImageGenerationToolFallbackCost_GPTImage2(t *testing.T) {
	cost := CalculateImageGenerationToolFallbackCost("gpt-image-2", "high", "1024x1536")
	if !floatEquals(cost, 0.165, 0.000001) {
		t.Errorf("gpt-image-2 fallback成本 = %.6f, 期望 %.6f", cost, 0.165)
	}
}

func TestCalculateCost_GLMModelsFromOfficialPricing(t *testing.T) {
	testCases := []struct {
		model          string
		inputPrice     float64
		outputPrice    float64
		cacheReadPrice float64
	}{
		{"glm-5", 1.00, 3.20, 0.20},
		{"glm-5.2", 1.40, 4.40, 0.26},
		{"glm-5.1", 1.40, 4.40, 0.26},
		{"glm-5-turbo", 1.20, 4.00, 0.24},
		{"glm-5-code", 1.20, 5.00, 0.30},
		{"glm-4.7", 0.60, 2.20, 0.11},
		{"glm-4.7-flashx", 0.07, 0.40, 0.01},
		{"glm-4.6", 0.60, 2.20, 0.11},
		{"glm-4.5", 0.60, 2.20, 0.11},
		{"glm-4.5-x", 2.20, 8.90, 0.45},
		{"glm-4.5-air", 0.20, 1.10, 0.03},
		{"glm-4.5-airx", 1.10, 4.50, 0.22},
		{"glm-4-32b-0414-128k", 0.10, 0.10, 0.00},
	}

	for _, tc := range testCases {
		fullCost := CalculateCostDetailed(tc.model, 1_000_000, 1_000_000, 0, 0, 0)
		expectedFullCost := tc.inputPrice + tc.outputPrice
		if !floatEquals(fullCost, expectedFullCost, 0.000001) {
			t.Errorf("%s 输入+补全成本 = %.6f, 期望 %.6f", tc.model, fullCost, expectedFullCost)
		}

		cacheCost := CalculateCostDetailed(tc.model, 0, 0, 1_000_000, 0, 0)
		if !floatEquals(cacheCost, tc.cacheReadPrice, 0.000001) {
			t.Errorf("%s 缓存读取成本 = %.6f, 期望 %.6f", tc.model, cacheCost, tc.cacheReadPrice)
		}
	}
}

func TestCalculateCost_QwenModels(t *testing.T) {
	// qwen3-32b: Input $0.16/1M, Output $0.64/1M
	cost := CalculateCostDetailed("qwen3-32b", 1_000_000, 1_000_000, 0, 0, 0)
	expected := 0.16 + 0.64
	if !floatEquals(cost, expected, 0.000001) {
		t.Errorf("qwen3-32b: 成本 = %.6f, 期望 %.6f", cost, expected)
	}

	// qwen-max: Input $1.60/1M, Output $6.40/1M
	costMax := CalculateCostDetailed("qwen-max", 1_000_000, 1_000_000, 0, 0, 0)
	expectedMax := 1.60 + 6.40
	if !floatEquals(costMax, expectedMax, 0.000001) {
		t.Errorf("qwen-max: 成本 = %.6f, 期望 %.6f", costMax, expectedMax)
	}

	// 测试模糊匹配
	fuzzyCost := CalculateCostDetailed("qwen3-32b-20260102", 1_000_000, 1_000_000, 0, 0, 0)
	if !floatEquals(fuzzyCost, expected, 0.000001) {
		t.Errorf("qwen3-32b 模糊匹配: 成本 = %.6f, 期望 %.6f", fuzzyCost, expected)
	}

	// 测试别名 qwen-3-32b → qwen3-32b
	aliasCost := CalculateCostDetailed("qwen-3-32b", 1_000_000, 1_000_000, 0, 0, 0)
	if !floatEquals(aliasCost, expected, 0.000001) {
		t.Errorf("qwen-3-32b 别名: 成本 = %.6f, 期望 %.6f", aliasCost, expected)
	}
}

func TestCalculateCost_QwenModelsFromAlibabaCloudInternational(t *testing.T) {
	// 来源: 阿里云 Model Studio 官方价格页 International 部分
	// https://www.alibabacloud.com/help/en/model-studio/model-pricing
	testCases := []struct {
		model       string
		expectedSum float64
	}{
		{"qwen-plus-2025-07-14", 0.40 + 1.20},
		{"qwen3-4b", 0.11 + 0.42},
		{"qwen3-vl-32b-instruct", 0.16 + 0.64},
		{"qwen3-coder-flash", 1.60 + 9.60},
		{"qwen3-coder-next", 0.80 + 4.00},
		{"qwen3-max", 3.00 + 15.00},
		{"qwen3-max-thinking", 3.00 + 15.00},
		{"qwen3-next-80b-a3b-thinking", 0.15 + 1.20},
		{"qwq-32b-preview", 0.20 + 0.20},
		{"qwen3-coder:exacto", 0.22 + 1.80},
	}

	for _, tc := range testCases {
		cost := CalculateCostDetailed(tc.model, 1_000_000, 1_000_000, 0, 0, 0)
		if !floatEquals(cost, tc.expectedSum, 0.000001) {
			t.Errorf("%s: 成本 = %.6f, 期望 %.6f", tc.model, cost, tc.expectedSum)
		}
	}
}

func TestCalculateCost_QwenInternationalOfficialPricing(t *testing.T) {
	// 来源: 阿里云 Model Studio 官方价格页 International 部分
	// https://www.alibabacloud.com/help/en/model-studio/model-pricing
	testCases := []struct {
		name         string
		model        string
		inputTokens  int
		outputTokens int
		expected     float64
	}{
		{
			name:         "qwen3-max low tier",
			model:        "qwen3-max",
			inputTokens:  32_000,
			outputTokens: 1_000_000,
			expected:     (32_000 * 1.2 / 1_000_000) + 6.0,
		},
		{
			name:         "qwen3-max middle tier",
			model:        "qwen3-max",
			inputTokens:  32_001,
			outputTokens: 1_000_000,
			expected:     (32_001 * 2.4 / 1_000_000) + 12.0,
		},
		{
			name:         "qwen3-max high tier",
			model:        "qwen3-max-2026-01-23",
			inputTokens:  128_001,
			outputTokens: 1_000_000,
			expected:     (128_001 * 3.0 / 1_000_000) + 15.0,
		},
		{
			name:         "qwen3-coder-next middle tier",
			model:        "qwen3-coder-next",
			inputTokens:  32_001,
			outputTokens: 1_000_000,
			expected:     (32_001 * 0.5 / 1_000_000) + 2.5,
		},
		{
			name:         "qwen3-vl-plus high tier",
			model:        "qwen3-vl-plus",
			inputTokens:  128_001,
			outputTokens: 1_000_000,
			expected:     (128_001 * 0.6 / 1_000_000) + 4.8,
		},
		{
			name:         "qwen3-235b instruct 2507",
			model:        "qwen3-235b-a22b-instruct-2507",
			inputTokens:  1_000_000,
			outputTokens: 1_000_000,
			expected:     0.23 + 0.92,
		},
		{
			name:         "qwen2.5 vl 72b",
			model:        "qwen2.5-vl-72b-instruct",
			inputTokens:  1_000_000,
			outputTokens: 1_000_000,
			expected:     2.8 + 8.4,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cost := CalculateCostDetailed(tc.model, tc.inputTokens, tc.outputTokens, 0, 0, 0)
			if !floatEquals(cost, tc.expected, 0.000001) {
				t.Errorf("%s: 成本 = %.6f, 期望 %.6f", tc.model, cost, tc.expected)
			}
		})
	}
}

func TestCalculateCost_QwenFreeVariants(t *testing.T) {
	// 免费模型必须是0，且不能被前缀模糊匹配误计费
	testCases := []string{
		"qwen3-8b:free",
		"qwen3-4b:free",
		"qwen2.5-vl-72b-instruct:free",
		"qwen3-next-80b-a3b-instruct:free",
		"qwq-32b:free",
	}

	for _, model := range testCases {
		cost := CalculateCostDetailed(model, 1_000_000, 1_000_000, 0, 0, 0)
		if cost != 0 {
			t.Errorf("%s: 免费模型成本应为0，实际 %.6f", model, cost)
		}
	}
}

func TestCalculateCost_QwenTieredPricingFromTable(t *testing.T) {
	// 官方价格表（阿里云 Model Studio，用户提供截图，2026-04-12）：
	// - qwen3.5-plus: input 0.4/0.5, output(non-thinking) 2.4/3.0（阈值256K）
	// - qwen-plus: input 0.4/1.2, output(non-thinking) 1.2/3.6（阈值256K）
	//
	// 说明：当前计费器没有“thinking mode”维度，这里按 non-thinking 列做验证。

	// qwen3.5-plus 低档（<=256K）
	low35 := CalculateCostDetailed("qwen3.5-plus", 256_000, 1_000_000, 0, 0, 0)
	expectedLow35 := (256_000 * 0.4 / 1_000_000) + 2.4
	if !floatEquals(low35, expectedLow35, 0.000001) {
		t.Errorf("qwen3.5-plus 低档: 成本 = %.6f, 期望 %.6f", low35, expectedLow35)
	}

	// qwen3.5-plus 高档（>256K）
	high35 := CalculateCostDetailed("qwen3.5-plus", 256_001, 1_000_000, 0, 0, 0)
	expectedHigh35 := (256_001 * 0.5 / 1_000_000) + 3.0
	if !floatEquals(high35, expectedHigh35, 0.000001) {
		t.Errorf("qwen3.5-plus 高档: 成本 = %.6f, 期望 %.6f", high35, expectedHigh35)
	}

	// 版本化模型同价
	dated35 := CalculateCostDetailed("qwen3.5-plus-2026-02-15", 300_000, 1_000_000, 0, 0, 0)
	expectedDated35 := (300_000 * 0.5 / 1_000_000) + 3.0
	if !floatEquals(dated35, expectedDated35, 0.000001) {
		t.Errorf("qwen3.5-plus-2026-02-15: 成本 = %.6f, 期望 %.6f", dated35, expectedDated35)
	}

	// qwen-plus 低档（<=256K）
	lowPlus := CalculateCostDetailed("qwen-plus", 256_000, 1_000_000, 0, 0, 0)
	expectedLowPlus := (256_000 * 0.4 / 1_000_000) + 1.2
	if !floatEquals(lowPlus, expectedLowPlus, 0.000001) {
		t.Errorf("qwen-plus 低档: 成本 = %.6f, 期望 %.6f", lowPlus, expectedLowPlus)
	}

	// qwen-plus 高档（>256K）
	highPlus := CalculateCostDetailed("qwen-plus", 300_000, 1_000_000, 0, 0, 0)
	expectedHighPlus := (300_000 * 1.2 / 1_000_000) + 3.6
	if !floatEquals(highPlus, expectedHighPlus, 0.000001) {
		t.Errorf("qwen-plus 高档: 成本 = %.6f, 期望 %.6f", highPlus, expectedHighPlus)
	}

	// qwen-plus-latest 与 qwen-plus 同价
	latestPlus := CalculateCostDetailed("qwen-plus-latest", 300_000, 1_000_000, 0, 0, 0)
	if !floatEquals(latestPlus, expectedHighPlus, 0.000001) {
		t.Errorf("qwen-plus-latest: 成本 = %.6f, 期望 %.6f", latestPlus, expectedHighPlus)
	}

	// qwen-plus-2025-07-28:thinking 按 thinking 列计费
	thinkingPlus := CalculateCostDetailed("qwen-plus-2025-07-28:thinking", 300_000, 1_000_000, 0, 0, 0)
	expectedThinkingPlus := (300_000 * 1.2 / 1_000_000) + 12.0
	if !floatEquals(thinkingPlus, expectedThinkingPlus, 0.000001) {
		t.Errorf("qwen-plus-2025-07-28:thinking: 成本 = %.6f, 期望 %.6f", thinkingPlus, expectedThinkingPlus)
	}
}

func TestCalculateCost_Qwen36PlusTieredPricingFromProviderCard(t *testing.T) {
	// 来源: 阿里云 Model Studio 官方价格页（用户提供截图，2026-04-12）
	// - <=256K: input $0.5 / 1M, output $3 / 1M
	// - >256K:  input $2 / 1M, output $6 / 1M

	low := CalculateCostDetailed("qwen3.6-plus", 256_000, 1_000_000, 0, 0, 0)
	expectedLow := (256_000 * 0.5 / 1_000_000) + 3.0
	if !floatEquals(low, expectedLow, 0.000001) {
		t.Errorf("qwen3.6-plus 低档: 成本 = %.6f, 期望 %.6f", low, expectedLow)
	}

	high := CalculateCostDetailed("qwen3.6-plus", 256_001, 1_000_000, 0, 0, 0)
	expectedHigh := (256_001 * 2.0 / 1_000_000) + 6.0
	if !floatEquals(high, expectedHigh, 0.000001) {
		t.Errorf("qwen3.6-plus 高档: 成本 = %.6f, 期望 %.6f", high, expectedHigh)
	}

	// 版本化模型同价
	dated := CalculateCostDetailed("qwen3.6-plus-2026-04-02", 300_000, 1_000_000, 0, 0, 0)
	expectedDated := (300_000 * 2.0 / 1_000_000) + 6.0
	if !floatEquals(dated, expectedDated, 0.000001) {
		t.Errorf("qwen3.6-plus-2026-04-02: 成本 = %.6f, 期望 %.6f", dated, expectedDated)
	}

	alias := CalculateCostDetailed("qwen-3.6-plus", 300_000, 1_000_000, 0, 0, 0)
	if !floatEquals(alias, expectedDated, 0.000001) {
		t.Errorf("qwen-3.6-plus 别名: 成本 = %.6f, 期望 %.6f", alias, expectedDated)
	}
}

func TestCalculateCost_Qwen36PlusFreeVariants(t *testing.T) {
	testCases := []string{
		"qwen3.6-plus:free",
		"qwen3.6-plus-preview:free",
	}

	for _, model := range testCases {
		cost := CalculateCostDetailed(model, 1_000_000, 1_000_000, 0, 0, 0)
		if cost != 0 {
			t.Errorf("%s: 免费模型成本应为0，实际 %.6f", model, cost)
		}
	}
}

func TestCalculateCost_MoonshotModelsFromPricePerToken(t *testing.T) {
	// 来源: https://api.pricepertoken.com/api/provider-pricing-history/?provider=moonshotai
	testCases := []struct {
		model        string
		inputTokens  int
		outputTokens int
		cacheTokens  int
		expected     float64
	}{
		{
			model:        "kimi-k2",
			inputTokens:  1_000_000,
			outputTokens: 1_000_000,
			expected:     0.57 + 2.30,
		},
		{
			model:        "kimi-k2-0905",
			inputTokens:  1_000_000,
			outputTokens: 1_000_000,
			cacheTokens:  1_000_000,
			expected:     0.60 + 2.50 + 0.50,
		},
		{
			model:        "kimi-k2.5",
			inputTokens:  1_000_000,
			outputTokens: 1_000_000,
			cacheTokens:  1_000_000,
			expected:     0.40 + 1.90 + 0.07,
		},
		{
			model:        "kimi-dev-72b",
			inputTokens:  1_000_000,
			outputTokens: 1_000_000,
			expected:     0.29 + 1.15,
		},
		{
			model:        "kimi-vl-a3b-thinking",
			inputTokens:  1_000_000,
			outputTokens: 1_000_000,
			expected:     0.02 + 0.08,
		},
	}

	for _, tc := range testCases {
		cost := CalculateCostDetailed(tc.model, tc.inputTokens, tc.outputTokens, tc.cacheTokens, 0, 0)
		if !floatEquals(cost, tc.expected, 0.000001) {
			t.Errorf("%s: 成本 = %.6f, 期望 %.6f", tc.model, cost, tc.expected)
		}
	}
}

func TestCalculateCost_MoonshotFreeVariants(t *testing.T) {
	testCases := []string{
		"kimi-dev-72b:free",
		"kimi-k2:free",
		"kimi-vl-a3b-thinking:free",
	}

	for _, model := range testCases {
		cost := CalculateCostDetailed(model, 1_000_000, 1_000_000, 0, 0, 0)
		if cost != 0 {
			t.Errorf("%s: 免费模型成本应为0，实际 %.6f", model, cost)
		}
	}
}

func TestCalculateCost_MoonshotFuzzyMatch(t *testing.T) {
	cost := CalculateCostDetailed("kimi-k2-0905-preview", 1_000_000, 1_000_000, 1_000_000, 0, 0)
	expected := 0.60 + 2.50 + 0.50
	if !floatEquals(cost, expected, 0.000001) {
		t.Errorf("kimi-k2-0905-preview 模糊匹配: 成本 = %.6f, 期望 %.6f", cost, expected)
	}
}

func TestCalculateCost_DeepSeekModels(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		input, output, cache int
		want                 float64
	}{
		{"v4.1-flash-input", 1_000_000, 0, 0, 0.30},
		{"v4.1-flash-output", 0, 1_000_000, 0, 1.20},
		{"v4.1-flash-cache", 0, 0, 1_000_000, 0.006},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cost := CalculateCostDetailed("deepseek-v4.1-flash", tc.input, tc.output, tc.cache, 0, 0)
			if !floatEquals(cost, tc.want, 0.000001) {
				t.Errorf("成本 = %.6f, 期望 %.6f", cost, tc.want)
			}
		})
	}

	// deepseek-r1: Input $0.70/1M, Output $2.50/1M
	costR1 := CalculateCostDetailed("deepseek-r1", 1_000_000, 1_000_000, 0, 0, 0)
	expectedR1 := 0.70 + 2.50
	if !floatEquals(costR1, expectedR1, 0.000001) {
		t.Errorf("deepseek-r1: 成本 = %.6f, 期望 %.6f", costR1, expectedR1)
	}

	// deepseek-chat: Input $0.32/1M, Output $0.89/1M
	costChat := CalculateCostDetailed("deepseek-chat", 1_000_000, 1_000_000, 0, 0, 0)
	expectedChat := 0.32 + 0.89
	if !floatEquals(costChat, expectedChat, 0.000001) {
		t.Errorf("deepseek-chat: 成本 = %.6f, 期望 %.6f", costChat, expectedChat)
	}

	// 别名测试：deepseek-v3 → deepseek-chat
	costV3 := CalculateCostDetailed("deepseek-v3", 1_000_000, 1_000_000, 0, 0, 0)
	if !floatEquals(costV3, expectedChat, 0.000001) {
		t.Errorf("deepseek-v3 别名: 成本 = %.6f, 期望 %.6f", costV3, expectedChat)
	}

	// 蒸馏模型测试：deepseek-r1-distill-llama-70b Input $0.70/1M, Output $0.80/1M
	costDistill := CalculateCostDetailed("deepseek-r1-distill-llama-70b", 1_000_000, 1_000_000, 0, 0, 0)
	expectedDistill := 0.70 + 0.80
	if !floatEquals(costDistill, expectedDistill, 0.000001) {
		t.Errorf("deepseek-distill-llama-70b: 成本 = %.6f, 期望 %.6f", costDistill, expectedDistill)
	}
}

func TestCalculateCost_XAIModels(t *testing.T) {
	// 来源: https://docs.x.ai/developers/pricing
	officialCases := []struct {
		model  string
		input  float64 // $/M tokens
		output float64 // $/M tokens
	}{
		{"grok-build-0.1", 1.00, 2.00},
		{"grok-code-fast-1", 1.00, 2.00},
		{"grok-4.7", 2.00, 6.00},
		{"grok-4.7-fast", 4.00, 12.00},
		{"grok-4.6", 2.00, 6.00},
		{"grok-4.5", 2.00, 6.00},
		{"grok-4.3", 1.25, 2.50},
		{"grok-4.20", 1.25, 2.50},
		{"grok-4.20-beta", 1.25, 2.50},
		{"grok-4.20-0309-reasoning", 1.25, 2.50},
		{"grok-4.20-0309-non-reasoning", 1.25, 2.50},
		{"grok-4.20-multi-agent-0309", 1.25, 2.50},
	}

	for _, tc := range officialCases {
		cost := CalculateCostDetailed(tc.model, 1_000, 1_000, 0, 0, 0)
		expected := (tc.input*1_000 + tc.output*1_000) / 1_000_000
		if !floatEquals(cost, expected, 0.000001) {
			t.Errorf("%s: 成本 = %.6f, 期望 %.6f", tc.model, cost, expected)
		}
	}

	legacyCases := []struct {
		model  string
		input  float64 // $/M tokens
		output float64 // $/M tokens
	}{
		{"grok-4", 3.00, 15.00},
		{"grok-4-fast", 0.20, 0.50},
		{"grok-3", 3.00, 15.00},
		{"grok-3-beta", 3.00, 15.00},
		{"grok-3-mini", 0.30, 0.50},
		{"grok-3-mini-beta", 0.30, 0.50},
		{"grok-2", 2.00, 10.00},
		{"grok-2-1212", 2.00, 10.00},
		{"grok-2-vision-1212", 2.00, 10.00},
		{"grok-2-mini", 0.20, 0.50},
		{"grok-vision-beta", 5.00, 15.00},
	}
	for _, tc := range legacyCases {
		cost := CalculateCostDetailed(tc.model, 1_000_000, 1_000_000, 0, 0, 0)
		expected := tc.input + tc.output
		if !floatEquals(cost, expected, 0.000001) {
			t.Errorf("%s: 成本 = %.6f, 期望 %.6f", tc.model, cost, expected)
		}
	}

	// Grok 4.5 基础价格（<=200k prompt）：input $2/M, cached $0.50/M, output $6/M。
	baseGrok45 := CalculateCostDetailed("grok-4.5", 1_000, 1_000, 1_000, 0, 0)
	expectedBaseGrok45 := (1_000*2.00 + 1_000*6.00 + 1_000*0.50) / 1_000_000
	if !floatEquals(baseGrok45, expectedBaseGrok45, 0.000001) {
		t.Errorf("grok-4.5 基础价格成本 = %.6f, 期望 %.6f", baseGrok45, expectedBaseGrok45)
	}

	// Grok 4.6 基础价格（<=200k prompt）：input $2/M, cached $0.50/M, output $6/M。
	baseGrok46 := CalculateCostDetailed("grok-4.6", 1_000, 1_000, 1_000, 0, 0)
	expectedBaseGrok46 := (1_000*2.00 + 1_000*6.00 + 1_000*0.50) / 1_000_000
	if !floatEquals(baseGrok46, expectedBaseGrok46, 0.000001) {
		t.Errorf("grok-4.6 基础价格成本 = %.6f, 期望 %.6f", baseGrok46, expectedBaseGrok46)
	}

	// 别名测试
	costBeta := CalculateCostDetailed("grok-beta", 1_000_000, 1_000_000, 0, 0, 0)
	expected3 := 3.00 + 15.00
	if !floatEquals(costBeta, expected3, 0.000001) {
		t.Errorf("grok-beta 别名: 成本 = %.6f, 期望 %.6f", costBeta, expected3)
	}
	aliasTests := []struct {
		model    string
		expected float64
	}{
		{"grok-latest", (1_000*1.25 + 1_000*2.50) / 1_000_000},
		{"grok-build-latest", (1_000*2.00 + 1_000*6.00) / 1_000_000},
		{"grok-code-fast", (1_000*1.00 + 1_000*2.00) / 1_000_000},
		{"grok-code-fast-1-0825", (1_000*1.00 + 1_000*2.00) / 1_000_000},
	}
	for _, tc := range aliasTests {
		cost := CalculateCostDetailed(tc.model, 1_000, 1_000, 0, 0, 0)
		if !floatEquals(cost, tc.expected, 0.000001) {
			t.Errorf("%s 别名: 成本 = %.6f, 期望 %.6f", tc.model, cost, tc.expected)
		}
	}

	// 模糊匹配测试
	fuzzyTests := []struct {
		model    string
		expected float64
	}{
		{"grok-4.5-preview", 4.00 + 12.00},     // 匹配 grok-4.5，1M input 走长上下文价
		{"grok-4.20-beta-custom", 2.50 + 5.00}, // 匹配 grok-4.20-beta，1M input 走长上下文价
		{"grok-4-20260101", 3.00 + 15.00},      // 匹配 grok-4
		{"grok-3-mini-custom", 0.30 + 0.50},    // 匹配 grok-3-mini
		{"grok-2-1212-extended", 2.00 + 10.00}, // 匹配 grok-2-1212
	}
	for _, tc := range fuzzyTests {
		cost := CalculateCostDetailed(tc.model, 1_000_000, 1_000_000, 0, 0, 0)
		if !floatEquals(cost, tc.expected, 0.000001) {
			t.Errorf("%s 模糊匹配: 成本 = %.6f, 期望 %.6f", tc.model, cost, tc.expected)
		}
	}

	// Grok 4.5: >200k prompt 使用长上下文价格；cached prompt 也参与阈值判断。
	longContextCacheOnly := CalculateCostDetailed("grok-4.5-latest", 0, 1_000, 250_000, 0, 0)
	expectedLongContextCacheOnly := 250_000*1.00/1_000_000 + 1_000*12.00/1_000_000
	if !floatEquals(longContextCacheOnly, expectedLongContextCacheOnly, 0.000001) {
		t.Errorf("grok-4.5 长上下文缓存成本 = %.6f, 期望 %.6f", longContextCacheOnly, expectedLongContextCacheOnly)
	}

	longContextGrok46 := CalculateCostDetailed("grok-4.6", 0, 1_000, 250_000, 0, 0)
	expectedLongContextGrok46 := 250_000*1.00/1_000_000 + 1_000*12.00/1_000_000
	if !floatEquals(longContextGrok46, expectedLongContextGrok46, 0.000001) {
		t.Errorf("grok-4.6 长上下文缓存成本 = %.6f, 期望 %.6f", longContextGrok46, expectedLongContextGrok46)
	}

	longContextGrok47 := CalculateCostDetailed("grok-4.7", 0, 1_000, 250_000, 0, 0)
	expectedLongContextGrok47 := 250_000*1.00/1_000_000 + 1_000*12.00/1_000_000
	if !floatEquals(longContextGrok47, expectedLongContextGrok47, 0.000001) {
		t.Errorf("grok-4.7 长上下文缓存成本 = %.6f, 期望 %.6f", longContextGrok47, expectedLongContextGrok47)
	}

	longContextGrok47Fast := CalculateCostDetailed("grok-4.7-fast", 0, 1_000, 250_000, 0, 0)
	expectedLongContextGrok47Fast := 250_000*1.50/1_000_000 + 1_000*18.00/1_000_000
	if !floatEquals(longContextGrok47Fast, expectedLongContextGrok47Fast, 0.000001) {
		t.Errorf("grok-4.7-fast 长上下文缓存成本 = %.6f, 期望 %.6f", longContextGrok47Fast, expectedLongContextGrok47Fast)
	}

	buildLongContext := CalculateCostDetailed("grok-build-0.1", 250_000, 1_000, 0, 0, 0)
	expectedBuildLongContext := 250_000*2.00/1_000_000 + 1_000*4.00/1_000_000
	if !floatEquals(buildLongContext, expectedBuildLongContext, 0.000001) {
		t.Errorf("grok-build-0.1 长上下文成本 = %.6f, 期望 %.6f", buildLongContext, expectedBuildLongContext)
	}
}

// TestCalculateCost_FixedCostPerRequest 测试按次计费的图像生成模型
func TestCalculateCost_FixedCostPerRequest(t *testing.T) {
	// 图像生成模型：tokens为0时返回固定成本
	testCases := []struct {
		model    string
		expected float64
	}{
		{"grok-2-image-1212", 0.07},
		{"grok-imagine-image", 0.02},
		{"grok-imagine-image-quality", 0.05},
		{"grok-imagine-image-pro", 0.07},
		// Codex /v1/alpha/search：1 search_call = $0.01
		{BillingModelSearchCall, 0.01},
		{"search_call", 0.01},
	}

	for _, tc := range testCases {
		// tokens全为0，应返回固定成本
		cost := CalculateCostDetailed(tc.model, 0, 0, 0, 0, 0)
		if !floatEquals(cost, tc.expected, 0.000001) {
			t.Errorf("%s: 成本 = %.6f, 期望 %.6f", tc.model, cost, tc.expected)
		}
	}

	// 如果有tokens，应按token计费（固定成本不叠加）
	// grok-imagine-image InputPrice=0, OutputPrice=0, 所以token成本为0，回退到固定成本
	cost := CalculateCostDetailed("grok-imagine-image", 1000, 0, 0, 0, 0)
	if !floatEquals(cost, 0.02, 0.000001) {
		t.Errorf("grok-imagine-image 有tokens但无token定价，应回退到固定成本: %.6f", cost)
	}

	// 模糊匹配测试
	cost = CalculateCostDetailed("grok-2-image-1212-custom", 0, 0, 0, 0, 0)
	if !floatEquals(cost, 0.07, 0.000001) {
		t.Errorf("grok-2-image-1212-custom 模糊匹配: 成本 = %.6f, 期望 0.07", cost)
	}

	// 视频模型：按秒计费，当前无duration信息，应返回0
	cost = CalculateCostDetailed("grok-imagine-video", 0, 0, 0, 0, 0)
	if cost != 0 {
		t.Errorf("grok-imagine-video 无duration时应返回0, 实际: %.6f", cost)
	}
	cost = CalculateCostDetailed("grok-imagine-video-1.5", 0, 0, 0, 0, 0)
	if cost != 0 {
		t.Errorf("grok-imagine-video-1.5 无duration时应返回0, 实际: %.6f", cost)
	}

	// 视频模型没有 duration 解析链路，不能假装已支持计费。
	for _, model := range []string{"grok-imagine-video", "grok-imagine-video-1.5"} {
		pricing, ok := getPricing(model)
		if !ok {
			pricing, ok = fuzzyMatchModel(model)
		}
		if ok {
			t.Fatalf("%s should not be priced without duration billing support: %+v", model, pricing)
		}
	}
}

func TestCalculateCost_MiniMaxModels(t *testing.T) {
	// 来源: https://api.pricepertoken.com/api/provider-pricing-history/?provider=minimax
	testCases := []struct {
		model  string
		input  float64
		output float64
	}{
		{"minimax-01", 0.20, 1.10},
		{"minimax-m1", 0.40, 2.20},
		{"minimax-m2", 0.255, 1.00},
		{"minimax-m2.1", 0.29, 0.95},
		{"minimax-m3.1-flash", 0.15, 0.60},
	}

	for _, tc := range testCases {
		cost := CalculateCostDetailed(tc.model, 1_000_000, 1_000_000, 0, 0, 0)
		expected := tc.input + tc.output
		if !floatEquals(cost, expected, 0.000001) {
			t.Errorf("%s: 成本 = %.6f, 期望 %.6f", tc.model, cost, expected)
		}
	}

	if got := CalculateCostDetailed("MiniMax-M4", 1_000_000, 2_000_000, 3_000_000, 0, 0); !floatEquals(got, 7.15, 0.000001) {
		t.Errorf("MiniMax-M4 input, output and cache read cost = %v, want 7.15", got)
	}

	// 模糊匹配测试
	cost := CalculateCostDetailed("minimax-m2-20260101", 1_000_000, 1_000_000, 0, 0, 0)
	expected := 0.255 + 1.00
	if !floatEquals(cost, expected, 0.000001) {
		t.Errorf("minimax-m2 模糊匹配: 成本 = %.6f, 期望 %.6f", cost, expected)
	}

	// Flash 的上下文窗口虽与 M3 相同，但不使用 M3 的长上下文加价。
	flashCost := CalculateCostDetailed("MiniMax-M3.1-Flash-20261001", 1_000_000, 1_000_000, 1_000_000, 0, 0)
	flashExpected := 0.15 + 0.60 + 0.015
	if !floatEquals(flashCost, flashExpected, 0.000001) {
		t.Errorf("MiniMax-M3.1-Flash 模糊匹配: 成本 = %.6f, 期望 %.6f", flashCost, flashExpected)
	}

	m3Tests := []struct {
		name            string
		model           string
		inputTokens     int
		outputTokens    int
		cacheReadTokens int
		expected        float64
	}{
		{
			name:            "MiniMax-M3 <=512k uses standard tier",
			model:           "minimax-m3",
			inputTokens:     512_000,
			outputTokens:    1_000_000,
			cacheReadTokens: 1_000_000,
			expected:        512_000*0.30/1_000_000 + 1.20 + 0.06,
		},
		{
			name:            "MiniMax-M3 >512k uses long-context tier",
			model:           "minimax-m3",
			inputTokens:     512_001,
			outputTokens:    1_000_000,
			cacheReadTokens: 1_000_000,
			expected:        512_001*0.60/1_000_000 + 2.40 + 0.12,
		},
		{
			name:            "MiniMax-M3 fuzzy match preserves tiered pricing",
			model:           "minimax-m3-20260601",
			inputTokens:     512_001,
			outputTokens:    1_000_000,
			cacheReadTokens: 1_000_000,
			expected:        512_001*0.60/1_000_000 + 2.40 + 0.12,
		},
	}
	for _, tc := range m3Tests {
		cost := CalculateCostDetailed(tc.model, tc.inputTokens, tc.outputTokens, tc.cacheReadTokens, 0, 0)
		if !floatEquals(cost, tc.expected, 0.000001) {
			t.Errorf("%s: 成本 = %.6f, 期望 %.6f", tc.name, cost, tc.expected)
		}
	}
}

// TestCalculateCost_OpusCacheRead 验证Opus模型缓存读取定价（10%价）
// 参考：https://docs.claude.com/en/docs/about-claude/pricing
// Opus缓存读取价格 = 基础输入价格 × 0.1（90%折扣）
// 而Sonnet/Haiku缓存读取价格 = 基础输入价格 × 0.1（90%折扣）
func TestCalculateCost_OpusCacheRead(t *testing.T) {
	// 场景：Claude Opus 4.5 使用 Prompt Caching
	// 数据来源：用户实际请求
	// 提示 tokens: 8
	// 缓存读取 tokens: 53660
	// 缓存创建 tokens: 816
	// 补全 tokens: 269
	cost := CalculateCostDetailed("claude-opus-4-5-20251101", 8, 269, 53660, 816, 0)

	// 预期计算（Opus缓存倍率=0.1）：
	// Input: 8 × $5.00 / 1M = $0.00004
	// Cache Read: 53660 × ($5.00 × 0.1) / 1M = $0.02683
	// Cache Creation: 816 × ($5.00 × 1.25) / 1M = $0.0051
	// Output: 269 × $25.00 / 1M = $0.006725
	// Total: $0.038695
	expected := 0.038695
	if !floatEquals(cost, expected, 0.000001) {
		t.Errorf("Opus 4.5带缓存成本 = %.6f, 期望 %.6f", cost, expected)
	}

	t.Logf("[INFO] Opus缓存定价验证通过: $%.6f", cost)
}

// floatEquals 浮点数相等比较（带误差容忍）
func floatEquals(a, b, epsilon float64) bool {
	diff := a - b
	if diff < 0 {
		diff = -diff
	}
	return diff < epsilon
}

func TestCalculateCost_Gpt4oLegacyFuzzy(t *testing.T) {
	// 验证gpt-4o-legacy带日期后缀能正确匹配到legacy价格
	cost := CalculateCostDetailed("gpt-4o-legacy-2024-05-13", 1000, 1000, 0, 0, 0)

	// gpt-4o-legacy: input=$5/1M, output=$15/1M
	// 1000×$5/1M + 1000×$15/1M = $0.02
	expected := 0.02

	if !floatEquals(cost, expected, 0.000001) {
		t.Errorf("gpt-4o-legacy-2024-05-13应匹配legacy价格: 实际$%.6f, 期望$%.6f", cost, expected)
	} else {
		t.Logf("[INFO] gpt-4o-legacy带后缀正确匹配: $%.6f", cost)
	}

	// 验证不会误匹配到gpt-4o
	gpt4oCost := CalculateCostDetailed("gpt-4o", 1000, 1000, 0, 0, 0)
	if floatEquals(cost, gpt4oCost, 0.000001) {
		t.Errorf("gpt-4o-legacy和gpt-4o价格应不同！legacy=$%.6f, gpt-4o=$%.6f", cost, gpt4oCost)
	}
}

// TestCalculateCostDetailed_5mVs1hCache 验证5分钟和1小时缓存的定价差异
// 参考: https://platform.claude.com/docs/en/build-with-claude/prompt-caching
// - 5m缓存写入: 基础价格 × 1.25
// - 1h缓存写入: 基础价格 × 2.0
// - 缓存读取: 基础价格 × 0.1（两种时长相同）
func TestCalculateCostDetailed_5mVs1hCache(t *testing.T) {
	model := "claude-sonnet-4-5"
	// 基础价格: input=$3/MTok, output=$15/MTok

	// 场景1: 仅5m缓存写入 1000 tokens
	cost5m := CalculateCostDetailed(model, 0, 0, 0, 1000, 0)
	// 预期: 1000 × ($3 × 1.25) / 1M = $0.003750
	expected5m := 0.003750
	if !floatEquals(cost5m, expected5m, 0.000001) {
		t.Errorf("5m缓存写入成本错误: 实际$%.6f, 期望$%.6f", cost5m, expected5m)
	}

	// 场景2: 仅1h缓存写入 1000 tokens
	cost1h := CalculateCostDetailed(model, 0, 0, 0, 0, 1000)
	// 预期: 1000 × ($3 × 2.0) / 1M = $0.006000
	expected1h := 0.006000
	if !floatEquals(cost1h, expected1h, 0.000001) {
		t.Errorf("1h缓存写入成本错误: 实际$%.6f, 期望$%.6f", cost1h, expected1h)
	}

	// 场景3: 混合使用 - 500 tokens 5m缓存 + 500 tokens 1h缓存
	costMixed := CalculateCostDetailed(model, 0, 0, 0, 500, 500)
	// 预期: 500 × ($3 × 1.25) / 1M + 500 × ($3 × 2.0) / 1M = $0.004875
	expectedMixed := 0.004875
	if !floatEquals(costMixed, expectedMixed, 0.000001) {
		t.Errorf("混合缓存写入成本错误: 实际$%.6f, 期望$%.6f", costMixed, expectedMixed)
	}

	// 验证定价关系: 1h缓存应该是5m缓存的1.6倍 (2.0 / 1.25)
	ratio := cost1h / cost5m
	expectedRatio := 1.6
	if !floatEquals(ratio, expectedRatio, 0.01) {
		t.Errorf("1h/5m缓存价格比例错误: 实际%.2f, 期望%.2f", ratio, expectedRatio)
	}

	t.Logf("[INFO] 5m缓存: $%.6f (1.25x基础价)", cost5m)
	t.Logf("[INFO] 1h缓存: $%.6f (2.0x基础价)", cost1h)
	t.Logf("[INFO] 混合缓存: $%.6f", costMixed)
	t.Logf("[INFO] 1h/5m价格比例: %.2fx", ratio)
}

// TestCalculateCostDetailed_CompleteScenario 完整场景测试
// 验证包含所有token类型的复杂请求
func TestCalculateCostDetailed_CompleteScenario(t *testing.T) {
	model := "claude-sonnet-4-5"
	// 场景: 普通输入100 + 输出200 + 缓存读1000 + 5m缓存写500 + 1h缓存写300

	cost := CalculateCostDetailed(model, 100, 200, 1000, 500, 300)

	// 预期计算:
	// 1. 普通输入: 100 × $3 / 1M = $0.000300
	// 2. 输出: 200 × $15 / 1M = $0.003000
	// 3. 缓存读: 1000 × ($3 × 0.1) / 1M = $0.000300
	// 4. 5m缓存写: 500 × ($3 × 1.25) / 1M = $0.001875
	// 5. 1h缓存写: 300 × ($3 × 2.0) / 1M = $0.001800
	// Total: $0.007275
	expected := 0.007275

	if !floatEquals(cost, expected, 0.000001) {
		t.Errorf("完整场景成本错误: 实际$%.6f, 期望$%.6f", cost, expected)
	}

	t.Logf("[INFO] 完整场景测试通过")
	t.Logf("  普通输入: 100 tokens → $0.000300")
	t.Logf("  输出: 200 tokens → $0.003000")
	t.Logf("  缓存读: 1000 tokens → $0.000300")
	t.Logf("  5m缓存写: 500 tokens → $0.001875")
	t.Logf("  1h缓存写: 300 tokens → $0.001800")
	t.Logf("  总计: $%.6f", cost)
}

// 旧的 CalculateCost() 兼容壳已删除，避免重复API与歧义参数。

// ============================================================================
// Anthropic Fast Mode 测试
// ============================================================================

func TestIsFastModeModel(t *testing.T) {
	tests := []struct {
		model string
		want  bool
	}{
		{"claude-opus-5", true},
		{"claude-opus-5-5", true},
		{"claude-opus-5-20260801", true},
		{"claude-opus-4-8", true},
		{"claude-opus-4-8-20260701", true},
		{"Claude-Opus-4-8", true}, // 大小写不敏感
		{"claude-opus-4-6", false},
		{"claude-opus-4-6-20260301", false},
		{"claude-opus-4-5", false},
		{"claude-sonnet-4-6", false},
		{"gpt-5", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := IsFastModeModel(tt.model); got != tt.want {
			t.Errorf("IsFastModeModel(%q) = %v, 期望 %v", tt.model, got, tt.want)
		}
	}
}

func TestFastModeCost_WithCache(t *testing.T) {
	for _, test := range []struct {
		model string
		want  float64
	}{
		{"claude-opus-5", 0.085},
		{"claude-opus-4-8", 0.085},
		{"claude-opus-5-5", 0.066},
	} {
		t.Run(test.model, func(t *testing.T) {
			// 缓存读、5m 写、1h 写均叠加 fast 倍率；Opus 5.5 读缓存按输入价的 5%。
			got := CalculateStandardCostBreakdownWithPrice(test.model, "fast", OpenAIRateCardAPI, time.Time{}, nil, 1000, 500, 5000, 2000, 1000, 0, 0)
			if !floatEquals(got.Total, test.want, 1e-12) {
				t.Fatalf("fast cost=%v, want %v", got.Total, test.want)
			}
		})
	}
}

func TestCalculateCost_Mythos(t *testing.T) {
	for _, test := range []struct {
		model          string
		cacheReadPrice float64
	}{
		{"claude-mythos-5", 1},
		{"claude-mythos-5-1", 0.25},
		{"claude-mythos-5-1-20261001", 0.25},
	} {
		t.Run(test.model, func(t *testing.T) {
			got := CalculateStandardCostBreakdownWithPrice(test.model, "", OpenAIRateCardAPI, time.Time{}, nil, 250_000, 1_000, 100_000, 1_000, 1_000, 0, 0)
			want := 2.5 + 0.05 + 0.1*test.cacheReadPrice + 0.0125 + 0.02
			if got.Input.PricePerMillion != 10 || got.Output.PricePerMillion != 50 ||
				got.CacheRead.PricePerMillion != test.cacheReadPrice || !floatEquals(got.Total, want, 1e-12) {
				t.Fatalf("breakdown=%+v, want total %v", got, want)
			}
		})
	}
}

func TestFastModeCost_VsStandard(t *testing.T) {
	// 验证 fast mode 与标准模式的价格差异
	// 标准模式统一价格: Input=$5, Output=$25（全1M窗口）
	// Fast mode 统一: Input=$10, Output=$50
	inputTokens := 250000

	standardCost := CalculateCostDetailed("claude-opus-5", inputTokens, 1000, 0, 0, 0)
	fastCost := CalculateStandardCostBreakdownWithPrice("claude-opus-5", "fast", OpenAIRateCardAPI, time.Time{}, nil, inputTokens, 1000, 0, 0, 0, 0, 0).Total

	// 标准: 250000×$5/1M + 1000×$25/1M = $1.275
	expectedStandard := 1.275
	if !floatEquals(standardCost, expectedStandard, 0.000001) {
		t.Errorf("标准模式成本 = %.6f, 期望 %.6f", standardCost, expectedStandard)
	}

	// Fast: 250000×$10/1M + 1000×$50/1M = $2.55
	expectedFast := 2.55
	if !floatEquals(fastCost, expectedFast, 0.000001) {
		t.Errorf("Fast mode 成本 = %.6f, 期望 %.6f", fastCost, expectedFast)
	}

	// Opus 5/4.8 fast mode 是标准价格的2倍（$10/$5, $50/$25）
	if !floatEquals(fastCost, standardCost*2.0, 0.000001) {
		t.Errorf("Fast mode 应为标准成本的2倍: fast=%.6f, standard×2=%.6f", fastCost, standardCost*2.0)
	}
}

/**
 * @brief 验证 fast 倍率仅应用于支持的模型，不扩展到旧版 Fable/Mythos。
 * @param t 测试上下文。
 */
func TestCalculateStandardCostBreakdown_FastModeEligibility(t *testing.T) {
	tests := []struct {
		model           string
		wantInputPrice  float64
		wantOutputPrice float64
	}{
		{model: "claude-opus-5-5", wantInputPrice: 8, wantOutputPrice: 40},
		{model: "claude-opus-5", wantInputPrice: 10, wantOutputPrice: 50},
		{model: "claude-opus-4-8", wantInputPrice: 10, wantOutputPrice: 50},
		{model: "claude-opus-4-6", wantInputPrice: 5, wantOutputPrice: 25},
		{model: "claude-sonnet-4-6", wantInputPrice: 3, wantOutputPrice: 15},
		{model: "claude-fable-5-1", wantInputPrice: 10, wantOutputPrice: 50},
		{model: "claude-mythos-5-1", wantInputPrice: 10, wantOutputPrice: 50},
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			breakdown := CalculateStandardCostBreakdownWithPrice(tt.model, "fast", OpenAIRateCardAPI, time.Time{}, nil, 1_000, 1_000, 0, 0, 0, 0, 0)
			if breakdown.Input.PricePerMillion != tt.wantInputPrice || breakdown.Output.PricePerMillion != tt.wantOutputPrice {
				t.Fatalf("fast pricing for %q = input %.2f/output %.2f, want %.2f/%.2f", tt.model,
					breakdown.Input.PricePerMillion, breakdown.Output.PricePerMillion, tt.wantInputPrice, tt.wantOutputPrice)
			}
		})
	}
}

func TestFastModeCost_NegativeTokens(t *testing.T) {
	cost := CalculateStandardCostBreakdownWithPrice("claude-opus-5", "fast", OpenAIRateCardAPI, time.Time{}, nil, -1, 100, 0, 0, 0, 0, 0).Total
	if cost != 0.0 {
		t.Errorf("负数token应返回0, 实际 %.6f", cost)
	}
}

func TestFastModeCost_ZeroTokens(t *testing.T) {
	cost := CalculateStandardCostBreakdownWithPrice("claude-opus-5", "fast", OpenAIRateCardAPI, time.Time{}, nil, 0, 0, 0, 0, 0, 0, 0).Total
	if cost != 0.0 {
		t.Errorf("零token应返回0, 实际 %.6f", cost)
	}
}

func TestInstalledModelCatalogCalculatesRemoteTierPrices(t *testing.T) {
	RestoreEmbeddedModelCatalog()
	t.Cleanup(RestoreEmbeddedModelCatalog)

	snapshot := &ModelCatalogSnapshot{
		Version: ModelCatalogSchemaVersion,
		Models: []ModelCatalogEntry{
			{
				ID: "gpt-next", Provider: "openai",
				Pricing: ModelPricing{InputPrice: 2, OutputPrice: 8, CacheReadPrice: 0.2, HasCacheReadPrice: true},
			},
			{
				ID: "gpt-5", Provider: "openai",
				Pricing: ModelPricing{InputPrice: 4, OutputPrice: 8, CacheReadPrice: 0.4, HasCacheReadPrice: true},
			},
			{
				ID: "gpt-tiered", Provider: "openai",
				Pricing: ModelPricing{TokenPricingTiers: []TokenPricingTier{
					{MaxInputTokens: 272000, InputPrice: 1, OutputPrice: 2, CacheReadPrice: 0.1, HasCacheReadPrice: true},
					{MaxInputTokens: 0, InputPrice: 3, OutputPrice: 6, CacheReadPrice: 0.3, HasCacheReadPrice: true},
				}},
			},
		},
	}
	if err := InstallModelCatalog(snapshot, "models.dev"); err != nil {
		t.Fatal(err)
	}

	if got := CalculateCostDetailed("gpt-next", 1_000_000, 1_000_000, 1_000_000, 0, 0); got != 10.2 {
		t.Fatalf("new model cost = %v, want 10.2", got)
	}
	if got := CalculateCostDetailed("gpt-5", 1_000_000, 1_000_000, 1_000_000, 0, 0); got != 12.4 {
		t.Fatalf("overridden model cost = %v, want 12.4", got)
	}
	if got := CalculateCostDetailed("gpt-tiered", 300_000, 1_000_000, 1_000_000, 0, 0); got != 7.2 {
		t.Fatalf("high tier cache-read cost = %v, want 7.2", got)
	}
}

func TestInstalledModelCatalogPreservesEmbeddedSemanticsForPartialRemotePricing(t *testing.T) {
	RestoreEmbeddedModelCatalog()
	t.Cleanup(RestoreEmbeddedModelCatalog)

	snapshot := &ModelCatalogSnapshot{
		Version: ModelCatalogSchemaVersion,
		Models: []ModelCatalogEntry{
			{
				ID: "grok-4.5", Provider: "xai",
				Pricing: ModelPricing{InputPrice: 1, OutputPrice: 2},
			},
			{
				ID: "qwen3-max", Provider: "alibaba",
				Pricing: ModelPricing{InputPrice: 1, OutputPrice: 2},
			},
		},
	}
	if err := InstallModelCatalog(snapshot, "models.dev"); err != nil {
		t.Fatal(err)
	}

	if got := CalculateCostDetailed("grok-4.5", 100_000, 100_000, 0, 0, 0); !floatEquals(got, 0.3, 0.000000001) {
		t.Fatalf("remote base prices cost = %v, want 0.3", got)
	}
	if got := CalculateCostDetailed("grok-4.5", 0, 0, 300_000, 0, 0); !floatEquals(got, 0.3, 0.000000001) {
		t.Fatalf("legacy high-context cache cost = %v, want 0.3", got)
	}
	if got := CalculateCostDetailed("qwen3-max", 64_000, 0, 0, 0, 0); !floatEquals(got, 0.1536, 0.000000001) {
		t.Fatalf("embedded token tier cost = %v, want 0.1536", got)
	}
}

func TestInstalledModelCatalogPrioritizesRemoteExactAlias(t *testing.T) {
	RestoreEmbeddedModelCatalog()
	t.Cleanup(RestoreEmbeddedModelCatalog)

	snapshot := &ModelCatalogSnapshot{
		Version: ModelCatalogSchemaVersion,
		Models: []ModelCatalogEntry{{
			ID: "gpt-5.1", Provider: "openai",
			Pricing: ModelPricing{TokenPricingTiers: []TokenPricingTier{
				{MaxInputTokens: 272_000, InputPrice: 7, OutputPrice: 11, CacheReadPrice: 1.3, HasCacheReadPrice: true},
				{MaxInputTokens: 0, InputPrice: 17, OutputPrice: 19, CacheReadPrice: 2.3, HasCacheReadPrice: true},
			}},
		}},
	}
	if err := InstallModelCatalog(snapshot, "models.dev"); err != nil {
		t.Fatal(err)
	}

	const want = 26.4
	for _, model := range []string{"gpt-5.1", "gpt-5.1-2026-07-10"} {
		got := CalculateCostDetailed(model, 300_000, 1_000_000, 1_000_000, 0, 0)
		if !floatEquals(got, want, 0.000000001) {
			t.Errorf("model=%q cost = %v, want %v", model, got, want)
		}
	}
}
