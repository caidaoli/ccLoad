package cooldown

import (
	"context"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"ccLoad/internal/model"
)

/**
 * @brief 成功响应只启用显式匹配当前 2xx 及正文的规则，并保留规则顺序与优先级
 * @param t 测试上下文
 */
func TestSuccessResponseDetectionRules(t *testing.T) {
	rules := &model.CooldownDetectionRules{Rules: []model.CooldownDetectionRule{
		{Enabled: true, Name: "implicit status", Priority: 0, MessagePattern: "quota"},
		{Enabled: true, Name: "status only", Priority: 1, StatusCodes: []int{200}},
		{Enabled: false, Name: "disabled", Priority: 2, StatusCodes: []int{200}, MessagePattern: "quota"},
		{Enabled: true, Name: "other status", Priority: 3, StatusCodes: []int{201, 500}, MessagePattern: "quota"},
		{Enabled: true, Name: "first eligible", Priority: 7, StatusCodes: []int{500, 200}, MessagePattern: "quota"},
		{Enabled: true, Name: "second eligible", Priority: 5, StatusCodes: []int{200, 299}, MessagePattern: "balance"},
	}}
	tests := []struct {
		name       string
		rules      *model.CooldownDetectionRules
		statusCode int
		want       []model.CooldownDetectionRule
	}{
		{name: "nil rules", statusCode: 200},
		{name: "empty rules", rules: &model.CooldownDetectionRules{}, statusCode: 200},
		{name: "before success range", rules: rules, statusCode: 199},
		{name: "after success range", rules: rules, statusCode: 300},
		{name: "error status", rules: rules, statusCode: 500},
		{name: "no eligible rule", rules: rules, statusCode: 204},
		{name: "success rules retain order", rules: rules, statusCode: 200, want: []model.CooldownDetectionRule{rules.Rules[4], rules.Rules[5]}},
		{name: "different success status", rules: rules, statusCode: 201, want: []model.CooldownDetectionRule{rules.Rules[3]}},
		{name: "last success status", rules: rules, statusCode: 299, want: []model.CooldownDetectionRule{rules.Rules[5]}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := SuccessResponseDetectionRules(tt.rules, tt.statusCode)
			if tt.want == nil {
				if got != nil {
					t.Fatalf("SuccessResponseDetectionRules() = %+v, want nil", got)
				}
				return
			}
			if got == nil || !reflect.DeepEqual(got.Rules, tt.want) {
				t.Fatalf("SuccessResponseDetectionRules() = %+v, want %+v", got, tt.want)
			}
			got.Rules[0].Priority = 99
			if rules.Rules[3].Priority != 3 || rules.Rules[4].Priority != 7 || rules.Rules[5].Priority != 5 {
				t.Fatal("returned rule slice must be independent of the configured slice")
			}
		})
	}
}

func TestNormalizeCooldownDetectionRules_SortsAndRenumbersPriority(t *testing.T) {
	rules := &model.CooldownDetectionRules{Rules: []model.CooldownDetectionRule{
		{
			Enabled: true, Name: "Status cooldown", Priority: 20, StatusCodes: []int{429, 400},
			Scope: model.CooldownScopeChannel, Mode: model.CooldownModeFixed, CooldownSeconds: 60,
		},
		{
			Enabled: true, Name: "  Quota cooldown  ", Priority: 5, MessagePattern: "quota",
			Scope: model.CooldownScopeKey, Mode: model.CooldownModeFixed, CooldownSeconds: 30,
		},
	}}

	if err := NormalizeCooldownDetectionRules(rules); err != nil {
		t.Fatalf("NormalizeCooldownDetectionRules() error = %v", err)
	}
	if got, want := rules.Rules[0].MessagePattern, "quota"; got != want {
		t.Fatalf("first sorted rule message_pattern = %q, want %q", got, want)
	}
	if got, want := rules.Rules[0].Name, "Quota cooldown"; got != want {
		t.Fatalf("first sorted rule name = %q, want %q", got, want)
	}
	if got, want := rules.Rules[0].Priority, 0; got != want {
		t.Fatalf("first normalized priority = %d, want %d", got, want)
	}
	if got, want := rules.Rules[1].Priority, 1; got != want {
		t.Fatalf("second normalized priority = %d, want %d", got, want)
	}
	if got, want := rules.Rules[1].StatusCodes, []int{400, 429}; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("status codes = %#v, want %#v", got, want)
	}
}

func TestNormalizeCooldownDetectionRules_RejectsInvalidDynamicCapture(t *testing.T) {
	rules := &model.CooldownDetectionRules{Rules: []model.CooldownDetectionRule{{
		Enabled: true, Name: "Invalid capture", Priority: 0, StatusCodes: []int{429}, MessagePattern: `reset at (?P<until>.+)`,
		Scope: model.CooldownScopeChannel, Mode: model.CooldownModeResetTime,
		TimeCapture: "missing", TimeLayout: "2006-01-02 15:04:05", Timezone: "Asia/Shanghai",
	}}}

	err := NormalizeCooldownDetectionRules(rules)
	if err == nil || !strings.Contains(err.Error(), "time_capture") {
		t.Fatalf("NormalizeCooldownDetectionRules() error = %v, want time_capture validation error", err)
	}
}

func TestEvaluateCooldownDetectionRules_FirstMatchWins(t *testing.T) {
	rules := &model.CooldownDetectionRules{Rules: []model.CooldownDetectionRule{
		{
			Enabled: true, Name: "Key cooldown", Priority: 0, StatusCodes: []int{429},
			Scope: model.CooldownScopeKey, Mode: model.CooldownModeFixed, CooldownSeconds: 90,
		},
		{
			Enabled: true, Name: "Channel cooldown", Priority: 1, StatusCodes: []int{429}, MessagePattern: "monthly limit",
			Scope: model.CooldownScopeChannel, Mode: model.CooldownModeFixed, CooldownSeconds: 3600,
		},
	}}
	if err := NormalizeCooldownDetectionRules(rules); err != nil {
		t.Fatalf("NormalizeCooldownDetectionRules() error = %v", err)
	}
	now := time.Date(2026, time.July, 23, 9, 0, 0, 0, time.UTC)
	evaluation := EvaluateCooldownDetectionRules(rules, DetectionInput{
		StatusCode: 429,
		ErrorBody:  []byte(`{"error":{"code":"AccountQuotaExceeded","message":"monthly limit"}}`),
	}, now)
	if !evaluation.Actionable || evaluation.Scope != model.CooldownScopeKey || evaluation.Priority != 0 {
		t.Fatalf("evaluation = %+v, want first key rule", evaluation)
	}
	if got, want := evaluation.CooldownUntil, now.Add(90*time.Second); !got.Equal(want) {
		t.Fatalf("CooldownUntil = %v, want %v", got, want)
	}
}

/**
 * @brief 普通 HTTP 错误按纯文本正文或结构化错误文案匹配冷却规则。
 * @param t 测试上下文。
 */
func TestEvaluateCooldownDetectionRules_PlainTextError(t *testing.T) {
	const message = "您当前时间周期Token数已用完，请换个时间使用"
	rules := &model.CooldownDetectionRules{Rules: []model.CooldownDetectionRule{{
		Enabled: true, Name: "Token limit", MessagePattern: "Token",
		Scope: model.CooldownScopeChannel, Mode: model.CooldownModeFixed, CooldownSeconds: 60,
	}}}
	now := time.Date(2026, time.July, 23, 9, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name        string ///< 上游响应场景。
		status      int    ///< 原始 HTTP 状态码。
		body        string ///< 原始响应正文。
		wantMessage string ///< 参与规则匹配的文案。
	}{
		{"plain text error", 429, message, message},
		{"structured error", 429, `{"error":{"message":"` + message + `"}}`, message},
		{"unrelated JSON field", 429, `{"details":"` + message + `"}`, ""},
		{"JSON string", 429, `"` + message + `"`, ""},
		{"unrecognized success body", 200, `{"message":"` + message, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := EvaluateCooldownDetectionRules(rules, DetectionInput{StatusCode: tt.status, ErrorBody: []byte(tt.body)}, now)
			if got.Message != tt.wantMessage || got.Actionable != (tt.wantMessage != "") {
				t.Fatalf("message=%q, actionable=%t, want message=%q", got.Message, got.Actionable, tt.wantMessage)
			}
			if got.Actionable && !got.CooldownUntil.Equal(now.Add(time.Minute)) {
				t.Fatalf("cooldown until=%v, want %v", got.CooldownUntil, now.Add(time.Minute))
			}
		})
	}
}

func TestEvaluateCooldownDetectionRules_ParsesConfiguredResetTimeFormats(t *testing.T) {
	now := time.Date(2026, time.July, 23, 9, 0, 0, 0, time.UTC)
	want := now.Add(90 * time.Second)
	tests := []struct {
		name      string
		format    string
		capture   string
		layout    string
		timezone  string
		wantUntil time.Time
	}{
		{
			name:      "datetime",
			format:    model.CooldownTimeFormatDateTime,
			capture:   "2026-07-23 09:01:30",
			layout:    "2006-01-02 15:04:05",
			timezone:  "UTC",
			wantUntil: want,
		},
		{
			name:      "unix seconds",
			format:    model.CooldownTimeFormatUnix,
			capture:   strconv.FormatInt(want.Unix(), 10),
			wantUntil: want,
		},
		{
			name:      "unix milliseconds",
			format:    model.CooldownTimeFormatUnixMilliseconds,
			capture:   strconv.FormatInt(want.UnixMilli(), 10),
			wantUntil: want,
		},
		{
			name:      "duration seconds",
			format:    model.CooldownTimeFormatDurationSeconds,
			capture:   "90",
			wantUntil: want,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rules := &model.CooldownDetectionRules{Rules: []model.CooldownDetectionRule{{
				Enabled:        true,
				Name:           tt.name,
				Priority:       0,
				StatusCodes:    []int{429},
				MessagePattern: `reset (?P<reset_time>.+)`,
				Scope:          model.CooldownScopeChannel,
				Mode:           model.CooldownModeResetTime,
				TimeCapture:    "reset_time",
				TimeFormat:     tt.format,
				TimeLayout:     tt.layout,
				Timezone:       tt.timezone,
			}}}
			if err := NormalizeCooldownDetectionRules(rules); err != nil {
				t.Fatalf("NormalizeCooldownDetectionRules() error = %v", err)
			}

			evaluation := EvaluateCooldownDetectionRules(rules, DetectionInput{
				StatusCode: 429,
				ErrorBody:  fmt.Appendf(nil, `{"error":{"message":"reset %s"}}`, tt.capture),
			}, now)
			if !evaluation.Actionable {
				t.Fatalf("evaluation = %+v, want actionable", evaluation)
			}
			if got := evaluation.CooldownUntil; !got.Equal(tt.wantUntil) {
				t.Fatalf("CooldownUntil = %v, want %v", got, tt.wantUntil)
			}
		})
	}
}

func TestEvaluateCooldownDetectionRules_TimeOfDayUsesNextOccurrence(t *testing.T) {
	location, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("LoadLocation() error = %v", err)
	}
	rules := &model.CooldownDetectionRules{Rules: []model.CooldownDetectionRule{{
		Enabled: true, Name: "Daily availability", Priority: 0, StatusCodes: []int{403},
		MessagePattern: `可调用时段为：(?P<reset_time>\d{2}:\d{2})~`,
		Scope:          model.CooldownScopeChannel,
		Mode:           model.CooldownModeResetTime,
		TimeCapture:    "reset_time",
		TimeFormat:     model.CooldownTimeFormatTimeOfDay,
		TimeLayout:     "15:04",
		Timezone:       "Asia/Shanghai",
	}}}
	if err = NormalizeCooldownDetectionRules(rules); err != nil {
		t.Fatalf("NormalizeCooldownDetectionRules() error = %v", err)
	}

	tests := []struct {
		name      string
		now       time.Time
		wantUntil time.Time
	}{
		{
			name:      "before target uses today",
			now:       time.Date(2026, time.July, 29, 8, 30, 0, 0, location),
			wantUntil: time.Date(2026, time.July, 29, 9, 0, 0, 0, location),
		},
		{
			name:      "at target uses tomorrow",
			now:       time.Date(2026, time.July, 29, 9, 0, 0, 0, location),
			wantUntil: time.Date(2026, time.July, 30, 9, 0, 0, 0, location),
		},
		{
			name:      "after target uses tomorrow",
			now:       time.Date(2026, time.July, 29, 18, 0, 0, 0, location),
			wantUntil: time.Date(2026, time.July, 30, 9, 0, 0, 0, location),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			evaluation := EvaluateCooldownDetectionRules(rules, DetectionInput{
				StatusCode: 403,
				ErrorBody:  []byte(`{"error":{"message":"当前分组本时段不可调用，可调用时段为：09:00~18:00"}}`),
			}, tt.now)
			if !evaluation.Actionable {
				t.Fatalf("evaluation = %+v, want actionable", evaluation)
			}
			if got := evaluation.CooldownUntil; !got.Equal(tt.wantUntil) {
				t.Fatalf("CooldownUntil = %v, want %v", got, tt.wantUntil)
			}
		})
	}
}

func TestEvaluateCooldownDetectionRules_ParsesResetTimeAndFallsBackWhenInvalid(t *testing.T) {
	rules := &model.CooldownDetectionRules{Rules: []model.CooldownDetectionRule{{
		Enabled: true, Name: "Reset time", Priority: 0, StatusCodes: []int{429},
		MessagePattern: `reset at (?P<reset_time>\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2})`,
		Scope:          model.CooldownScopeChannel,
		Mode:           model.CooldownModeResetTime,
		TimeCapture:    "reset_time",
		TimeLayout:     "2006-01-02 15:04:05",
		Timezone:       "Asia/Shanghai",
	}}}
	if err := NormalizeCooldownDetectionRules(rules); err != nil {
		t.Fatalf("NormalizeCooldownDetectionRules() error = %v", err)
	}
	if got, want := rules.Rules[0].TimeFormat, model.CooldownTimeFormatDateTime; got != want {
		t.Fatalf("legacy time format = %q, want %q", got, want)
	}
	now := time.Date(2026, time.July, 23, 9, 0, 0, 0, time.UTC)

	valid := EvaluateCooldownDetectionRules(rules, DetectionInput{
		StatusCode: 429,
		ErrorBody:  []byte(`{"error":{"message":"limit will reset at 2026-07-24 08:30:00"}}`),
	}, now)
	if !valid.Actionable {
		t.Fatalf("valid reset evaluation = %+v, want actionable", valid)
	}
	want := time.Date(2026, time.July, 24, 8, 30, 0, 0, time.FixedZone("CST", 8*60*60))
	if !valid.CooldownUntil.Equal(want) {
		t.Fatalf("CooldownUntil = %v, want %v", valid.CooldownUntil, want)
	}
	if valid.Captures["reset_time"] != "2026-07-24 08:30:00" {
		t.Fatalf("captures = %#v", valid.Captures)
	}

	invalid := EvaluateCooldownDetectionRules(rules, DetectionInput{
		StatusCode: 429,
		ErrorBody:  []byte(`{"error":{"message":"limit will reset at 2020-01-01 00:00:00"}}`),
	}, now)
	if !invalid.Matched || invalid.Actionable || invalid.FallbackReason != "reset_time_not_future" {
		t.Fatalf("invalid reset evaluation = %+v, want matched non-actionable fallback", invalid)
	}
}

func TestHandleError_ConfiguredCooldownDetectionOverridesBuiltin(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()
	ctx := context.Background()
	cfg := createTestChannel(t, store, "configured-detection")
	manager := NewManager(store)

	before := time.Now()
	action := manager.HandleError(ctx, ErrorInput{
		ChannelID:  cfg.ID,
		KeyIndex:   NoKeyIndex,
		StatusCode: 406, // Built-in classification returns directly to the client.
		ErrorBody:  []byte(`{"error":{"code":"maintenance","message":"planned maintenance"}}`),
		CooldownDetectionRules: &model.CooldownDetectionRules{Rules: []model.CooldownDetectionRule{{
			Enabled: true, Name: "Maintenance", Priority: 0, StatusCodes: []int{406}, MessagePattern: "planned maintenance",
			Scope: model.CooldownScopeChannel, Mode: model.CooldownModeFixed, CooldownSeconds: 120,
		}}},
	})
	if action != ActionRetryChannel {
		t.Fatalf("HandleError() action = %v, want ActionRetryChannel", action)
	}
	updated, err := store.GetConfig(ctx, cfg.ID)
	if err != nil {
		t.Fatalf("GetConfig() error = %v", err)
	}
	until := time.Unix(updated.CooldownUntil, 0)
	if until.Before(before.Add(119*time.Second)) || until.After(time.Now().Add(121*time.Second)) {
		t.Fatalf("channel cooldown until = %v, want approximately two minutes after now", until)
	}
}

/**
 * @brief 已匹配的成功响应规则保持 Key 范围及截止时间，并遵守调用方确认的模型范围
 * @param t 测试上下文
 */
func TestHandleError_ReusesConfiguredDetection(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()
	ctx := context.Background()
	cfg := createTestChannel(t, store, "configured-success-detection")
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "test-key-0", KeyStrategy: model.KeyStrategySequential},
		{ChannelID: cfg.ID, KeyIndex: 1, APIKey: "test-key-1", KeyStrategy: model.KeyStrategySequential},
	}); err != nil {
		t.Fatalf("CreateAPIKeysBatch() error = %v", err)
	}
	rules := &model.CooldownDetectionRules{Rules: []model.CooldownDetectionRule{
		{
			Enabled: true, Name: "existing error rule", Priority: 0, MessagePattern: "quota",
			Scope: model.CooldownScopeChannel, Mode: model.CooldownModeFixed, CooldownSeconds: 3600,
		},
		{
			Enabled: true, Name: "success response rule", Priority: 1, StatusCodes: []int{200}, MessagePattern: "quota",
			Scope: model.CooldownScopeKey, Mode: model.CooldownModeFixed, CooldownSeconds: 120,
		},
	}}
	body := []byte(`{"error":{"message":"quota exhausted"}}`)
	evaluation := EvaluateCooldownDetectionRules(SuccessResponseDetectionRules(rules, 200), DetectionInput{
		StatusCode: 200,
		ErrorBody:  body,
	}, time.Now().Add(-10*time.Second).Truncate(time.Second))
	if !evaluation.Actionable || evaluation.Scope != model.CooldownScopeKey {
		t.Fatalf("success response evaluation = %+v, want actionable key rule", evaluation)
	}
	in := ErrorInput{
		ChannelID: cfg.ID, KeyIndex: 0, Model: "test-model", StatusCode: 502, UpstreamStatusCode: 200,
		ErrorBody: body, CooldownDetectionRules: rules, ConfiguredDetection: &evaluation,
	}
	manager := NewManager(store)
	if got := manager.DecideAction(ctx, in); got != ActionRetryKey {
		t.Fatalf("DecideAction() = %v, want ActionRetryKey", got)
	}
	if got := manager.HandleError(ctx, in); got != ActionRetryKey {
		t.Fatalf("HandleError() = %v, want ActionRetryKey", got)
	}
	key, err := store.GetAPIKey(ctx, cfg.ID, 0)
	if err != nil {
		t.Fatalf("GetAPIKey() error = %v", err)
	}
	if key.CooldownUntil != evaluation.CooldownUntil.Unix() {
		t.Fatalf("key cooldown = %v, want original deadline %v", time.Unix(key.CooldownUntil, 0), evaluation.CooldownUntil)
	}
	updated, err := store.GetConfig(ctx, cfg.ID)
	if err != nil {
		t.Fatalf("GetConfig() error = %v", err)
	}
	if updated.CooldownUntil != 0 {
		t.Fatalf("channel cooldown = %v, want no channel cooldown", updated.CooldownUntil)
	}
	in.ModelScoped = true
	if got := manager.DecideAction(ctx, in); got != ActionRetryModel {
		t.Fatalf("model-scoped DecideAction() = %v, want ActionRetryModel", got)
	}
}

/**
 * @brief 独立 Key 的 429 仍优先按自定义规则指定的范围和时长冷却。
 * @param t 测试上下文。
 */
func TestHandleError_ConfiguredCooldownDetectionStoresSelectedScope(t *testing.T) {
	tests := []struct {
		name       string
		scope      string
		model      string
		wantAction Action
	}{
		{name: "key", scope: model.CooldownScopeKey, wantAction: ActionRetryKey},
		{name: "model", scope: model.CooldownScopeModel, model: "test-model", wantAction: ActionRetryModel},
		{name: "channel", scope: model.CooldownScopeChannel, wantAction: ActionRetryChannel},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, cleanup := setupTestStore(t)
			defer cleanup()
			ctx := context.Background()
			cfg := createTestChannel(t, store, "configured-scope-"+tt.name)
			if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
				{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "key-0", KeyStrategy: model.KeyStrategySequential},
				{ChannelID: cfg.ID, KeyIndex: 1, APIKey: "key-1", KeyStrategy: model.KeyStrategySequential},
			}); err != nil {
				t.Fatalf("CreateAPIKeysBatch() error = %v", err)
			}
			if tt.scope == model.CooldownScopeModel {
				cfg.ModelEntries = append(cfg.ModelEntries, model.ModelEntry{Model: "other-model"})
				if _, err := store.UpdateConfig(ctx, cfg.ID, cfg); err != nil {
					t.Fatalf("UpdateConfig() error = %v", err)
				}
			}

			before := time.Now()
			action := NewManager(store).HandleError(ctx, ErrorInput{
				ChannelID:  cfg.ID,
				KeyIndex:   0,
				Model:      tt.model,
				StatusCode: 429,
				CooldownDetectionRules: &model.CooldownDetectionRules{Rules: []model.CooldownDetectionRule{{
					Enabled: true, Name: tt.name, Priority: 0, StatusCodes: []int{429},
					Scope: tt.scope, Mode: model.CooldownModeFixed, CooldownSeconds: 120,
				}}},
			})
			if action != tt.wantAction {
				t.Fatalf("HandleError() action = %v, want %v", action, tt.wantAction)
			}
			if tt.scope != model.CooldownScopeKey {
				if until, exists := getKeyCooldownUntil(ctx, store, cfg.ID, 0); exists {
					t.Fatalf("rule scope=%s, key cooldown=%v", tt.scope, until)
				}
			}

			switch tt.scope {
			case model.CooldownScopeKey:
				key, err := store.GetAPIKey(ctx, cfg.ID, 0)
				if err != nil {
					t.Fatalf("GetAPIKey() error = %v", err)
				}
				if time.Unix(key.CooldownUntil, 0).Before(before.Add(119 * time.Second)) {
					t.Fatalf("key cooldown = %v, want about two minutes after now", time.Unix(key.CooldownUntil, 0))
				}
			case model.CooldownScopeModel:
				cooldowns, err := store.GetAllModelCooldowns(ctx)
				if err != nil {
					t.Fatalf("GetAllModelCooldowns() error = %v", err)
				}
				if until := cooldowns[cfg.ID][tt.model]; until.Before(before.Add(119 * time.Second)) {
					t.Fatalf("model cooldown = %v, want about two minutes after now", until)
				}
			case model.CooldownScopeChannel:
				updated, err := store.GetConfig(ctx, cfg.ID)
				if err != nil {
					t.Fatalf("GetConfig() error = %v", err)
				}
				if until := time.Unix(updated.CooldownUntil, 0); until.Before(before.Add(119 * time.Second)) {
					t.Fatalf("channel cooldown = %v, want about two minutes after now", until)
				}
			}
		})
	}
}
