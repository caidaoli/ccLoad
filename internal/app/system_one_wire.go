package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"

	"ccLoad/internal/util"

	"github.com/tidwall/gjson"
)

/**
 * @brief 仅当前转发尝试有效的 Decisions 响应转换信息。
 */
type systemOneTranslation struct {
	provider  string                         ///< 实际提供商，gemini 或 openai。
	questions map[string]decisionQuestionRef ///< 按上游题名匹配答案。
}

/**
 * @brief 单题的客户端标识与上游预期题型。
 */
type decisionQuestionRef struct {
	name string ///< 原题名。
	kind string ///< 上游题型。
}

/**
 * @brief Gemini Decisions 接受的题名格式。
 */
var geminiDecisionName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

/**
 * @brief 将外部应用提交的题集发往选中的原生决策接口，保留调用方的指令和评分顺序。
 * @param body 已完成模型重定向的 System One 请求。
 * @param provider 实际模型的提供商。
 * @return 渠道规则生效前的上游正文。
 * @return 本次尝试的答案转换信息，原生 System One 返回 nil。
 * @return 目标协议无法表示请求或编码失败时返回错误。
 */
func translateSystemOneRequest(body []byte, provider string) ([]byte, *systemOneTranslation, error) {
	if provider == "jev" {
		return body, nil, nil
	}
	var request map[string]json.RawMessage
	if err := json.Unmarshal(body, &request); err != nil {
		return nil, nil, err
	}
	state := gjson.ParseBytes(request["state"])
	if state.Type != gjson.String && !state.IsObject() && !state.IsArray() {
		return nil, nil, errors.New("state must be a string, object or array")
	}
	delete(request, "stream")
	if provider == "aliyun" {
		request["state"], _ = json.Marshal(state.String())
		encoded, err := json.Marshal(request)
		return encoded, nil, err
	}
	for field := range request {
		switch field {
		case "model", "state", "questions":
		default:
			return nil, nil, fmt.Errorf("%s Decisions cannot represent field %q", provider, field)
		}
	}
	questions, err := parseOrderedJSON(request["questions"])
	if err != nil || len(questions.object) == 0 {
		return nil, nil, errors.New("questions must be a non-empty object")
	}
	translation := &systemOneTranslation{provider: provider, questions: make(map[string]decisionQuestionRef, len(questions.object))}
	gemini := make(map[string]systemOneQuestion)
	var openAI []map[string]any
	nextID := 0
	for _, member := range questions.object {
		name := member.key
		if provider == "gemini" && !geminiDecisionName.MatchString(name) {
			for {
				name = "q" + strconv.Itoa(nextID)
				nextID++
				if _, used := questions.objectIndex[name]; !used {
					break
				}
			}
		}
		question, levels, criteria, err := translateSystemOneQuestion(member.value, provider)
		if err != nil {
			return nil, nil, fmt.Errorf("questions[%q]: %w", member.key, err)
		}
		translation.questions[name] = decisionQuestionRef{member.key, question.Type}
		if provider == "gemini" {
			gemini[name] = question
		} else {
			openAI = append(openAI, openAIDecisionQuestion(name, question.Type, question.Instructions, levels, criteria))
		}
	}
	out := map[string]any{"model": request["model"], "input": state.String(), "questions": gemini}
	if provider == "openai" {
		out["questions"] = openAI
	}
	encoded, err := json.Marshal(out)
	return encoded, translation, err
}

/**
 * @brief 将 System One 单题转换为 Gemini 题目或 OpenAI 选项信息。
 * @param node 保留原始选项顺序的题目。
 * @param provider gemini 或 openai。
 * @return 原生题型、指令和 Gemini 题目标准。
 * @return 按原顺序排列的选项或分数标签，二元题为 nil。
 * @return 选项说明，无说明时为 nil。
 * @return 不支持的题型、字段或无效标准返回错误。
 */
func translateSystemOneQuestion(node *orderedJSONNode, provider string) (systemOneQuestion, []string, map[string]string, error) {
	var q systemOneQuestion
	var options *orderedJSONNode
	for _, field := range node.object {
		switch field.key {
		case "type":
			q.Type = gjson.Parse(field.value.raw).Str
		case "instructions":
			q.Instructions = gjson.Parse(field.value.raw).String()
		case "criteria":
			options = field.value
		default:
			return q, nil, nil, fmt.Errorf("unsupported question field %q", field.key)
		}
	}
	var levels []string
	var criteria map[string]string
	switch q.Type {
	case "noul":
		if provider == "openai" {
			q.Type = "predicate"
		}
		if options == nil || options.raw == "null" {
			break
		}
		if options.kind != '{' {
			return q, nil, nil, errors.New("noul criteria must be an object")
		}
		criteria = make(map[string]string)
		for _, option := range options.object {
			if option.key != "true" && option.key != "false" {
				return q, nil, nil, fmt.Errorf("unsupported noul criterion %q", option.key)
			}
			description := gjson.Parse(option.value.raw).String()
			if provider == "gemini" {
				criteria[option.key+"_description"] = description
			} else {
				q.Instructions += "\n" + option.key + ": " + description
			}
		}
		if len(criteria) != 0 {
			q.Criteria, _ = json.Marshal(criteria)
		}
	case "choice":
		if options == nil || len(options.object) < 2 || len(options.object) > 255 {
			return q, nil, nil, errors.New("choice criteria must be an object with 2 to 255 options")
		}
		criteria = make(map[string]string, len(options.object))
		for _, option := range options.object {
			levels = append(levels, option.key)
			criteria[option.key] = gjson.Parse(option.value.raw).String()
		}
		if provider == "gemini" {
			q.Criteria = reasoningDecisionCriteria(levels, criteria)
		}
	case "score":
		if options == nil || len(options.array) < 2 || len(options.array) > 255 {
			return q, nil, nil, errors.New("score criteria must be an array with 2 to 255 levels")
		}
		if provider == "openai" && len(options.array) > 10 {
			return q, nil, nil, errors.New("OpenAI Decisions supports at most 10 score levels")
		}
		for _, item := range options.array {
			level := gjson.Parse(item.raw)
			if level.Type != gjson.JSON && level.Str == "" {
				return q, nil, nil, errors.New("score levels must be non-empty strings, objects or arrays")
			}
			levels = append(levels, level.String())
		}
		if provider == "gemini" {
			q.Criteria, _ = json.Marshal(levels)
		}
	default:
		return q, nil, nil, fmt.Errorf("%s Decisions does not support question type %q", provider, q.Type)
	}
	return q, levels, criteria, nil
}

/**
 * @brief 将原生 Decisions 响应还原为按题名索引的 System One 答案，缺失用量不补零。
 * @param raw 上游成功响应。
 * @param model 上游报告的模型名，未报告时为本次使用的实际模型。
 * @return 提交给客户端的 System One JSON。
 * @return 提示词拦截返回 util.ErrUpstreamPromptBlocked，答案不完整或格式错误返回 util.ErrUpstreamInvalidResponse。
 */
func (t *systemOneTranslation) response(raw []byte, model string) ([]byte, error) {
	var response struct {
		Answers any            `json:"answers"`
		Usage   map[string]any `json:"usage"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, fmt.Errorf("%w: invalid Decisions response: %v", util.ErrUpstreamInvalidResponse, err)
	}
	var byName map[string]any
	if t.provider == "gemini" {
		byName, _ = response.Answers.(map[string]any)
		if reason := gjson.GetBytes(raw, "prompt_feedback.block_reason").String(); reason != "" && len(byName) == 0 {
			return nil, fmt.Errorf("%w: %s", util.ErrUpstreamPromptBlocked, reason)
		}
		for _, field := range []string{"input_tokens", "output_tokens"} {
			if count, ok := response.Usage["total_"+field]; ok {
				response.Usage[field] = count
				delete(response.Usage, "total_"+field)
			}
		}
	} else {
		list, ok := response.Answers.([]any)
		if !ok {
			return nil, fmt.Errorf("%w: expected a Decisions answer array", util.ErrUpstreamInvalidResponse)
		}
		byName = make(map[string]any, len(list))
		for _, item := range list {
			answer, _ := item.(map[string]any)
			name, ok := answer["name"].(string)
			if !ok || byName[name] != nil {
				return nil, fmt.Errorf("%w: invalid or duplicate Decisions answer name", util.ErrUpstreamInvalidResponse)
			}
			delete(answer, "name")
			byName[name] = answer
		}
	}
	answers := make(map[string]any, len(t.questions))
	for name, question := range t.questions {
		answer, _ := byName[name].(map[string]any)
		if answer["type"] != "refusal" {
			if answer["type"] != question.kind {
				return nil, fmt.Errorf("%w: missing or mismatched Decisions answer for %q", util.ErrUpstreamInvalidResponse, name)
			}
			if err := normalizeSystemOneAnswer(answer, question.kind, t.provider); err != nil {
				return nil, fmt.Errorf("%w: %v", util.ErrUpstreamInvalidResponse, err)
			}
		}
		answers[question.name] = answer
	}
	result := map[string]any{"model": model, "answers": answers}
	if response.Usage != nil {
		result["usage"] = response.Usage
	}
	return json.Marshal(result)
}

/**
 * @brief 原地还原二元概率和选项分布，评分概率按从零开始的分值索引。
 * @param answer 已按题名和题型匹配的原生答案。
 * @param kind 原生题型。
 * @param provider 实际提供商。
 * @return 答案缺失或概率无法表示时返回错误，成功返回 nil。
 */
func normalizeSystemOneAnswer(answer map[string]any, kind, provider string) error {
	if kind == "predicate" {
		answer["type"], answer["noul"] = "noul", answer["probability"]
		delete(answer, "probability")
	}
	if kind == "predicate" || kind == "noul" {
		if p, ok := answer["noul"].(float64); !ok || p < 0 || p > 1 {
			return errors.New("invalid binary probability")
		}
		return nil
	}
	if provider == "openai" && answer["probabilities"] != nil {
		list, ok := answer["probabilities"].([]any)
		if !ok {
			return errors.New("expected a probability array")
		}
		values := make(map[string]any, len(list))
		for _, item := range list {
			option, _ := item.(map[string]any)
			key, ok := option["value"].(string)
			if kind == "score" {
				var index float64
				index, ok = option["value"].(float64)
				key = strconv.Itoa(int(index))
				ok = ok && index >= 0 && index == float64(int(index))
			}
			if _, duplicate := values[key]; !ok || duplicate {
				return errors.New("invalid or duplicate decision option")
			}
			values[key] = option["probability"]
		}
		answer["probabilities"] = values
	}
	probabilities, ok := answer["probabilities"].(map[string]any)
	if !ok && answer["probabilities"] != nil {
		return errors.New("expected a probability object")
	}
	for _, value := range probabilities {
		if p, ok := value.(float64); !ok || p < 0 || p > 1 {
			return errors.New("invalid decision probability")
		}
	}
	if kind == "choice" {
		if _, ok := answer["choice"].(string); !ok {
			return errors.New("missing decision choice")
		}
	} else if _, ok := answer["score"].(float64); !ok && len(probabilities) == 0 {
		return errors.New("missing decision score")
	}
	return nil
}
