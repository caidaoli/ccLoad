package util

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"regexp"
	"strings"
)

const (
	// MaxCustomModelPricingJSONBytes bounds the persisted setting before parsing.
	MaxCustomModelPricingJSONBytes = 1 << 20
	// MaxCustomModelPricingModels prevents an unbounded pricing/prefix snapshot.
	MaxCustomModelPricingModels = 512
)

var customModelIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._:/-]*$`)

/**
 * @brief 自定义价格契约（美元/百万 token）；nil 与显式 0 分别表示未配置和免费。
 */
type CustomModelPrice struct {
	InputPrice             *float64 `json:"input_price,omitempty"`
	OutputPrice            *float64 `json:"output_price,omitempty"`
	CacheReadPrice         *float64 `json:"cache_read_price,omitempty"`
	CacheReadPriceHigh     *float64 `json:"cache_read_price_high,omitempty"`
	CacheWritePrice        *float64 `json:"cache_write_price,omitempty"`
	CacheWritePriceHigh    *float64 `json:"cache_write_price_high,omitempty"`
	CacheWrite12hPrice     *float64 `json:"cache_write_12h_price,omitempty"`      ///< OpenAI 12h 写入价；nil 时显式通用写价继续按平价计费。
	CacheWrite12hPriceHigh *float64 `json:"cache_write_12h_price_high,omitempty"` ///< 高上下文 OpenAI 12h 写入价。
	InputPriceHigh         *float64 `json:"input_price_high,omitempty"`
	OutputPriceHigh        *float64 `json:"output_price_high,omitempty"`
}

/**
 * @brief 按固定顺序遍历全部自定义价格字段。
 * @return 价格指针列表；nil 元素表示未配置。
 */
func (p *CustomModelPrice) fields() [10]*float64 {
	return [10]*float64{
		p.InputPrice, p.OutputPrice, p.CacheReadPrice, p.CacheReadPriceHigh,
		p.CacheWritePrice, p.CacheWritePriceHigh, p.CacheWrite12hPrice, p.CacheWrite12hPriceHigh, p.InputPriceHigh, p.OutputPriceHigh,
	}
}

// IsEmpty reports whether no price field is set.
func (p *CustomModelPrice) IsEmpty() bool {
	if p == nil {
		return true
	}
	for _, value := range p.fields() {
		if value != nil {
			return false
		}
	}
	return true
}

// Clone returns an independent copy.
func (p *CustomModelPrice) Clone() *CustomModelPrice {
	if p == nil {
		return nil
	}
	clonePrice := func(value *float64) *float64 {
		if value == nil {
			return nil
		}
		copied := *value
		return &copied
	}
	return &CustomModelPrice{
		InputPrice:             clonePrice(p.InputPrice),
		OutputPrice:            clonePrice(p.OutputPrice),
		CacheReadPrice:         clonePrice(p.CacheReadPrice),
		CacheReadPriceHigh:     clonePrice(p.CacheReadPriceHigh),
		CacheWritePrice:        clonePrice(p.CacheWritePrice),
		CacheWritePriceHigh:    clonePrice(p.CacheWritePriceHigh),
		CacheWrite12hPrice:     clonePrice(p.CacheWrite12hPrice),
		CacheWrite12hPriceHigh: clonePrice(p.CacheWrite12hPriceHigh),
		InputPriceHigh:         clonePrice(p.InputPriceHigh),
		OutputPriceHigh:        clonePrice(p.OutputPriceHigh),
	}
}

// Equal compares field presence and values.
func (p *CustomModelPrice) Equal(other *CustomModelPrice) bool {
	if p.IsEmpty() || other.IsEmpty() {
		return p.IsEmpty() == other.IsEmpty()
	}
	left, right := p.fields(), other.fields()
	for i := range left {
		if (left[i] == nil) != (right[i] == nil) || (left[i] != nil && *left[i] != *right[i]) {
			return false
		}
	}
	return true
}

// ModelPricing validates a channel model price and converts it to the calculator representation.
// 与渠道价格编辑器同一规则：输入/输出价必填（留空会按 0 计费，几乎总是漏填）；填写任一高上下文
// 价格时，高上下文输入/输出价也必填。API、CSV、批量导入与存储读写都经过这里，前端之外同样拦截。
func (p *CustomModelPrice) ModelPricing() (ModelPricing, error) {
	if p == nil {
		return ModelPricing{}, fmt.Errorf("pricing is empty")
	}
	type requiredField struct {
		name  string
		value *float64
	}
	required := []requiredField{{"input_price", p.InputPrice}, {"output_price", p.OutputPrice}}
	if p.InputPriceHigh != nil || p.OutputPriceHigh != nil || p.CacheReadPriceHigh != nil || p.CacheWritePriceHigh != nil || p.CacheWrite12hPriceHigh != nil {
		required = append(required,
			requiredField{"input_price_high", p.InputPriceHigh}, requiredField{"output_price_high", p.OutputPriceHigh})
	}
	for _, field := range required {
		if field.value == nil {
			return ModelPricing{}, fmt.Errorf("%s is required", field.name)
		}
	}
	return normalizeCustomModelPricing(*p)
}

// ParseCustomModelPricing parses and normalizes the model_custom_pricing setting.
// An empty object clears all overrides. The returned map is detached from the input.
func ParseCustomModelPricing(value string) (map[string]ModelPricing, error) {
	if len(value) > MaxCustomModelPricingJSONBytes {
		return nil, fmt.Errorf("custom pricing JSON exceeds %d bytes", MaxCustomModelPricingJSONBytes)
	}
	decoder := json.NewDecoder(bytes.NewReader([]byte(value)))
	first, err := decoder.Token()
	if err != nil {
		return nil, fmt.Errorf("decode custom pricing JSON: %w", err)
	}
	start, ok := first.(json.Delim)
	if !ok || start != '{' {
		return nil, fmt.Errorf("custom pricing must be a JSON object")
	}
	raw := make(map[string]json.RawMessage)
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return nil, fmt.Errorf("decode custom pricing model id: %w", err)
		}
		key, ok := keyToken.(string)
		if !ok {
			return nil, fmt.Errorf("custom pricing model id must be a string")
		}
		if _, exists := raw[key]; exists {
			return nil, fmt.Errorf("duplicate custom pricing model id %q", key)
		}
		var objectData json.RawMessage
		if err := decoder.Decode(&objectData); err != nil {
			return nil, fmt.Errorf("decode custom pricing model %q: %w", key, err)
		}
		raw[key] = objectData
	}
	if end, err := decoder.Token(); err != nil || end != json.Delim('}') {
		if err != nil {
			return nil, fmt.Errorf("decode custom pricing JSON object: %w", err)
		}
		return nil, fmt.Errorf("custom pricing must be a JSON object")
	}
	if err := decoder.Decode(&struct{}{}); err == nil {
		return nil, fmt.Errorf("custom pricing JSON contains multiple values")
	} else if err != io.EOF {
		return nil, fmt.Errorf("decode custom pricing JSON trailing data: %w", err)
	}
	if len(raw) > MaxCustomModelPricingModels {
		return nil, fmt.Errorf("custom pricing contains more than %d models", MaxCustomModelPricingModels)
	}

	result := make(map[string]ModelPricing, len(raw))
	for rawID, objectData := range raw {
		id := strings.ToLower(strings.TrimSpace(rawID))
		if !customModelIDPattern.MatchString(id) || strings.ContainsAny(id, " \t\r\n") {
			return nil, fmt.Errorf("invalid custom pricing model id %q", rawID)
		}
		if _, exists := result[id]; exists {
			return nil, fmt.Errorf("duplicate custom pricing model id after normalization %q", id)
		}
		if bytes.Equal(bytes.TrimSpace(objectData), []byte("null")) {
			return nil, fmt.Errorf("model %q must be a JSON object", id)
		}
		if err := validateCustomPricingTarget(id); err != nil {
			return nil, err
		}
		if err := validateCustomPricingFieldNames(objectData); err != nil {
			return nil, fmt.Errorf("model %q: %w", id, err)
		}
		if err := rejectCustomPricingNulls(objectData); err != nil {
			return nil, fmt.Errorf("model %q: %w", id, err)
		}
		objectDecoder := json.NewDecoder(bytes.NewReader(objectData))
		objectDecoder.DisallowUnknownFields()
		var object CustomModelPrice
		if err := objectDecoder.Decode(&object); err != nil {
			return nil, fmt.Errorf("model %q must be a JSON object: %w", id, err)
		}
		if err := objectDecoder.Decode(&struct{}{}); err != io.EOF {
			return nil, fmt.Errorf("model %q contains trailing JSON data", id)
		}
		pricing, err := normalizeCustomModelPricing(object)
		if err != nil {
			return nil, fmt.Errorf("model %q: %w", id, err)
		}
		result[id] = pricing
	}
	return result, nil
}

// validateCustomPricingTarget 拒绝覆盖系统分层定价的模型。
// 自定义价格只能表达基础价与高上下文两档，无法表达系统分层表；
// 一旦覆盖，系统分层（Qwen 全系价格只存在分层里）会被静默丢弃导致计费归零或降档。
func validateCustomPricingTarget(id string) error {
	snapshot := activeModelPricing.Load()
	if snapshot == nil {
		return nil
	}
	pricing, ok := lookupModelPricingWithFallback(
		snapshot.systemPricing, snapshot.systemAliases, snapshot.systemPrefixBuckets, id,
	)
	if ok && len(pricing.TokenPricingTiers) > 0 {
		return fmt.Errorf("model %q uses system token-tier pricing and cannot be overridden", id)
	}
	return nil
}

func normalizeCustomModelPricing(raw CustomModelPrice) (ModelPricing, error) {
	pricing := ModelPricing{}
	assignPrice := func(name string, value *float64, dst *float64) error {
		if value == nil {
			return nil
		}
		if err := validateCustomPrice(name, *value); err != nil {
			return err
		}
		*dst = *value
		return nil
	}
	for _, field := range []struct {
		name  string
		value *float64
		dst   *float64
	}{
		{"input_price", raw.InputPrice, &pricing.InputPrice},
		{"output_price", raw.OutputPrice, &pricing.OutputPrice},
		{"cache_read_price", raw.CacheReadPrice, &pricing.CacheReadPrice},
		{"cache_read_price_high", raw.CacheReadPriceHigh, &pricing.CacheReadPriceHigh},
		{"cache_write_price", raw.CacheWritePrice, &pricing.CacheWritePrice},
		{"cache_write_price_high", raw.CacheWritePriceHigh, &pricing.CacheWritePriceHigh},
		{"cache_write_12h_price", raw.CacheWrite12hPrice, &pricing.CacheWrite12hPrice},
		{"cache_write_12h_price_high", raw.CacheWrite12hPriceHigh, &pricing.CacheWrite12hPriceHigh},
		{"input_price_high", raw.InputPriceHigh, &pricing.InputPriceHigh},
		{"output_price_high", raw.OutputPriceHigh, &pricing.OutputPriceHigh},
	} {
		if err := assignPrice(field.name, field.value, field.dst); err != nil {
			return ModelPricing{}, err
		}
	}
	pricing.HasInputPriceHigh = raw.InputPriceHigh != nil
	// 缓存价没有独立的启用开关：填了（含显式 0）就按填的值算，
	// 留空则按基础价 × 系列倍率回退。
	if raw.CacheReadPrice != nil {
		pricing.HasCacheReadPrice = true
	}
	if raw.CacheReadPriceHigh != nil {
		pricing.HasCacheReadPriceHigh = true
	}
	if raw.CacheWritePrice != nil {
		pricing.HasCacheWritePrice = true
	}
	if raw.CacheWritePriceHigh != nil {
		pricing.HasCacheWritePriceHigh = true
	}
	pricing.HasCacheWrite12hPrice = raw.CacheWrite12hPrice != nil
	pricing.HasCacheWrite12hPriceHigh = raw.CacheWrite12hPriceHigh != nil
	// 旧平价覆盖不因引入 TTL 明细变价；显式 0 同样保留。
	if raw.CacheWrite12hPrice == nil && raw.CacheWritePrice != nil {
		pricing.CacheWrite12hPrice = *raw.CacheWritePrice
		pricing.HasCacheWrite12hPrice = true
	}
	if raw.CacheWrite12hPrice == nil && raw.CacheWrite12hPriceHigh == nil && raw.CacheWritePriceHigh != nil {
		pricing.CacheWrite12hPriceHigh = *raw.CacheWritePriceHigh
		pricing.HasCacheWrite12hPriceHigh = true
	}
	return pricing, nil
}

func validateCustomPrice(name string, value float64) error {
	if value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
		return fmt.Errorf("%s must be finite and non-negative", name)
	}
	return nil
}

func rejectCustomPricingNulls(data []byte) error {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return fmt.Errorf("invalid JSON value: %w", err)
	}
	var walk func(any) error
	walk = func(current any) error {
		switch typed := current.(type) {
		case nil:
			return fmt.Errorf("null values are not allowed")
		case []any:
			for _, item := range typed {
				if err := walk(item); err != nil {
					return err
				}
			}
		case map[string]any:
			for _, item := range typed {
				if err := walk(item); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(value)
}

func validateCustomPricingFieldNames(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return fmt.Errorf("model pricing must be an object: %w", err)
	}
	allowed := map[string]struct{}{
		"input_price": {}, "output_price": {}, "cache_read_price": {}, "cache_read_price_high": {},
		"cache_write_price": {}, "cache_write_price_high": {}, "cache_write_12h_price": {}, "cache_write_12h_price_high": {},
		"input_price_high": {}, "output_price_high": {},
	}
	for name := range fields {
		if _, ok := allowed[name]; !ok {
			return fmt.Errorf("unknown field %q", name)
		}
	}
	return nil
}

/**
 * @brief 原子替换自定义模型价格，连续清空时沿用当前目录快照。
 * @param pricing 自定义模型价格，空映射清除全部覆盖。
 * @return 模型或价格无效时返回错误，原快照保持不变。
 */
func InstallCustomModelPricing(pricing map[string]ModelPricing) error {
	normalized := make(map[string]ModelPricing, len(pricing))
	if len(pricing) > MaxCustomModelPricingModels {
		return fmt.Errorf("custom pricing contains more than %d models", MaxCustomModelPricingModels)
	}
	for rawID, entry := range pricing {
		id := strings.ToLower(strings.TrimSpace(rawID))
		if !customModelIDPattern.MatchString(id) || strings.ContainsAny(id, " \t\r\n") {
			return fmt.Errorf("invalid custom pricing model id %q", rawID)
		}
		if _, exists := normalized[id]; exists {
			return fmt.Errorf("duplicate custom pricing model id after normalization %q", id)
		}
		if err := validateCustomModelPricing(entry); err != nil {
			return fmt.Errorf("model %q: %w", id, err)
		}
		if err := validateCustomPricingTarget(id); err != nil {
			return err
		}
		normalized[id] = cloneModelPricing(entry)
	}

	modelPricingStateMu.Lock()
	if len(normalized) != 0 || len(activeCustomModelPricing) != 0 {
		activeCustomModelPricing = normalized
		activeModelPricing.Store(buildModelPricingSnapshot(installedModelCatalog, activeCustomModelPricing))
	}
	modelPricingStateMu.Unlock()
	return nil
}

// InstallCustomModelPricingJSON parses and atomically installs the setting value.
func InstallCustomModelPricingJSON(value string) error {
	pricing, err := ParseCustomModelPricing(value)
	if err != nil {
		return err
	}
	return InstallCustomModelPricing(pricing)
}

func validateCustomModelPricing(pricing ModelPricing) error {
	// 固定按次费率只由系统目录维护（图像模型）；自定义价格不提供该字段，
	// 若放行会让程序化调用塞进一个前端无法编辑、却覆盖系统图像计费的值。
	if pricing.FixedCostPerRequest != 0 {
		return fmt.Errorf("fixed_cost_per_request is not configurable")
	}
	for name, value := range map[string]float64{
		"input_price": pricing.InputPrice, "output_price": pricing.OutputPrice,
		"cache_read_price": pricing.CacheReadPrice, "cache_read_price_high": pricing.CacheReadPriceHigh,
		"cache_write_price": pricing.CacheWritePrice, "cache_write_price_high": pricing.CacheWritePriceHigh,
		"cache_write_12h_price": pricing.CacheWrite12hPrice, "cache_write_12h_price_high": pricing.CacheWrite12hPriceHigh,
		"input_price_high": pricing.InputPriceHigh, "output_price_high": pricing.OutputPriceHigh,
	} {
		if err := validateCustomPrice(name, value); err != nil {
			return err
		}
	}
	return nil
}

/**
 * @brief 为原生 Luna 决策请求选择输出免费的系统价，保留渠道及全局自定义覆盖优先级。
 * @param model 决策请求的计费模型。
 * @param channelPrice 当前渠道模型价格；非 nil 时原样返回。
 * @return 决策专用完整价目；nil 表示继续使用普通全局定价。
 * @note 仅用于 Decisions 调用，不改变相同模型的 Responses 定价。
 */
func DecisionModelPrice(model string, channelPrice *CustomModelPrice) *CustomModelPrice {
	if channelPrice != nil || !strings.HasPrefix(strings.ToLower(model), "gpt-6-luna") {
		return channelPrice
	}
	pricing, found := getPricing(model)
	if !found || pricing.isCustom {
		return nil
	}
	pricing = withEffectiveSystemDefaults(model, pricing)
	return &CustomModelPrice{
		InputPrice: new(pricing.InputPrice), OutputPrice: new(float64),
		CacheReadPrice: new(pricing.CacheReadPrice), CacheWritePrice: new(pricing.CacheWritePrice),
		CacheWrite12hPrice: new(pricing.CacheWrite12hPrice),
		InputPriceHigh:     new(pricing.InputPriceHigh), OutputPriceHigh: new(float64),
		CacheReadPriceHigh: new(pricing.CacheReadPriceHigh), CacheWritePriceHigh: new(pricing.CacheWritePriceHigh),
		CacheWrite12hPriceHigh: new(pricing.CacheWrite12hPriceHigh),
	}
}
