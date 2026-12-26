package app

import (
	"context"
	"net/http"
	"time"

	"ccLoad/internal/config"
	"ccLoad/internal/model"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"
)

/**
 * @brief 管理员刷新族从密码登录起固定到期，轮转不延长绝对期限。
 */
const (
	adminAccessTTL  = 15 * time.Minute    ///< 访问凭据期限
	adminRefreshTTL = 30 * 24 * time.Hour ///< 整族期限
	refreshCookie   = "ccload_refresh"    ///< 只发送至续期路径
)

/**
 * @brief 在恢复会话前检查环境密码；首次升级也清除无法确认密码版本的旧会话。
 * @param password 当前环境密码
 * @return 无法验证或更新持久化状态时返回存储错误
 */
func (s *AuthService) checkAdminPassword(password string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	setting, err := s.store.GetSetting(ctx, config.AdminPasswordHashSettingKey)
	if err != nil {
		return err
	}
	if bcrypt.CompareHashAndPassword([]byte(setting.Value), []byte(password)) == nil {
		return nil
	}
	if err := s.store.RevokeAdminSessions(ctx, ""); err != nil {
		return err
	}
	return s.store.UpdateSetting(ctx, config.AdminPasswordHashSettingKey, string(s.passwordHash))
}

/**
 * @brief 同步已提交的管理员会话变化，保留 API Token 网页身份。
 * @param family 空值表示全部管理员会话
 * @param next 轮换后生效的会话，零值表示仅吊销
 * @note 调用方持有 adminSessionMu；释放缓存锁后通知会话消费者。
 */
func (s *AuthService) replaceAdminSession(family string, next model.WebSession) {
	var revoked []string
	s.tokensMux.Lock()
	for hash, session := range s.validTokens {
		if session.Role == model.WebRoleAdmin && (family == "" || session.FamilyID == family) {
			delete(s.validTokens, hash)
			revoked = append(revoked, hash)
		}
	}
	if next.TokenHash != "" {
		s.validTokens[next.TokenHash] = next
	}
	s.tokensMux.Unlock()
	s.notifyWebSessionRevoked(revoked)
}

/**
 * @brief 密码登录和刷新共用原子签发；刷新凭据不暴露给页面脚本。
 * @param c 浏览器请求
 * @param previous 旧刷新摘要，首次登录为空
 */
func (s *AuthService) issueAdminSession(c *gin.Context, previous string) {
	s.adminSessionMu.Lock()
	defer s.adminSessionMu.Unlock()
	access, err := s.generateToken()
	if err != nil {
		RespondErrorMsg(c, 500, "internal error")
		return
	}
	refresh, err := s.generateToken()
	if err != nil {
		RespondErrorMsg(c, 500, "internal error")
		return
	}
	now := time.Now()
	session, err := s.store.RotateAdminSession(c.Request.Context(), previous, model.HashToken(access), model.HashToken(refresh), now.Add(adminAccessTTL), now.Add(adminRefreshTTL))
	if err != nil {
		RespondErrorMsg(c, 503, "authorization backend unavailable")
		return
	}
	if session.FamilyID != "" {
		s.replaceAdminSession(session.FamilyID, session)
	}
	if session.TokenHash == "" {
		RespondErrorMsg(c, 401, "invalid refresh token")
		return
	}
	c.Header("Cache-Control", "no-store")
	c.SetSameSite(http.SameSiteStrictMode)
	c.SetCookie(refreshCookie, refresh, int(adminRefreshTTL.Seconds()), "/refresh", "", c.Request.TLS != nil || c.GetHeader("X-Forwarded-Proto") == "https", true)
	RespondJSON(c, 200, gin.H{"token": access, "refreshable": true, "role": session.Role, "expiresIn": session.ExpiresAt.Unix() - now.Unix()})
}

/**
 * @brief 仅接受浏览器显式发起的续期请求。
 * @param c 携带 HttpOnly 刷新凭据的请求
 */
func (s *AuthService) handleRefresh(c *gin.Context) {
	raw, _ := c.Cookie(refreshCookie)
	if raw == "" || c.GetHeader("X-CCLoad-Refresh") != "1" {
		RespondErrorMsg(c, 401, "invalid refresh token")
		return
	}
	s.issueAdminSession(c, model.HashToken(raw))
}

/**
 * @brief 设置页吊销所有管理员网页会话，包括当前会话。
 * @param c 已通过管理员网页登录认证的请求
 */
func (s *AuthService) revokeAllAdminSessions(c *gin.Context) {
	s.adminSessionMu.Lock()
	defer s.adminSessionMu.Unlock()
	if err := s.store.RevokeAdminSessions(c.Request.Context(), ""); err != nil {
		RespondErrorMsg(c, 503, "authorization backend unavailable")
		return
	}
	s.replaceAdminSession("", model.WebSession{})
	c.SetCookie(refreshCookie, "", -1, "/refresh", "", false, true)
	RespondJSON(c, 200, gin.H{})
}
