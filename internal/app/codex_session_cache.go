package app

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"ccLoad/internal/protocol"
	"ccLoad/internal/util"

	"github.com/bytedance/sonic"
	"github.com/tidwall/gjson"
)

// Codex Responses API 的 prompt 缓存使用 `prompt_cache_key` 请求体字段与 `Session-Id` 请求头配合，
// 仅当稳定分桶时 OpenAI 才能稳定命中缓存。ccLoad 需在 Anthropic/OpenAI 客户端转换到 Codex 上游时补齐，
// 策略参考 CLIProxyAPI internal/runtime/executor/codex_executor.go:cacheHelper。

type codexSessionEntry struct {
	id     string
	expire time.Time
}

const (
	codexSessionTTL             = time.Hour
	codexSessionCleanupInterval = 15 * time.Minute
)

var (
	codexSessionMap  = make(map[string]codexSessionEntry)
	codexSessionMu   sync.RWMutex
	codexSessionOnce sync.Once
)

// getOrCreateCodexSessionID 返回同一 cacheKey 下的稳定 UUID，命中即续期 TTL。
func getOrCreateCodexSessionID(cacheKey string) string {
	if cacheKey == "" {
		return ""
	}
	codexSessionOnce.Do(startCodexSessionCleanup)
	now := time.Now()

	codexSessionMu.Lock()
	defer codexSessionMu.Unlock()
	if entry, ok := codexSessionMap[cacheKey]; ok && entry.id != "" && entry.expire.After(now) {
		entry.expire = now.Add(codexSessionTTL)
		codexSessionMap[cacheKey] = entry
		return entry.id
	}
	id := util.NewUUIDv4()
	codexSessionMap[cacheKey] = codexSessionEntry{id: id, expire: now.Add(codexSessionTTL)}
	return id
}

// codexSessionIDForOpenAIKey 基于 API Key 生成确定性 UUID（v5 + OID namespace）。
// 不同 Key 之间得到不同桶；同一 Key 的连续请求稳定命中同一桶。
func codexSessionIDForOpenAIKey(apiKey string) string {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return ""
	}
	return util.NewUUIDv5(util.NameSpaceOID, "ccload:codex:prompt-cache:"+apiKey)
}

/**
 * @brief 基于通用会话头为 Codex prompt 缓存生成按调用方隔离的确定性 UUID
 * @param ctx 请求上下文，从中读取调用方令牌哈希作为隔离作用域
 * @param header 下游请求头
 * @return 依次取 X-Session-Id、X-Session-Affinity 首个非空值派生的 UUID；两者都缺失时返回空
 * @details 对齐 CLIProxyAPI f0c45db88：OpenCode 等客户端只带这些头时，同一会话应稳定命中同一缓存桶，
 * 而不是退回按上游 Key 分桶；两个头带不同前缀，同值不同头不会落入同一桶。
 */
func codexHeaderSessionID(ctx context.Context, header http.Header) string {
	id := ""
	if sid := strings.TrimSpace(header.Get("X-Session-Id")); sid != "" {
		id = "header:" + sid
	} else if sid := strings.TrimSpace(header.Get("X-Session-Affinity")); sid != "" {
		id = "affinity:" + sid
	} else {
		return ""
	}
	return util.NewUUIDv5(util.NameSpaceOID, "ccload:codex:prompt-cache:header-session:"+channelRestrictionTokenFromContext(ctx)+"\x00"+id)
}

/**
 * @brief 仅在 Codex 上游场景下返回稳定的 prompt 缓存会话 ID
 * @param reqCtx 当前请求上下文
 * @param translatedBody 转换后的上游请求体
 * @param apiKey 上游 API Key，作为最后的分桶依据
 * @param header 下游请求头
 * @return 会话 ID；非 Codex 上游或无可用线索时返回空
 * @details Anthropic 客户端：metadata.user_id（model-userID 内存缓存）→ X-Claude-Code-Session-Id →
 * 通用会话头 → apiKey；OpenAI 客户端：通用会话头 → apiKey；Codex 客户端只读 body 已有的
 * prompt_cache_key，不主动创建。body 显式 prompt_cache_key 始终优先（见 injectCodexPromptCacheKey）。
 */
func resolveCodexSessionHint(reqCtx *requestContext, translatedBody []byte, apiKey string, header http.Header) string {
	if reqCtx == nil || runtimeUpstreamProtocol(reqCtx) != string(protocol.Codex) {
		return ""
	}
	switch reqCtx.clientProtocol {
	case protocol.Anthropic:
		if userID := extractAnthropicUserID(reqCtx.originalBody); userID != "" {
			model := strings.TrimSpace(reqCtx.originalModel)
			if model == "" {
				model = "unknown"
			}
			return getOrCreateCodexSessionID(model + "-" + userID)
		}
		if sid := strings.TrimSpace(header.Get("X-Claude-Code-Session-Id")); sid != "" {
			return util.NewUUIDv5(util.NameSpaceOID, "ccload:codex:prompt-cache:session:"+sid)
		}
		if sid := codexHeaderSessionID(reqCtx.ctx, header); sid != "" {
			return sid
		}
		return codexSessionIDForOpenAIKey(apiKey)
	case protocol.Codex:
		return readCodexPromptCacheKey(translatedBody)
	case protocol.OpenAI:
		if sid := codexHeaderSessionID(reqCtx.ctx, header); sid != "" {
			return sid
		}
		return codexSessionIDForOpenAIKey(apiKey)
	}
	return ""
}

// injectCodexPromptCacheKey 在 body 顶层写入 prompt_cache_key；已有非空值则保留。
// 非 JSON 对象或解析失败时原样返回。
func injectCodexPromptCacheKey(body []byte, id string) []byte {
	if len(body) == 0 || id == "" {
		return body
	}
	if readCodexPromptCacheKey(body) != "" {
		return body
	}
	root := gjson.ParseBytes(body)
	if !root.IsObject() {
		return body
	}

	encodedID, err := sonic.Marshal(id)
	if err != nil {
		return body
	}
	end := len(body)
	for end > 0 {
		switch body[end-1] {
		case ' ', '\n', '\r', '\t':
			end--
		default:
			goto foundEnd
		}
	}
foundEnd:
	if end == 0 || body[end-1] != '}' {
		return body
	}
	start := 0
	for start < end {
		switch body[start] {
		case ' ', '\n', '\r', '\t':
			start++
		default:
			goto foundStart
		}
	}
foundStart:
	if start >= end || body[start] != '{' {
		return body
	}

	hasFields := len(bytes.TrimSpace(body[start+1:end-1])) > 0
	insertLen := len(`"prompt_cache_key":`) + len(encodedID)
	if hasFields {
		insertLen++
	}
	out := make([]byte, 0, len(body)+insertLen)
	out = append(out, body[:end-1]...)
	if hasFields {
		out = append(out, ',')
	}
	out = append(out, `"prompt_cache_key":`...)
	out = append(out, encodedID...)
	out = append(out, body[end-1:]...)
	return out
}

func extractAnthropicUserID(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	var payload struct {
		Metadata struct {
			UserID string `json:"user_id"`
		} `json:"metadata"`
	}
	if err := sonic.Unmarshal(body, &payload); err != nil {
		return ""
	}
	return strings.TrimSpace(payload.Metadata.UserID)
}

/**
 * @brief 读取请求体顶层的 prompt_cache_key
 * @param body 上游请求体
 * @return 去除首尾空白的缓存键；缺失或正文无效时为空
 * @details 结果会写入请求头并存活到响应结束，须独立于 sonic 解码时的整份正文副本。
 */
func readCodexPromptCacheKey(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	var payload struct {
		PromptCacheKey string `json:"prompt_cache_key"`
	}
	if err := sonic.Unmarshal(body, &payload); err != nil {
		return ""
	}
	return strings.Clone(strings.TrimSpace(payload.PromptCacheKey))
}

func startCodexSessionCleanup() {
	go func() {
		t := time.NewTicker(codexSessionCleanupInterval)
		defer t.Stop()
		for range t.C {
			now := time.Now()
			codexSessionMu.Lock()
			for k, v := range codexSessionMap {
				if !v.expire.After(now) {
					delete(codexSessionMap, k)
				}
			}
			codexSessionMu.Unlock()
		}
	}()
}

// UUID v4/v5 已统一到 internal/util/uuid_local.go（util.NewUUIDv4 / util.NewUUIDv5 / util.NameSpaceOID）。
