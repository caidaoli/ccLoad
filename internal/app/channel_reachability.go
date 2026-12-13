package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"syscall"
	"time"

	"ccLoad/internal/model"

	"github.com/gin-gonic/gin"
)

/**
 * @brief 当前渠道启用地址的一轮探活结果，发布后只读。
 */
type channelReachabilityView struct {
	URLs      []urlReachability    `json:"urls"` ///< 按配置顺序排列，不含手动停用的地址。
	proxy     string               ///< 区分不同出口的探活结果。
	nextCheck time.Time            ///< 最早需要复检的地址的计划时间。
	cooled    map[string]time.Time ///< 各地址的探活冷却截止时间。
	interval  int                  ///< 上次调度的间隔分钟数。
}

/**
 * @brief 单个地址的最近检测结果，网络错误不包含凭据和查询串。
 */
type urlReachability struct {
	URL                 string     `json:"url"`                         ///< 实际探测的无凭据地址。
	Status              string     `json:"status"`                      ///< reachable、service_error 或 unavailable。
	LatencyMS           int64      `json:"latency_ms"`                  ///< 从发出请求到收到响应头或失败的毫秒数。
	CheckedAt           time.Time  `json:"checked_at"`                  ///< 本次检测时间。
	ConsecutiveFailures int        `json:"consecutive_failures"`        ///< 网络和服务异常合计的连续失败次数。
	UnavailableSince    *time.Time `json:"unavailable_since,omitempty"` ///< 本轮连续失败的起始时间。
	Error               string     `json:"error,omitempty"`             ///< 安全的错误分类或 HTTP 状态。
	runtimeURL          string     ///< 选路使用的完整地址。
	probeStart          time.Time  ///< 本次探活的调度时间，快速复检保留秒级精度。
}

/**
 * @brief 前两次失败后各隔十秒确认，冷却后延长复检间隔，恢复后回到渠道配置。
 * @param interval 正常检测间隔，单位为分钟。
 * @return 该地址下次检测时间。
 */
func (u urlReachability) nextCheck(interval int) time.Time {
	switch u.ConsecutiveFailures {
	case 0:
	case 1, 2:
		return u.probeStart.Add(10 * time.Second)
	case 3:
		interval = 5
	case 4:
		interval = 10
	case 5:
		interval = 20
	default:
		interval = 30
	}
	return u.probeStart.Truncate(time.Minute).Add(time.Duration(interval) * time.Minute)
}

/**
 * @brief 将地址结果计入渠道快照，冷却覆盖复检所在分钟。
 * @param result 新结果或尚未到期的上轮结果。
 * @note 仅在快照发布前调用。
 */
func (v *channelReachabilityView) add(result urlReachability) {
	next := result.nextCheck(v.interval)
	if len(v.URLs) == 0 || next.Before(v.nextCheck) {
		v.nextCheck = next
	}
	if result.ConsecutiveFailures >= 3 {
		if v.cooled == nil {
			v.cooled = make(map[string]time.Time)
		}
		v.cooled[result.runtimeURL] = next.Add(time.Minute)
	}
	v.URLs = append(v.URLs, result)
}

/**
 * @brief 手动检测普通 API Key 渠道的启用地址。
 * @param c 带渠道 ID 的管理员请求。
 * @note 与定时任务共享每渠道互斥和检测结果，不写推理日志。
 */
func (s *Server) HandleChannelReachability(c *gin.Context) {
	id, err := ParseInt64Param(c, "id")
	if err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "invalid channel id")
		return
	}
	ctx := c.Request.Context()
	cfg, err := s.store.GetConfig(ctx, id)
	if errors.Is(err, model.ErrChannelNotFound) {
		RespondErrorMsg(c, http.StatusNotFound, "channel not found")
		return
	}
	if err != nil {
		RespondError(c, http.StatusInternalServerError, err)
		return
	}
	if !cfg.ReachabilityEnabled || cfg.GetAuthType() != model.AuthTypeAPIKey {
		RespondErrorMsg(c, http.StatusBadRequest, "reachability checks are disabled")
		return
	}
	view := s.checkChannelReachability(ctx, cfg, time.Now(), true)
	if view == nil {
		RespondErrorMsg(c, http.StatusConflict, "reachability check already running or canceled")
		return
	}
	RespondJSON(c, http.StatusOK, view)
}

/**
 * @brief 读取与当前地址和出口匹配的只读探活结果。
 * @param cfg 渠道配置快照。
 * @return 未开启、尚未探测或配置已变化时返回 nil。
 */
func (s *Server) channelReachability(cfg *model.Config) *channelReachabilityView {
	if !cfg.ReachabilityEnabled {
		return nil
	}
	return s.urlSelector.reachabilityFor(cfg)
}

/**
 * @brief 校验检测期间发生的地址、代理或启停变更。
 * @param cfg 当前渠道。
 * @return 匹配启用地址集合的只读快照，无匹配返回 nil。
 * @note 读锁保护快照和手动禁用状态。
 */
func (s *URLSelector) reachabilityFor(cfg *model.Config) *channelReachabilityView {
	s.mu.RLock()
	defer s.mu.RUnlock()
	view := s.reachability[cfg.ID]
	if view == nil || view.proxy != cfg.ProxyURL {
		return nil
	}
	i := 0
	complete := true
	for _, entry := range cfg.URLs {
		raw := entry.RuntimeURL()
		if s.disabled[urlKey{cfg.ID, raw}] {
			continue
		}
		if i >= len(view.URLs) || view.URLs[i].runtimeURL != raw {
			complete = false
			break
		}
		i++
	}
	if complete && i == len(view.URLs) && cfg.ReachabilityIntervalMinutes == view.interval {
		return view
	}
	// Alpha Search 等请求只保留协议兼容地址。只投影仍在候选集内的探活结果。
	current := &channelReachabilityView{proxy: view.proxy, interval: cfg.ReachabilityIntervalMinutes}
	for _, entry := range cfg.URLs {
		raw := entry.RuntimeURL()
		if s.disabled[urlKey{cfg.ID, raw}] {
			continue
		}
		found := false
		for _, result := range view.URLs {
			if result.runtimeURL == raw {
				current.add(result)
				found = true
				break
			}
		}
		if !found {
			return nil
		}
	}
	return current
}

/**
 * @brief 全部启用地址均连续失败时，取最早到期的探活冷却。
 * @return 无检测结果或仍有可用地址时返回零时间。
 */
func (v *channelReachabilityView) cooldownUntil() time.Time {
	if v == nil || len(v.URLs) == 0 || len(v.cooled) != len(v.URLs) {
		return time.Time{}
	}
	return v.nextCheck.Add(time.Minute)
}

/**
 * @brief 对到期接口执行无认证 HEAD，整轮完成后发布。
 * @param ctx 调用方取消时丢弃本轮结果。
 * @param cfg 普通 API Key 渠道。
 * @param now 本轮定时调度或手动检查的时间。
 * @param manual 手动检测时立即检查全部启用地址。
 * @return 只读结果，同渠道已有检测或调用方取消时为 nil。
 * @note 不复用推理请求的凭据、请求规则或 Cookie。每个地址最多等待五秒，避免无响应站点阻塞后续检测。
 */
func (s *Server) checkChannelReachability(ctx context.Context, cfg *model.Config, now time.Time, manual bool) *channelReachabilityView {
	selector := s.urlSelector
	if _, busy := selector.probing.LoadOrStore(cfg.ID, struct{}{}); busy {
		return nil
	}
	var retry *channelReachabilityView
	defer func() {
		selector.probing.Delete(cfg.ID)
		if retry != nil {
			s.scheduleReachabilityRetry(cfg.ID, retry)
		}
	}()
	client := &http.Client{Transport: s.getClientForChannel(cfg).Transport, Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	selector.mu.RLock()
	previous := selector.reachability[cfg.ID]
	selector.mu.RUnlock()
	lastByURL := make(map[string]urlReachability, len(cfg.URLs))
	if previous != nil && previous.proxy == cfg.ProxyURL {
		for _, last := range previous.URLs {
			lastByURL[last.runtimeURL] = last
		}
	}
	view := &channelReachabilityView{URLs: make([]urlReachability, 0, len(cfg.URLs)), proxy: cfg.ProxyURL, interval: cfg.ReachabilityIntervalMinutes}
	for _, entry := range cfg.URLs {
		raw := entry.RuntimeURL()
		if selector.IsDisabled(cfg.ID, raw) {
			continue
		}
		last, exists := lastByURL[raw]
		if !manual && exists && now.Before(last.nextCheck(view.interval)) {
			view.add(last)
			continue
		}
		result := probeChannelURL(ctx, client, entry.URL)
		if ctx.Err() != nil {
			return nil
		}
		result.runtimeURL = raw
		result.probeStart = now
		if result.Status != "reachable" {
			result.ConsecutiveFailures = last.ConsecutiveFailures + 1
			result.UnavailableSince = last.UnavailableSince
			if result.UnavailableSince == nil {
				result.UnavailableSince = &result.CheckedAt
			}
		}
		view.add(result)
	}
	selector.mu.Lock()
	selector.reachability[cfg.ID] = view
	selector.mu.Unlock()
	for _, result := range view.URLs {
		if result.ConsecutiveFailures == 1 || result.ConsecutiveFailures == 2 {
			retry = view
			break
		}
	}
	return view
}

/**
 * @brief 在分钟调度之间复检失败地址，手动复查或新一轮检测后旧计时器自动失效。
 * @param id 渠道 ID。
 * @param view 本次发布的只读快照。
 * @note 每轮最多启动一个等待任务，服务关闭时取消，到期后重新读取渠道以尊重启停和地址变更。
 */
func (s *Server) scheduleReachabilityRetry(id int64, view *channelReachabilityView) {
	s.wg.Go(func() {
		timer := time.NewTimer(time.Until(view.nextCheck))
		defer timer.Stop()
		select {
		case <-s.baseCtx.Done():
			return
		case <-timer.C:
		}
		s.urlSelector.mu.RLock()
		current := s.urlSelector.reachability[id]
		s.urlSelector.mu.RUnlock()
		if current != view {
			return
		}
		cfg, err := s.store.GetConfig(s.baseCtx, id)
		if err != nil || !cfg.Enabled || !cfg.ReachabilityEnabled || cfg.GetAuthType() != model.AuthTypeAPIKey || !cfg.IsAvailableAt(time.Now()) {
			return
		}
		s.checkChannelReachability(s.baseCtx, cfg, time.Now(), false)
	})
}

/**
 * @brief 区分网络和服务异常，501 可能仅表示未实现 HEAD，按可达处理。
 * @param ctx 控制本次请求生命周期。
 * @param client 使用渠道代理且不跟随跳转的客户端。
 * @param raw 渠道保存的 API URL。
 * @return 单次探测结果，不回显 URL 中的认证信息和查询参数。
 */
func probeChannelURL(ctx context.Context, client *http.Client, raw string) urlReachability {
	result := urlReachability{CheckedAt: time.Now(), Status: "unavailable"}
	target, err := url.Parse(raw)
	if err != nil {
		result.Error = "Invalid URL"
		return result
	}
	target.User = nil
	target.RawQuery = ""
	target.ForceQuery = false
	target.Fragment = ""
	result.URL = target.String()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, result.URL, nil)
	if err != nil {
		result.Error = "Invalid URL"
		return result
	}
	resp, err := client.Do(req)
	result.LatencyMS = time.Since(result.CheckedAt).Milliseconds()
	if err != nil {
		var networkErr net.Error
		var dnsErr *net.DNSError
		switch {
		case errors.As(err, &networkErr) && networkErr.Timeout():
			result.Error = "Timeout"
		case errors.As(err, &dnsErr):
			result.Error = "DNS lookup failed"
		case errors.Is(err, syscall.ECONNREFUSED):
			result.Error = "Connection refused"
		default:
			result.Error = "Connection failed"
		}
		return result
	}
	_ = resp.Body.Close()
	result.Status = "reachable"
	if resp.StatusCode >= 500 && resp.StatusCode < 600 && resp.StatusCode != http.StatusNotImplemented {
		result.Status = "service_error"
		result.Error = fmt.Sprintf("%d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	return result
}
