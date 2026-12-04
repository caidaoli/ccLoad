package antigravityauth

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"ccLoad/internal/oauthcost"
)

/**
 * @brief Verifies imported AICode billing metadata survives account credential refresh.
 * @param t Test context.
 */
func TestCredentialPreservesAICodeBillingOnRefresh(t *testing.T) {
	credential, err := ParseCredential([]byte(`{"type":"antigravity","access_token":"old-at","refresh_token":"old-grant","expired":"2026-12-03T03:00:00Z","auth_mode":"business_licensed_enterprise","quota_project":"projects/approved-project"}`))
	if err != nil {
		t.Fatal(err)
	}
	refreshed, err := credential.MergeRefresh(&Credential{AccessToken: "new-at", Expired: "2026-12-03T04:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.QuotaProject != "approved-project" || refreshed.AuthMode != AICodeAuthModeBusinessLicensedEnterprise {
		t.Fatalf("refreshed billing mode = %q, project = %q", refreshed.AuthMode, refreshed.QuotaProject)
	}
	if err := refreshed.ValidateAICodeRoute(BusinessAICodeAPIBaseURL); err != nil {
		t.Fatal(err)
	}
}

/**
 * @brief Cloud Code can discover a replacement for a local project, while AICode requires a real billing project.
 * @param t Test context.
 */
func TestParseCredentialRejectsLocalBillingProjects(t *testing.T) {
	const required = `"access_token":"at","refresh_token":"rt","expired":"2026-12-03T03:00:00Z"`
	for _, project := range []string{"outside-of-project", " Projects/DEFAULT-CLI-PROJECT ", "agy-sobi-project"} {
		t.Run(project, func(t *testing.T) {
			credential, err := ParseCredential(fmt.Appendf(nil, `{%s,"project_id":%q}`, required, project))
			if err != nil || credential.ProjectID != "" {
				t.Fatalf("local workspace project was not cleared: %v", err)
			}
			if _, err := ParseCredential(fmt.Appendf(nil, `{%s,"quota_project":%q}`, required, project)); err == nil {
				t.Fatal("accepted a local workspace as the billing project")
			}
		})
	}
}

/**
 * @brief Verifies whether cached credit snapshots can authorize spending.
 * @param t Test context.
 */
func TestCreditsAvailable(t *testing.T) {
	for _, tc := range []struct {
		name    string
		credits *Credits
		want    bool
	}{
		{"finite positive balance", &Credits{Balance: new(1.0), Minimum: new(0.0)}, true},
		{"at minimum", &Credits{Balance: new(1.0), Minimum: new(1.0)}, true},
		{"below minimum", &Credits{Balance: new(0.5), Minimum: new(1.0)}, false},
		{"zero balance", &Credits{Balance: new(0.0), Minimum: new(0.0)}, false},
		{"negative balance", &Credits{Balance: new(-1.0), Minimum: new(0.0)}, false},
		{"infinite balance", &Credits{Balance: new(math.Inf(1)), Minimum: new(0.0)}, false},
		{"NaN balance", &Credits{Balance: new(math.NaN()), Minimum: new(0.0)}, false},
		{"negative minimum", &Credits{Balance: new(1.0), Minimum: new(-1.0)}, false},
		{"infinite minimum", &Credits{Balance: new(1.0), Minimum: new(math.Inf(1))}, false},
		{"NaN minimum", &Credits{Balance: new(1.0), Minimum: new(math.NaN())}, false},
		{"stored snapshot without minimum", &Credits{Balance: new(1.0)}, false},
		{"rejected balance", &Credits{Balance: new(1.0), Minimum: new(0.0), UnavailableAt: 1}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.credits.Available(); got != tc.want {
				t.Errorf("Available()=%t, want %t", got, tc.want)
			}
		})
	}
}

func TestParseCredentialAndRefreshMerge(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	credential, err := ParseCredential([]byte(`{"type":"antigravity","access_token":" at ","refresh_token":" rt ","expires_in":3600,"timestamp":` +
		fmtInt(now.UnixMilli()) + `,"email":" user@example.com ","project_id":" project-1 ","scope":" https://www.googleapis.com/auth/cloud-platform ","paid_tier":{"id":" g1-pro-tier ","name":" Google AI Pro "}}`))
	if err != nil {
		t.Fatalf("ParseCredential: %v", err)
	}
	if credential.AccessToken != "at" || credential.RefreshToken != "rt" || credential.ProjectID != "project-1" ||
		credential.PaidTier == nil || credential.PaidTier.ID != "g1-pro-tier" || credential.PaidTier.Name != "Google AI Pro" {
		t.Fatalf("credential = %#v", credential)
	}
	credential.OAuthUsage = []byte(`{"sampled_at":"2030-01-01T00:00:00Z"}`)
	credential.QuotaCostUsage = &oauthcost.Usage{Windows: []*oauthcost.Window{{
		Key: "gemini models|gemini-weekly", Family: oauthcost.FamilyGemini, WindowSeconds: 7 * 24 * 60 * 60,
		StartedAt: now.Unix(), ResetAt: now.Add(7 * 24 * time.Hour).Unix(), CountFromAt: now.Add(time.Hour).Unix(),
	}}}
	needsRefresh, err := credential.NeedsRefresh(now, 2*time.Hour)
	if err != nil || !needsRefresh {
		t.Fatalf("NeedsRefresh = (%v, %v)", needsRefresh, err)
	}
	refreshed := &Credential{Type: ChannelType, AccessToken: "new-at", ExpiresIn: 3600, Timestamp: now.UnixMilli(), Expired: now.Add(time.Hour).Format(time.RFC3339)}
	merged, err := credential.MergeRefresh(refreshed)
	if err != nil {
		t.Fatalf("MergeRefresh: %v", err)
	}
	if merged.RefreshToken != "rt" || merged.Email != "user@example.com" || merged.ProjectID != "project-1" ||
		merged.PaidTier == nil || merged.PaidTier.DisplayName() != "Google AI Pro" ||
		string(merged.OAuthUsage) != `{"sampled_at":"2030-01-01T00:00:00Z"}` ||
		merged.QuotaCostUsage == nil || len(merged.QuotaCostUsage.Windows) != 1 ||
		merged.QuotaCostUsage.Windows[0].CountFromAt != now.Add(time.Hour).Unix() {
		t.Fatalf("merged = %#v", merged)
	}
	raw, err := merged.JSON()
	if err != nil || !strings.Contains(raw, `"project_id":"project-1"`) ||
		!strings.Contains(raw, `"paid_tier":{"id":"g1-pro-tier","name":"Google AI Pro"}`) {
		t.Fatalf("JSON = (%s, %v)", raw, err)
	}
	saved, err := ParseCredential([]byte(raw))
	if err != nil || saved.Scope != "https://www.googleapis.com/auth/cloud-platform" {
		t.Fatalf("persisted scope: %v, %v", saved, err)
	}
}

func TestParseCredentialRejectsInvalidImport(t *testing.T) {
	for _, raw := range []string{
		`{}`,
		`{"type":"codex","access_token":"at","refresh_token":"rt","expired":"2030-01-01T00:00:00Z"}`,
		`{"type":"antigravity","access_token":"at","refresh_token":"rt","expired":"bad"}`,
		`{"type":"antigravity","access_token":"at","refresh_token":"rt","expired":"2030-01-01T00:00:00Z"} {}`,
		`{"access_token":"at","refresh_token":"rt","expired":"2030-01-01T00:00:00Z"} garbage`,
		`{"access_token":"at","refresh_token":"rt","expired":"2030-01-01T00:00:00Z"} 123`,
	} {
		if _, err := ParseCredential([]byte(raw)); err == nil {
			t.Fatalf("ParseCredential(%q) succeeded", raw)
		}
	}
	if _, err := ParseCredential([]byte("{\"access_token\":\"at\",\"refresh_token\":\"rt\",\"expired\":\"2030-01-01T00:00:00Z\"}\n\t ")); err != nil {
		t.Fatalf("trailing whitespace: %v", err)
	}
}

func fmtInt(value int64) string {
	return fmt.Sprintf("%d", value)
}
