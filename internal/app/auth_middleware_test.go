package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ccLoad/internal/model"
	"ccLoad/internal/storage"

	"github.com/gin-gonic/gin"
)

type failingAuthReloadStore struct {
	storage.Store
	calls atomic.Int32
}

func (s *failingAuthReloadStore) ListActiveAuthTokens(context.Context) ([]*model.AuthToken, error) {
	s.calls.Add(1)
	return nil, errors.New("primary unavailable")
}

// ============================================================================
// 认证中间件测试
// 覆盖 RequireAPIAuth 和 RequireAdminAuth 的各种认证场景
// ============================================================================

// ============================================================================
// RequireAPIAuth 测试
// ============================================================================

func TestRequireAPIAuth_XAPIKey(t *testing.T) {
	t.Parallel()
	svc := newTestAuthService(t)
	injectAPIToken(svc, "key-abc", 0, 2)

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("X-API-Key", "key-abc")

	w := runMiddleware(t, svc.RequireAPIAuth(), req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
}

func TestRequireAPIAuth_GoogleKey(t *testing.T) {
	t.Parallel()
	svc := newTestAuthService(t)
	injectAPIToken(svc, "AIza-google-key", 0, 3)

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("x-goog-api-key", "AIza-google-key")

	w := runMiddleware(t, svc.RequireAPIAuth(), req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
}

func TestRequireAPIAuth_QueryParam(t *testing.T) {
	t.Parallel()
	svc := newTestAuthService(t)
	injectAPIToken(svc, "query-key-789", 0, 4)

	req := httptest.NewRequest(http.MethodGet, "/test?key=query-key-789", nil)

	w := runMiddleware(t, svc.RequireAPIAuth(), req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
}

func TestRequireAPIAuth_InvalidToken(t *testing.T) {
	t.Parallel()
	svc := newTestAuthService(t)
	injectAPIToken(svc, "real-token", 0, 1)

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("Authorization", "Bearer wrong-token")

	w := runMiddleware(t, svc.RequireAPIAuth(), req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", w.Code, w.Body.String())
	}
}

func TestRequireAPIAuth_RefreshesStaleTokenCache(t *testing.T) {
	store, err := storage.CreateSQLiteStore(filepath.Join(t.TempDir(), "auth_refresh.db"))
	if err != nil {
		t.Fatalf("CreateSQLiteStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	plainToken := "remote-revocation-token"
	stored := &model.AuthToken{
		Token: model.HashToken(plainToken), Description: "remote revocation", IsActive: true,
	}
	if err := store.CreateAuthToken(context.Background(), stored); err != nil {
		t.Fatalf("CreateAuthToken: %v", err)
	}
	svc := NewAuthService("test-password", nil, store)
	defer svc.Close()

	request := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.Header.Set("Authorization", "Bearer "+plainToken)
		return runMiddleware(t, svc.RequireAPIAuth(), req)
	}
	if w := request(); w.Code != http.StatusOK {
		t.Fatalf("initial status=%d, want 200: %s", w.Code, w.Body.String())
	}
	if err := store.DeleteAuthToken(context.Background(), stored.ID); err != nil {
		t.Fatalf("DeleteAuthToken: %v", err)
	}
	svc.authTokensReloadAt.Store(time.Now().Add(-authTokenReloadInterval).Add(-time.Second).UnixMilli())
	if w := request(); w.Code != http.StatusUnauthorized {
		t.Fatalf("status after remote revocation=%d, want 401: %s", w.Code, w.Body.String())
	}
}

/**
 * @brief 验证已通过认证的代理请求在令牌停用后仍使用准入时的隐私模式。
 * @param t Go 测试上下文。
 */
func TestAuthenticatedRequestRetainsPrivacyModeAfterRevocation(t *testing.T) {
	for _, web := range []bool{false, true} {
		name := "API"
		if web {
			name = "Web"
		}
		t.Run(name, func(t *testing.T) {
			server := newInMemoryServer(t)
			svc := server.authService
			ctx := context.Background()
			plain := "privacy-mode-override"
			token := &model.AuthToken{Token: model.HashToken(plain), IsActive: true, PrivacyMode: model.TokenPrivacyModeOn}
			if err := server.store.CreateAuthToken(ctx, token); err != nil {
				t.Fatal(err)
			}
			if err := svc.ReloadAuthTokens(); err != nil {
				t.Fatal(err)
			}

			router := gin.New()
			if web {
				router.Use(func(c *gin.Context) {
					c.Set(webIdentityContextKey, WebIdentity{Role: model.WebRoleAPIToken, AuthTokenID: token.ID})
				}, svc.RequireWebAPITokenProxyAuth())
			} else {
				router.Use(svc.RequireAPIAuth())
			}
			router.POST("/proxy", func(c *gin.Context) {
				token.IsActive = false
				if err := server.store.UpdateAuthToken(ctx, token); err != nil {
					t.Fatal(err)
				}
				if err := svc.ReloadAuthTokens(); err != nil {
					t.Fatal(err)
				}
				if got := svc.tokenPrivacyModeFromGin(c); got != model.TokenPrivacyModeOn {
					t.Fatalf("admitted request privacy mode after revocation = %q, want on", got)
				}
				c.Status(http.StatusNoContent)
			})

			req := httptest.NewRequest(http.MethodPost, "/proxy", nil)
			req.Header.Set("Authorization", "Bearer "+plain)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != http.StatusNoContent {
				t.Fatalf("request status=%d: %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestRequireWebAuth_RefreshFailureDoesNotRevokeSession(t *testing.T) {
	svc := newTestAuthService(t)
	svc.apiTokenLoginEnabled = true
	failingStore := &failingAuthReloadStore{}
	svc.store = failingStore
	svc.authTokensReloadAt.Store(0)
	apiTokenID := int64(42)
	injectAPIToken(svc, "api-token", 0, apiTokenID)
	sessionToken := "web-session"
	sessionHash := model.HashToken(sessionToken)
	svc.tokensMux.Lock()
	svc.validTokens[sessionHash] = model.WebSession{
		TokenHash: sessionHash, Role: model.WebRoleAPIToken, AuthTokenID: apiTokenID, ExpiresAt: time.Now().Add(time.Hour),
	}
	svc.tokensMux.Unlock()

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("Authorization", "Bearer "+sessionToken)
	w := runMiddleware(t, svc.RequireWebAuth(), req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d, want 503: %s", w.Code, w.Body.String())
	}
	svc.tokensMux.RLock()
	_, exists := svc.validTokens[sessionHash]
	svc.tokensMux.RUnlock()
	if !exists {
		t.Fatal("temporary reload failure revoked the persistent Web session")
	}

	w = runMiddleware(t, svc.RequireWebAuth(), req.Clone(context.Background()))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("second status=%d, want 503: %s", w.Code, w.Body.String())
	}
	if calls := failingStore.calls.Load(); calls != 1 {
		t.Fatalf("reload calls=%d, want one coalesced failure during retry backoff", calls)
	}
}

func TestRequireAPIAuth_NoToken(t *testing.T) {
	t.Parallel()
	svc := newTestAuthService(t)
	injectAPIToken(svc, "some-token", 0, 1)

	req := httptest.NewRequest(http.MethodGet, "/test", nil)

	w := runMiddleware(t, svc.RequireAPIAuth(), req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", w.Code, w.Body.String())
	}
}

func TestRequireAPIAuth_NoConfiguredTokens(t *testing.T) {
	t.Parallel()
	svc := newTestAuthService(t) // 不注入任何 token

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("Authorization", "Bearer any-token")

	w := runMiddleware(t, svc.RequireAPIAuth(), req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", w.Code, w.Body.String())
	}
}

func TestRequireAPIAuth_ExpiredToken(t *testing.T) {
	t.Parallel()
	svc := newTestAuthService(t)
	// 设置过期时间为过去（毫秒时间戳）
	expiredAt := time.Now().Add(-time.Hour).UnixMilli()
	injectAPIToken(svc, "expired-token", expiredAt, 5)

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("Authorization", "Bearer expired-token")

	w := runMiddleware(t, svc.RequireAPIAuth(), req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", w.Code, w.Body.String())
	}

	// 验证响应包含 "token expired"
	var resp map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp["error"] != "token expired" {
		t.Fatalf("expected 'token expired' error, got: %s", resp["error"])
	}

	// 验证懒惰删除：token 应已从内存中移除
	tokenHash := model.HashToken("expired-token")
	svc.authTokensMux.RLock()
	_, stillExists := svc.authTokens[tokenHash]
	svc.authTokensMux.RUnlock()
	if stillExists {
		t.Fatal("expected expired token to be lazily deleted from memory")
	}
}

func TestRequireAPIAuth_ContextValues(t *testing.T) {
	t.Parallel()
	svc := newTestAuthService(t)
	injectAPIToken(svc, "ctx-token", 0, 42)

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("Authorization", "Bearer ctx-token")

	w := runMiddleware(t, svc.RequireAPIAuth(), req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}

	// 验证 token_hash 被设置到 context
	expectedHash := model.HashToken("ctx-token")
	if got, ok := resp["token_hash"].(string); !ok || got != expectedHash {
		t.Fatalf("expected token_hash=%s, got=%v", expectedHash, resp["token_hash"])
	}

	// 验证 token_id 被设置到 context
	if got, ok := resp["token_id"].(float64); !ok || int64(got) != 42 {
		t.Fatalf("expected token_id=42, got=%v", resp["token_id"])
	}
}

func TestRequireAPIAuth_LastUsedUpdate(t *testing.T) {
	t.Parallel()
	svc := newTestAuthService(t)
	injectAPIToken(svc, "lu-token", 0, 1)

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("Authorization", "Bearer lu-token")

	_ = runMiddleware(t, svc.RequireAPIAuth(), req)

	// 验证 tokenHash 被发送到 lastUsedCh（非阻塞通道）
	expectedHash := model.HashToken("lu-token")
	select {
	case hash := <-svc.lastUsedCh:
		if hash != expectedHash {
			t.Fatalf("expected lastUsedCh to receive %s, got %s", expectedHash, hash)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("expected tokenHash to be sent to lastUsedCh")
	}
}

func TestRequireAPIAuth_TokenConcurrencyLimit(t *testing.T) {
	t.Parallel()
	svc := newTestAuthService(t)
	injectAPIToken(svc, "limited-token", 0, 11)
	injectAPIToken(svc, "other-token", 0, 12)

	limitedHash := model.HashToken("limited-token")
	otherHash := model.HashToken("other-token")
	svc.authTokensMux.Lock()
	svc.authTokenMaxConns[limitedHash] = 1
	svc.authTokenMaxConns[otherHash] = 1
	svc.authTokensMux.Unlock()

	release, _, _, ok := svc.acquireTokenConcurrencySlot(limitedHash)
	if !ok {
		t.Fatal("expected manual slot acquisition to succeed")
	}
	defer release()

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("Authorization", "Bearer limited-token")

	w := runMiddleware(t, svc.RequireAPIAuth(), req)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "token_concurrency_exceeded") {
		t.Fatalf("expected token_concurrency_exceeded in response: %s", w.Body.String())
	}

	otherReq := httptest.NewRequest(http.MethodGet, "/test", nil)
	otherReq.Header.Set("Authorization", "Bearer other-token")
	otherW := runMiddleware(t, svc.RequireAPIAuth(), otherReq)
	if otherW.Code != http.StatusOK {
		t.Fatalf("expected other token to pass, got %d: %s", otherW.Code, otherW.Body.String())
	}
}

func TestRequireAPIAuth_TokenConcurrencyLimit_AppliesImmediatelyAfterUpdate(t *testing.T) {
	t.Parallel()

	svc := newTestAuthService(t)
	injectAPIToken(svc, "dynamic-token", 0, 21)
	tokenHash := model.HashToken("dynamic-token")

	gin.SetMode(gin.TestMode)
	started := make(chan struct{})
	releaseHandler := make(chan struct{})
	firstDone := make(chan struct{})
	firstW := httptest.NewRecorder()
	_, engine := gin.CreateTestContext(firstW)
	engine.Any("/test", svc.RequireAPIAuth(), func(c *gin.Context) {
		close(started)
		<-releaseHandler
		c.JSON(http.StatusOK, gin.H{"passed": true})
	})

	firstReq := httptest.NewRequest(http.MethodGet, "/test", nil)
	firstReq.Header.Set("Authorization", "Bearer dynamic-token")
	go func() {
		defer close(firstDone)
		engine.ServeHTTP(firstW, firstReq)
	}()

	<-started

	svc.authTokensMux.Lock()
	svc.authTokenMaxConns[tokenHash] = 1
	svc.authTokensMux.Unlock()

	secondReq := httptest.NewRequest(http.MethodGet, "/test", nil)
	secondReq.Header.Set("Authorization", "Bearer dynamic-token")
	secondW := httptest.NewRecorder()
	engine.ServeHTTP(secondW, secondReq)

	if secondW.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after enabling limit, got %d: %s", secondW.Code, secondW.Body.String())
	}
	if !strings.Contains(secondW.Body.String(), "token_concurrency_exceeded") {
		t.Fatalf("expected token_concurrency_exceeded in response: %s", secondW.Body.String())
	}

	close(releaseHandler)
	<-firstDone
}

// ============================================================================
// RequireAdminAuth 测试
// ============================================================================

func TestRequireAdminAuth_ValidBearer(t *testing.T) {
	t.Parallel()
	svc := newTestAuthService(t)
	injectAdminToken(svc, "admin-token-valid", time.Now().Add(time.Hour))

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("Authorization", "Bearer admin-token-valid")

	w := runMiddleware(t, svc.RequireAdminAuth(), req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
}

func TestRequireAdminAuth_InvalidBearer(t *testing.T) {
	t.Parallel()
	svc := newTestAuthService(t)
	injectAdminToken(svc, "admin-token", time.Now().Add(time.Hour))

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("Authorization", "Bearer wrong-admin-token")

	w := runMiddleware(t, svc.RequireAdminAuth(), req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", w.Code, w.Body.String())
	}
}

func TestRequireAdminAuth_MissingHeader(t *testing.T) {
	t.Parallel()
	svc := newTestAuthService(t)
	injectAdminToken(svc, "admin-token", time.Now().Add(time.Hour))

	req := httptest.NewRequest(http.MethodGet, "/test", nil)

	w := runMiddleware(t, svc.RequireAdminAuth(), req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", w.Code, w.Body.String())
	}
}

func TestRequireAdminAuth_ExpiredToken(t *testing.T) {
	t.Parallel()
	svc := newTestAuthService(t)
	injectAdminToken(svc, "admin-expired", time.Now().Add(-time.Second))

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("Authorization", "Bearer admin-expired")

	w := runMiddleware(t, svc.RequireAdminAuth(), req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", w.Code, w.Body.String())
	}

	// 验证过期 token 已从内存中删除
	tokenHash := model.HashToken("admin-expired")
	svc.tokensMux.RLock()
	_, stillExists := svc.validTokens[tokenHash]
	svc.tokensMux.RUnlock()
	if stillExists {
		t.Fatal("expected expired admin token to be deleted from memory")
	}
}

func TestRequireAdminAuth_NoBearerPrefix(t *testing.T) {
	t.Parallel()
	svc := newTestAuthService(t)
	injectAdminToken(svc, "admin-token", time.Now().Add(time.Hour))

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("Authorization", "admin-token") // 没有 Bearer 前缀

	w := runMiddleware(t, svc.RequireAdminAuth(), req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", w.Code, w.Body.String())
	}
}

func TestRequireAPIAuth_HashDirectMatch(t *testing.T) {
	t.Parallel()
	svc := newTestAuthService(t)
	injectAPIToken(svc, "plaintext-token", 0, 10)

	// 计算hash，用hash值作为Bearer token发送
	hash := model.HashToken("plaintext-token")
	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("Authorization", "Bearer "+hash)

	w := runMiddleware(t, svc.RequireAPIAuth(), req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	// 验证 context 中的 token_hash 和 token_id
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if got, ok := resp["token_hash"].(string); !ok || got != hash {
		t.Fatalf("expected token_hash=%s, got=%v", hash, resp["token_hash"])
	}
	if got, ok := resp["token_id"].(float64); !ok || int64(got) != 10 {
		t.Fatalf("expected token_id=10, got=%v", resp["token_id"])
	}
}

func TestRequireAPIAuth_HashExpired(t *testing.T) {
	t.Parallel()
	svc := newTestAuthService(t)
	expiredAt := time.Now().Add(-time.Hour).UnixMilli()
	injectAPIToken(svc, "expired-plain", expiredAt, 20)

	// 用hash值作为Bearer token发送
	hash := model.HashToken("expired-plain")
	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("Authorization", "Bearer "+hash)

	w := runMiddleware(t, svc.RequireAPIAuth(), req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", w.Code, w.Body.String())
	}

	// 验证响应包含 "token expired"
	var resp map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp["error"] != "token expired" {
		t.Fatalf("expected 'token expired' error, got: %s", resp["error"])
	}

	// 验证懒惰删除：hash应已从内存中移除
	svc.authTokensMux.RLock()
	_, stillExists := svc.authTokens[hash]
	svc.authTokensMux.RUnlock()
	if stillExists {
		t.Fatal("expected expired token to be lazily deleted from memory")
	}
}

// TestRequireAPIAuth_TokenPriority 验证 token 提取优先级（Bearer > X-API-Key > x-goog-api-key > query）
func TestRequireAPIAuth_TokenPriority(t *testing.T) {
	t.Parallel()
	svc := newTestAuthService(t)
	injectAPIToken(svc, "bearer-token", 0, 1)

	// 同时设置 Bearer 和 X-API-Key，Bearer 应优先
	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("Authorization", "Bearer bearer-token")
	req.Header.Set("X-API-Key", "wrong-key")

	w := runMiddleware(t, svc.RequireAPIAuth(), req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 (Bearer should take priority), got %d: %s", w.Code, w.Body.String())
	}
}

func TestTokenRPMHTTPAdmissionAndReload(t *testing.T) {
	srv := newInMemoryServer(t)
	token := &model.AuthToken{Token: model.HashToken("rpm-http"), Description: "RPM", IsActive: true, MaxConcurrency: 1, RPMLimit: 1}
	if err := srv.store.CreateAuthToken(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	if err := srv.authService.ReloadAuthTokens(); err != nil {
		t.Fatal(err)
	}
	clock := &channelRPMFakeClock{now: time.Unix(1000, 0)}
	srv.authService.tokenRPMLimiter = newRPMLimiter(clock.Now)
	engine := gin.New()
	srv.SetupRoutes(engine)
	request := func(method, path, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader("{"))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		return w
	}
	for _, path := range []string{"/v1/models", "/v1beta/models", "/v1/responses"} {
		if w := request(http.MethodGet, path, "rpm-http"); w.Code == http.StatusTooManyRequests {
			t.Fatalf("read/handshake route consumed RPM: %s", path)
		}
	}
	if w := request(http.MethodPost, "/v1/unsupported", "rpm-http"); w.Code == http.StatusTooManyRequests {
		t.Fatal("unsupported route counted")
	}
	if w := request(http.MethodPost, "/v1/chat/completions", "wrong-key"); w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong key status=%d", w.Code)
	}
	// A token concurrency rejection must leave the RPM slot available.
	releaseToken, _, _, ok := srv.authService.acquireTokenConcurrencySlot(token.Token)
	if !ok {
		t.Fatal("could not hold token slot")
	}
	w := request(http.MethodPost, "/v1/chat/completions", "rpm-http")
	releaseToken()
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("concurrency rejection status=%d", w.Code)
	}
	w = request(http.MethodPost, "/v1/chat/completions", "rpm-http")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("admitted invalid body status=%d body=%s", w.Code, w.Body.String())
	}
	clock.Advance(500 * time.Millisecond)
	assertTokenRPMHTTPError(t, request(http.MethodPost, "/v1/messages/count_tokens", "rpm-http"), 60)
	// Changing the limit is immediate, preserving previous admissions.
	setLimit := func(limit int) {
		token.RPMLimit = limit
		if err := srv.store.UpdateAuthToken(context.Background(), token); err != nil {
			t.Fatal(err)
		}
		if err := srv.authService.ReloadAuthTokens(); err != nil {
			t.Fatal(err)
		}
	}
	setLimit(2)
	if w = request(http.MethodPost, "/v1/embeddings", "rpm-http"); w.Code != http.StatusBadRequest {
		t.Fatalf("raised limit status=%d", w.Code)
	}
	setLimit(1)
	assertTokenRPMHTTPError(t, request(http.MethodPost, "/v1/images/generations", "rpm-http"), 60)
	setLimit(0)
	if w = request(http.MethodPost, "/v1/alpha/search", "rpm-http"); w.Code != http.StatusBadRequest {
		t.Fatalf("disabled limit status=%d", w.Code)
	}
	setLimit(1)
	assertTokenRPMHTTPError(t, request(http.MethodPost, "/v1beta/models/gemini:generateContent", "rpm-http"), 60)
	clock.Advance(60 * time.Second)
	if w = request(http.MethodPost, "/v1/messages", "rpm-http"); w.Code != http.StatusBadRequest {
		t.Fatalf("recovered status=%d", w.Code)
	}
	// Rejection must release the token concurrency slot as well.
	assertTokenRPMHTTPError(t, request(http.MethodPost, "/v1/completions", "rpm-http"), 60)
}

func assertTokenRPMHTTPError(t testing.TB, w *httptest.ResponseRecorder, seconds int) {
	t.Helper()
	var body struct {
		Error struct{ Type, Code, Message string } `json:"error"`
	}
	mustUnmarshalJSON(t, w.Body.Bytes(), &body)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != fmt.Sprint(seconds) ||
		body.Error.Type != "rate_limit_error" || body.Error.Code != "token_rpm_exceeded" || body.Error.Message == "" {
		t.Fatalf("RPM response: status=%d retry-after=%s body=%s", w.Code, w.Header().Get("Retry-After"), w.Body.String())
	}
}

func TestTokenRPMGlobalConcurrencyCancellationDoesNotCount(t *testing.T) {
	srv := newInMemoryServerWithSettings(t, map[string]string{"max_concurrency": "1"})
	token := &model.AuthToken{Token: model.HashToken("rpm-global"), Description: "RPM", IsActive: true, RPMLimit: 1}
	if err := srv.store.CreateAuthToken(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	if err := srv.authService.ReloadAuthTokens(); err != nil {
		t.Fatal(err)
	}
	engine := gin.New()
	srv.SetupRoutes(engine)
	release, err := srv.acquireConcurrencySlotForContext(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader("{")).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer rpm-global")
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	release()
	if w.Code != StatusClientClosedRequest {
		t.Fatalf("cancelled wait status=%d body=%s", w.Code, w.Body.String())
	}
	req = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader("{"))
	req.Header.Set("Authorization", "Bearer rpm-global")
	w = httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("cancelled wait consumed RPM: %d %s", w.Code, w.Body.String())
	}
}
