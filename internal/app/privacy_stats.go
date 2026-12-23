package app

import (
	"log"
	"sync/atomic"
)

// privacyStats accumulates redaction activity since process start. It holds
// counts only: no original values, placeholders or scope identities.
type privacyStats struct {
	maskedRequests, maskedSecret, maskedPersonal, maskedWord, maskedCustom atomic.Uint64
	restored, unrestored, blocked                                          atomic.Uint64
	unrecognizedMarkerResponses                                            atomic.Uint64 ///< 含来源不明标记的 HTTP 响应或 WS 轮次。
	scanned, maskNanos                                                     atomic.Uint64
}

/**
 * @brief 汇总本次 HTTP 请求或 WS 轮次的脱敏和还原结果。
 * @param output 本次请求的输出观测器。
 * @param requestID 仅用于关联还原失败和未识别标记的诊断。
 * @note 每个请求或轮次结束时调用一次。
 */
func (p *privacyStats) finish(output *privacyResponseWriter, requestID int64) {
	count := output.observer.UnrestoredTokens()
	p.restored.Add(output.observer.RestoredTokens())
	p.unrestored.Add(count)
	if output.observer.HasUnrecognizedMarkers() {
		p.unrecognizedMarkerResponses.Add(1)
		// 多为正文提及标记前缀，不告警；区分形式以便排查映射失效或模型抄错。
		log.Printf("[INFO] privacy response has unrecognized markers request_id=%d unknown_placeholder=%t incomplete_prefix=%t",
			requestID, output.observer.HasUnknownPlaceholders(), output.observer.HasIncompletePrefixes())
	}
	if d := output.session.MaskDuration(); d > 0 {
		p.scanned.Add(1)
		p.maskNanos.Add(uint64(d))
	}
	if sent := output.session.SentCounts(); sent.Total() > 0 {
		p.maskedRequests.Add(1)
		p.maskedSecret.Add(uint64(sent.Secret))
		p.maskedPersonal.Add(uint64(sent.Personal))
		p.maskedWord.Add(uint64(sent.Word))
		p.maskedCustom.Add(uint64(sent.Custom))
	}
	// Request diagnostics intentionally exclude token text, original values and scope.
	if count > 0 {
		log.Printf("[WARN] privacy response has unrestored placeholders request_id=%d count=%d", requestID, count)
	}
}

type privacyRuntimeMetrics struct {
	Enabled                     bool   `json:"enabled"`
	MaskedRequests              uint64 `json:"masked_requests"`
	MaskedSecret                uint64 `json:"masked_secret"`
	MaskedPersonal              uint64 `json:"masked_personal"`
	MaskedWord                  uint64 `json:"masked_word"`
	MaskedCustom                uint64 `json:"masked_custom"`
	RestoredPlaceholders        uint64 `json:"restored_placeholders"`
	UnrestoredPlaceholders      uint64 `json:"unrestored_placeholders"`
	UnrecognizedMarkerResponses uint64 `json:"unrecognized_marker_responses"` ///< 每次响应最多计一次。
	BlockedRequests             uint64 `json:"blocked_requests"`
	// MaskAvgNs is the mean masking time per scanned HTTP request or WS turn,
	// summed over its attempts and including turns with nothing replaced.
	MaskAvgNs uint64 `json:"mask_avg_ns"`
	// The dictionary excludes one-off engines used by requests without identity.
	DictionaryScopes  int `json:"dictionary_scopes"`
	DictionaryEntries int `json:"dictionary_entries"`
	DictionaryBytes   int `json:"dictionary_bytes"`
}

/**
 * @brief 读取当前进程的隐私统计与字典占用。
 * @return 管理端运行状态中的隐私指标。
 */
func (s *Server) privacyRuntimeMetrics() privacyRuntimeMetrics {
	scopes, entries, size := s.privacyEngine.Stats()
	p := &s.privacyStats
	var maskAvg uint64
	if scanned := p.scanned.Load(); scanned > 0 {
		maskAvg = p.maskNanos.Load() / scanned
	}
	return privacyRuntimeMetrics{
		Enabled:                     s.privacyPolicy.Load().Enabled(),
		MaskedRequests:              p.maskedRequests.Load(),
		MaskedSecret:                p.maskedSecret.Load(),
		MaskedPersonal:              p.maskedPersonal.Load(),
		MaskedWord:                  p.maskedWord.Load(),
		MaskedCustom:                p.maskedCustom.Load(),
		RestoredPlaceholders:        p.restored.Load(),
		UnrestoredPlaceholders:      p.unrestored.Load(),
		UnrecognizedMarkerResponses: p.unrecognizedMarkerResponses.Load(),
		BlockedRequests:             p.blocked.Load(),
		MaskAvgNs:                   maskAvg,
		DictionaryScopes:            scopes,
		DictionaryEntries:           entries,
		DictionaryBytes:             size,
	}
}
