package app

import (
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"time"

	"ccLoad/internal/config"
	"ccLoad/internal/model"
	"ccLoad/internal/protocol"
	"ccLoad/internal/testutil"
)

func configuredChannelTestContent(configService *ConfigService) string {
	configured := configService.GetString("channel_test_content", config.DefaultChannelTestContent)
	for content := range strings.SplitSeq(configured, "|") {
		if content = strings.TrimSpace(content); content != "" {
			return content
		}
	}
	return config.DefaultChannelTestContent
}

func (s *Server) startScheduledChannelCheckLoop() {
	log.Print("[INFO] 渠道每日定时检测已启用（服务端本地时间）")
	s.wg.Go(func() {
		// Always wait for a future minute; startup never replays missed checks.
		timer := time.NewTimer(time.Until(time.Now().Truncate(time.Minute).Add(time.Minute)))
		defer timer.Stop()
		for {
			select {
			case <-s.shutdownCh:
				return
			case <-timer.C:
				s.triggerScheduledChannelChecks(time.Now())
				timer.Reset(time.Until(time.Now().Truncate(time.Minute).Add(time.Minute)))
			}
		}
	})
}

func (s *Server) triggerScheduledChannelChecks(now time.Time) {
	s.wg.Go(func() {
		if err := s.runScheduledChannelChecks(s.baseCtx, now); err != nil && !isExpectedScheduledCheckStop(err) {
			log.Printf("[WARN] 渠道每日定时检测执行失败: %v", err)
		}
	})
}
func isExpectedScheduledCheckStop(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

/**
 * @brief 按地址复检时间和模型检测计划分别调度当前分钟的任务。
 * @param ctx 取消时终止扫描和已发起的检测。
 * @param now 当前调度时间。
 * @return 扫描配置或读取密钥失败时返回存储错误，扫描超时或取消时返回上下文错误，成功返回 nil。
 * @note 并发执行检测，返回前等待本轮任务结束。
 */
func (s *Server) runScheduledChannelChecks(ctx context.Context, now time.Time) error {
	// Scanning must finish within this minute; delayed scans must not replay a slot.
	scanCtx, cancel := context.WithDeadline(ctx, now.Truncate(time.Minute).Add(time.Minute))
	defer cancel()
	configs, err := s.store.ListConfigs(scanCtx)
	if err != nil {
		return err
	}
	var running sync.WaitGroup
	defer running.Wait()
	due := configs[:0]
	for _, cfg := range configs {
		if !cfg.UpdatedAt.Before(now.Truncate(time.Minute)) || !cfg.Enabled || !cfg.IsAvailableAt(now) {
			continue
		}
		view := s.channelReachability(cfg)
		probeDue := view == nil || (len(view.URLs) > 0 && !now.Before(view.nextCheck))
		if cfg.ReachabilityEnabled && cfg.GetAuthType() == model.AuthTypeAPIKey && probeDue {
			running.Go(func() { s.checkChannelReachability(ctx, cfg, now, false) })
		}
		if !cfg.IsSystemOne() && cfg.ScheduledCheckDueAt(now) && !view.cooldownUntil().After(now) {
			due = append(due, cfg)
		}
	}
	if len(due) == 0 {
		return nil
	}
	apiKeysByChannel, err := s.store.GetAllAPIKeys(scanCtx)
	if err != nil {
		return err
	}

	content := configuredChannelTestContent(s.configService)
	for _, cfg := range due {
		if scanCtx.Err() != nil {
			return scanCtx.Err()
		}
		if _, loaded := s.scheduledChannelChecksRunning.LoadOrStore(cfg.ID, struct{}{}); loaded {
			continue
		}
		running.Go(func() {
			defer s.scheduledChannelChecksRunning.Delete(cfg.ID)
			s.runScheduledChannelCheck(ctx, cfg, apiKeysByChannel[cfg.ID], content)
		})
	}

	return nil
}

/**
 * @brief 执行一个已到期的渠道检测并记录结果；Accio 账号额度窗口生效期间跳过。
 * @param ctx 控制本次检测生命周期的上下文。
 * @param cfg 扫描计划时的渠道配置快照。
 * @param apiKeys 普通渠道可用于检测的凭据；OAuth 渠道独立加载凭据。
 * @param content 发送给上游模型的检测内容。
 */
func (s *Server) runScheduledChannelCheck(ctx context.Context, cfg *model.Config, apiKeys []*model.APIKey, content string) {
	if cfg.UsesAccioOAuth() {
		cooldowns, err := s.getAllModelCooldowns(ctx)
		if err != nil {
			if isExpectedScheduledCheckStop(err) {
				return
			}
			log.Printf("[WARN] [channel-check] 渠道 #%d %s 读取 Accio 账号额度窗口失败: %v", cfg.ID, cfg.Name, err)
		} else if accioQuotaWindowUntil(cfg, cooldowns[cfg.ID]).After(time.Now()) {
			return
		}
	}
	modelName, skipReason := selectScheduledCheckModel(cfg)
	if skipReason != "" {
		log.Printf("[WARN] [channel-check] 跳过渠道 #%d %s：%s", cfg.ID, cfg.Name, skipReason)
		s.persistDetectionLog(ctx, detectionSkipLog(cfg, model.LogSourceScheduledCheck, modelName, skipReason))
		return
	}
	if len(s.enumerateModelRows(cfg, modelName)) == 0 {
		return
	}
	var rowAvailable func(modelRoutingSelection) bool
	if !cfg.UsesOAuth() {
		protocols := scheduledCheckUpstreamProtocols(cfg)
		now := time.Now()
		rowAvailable = func(selected modelRoutingSelection) bool {
			for _, key := range apiKeys {
				if key != nil && !key.Disabled && !key.IsCoolingDown(now) &&
					s.keyModelScopeAllowsRow(cfg, key, selected, protocols) {
					return true
				}
			}
			return false
		}
	}
	selectedCfg, selectErr := s.selectChannelTestModelWithAvailability(cfg, &testutil.TestChannelRequest{Model: modelName}, true, rowAvailable)
	if selectErr != nil {
		log.Printf("[WARN] [channel-check] 跳过渠道 #%d %s：%v", cfg.ID, cfg.Name, selectErr)
		if !isExpectedScheduledCheckStop(selectErr) {
			s.persistDetectionLog(ctx, detectionSkipLog(cfg, model.LogSourceScheduledCheck, modelName, selectErr.Error()))
		}
		return
	}

	runtimeCfg, keySelection, err := s.prepareScheduledChannelCheckAuth(ctx, selectedCfg, apiKeys, modelName)
	if err != nil {
		log.Printf("[WARN] [channel-check] 跳过渠道 #%d %s：%v", cfg.ID, cfg.Name, err)
		if !isExpectedScheduledCheckStop(err) {
			s.persistDetectionLog(ctx, detectionSkipLog(cfg, model.LogSourceScheduledCheck, modelName, err.Error()))
		}
		return
	}

	req := &testutil.TestChannelRequest{
		Model:          modelName,
		ClientProtocol: string(protocol.OpenAI),
		UseURLProtocol: true,
		Content:        content,
		Stream:         false,
	}
	logModel, logThinking := channelTestLogIdentity(req.Model, req.ThinkingEffort)
	ctx, trafficDone := s.meterDetection(ctx, runtimeCfg, req.ClientProtocol, model.LogSourceScheduledCheck, logModel)
	defer trafficDone()
	result := s.executeChannelTestWithCooldown(ctx, runtimeCfg, keySelection.keyIndex, keySelection.requestCredential, req, keySelection.updatePersistedCooldown)
	s.persistDetectionLog(ctx, detectionLogFromResult(cfg, model.LogSourceScheduledCheck, logModel, channelTestActualModel(result, req.Model), keySelection, "", logThinking, result))
	logScheduledChannelCheckResult(cfg, keySelection.keyIndex, req.Model, result)
}

func (s *Server) prepareScheduledChannelCheckAuth(ctx context.Context, cfg *model.Config, apiKeys []*model.APIKey, modelName string) (*model.Config, channelTestKeySelection, error) {
	if runtimeCfg, selection, handled, err := s.prepareOAuthChannelTestAuth(ctx, cfg, oauthCredentialRefreshIfNeeded); handled {
		return runtimeCfg, selection, err
	}

	selected, _ := s.firstModelRow(cfg, modelName)
	protocols := scheduledCheckUpstreamProtocols(cfg)
	compatible := make([]*model.APIKey, 0, len(apiKeys))
	for _, key := range apiKeys {
		if key != nil && !key.Disabled && s.keyModelScopeAllowsRow(cfg, key, selected, protocols) {
			compatible = append(compatible, key)
		}
	}
	if len(compatible) == 0 {
		return nil, channelTestKeySelection{}, errors.New("该模型未配置可用 Key")
	}

	// Scheduled checks skip cooled keys; manual tests may probe them via fallback.
	selector := s.keySelector
	if selector == nil {
		selector = NewKeySelector()
	}
	keyIndex, apiKey, err := selector.SelectAvailableKey(cfg.ID, compatible, nil)
	return cfg, channelTestKeySelection{
		keyIndex:                keyIndex,
		apiKey:                  apiKey,
		requestCredential:       apiKey,
		updatePersistedCooldown: true,
		costMultiplier:          apiKeyCostMultiplierAt(cfg, compatible, keyIndex),
	}, err
}

func scheduledCheckUpstreamProtocols(cfg *model.Config) []protocol.Protocol {
	if cfg == nil {
		return nil
	}
	seen := make(map[protocol.Protocol]struct{})
	protocols := make([]protocol.Protocol, 0, len(automaticFallbackProtocolOrder))
	appendProtocol := func(candidate protocol.Protocol) {
		if !protocol.IsValid(candidate) {
			return
		}
		if _, exists := seen[candidate]; exists {
			return
		}
		seen[candidate] = struct{}{}
		protocols = append(protocols, candidate)
	}
	for _, url := range cfg.URLs {
		if len(url.Protocols) == 0 {
			for _, candidate := range automaticFallbackProtocolOrder {
				appendProtocol(candidate)
			}
			continue
		}
		for _, declared := range url.Protocols {
			appendProtocol(protocol.Protocol(declared))
		}
	}
	return protocols
}

func logScheduledChannelCheckResult(cfg *model.Config, keyIndex int, modelName string, result map[string]any) {
	if cfg == nil {
		return
	}

	if success, _ := result["success"].(bool); success {
		log.Printf("[INFO] [channel-check] 渠道 #%d %s 检测成功 model=%s key_index=%d", cfg.ID, cfg.Name, modelName, keyIndex)
		return
	}

	msg, _ := result["error"].(string)
	if strings.TrimSpace(msg) == "" {
		msg = "unknown error"
	}
	log.Printf("[WARN] [channel-check] 渠道 #%d %s 检测失败 model=%s key_index=%d error=%s", cfg.ID, cfg.Name, modelName, keyIndex, msg)
}
