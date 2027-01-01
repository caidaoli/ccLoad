package codebuddyauth

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"ccLoad/internal/util"
)

/**
 * @brief Personal check-in billing paths and safe messages for inconclusive outcomes.
 */
const (
	checkinStatusPath       = "/v2/billing/meter/checkin-activity-status"                                          ///< Primary status path for both editions.
	legacyCheckinStatusPath = "/billing/meter/checkin-activity-status"                                             ///< International status fallback after HTTP 404.
	dailyCheckinPath        = "/v2/billing/meter/daily-checkin"                                                    ///< Claim path for both editions; never retried on another path.
	checkinStatusUnknown    = "Check-in activity status could not be confirmed; no claim was sent."                ///< Status query did not authorize a claim.
	checkinClaimUnknown     = "The check-in claim may have been processed; verify its status before trying again." ///< A dispatched claim lacked a definitive reply.
)

/**
 * @brief Safe result of a personal check-in operation or status query.
 */
type CheckinResult struct {
	Status  string   `json:"status"`            ///< Claim outcome or availability state; available is status-query only.
	Reward  *float64 `json:"reward,omitempty"`  ///< Credited points from a confirmed claim; nil if not reported.
	Streak  *int     `json:"streak,omitempty"`  ///< Reported consecutive days; nil if not reported.
	Message string   `json:"message,omitempty"` ///< Safe explanation without raw upstream text.
}

/**
 * @brief Query personal check-in availability without sending a claim.
 * @param ctx Request context; cancellation stops the status query and any fallback.
 * @param credential Account credentials and edition.
 * @return Available only for an active campaign with an explicitly unclaimed reward; unknown when status cannot be confirmed.
 * @return Nil for known outcomes or incomplete status data; a safe error on transport or upstream rejection, with APIError for HTTP responses.
 */
func (s *Service) CheckinStatus(ctx context.Context, credential *Credential) (CheckinResult, error) {
	if credential.EnterpriseID != "" {
		return ineligibleCheckin(), nil
	}
	return s.checkinStatus(ctx, credential, credential.IsInternational())
}

/**
 * @brief Resolve check-in status on the selected edition's billing endpoint.
 * @param ctx Request context for the complete status query.
 * @param credential Personal credential used to authenticate the status query.
 * @param intl Whether to use the international framework and HTTP 404 fallback.
 * @return Availability or an explanation of why no claim should be sent.
 * @return Nil for known outcomes or incomplete status data; a safe error on transport or upstream rejection.
 */
func (s *Service) checkinStatus(ctx context.Context, credential *Credential, intl bool) (CheckinResult, error) {
	reply, err := s.checkinRequest(ctx, credential, intl, checkinStatusPath)
	if intl && reply.status == http.StatusNotFound {
		reply, err = s.checkinRequest(ctx, credential, intl, legacyCheckinStatusPath)
	}
	unknown := CheckinResult{Status: "unknown", Message: checkinStatusUnknown}
	if reply.authRejected() {
		return checkinAuthFailure(reply)
	}
	if err != nil {
		if reply.status != 0 {
			return unknown, reply.apiError(unknown.Message)
		}
		return unknown, err
	}
	if result, ok := reply.recognizedOutcome(); ok {
		return result, nil
	}
	if !reply.successfulHTTP() || reply.code != nil && *reply.code != 0 {
		return unknown, reply.apiError(unknown.Message)
	}
	if !reply.confirmed() {
		return unknown, nil
	}

	var active, checked *bool
	if intl {
		active = checkinField(reply.data, jsonCheckinBool, "active")
		checked = checkinField(reply.data, jsonCheckinBool, "today_checked_in", "todayCheckedIn")
	} else {
		active = checkinField(reply.data, domesticCheckinBool, "activity_online_status", "activityOnlineStatus", "online", "active")
		checked = checkinField(reply.data, domesticCheckinBool, "checked_in", "checkedIn", "is_checked_in", "isCheckedIn", "signed", "is_signed", "today_checked_in", "todayCheckedIn")
	}
	switch {
	case checked != nil && *checked:
		return CheckinResult{Status: "already_checked", Streak: reply.streak(), Message: "Today's check-in was already claimed."}, nil
	case active != nil && !*active:
		return CheckinResult{Status: "inactive", Message: "The check-in campaign is not active."}, nil
	case active != nil && *active && checked != nil && !*checked:
		return CheckinResult{Status: "available", Streak: reply.streak()}, nil
	default:
		return unknown, nil
	}
}

/**
 * @brief Claim the personal daily reward, directly for domestic accounts and only after confirmed availability for international accounts.
 * @param ctx Request context; cancellation stops any remaining steps.
 * @param credential Account credentials and edition; enterprise accounts are ineligible without an upstream request.
 * @return Claim outcome with any confirmed reward or streak; unknown after an ambiguous claim must be reconciled before retrying.
 * @return Nil for recognized outcomes; a safe error for rejection or uncertainty, with APIError for HTTP responses or the callback error if preparation fails.
 * @note International claims invoke BeforeInternationalClaim after the status check and before dispatch.
 */
func (s *Service) DailyCheckin(ctx context.Context, credential *Credential) (CheckinResult, error) {
	if credential.EnterpriseID != "" {
		return ineligibleCheckin(), nil
	}
	intl := credential.IsInternational()
	if intl {
		result, err := s.checkinStatus(ctx, credential, true)
		if err != nil || result.Status != "available" {
			return result, err
		}
	}
	reply, err := s.checkinRequest(ctx, credential, intl, dailyCheckinPath)
	if !reply.attempted {
		return CheckinResult{Status: "failed", Message: "The check-in claim was not sent."}, err
	}
	if reply.authRejected() {
		return checkinAuthFailure(reply)
	}
	if result, ok := reply.recognizedOutcome(); ok {
		return result, nil
	}
	if reply.confirmed() {
		return CheckinResult{Status: "success", Reward: reply.reward(intl), Streak: reply.streak()}, nil
	}
	if reply.rejectedHTTP() || reply.successfulHTTP() && reply.code != nil && *reply.code != 0 {
		result := CheckinResult{Status: "failed", Message: "The provider rejected the check-in claim."}
		return result, reply.apiError(result.Message)
	}
	result := CheckinResult{Status: "unknown", Message: checkinClaimUnknown}
	if reply.status != 0 {
		return result, reply.apiError(result.Message)
	}
	return result, err
}

/**
 * @brief Explain why an account cannot use personal check-in.
 * @return Ineligible outcome without any credited reward.
 */
func ineligibleCheckin() CheckinResult {
	return CheckinResult{Status: "ineligible", Message: "This account is not eligible for personal check-in."}
}

/**
 * @brief Report a credential rejection without exposing the upstream message.
 * @param reply Parsed provider response with HTTP or business authorization status.
 * @return Failed check-in result with a safe explanation.
 * @return APIError normalized to HTTP 401 for callers handling credential rejection.
 */
func checkinAuthFailure(reply checkinReply) (CheckinResult, error) {
	result := CheckinResult{Status: "failed", Message: "The provider rejected the check-in credentials."}
	return result, reply.apiError(result.Message)
}

/**
 * @brief Internal reply used to distinguish provider rejection from a potentially committed claim.
 */
type checkinReply struct {
	status     int                        ///< HTTP status; zero if no response arrived.
	attempted  bool                       ///< Whether the HTTP client was invoked after claim preparation.
	code       *int                       ///< Business code; nil if absent or invalid.
	message    string                     ///< Raw provider reason used only for internal classification.
	data       map[string]json.RawMessage ///< Provider billing data object; nil when absent or invalid.
	hasError   bool                       ///< Whether the envelope contains an explicit error.
	retryAfter time.Time                  ///< Retry-After deadline; zero when absent or invalid.
}

/**
 * @brief Check whether the provider acknowledged the HTTP request.
 * @return True for HTTP 2xx; does not indicate business success.
 */
func (r checkinReply) successfulHTTP() bool { return r.status >= 200 && r.status < 300 }

/**
 * @brief Identify client errors that definitively reject a claim.
 * @return True for HTTP 4xx except timeout; an HTTP timeout may follow a committed claim.
 */
func (r checkinReply) rejectedHTTP() bool {
	return r.status >= 400 && r.status < 500 && r.status != http.StatusRequestTimeout
}

/**
 * @brief Check for a valid successful billing envelope rather than treating HTTP success as a claim confirmation.
 * @return True if the HTTP response and provider data both confirm business success.
 */
func (r checkinReply) confirmed() bool {
	return r.successfulHTTP() && r.code != nil && *r.code == 0 && !r.hasError && r.data != nil
}

/**
 * @brief Identify expired or rejected CodeBuddy credentials.
 * @return True for HTTP 401 or business code 12153 on an otherwise decisive HTTP response.
 */
func (r checkinReply) authRejected() bool {
	return r.status == http.StatusUnauthorized ||
		(r.successfulHTTP() || r.rejectedHTTP()) && r.code != nil && *r.code == 12153
}

/**
 * @brief Build a safe API error for a rejected or inconclusive billing response.
 * @param message Fixed explanation chosen locally; never raw provider text.
 * @return Error with HTTP status, known business code and any Retry-After deadline.
 */
func (r checkinReply) apiError(message string) *APIError {
	status := r.status
	if r.authRejected() {
		status = http.StatusUnauthorized
	}
	err := &APIError{Status: status, Message: message, retryAfter: r.retryAfter}
	if r.code != nil {
		err.Code = *r.code
	}
	return err
}

/**
 * @brief Recognize duplicate, ineligible and inactive business outcomes across provider versions.
 * @return Confirmed outcome, or the zero result when no known outcome matches.
 * @return True when the caller should use the returned business outcome rather than treating it as a generic rejection.
 */
func (r checkinReply) recognizedOutcome() (CheckinResult, bool) {
	if !r.successfulHTTP() && !r.rejectedHTTP() {
		return CheckinResult{}, false
	}
	var code int
	if r.code != nil {
		code = *r.code
	}
	// A legacy 10001 response is overloaded, so its code alone is never a
	// duplicate. Only recognize affirmative wording, and only on eligible HTTP responses.
	message := strings.ToLower(r.message)
	switch {
	case code == 1002:
		return ineligibleCheckin(), true
	case code == 1003 || code == 12302:
		return CheckinResult{Status: "inactive", Message: "The check-in campaign is not active."}, true
	case (r.successfulHTTP() || r.status == http.StatusBadRequest || r.status == http.StatusConflict) &&
		(code == 1001 || duplicateCheckinMessage(message)):
		return CheckinResult{Status: "already_checked", Streak: r.streak(), Message: "Today's check-in was already claimed."}, true
	case containsCheckinText(message, "活动未开启", "活动已过期", "无此活动", "activity is offline"):
		return CheckinResult{Status: "inactive", Message: "The check-in campaign is not active."}, true
	case containsCheckinText(message, "企业账号", "enterprise account") &&
		containsCheckinText(message, "不支持", "没有个人", "not support", "not eligible"):
		return ineligibleCheckin(), true
	default:
		return CheckinResult{}, false
	}
}

/**
 * @brief Identify affirmative already-claimed wording in responses with an overloaded business code.
 * @param message Lowercase provider message used only for classification.
 * @return True for explicit replay confirmation without negative or uncertain wording.
 */
func duplicateCheckinMessage(message string) bool {
	return !containsCheckinText(message, "失败", "未能", "可能", "未签到", "未领取", "是否", "failed", "unable", "not ", "might ", "may ", "whether") &&
		containsCheckinText(message, "已签到", "已领取", "already claimed", "already checked in", "already checked-in")
}

/**
 * @brief Match known provider message markers without exposing the original text.
 * @param message Lowercase provider message to classify.
 * @param markers Known status markers in the original locale.
 * @return True if any marker is present.
 */
func containsCheckinText(message string, markers ...string) bool {
	for _, marker := range markers {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

/**
 * @brief Send one authenticated billing POST on the selected edition without following redirects.
 * @param ctx Request context; bounded to the provider's billing timeout.
 * @param c Personal account credential, excluding its refresh token from the request.
 * @param intl Whether to use the fixed WorkBuddy international origin and its framework headers.
 * @param path Billing status or claim path.
 * @return Response metadata, including whether the request was attempted even when there is no reply.
 * @return Nil for a decoded response, otherwise a safe request error or the pre-claim callback error.
 */
func (s *Service) checkinRequest(ctx context.Context, c *Credential, intl bool, path string) (reply checkinReply, err error) {
	if err := ctx.Err(); err != nil {
		return reply, err
	}
	var baseURL string
	timeout := 30 * time.Second
	if intl {
		baseURL = WorkBuddyBaseURL
		timeout = 20 * time.Second
	} else {
		baseURL = s.billingBaseURL()
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+path, strings.NewReader("{}"))
	if err != nil {
		return reply, errors.New("invalid CodeBuddy check-in endpoint")
	}
	if !intl {
		ApplySourceHeadersForBaseURL(req.Header, baseURL)
	}
	ApplyBillingHeaders(req.Header, c)
	if intl {
		requestID, err := uuid.NewV7()
		if err != nil {
			return reply, errors.New("could not generate a WorkBuddy check-in request ID")
		}
		req.Header.Set("Accept", "application/json, text/plain, */*")
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		req.Header.Set("X-Product", "SaaS")
		req.Header.Set("X-Request-ID", hex.EncodeToString(requestID[:]))
		req.Header.Set("User-Agent", "workbuddy-ai/5.12.5 WorkBuddy/5.12.5 CLI/2.181.0")
	}
	client := *s.Client
	// Do not replay a claim or send authenticated requests to a redirected origin.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if intl && path == dailyCheckinPath && s.BeforeInternationalClaim != nil {
		if err := s.BeforeInternationalClaim(ctx); err != nil {
			return reply, err
		}
	}
	reply.attempted = true
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return reply, ctx.Err()
		}
		return reply, errors.New("CodeBuddy check-in request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	reply.status = resp.StatusCode
	reply.retryAfter, _ = util.ParseRetryAfter(resp.Header, time.Now())
	const maxBody = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return reply, errors.New("could not read CodeBuddy check-in response")
	}
	var envelope map[string]json.RawMessage
	if len(raw) > maxBody || json.Unmarshal(raw, &envelope) != nil || envelope == nil {
		return reply, errors.New("invalid CodeBuddy check-in response")
	}
	_ = json.Unmarshal(envelope["data"], &reply.data)
	reply.code = checkinField(envelope, checkinInteger, "code")
	reply.message = checkinMessage(envelope)
	reply.hasError = len(envelope["error"]) > 0 && string(envelope["error"]) != "null"
	if reply.code == nil || *reply.code == 0 {
		// Business errors can be nested under data or error.
		var problem map[string]json.RawMessage
		_ = json.Unmarshal(envelope["error"], &problem)
		for _, node := range []map[string]json.RawMessage{problem, reply.data} {
			if code := checkinField(node, checkinInteger, "code"); code != nil && *code >= 1000 {
				reply.code = code
				reply.message = cmp.Or(checkinMessage(node), reply.message)
				break
			}
		}
	}
	return reply, nil
}

/**
 * @brief Read a reason from supported provider envelope fields for classification only.
 * @param fields Provider response fields.
 * @return First non-empty reason, or an empty string when none is present.
 */
func checkinMessage(fields map[string]json.RawMessage) string {
	for _, key := range []string{"message", "msg", "displayMsg", "error_description", "error"} {
		if text := checkinText(fields[key]); text != "" {
			return text
		}
	}
	return ""
}

/**
 * @brief Read the provider's consecutive check-in day count across both editions.
 * @return Reported streak, or nil when it is missing or invalid.
 */
func (r checkinReply) streak() *int {
	return checkinField(r.data, checkinInteger, "continuous_days", "continuousDays", "continuous_checkin_days", "streak_days", "streakDays", "streak", "serial_days", "cumulative_days", "cumulativeDays")
}

/**
 * @brief Determine credited points from a confirmed claim.
 * @param intl Whether international daily and bonus credit can substitute for the direct amount.
 * @return Actual credited points; nil when no valid amount was reported.
 */
func (r checkinReply) reward(intl bool) *float64 {
	if !intl {
		return checkinField(r.data, checkinNumber, "points", "credit", "reward_points", "rewardPoints", "daily_points")
	}
	direct := checkinField(r.data, checkinNumber, "credit", "points")
	if direct != nil && *direct > 0 {
		return direct
	}
	daily := checkinField(r.data, checkinNumber, "daily_credit", "dailyCredit")
	bonus := checkinField(r.data, checkinNumber, "bonus_credit", "bonusCredit")
	switch {
	case daily == nil && bonus == nil:
		return direct
	case daily == nil:
		return bonus
	case bonus == nil:
		return daily
	default:
		total := *daily + *bonus
		if math.IsInf(total, 0) {
			return nil
		}
		return &total
	}
}

/**
 * @brief Read the first parseable spelling of an optional provider field.
 * @tparam T Normalized field value type.
 * @param fields Provider billing fields.
 * @param parse Decoder that rejects missing or invalid values.
 * @param keys Field aliases in descending order of preference.
 * @return Parsed value, or nil when no alias has a valid value.
 */
func checkinField[T any](fields map[string]json.RawMessage, parse func(json.RawMessage) (T, bool), keys ...string) *T {
	for _, key := range keys {
		if raw := fields[key]; len(raw) != 0 {
			if value, ok := parse(raw); ok {
				return &value
			}
		}
	}
	return nil
}

/**
 * @brief Require explicit JSON booleans for international status flags.
 * @param raw Raw provider field value.
 * @return Boolean flag value; false if invalid.
 * @return True only when a JSON boolean was present.
 */
func jsonCheckinBool(raw json.RawMessage) (bool, bool) {
	switch string(raw) {
	case "true":
		return true, true
	case "false":
		return false, true
	default:
		return false, false
	}
}

/**
 * @brief Interpret domestic billing status flags, including the legacy 0/1 representation.
 * @param raw Raw provider field value.
 * @return Boolean flag value; false if invalid.
 * @return True only when the field explicitly indicates either state.
 */
func domesticCheckinBool(raw json.RawMessage) (bool, bool) {
	switch checkinNumericText(raw) {
	case "true", "1":
		return true, true
	case "false", "0":
		return false, true
	default:
		return false, false
	}
}

/**
 * @brief Read a provider string without coercing a non-string field.
 * @param raw Raw provider field value.
 * @return Trimmed text, or an empty string for missing or invalid text.
 */
func checkinText(raw json.RawMessage) string {
	if len(raw) == 0 || raw[0] != '"' {
		return ""
	}
	var value string
	_ = json.Unmarshal(raw, &value)
	return strings.TrimSpace(value)
}

/**
 * @brief Interpret a checked non-empty field as a literal or a legacy string value.
 * @param raw Non-empty raw provider field value.
 * @return Unquoted, trimmed string or raw literal text.
 */
func checkinNumericText(raw json.RawMessage) string {
	if raw[0] == '"' {
		return checkinText(raw)
	}
	return string(raw)
}

/**
 * @brief Read a non-negative business code or streak without rounding fractions.
 * @param raw Non-empty raw provider field value.
 * @return Integer value; disregard if parsing fails.
 * @return True when a non-negative integer fits the local billing result type.
 */
func checkinInteger(raw json.RawMessage) (int, bool) {
	value, err := strconv.Atoi(checkinNumericText(raw))
	return value, err == nil && value >= 0
}

/**
 * @brief Read the exact credited quantity as representable in the check-in result.
 * @param raw Non-empty raw provider field value.
 * @return Number in points; disregard if parsing fails.
 * @return True when the quantity is finite and non-negative.
 */
func checkinNumber(raw json.RawMessage) (float64, bool) {
	value, err := strconv.ParseFloat(checkinNumericText(raw), 64)
	return value, err == nil && value >= 0 && !math.IsInf(value, 0)
}
