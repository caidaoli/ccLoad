package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"ccLoad/internal/cooldown"
	"ccLoad/internal/model"
	"ccLoad/internal/protocol"
	"ccLoad/internal/util"

	"github.com/tidwall/gjson"
)

/**
 * @brief 根据实际模型的原生协议编码单评分题或 Jev 双选择题
 * @param provider 实际模型的提供商
 * @param actualModel 最终重定向后的上游模型名
 * @param transcript 已完成隐私遮蔽的判断文本
 * @param levels 按强度升序排列的候选等级
 * @param prompt 已解析的提示词；包含 Depth 时保留 Jev 双题语义
 * @return 上游原生请求对象
 */
func reasoningDecisionBody(provider, actualModel, transcript string, levels []string, prompt model.ReasoningPrompt) map[string]any {
	state, _ := json.Marshal(map[string]string{"conversation": transcript})
	questionType := "score"
	if prompt.Depth != nil {
		questionType = "choice"
	}
	questions := make(map[string]systemOneQuestion)
	var openAIQuestions []map[string]any
	names := []string{"effort"}
	if prompt.Depth != nil && reasoningDepthLevels(levels) != nil {
		names = append(names, "depth")
	}
	for _, name := range names {
		instructions, criteria, questionLevels := prompt.Instructions, prompt.Criteria, levels
		if name == "depth" {
			instructions, criteria, questionLevels = prompt.Depth.Instructions, prompt.Depth.Criteria, reasoningDepthLevels(levels)
		}
		if provider == "openai" {
			openAIQuestions = append(openAIQuestions, openAIDecisionQuestion(name, questionType, instructions, questionLevels, criteria))
			continue
		}
		var encodedCriteria json.RawMessage
		if questionType == "score" {
			descriptions := make([]string, 0, len(questionLevels))
			for _, level := range questionLevels {
				descriptions = append(descriptions, criteria[level])
			}
			encodedCriteria, _ = json.Marshal(descriptions)
		} else {
			encodedCriteria = reasoningDecisionCriteria(questionLevels, criteria)
		}
		questions[name] = systemOneQuestion{questionType, instructions, encodedCriteria}
	}
	inputField := "state"
	if provider == "gemini" || provider == "openai" {
		inputField = "input"
	}
	body := map[string]any{"model": actualModel, inputField: string(state), "questions": questions}
	if provider == "openai" {
		body["questions"] = openAIQuestions
	}
	return body
}

/**
 * @brief 按给定次序编码 OpenAI Decisions 的选项，保持评分下标与调用方一致。
 * @param name 题名。
 * @param kind 题型，choice、score 或 predicate。
 * @param instructions 判断指令。
 * @param levels 有序选项或评分标签，二元题传 nil。
 * @param criteria 按标签索引的说明，可为空。
 * @return OpenAI 命名题目。
 */
func openAIDecisionQuestion(name, kind, instructions string, levels []string, criteria map[string]string) map[string]any {
	question := map[string]any{"name": name, "type": kind, "instructions": instructions}
	if kind == "predicate" {
		return question
	}
	optionsField, labelField := "levels", "label"
	if kind == "choice" {
		optionsField, labelField = "choices", "value"
	}
	options := make([]map[string]string, 0, len(levels))
	for _, level := range levels {
		option := map[string]string{labelField: level}
		if description := criteria[level]; description != "" {
			option["description"] = description
		}
		options = append(options, option)
	}
	question[optionsField] = options
	return question
}

/**
 * @brief 在渠道自定义规则生效前写入原生决策接口凭据。
 * @param header 待写入的上游请求头，已剥离客户端凭据。
 * @param provider 重定向后模型的提供商。
 * @param key 当前尝试选定的 API Key。
 */
func setDecisionAuth(header http.Header, provider, key string) {
	if provider == "gemini" {
		header.Set("x-goog-api-key", key)
	} else {
		header.Set("Authorization", "Bearer "+key)
	}
}

/**
 * @brief 决策请求体压缩门槛（字节）；更小的请求省下的传输不抵压缩开销
 */
const reasoningDecisionCompressMinBytes = 4 << 10

/**
 * @brief 按实际上游模型及其原生协议选择决策请求体编码
 * @param provider 实际模型使用的原生协议
 * @param actualModel 重定向和请求体规则生效后的上游模型名
 * @param header 已应用渠道请求规则的请求头
 * @param body 最终发送的明文 JSON
 * @return "zstd"、"gzip"；小请求、SubQ Snap、阿里云或请求规则已设置 Content-Encoding 时为空
 * @details 2026-11-16 官方端点实测：Jev 与 OpenAI 接受 zstd（OpenAI 拒收 gzip），Gemini 只接受 gzip
 * （zstd 返回 415），阿里云忽略 Content-Encoding 并把压缩字节当 JSON 解析，因此保持明文。
 * SubQ Snap 共用 Jev 协议，但官方端点对 zstd 和 gzip 均返回 JSON 解析错误（422）。
 * 第三方网关由调用方按渠道和域名在拒收后回退明文。
 */
func reasoningDecisionEncoding(provider, actualModel string, header http.Header, body []byte) string {
	if len(body) < reasoningDecisionCompressMinBytes || header.Get("Content-Encoding") != "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(actualModel), "subq-snap-") {
		return ""
	}
	switch provider {
	case "jev", "openai":
		return "zstd"
	case "gemini":
		return "gzip"
	}
	return ""
}

/**
 * @brief 拼接原生决策端点，保留已有版本前缀、完整端点和精确 URL
 * @param baseURL 渠道选定的 URL
 * @param provider 实际模型的提供商
 * @return 原生决策请求 URL；无效 URL 留给请求构造阶段报告
 */
func reasoningDecisionURL(baseURL, provider string) string {
	if model.HasExactUpstreamURLMarker(baseURL) {
		return model.StripExactUpstreamURLMarker(baseURL)
	}
	path := "/v1/systemone"
	switch provider {
	case "aliyun":
		path = "/compatible-mode/v1/systemone"
	case "gemini":
		path = "/v1beta/decisions"
	case "openai":
		path = "/v1/decisions"
	}
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return buildUpstreamURL(baseURL, path, "")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	endpoint := path[strings.LastIndex(path, "/"):]
	switch {
	case strings.HasSuffix(parsed.Path, endpoint):
	case strings.HasSuffix(parsed.Path, "/v1"), strings.HasSuffix(parsed.Path, "/v1beta"):
		parsed.Path += endpoint
	case provider == "aliyun" && strings.HasSuffix(parsed.Path, "/compatible-mode"):
		parsed.Path += "/v1/systemone"
	default:
		parsed.Path += path
	}
	parsed.RawPath = ""
	return parsed.String()
}

/**
 * @brief 读取指定题目，兼容原生对象题集与 OpenAI 命名数组
 * @param response 上游 JSON 响应
 * @param provider 实际模型的提供商
 * @param name 题目名称
 * @return 题目原始结果；缺失时返回不存在的结果
 */
func reasoningDecisionAnswer(response []byte, provider, name string) gjson.Result {
	answers := gjson.GetBytes(response, "answers")
	if provider != "openai" {
		return answers.Get(name)
	}
	for _, answer := range answers.Array() {
		if answer.Get("name").String() == name {
			return answer
		}
	}
	return gjson.Result{}
}

/**
 * @brief 按判断模型校准的 Jev 双题概率阈值
 */
type reasoningChoiceThresholds struct {
	medium            int     ///< 千分比；low 升 medium 所需的 medium 及以上概率之和，零表示不校准
	high              int     ///< 千分比；effort 低于 high 时，high 及以上概率之和达到该值即升为 high
	xhigh             int     ///< 千分比；深度题 xhigh 及以上的累计概率门槛
	minEffortForXhigh int     ///< 千分比；判 xhigh 时首题 high 及以上的最低累计概率，零表示只看 depth
	minConfidence     float64 ///< 判断模型的最低置信度，零表示沿用统一门槛
	expected          bool    ///< 首题按概率期望取 low 至 high，忽略 medium、high 门槛与 choice 置信度
}

/**
 * @brief 已校准判断模型的名称前缀与阈值；未列出的模型直接采用 choice
 * @details 2026-11-17 离线主集回放：Jev 与 D3 按 choice 都把大量 high/xhigh 判成 medium，
 * 改用阈值后 Jev 可接受率 75.9→85.3%、D3 75.0→87.9%。阈值依附模型而非模板：
 * D3 的阈值套到 Jev 上偏高从 10% 升到 24%。2026-11-23 的 491 条样本回放进一步校准了两者的深度门槛。
 * 2026-12-21 jev-1.16.0 回放 491 条：深度门槛 0.70 判 xhigh 占 33%（金标 17%），提到 0.90 后
 * 原标注可接受 84.1→89.6%（+28/−1）、共识 91.7→95.2%（+8/−0），判低不变。
 * gpt-6-luna 的深度门槛 0.75 取自 2026-12-27 的 491 条同批回放；
 * 独立样本：新投影 146 条双标可接受 82.9→83.6% / 88.4→91.1%（+1/−0、+4/−0），旧投影 260 条 86.9→85.8%（+5/−8），均不显著。
 */
var reasoningChoiceCalibrations = []struct {
	prefix     string                    ///< 去掉思考后缀并转小写后的实际模型名前缀
	thresholds reasoningChoiceThresholds ///< 该模型的阈值
}{
	{prefix: "jev-", thresholds: reasoningChoiceThresholds{high: 400, xhigh: 900}},
	{prefix: "vllm-sr/d3", thresholds: reasoningChoiceThresholds{high: 200, xhigh: 450}},
	{prefix: "subq-snap-1.3", thresholds: reasoningChoiceThresholds{medium: 375, high: 325, xhigh: 125, minEffortForXhigh: 615, minConfidence: 0.275}},
	{prefix: "gpt-6-luna", thresholds: reasoningChoiceThresholds{expected: true, xhigh: 750}},
}

/**
 * @brief 查找实际判断模型的概率阈值
 * @param actualModel 完成重定向后的上游模型名
 * @return 该模型的阈值；未校准时为零值
 * @return 已校准时为 true
 */
func reasoningChoiceCalibration(actualModel string) (reasoningChoiceThresholds, bool) {
	name := strings.ToLower(strings.TrimSpace(model.RoutingModelName(actualModel)))
	for _, calibration := range reasoningChoiceCalibrations {
		if strings.HasPrefix(name, calibration.prefix) {
			return calibration.thresholds, true
		}
	}
	return reasoningChoiceThresholds{}, false
}

/**
 * @brief 将累计概率四舍五入到千分位，消除十进制概率累加在半千分位的浮点误差
 * @param mass 档位概率之和
 * @return 用于比较校准门槛的千分比
 */
func reasoningMassMilli(mass float64) int {
	const roundingTolerance = 1e-9
	return int(math.Round(mass*1000 + roundingTolerance))
}

/**
 * @brief 按档位汇总 choice 答案中该档及以上的概率，兼容对象与 OpenAI 命名数组
 * @param answer 已校验 choice 的答案
 * @param question 题目名，用于错误信息
 * @param levels 该题按强度升序排列的档位
 * @return 各档累计概率，按千分比四舍五入后比较；答案未附概率时为 nil
 * @return 概率存在但缺档位或越界时返回错误；成功时为 nil
 */
func reasoningChoiceMasses(answer gjson.Result, question string, levels []string) (map[string]int, error) {
	probabilities := answer.Get("probabilities")
	if !probabilities.Exists() {
		return nil, nil
	}
	if !probabilities.IsObject() && !probabilities.IsArray() {
		return nil, fmt.Errorf("system one %s probabilities invalid", question)
	}
	masses := make(map[string]int, len(levels))
	total := 0.0
	for _, level := range slices.Backward(levels) {
		path := level
		if probabilities.IsArray() {
			path = `#(value=="` + level + `").probability`
		}
		value := probabilities.Get(path)
		if value.Type != gjson.Number || value.Float() < 0 || value.Float() > 1 {
			return nil, fmt.Errorf("system one %s probabilities invalid", question)
		}
		total += value.Float()
		masses[level] = reasoningMassMilli(total)
	}
	return masses, nil
}

/**
 * @brief 按首题累计概率计算档位期望并四舍五入取档，等级下标的期望等于除最低档外各档累计概率之和
 * @param masses 各档及以上的累计概率，千分比
 * @param levels 按强度升序排列的候选等级
 * @param askedDepth 本次是否询问了深度题；为 true 时封顶 high，更高档位交给深度题
 * @return 期望对应的等级
 * @return 概率总和偏离 1 超过逐项舍入误差时返回错误；成功时为 nil
 */
func reasoningExpectedLevel(masses map[string]int, levels []string, askedDepth bool) (string, error) {
	total := masses[levels[0]]
	if total < 1000-5*len(levels) || total > 1000+5*len(levels) {
		return "", errors.New("system one effort probabilities invalid")
	}
	sum := 0
	for _, level := range levels[1:] {
		sum += masses[level]
	}
	index := int(math.Floor(math.Round(float64(sum)*1000/float64(total))/1000 + 0.5))
	if askedDepth {
		index = min(index, slices.Index(levels, "high"))
	}
	return levels[index], nil
}

/**
 * @brief 保留 Jev 双题置信度与封顶语义，单评分题按模型取概率期望或最大项
 * @param response 上游 JSON 响应
 * @param provider 实际模型的提供商
 * @param actualModel 完成重定向后的上游模型名，决定双题是否按校准阈值、单题是否按期望取档
 * @param prompt 本次请求使用的提示词
 * @param levels 按强度升序排列的候选等级
 * @return 建议等级；拒答或无效答案时为空
 * @return 主选择题的置信度；单评分题及按期望取档的双题为 nil
 * @return 答案或概率无效时返回错误；成功时为 nil
 * @details 优先校准 high，再判断 low 是否应升至 medium。SubQ 同时参考两题的累计概率，
 * 避免只凭 depth 将主问题偏向低档的任务升至 xhigh。
 * 未附概率时沿用 choice，但 depth 选 max 降为 xhigh：生产盲标注中这类样本多为 xhigh 级；
 * effort 直接选 max 时保留。置信度取 effort 原始答案；gpt-6-luna 首题按期望取档时，
 * choice 置信度不对应所取等级，不参与低置信回退与降级确认。
 */
func parseReasoningDecision(response []byte, provider, actualModel string, prompt model.ReasoningPrompt, levels []string) (string, *float64, error) {
	answer := reasoningDecisionAnswer(response, provider, "effort")
	if prompt.Depth == nil {
		effort, err := reasoningScoreChoice(answer, provider, actualModel, levels)
		return effort, nil, err
	}
	effort, confidence, err := systemOneChoice(answer, "effort", levels)
	if err != nil {
		return "", nil, err
	}
	thresholds, calibrated := reasoningChoiceCalibration(actualModel)
	depthLevels := reasoningDepthLevels(levels)
	depth := reasoningDecisionAnswer(response, provider, "depth")
	hasDepth := depthLevels != nil && depth.Exists()
	var effortMasses map[string]int
	canPromoteHigh := slices.Index(levels, effort) < slices.Index(levels, "high")
	canPromoteMedium := effort == "low" && thresholds.medium > 0
	canRefine := effort == "high" && thresholds.minEffortForXhigh > 0 && hasDepth
	if thresholds.expected {
		masses, err := reasoningChoiceMasses(answer, "effort", levels)
		if err != nil {
			return "", nil, err
		}
		if masses != nil {
			if effort, err = reasoningExpectedLevel(masses, levels, depthLevels != nil); err != nil {
				return "", nil, err
			}
			confidence = nil
		}
	} else if calibrated && (canPromoteHigh || canPromoteMedium || canRefine) {
		effortMasses, err = reasoningChoiceMasses(answer, "effort", levels)
		if err != nil {
			return "", nil, err
		}
		if effortMasses["high"] >= thresholds.high {
			effort = "high"
		} else if canPromoteMedium && effortMasses["medium"] >= thresholds.medium {
			effort = "medium"
		}
	}
	if effort == "high" && hasDepth {
		if effort, _, err = systemOneChoice(depth, "depth", depthLevels); err != nil {
			return "", nil, err
		}
		if calibrated {
			masses, err := reasoningChoiceMasses(depth, "depth", depthLevels)
			if err != nil {
				return "", nil, err
			}
			if masses != nil {
				xhigh := masses["xhigh"] >= thresholds.xhigh
				if effortMasses != nil && effortMasses["high"] < thresholds.minEffortForXhigh {
					xhigh = false
				}
				effort = "high"
				if xhigh {
					effort = "xhigh"
				}
			}
		}
		if effort == "max" {
			effort = "xhigh"
		}
	}
	return effort, confidence, nil
}

/**
 * @brief 单评分题按概率期望取档的判断模型名称前缀；未列出的模型取概率最大项
 * @details 2026-11-19 三方共识金标 230 条回放：gpt-6-luna 可接受率 84.3→90.4%（+15/−1），
 * dev/test/生产三组各 +5~6pp，档位分布更贴近金标；gemini、阿里云用期望会塌向 high，不采用。
 */
var reasoningScoreExpectedPrefixes = []string{"gpt-6-luna"}

/**
 * @brief 校验完整的评分概率并取档；最大项平票时选较低等级
 * @param answer 单个原生评分题答案
 * @param provider 实际模型的提供商
 * @param actualModel 完成重定向后的上游模型名，决定校准规则
 * @param levels 按强度升序排列的候选等级
 * @return 选中的等级；无效时为空
 * @return 拒答、缺失等级或无效概率分布返回错误；成功时为 nil
 * @details 允许提供商将每项概率舍入到两位小数产生的总和误差；期望按候选等级下标计算并除以概率总和
 * gpt-6-luna 四舍五入取期望；decision-model 在 medium、high 同为候选且最大项落在两者之一时，
 * 期望达到这两档的下标中点则取 high，否则取 medium；
 * gemini-decision-1 最大项为 high 时，xhigh 及以上概率达到 0.38 即升档；
 * 若 high 及以上总概率达到 0.78，升档门槛放宽到 0.35（两者均按千分位取整）。
 * gemini-decision-2 的 argmax 已偏高，升档使 xhigh 判出量约为金标 2.5 倍，故只用 argmax。
 */
func reasoningScoreChoice(answer gjson.Result, provider, actualModel string, levels []string) (string, error) {
	invalid := errors.New("reasoning score probabilities missing or invalid")
	if !answer.IsObject() || answer.Get("type").String() != "score" {
		return "", errors.New("reasoning score answer missing or invalid")
	}
	probabilities := answer.Get("probabilities")
	values := make([]float64, len(levels))
	if provider == "openai" {
		items := probabilities.Array()
		if !probabilities.IsArray() || len(items) != len(levels) {
			return "", invalid
		}
		seen := make([]bool, len(levels))
		for _, item := range items {
			index := item.Get("value")
			i := int(index.Int())
			if index.Type != gjson.Number || index.Float() != float64(i) || i < 0 || i >= len(levels) || seen[i] || item.Get("label").String() != levels[i] {
				return "", invalid
			}
			value := item.Get("probability")
			if value.Type != gjson.Number {
				return "", invalid
			}
			values[i], seen[i] = value.Float(), true
		}
	} else {
		if !probabilities.IsObject() || len(probabilities.Map()) != len(levels) {
			return "", invalid
		}
		for i := range levels {
			value := probabilities.Get(strconv.Itoa(i))
			if value.Type != gjson.Number {
				return "", invalid
			}
			values[i] = value.Float()
		}
	}
	best, total, expected := 0, 0.0, 0.0
	for i, value := range values {
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 1 {
			return "", invalid
		}
		total += value
		expected += float64(i) * value
		if value > values[best] {
			best = i
		}
	}
	if math.Abs(total-1) > 0.005*float64(len(values))+1e-9 {
		return "", invalid
	}
	name := strings.ToLower(strings.TrimSpace(model.RoutingModelName(actualModel)))
	if slices.ContainsFunc(reasoningScoreExpectedPrefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) }) {
		// 先按千分位取整，避免 1.5 被浮点累加成 1.4999… 而少取一档。
		best = int(math.Floor(math.Round(expected/total*1000)/1000 + 0.5))
	} else if provider == "aliyun" && strings.HasPrefix(name, "decision-model") {
		medium, high := slices.Index(levels, "medium"), slices.Index(levels, "high")
		if medium >= 0 && high >= 0 && (best == medium || best == high) {
			best = medium
			// 容许最多五项概率累加和归一化的舍入误差，使恰好达到中点时判为 high。
			if expected/total >= float64(medium+high)/2-1e-14 {
				best = high
			}
		}
	}
	if xhigh := slices.Index(levels, "xhigh"); xhigh > 0 && levels[best] == "high" && strings.HasPrefix(name, "gemini-decision-1") {
		xhighMass := 0.0
		for _, value := range values[xhigh:] {
			xhighMass += value
		}
		xhighMilli := reasoningMassMilli(xhighMass)
		highMilli := reasoningMassMilli(values[best] + xhighMass)
		if xhighMilli >= 380 || (xhighMilli >= 350 && highMilli >= 780) {
			best = xhigh
		}
	}
	return levels[best], nil
}

/**
 * @brief 读取决策原生用量，Gemini 独立使用 total_input/output_tokens
 * @param response 上游 JSON 响应
 * @param provider 实际模型的提供商
 * @return 已报告的用量；计数缺失时保留其余有效字段
 * @return 精确计数完整时为 true；阿里云不生成输出，允许缺省 output_tokens。
 */
func reasoningDecisionUsage(response []byte, provider string) (*fwResult, bool) {
	if provider != "gemini" {
		known := systemOneUsagePresent(response)
		if provider == "aliyun" && !gjson.GetBytes(response, "usage.output_tokens").Exists() {
			input := gjson.GetBytes(response, "usage.input_tokens")
			known = input.Type == gjson.Number && input.Int() >= 0 && input.Float() == float64(input.Int())
		}
		return systemOneUsage(response, provider), known
	}
	result := &fwResult{ResponseModel: gjson.GetBytes(response, "model").String()}
	known := true
	for _, counter := range []struct {
		name  string
		value *int
	}{{"total_input_tokens", &result.InputTokens}, {"total_output_tokens", &result.OutputTokens}} {
		value := gjson.GetBytes(response, "usage."+counter.name)
		if value.Type != gjson.Number || value.Int() < 0 || value.Float() != float64(value.Int()) {
			known = false
			continue
		}
		*counter.value = int(value.Int())
	}
	return result, known
}

/**
 * @brief 按固定模型行的实际提供商发送非流式原生判断请求
 * @param ctx 判断超时或管理测试上下文
 * @param cfg 渠道配置快照
 * @param key 已选中的凭据
 * @param baseURL 已选中的上游地址
 * @param row 本次调用固定的模型行，用于重定向和定价
 * @param transcript 判断文本及本轮图片
 * @param levels 按强度升序排列的候选等级
 * @param template 本次判断快照中的提示词模板
 * @param custom 本次判断快照中的自定义提示词；非自定义模板时忽略
 * @return 上游原始结果、解析等级和用量，失败时保留已获取的数据
 * @return 限流、传输、隐私遮蔽或响应格式错误；策略拦截可用 errors.Is 判为 privacy.ErrBlocked；成功时为 nil
 * @note 请求遵守渠道请求规则与隐私边界，响应体最多读取 1 MiB
 */
func (s *Server) callSystemOne(ctx context.Context, cfg *model.Config, key, baseURL string, row modelRoutingSelection, transcript reasoningProjection, levels []string, template string, custom *model.ReasoningPrompt) (result reasoningCallResult, err error) {
	start := time.Now()
	defer func() { result.duration = time.Since(start) }()
	result.actualModel = s.resolveFinalUpstreamModel(cfg, row, string(protocol.SystemOne))
	ctx = withTrafficForwardModel(ctx, result.actualModel)
	provider := reasoningProvider(result.actualModel)
	prompt := resolveReasoningPrompt(template, custom, result.actualModel)
	result.baseURL = baseURL
	// The effective level is not sent: it anchors the judge toward the current
	// level, and downgrade confirmation already provides the hysteresis.
	session := privacySessionFromContext(ctx).DecisionSession()
	ctx = withPrivacySession(ctx, session)
	if session != nil {
		// Rejected decisions are logged too, so record the time spent before any exit.
		defer func() { result.privacyMaskNS = session.MaskDuration().Nanoseconds() }()
		transcript.text, err = session.MaskText(transcript.text)
		if err != nil {
			return result, privacyRequestError(err)
		}
	}
	payload := reasoningDecisionBody(provider, result.actualModel, transcript.text, levels, prompt)
	var imageProtocol string
	if len(transcript.images) > 0 {
		imageProtocol = reasoningImageProtocol(result.actualModel)
		if err := attachReasoningImages(ctx, payload, imageProtocol, transcript); err != nil {
			result.reason = "incomplete_context"
			return result, err
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return result, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reasoningDecisionURL(baseURL, provider), bytes.NewReader(body))
	if err != nil {
		return result, err
	}
	req.Header.Set("Content-Type", "application/json")
	if imageProtocol == "jev" {
		req.Header.Set("TypeSafe-Danger-Zone-Images", "true")
	}
	setDecisionAuth(req.Header, provider, key)
	applyHeaderRules(req.Header, cfg.HeaderRules())
	body = applyBodyRules("application/json", body, cfg.BodyRules())
	body, err = maskPrivacyBodyFromContext(ctx, body, "application/json")
	if err != nil {
		return result, err
	}
	if len(body) > reasoningImageRequestLimit && (imageProtocol == "jev" || imageProtocol == "subq") {
		result.reason = "incomplete_context"
		return result, errors.New("decision image request exceeds 32 MiB")
	}
	req = cloneRequestWithBody(req, body)
	// Same capture as proxy attempts: the request actually sent and the raw
	// upstream response, so a decision can be inspected like any other call.
	debug := s.captureDebugRequest(req, body)
	defer func() { result.debug = debug.buildEntry(nil) }()
	target := requestCompressionTarget{channelID: cfg.ID, origin: req.URL.Scheme + "://" + req.URL.Host, provider: provider}
	encoding := reasoningDecisionEncoding(provider, result.actualModel, req.Header, body)
	if _, plain := s.plainRequestTargets.Load(target); plain {
		encoding = ""
	}
	outbound := req
	if encoding != "" {
		outbound = req.Clone(ctx)
		compressRequestBody(outbound, encoding, body)
	}
	// As with proxy attempts, a call rejected by the channel's local limits was never sent.
	if err := ctx.Err(); err != nil {
		return result, err
	}
	release, err := s.reserveUpstreamRequest(cfg)
	if err != nil {
		debug.captureUpstreamError(err)
		return result, err
	}
	if err := session.CommitMappings(body); err != nil {
		release()
		return result, privacyRequestError(err)
	}
	result.privacyMasked = session.CountSent(body)
	resp, err := s.doReservedUpstreamRequest(cfg, outbound, release, nil)
	// Rejections seen in probes: OpenAI 400 for gzip, Gemini 415 for zstd, Aliyun 400
	// parsing compressed bytes as JSON. Only a plain success proves compression was the cause.
	retriedPlain := err == nil && encoding != "" &&
		(resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnsupportedMediaType)
	if retriedPlain {
		rejection, _ := io.ReadAll(io.LimitReader(resp.Body, reasoningResponseMaxBytes))
		_ = resp.Body.Close()
		release, err = s.reserveUpstreamRequest(cfg)
		if err != nil {
			result.status, result.upstreamStatus = resp.StatusCode, resp.StatusCode
			result.responseHeader, result.responseBody = resp.Header.Clone(), rejection
			debug.captureResponseMeta(resp)
			if debug != nil {
				_, _ = debug.respBuf.Write(rejection)
			}
			debug.captureUpstreamError(err)
			return result, err
		}
		resp, err = s.doReservedUpstreamRequest(cfg, req, release, nil)
	}
	if err != nil {
		result.networkFailure = true
		debug.captureUpstreamError(err)
		return result, err
	}
	defer func() { _ = resp.Body.Close() }()
	debug.wrapResponseBody(resp)
	result.upstreamStatus = resp.StatusCode
	result.responseHeader = resp.Header.Clone()
	response, err := io.ReadAll(io.LimitReader(resp.Body, reasoningResponseMaxBytes+1))
	result.responseBody = response[:min(len(response), reasoningResponseMaxBytes)]
	if err != nil {
		result.networkFailure = true
		debug.captureUpstreamError(err)
		return result, err
	}
	result.status = resp.StatusCode
	if result.status < 200 || result.status >= 300 {
		return result, fmt.Errorf("system one status %d", result.status)
	}
	if len(response) > reasoningResponseMaxBytes {
		result.status, result.reason = http.StatusBadGateway, "invalid_response"
		return result, errors.New("reasoning response size exceeded")
	}

	validJSON := json.Valid(response)
	if validJSON {
		result.usage, result.usageKnown = reasoningDecisionUsage(response, provider)
	}
	if checkSoftError(response, resp.Header.Get("Content-Type")) {
		result.status = classifySSEErrorStatus(response)
		return result, fmt.Errorf("system one status %d", result.status)
	}
	rules, _ := s.effectiveChannelCooldownDetectionRules(cfg.CooldownDetectionRules)
	if rules = cooldown.SuccessResponseDetectionRules(rules, resp.StatusCode); rules != nil {
		ruleBody := response
		if !validJSON && len(response) <= successProbeBytes && strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/plain") {
			if message, _, _ := successResponseProbeText(response, false, true); message != "" {
				ruleBody, _ = json.Marshal(map[string]string{"message": message})
			}
		}
		evaluation := cooldown.EvaluateCooldownDetectionRules(rules, cooldown.DetectionInput{
			StatusCode: resp.StatusCode, ErrorBody: ruleBody,
		}, time.Now())
		if evaluation.Actionable {
			result.configuredDetection = &evaluation
			result.status = util.StatusSSEError
			return result, fmt.Errorf("system one response matched cooldown rule %d", evaluation.Priority)
		}
	}
	switch {
	case resp.StatusCode != http.StatusOK:
		err = fmt.Errorf("system one status %d", resp.StatusCode)
	case !validJSON:
		err = errors.New("system one response is not JSON")
	default:
		result.effort, result.confidence, err = parseReasoningDecision(response, provider, result.actualModel, prompt, levels)
	}
	if err != nil {
		result.status, result.reason = http.StatusBadGateway, "invalid_response"
		return result, err
	}
	if retriedPlain {
		s.plainRequestTargets.Store(target, true)
	}
	return result, nil
}
