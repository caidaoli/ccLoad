package app

import (
	"context"
	"time"

	"ccLoad/internal/codebuddyauth"
	"ccLoad/internal/model"
)

/**
 * @brief 只从已存渠道继承签到记录，避免导入文件覆盖当日领取状态。
 * @param dst 待保存的凭证，原地更新。
 * @param src 同账号当前凭证；新建渠道使用空凭证。
 */
func copyCodeBuddySchedule(dst, src *codebuddyauth.Credential) {
	dst.PendingClaimDay = src.PendingClaimDay
	dst.CheckinDay = src.CheckinDay
}

/**
 * @brief 对同账号的最新凭证原子更新签到记录，不覆盖并发令牌轮换或余额写入。
 * @param ctx 请求上下文。
 * @param id 渠道 ID。
 * @param identity 开始操作时的账号。
 * @param change 仅修改签到字段，返回 false 表示无需写入。
 * @return 成功写入返回 true，无需更新或写入失败返回 false。
 * @return 账号变化、读写失败或持续 CAS 冲突时返回错误。
 * @note 只重试本地条件写入，不重发任何上游操作。
 */
func (s *Server) updateCodeBuddySchedule(ctx context.Context, id int64, identity *codebuddyauth.Credential, change func(*codebuddyauth.Credential) bool) (bool, error) {
	for range 3 {
		current, err := s.store.GetConfig(ctx, id)
		if err != nil || !current.UsesCodeBuddyOAuth() {
			return false, errOAuthUsagePersistFailed
		}
		cred, err := codebuddyauth.ParseCredential([]byte(current.OAuthCredential))
		if err != nil || !codeBuddyIdentityMatches(identity, cred) {
			return false, errOAuthUsagePersistFailed
		}
		if !change(cred) {
			return false, nil
		}
		raw, err := cred.JSON()
		if err != nil {
			return false, err
		}
		updated, err := s.store.CompareAndSwapOAuthCredential(ctx, id, model.AuthTypeCodeBuddyOAuth, current.OAuthCredential, raw)
		if err != nil {
			return false, errOAuthUsagePersistFailed
		}
		if updated {
			s.invalidateChannelRelatedCache(id)
			s.InvalidateChannelListCache()
			return true, nil
		}
	}
	return false, errOAuthUsagePersistFailed
}

/**
 * @brief 标记国际奖励当日已经提交但上游尚未确认到账的状态。
 * @return 不包含预测奖励的待确认结果。
 */
func pendingWorkBuddyClaim() codebuddyauth.CheckinResult {
	return codebuddyauth.CheckinResult{Status: "unknown", Message: "国际奖励领取结果待确认，今日只回查状态，不重复提交"}
}

/**
 * @brief 只读查询签到状态，已提交的国际奖励不再按过时的活动清单提示可领。
 * @param ctx 查询上下文。
 * @param service 渠道服务。
 * @param cred 含当日领取标记的凭证。
 * @param day 发起查询时的北京时间日期。
 * @return 上游确认的状态或待确认提示。
 * @return 查询错误，保留明确认证失败供刷新使用。
 */
func codeBuddyCheckinStatus(ctx context.Context, service *codebuddyauth.Service, cred *codebuddyauth.Credential, day string) (codebuddyauth.CheckinResult, error) {
	status, err := service.CheckinStatus(ctx, cred)
	if cred.IsInternational() && cred.PendingClaimDay == day && status.Status != "already_checked" && status.Status != "failed" {
		return pendingWorkBuddyClaim(), err
	}
	return status, err
}

/**
 * @brief 国内直接签到；国际领奖前持久化当日提交标记，未知结果当天只允许回查。
 * @param ctx 本轮签到上下文。
 * @param cfg 渠道快照。
 * @param service 渠道私有服务副本。
 * @param cred 当前有效凭证。
 * @return 已确认状态、可领金额或未确认原因。
 * @return 状态查询、上游拒绝或保护标记保存失败时返回错误。
 * @note 国际活动按北京时间划日，跨实例并发只允许一次在途提交。
 */
func (s *Server) claimCodeBuddy(ctx context.Context, cfg *model.Config, service *codebuddyauth.Service, cred *codebuddyauth.Credential) (codebuddyauth.CheckinResult, error) {
	if !cred.IsInternational() || cred.EnterpriseID != "" {
		return service.DailyCheckin(ctx, cred)
	}
	day := time.Now().In(providerCheckinLocation).Format(time.DateOnly)
	if cred.PendingClaimDay == day {
		return codeBuddyCheckinStatus(ctx, service, cred, day)
	}
	var reserved, duplicate bool
	service.BeforeInternationalClaim = func(ctx context.Context) error {
		updated, err := s.updateCodeBuddySchedule(ctx, cfg.ID, cred, func(latest *codebuddyauth.Credential) bool {
			if latest.PendingClaimDay == day || time.Now().In(providerCheckinLocation).Format(time.DateOnly) != day {
				return false
			}
			latest.PendingClaimDay = day
			return true
		})
		if err != nil {
			return err
		}
		if !updated {
			duplicate = true
			return errOAuthUsagePersistFailed
		}
		reserved = true
		return nil
	}
	claim, err := service.DailyCheckin(ctx, cred)
	if duplicate {
		return pendingWorkBuddyClaim(), nil
	}
	if reserved && (claim.Status == "failed" || claim.Status == "ineligible" || claim.Status == "inactive") {
		cleared, saveErr := s.updateCodeBuddySchedule(ctx, cfg.ID, cred, func(latest *codebuddyauth.Credential) bool {
			if latest.PendingClaimDay != day {
				return false
			}
			latest.PendingClaimDay = ""
			return true
		})
		if saveErr != nil || !cleared {
			return pendingWorkBuddyClaim(), errOAuthUsagePersistFailed
		}
	}
	return claim, err
}
