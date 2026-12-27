// Package cooldown 提供渠道和Key的冷却决策管理
package cooldown

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"ccLoad/internal/model"
	"ccLoad/internal/storage"
	"ccLoad/internal/util"
)

// Action 表示冷却后的建议行动类型。
type Action int

// Action 常量定义冷却后的建议行动。
const (
	ActionRetryKey     Action = iota // ActionRetryKey 表示重试当前渠道的其他Key
	ActionRetryModel                 // ActionRetryModel 表示当前模型在该渠道不可用，切换渠道
	ActionRetryChannel               // ActionRetryChannel 表示切换到下一个渠道
	ActionReturnClient               // ActionReturnClient 表示直接返回给客户端
	ActionSkipChannel                ///< 跳过本次请求的当前渠道，无需冷却其资源。
	ActionSkipKey                    ///< 本次请求改试同渠道其他 Key，无需冷却当前 Key；没有其他 Key 时切换渠道。
)

// NoKeyIndex 表示错误与特定Key无关（网络错误、DNS解析失败等）。
// 用于 HandleError 的 keyIndex 参数。
const NoKeyIndex = -1

/**
 * @brief 包含错误分类、冷却决策与持久化所需的上游信息
 */
type ErrorInput struct {
	ChannelID          int64
	StartedAt          time.Time ///< 本次尝试开始时间；此后资源已恢复时忽略带明确截止时间的冷却，零值不检查。
	Model              string    ///< 实际发送给上游的模型名，调用方已去除首尾空白
	ChannelModels      []string  ///< 该渠道可实际发送的模型键（已去空白、去重、非空），用于判断模型资源是否全部冷却
	SharedQuotaModels  []string  ///< 上游确认共用耗尽额度的模型，含本次实际模型。
	ChannelKeyCount    int       ///< 渠道快照中的启用 Key 数，包含正在冷却的 Key。
	KeyIndex           int
	StatusCode         int
	UpstreamStatusCode int  // 原始上游 HTTP 状态码；0 表示与 StatusCode 相同
	SSEError           bool ///< 错误来自流内事件；响应头属于建立流的 HTTP 响应。
	ErrorBody          []byte
	IsNetworkError     bool
	ModelScoped        bool      // 调用方已确认该错误只影响当前实际模型
	ModelCooldownUntil time.Time ///< 调用方从结构化上游错误确认的模型恢复时间；零值沿用内置分类。
	Headers            map[string][]string

	// CooldownDetectionRules belongs to the selected channel and is evaluated
	// before built-in HTTP classification. Nil preserves the existing behavior.
	CooldownDetectionRules *model.CooldownDetectionRules
	ConfiguredDetection    *DetectionEvaluation ///< 已确认有效的规则匹配结果；非 nil 时复用规则及原始冷却截止时间
}

// Manager 冷却管理器
// 统一管理 Key、模型和渠道冷却逻辑
// 遵循SRP原则：专注于冷却决策和执行
type Manager struct {
	store storage.Store

	recoveryMu sync.Mutex
	recoveries map[recoveryTarget]time.Time ///< 各资源最近一次恢复的时刻，早于它发出的请求已不能反映当前状态。
}

/**
 * @brief 恢复时刻所属的资源范围
 */
type recoveryScope uint8

/**
 * @brief 区分整个渠道的手动清除与单个资源的恢复
 */
const (
	recoveryScopeAll     recoveryScope = iota ///< 渠道、Key 和模型冷却一并清除。
	recoveryScopeChannel                      ///< 只恢复渠道冷却。
	recoveryScopeKey                          ///< 只恢复指定 Key。
	recoveryScopeModel                        ///< 只恢复指定的实际上游模型。
)

/**
 * @brief 恢复时刻的索引，未使用的字段保持零值
 */
type recoveryTarget struct {
	channelID int64
	scope     recoveryScope
	keyIndex  int
	model     string
}

/**
 * @brief 一次上游失败的冷却范围和路由动作。
 */
type cooldownDecision struct {
	action                  Action
	keyCooldownUntil        time.Time
	hasKeyCooldownUntil     bool
	keyCooldownReason       string
	model                   string
	modelScoped             bool
	sharedQuotaModels       []string ///< 内置分类确认本次模型冷却应覆盖的同池模型。
	preventKeyFallback      bool
	preventChannelPromotion bool ///< 模型冷却期内，同渠道其他上游 URL 也不能恢复该模型。
	modelCooldownUntil      time.Time
	hasModelCooldownUntil   bool
	channelCooldownUntil    time.Time
	hasChannelCooldownUntil bool
	channelCooldownReason   string
}

/**
 * @brief 无副作用的冷却决策，供调用方在自身资源边界内执行。
 */
type Decision struct {
	Action Action    ///< 后续路由动作；返回客户端时不登记冷却。
	Model  string    ///< 已确认受影响的模型，非模型动作时可为空。
	Until  time.Time ///< 明确的截止时间；零值表示使用存储的指数策略。
}

/**
 * @brief 复用现有分类和检测规则，不执行写库或资源耗尽升级。
 * @param in 实际上游错误和已选渠道规则。
 * @return 动作、模型与明确截止时间；不会改变存储及其他渠道状态。
 */
func (m *Manager) Evaluate(in ErrorInput) Decision {
	d := m.classifyDecision(in)
	result := Decision{Action: d.action, Model: d.model}
	switch d.action {
	case ActionRetryKey:
		if d.hasKeyCooldownUntil {
			result.Until = d.keyCooldownUntil
		}
	case ActionRetryModel:
		if d.hasModelCooldownUntil {
			result.Until = d.modelCooldownUntil
		}
	case ActionRetryChannel:
		if d.hasChannelCooldownUntil {
			result.Until = d.channelCooldownUntil
		}
	}
	return result
}

/**
 * @brief 创建冷却管理器实例。
 * @param store 冷却状态存储。
 * @return 冷却管理器。
 */
func NewManager(store storage.Store) *Manager {
	return &Manager{store: store, recoveries: make(map[recoveryTarget]time.Time)}
}

/**
 * @brief 登记资源恢复，使更早发出的请求不能再按旧结果冷却它
 * @param target 已恢复的资源
 * @param at 恢复时刻；早于已登记时刻时不回退
 * @note 并发安全；只保存在当前进程，在飞请求不会跨进程存活。
 */
func (m *Manager) markRecovered(target recoveryTarget, at time.Time) {
	m.recoveryMu.Lock()
	defer m.recoveryMu.Unlock()
	if at.After(m.recoveries[target]) {
		m.recoveries[target] = at
	}
}

/**
 * @brief 判断请求发出后其目标资源是否已经恢复
 * @param channelID 目标渠道
 * @param startedAt 请求开始时间；零值表示未知，始终返回 false
 * @param target 本次将被冷却的资源
 * @return 渠道被整体清除或目标在请求发出后恢复时为 true
 * @note 并发安全。
 */
func (m *Manager) recoveredSince(channelID int64, startedAt time.Time, target recoveryTarget) bool {
	if startedAt.IsZero() {
		return false
	}
	m.recoveryMu.Lock()
	defer m.recoveryMu.Unlock()
	return m.recoveries[recoveryTarget{channelID: channelID}].After(startedAt) || m.recoveries[target].After(startedAt)
}

/**
 * @brief 判断请求发出后渠道冷却是否已恢复，供直接写渠道冷却的调用方忽略迟到结果
 * @param channelID 目标渠道
 * @param startedAt 请求开始时间；零值始终返回 false
 * @return 渠道在请求发出后恢复时为 true
 */
func (m *Manager) ChannelRecoveredSince(channelID int64, startedAt time.Time) bool {
	return m.recoveredSince(channelID, startedAt, recoveryTarget{channelID: channelID, scope: recoveryScopeChannel})
}

/**
 * @brief 判断请求发出后模型是否已恢复，供直接写模型冷却的调用方忽略迟到结果
 * @param channelID 目标渠道
 * @param model 实际上游模型
 * @param startedAt 请求开始时间；零值始终返回 false
 * @return 模型在请求发出后恢复时为 true
 */
func (m *Manager) ModelRecoveredSince(channelID int64, model string, startedAt time.Time) bool {
	return m.recoveredSince(channelID, startedAt, recoveryTarget{channelID: channelID, scope: recoveryScopeModel, model: model})
}

/**
 * @brief 判断带明确截止时间的冷却是否来自目标资源恢复之前的请求
 * @param in 上游失败及其尝试开始时间
 * @param decision 已完成分类的冷却决策
 * @return 冷却已过时、不应写入时为 true；指数退避的冷却始终为 false
 * @details 只检查明确截止时间：它可能长达数天，而指数退避很短且随下次成功清除。
 */
func (m *Manager) supersededByRecovery(in ErrorInput, decision cooldownDecision) bool {
	channelID := in.ChannelID
	var superseded bool
	switch {
	case decision.action == ActionRetryKey && in.KeyIndex != NoKeyIndex && decision.hasKeyCooldownUntil:
		superseded = m.keyRecoveredSince(in)
	case decision.action == ActionRetryModel && decision.model != "" && decision.hasModelCooldownUntil:
		// 共用额度的任一模型已恢复，就说明整个额度池已可用。
		superseded = m.ModelRecoveredSince(channelID, decision.model, in.StartedAt) ||
			slices.ContainsFunc(decision.sharedQuotaModels, func(name string) bool {
				return m.ModelRecoveredSince(channelID, name, in.StartedAt)
			})
	case decision.action == ActionRetryChannel && decision.hasChannelCooldownUntil:
		superseded = m.ChannelRecoveredSince(channelID, in.StartedAt)
	}
	if superseded {
		logSupersededCooldown(in)
	}
	return superseded
}

/**
 * @brief 判断请求发出后其使用的 Key 是否已恢复
 * @param in 上游失败及其尝试开始时间
 * @return Key 在请求发出后恢复时为 true
 */
func (m *Manager) keyRecoveredSince(in ErrorInput) bool {
	return m.recoveredSince(in.ChannelID, in.StartedAt, recoveryTarget{channelID: in.ChannelID, scope: recoveryScopeKey, keyIndex: in.KeyIndex})
}

/**
 * @brief 记录被忽略的迟到冷却
 * @param in 上游失败
 */
func logSupersededCooldown(in ErrorInput) {
	log.Printf("[COOLDOWN] 忽略恢复前请求的迟到失败: 渠道=%d Key=%d 模型=%s status=%d", in.ChannelID, in.KeyIndex, in.Model, in.StatusCode)
}

/**
 * @brief 按检测规则、上游分类和已确认作用域计算冷却决策，不写入状态。
 * @param in 上游失败及调用方已确认的目标和截止时间。
 * @return 供路由及持久化使用的冷却动作与期限。
 */
func (m *Manager) classifyDecision(in ErrorInput) cooldownDecision {
	var errLevel util.ErrorLevel

	statusCode := in.StatusCode
	errorBody := in.ErrorBody

	decision := cooldownDecision{
		action: ActionReturnClient,
	}

	// 1. 区分网络错误和HTTP错误的分类策略
	if in.IsNetworkError {
		// 网络错误默认按"渠道级"处理：这类问题通常是上游/链路/负载，而不是某个Key的固有属性。
		// 继续在同一渠道里换Key只是在浪费重试预算、扩大故障面。
		errLevel = util.ErrorLevelChannel
		if in.ModelScoped || util.IsModelScopedStreamFailure(statusCode) {
			decision.model = in.Model
			if decision.model != "" {
				decision.modelScoped = true
			}
		}
	} else {
		now := time.Now()
		// 已由调用方确认只影响模型的错误，检测规则只能调整模型冷却。
		if configured, ok := configuredCooldownDecision(in, now); ok {
			if !in.ModelScoped || configured.modelScoped {
				return configured
			}
		}

		// HTTP错误: 使用智能分类器(结合响应体内容和headers)
		classification := util.ClassifyHTTPResponseWithMeta(statusCode, in.Headers, errorBody)
		openCodeFreeLimit := classification.ModelCooldownReason == util.OpenCodeFreeUsageLimitError
		rateLimitKey := statusCode == http.StatusTooManyRequests && !openCodeFreeLimit
		if classification.ModelCooldownReason == util.CodexUsageFrequencyLimitReason {
			rateLimitKey = in.ChannelKeyCount > 1
		}
		if in.KeyIndex != NoKeyIndex && rateLimitKey {
			return cooldownDecision{
				action:              ActionRetryKey,
				keyCooldownUntil:    util.APIKeyRateLimitUntil(in.Headers, errorBody, now),
				hasKeyCooldownUntil: true,
				keyCooldownReason:   "rate_limit",
			}
		}
		errLevel = classification.Level
		decision.keyCooldownUntil = classification.KeyCooldownUntil
		decision.hasKeyCooldownUntil = classification.HasKeyCooldownUntil
		decision.keyCooldownReason = classification.KeyCooldownReason
		decision.channelCooldownUntil = classification.ChannelCooldownUntil
		decision.hasChannelCooldownUntil = classification.HasChannelCooldownUntil
		decision.channelCooldownReason = classification.ChannelCooldownReason
		decision.preventKeyFallback = classification.PreventKeyFallback
		decision.preventChannelPromotion = openCodeFreeLimit

		// OAuth 渠道没有独立 Key。结构化配额错误给出的模型和精确 Key 截止时间
		// 必须落到上游确认的模型；响应未提供模型时才回退请求侧身份。
		if in.KeyIndex == NoKeyIndex && classification.HasKeyCooldownUntil && !classification.CredentialScoped {
			decision.model = strings.TrimSpace(classification.Model)
			if decision.model == "" {
				decision.model = in.Model
			}
			if decision.model != "" {
				decision.modelScoped = true
				decision.modelCooldownUntil = classification.KeyCooldownUntil
				decision.hasModelCooldownUntil = true
			}
		}

		// 普通 5xx 仍收窄为当前模型；带明确渠道原因的分类（如 Cloudflare 质询）
		// 已确认与模型无关，必须保持渠道级语义。
		if classification.ModelScoped {
			decision.model = strings.TrimSpace(classification.Model)
			if decision.model == "" {
				decision.model = in.Model
			}
			if decision.model != "" {
				decision.modelScoped = true
				if classification.HasModelCooldownUntil {
					decision.modelCooldownUntil = classification.ModelCooldownUntil
					decision.hasModelCooldownUntil = true
				}
			}
		} else if errLevel == util.ErrorLevelChannel &&
			!decision.hasChannelCooldownUntil &&
			decision.channelCooldownReason == "" &&
			util.IsModelScopedHTTPStatus(statusCode) {
			decision.model = in.Model
			if decision.model != "" {
				decision.modelScoped = true
			}
		}
		if in.ModelScoped && in.Model != "" {
			decision.model = in.Model
			decision.modelScoped = true
		}
	}

	// 2. 仅给出动作决策（不产生副作用）
	if decision.modelScoped {
		decision.action = ActionRetryModel
		if !in.ModelCooldownUntil.IsZero() {
			decision.modelCooldownUntil = in.ModelCooldownUntil
			decision.hasModelCooldownUntil = true
		}
		if decision.model == in.Model && (decision.keyCooldownReason == util.UsageLimitReachedReason || !in.ModelCooldownUntil.IsZero()) {
			decision.sharedQuotaModels = in.SharedQuotaModels
		}
		return decision
	}
	switch errLevel {
	case util.ErrorLevelCapability:
		decision.action = ActionSkipChannel
	case util.ErrorLevelKeyCapability:
		decision.action = ActionSkipKey
	case util.ErrorLevelClient:
		decision.action = ActionReturnClient
	case util.ErrorLevelKey:
		decision.action = ActionRetryKey
		// OAuth 渠道没有独立 Key，凭证就是渠道：Key 级故障必须落到渠道冷却，
		// 否则被撤权/耗尽的账号每轮都会先被命中一次。401 除外：OAuth 凭证层
		// 会强制刷新后重试，最终仍被拒时再做 24h 冷却或终态禁用。
		if in.KeyIndex == NoKeyIndex && in.StatusCode != http.StatusUnauthorized {
			decision.action = ActionRetryChannel
			decision.channelCooldownUntil = decision.keyCooldownUntil
			decision.hasChannelCooldownUntil = decision.hasKeyCooldownUntil
			decision.channelCooldownReason = decision.keyCooldownReason
		}
	case util.ErrorLevelChannel:
		decision.action = ActionRetryChannel
	default:
		decision.action = ActionReturnClient
	}

	return decision
}

/**
 * @brief 将已匹配或当前评估的自定义规则转换为冷却决策
 * @param in 上游错误及规则；已匹配结果优先，保留原始截止时间
 * @param now 未提供已匹配结果时用于计算冷却截止时间的基准
 * @return 规则指定的冷却决策；不可执行时返回零值
 * @return 规则可执行且所需目标可用时为 true，否则为 false
 */
func configuredCooldownDecision(in ErrorInput, now time.Time) (cooldownDecision, bool) {
	evaluation := in.ConfiguredDetection
	if evaluation == nil {
		statusCode := in.UpstreamStatusCode
		if statusCode == 0 {
			statusCode = in.StatusCode
		}
		detected := EvaluateCooldownDetectionRules(in.CooldownDetectionRules, DetectionInput{
			StatusCode: statusCode,
			ErrorBody:  in.ErrorBody,
		}, now)
		evaluation = &detected
	}
	if !evaluation.Actionable {
		return cooldownDecision{}, false
	}

	reason := fmt.Sprintf("configured_rule_%d", evaluation.Priority)
	switch evaluation.Scope {
	case model.CooldownScopeKey:
		if in.KeyIndex == NoKeyIndex {
			return cooldownDecision{}, false
		}
		return cooldownDecision{
			action:              ActionRetryKey,
			keyCooldownUntil:    evaluation.CooldownUntil,
			hasKeyCooldownUntil: true,
			keyCooldownReason:   reason,
		}, true
	case model.CooldownScopeModel:
		modelName := in.Model
		if modelName == "" {
			return cooldownDecision{}, false
		}
		return cooldownDecision{
			action:                ActionRetryModel,
			model:                 modelName,
			modelScoped:           true,
			modelCooldownUntil:    evaluation.CooldownUntil,
			hasModelCooldownUntil: true,
		}, true
	case model.CooldownScopeChannel:
		return cooldownDecision{
			action:                  ActionRetryChannel,
			channelCooldownUntil:    evaluation.CooldownUntil,
			hasChannelCooldownUntil: true,
			channelCooldownReason:   reason,
		}, true
	default:
		return cooldownDecision{}, false
	}
}

/**
 * @brief 仅做错误分类和动作决策，不写入任何冷却状态。
 * @param in 待分类的上游错误。
 * @return 应执行的重试或返回动作。
 */
func (m *Manager) DecideAction(in ErrorInput) Action {
	return m.classifyDecision(in).action
}

// HandleError 统一错误处理与冷却决策。
//
// 输入:
//   - ChannelID / KeyIndex: 目标渠道与Key（KeyIndex=NoKeyIndex 表示与特定Key无关）
//   - StatusCode / ErrorBody / Headers: 上游错误信息（Headers 用于 429 限流范围分析）
//   - IsNetworkError: 是否为网络错误（与HTTP错误区分）
//
// 返回:
//   - Action: 建议采取的行动
func (m *Manager) HandleError(ctx context.Context, in ErrorInput) Action {
	decision := m.classifyDecision(in)
	return m.handleErrorDecision(ctx, in, decision)
}

// HandleErrorWithKeyFallback applies the optional independent-key relay
// fallback. Ordinary model- and channel-level failures are recorded against
// the selected Key so that another Key can be tried first. Errors with an
// explicit channel cooldown (for example, WebSocket connection-slot
// exhaustion) retain their channel-wide semantics: another Key cannot resolve
// them and must not be penalized.
func (m *Manager) HandleErrorWithKeyFallback(ctx context.Context, in ErrorInput) Action {
	decision := m.classifyDecision(in)
	if canFallbackToOtherKey(in, decision) {
		return m.handleKeyFallback(ctx, in, decision)
	}
	return m.handleErrorDecision(ctx, in, decision)
}

// CanFallbackToOtherKey reports whether independent-key relay fallback applies
// to this failure. It has no side effects and is used by the multi-URL path to
// preserve normal URL failover for explicitly channel-scoped failures.
func (m *Manager) CanFallbackToOtherKey(in ErrorInput) bool {
	return canFallbackToOtherKey(in, m.classifyDecision(in))
}

func canFallbackToOtherKey(in ErrorInput, decision cooldownDecision) bool {
	return in.KeyIndex != NoKeyIndex &&
		(decision.action == ActionRetryModel || decision.action == ActionRetryChannel) &&
		!decision.preventKeyFallback &&
		!decision.hasChannelCooldownUntil
}

func (m *Manager) handleErrorDecision(ctx context.Context, in ErrorInput, decision cooldownDecision) Action {
	if m.supersededByRecovery(in, decision) {
		return decision.action
	}
	channelID := in.ChannelID
	keyIndex := in.KeyIndex
	statusCode := in.StatusCode

	// 4. 根据错误级别执行冷却
	switch decision.action {
	case ActionReturnClient, ActionSkipChannel, ActionSkipKey:
		return decision.action

	case ActionRetryKey:
		// Key级错误:冷却当前Key,继续尝试其他Key
		if keyIndex != NoKeyIndex {
			// [INFO] 特殊处理: 已知Key配额错误自动禁用到指定时间
			if decision.hasKeyCooldownUntil {
				// 直接设置冷却时间到指定时刻
				if err := m.store.SetKeyCooldown(ctx, channelID, keyIndex, decision.keyCooldownUntil); err != nil {
					log.Printf("[WARN] 按重置时间设置 Key 冷却失败 (channel=%d, key=%d, until=%v): %v",
						channelID, keyIndex, decision.keyCooldownUntil, err)
				} else {
					duration := time.Until(decision.keyCooldownUntil)
					log.Printf("[COOLDOWN] Key冷却(%s): 渠道=%d Key=%d 禁用至 %s (%.1f分钟)",
						decision.keyCooldownReason, channelID, keyIndex,
						decision.keyCooldownUntil.Format("2006-01-02 15:04:05"), duration.Minutes())
				}
			} else {
				// 默认逻辑: 使用指数退避策略
				_, err := m.store.BumpKeyCooldown(ctx, channelID, keyIndex, time.Now(), statusCode)
				if err != nil {
					// 冷却更新失败是非致命错误
					// 记录日志但不中断请求处理,避免因数据库BUSY导致无限重试
					log.Printf("[WARN] 更新 Key 冷却失败 (channel=%d, key=%d): %v", channelID, keyIndex, err)
				}
			}
		}
		if m.promoteExhaustedResources(ctx, in) {
			return ActionRetryChannel
		}
		return ActionRetryKey

	case ActionRetryModel:
		if decision.model == "" {
			log.Printf("[WARN] 收到 model_cooldown 但缺少模型名，跳过持久化 (channel=%d)", channelID)
			return ActionRetryModel
		}
		modelCooldownUntil := decision.modelCooldownUntil
		persisted := false
		if decision.hasModelCooldownUntil {
			var err error
			if len(decision.sharedQuotaModels) > 1 {
				err = m.store.ExtendModelCooldowns(ctx, channelID, decision.sharedQuotaModels, modelCooldownUntil)
			} else {
				err = m.store.SetModelCooldown(ctx, channelID, decision.model, modelCooldownUntil)
			}
			if err != nil {
				log.Printf("[WARN] 设置模型冷却失败 (channel=%d, model=%s, until=%v): %v",
					channelID, decision.model, modelCooldownUntil, err)
			} else {
				persisted = true
			}
		} else {
			now := time.Now()
			duration, err := m.store.BumpModelCooldown(ctx, channelID, decision.model, now, statusCode)
			if err != nil {
				log.Printf("[WARN] 更新模型冷却失败 (channel=%d, model=%s): %v",
					channelID, decision.model, err)
			} else {
				modelCooldownUntil = now.Add(duration)
				persisted = true
			}
		}
		if persisted {
			duration := time.Until(modelCooldownUntil)
			log.Printf("[COOLDOWN] 模型冷却: 渠道=%d 模型=%s 禁用至 %s (%.1f分钟)",
				channelID, decision.model,
				modelCooldownUntil.Format("2006-01-02 15:04:05"), duration.Minutes())
		}
		if !decision.preventChannelPromotion && m.promoteExhaustedResources(ctx, in) {
			return ActionRetryChannel
		}
		return ActionRetryModel

	case ActionRetryChannel:
		// 渠道级错误:冷却整个渠道,切换到其他渠道
		if decision.hasChannelCooldownUntil {
			if err := m.store.SetChannelCooldown(ctx, channelID, decision.channelCooldownUntil); err != nil {
				log.Printf("[WARN] 按重置时间设置渠道冷却失败 (channel=%d, until=%v): %v",
					channelID, decision.channelCooldownUntil, err)
			} else {
				duration := time.Until(decision.channelCooldownUntil)
				log.Printf("[COOLDOWN] 渠道冷却(%s): 渠道=%d 禁用至 %s (%.1f分钟)",
					decision.channelCooldownReason, channelID,
					decision.channelCooldownUntil.Format("2006-01-02 15:04:05"), duration.Minutes())
			}
			return ActionRetryChannel
		}

		// 默认逻辑: 使用指数退避策略
		_, err := m.store.BumpChannelCooldown(ctx, channelID, time.Now(), statusCode)
		if err != nil {
			// 冷却更新失败是非致命错误
			// 设计原则: 数据库故障不应阻塞用户请求,系统应降级服务
			// 影响: 可能导致短暂的冷却状态不一致,但总比拒绝服务更好
			log.Printf("[WARN] 更新渠道冷却失败 (channel=%d): %v", channelID, err)
		}
		return ActionRetryChannel

	default:
		// 未知错误级别:保守策略,直接返回
		return ActionReturnClient
	}
}

func (m *Manager) handleKeyFallback(ctx context.Context, in ErrorInput, decision cooldownDecision) Action {
	if decision.hasModelCooldownUntil {
		if m.keyRecoveredSince(in) {
			logSupersededCooldown(in)
			return ActionRetryKey
		}
		if err := m.store.SetKeyCooldown(ctx, in.ChannelID, in.KeyIndex, decision.modelCooldownUntil); err != nil {
			log.Printf("[WARN] 渠道故障换Key时按模型重置时间设置 Key 冷却失败 (channel=%d, key=%d, until=%v): %v",
				in.ChannelID, in.KeyIndex, decision.modelCooldownUntil, err)
		} else {
			log.Printf("[COOLDOWN] 渠道故障优先换Key: 渠道=%d Key=%d 禁用至 %s",
				in.ChannelID, in.KeyIndex, decision.modelCooldownUntil.Format("2006-01-02 15:04:05"))
		}
	} else if _, err := m.store.BumpKeyCooldown(ctx, in.ChannelID, in.KeyIndex, time.Now(), in.StatusCode); err != nil {
		log.Printf("[WARN] 渠道故障换Key时更新 Key 冷却失败 (channel=%d, key=%d): %v", in.ChannelID, in.KeyIndex, err)
	} else {
		log.Printf("[COOLDOWN] 渠道故障优先换Key: 渠道=%d Key=%d", in.ChannelID, in.KeyIndex)
	}

	if m.promoteExhaustedResources(ctx, in) {
		return ActionRetryChannel
	}
	return ActionRetryKey
}

func (m *Manager) promoteExhaustedResources(ctx context.Context, in ErrorInput) bool {
	now := time.Now()
	keyUntil, allKeysCooled := m.allEnabledKeysCooldownUntil(ctx, in.ChannelID, now)
	modelUntil, allModelsCooled := m.allConfiguredModelsCooldownUntil(ctx, in, now)
	if !allKeysCooled && !allModelsCooled {
		return false
	}

	channelUntil := keyUntil
	reason := "all_keys_cooled"
	if allModelsCooled {
		if !allKeysCooled || modelUntil.After(channelUntil) {
			channelUntil = modelUntil
		}
		reason = "all_models_cooled"
	}
	if allKeysCooled && allModelsCooled {
		reason = "all_models_and_keys_cooled"
	}

	if err := m.store.SetChannelCooldown(ctx, in.ChannelID, channelUntil); err != nil {
		log.Printf("[WARN] 资源耗尽后设置渠道冷却失败 (channel=%d, reason=%s, until=%v): %v",
			in.ChannelID, reason, channelUntil, err)
	} else {
		log.Printf("[COOLDOWN] 渠道冷却(%s): 渠道=%d 禁用至 %s",
			reason, in.ChannelID, channelUntil.Format("2006-01-02 15:04:05"))
	}
	return true
}

func (m *Manager) allEnabledKeysCooldownUntil(ctx context.Context, channelID int64, now time.Time) (time.Time, bool) {
	keys, err := m.store.GetAPIKeys(ctx, channelID)
	if err != nil {
		log.Printf("[WARN] 查询 Key 冷却状态失败 (channel=%d): %v", channelID, err)
		return time.Time{}, false
	}

	var earliest time.Time
	enabledCount := 0
	for _, key := range keys {
		if key == nil || key.Disabled {
			continue
		}
		enabledCount++
		until := time.Unix(key.CooldownUntil, 0)
		if !until.After(now) {
			return time.Time{}, false
		}
		if earliest.IsZero() || until.Before(earliest) {
			earliest = until
		}
	}
	return earliest, enabledCount > 0 && !earliest.IsZero()
}

func (m *Manager) allConfiguredModelsCooldownUntil(ctx context.Context, in ErrorInput, now time.Time) (time.Time, bool) {
	models := in.ChannelModels
	if len(models) == 0 {
		return time.Time{}, false
	}

	cooldowns, err := m.store.GetAllModelCooldowns(ctx)
	if err != nil {
		log.Printf("[WARN] 查询模型冷却状态失败 (channel=%d): %v", in.ChannelID, err)
		return time.Time{}, false
	}
	channelCooldowns := cooldowns[in.ChannelID]
	var earliest time.Time
	for _, modelName := range models {
		until, exists := channelCooldowns[modelName]
		if !exists || !until.After(now) {
			return time.Time{}, false
		}
		if earliest.IsZero() || until.Before(earliest) {
			earliest = until
		}
	}
	return earliest, !earliest.IsZero()
}

/**
 * @brief 清除渠道冷却，并使更早请求的明确截止时间失效
 * @param ctx 存储写入上下文
 * @param channelID 目标渠道
 * @param recoveredAt 渠道确认可用的时刻：成功请求用其开始时间，手动恢复用当前时间，零值只清除冷却
 * @return 存储写入失败时返回错误
 */
func (m *Manager) ClearChannelCooldown(ctx context.Context, channelID int64, recoveredAt time.Time) error {
	m.markRecovered(recoveryTarget{channelID: channelID, scope: recoveryScopeChannel}, recoveredAt)
	_, err := m.store.ResetChannelCooldown(ctx, channelID)
	return err
}

/**
 * @brief 手动清除渠道、Key 和模型冷却，并忽略此前发出的请求稍后带回的明确截止时间
 * @param ctx 存储写入上下文
 * @param channelID 目标渠道
 * @return 存储写入失败时返回错误
 */
func (m *Manager) ClearAllCooldowns(ctx context.Context, channelID int64) error {
	m.markRecovered(recoveryTarget{channelID: channelID}, time.Now())
	return m.store.ResetAllCooldowns(ctx, channelID)
}

/**
 * @brief 清除 Key 冷却，并使更早请求的明确截止时间失效
 * @param ctx 存储写入上下文
 * @param channelID 目标渠道
 * @param keyIndex 已恢复的 Key 索引
 * @param recoveredAt Key 确认可用的时刻，取值同 ClearChannelCooldown
 * @return 存储写入失败时返回错误
 */
func (m *Manager) ClearKeyCooldown(ctx context.Context, channelID int64, keyIndex int, recoveredAt time.Time) error {
	m.markRecovered(recoveryTarget{channelID: channelID, scope: recoveryScopeKey, keyIndex: keyIndex}, recoveredAt)
	_, err := m.store.ResetKeyCooldown(ctx, channelID, keyIndex)
	return err
}

/**
 * @brief 清除实际上游模型的冷却，并使更早请求的明确截止时间失效
 * @param ctx 存储写入上下文
 * @param channelID 目标渠道
 * @param model 已恢复的实际上游模型
 * @param recoveredAt 模型确认可用的时刻，取值同 ClearChannelCooldown
 * @return 存储写入失败时返回错误
 */
func (m *Manager) ClearModelCooldown(ctx context.Context, channelID int64, model string, recoveredAt time.Time) error {
	m.markRecovered(recoveryTarget{channelID: channelID, scope: recoveryScopeModel, model: model}, recoveredAt)
	_, err := m.store.ResetModelCooldown(ctx, channelID, model)
	return err
}
