package model

import "time"

// WebRole identifies the authorization boundary of a web session.
type WebRole string

const (
	// WebRoleAdmin grants full administrator access.
	WebRoleAdmin WebRole = "admin"
	// WebRoleAPIToken grants read-only access scoped to one API token.
	WebRoleAPIToken WebRole = "api_token"
)

// WebSession is a persisted browser session. TokenHash is never sent to clients.
type WebSession struct {
	FamilyID    string    `json:"-"` ///< 管理员轮转族，普通会话为空。
	TokenHash   string    `json:"-"`
	Role        WebRole   `json:"role"`
	AuthTokenID int64     `json:"auth_token_id,omitempty"`
	ExpiresAt   time.Time `json:"-"`
}

/**
 * @brief 签发或续期管理员会话的客户端，供会话列表辨认设备
 */
type SessionClient struct {
	IP        string ///< 按可信代理规则解析的地址；升级前签发的会话为空
	UserAgent string ///< 合法 UTF-8，不超过 512 字节；升级前签发的会话为空
}

/**
 * @brief 一次管理员登录及其后续续期，对应一个会话族
 */
type AdminSession struct {
	FamilyID  string        ///< 会话族标识，续期时不变
	Client    SessionClient ///< 最近一次登录或续期的客户端
	RenewedAt time.Time     ///< 最近一次登录或续期时刻
	ExpiresAt time.Time     ///< 整族绝对期限，续期不延长
}
