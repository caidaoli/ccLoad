package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"ccLoad/internal/codexauth"
	"ccLoad/internal/util"

	"github.com/gin-gonic/gin"
)

/**
 * @brief 手动重置因并发、库存或上游兑换结果产生的冲突
 */
var (
	errCodexQuotaResetDeclined    = errors.New("upstream did not reset Codex quota") ///< 上游明确未重置
	errCodexQuotaResetInProgress  = errors.New("codex quota reset is already in progress")
	errCodexQuotaResetUnavailable = errors.New("no Codex quota reset credit is available")
)

/**
 * @brief 可用 Codex 重置卡；上游 ID 仅用于本次兑换
 */
type codexQuotaResetCredit struct {
	id        string     ///< 不写入额度快照或管理接口响应
	ExpiresAt *time.Time `json:"expires_at"` ///< UTC 到期时间；null 表示永久
}

/**
 * @brief 管理页面的可用券快照及本次查询的选卡状态
 */
type codexQuotaResetCredits struct {
	incomplete     bool                    ///< 上游报告的可用数量超过已确认的明细，兑换时无法保证选中最早卡
	AvailableCount int                     `json:"available_count"`   ///< 有明细时最多展示可用明细数
	Credits        []codexQuotaResetCredit `json:"credits,omitempty"` ///< 可用券，保留上游明细顺序
}

type codexQuotaResetResponse struct {
	Reset    bool               `json:"reset"`
	Usage    *oauthUsageSummary `json:"usage,omitempty"`
	Warnings []string           `json:"warnings,omitempty"`
}

func cloneCodexQuotaResetCredits(source *codexQuotaResetCredits) *codexQuotaResetCredits {
	if source == nil {
		return nil
	}
	clone := *source
	clone.Credits = append([]codexQuotaResetCredit(nil), source.Credits...)
	return &clone
}

func requestCodexResetCredits(
	ctx context.Context,
	client *http.Client,
	credential *codexauth.Credential,
	now time.Time,
) (*codexQuotaResetCredits, error) {
	if client == nil {
		return nil, errors.New("usage: Codex reset credit request is unavailable")
	}
	req, err := newCodexQuotaRequest(ctx, http.MethodGet, codexResetCreditsURL, nil, credential)
	if err != nil {
		return nil, errors.New("usage: Codex reset credit request is unavailable")
	}
	body, err := executeOAuthUsageRequest(client, req, "Codex reset credit")
	if err != nil {
		return nil, err
	}
	return parseCodexResetCredits(body, now)
}

/**
 * @brief 解析可用券明细，保留上游可能截断列表的信息供兑换判断
 * @param body 上游详情响应
 * @param now 用于排除已到期卡的时间
 * @return 券信息；响应无效时返回 nil
 * @return 响应无法解码或缺少数量和明细时返回错误
 */
func parseCodexResetCredits(body []byte, now time.Time) (*codexQuotaResetCredits, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var payload any
	if err := decoder.Decode(&payload); err != nil {
		return nil, errors.New("usage: Codex reset credit response is invalid")
	}

	items, hasItems, availableCount, hasCount := codexResetCreditContainer(payload)
	if !hasItems && !hasCount {
		return nil, errors.New("usage: Codex reset credit response is invalid")
	}
	credits := make([]codexQuotaResetCredit, 0, len(items))
	for _, item := range items {
		credit, ok := normalizeCodexResetCredit(item, now)
		if ok {
			credits = append(credits, credit)
		}
	}

	incomplete := availableCount > len(credits) && (hasItems || availableCount > 1)
	if !hasCount {
		availableCount = len(credits)
	} else if hasItems {
		availableCount = min(availableCount, len(credits))
	}
	return &codexQuotaResetCredits{AvailableCount: availableCount, Credits: credits, incomplete: incomplete}, nil
}

func codexResetCreditContainer(payload any) ([]any, bool, int, bool) {
	switch value := payload.(type) {
	case []any:
		return value, true, 0, false
	case map[string]any:
		count, hasCount := codexResetCreditCount(value)
		for _, key := range []string{"credits", "rate_limit_reset_credits", "items", "data"} {
			nested, ok := value[key]
			if !ok {
				continue
			}
			switch nestedValue := nested.(type) {
			case []any:
				return nestedValue, true, count, hasCount
			case map[string]any:
				items, hasItems, nestedCount, nestedHasCount := codexResetCreditContainer(nestedValue)
				if !hasCount && nestedHasCount {
					count, hasCount = nestedCount, true
				}
				if hasItems {
					return items, true, count, hasCount
				}
			}
		}
		return nil, false, count, hasCount
	default:
		return nil, false, 0, false
	}
}

func codexResetCreditCount(payload map[string]any) (int, bool) {
	for _, key := range []string{"available_count", "availableCount"} {
		value, ok := payload[key]
		if !ok {
			continue
		}
		var parsed int64
		var err error
		switch typed := value.(type) {
		case json.Number:
			parsed, err = strconv.ParseInt(string(typed), 10, 64)
		case string:
			parsed, err = strconv.ParseInt(strings.TrimSpace(typed), 10, 64)
		default:
			continue
		}
		if err == nil && parsed >= 0 && parsed <= int64(^uint(0)>>1) {
			return int(parsed), true
		}
	}
	return 0, false
}

/**
 * @brief 从上游明细中提取未过期的可用卡，保留兑换所需的原始 ID
 * @param payload 上游单卡明细
 * @param now 用于排除已到期卡的时间
 * @return 可用卡；无效时为零值
 * @return 是否符合重置类型、状态和到期条件
 */
func normalizeCodexResetCredit(payload any, now time.Time) (codexQuotaResetCredit, bool) {
	item, ok := payload.(map[string]any)
	if !ok {
		return codexQuotaResetCredit{}, false
	}
	resetType := strings.ToLower(strings.TrimSpace(firstStringValue(item, "reset_type", "resetType")))
	if resetType != "" && resetType != "codex_rate_limits" {
		return codexQuotaResetCredit{}, false
	}
	status := strings.ToLower(strings.TrimSpace(firstStringValue(item, "status")))
	if status != "" && status != "available" {
		return codexQuotaResetCredit{}, false
	}
	credit := codexQuotaResetCredit{id: strings.TrimSpace(firstStringValue(item, "id"))}
	rawExpiry, present := item["expires_at"]
	if !present {
		rawExpiry, present = item["expiresAt"]
	}
	if present && rawExpiry == nil {
		return credit, true
	}
	expiresAt, _ := rawExpiry.(string)
	expires, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(expiresAt))
	if err != nil || !expires.After(now) {
		return codexQuotaResetCredit{}, false
	}
	expires = expires.UTC()
	credit.ExpiresAt = &expires
	return credit, true
}

func firstStringValue(payload map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := payload[key].(string); ok {
			return value
		}
	}
	return ""
}

/**
 * @brief 选择最先到期的可用卡；上游只报告一张卡时允许按数量兑换
 * @return 上游卡 ID；单卡旧格式可为空
 * @return 无可用卡或明细不足以确认最早到期卡时返回冲突原因
 */
func (credits *codexQuotaResetCredits) earliestCreditID() (string, error) {
	if credits.incomplete {
		return "", errors.New("cannot select earliest Codex reset credit: incomplete credit details")
	}
	if credits.AvailableCount == 0 {
		return "", errCodexQuotaResetUnavailable
	}
	if len(credits.Credits) == 0 {
		return "", nil
	}
	earliest := credits.Credits[0]
	for _, credit := range credits.Credits[1:] {
		if credit.ExpiresAt != nil && (earliest.ExpiresAt == nil || credit.ExpiresAt.Before(*earliest.ExpiresAt)) {
			earliest = credit
		}
	}
	if earliest.id == "" && len(credits.Credits) > 1 {
		return "", errors.New("cannot select earliest Codex reset credit: missing credit ID")
	}
	return earliest.id, nil
}

/**
 * @brief 单次兑换选中的 Codex 重置卡
 * @param ctx 请求上下文
 * @param client 渠道 HTTP 客户端
 * @param credential 渠道凭证
 * @param creditID 上游卡 ID，单卡旧格式为空
 * @return 请求或响应异常时返回错误；上游明确未重置时返回 errCodexQuotaResetDeclined
 */
func (s *Server) consumeCodexResetCredit(
	ctx context.Context,
	client *http.Client,
	credential *codexauth.Credential,
	creditID string,
) error {
	request := map[string]string{"redeem_request_id": util.NewUUIDv4()}
	if creditID != "" {
		request["credit_id"] = creditID
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return errors.New("encode Codex quota reset request")
	}
	req, err := newCodexQuotaRequest(
		ctx, http.MethodPost, codexResetCreditConsumeURL, bytes.NewReader(payload), credential,
	)
	if err != nil {
		return errors.New("build Codex quota reset request")
	}
	body, err := executeOAuthUsageRequest(client, req, "Codex quota reset")
	if err != nil {
		return err
	}
	var response struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return errors.New("codex quota reset response is invalid")
	}
	switch response.Code {
	case "reset", "success":
		return nil
	case "already_redeemed", "nothing_to_reset", "no_credit":
		return fmt.Errorf("%w: %s", errCodexQuotaResetDeclined, response.Code)
	default:
		return errors.New("codex quota reset response is invalid")
	}
}

/**
 * @brief 为渠道兑换一张最先到期的 Codex 重置卡
 * @param c 管理请求上下文，路径参数 id 指定渠道
 * @note 同渠道并发兑换返回冲突。上游确认消费后执行本地清理，失败仅返回警告。
 */
func (s *Server) HandleResetCodexQuota(c *gin.Context) {
	id, err := ParseInt64Param(c, "id")
	if err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "invalid channel id")
		return
	}
	cfg, err := s.store.GetConfig(c.Request.Context(), id)
	if err != nil {
		RespondError(c, http.StatusNotFound, errOAuthUsageChannelNotFound)
		return
	}
	if !cfg.UsesCodexOAuth() {
		RespondError(c, http.StatusConflict, errOAuthUsageUnsupported)
		return
	}
	if _, loaded := s.codexQuotaResetInFlight.LoadOrStore(id, struct{}{}); loaded {
		RespondError(c, http.StatusConflict, errCodexQuotaResetInProgress)
		return
	}
	defer s.codexQuotaResetInFlight.Delete(id)

	requestCtx, cancel := context.WithTimeout(c.Request.Context(), oauthUsageTimeout)
	defer cancel()
	credential, err := s.codexCredentials.credential(requestCtx, cfg, false)
	if err != nil {
		RespondError(c, http.StatusBadGateway, oauthUsageCredentialRefreshError(err, "Codex credential refresh failed"))
		return
	}
	client := s.getClientForChannel(cfg)
	credits, err := requestCodexResetCredits(requestCtx, client, credential, time.Now())
	if err != nil {
		RespondError(c, http.StatusBadGateway, errors.New("query Codex quota reset credits failed"))
		return
	}
	creditID, err := credits.earliestCreditID()
	if err != nil {
		RespondError(c, http.StatusConflict, err)
		return
	}
	quotaResetAt := time.Now().UTC()
	if err := s.consumeCodexResetCredit(requestCtx, client, credential, creditID); err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, errCodexQuotaResetDeclined) {
			status = http.StatusConflict
		}
		RespondError(c, status, err)
		return
	}

	postCtx, postCancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), oauthUsageTimeout)
	defer postCancel()
	warnings := make([]string, 0, 4)
	if err := s.resetOAuthQuotaCostUsage(postCtx, id, quotaResetAt); err != nil {
		warnings = append(warnings, "Codex quota was reset, but local cost usage reset failed")
	}
	if err := s.resetAllChannelCooldowns(postCtx, id); err != nil {
		warnings = append(warnings, "Codex quota was reset, but local cooldown cleanup failed")
	}
	usage, err := s.refreshOAuthUsage(postCtx, id)
	if err != nil {
		warnings = append(warnings, "Codex quota was reset, but refreshed usage is unavailable")
		usage = nil
	}
	RespondJSON(c, http.StatusOK, codexQuotaResetResponse{Reset: true, Usage: usage, Warnings: warnings})
}
