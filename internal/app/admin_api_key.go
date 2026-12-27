package app

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	"ccLoad/internal/config"
	"ccLoad/internal/model"

	"github.com/gin-gonic/gin"
)

/**
 * @brief 区别于 Web 会话和代理令牌的管理密钥前缀。
 */
const adminAPIKeyPrefix = "ccadmin_"

/**
 * @brief 仅在显式提供管理密钥时替代网页认证，每次读库以立即感知跨实例轮换。
 * @param web 未带管理密钥时沿用的 Web 认证中间件
 * @return 设置管理员身份或终止请求的中间件
 */
func (s *AuthService) withAdminAPIKey(web gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		key := c.GetHeader("X-Admin-API-Key")
		if key == "" {
			web(c)
			return
		}
		if len(key) == len(adminAPIKeyPrefix)+64 && strings.HasPrefix(key, adminAPIKeyPrefix) {
			setting, err := s.store.GetSetting(c.Request.Context(), config.AdminAPIKeyHashSettingKey)
			if err != nil {
				RespondErrorMsg(c, http.StatusServiceUnavailable, "authorization backend unavailable")
				c.Abort()
				return
			}
			digest := model.HashToken(key)
			if subtle.ConstantTimeCompare([]byte(digest), []byte(setting.Value)) == 1 {
				c.Set(webIdentityContextKey, WebIdentity{Role: model.WebRoleAdmin, SessionHash: digest})
				c.Next()
				return
			}
		}
		RespondErrorMsg(c, http.StatusUnauthorized, "invalid admin API key")
		c.Abort()
	}
}

/**
 * @brief 查看、替换或吊销唯一管理密钥；只有替换成功的响应包含明文。
 * @param c 已验证管理员网页会话的请求
 * @note 直接更新内部设置，不发布启动缓存或触发重启。
 */
func (s *Server) handleAdminAPIKey(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	ctx := c.Request.Context()
	result := gin.H{"enabled": false}
	if c.Request.Method == http.MethodGet {
		settings, err := s.store.ListAllSettings(ctx)
		if err != nil {
			RespondErrorMsg(c, http.StatusInternalServerError, "cannot read admin API key status")
			return
		}
		var enabled bool
		var mask *model.SystemSetting
		for _, setting := range settings {
			switch setting.Key {
			case config.AdminAPIKeyHashSettingKey:
				enabled = setting.Value != ""
			case config.AdminAPIKeyMaskSettingKey:
				mask = setting
			}
		}
		result["enabled"] = enabled
		if enabled && mask != nil && mask.Value != "" {
			result["mask"] = mask.Value
			if mask.UpdatedAt > 0 {
				result["generated_at"] = mask.UpdatedAt
			}
		}
		RespondJSON(c, http.StatusOK, result)
		return
	}
	var digest, mask string
	if c.Request.Method == http.MethodPost {
		var b [32]byte
		_, _ = rand.Read(b[:])
		key := adminAPIKeyPrefix + hex.EncodeToString(b[:])
		digest = model.HashToken(key)
		mask = key[:3] + "***" + key[len(key)-3:]
		result = gin.H{"enabled": true, "key": key, "mask": mask, "generated_at": time.Now().Unix()}
	}
	if err := s.store.BatchUpdateSettings(ctx, map[string]string{
		config.AdminAPIKeyHashSettingKey: digest,
		config.AdminAPIKeyMaskSettingKey: mask,
	}); err != nil {
		RespondErrorMsg(c, http.StatusInternalServerError, "cannot save admin API key")
		return
	}
	RespondJSON(c, http.StatusOK, result)
}
