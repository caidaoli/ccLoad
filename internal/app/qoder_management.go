package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"ccLoad/internal/model"
	"ccLoad/internal/qoderauth"

	"github.com/gin-gonic/gin"
)

func (s *Server) requestQoderUsage(ctx context.Context, cfg *model.Config) (*oauthUsageSummary, error) {
	credential, err := s.qoderCredentials.credential(ctx, cfg, false, "")
	if err != nil {
		return nil, err
	}
	service := *s.qoderService
	service.Client = s.getClientForChannel(cfg)
	usage, err := service.FetchUsage(ctx, credential)
	var endpointErr *qoderauth.HTTPError
	if errors.As(err, &endpointErr) && endpointErr.StatusCode == 401 {
		credential, err = s.qoderCredentials.credential(ctx, cfg, true, credential.AccessToken)
		if err == nil {
			usage, err = service.FetchUsage(ctx, credential)
		}
	}
	if err != nil {
		return nil, err
	}
	return &oauthUsageSummary{Provider: qoderauth.ChannelType, PlanType: usage.Plan, QoderCredits: usage, Windows: []oauthUsageWindow{}}, nil
}

func (s *Server) updateQoderCredential(ctx context.Context, id int64, identity *qoderauth.Credential, update func(*qoderauth.Credential)) error {
	for range 3 {
		cfg, err := s.store.GetConfig(ctx, id)
		if err != nil {
			return err
		}
		if !cfg.UsesQoderOAuth() {
			return errors.New("qoder channel authentication changed")
		}
		credential, err := qoderauth.ParseCredential([]byte(cfg.OAuthCredential))
		if err != nil {
			return err
		}
		if !qoderIdentityMatches(identity, credential) {
			return errors.New("qoder account changed")
		}
		update(credential)
		payload, err := credential.JSON()
		if err != nil {
			return err
		}
		changed, err := s.store.CompareAndSwapOAuthCredential(ctx, id, model.AuthTypeQoderOAuth, cfg.OAuthCredential, payload)
		if err != nil {
			return err
		}
		if changed {
			s.invalidateChannelRelatedCache(id)
			s.InvalidateChannelListCache()
			return nil
		}
	}
	return errors.New("qoder credential changed concurrently; retry")
}

type qoderCheckinResponse struct {
	*qoderauth.CheckinResult
	Usage *oauthUsageSummary `json:"usage,omitempty"`
}

/**
 * @brief 领取或确认 Qoder 每日签到，并保存对应活动窗口的状态。
 * @param ctx 请求上下文。
 * @param cfg Qoder 渠道及其账号配置。
 * @return 确认的活动状态和可用的余额快照。
 * @return 上游或凭据请求失败时返回错误，保存签到失败时附带已确认的活动状态。
 * @note 同进程同渠道的手动和定时签到串行执行；认证拒绝后可刷新一次，未下发活动不轮询。
 */
func (s *Server) checkInQoder(ctx context.Context, cfg *model.Config) (result *qoderCheckinResponse, err error) {
	// A per-channel lock serializes manual and scheduled claims. Upstream campaign
	// state is authoritative across processes and after an uncertain POST outcome.
	value, _ := s.qoderCheckins.LoadOrStore(cfg.ID, make(chan struct{}, 1))
	gate := value.(chan struct{})
	select {
	case gate <- struct{}{}:
		defer func() { <-gate }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func(auditCtx context.Context) {
		payload := channelCheckinAuditMessage{Profile: qoderauth.ChannelType, Status: "failed"}
		code := 200
		if result != nil {
			payload.Status, payload.Message = result.Status, result.Message
			if result.Reward > 0 {
				payload.Reward, payload.Unit = &result.Reward, result.Unit
			}
		}
		if err != nil {
			code = 502
			payload.Message = qoderCheckinFailure(err)
			if result != nil {
				payload.Message = "已确认领取，但保存签到状态失败"
			}
		}
		if logErr := s.writeChannelCheckinAuditLog(auditCtx, cfg, time.Now(), code, payload); logErr != nil {
			log.Printf("[WARN] Qoder 签到日志写入失败: %v", logErr)
		}
	}(ctx)
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	credential, err := s.qoderCredentials.credential(ctx, cfg, false, "")
	if err != nil {
		return nil, err
	}
	service := *s.qoderService
	service.Client = s.getClientForChannel(cfg)
	now := time.Now()
	window := qoderauth.CheckinWindow(now)
	if credential.Region == "global" && now.In(window.Location()).Hour() < 10 {
		return &qoderCheckinResponse{CheckinResult: &qoderauth.CheckinResult{Status: "unavailable", Message: "国际版每日积分活动于北京时间 10:00 开始"}}, nil
	}
	claimed, err := service.Checkin(ctx, credential)
	var endpointErr *qoderauth.HTTPError
	if errors.As(err, &endpointErr) && endpointErr.StatusCode == 401 {
		credential, err = s.qoderCredentials.credential(ctx, cfg, true, credential.AccessToken)
		if err == nil {
			claimed, err = service.Checkin(ctx, credential)
		}
	}
	if err != nil {
		return nil, err
	}
	result = &qoderCheckinResponse{CheckinResult: claimed}
	if claimed.Status == "unavailable" && credential.UnavailableWindow != window.Unix() {
		if saveErr := s.updateQoderCredential(ctx, cfg.ID, credential, func(current *qoderauth.Credential) {
			current.UnavailableWindow = max(current.UnavailableWindow, window.Unix())
		}); saveErr != nil {
			log.Printf("[WARN] Qoder 无活动窗口保存失败 channel=%d", cfg.ID)
		}
	}
	if claimed.Status == "claimed" || claimed.Status == "already_claimed" {
		if err = s.updateQoderCredential(ctx, cfg.ID, credential, claimed.UpdateCredential); err != nil {
			return result, err
		}
	}
	requestedAt := time.Now()
	summary, usageErr := s.requestQoderUsage(ctx, cfg)
	if usageErr == nil {
		summary, usageErr = s.persistOAuthUsage(ctx, cfg, summary, requestedAt, time.Now())
	}
	if usageErr != nil {
		log.Printf("[WARN] Qoder 签到后余额刷新失败 channel=%d", cfg.ID)
	} else {
		result.Usage = summary
	}
	if claimed.Status == "unavailable" && credential.Region == "global" && result.Usage != nil && strings.EqualFold(result.Usage.PlanType, "free") {
		result.Message = "Free 套餐不参与每日积分活动"
	}
	return result, nil
}

/**
 * @brief 返回不包含上游正文、URL 或账号字段的签到错误说明。
 * @param err 签到请求错误。
 * @return 管理界面与审计日志可展示的原因。
 */
func qoderCheckinFailure(err error) string {
	var endpointErr *qoderauth.HTTPError
	switch {
	case errors.As(err, &endpointErr):
		return fmt.Sprintf("Qoder 签到请求失败（HTTP %d）", endpointErr.StatusCode)
	case errors.Is(err, context.DeadlineExceeded):
		return "Qoder 签到超时"
	default:
		return "Qoder 未确认签到，请检查账号授权和活动状态"
	}
}

/**
 * @brief 仅排除已有明确套餐证据的国际 Free，额度刷新后按最新套餐重新判断。
 * @param cred 当前渠道凭证与持久化额度快照。
 * @return 已确认无国际每日积分资格时返回 true；无套餐信息不视为 Free。
 */
func qoderCheckinUnsupported(cred *qoderauth.Credential) bool {
	if cred.Region != "global" || cred.OAuthUsage == "" {
		return false
	}
	usage, _, _ := persistedOAuthUsage([]byte(cred.OAuthUsage), qoderauth.ChannelType)
	return usage != nil && strings.EqualFold(usage.PlanType, "free")
}

/**
 * @brief 手动领取每日活动，不受本窗口自动扫描结果限制。
 * @param c 包含渠道 ID 的管理请求。
 */
func (s *Server) HandleQoderCheckin(c *gin.Context) {
	id, err := ParseInt64Param(c, "id")
	if err != nil {
		RespondError(c, 400, err)
		return
	}
	cfg, err := s.store.GetConfig(c.Request.Context(), id)
	if err != nil {
		RespondErrorMsg(c, 404, "channel not found")
		return
	}
	if !cfg.UsesQoderOAuth() {
		RespondErrorMsg(c, 409, "channel does not use Qoder")
		return
	}
	cred, err := qoderauth.ParseCredential([]byte(cfg.OAuthCredential))
	if err != nil || qoderCheckinUnsupported(cred) {
		RespondErrorMsg(c, 409, "unsupported")
		return
	}
	result, err := s.checkInQoder(c.Request.Context(), cfg)
	if err != nil {
		if result != nil {
			RespondErrorMsg(c, 502, "已确认领取，但保存签到状态失败")
		} else {
			RespondErrorMsg(c, 502, qoderCheckinFailure(err))
		}
		return
	}
	RespondJSON(c, 200, result)
}

// HandleQoderUMIDStatus reports optional international check-in component availability.
func (s *Server) HandleQoderUMIDStatus(c *gin.Context) { RespondJSON(c, 200, s.qoderUMID.Status()) }

// HandleInstallQoderUMID starts installing the verified official component without tying it to this
// request; clients poll the status endpoint for progress and the result.
func (s *Server) HandleInstallQoderUMID(c *gin.Context) {
	s.qoderUMID.Install()
	RespondJSON(c, 200, s.qoderUMID.Status())
}
