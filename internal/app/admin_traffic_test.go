package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"ccLoad/internal/model"
	"ccLoad/internal/storage"
	"ccLoad/internal/traffic"

	"github.com/gin-gonic/gin"
)

/**
 * @brief 流量接口测试的网页会话。
 */
const (
	trafficAdminSession = "traffic-admin-session" ///< 管理员会话。
	trafficOwnerSession = "traffic-owner-session" ///< owner 令牌的网页会话。
)

/**
 * @brief 挂载生产路由并预置两个令牌、三个渠道当日流量的测试环境。
 */
type trafficTestEnv struct {
	server  *Server
	router  *gin.Engine
	today   time.Time ///< 当日本地零点，预置流量所在分钟。
	started time.Time ///< 已登记的采集起点。
	owner   int64     ///< 持有网页会话的令牌。
	other   int64     ///< 另一个令牌，其数据对 owner 不可见。
	alpha   int64     ///< owner 使用的渠道。
	bravo   int64     ///< 仅 other 使用的渠道。
	gone    int64     ///< owner 使用过、之后删除的渠道。
}

/**
 * @brief 创建测试环境。
 * @param t 测试上下文
 * @param showChannels 令牌用户是否可见渠道
 * @return 采集起点为一年前、当日已有流量与峰值的环境
 */
func newTrafficTestEnv(t *testing.T, showChannels bool) *trafficTestEnv {
	t.Helper()
	ctx := context.Background()
	env := &trafficTestEnv{today: beginningOfDay(time.Now())}
	startDay := env.today.AddDate(-1, 0, 0)
	env.started = startDay.Add(10 * time.Hour) // 采集起点不在零点，整段早于它的查询不能补出当日的桶
	// 在建服务前登记采集起点，服务启动时的登记不会覆盖它
	env.server = newInMemoryServerWithCustomStore(t, func(store storage.Store) storage.Store {
		if _, err := store.EnsureTrafficCollectionStart(ctx, env.started); err != nil {
			t.Fatalf("EnsureTrafficCollectionStart: %v", err)
		}
		return store
	})
	store := env.server.store

	channel := func(name string) int64 {
		cfg, err := store.CreateConfig(ctx, &model.Config{
			Name: name, URLs: model.ChannelURLs{{URL: "https://" + name + ".example"}}, Priority: 10,
			Enabled: true, ModelEntries: []model.ModelEntry{{Model: "gpt"}},
		})
		if err != nil {
			t.Fatalf("CreateConfig: %v", err)
		}
		return cfg.ID
	}
	env.alpha, env.bravo, env.gone = channel("alpha-channel"), channel("secret-channel"), channel("gone-channel")

	token := func(description string) int64 {
		authToken := &model.AuthToken{Token: model.HashToken(description), Description: description, IsActive: true, CreatedAt: time.Now()}
		if err := store.CreateAuthToken(ctx, authToken); err != nil {
			t.Fatalf("CreateAuthToken: %v", err)
		}
		return authToken.ID
	}
	env.owner, env.other = token("owner-token"), token("other-token")

	minute := env.today.Unix()
	point := func(channelID, tokenID int64, requestModel, forwardModel, protocol, source string, bytes model.TrafficBytes) model.TrafficPoint {
		return model.TrafficPoint{MinuteAt: minute, Bytes: bytes, Dims: model.TrafficDims{
			ChannelID: channelID, AuthTokenID: tokenID, RequestModel: requestModel,
			ForwardModel: forwardModel, Protocol: protocol, Source: source,
		}}
	}
	peak := func(kind model.TrafficScopeKind, id string, in, out int64) model.TrafficPeakPoint {
		return model.TrafficPeakPoint{MinuteAt: minute, Scope: model.TrafficScope{Kind: kind, ID: id}, Peak: model.TrafficPeak{In: in, Out: out}}
	}
	id := func(value int64) string { return strconv.FormatInt(value, 10) }
	err := store.AddTrafficBatch(ctx, model.TrafficBatch{
		Points: []model.TrafficPoint{
			point(0, env.owner, "gpt", "", "openai", model.LogSourceProxy, model.TrafficBytes{ClientIn: 100, ClientOut: 200}),
			point(env.alpha, env.owner, "gpt", "gpt-up", "openai", model.LogSourceProxy, model.TrafficBytes{UpstreamIn: 300, UpstreamOut: 100}),
			point(env.gone, env.owner, "gpt", "gpt-old", "openai", model.LogSourceProxy, model.TrafficBytes{UpstreamIn: 30, UpstreamOut: 10}),
			point(0, env.other, "secret-model", "", "anthropic", model.LogSourceProxy, model.TrafficBytes{ClientIn: 1000, ClientOut: 2000}),
			point(env.bravo, env.other, "secret-model", "secret-forward", "anthropic", model.LogSourceProxy, model.TrafficBytes{UpstreamIn: 3000, UpstreamOut: 1000}),
			// 手动测试不归属任何令牌
			point(env.bravo, 0, "secret-model", "secret-forward", "anthropic", model.LogSourceManualTest, model.TrafficBytes{UpstreamIn: 7, UpstreamOut: 5}),
		},
		Peaks: []model.TrafficPeakPoint{
			peak(model.TrafficScopeGlobal, "", 9000, 8000),
			peak(model.TrafficScopeToken, id(env.owner), 400, 300),
			peak(model.TrafficScopeToken, id(env.other), 4000, 3000),
			peak(model.TrafficScopeChannel, id(env.alpha), 310, 110),
			peak(model.TrafficScopeRequestModel, "gpt", 420, 320),
			peak(model.TrafficScopeForwardModel, "gpt-up", 330, 130),
		},
		Names: []model.TrafficEntityName{{Kind: model.TrafficScopeChannel, ID: env.gone, Name: "gone-channel"}},
	})
	if err != nil {
		t.Fatalf("AddTrafficBatch: %v", err)
	}
	if err := store.DeleteConfig(ctx, env.gone); err != nil {
		t.Fatalf("DeleteConfig: %v", err)
	}

	auth := env.server.authService
	injectAdminToken(auth, trafficAdminSession, time.Now().Add(time.Hour))
	auth.apiTokenLoginEnabled = true
	auth.apiTokenShowChannels = showChannels
	injectAPIToken(auth, "traffic-owner-key", 0, env.owner)
	sessionHash := model.HashToken(trafficOwnerSession)
	auth.tokensMux.Lock()
	auth.validTokens[sessionHash] = model.WebSession{TokenHash: sessionHash, Role: model.WebRoleAPIToken, AuthTokenID: env.owner, ExpiresAt: time.Now().Add(time.Hour)}
	auth.tokensMux.Unlock()

	env.router = gin.New()
	env.server.SetupRoutes(env.router)
	return env
}

/**
 * @brief 以指定会话请求流量接口。
 * @param t 测试上下文
 * @param session 网页会话，空串表示未登录
 * @param path /dashboard/traffic/ 之后的路径与查询串
 * @return 响应记录
 */
func (env *trafficTestEnv) get(t *testing.T, session, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := newRequest(http.MethodGet, "/dashboard/traffic/"+path, nil)
	if session != "" {
		req.Header.Set("Authorization", "Bearer "+session)
	}
	return serveHTTP(t, env.router, req)
}

/**
 * @brief 请求流量接口并解出成功响应的数据。
 * @tparam T 数据类型
 * @param t 测试上下文
 * @param env 测试环境
 * @param session 网页会话
 * @param path /dashboard/traffic/ 之后的路径与查询串
 * @return data 字段
 */
func getTraffic[T any](t *testing.T, env *trafficTestEnv, session, path string) T {
	t.Helper()
	w := env.get(t, session, path)
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s status=%d: %s", path, w.Code, w.Body.String())
	}
	return mustParseAPIResponse[T](t, w.Body.Bytes()).Data
}

/**
 * @brief 历史接口响应中测试关心的字段。
 */
type trafficHistoryBody struct {
	Since         int64                      `json:"since"`                 ///< 请求时段起点，Unix 秒。
	Until         int64                      `json:"until"`                 ///< 请求时段终点，Unix 秒。
	Granularity   string                     `json:"granularity"`           ///< 实际采用的趋势粒度。
	Granularities []string                   `json:"granularities"`         ///< 该时段可选的粒度。
	Downgraded    bool                       `json:"downgraded"`            ///< 请求的粒度是否被降级。
	StartedAt     int64                      `json:"collection_started_at"` ///< 采集起点，Unix 秒。
	CoveredSince  int64                      `json:"covered_since"`         ///< 实际覆盖起点，Unix 秒。
	CoveredUntil  int64                      `json:"covered_until"`         ///< 实际覆盖终点，Unix 秒。
	Totals        model.TrafficBytes         `json:"totals"`                ///< 时段合计。
	Series        []model.TrafficSeriesPoint `json:"series"`                ///< 趋势时间桶。
	Peak          struct {
		Available bool  `json:"available"` ///< 当前筛选组合是否有峰值。
		In        int64 `json:"in"`        ///< 入站峰值，字节每秒。
		Out       int64 `json:"out"`       ///< 出站峰值，字节每秒。
	} `json:"peak"` ///< 时段内的秒级峰值。
}

/**
 * @brief 管理员看到全局四方向合计与补零后的小时趋势。
 * @param t 测试上下文
 */
func TestTrafficHistoryReportsGlobalTotalsAndTrend(t *testing.T) {
	env := newTrafficTestEnv(t, false)
	got := getTraffic[trafficHistoryBody](t, env, trafficAdminSession, "history?range=today")

	want := model.TrafficBytes{ClientIn: 1100, ClientOut: 2200, UpstreamIn: 3337, UpstreamOut: 1115}
	if got.Totals != want {
		t.Fatalf("totals=%+v, want %+v", got.Totals, want)
	}
	if got.Granularity != "hour" || got.Downgraded || !slices.Equal(got.Granularities, []string{"hour", "day"}) {
		t.Fatalf("granularity=%q downgraded=%v granularities=%v", got.Granularity, got.Downgraded, got.Granularities)
	}
	// 趋势覆盖时段内每个小时，零流量小时显式为零
	if len(got.Series) < 1 || got.Series[0].At != env.today.Unix() || got.Series[0].Bytes != want {
		t.Fatalf("series=%+v", got.Series)
	}
	for _, bucket := range got.Series[1:] {
		if bucket.Bytes != (model.TrafficBytes{}) {
			t.Fatalf("unexpected traffic in later bucket: %+v", bucket)
		}
	}
	if got.Since != env.today.Unix() || got.CoveredSince != env.today.Unix() || got.StartedAt != env.started.Unix() {
		t.Fatalf("since=%d covered_since=%d started=%d", got.Since, got.CoveredSince, got.StartedAt)
	}
}

/**
 * @brief 构造自定义时段的查询参数。
 * @param since 起点
 * @param until 终点
 * @return range、start_time、end_time 查询串
 */
func trafficRange(since, until time.Time) string {
	return fmt.Sprintf("range=custom&start_time=%d&end_time=%d", since.UnixMilli(), until.UnixMilli())
}

/**
 * @brief 超出分钟汇总留存期的时段扩展到整日并只提供按天粒度。
 * @param t 测试上下文
 */
func TestTrafficHistoryFallsBackToDaysBeyondMinuteRetention(t *testing.T) {
	env := newTrafficTestEnv(t, false)
	oldDay := env.today.AddDate(0, 0, -120)

	got := getTraffic[trafficHistoryBody](t, env, trafficAdminSession,
		"history?granularity=hour&"+trafficRange(oldDay.Add(10*time.Hour), oldDay.Add(13*time.Hour)))
	if got.Granularity != "day" || !got.Downgraded || !slices.Equal(got.Granularities, []string{"day"}) {
		t.Fatalf("granularity=%q downgraded=%v granularities=%v", got.Granularity, got.Downgraded, got.Granularities)
	}
	// 分钟汇总已过期，只能按整日统计，生效时段相应扩大
	if got.Since != oldDay.Unix() || got.Until != oldDay.AddDate(0, 0, 1).Unix()-1 {
		t.Fatalf("window=[%d, %d], want whole day of %d", got.Since, got.Until, oldDay.Unix())
	}
	if len(got.Series) != 1 || got.Series[0].At != oldDay.Unix() {
		t.Fatalf("series=%+v", got.Series)
	}

	recent := getTraffic[trafficHistoryBody](t, env, trafficAdminSession,
		"history?granularity=day&"+trafficRange(env.today.AddDate(0, 0, -89), env.today))
	if recent.Downgraded || recent.Granularity != "day" || !slices.Equal(recent.Granularities, []string{"hour", "day"}) {
		t.Fatalf("recent=%q downgraded=%v granularities=%v", recent.Granularity, recent.Downgraded, recent.Granularities)
	}
	if len(recent.Series) != 89 {
		t.Fatalf("recent series has %d days, want 89", len(recent.Series))
	}
}

/**
 * @brief 采集起点之前的时段没有时间桶，区别于已采集的零流量。
 * @param t 测试上下文
 */
func TestTrafficHistoryDistinguishesUncollectedPeriods(t *testing.T) {
	env := newTrafficTestEnv(t, false)
	startDay := beginningOfDay(env.started)

	straddling := getTraffic[trafficHistoryBody](t, env, trafficAdminSession,
		"history?"+trafficRange(env.started.AddDate(0, 0, -5), env.started.AddDate(0, 0, 2)))
	// 时段早于分钟留存期，终点收在所在整日的最后一秒
	if straddling.CoveredSince != env.started.Unix() || straddling.CoveredUntil != startDay.AddDate(0, 0, 3).Unix()-1 {
		t.Fatalf("covered=[%d, %d], started=%d", straddling.CoveredSince, straddling.CoveredUntil, env.started.Unix())
	}
	if len(straddling.Series) != 3 || straddling.Series[0].At != startDay.Unix() {
		t.Fatalf("series must start at the collection start day: %+v", straddling.Series)
	}

	before := getTraffic[trafficHistoryBody](t, env, trafficAdminSession,
		"history?"+trafficRange(env.started.AddDate(0, 0, -5), env.started.AddDate(0, 0, -2)))
	if before.CoveredSince != 0 || before.CoveredUntil != 0 || before.Series == nil || len(before.Series) != 0 {
		t.Fatalf("uncollected range: covered=[%d, %d] series=%+v", before.CoveredSince, before.CoveredUntil, before.Series)
	}
}

/**
 * @brief 非法的查询参数返回 400。
 * @param t 测试上下文
 */
func TestTrafficHistoryRejectsUnknownParameters(t *testing.T) {
	env := newTrafficTestEnv(t, false)
	for _, query := range []string{"granularity=minute", "model_view=upstream", "channel_id=abc", "channel_id=0", "auth_token_id=-1"} {
		if w := env.get(t, trafficAdminSession, "history?"+query); w.Code != http.StatusBadRequest {
			t.Fatalf("%s status=%d, want 400: %s", query, w.Code, w.Body.String())
		}
	}
}

/**
 * @brief 令牌用户无法通过参数读到其他令牌的数据。
 * @param t 测试上下文
 */
func TestTrafficHistoryForcesTokenUsersToTheirOwnToken(t *testing.T) {
	env := newTrafficTestEnv(t, true)
	own := model.TrafficBytes{ClientIn: 100, ClientOut: 200, UpstreamIn: 330, UpstreamOut: 110}
	for _, query := range []string{"", "&auth_token_id=" + strconv.FormatInt(env.other, 10), "&auth_token_id=abc", "&auth_token_id=0"} {
		got := getTraffic[trafficHistoryBody](t, env, trafficOwnerSession, "history?range=today"+query)
		if got.Totals != own {
			t.Fatalf("query %q totals=%+v, want %+v", query, got.Totals, own)
		}
	}
	// 只被其他令牌使用的渠道与模型对本令牌没有任何数据
	for _, query := range []string{"&channel_id=" + strconv.FormatInt(env.bravo, 10), "&model=secret-model", "&model_view=forward&model=secret-forward"} {
		got := getTraffic[trafficHistoryBody](t, env, trafficOwnerSession, "history?range=today"+query)
		if got.Totals != (model.TrafficBytes{}) {
			t.Fatalf("query %q leaked totals=%+v", query, got.Totals)
		}
	}
}

/**
 * @brief 隐藏渠道时渠道筛选被清除、转发模型视图被拒绝。
 * @param t 测试上下文
 */
func TestTrafficHistoryHidesChannelsFromRestrictedTokenUsers(t *testing.T) {
	env := newTrafficTestEnv(t, false)
	got := getTraffic[trafficHistoryBody](t, env, trafficOwnerSession, "history?range=today&channel_id="+strconv.FormatInt(env.alpha, 10))
	if want := (model.TrafficBytes{ClientIn: 100, ClientOut: 200, UpstreamIn: 330, UpstreamOut: 110}); got.Totals != want {
		t.Fatalf("channel filter must be ignored: totals=%+v, want %+v", got.Totals, want)
	}
	for _, query := range []string{"model_view=forward", "model_view=forward&model=gpt-up"} {
		if w := env.get(t, trafficOwnerSession, "history?"+query); w.Code != http.StatusForbidden {
			t.Fatalf("%s status=%d, want 403: %s", query, w.Code, w.Body.String())
		}
	}
}

/**
 * @brief 四个流量接口都要求登录。
 * @param t 测试上下文
 */
func TestTrafficEndpointsRequireLogin(t *testing.T) {
	env := newTrafficTestEnv(t, true)
	for _, path := range []string{"history", "realtime", "ranking?group_by=protocol", "filter-options"} {
		if w := env.get(t, "", path); w.Code != http.StatusUnauthorized {
			t.Fatalf("%s status=%d, want 401: %s", path, w.Code, w.Body.String())
		}
	}
}

/**
 * @brief 峰值只在筛选恰为一个统计范围时可用。
 * @param t 测试上下文
 */
func TestTrafficHistoryPeakRequiresExactlyOneScope(t *testing.T) {
	env := newTrafficTestEnv(t, true)
	hidden := newTrafficTestEnv(t, false)
	id := func(value int64) string { return strconv.FormatInt(value, 10) }
	for _, tt := range []struct {
		name      string
		env       *trafficTestEnv
		session   string
		query     string
		available bool
		in, out   int64
	}{
		{"global", env, trafficAdminSession, "", true, 9000, 8000},
		{"all dimensions", env, trafficAdminSession, "&protocol=all&source=all", true, 9000, 8000},
		{"channel", env, trafficAdminSession, "&channel_id=" + id(env.alpha), true, 310, 110},
		{"request model", env, trafficAdminSession, "&model=gpt", true, 420, 320},
		{"forward model", env, trafficAdminSession, "&model_view=forward&model=gpt-up", true, 330, 130},
		{"token", env, trafficAdminSession, "&auth_token_id=" + id(env.other), true, 4000, 3000},
		{"channel and model", env, trafficAdminSession, "&model=gpt&channel_id=" + id(env.alpha), false, 0, 0},
		{"protocol", env, trafficAdminSession, "&protocol=openai", false, 0, 0},
		{"source", env, trafficAdminSession, "&source=proxy", false, 0, 0},
		{"own token", env, trafficOwnerSession, "", true, 400, 300},
		{"own token and model", env, trafficOwnerSession, "&model=gpt", false, 0, 0},
		{"own token and channel", env, trafficOwnerSession, "&channel_id=" + id(env.alpha), false, 0, 0},
		{"own token, hidden channel ignored", hidden, trafficOwnerSession, "&channel_id=" + id(hidden.alpha), true, 400, 300},
		{"deleted channel and token", env, trafficAdminSession, "&channel_id=" + id(env.gone) + "&auth_token_id=" + id(env.owner), false, 0, 0},
	} {
		got := getTraffic[trafficHistoryBody](t, tt.env, tt.session, "history?range=today"+tt.query).Peak
		if got.Available != tt.available || got.In != tt.in || got.Out != tt.out {
			t.Errorf("%s: peak=%+v, want {%v %d %d}", tt.name, got, tt.available, tt.in, tt.out)
		}
	}
	// 渠道删除后，组合筛选仍能查到它的历史流量
	totals := getTraffic[trafficHistoryBody](t, env, trafficAdminSession,
		"history?range=today&channel_id="+id(env.gone)+"&auth_token_id="+id(env.owner)).Totals
	if want := (model.TrafficBytes{UpstreamIn: 30, UpstreamOut: 10}); totals != want {
		t.Errorf("deleted channel and token: totals=%+v, want %+v", totals, want)
	}
}

/**
 * @brief 两个渠道各发 1 MB：不同秒发送时全局出站峰值为 8 Mbps，同一秒发送时为 16 Mbps。
 * @param t 测试上下文
 */
func TestTrafficHistoryPeakSumsChannelsSendingInTheSameSecond(t *testing.T) {
	const mb = 1_000_000
	for _, tt := range []struct {
		name string
		gap  time.Duration
		want int64 // 字节每秒
	}{
		{"different seconds", time.Second, mb},
		{"same second", 0, 2 * mb},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := newTrafficTestEnv(t, true)
			now := env.today
			recorder := traffic.NewRecorder(func() time.Time { return now })
			request := recorder.NewRequest(traffic.RequestInfo{Source: model.LogSourceProxy})
			request.SetModel("gpt")
			request.Attempt(env.alpha, "alpha-channel", "gpt").AddUpstreamOut(mb)
			now = now.Add(tt.gap)
			request.Attempt(env.bravo, "secret-channel", "gpt").AddUpstreamOut(mb)
			request.Done()
			if err := env.server.store.AddTrafficBatch(context.Background(), recorder.Take()); err != nil {
				t.Fatalf("AddTrafficBatch: %v", err)
			}

			got := getTraffic[trafficHistoryBody](t, env, trafficAdminSession, "history?range=today").Peak
			if !got.Available || got.Out != tt.want {
				t.Fatalf("peak=%+v, want out=%d", got, tt.want)
			}
		})
	}
}

/**
 * @brief 排行接口响应中测试关心的字段。
 */
type trafficRankingBody struct {
	GroupBy     string                 `json:"group_by"`    ///< 实际采用的排行维度。
	Totals      model.TrafficBytes     `json:"totals"`      ///< 筛选范围合计。
	Denominator model.TrafficBytes     `json:"denominator"` ///< 占比分母。
	Rows        []model.TrafficRankRow `json:"rows"`        ///< 排行行。
}

/**
 * @brief 各排行维度的分组、已删除渠道名称与占比分母。
 * @param t 测试上下文
 */
func TestTrafficRankingGroupsAndDenominators(t *testing.T) {
	env := newTrafficTestEnv(t, true)
	id := func(value int64) string { return strconv.FormatInt(value, 10) }
	bytes := func(clientIn, clientOut, upstreamIn, upstreamOut int64) model.TrafficBytes {
		return model.TrafficBytes{ClientIn: clientIn, ClientOut: clientOut, UpstreamIn: upstreamIn, UpstreamOut: upstreamOut}
	}
	row := func(key, name string, amount model.TrafficBytes) model.TrafficRankRow {
		return model.TrafficRankRow{Key: key, Name: name, Bytes: amount}
	}
	all, upstreamOnly := bytes(1100, 2200, 3337, 1115), bytes(0, 0, 3337, 1115)
	gone := row(id(env.gone), "gone-channel", bytes(0, 0, 30, 10))
	gone.Deleted = true
	for _, tt := range []struct {
		groupBy     string
		denominator model.TrafficBytes
		rows        []model.TrafficRankRow
	}{
		{"channel", upstreamOnly, []model.TrafficRankRow{
			row(id(env.bravo), "secret-channel", bytes(0, 0, 3007, 1005)),
			row(id(env.alpha), "alpha-channel", bytes(0, 0, 300, 100)),
			gone,
		}},
		{"token", all, []model.TrafficRankRow{
			row(id(env.other), "other-token", bytes(1000, 2000, 3000, 1000)),
			row(id(env.owner), "owner-token", bytes(100, 200, 330, 110)),
		}},
		{"request_model", all, []model.TrafficRankRow{
			row("secret-model", "secret-model", bytes(1000, 2000, 3007, 1005)),
			row("gpt", "gpt", bytes(100, 200, 330, 110)),
		}},
		{"forward_model", upstreamOnly, []model.TrafficRankRow{
			row("secret-forward", "secret-forward", bytes(0, 0, 3007, 1005)),
			row("gpt-up", "gpt-up", bytes(0, 0, 300, 100)),
			row("gpt-old", "gpt-old", bytes(0, 0, 30, 10)),
		}},
		{"protocol", all, []model.TrafficRankRow{
			row("anthropic", "anthropic", bytes(1000, 2000, 3007, 1005)),
			row("openai", "openai", bytes(100, 200, 330, 110)),
		}},
	} {
		got := getTraffic[trafficRankingBody](t, env, trafficAdminSession, "ranking?range=today&group_by="+tt.groupBy)
		if got.GroupBy != tt.groupBy || got.Totals != all || got.Denominator != tt.denominator || !slices.Equal(got.Rows, tt.rows) {
			t.Errorf("%s: %+v, want denominator=%+v rows=%+v", tt.groupBy, got, tt.denominator, tt.rows)
		}
	}

	own := getTraffic[trafficRankingBody](t, env, trafficOwnerSession, "ranking?range=today&group_by=channel&auth_token_id="+id(env.other))
	wantRows := []model.TrafficRankRow{row(id(env.alpha), "alpha-channel", bytes(0, 0, 300, 100)), gone}
	if own.Totals != bytes(100, 200, 330, 110) || own.Denominator != bytes(0, 0, 330, 110) || !slices.Equal(own.Rows, wantRows) {
		t.Errorf("token user channel ranking: %+v", own)
	}
}

/**
 * @brief 越权或未知的排行维度被拒绝。
 * @param t 测试上下文
 */
func TestTrafficRankingRejectsForbiddenGroups(t *testing.T) {
	env := newTrafficTestEnv(t, false)
	for _, tt := range []struct {
		session, groupBy string
		status           int
	}{
		{trafficOwnerSession, "token", http.StatusForbidden},
		{trafficOwnerSession, "channel", http.StatusForbidden},
		{trafficOwnerSession, "forward_model", http.StatusForbidden},
		{trafficOwnerSession, "request_model", http.StatusOK},
		{trafficAdminSession, "source", http.StatusBadRequest},
		{trafficAdminSession, "", http.StatusBadRequest},
	} {
		if w := env.get(t, tt.session, "ranking?group_by="+tt.groupBy); w.Code != tt.status {
			t.Errorf("%s group_by=%q status=%d, want %d: %s", tt.session, tt.groupBy, w.Code, tt.status, w.Body.String())
		}
	}
}

/**
 * @brief 筛选项按登录身份裁剪，空维度为 []。
 * @param t 测试上下文
 */
func TestTrafficFilterOptionsFollowIdentity(t *testing.T) {
	shown, hidden := newTrafficTestEnv(t, true), newTrafficTestEnv(t, false)
	entity := func(id int64, name string) model.TrafficEntity { return model.TrafficEntity{ID: id, Name: name} }
	gone := func(env *trafficTestEnv) model.TrafficEntity {
		return model.TrafficEntity{ID: env.gone, Name: "gone-channel", Deleted: true}
	}
	for _, tt := range []struct {
		name    string
		env     *trafficTestEnv
		session string
		want    model.TrafficFilterOptions
	}{
		{"admin", shown, trafficAdminSession, model.TrafficFilterOptions{
			Channels:      []model.TrafficEntity{entity(shown.alpha, "alpha-channel"), entity(shown.bravo, "secret-channel"), gone(shown)},
			Tokens:        []model.TrafficEntity{entity(shown.owner, "owner-token"), entity(shown.other, "other-token")},
			RequestModels: []string{"gpt", "secret-model"}, ForwardModels: []string{"gpt-old", "gpt-up", "secret-forward"},
			Protocols: []string{"anthropic", "openai"}, Sources: []string{"manual_test", "proxy"},
		}},
		{"token with channels", shown, trafficOwnerSession, model.TrafficFilterOptions{
			Channels:      []model.TrafficEntity{entity(shown.alpha, "alpha-channel"), gone(shown)},
			RequestModels: []string{"gpt"}, ForwardModels: []string{"gpt-old", "gpt-up"},
			Protocols: []string{"openai"}, Sources: []string{"proxy"},
		}},
		{"token without channels", hidden, trafficOwnerSession, model.TrafficFilterOptions{
			RequestModels: []string{"gpt"}, Protocols: []string{"openai"}, Sources: []string{"proxy"},
		}},
	} {
		got := getTraffic[model.TrafficFilterOptions](t, tt.env, tt.session, "filter-options?range=today")
		// 空维度必须是 []，nil 表示响应里出现了 null
		if got.Channels == nil || got.Tokens == nil || got.ForwardModels == nil {
			t.Errorf("%s: null option list: %+v", tt.name, got)
		}
		if !slices.Equal(got.Channels, tt.want.Channels) || !slices.Equal(got.Tokens, tt.want.Tokens) ||
			!slices.Equal(got.RequestModels, tt.want.RequestModels) || !slices.Equal(got.ForwardModels, tt.want.ForwardModels) ||
			!slices.Equal(got.Protocols, tt.want.Protocols) || !slices.Equal(got.Sources, tt.want.Sources) {
			t.Errorf("%s: %+v, want %+v", tt.name, got, tt.want)
		}
	}
}

/**
 * @brief 实时接口响应中测试关心的字段。
 */
type trafficRealtimeBody struct {
	StartedAt  int64               `json:"collection_started_at"` ///< 采集起点，Unix 秒。
	CurveSince int64               `json:"curve_since"`           ///< 曲线首点时刻，Unix 秒。
	Curve      []model.TrafficPeak `json:"curve"`                 ///< 逐秒速率，字节每秒。
	TodayPeak  model.TrafficPeak   `json:"today_peak"`            ///< 今日秒级峰值。
	Today      model.TrafficBytes  `json:"today"`                 ///< 今日合计。
}

/**
 * @brief 实时曲线来自内存记账器，今日峰值取库内与内存的较大者。
 * @param t 测试上下文
 */
func TestTrafficRealtimeMergesMemoryAndStorage(t *testing.T) {
	env := newTrafficTestEnv(t, false)
	record := func(tokenID int64, add func(*traffic.Request)) {
		request := env.server.traffic.NewRequest(traffic.RequestInfo{AuthTokenID: tokenID, Protocol: "openai", Source: model.LogSourceProxy})
		add(request)
		request.Done()
	}
	record(env.owner, func(q *traffic.Request) { q.AddClientIn(5000) })
	record(env.other, func(q *traffic.Request) { q.AddClientOut(20000) })

	// 曲线只含完整的秒，等记账所在秒结束
	read := func(session string, wantIn, wantOut int64) trafficRealtimeBody {
		deadline := time.Now().Add(3 * time.Second)
		for {
			got := getTraffic[trafficRealtimeBody](t, env, session, "realtime")
			var in, out int64
			for _, second := range got.Curve {
				in, out = in+second.In, out+second.Out
			}
			if in == wantIn && out == wantOut {
				return got
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s curve sum in=%d out=%d, want %d/%d", session, in, out, wantIn, wantOut)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	admin := read(trafficAdminSession, 5000, 20000)
	if len(admin.Curve) != 300 || admin.CurveSince == 0 || admin.StartedAt != env.started.Unix() {
		t.Fatalf("curve=%d since=%d started=%d", len(admin.Curve), admin.CurveSince, admin.StartedAt)
	}
	// 接收方向库内峰值更大，发送方向内存峰值更大
	if want := (model.TrafficPeak{In: 9000, Out: 20000}); admin.TodayPeak != want {
		t.Fatalf("admin today_peak=%+v, want %+v", admin.TodayPeak, want)
	}
	if want := (model.TrafficBytes{ClientIn: 1100, ClientOut: 2200, UpstreamIn: 3337, UpstreamOut: 1115}); admin.Today != want {
		t.Fatalf("admin today=%+v, want %+v", admin.Today, want)
	}

	owner := read(trafficOwnerSession, 5000, 0)
	if want := (model.TrafficPeak{In: 5000, Out: 300}); owner.TodayPeak != want {
		t.Fatalf("owner today_peak=%+v, want %+v", owner.TodayPeak, want)
	}
	if want := (model.TrafficBytes{ClientIn: 100, ClientOut: 200, UpstreamIn: 330, UpstreamOut: 110}); owner.Today != want {
		t.Fatalf("owner today=%+v, want %+v", owner.Today, want)
	}
}

/**
 * @brief 任何参数组合都不向令牌用户暴露其他令牌或隐藏的渠道信息。
 * @param t 测试上下文
 */
func TestTrafficResponsesNeverExposeOtherTokensOrHiddenChannels(t *testing.T) {
	others := []string{"other-token", "secret-channel", "secret-forward", "secret-model"}
	for _, tt := range []struct {
		showChannels bool
		secrets      []string
	}{
		{true, others},
		{false, append([]string{"alpha-channel", "gone-channel", "gpt-up", "gpt-old"}, others...)},
	} {
		env := newTrafficTestEnv(t, tt.showChannels)
		paths := []string{"realtime", "filter-options?range=today"}
		for _, extra := range []string{
			"", "&auth_token_id=" + strconv.FormatInt(env.other, 10), "&channel_id=" + strconv.FormatInt(env.bravo, 10),
			"&protocol=anthropic", "&source=manual_test", "&model=secret-model", "&model_view=forward&model=secret-forward",
			"&granularity=day",
		} {
			paths = append(paths, "history?range=today"+extra)
			for _, groupBy := range []string{"channel", "token", "request_model", "forward_model", "protocol"} {
				paths = append(paths, "ranking?range=today&group_by="+groupBy+extra)
			}
		}
		for _, path := range paths {
			body := env.get(t, trafficOwnerSession, path).Body.String()
			for _, secret := range tt.secrets {
				if strings.Contains(body, secret) {
					t.Errorf("show_channels=%v %s exposes %q: %s", tt.showChannels, path, secret, body)
				}
			}
		}
	}
}
