package app

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"image/png"
	"net/http"
	"slices"
	"strings"
	"time"

	"ccLoad/internal/config"
	"ccLoad/internal/model"

	"github.com/gin-gonic/gin"
	"github.com/pquerna/otp/totp"
)

/**
 * @brief 未确认的密钥不写入设置，只有发起绑定的网页会话可确认。
 */
type totpSetup struct {
	secret  string    ///< 待验证的 Base32 密钥
	session string    ///< 发起绑定的管理员会话摘要
	expires time.Time ///< 确认截止时间
}

/**
 * @brief 密钥与恢复码摘要作为一个内部设置原子更新，不进入通用设置接口。
 */
type adminTOTP struct {
	Secret   string   `json:"secret"`   ///< 验证动态口令所需的共享密钥
	Recovery []string `json:"recovery"` ///< 尚未使用的恢复码 SHA-256 摘要
}

/**
 * @brief 读取管理员当前绑定，损坏或不可读时拒绝认证而非降级为密码登录。
 * @param c 本次认证请求
 * @return 当前绑定，零值表示未启用
 * @return 原始设置值，用于条件更新
 * @return 读取成功为真，失败时已响应错误
 */
func (s *AuthService) readAdminTOTP(c *gin.Context) (adminTOTP, string, bool) {
	c.Header("Cache-Control", "no-store")
	var state adminTOTP
	setting, err := s.store.GetSetting(c.Request.Context(), config.AdminTOTPSettingKey)
	if err != nil || setting == nil || (setting.Value != "" && (json.Unmarshal([]byte(setting.Value), &state) != nil || state.Secret == "")) {
		RespondErrorMsg(c, 503, "authorization backend unavailable")
		return adminTOTP{}, "", false
	}
	return state, setting.Value, true
}

/**
 * @brief 条件替换绑定，确保同一恢复码只会放行一次。
 * @param c 本次认证请求
 * @param old 读取到的旧设置
 * @param state 新绑定，零值表示停用
 * @return 已写入为真，失败时已响应错误
 */
func (s *AuthService) saveAdminTOTP(c *gin.Context, old string, state adminTOTP) bool {
	var value []byte
	if state.Secret != "" {
		value, _ = json.Marshal(state)
	}
	ok, err := s.store.CompareAndSwapSetting(c.Request.Context(), config.AdminTOTPSettingKey, old, string(value))
	if err != nil {
		RespondErrorMsg(c, 503, "authorization backend unavailable")
		return false
	}
	if !ok {
		RespondErrorMsg(c, 409, "verification state changed")
		return false
	}
	return true
}

/**
 * @brief 密码通过后要求动态口令或一次性恢复码，未完成验证不发会话。
 * @param c 登录请求
 * @param code 第二步提交的验证码，首次请求为空
 * @return 未启用或已通过为真，否则已响应挑战或错误
 * @return 仅验证码错误时为真，挑战和存储错误不消耗失败预算
 */
func (s *AuthService) verifyAdminTOTP(c *gin.Context, code string) (verified, invalidCode bool) {
	state, old, ok := s.readAdminTOTP(c)
	if !ok || old == "" {
		return ok, false
	}
	if code == "" {
		RespondJSON(c, 200, gin.H{"totpRequired": true})
		return false, false
	}
	if totp.Validate(code, state.Secret) {
		return true, false
	}
	if i := slices.Index(state.Recovery, model.HashToken(code)); i >= 0 {
		state.Recovery = slices.Delete(state.Recovery, i, i+1)
		return s.saveAdminTOTP(c, old, state), false
	}
	RespondErrorMsg(c, 401, "invalid verification code")
	return false, true
}

/**
 * @brief 在本地生成绑定二维码，不向第三方传递密钥。
 * @param c 已通过网页登录的管理员请求
 */
func (s *AuthService) startAdminTOTP(c *gin.Context) {
	s.totpMu.Lock()
	defer s.totpMu.Unlock()
	_, old, ok := s.readAdminTOTP(c)
	if !ok {
		return
	}
	if old != "" {
		RespondErrorMsg(c, 409, "already enabled")
		return
	}
	key, err := totp.Generate(totp.GenerateOpts{Issuer: "ccLoad", AccountName: "admin"})
	if err != nil {
		RespondErrorMsg(c, 500, "cannot generate key")
		return
	}
	img, err := key.Image(240, 240)
	var buf bytes.Buffer
	if err != nil || png.Encode(&buf, img) != nil {
		RespondErrorMsg(c, 500, "cannot generate QR code")
		return
	}
	id, _ := WebIdentityFromContext(c)
	s.pendingTOTP = totpSetup{secret: key.Secret(), session: id.SessionHash, expires: time.Now().Add(5 * time.Minute)}
	RespondJSON(c, 200, gin.H{"uri": key.URL(), "qr": "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())})
}

/**
 * @brief 查询开关或验码后启停；只有首次确认响应包含明文恢复码。
 * @param c 已通过网页登录的管理员请求
 */
func (s *AuthService) handleAdminTOTP(c *gin.Context) {
	s.totpMu.Lock()
	defer s.totpMu.Unlock()
	state, old, ok := s.readAdminTOTP(c)
	if !ok {
		return
	}
	if c.Request.Method == http.MethodGet {
		RespondJSON(c, 200, gin.H{"enabled": old != ""})
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if c.ShouldBindJSON(&req) != nil {
		RespondErrorMsg(c, 400, "invalid request")
		return
	}
	code := strings.TrimSpace(req.Code)
	if c.Request.Method == http.MethodDelete {
		rateKey := "totp-disable:" + adminLoginRateKey(c.ClientIP())
		if !s.loginRateLimiter.AllowAttempt(rateKey) {
			RespondErrorMsg(c, 429, "too many attempts")
			return
		}
		if old == "" || (!totp.Validate(code, state.Secret) && !slices.Contains(state.Recovery, model.HashToken(code))) {
			RespondErrorMsg(c, 400, "invalid verification code")
			return
		}
		if s.saveAdminTOTP(c, old, adminTOTP{}) {
			s.loginRateLimiter.RecordSuccess(rateKey)
			RespondJSON(c, 200, gin.H{"enabled": false})
		}
		return
	}
	id, _ := WebIdentityFromContext(c)
	pending := s.pendingTOTP
	if old != "" || pending.session != id.SessionHash || !time.Now().Before(pending.expires) || !totp.Validate(code, pending.secret) {
		RespondErrorMsg(c, 400, "invalid verification code")
		return
	}
	state.Secret = pending.secret
	codes := make([]string, 8)
	for i := range codes {
		var b [10]byte
		_, _ = rand.Read(b[:])
		codes[i] = hex.EncodeToString(b[:])
		state.Recovery = append(state.Recovery, model.HashToken(codes[i]))
	}
	if s.saveAdminTOTP(c, old, state) {
		s.pendingTOTP = totpSetup{}
		RespondJSON(c, 200, gin.H{"enabled": true, "recoveryCodes": codes})
	}
}
