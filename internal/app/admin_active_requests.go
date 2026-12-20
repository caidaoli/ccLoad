package app

import (
	"net/http"
	"runtime"
	"strconv"
	"time"

	"ccLoad/internal/model"
	"ccLoad/internal/storage"

	"github.com/gin-gonic/gin"
)

type activeRequestsResponse struct {
	Success bool             `json:"success"`
	Data    []*ActiveRequest `json:"data"`
	Error   string           `json:"error"`
	Count   int              `json:"count"`
}

type processRuntimeMetrics struct {
	UptimeSeconds         int64   `json:"uptime_seconds"`
	ConcurrencySlotsInUse int     `json:"concurrency_slots_in_use"`
	MaxConcurrency        int     `json:"max_concurrency"`
	Goroutines            int     `json:"goroutines"`
	CPUUsagePercent       float64 `json:"cpu_usage_percent"`
	CPUUserSeconds        float64 `json:"cpu_user_seconds"`
	CPUSystemSeconds      float64 `json:"cpu_system_seconds"`
	RSSBytes              uint64  `json:"rss_bytes"`
	MaxRSSBytes           uint64  `json:"max_rss_bytes"`
	HeapAllocBytes        uint64  `json:"heap_alloc_bytes"`
	HeapSysBytes          uint64  `json:"heap_sys_bytes"`
	GCCount               uint32  `json:"gc_count"`
	GCPauseTotalNs        uint64  `json:"gc_pause_total_ns"`
	GCCPUPercent          float64 `json:"gc_cpu_percent"`
	SSEFramingRepairs     uint64  `json:"sse_framing_repairs"`
}

func (s *Server) processRuntimeMetrics(now time.Time) processRuntimeMetrics {
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)

	uptime := time.Duration(0)
	if !s.startedAt.IsZero() && now.After(s.startedAt) {
		uptime = now.Sub(s.startedAt)
	}
	metrics := processRuntimeMetrics{
		UptimeSeconds:         int64(uptime.Seconds()),
		ConcurrencySlotsInUse: s.activeRequestCount(),
		MaxConcurrency:        s.maxConcurrency,
		Goroutines:            runtime.NumGoroutine(),
		RSSBytes:              readCurrentRSSBytes(),
		MaxRSSBytes:           readPeakRSSBytes(),
		HeapAllocBytes:        memory.HeapAlloc,
		HeapSysBytes:          memory.HeapSys,
		GCCount:               memory.NumGC,
		GCPauseTotalNs:        memory.PauseTotalNs,
		GCCPUPercent:          memory.GCCPUFraction * 100,
		SSEFramingRepairs:     sseFramingRepairs.Load(),
	}
	if user, system, ok := readProcessCPUSeconds(); ok {
		user -= s.cpuUserSecondsAtStart
		system -= s.cpuSystemSecondsAtStart
		metrics.CPUUserSeconds = user
		metrics.CPUSystemSeconds = system
		metrics.CPUUsagePercent = s.cpuUsage.percent(user+system, now, uptime.Seconds())
	}
	return metrics
}

// HandleActiveRequests 返回当前进行中的请求列表（内存状态，不持久化）
func (s *Server) HandleActiveRequests(c *gin.Context) {
	var requests []*ActiveRequest
	if s.activeRequests != nil {
		requests = s.activeRequests.List()
	}
	c.JSON(http.StatusOK, activeRequestsResponse{
		Success: true,
		Data:    requests,
		Count:   len(requests),
	})
}

// HandleRuntimeMetrics 返回当前 ccLoad 进程的运行状态。
func (s *Server) HandleRuntimeMetrics(c *gin.Context) {
	stats := s.responsesExecutionSessions.stats()
	connections := s.responsesWebsocketConnections.stats()
	stats.DownstreamConnections = connections.Active
	stats.RejectedDownstreamConnections = connections.Rejected
	stats.MaxDownstreamConnections = connections.Max
	stats.MaxDownstreamConnectionsPerToken = connections.MaxPerSubject
	data := gin.H{
		"process":             s.processRuntimeMetrics(time.Now()),
		"http_proxy":          s.httpRuntime.stats(),
		"responses_websocket": stats,
		"privacy":             s.privacyRuntimeMetrics(),
	}
	if provider, ok := s.store.(storage.HybridRuntimeMetricsProvider); ok {
		data["storage"] = provider.RuntimeMetrics()
	}
	data["logs"] = s.logService.runtimeMetrics()
	RespondJSON(c, http.StatusOK, data)
}

// HandleAbortActiveRequest 中断运行中请求当前的上游尝试。
// POST /admin/active-requests/:request_id/abort
//
// 下游响应尚未提交时跳过当前渠道；已提交时终止上下游请求，不施加故障冷却。
func (s *Server) HandleAbortActiveRequest(c *gin.Context) {
	requestID, err := strconv.ParseInt(c.Param("request_id"), 10, 64)
	if err != nil || requestID <= 0 {
		RespondErrorMsg(c, http.StatusBadRequest, "invalid request_id")
		return
	}

	if s.activeRequests == nil || !s.activeRequests.Abort(requestID) {
		RespondErrorMsg(c, http.StatusNotFound, "active request not found or not abortable")
		return
	}

	RespondJSON(c, http.StatusOK, gin.H{"aborted": true})
}

// HandleGetActiveRequestDebugLog 返回运行中请求的调试日志快照。
// GET /admin/active-requests/:request_id/debug-log
func (s *Server) HandleGetActiveRequestDebugLog(c *gin.Context) {
	if entry, ok := s.activeDebugLogEntry(c); ok {
		RespondJSON(c, http.StatusOK, debugLogResponse(entry))
	}
}

/**
 * @brief 合并运行中请求当前调试快照的响应体
 * @param c 请求上下文；query translated=1 时合并转换后响应
 * @note GET /admin/active-requests/:request_id/debug-log/merged-response；请求结束后返回 404
 */
func (s *Server) HandleGetActiveRequestDebugLogMergedResponse(c *gin.Context) {
	if entry, ok := s.activeDebugLogEntry(c); ok {
		respondMergedDebugLogResponse(c, entry)
	}
}

/**
 * @brief 按路径参数 request_id 读取运行中请求的调试日志快照
 * @param c 请求上下文
 * @return 调试日志快照；失败时为 nil
 * @return 是否读取成功；false 时已写入 400/404 响应
 */
func (s *Server) activeDebugLogEntry(c *gin.Context) (*model.DebugLogEntry, bool) {
	requestID, err := strconv.ParseInt(c.Param("request_id"), 10, 64)
	if err != nil || requestID <= 0 {
		RespondErrorMsg(c, http.StatusBadRequest, "invalid request_id")
		return nil, false
	}

	var entry *model.DebugLogEntry
	if s.activeRequests != nil {
		entry, _ = s.activeRequests.GetDebugLogSnapshot(requestID)
	}
	if entry == nil {
		RespondErrorWithData(c, http.StatusNotFound, "debug log unavailable", s.buildDebugLogUnavailableInfo(c.Request.Context()))
		return nil, false
	}
	return entry, true
}
