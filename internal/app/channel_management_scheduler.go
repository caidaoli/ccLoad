package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"ccLoad/internal/codebuddyauth"
	"ccLoad/internal/model"
	"ccLoad/internal/qoderauth"
)

const (
	channelManagementScheduleInterval = time.Minute
	channelManagementScheduleWorkers  = 4
	codeBuddyCheckinTimeout           = 60 * time.Second
)

/**
 * @brief 按管理账户计划调度每日签到。
 * @param initial 启动补偿用的只读渠道快照，后续扫描重新读取存储。
 * @note 仅管理账户启动立即补偿；Qoder、CodeBuddy 等 OAuth 签到随每日定时检测执行，不在这里触发。
 */
func (s *Server) managementCheckinLoop(initial []*model.Config) {
	defer s.wg.Done()

	ctx := s.baseCtx
	if err := s.runManagementCheckins(ctx, initial, time.Now()); err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("[WARN] 管理账户每日签到补偿扫描失败: %v", err)
	}

	ticker := time.NewTicker(channelManagementScheduleInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.shutdownCh:
			return
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if err := s.runDueManagementCheckins(ctx, now); err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("[WARN] 管理账户每日签到扫描失败: %v", err)
			}
		}
	}
}

/**
 * @brief 在每日定时检测到期时为支持签到的 OAuth 渠道自动签到。
 * @param ctx 定时检测上下文，取消时停止后续上游请求。
 * @param cfg 本轮到期的渠道配置快照。
 * @param now 当前时间，按北京时间判断窗口与签到日。
 * @note 重读最新凭据，跳过扫描后已手动签到或已关闭定时检测的渠道。
 */
func (s *Server) runScheduledProviderCheckin(ctx context.Context, cfg *model.Config, now time.Time) {
	if !cfg.UsesQoderOAuth() && !cfg.UsesCodeBuddyOAuth() {
		return
	}
	current, err := s.store.GetConfig(ctx, cfg.ID)
	if err != nil || !current.Enabled || !current.ScheduledCheckEnabled {
		return
	}
	switch {
	case current.UsesQoderOAuth():
		s.runScheduledQoderCheckin(ctx, current, now)
	case current.UsesCodeBuddyOAuth():
		s.runScheduledCodeBuddyCheckin(ctx, current, now)
	}
}

/**
 * @brief 在北京时间 10:00 窗口开启后尝试一次 Qoder 签到。
 * @param ctx 任务上下文。
 * @param cfg Qoder 渠道配置快照。
 * @param now 当前时间。
 */
func (s *Server) runScheduledQoderCheckin(ctx context.Context, cfg *model.Config, now time.Time) {
	if now.In(providerCheckinLocation).Hour() < 10 {
		return
	}
	cred, err := qoderauth.ParseCredential([]byte(cfg.OAuthCredential))
	if err != nil || qoderCheckinUnsupported(cred) {
		return
	}
	window := qoderauth.CheckinWindow(now).Unix()
	if cred.LastCheckinAt >= window || cred.UnavailableWindow == window {
		return
	}
	if _, err := s.checkInQoder(ctx, cfg); err != nil && ctx.Err() == nil {
		log.Printf("[WARN] Qoder 签到失败 channel=%d: %s", cfg.ID, qoderCheckinFailure(err))
	}
}

/**
 * @brief 查询 CodeBuddy 当前签到资格，仅在明确可领取时提交签到；未开启或结果不明时留待下次定时检测再查。
 * @param ctx 任务上下文，取消时中止查询与领取。
 * @param cfg 渠道配置快照；仅个人版参与。
 * @param now 当前时间，按北京时间日期判断当日是否已确认签到。
 * @note 只有确认已签到或领取成功才写入 CheckinDay，不重复提交已完成的领取，也不把活动未开启当作已签到。
 */
func (s *Server) runScheduledCodeBuddyCheckin(ctx context.Context, cfg *model.Config, now time.Time) {
	identity := codeBuddyCheckinCredential(cfg)
	day := now.In(providerCheckinLocation).Format(time.DateOnly)
	if identity == nil || identity.CheckinDay >= day {
		return
	}
	status, cred, err := s.queryScheduledCodeBuddyStatus(ctx, cfg, day)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("[WARN] CodeBuddy 签到状态查询失败 channel=%d: %s", cfg.ID, codeBuddyFailure(err))
		}
		return
	}
	switch status.Status {
	case "already_checked":
		if err := s.markCodeBuddyCheckinDay(ctx, cfg.ID, cred, day); err != nil && ctx.Err() == nil {
			log.Printf("[WARN] CodeBuddy 签到日期保存失败 channel=%d: %v", cfg.ID, err)
		}
	case "available":
		_, checkinErr := s.checkInCodeBuddy(ctx, cfg, day)
		if checkinErr != nil && ctx.Err() == nil {
			log.Printf("[WARN] CodeBuddy 签到失败 channel=%d: %s", cfg.ID, codeBuddyFailure(checkinErr))
		}
	}
}

/**
 * @brief 带超时查询一次 CodeBuddy 签到资格，凭据被上游拒绝时强制刷新后重查一次。
 * @param ctx 父上下文。
 * @param cfg 渠道配置快照。
 * @param day 北京时间签到日，用于国际版待确认状态核对。
 * @return 只读签到状态。
 * @return 本次查询使用的凭据，获取失败时为 nil。
 * @return 凭据不可用或上游查询失败时返回错误。
 */
func (s *Server) queryScheduledCodeBuddyStatus(ctx context.Context, cfg *model.Config, day string) (codebuddyauth.CheckinResult, *codebuddyauth.Credential, error) {
	ctx, cancel := context.WithTimeout(ctx, codeBuddyCheckinTimeout)
	defer cancel()
	service := *s.codeBuddyService
	service.Client = s.getClientForChannel(cfg)
	cred, err := s.codeBuddyCredentials.credential(ctx, cfg, false, "")
	if err != nil {
		return codebuddyauth.CheckinResult{}, nil, err
	}
	status, err := codeBuddyCheckinStatus(ctx, &service, cred, day)
	var api *codebuddyauth.APIError
	if err != nil && errors.As(err, &api) && (api.Status == http.StatusUnauthorized || api.Code == 12153) {
		if refreshed, refreshErr := s.codeBuddyCredentials.credential(ctx, cfg, true, cred.AccessToken); refreshErr == nil {
			cred = refreshed
			status, err = codeBuddyCheckinStatus(ctx, &service, cred, day)
		}
	}
	return status, cred, err
}

/**
 * @brief 将已确认完成的当日签到状态原子写入渠道最新凭据。
 * @param ctx 写入上下文。
 * @param id 渠道 ID。
 * @param identity 查询或领取时使用的账号。
 * @param day 已确认的北京时间日期。
 * @return 账号已更换或签到记录保存失败时返回错误。
 * @note 基于最新凭据做 CAS，避免签到过程中令牌轮换导致误拒；账号已更换时放弃写入。
 */
func (s *Server) markCodeBuddyCheckinDay(ctx context.Context, id int64, identity *codebuddyauth.Credential, day string) error {
	_, err := s.updateCodeBuddySchedule(ctx, id, identity, func(latest *codebuddyauth.Credential) bool {
		if latest.CheckinDay >= day {
			return false
		}
		latest.CheckinDay = day
		return true
	})
	return err
}

/**
 * @brief 复用签到派发逻辑，以每批固定并发上限执行渠道任务。
 * @param ctx 本次操作的取消与截止时间上下文。
 * @param targets 本轮待处理的渠道快照列表，空列表直接返回。
 * @param run 执行单个渠道签到的回调，会被多个工作协程并发调用。
 * @note 每次调用独立创建最多四个 worker；取消后停止派发并等待已开始的工作结束，回调需响应上下文取消。
 */
func (s *Server) runChannelCheckinJobs(ctx context.Context, targets []*model.Config, run func(context.Context, *model.Config)) {
	if len(targets) == 0 || ctx.Err() != nil {
		return
	}
	jobs := make(chan *model.Config)
	workers := min(channelManagementScheduleWorkers, len(targets))
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for cfg := range jobs {
				if ctx.Err() == nil {
					run(ctx, cfg)
				}
			}
		}()
	}
	for _, cfg := range targets {
		select {
		case jobs <- cfg:
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			return
		}
	}
	close(jobs)
	wg.Wait()
}

/**
 * @brief 签到回执与独立查询的余额，后者失败不覆盖已确认的领取结果。
 */
type codeBuddyCheckinResult struct {
	codebuddyauth.CheckinResult
	Usage *oauthUsageSummary `json:"usage,omitempty"` ///< 成功刷新的余额快照。
}

/**
 * @brief 限制签到错误的公开内容，禁止回显上游消息和认证材料。
 * @param err 认证、计费或存储错误。
 * @return 可写入管理接口和审计日志的原因。
 */
func codeBuddyFailure(err error) string {
	var api *codebuddyauth.APIError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "CodeBuddy 请求超时"
	case errors.Is(err, codebuddyauth.ErrCannotRefresh):
		return "CodeBuddy 需要重新授权"
	case errors.As(err, &api):
		return fmt.Sprintf("CodeBuddy 请求被拒绝（HTTP %d，业务码 %d）", api.Status, api.Code)
	case errors.Is(err, errOAuthUsagePersistFailed):
		return "保存 CodeBuddy 签到状态失败，请刷新后重试"
	default:
		return "CodeBuddy 请求失败，请检查账号授权和上游连接"
	}
}

/**
 * @brief 手动与自动签到共用领取、余额刷新和审计路径。
 * @param ctx 控制上游请求和审计写入的上下文。
 * @param cfg 渠道快照。
 * @param day 发起签到时的北京时间日期。
 * @return 签到结果；凭据不可用时为 nil。
 * @return 认证失败、上游拒绝或记账失败时返回错误。
 * @note 只有明确的认证拒绝才刷新重试；结果不确定时只回查，不重复提交。
 */
func (s *Server) checkInCodeBuddy(ctx context.Context, cfg *model.Config, day string) (result *codeBuddyCheckinResult, err error) {
	if cfg == nil || !cfg.UsesCodeBuddyOAuth() {
		return nil, errOAuthUsageUnsupported
	}
	defer func() {
		if auditErr := s.addCodeBuddyCheckinAuditLog(ctx, cfg, result, err); auditErr != nil && ctx.Err() == nil {
			log.Printf("[WARN] CodeBuddy 签到审计日志写入失败（channel=%d）: %v", cfg.ID, auditErr)
		}
	}()
	operationCtx, cancel := context.WithTimeout(ctx, codeBuddyCheckinTimeout)
	defer cancel()
	cred, err := s.codeBuddyCredentials.credential(operationCtx, cfg, false, "")
	if err != nil {
		return nil, err
	}
	service := *s.codeBuddyService
	service.Client = s.getClientForChannel(cfg)
	claim, checkinErr := s.claimCodeBuddy(operationCtx, cfg, &service, cred)
	var api *codebuddyauth.APIError
	if claim.Status != "unknown" && errors.As(checkinErr, &api) && (api.Status == http.StatusUnauthorized || api.Code == 12153) {
		cred, err = s.codeBuddyCredentials.credential(operationCtx, cfg, true, cred.AccessToken)
		if err != nil {
			return nil, err
		}
		claim, checkinErr = s.claimCodeBuddy(operationCtx, cfg, &service, cred)
	}
	result = &codeBuddyCheckinResult{CheckinResult: claim}
	if cred.CheckinDay < day && (claim.Status == "success" || claim.Status == "already_checked") {
		if saveErr := s.markCodeBuddyCheckinDay(operationCtx, cfg.ID, cred, day); saveErr != nil {
			result.Message = "签到结果已确认，但未能保存当日签到状态"
		}
	}
	requestedAt := time.Now()
	summary, usageErr := requestCodeBuddyUsage(operationCtx, &service, cred)
	if usageErr == nil {
		result.Usage, usageErr = s.persistOAuthUsage(operationCtx, cfg, summary, requestedAt, time.Now())
	}
	if usageErr != nil {
		if result.Message != "" {
			result.Message += "；"
		}
		result.Message += "余额刷新失败：" + codeBuddyFailure(usageErr)
	}
	if result.Status == "unknown" {
		return result, nil
	}
	return result, checkinErr
}

/**
 * @brief 把 CodeBuddy 签到状态和积分归一为公共签到审计记录。
 * @param ctx 本次操作的取消与截止时间上下文。
 * @param cfg 本次操作使用的渠道配置及私有凭证快照。
 * @param result CodeBuddy 签到结果，可为 nil。
 * @param operationErr 业务操作错误；成功时为 nil。
 * @return 编码或写库失败返回错误，成功返回 nil。
 * @note 产生签到日志，不改变签到业务结果。
 */
func (s *Server) addCodeBuddyCheckinAuditLog(
	ctx context.Context,
	cfg *model.Config,
	result *codeBuddyCheckinResult,
	operationErr error,
) error {
	payload := channelCheckinAuditMessage{Profile: codebuddyauth.ChannelType}
	statusCode := http.StatusOK
	if result != nil {
		payload.Status, payload.Message = result.Status, result.Message
		payload.Reward, payload.Streak = result.Reward, result.Streak
		if result.Reward != nil {
			payload.Unit = "credits"
		}
		if result.Usage != nil && result.Usage.CodeBuddyCredits != nil {
			payload.Balance = &channelCheckinAuditBalance{
				Remaining: result.Usage.CodeBuddyCredits.Remain,
				Unit:      "credits",
			}
		}
	}
	if operationErr != nil {
		payload.Status = "failed"
		payload.Message = codeBuddyFailure(operationErr)
		statusCode = oauthUsageHTTPStatus(operationErr)
	}

	return s.writeChannelCheckinAuditLog(ctx, cfg, time.Now(), statusCode, payload)
}

/**
 * @brief Qoder 与 CodeBuddy 每日签到使用的北京时间。
 */
var providerCheckinLocation = time.FixedZone("UTC+8", 8*60*60)

/**
 * @brief 按管理账户的每日计划领取执行权并执行到期签到。
 * @param ctx 本次操作的取消与截止时间上下文。
 * @param now 用于判断业务日期与调度时点的绝对时间。
 * @return 扫描、领取执行权等失败返回错误；无到期任务或执行调度完成返回 nil。
 */
func (s *Server) runDueManagementCheckins(ctx context.Context, now time.Time) error {
	configs, err := s.store.ListConfigs(ctx)
	if err != nil {
		return err
	}
	return s.runManagementCheckins(ctx, configs, now)
}

/**
 * @brief 从渠道快照中领取当天到期的管理账户签到任务。
 * @param ctx 取消后停止派发并释放本轮未完成的领取记录。
 * @param configs 只读渠道快照，渠道启用状态不阻止管理账户签到。
 * @param now 调度时间，按服务器本地日期判定。
 * @return 领取失败或上下文取消时返回错误，否则返回 nil。
 */
func (s *Server) runManagementCheckins(ctx context.Context, configs []*model.Config, now time.Time) error {
	// 和 isManagementCheckinDue 用同一个日历：day 是 CAS claim 的幂等键，
	// 两处若按不同时区取日期，claim 的日子和判定的日子会错位。
	day := now.Format("2006-01-02")
	targets := make([]*model.Config, 0, len(configs))
	pending := make(map[int64]*model.Config)
	var pendingMu sync.Mutex
	var scanErr error
	for _, cfg := range configs {
		if ctx.Err() != nil {
			scanErr = ctx.Err()
			break
		}
		if !supportsChannelManagement(cfg) {
			continue
		}
		envelope, parseErr := model.ParseChannelManagementEnvelope(cfg.OAuthCredential)
		if parseErr != nil || !isManagementCheckinDue(envelope, now) {
			continue
		}
		claimed, claimErr := s.claimManagementCheckinDay(ctx, cfg, day, now)
		if claimErr != nil {
			if scanErr == nil {
				scanErr = claimErr
			}
			log.Printf("[WARN] 管理账户每日签到渠道 claim 失败（channel=%d）: %v", cfg.ID, claimErr)
			continue
		}
		if claimed != nil {
			targets = append(targets, claimed)
			pending[claimed.ID] = claimed
		}
	}
	s.runChannelCheckinJobs(ctx, targets, func(ctx context.Context, cfg *model.Config) {
		s.runManagementCheckinJob(ctx, cfg.ID)
		if ctx.Err() == nil {
			// 普通业务失败也算当天已经尝试，只有调度取消才恢复执行资格。
			pendingMu.Lock()
			delete(pending, cfg.ID)
			pendingMu.Unlock()
		}
	})
	if ctx.Err() != nil && len(pending) > 0 {
		// worker 已全部退出，清理只恢复调度字段；下轮签到会先回读上游状态。
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		for _, claimed := range pending {
			if err := s.releaseManagementCheckinDay(cleanupCtx, claimed, day); err != nil {
				log.Printf("[WARN] 取消后恢复管理账户签到资格失败 channel=%d: %v", claimed.ID, err)
				scanErr = errors.Join(scanErr, err)
			}
		}
	}
	return errors.Join(scanErr, ctx.Err())
}

/**
 * @brief 通过 CAS 领取当天执行权并保留实际获胜快照，供取消时恢复。
 * @param ctx 领取执行权的上下文。
 * @param cfg 扫描得到的渠道快照，可为 nil。
 * @param day 与到期判定使用同一时区的业务日期。
 * @param now 本轮到期判定时间。
 * @return 成功 claim 前的渠道快照；不满足条件或并发领取失败时为 nil。
 * @return 编码、读写存储或上下文错误；未领取且没有存储错误时为 nil。
 * @note 最多两次 CAS，成功后持久化 LastScheduledDay，不修改传入快照。
 */
func (s *Server) claimManagementCheckinDay(
	ctx context.Context,
	cfg *model.Config,
	day string,
	now time.Time,
) (*model.Config, error) {
	if cfg == nil {
		return nil, nil
	}
	current := cfg
	// A failed CAS is re-read and re-evaluated. Two attempts are enough to
	// observe the winner of a concurrent claim while avoiding a retry loop on a
	// permanently failing store.
	for attempt := range 2 {
		envelope, err := model.ParseChannelManagementEnvelope(current.OAuthCredential)
		if err != nil || !supportsChannelManagement(current) || !isManagementCheckinDue(envelope, now) {
			return nil, nil
		}
		next := *envelope
		next.State.LastScheduledDay = day
		nextRaw, err := next.Marshal()
		if err != nil {
			return nil, err
		}
		updated, err := s.store.CompareAndSwapChannelManagement(ctx, current.ID, current.OAuthCredential, nextRaw)
		if err != nil {
			return nil, err
		}
		if updated {
			return current, nil
		}
		if attempt == 1 {
			return nil, nil
		}
		current, err = s.store.GetConfig(ctx, current.ID)
		if err != nil {
			return nil, err
		}
	}
	return nil, nil
}

/**
 * @brief 恢复被取消的当日调度资格，保留并发更新的管理账户状态。
 * @param ctx 独立且有截止时间的取消收尾上下文。
 * @param claimed 实际成功 claim 前的渠道快照。
 * @param day 本轮持久化的调度日期。
 * @return 读取、解析、编码、写库或三次 CAS 冲突耗尽时返回错误；恢复成功或身份、日期已变化时为 nil。
 * @note 仅恢复 LastScheduledDay；调用前必须等待本轮 worker 全部结束。
 */
func (s *Server) releaseManagementCheckinDay(ctx context.Context, claimed *model.Config, day string) error {
	source, err := model.ParseChannelManagementEnvelope(claimed.OAuthCredential)
	if err != nil {
		return err
	}
	for range 3 {
		current, err := s.store.GetConfig(ctx, claimed.ID)
		if err != nil {
			return err
		}
		if current == nil || !supportsChannelManagement(current) {
			return nil
		}
		envelope, err := model.ParseChannelManagementEnvelope(current.OAuthCredential)
		if err != nil {
			return err
		}
		if !sameChannelManagementIdentity(source, envelope) || envelope.State.LastScheduledDay != day {
			return nil
		}
		envelope.State.LastScheduledDay = source.State.LastScheduledDay
		next, err := envelope.Marshal()
		if err != nil {
			return err
		}
		updated, err := s.store.CompareAndSwapChannelManagement(ctx, current.ID, current.OAuthCredential, next)
		if err != nil || updated {
			return err
		}
	}
	return errors.New("management check-in claim release CAS contention")
}

func (s *Server) runManagementCheckinJob(ctx context.Context, channelID int64) {
	cfg, err := s.store.GetConfig(ctx, channelID)
	if err != nil {
		if ctx.Err() == nil {
			s.writeManagementCheckinAudit(ctx, &model.Config{ID: channelID}, nil, err)
		}
		return
	}
	if cfg == nil {
		return
	}
	envelope, parseErr := model.ParseChannelManagementEnvelope(cfg.OAuthCredential)
	if parseErr != nil {
		s.writeManagementCheckinAudit(ctx, cfg, nil, parseErr)
		return
	}
	if !supportsChannelManagement(cfg) ||
		(envelope.Profile != model.ChannelManagementProfileNewAPI && envelope.Profile != model.ChannelManagementProfileSub2APIPro) ||
		!envelope.Settings.DailyCheckinEnabled {
		s.writeManagementCheckinAudit(ctx, cfg, &channelCheckinResult{Status: newAPICheckinSkippedDisabled}, nil)
		return
	}
	result, checkinErr := s.channelManagement.CheckIn(ctx, channelID)
	if ctx.Err() != nil {
		return
	}
	s.writeManagementCheckinAudit(ctx, cfg, result, checkinErr)
}

func (s *Server) writeManagementCheckinAudit(ctx context.Context, cfg *model.Config, result *channelCheckinResult, err error) {
	auditCtx := ctx
	if auditCtx == nil || auditCtx.Err() != nil {
		auditCtx = context.Background()
	}
	if auditErr := s.addChannelCheckinAuditLog(auditCtx, cfg, result, err); auditErr != nil {
		log.Printf("[WARN] 管理账户每日签到审计日志写入失败（channel=%d）: %v", cfg.ID, auditErr)
	}
}

// isManagementCheckinDue interprets the configured HH:MM in the server's local
// calendar and intentionally ignores manual check-in state.
//
// 时区取自 now 自身而不是包级 time.Local：调用方传的 now 来自 ticker（即
// time.Now()），两者在生产中是同一个 Location。读全局会让这个本可以是纯函数的
// 判定挂上进程级依赖，测试为了控制时区只能去写 time.Local，那是真实的数据竞争
// ——同包里任何并行测试的 time.Now() 都在读它。
func isManagementCheckinDue(envelope *model.ChannelManagementEnvelope, now time.Time) bool {
	if envelope == nil || !envelope.Settings.DailyCheckinEnabled ||
		(envelope.Profile != model.ChannelManagementProfileNewAPI && envelope.Profile != model.ChannelManagementProfileSub2APIPro) {
		return false
	}
	location := now.Location()
	if envelope.State.LastScheduledDay == now.Format("2006-01-02") {
		return false
	}
	scheduledClock, err := time.ParseInLocation("15:04", envelope.Settings.DailyCheckinTime, location)
	if err != nil {
		return false
	}
	scheduled := time.Date(
		now.Year(), now.Month(), now.Day(),
		scheduledClock.Hour(), scheduledClock.Minute(), 0, 0, location,
	)
	return !now.Before(scheduled)
}
