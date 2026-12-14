package app

import (
	"os"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"
)

/**
 * @brief 隔离宿主环境，复用固定测试密码的只读哈希。
 * @param m 当前测试进程的运行器。
 */
func TestMain(m *testing.M) {
	const testPassword = "test_password_123"
	originalPass, hadPass := os.LookupEnv("CCLOAD_PASS")
	_ = os.Setenv("CCLOAD_PASS", testPassword)
	defaultHash := sync.OnceValues(func() ([]byte, error) {
		return bcrypt.GenerateFromPassword([]byte(testPassword), bcrypt.MinCost)
	})
	hashAdminPassword = func(password string) ([]byte, error) {
		if password == testPassword {
			return defaultHash()
		}
		return bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	}
	gin.SetMode(gin.TestMode)
	// 上游 Transport 走 http.ProxyFromEnvironment；宿主（开发机代理、Claude Code
	// 沙箱）注入的代理变量会把测试里的伪造上游主机劫持出去，测试必须与之隔离。
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		_ = os.Unsetenv(key)
	}

	code := m.Run()

	if hadPass {
		_ = os.Setenv("CCLOAD_PASS", originalPass)
	} else {
		_ = os.Unsetenv("CCLOAD_PASS")
	}
	os.Exit(code)
}
