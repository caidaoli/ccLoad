// Package antigravityauth implements the Antigravity OAuth credential lifecycle.
package antigravityauth

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"strings"
	"time"

	"ccLoad/internal/oauthcost"
)

const (
	// ChannelType is the CLIProxyAPI provider type stored in Antigravity credentials.
	ChannelType = "antigravity"
	// CredentialRefreshLead is the window in which an access token is treated as stale.
	CredentialRefreshLead = 5 * time.Minute
	maxCredentialSize     = 1 << 20
)

// PaidTier is the minimal non-secret subscription metadata persisted with an
// Antigravity credential.
type PaidTier struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
}

// Credits is a sampled Google One AI balance, not a monetary billing amount.
type Credits struct {
	Balance       *float64  `json:"balance,omitempty"`
	Minimum       *float64  `json:"minimum,omitempty"`
	SampledAt     time.Time `json:"sampled_at"`
	UnavailableAt int64     `json:"unavailable_at,omitempty"`
}

/**
 * @brief Checks whether the snapshot permits spending Google One AI credits.
 * @return True when there is a finite positive balance meeting the sampled minimum and spending has not been rejected.
 */
func (c *Credits) Available() bool {
	if c == nil || c.UnavailableAt != 0 || c.Balance == nil || c.Minimum == nil {
		return false
	}
	balance, minimum := *c.Balance, *c.Minimum
	return balance > 0 && !math.IsInf(balance, 1) && minimum >= 0 && balance >= minimum
}

// Fresh limits spending decisions to a non-future sample from the last ten minutes.
func (c *Credits) Fresh(now time.Time) bool {
	return c != nil && !c.SampledAt.IsZero() && !c.SampledAt.After(now) && now.Sub(c.SampledAt) <= 10*time.Minute
}

// Clone returns an independent snapshot, including its optional amounts.
func (c *Credits) Clone() *Credits {
	if c == nil {
		return nil
	}
	clone := *c
	if c.Balance != nil {
		value := *c.Balance
		clone.Balance = &value
	}
	if c.Minimum != nil {
		value := *c.Minimum
		clone.Minimum = &value
	}
	return &clone
}

// DisplayName returns the human-readable tier name, falling back to its ID.
func (t *PaidTier) DisplayName() string {
	if t == nil {
		return ""
	}
	if strings.EqualFold(strings.TrimSpace(t.ID), "free-tier") {
		return "Antigravity Free"
	}
	if name := strings.TrimSpace(t.Name); name != "" {
		return name
	}
	return strings.TrimSpace(t.ID)
}

/**
 * @brief Antigravity OAuth credential stored in the private channel column.
 */
type Credential struct {
	Type           string               `json:"type"`
	AccessToken    string               `json:"access_token"`
	RefreshToken   string               `json:"refresh_token"`
	ExpiresIn      int64                `json:"expires_in,omitempty"`
	Timestamp      int64                `json:"timestamp,omitempty"`
	Expired        string               `json:"expired"`
	Scope          string               `json:"scope,omitempty"` ///< Scope returned by the broad Google OAuth grant, when reported.
	Email          string               `json:"email,omitempty"`
	ProjectID      string               `json:"project_id,omitempty"`
	AuthMode       string               `json:"auth_mode,omitempty"`     ///< Explicit AICode consumer or business account mode.
	QuotaProject   string               `json:"quota_project,omitempty"` ///< Operator-provisioned AICode billing project ID.
	PaidTier       *PaidTier            `json:"paid_tier,omitempty"`
	OAuthUsage     json.RawMessage      `json:"oauth_usage,omitempty"`
	QuotaCostUsage *oauthcost.Usage     `json:"quota_cost_usage,omitempty"`
	Credits        *Credits             `json:"credits,omitempty"`
	StandardQuota  map[string]time.Time `json:"standard_quota,omitempty"`
}

// ParseCredential validates imported CLIProxyAPI JSON and returns its canonical form.
func ParseCredential(raw []byte) (*Credential, error) {
	if len(raw) == 0 {
		return nil, errors.New("credential: Antigravity data is empty")
	}
	if len(raw) > maxCredentialSize {
		return nil, fmt.Errorf("credential: Antigravity data exceeds %d bytes", maxCredentialSize)
	}
	var credential Credential
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	if err := decoder.Decode(&credential); err != nil {
		return nil, fmt.Errorf("decode Antigravity credential: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New("credential: Antigravity data contains trailing JSON")
	}
	if err := credential.Normalize(); err != nil {
		return nil, err
	}
	return &credential, nil
}

/**
 * @brief Identifies Antigravity workspace placeholders that cannot be sent as upstream project IDs.
 * @param value Bare project ID or projects/ resource name.
 * @return True for a known local workspace placeholder, regardless of case.
 */
func IsLocalProjectID(value string) bool {
	switch strings.TrimPrefix(strings.ToLower(strings.TrimSpace(value)), "projects/") {
	case "outside-of-project", "default-cli-project", "agy-sobi-project":
		return true
	default:
		return false
	}
}

/**
 * @brief Validate and canonicalize the imported or refreshed OAuth credential.
 * @return Error for invalid account or token metadata.
 * @note Mutates the credential in place.
 */
func (c *Credential) Normalize() error {
	c.Type = strings.ToLower(strings.TrimSpace(c.Type))
	c.AccessToken = strings.TrimSpace(c.AccessToken)
	c.RefreshToken = strings.TrimSpace(c.RefreshToken)
	c.Expired = strings.TrimSpace(c.Expired)
	c.Scope = strings.TrimSpace(c.Scope)
	c.Email = strings.TrimSpace(c.Email)
	c.ProjectID = normalizeProjectID(c.ProjectID)
	c.AuthMode = strings.ToLower(strings.TrimSpace(c.AuthMode))
	switch c.AuthMode {
	case "", AICodeAuthModePersonalConsumer, AICodeAuthModeBusinessLicensedEnterprise, AICodeAuthModeBusinessAgentPlatformPaygo:
	default:
		return errors.New("credential: Antigravity data has an unsupported auth_mode")
	}
	if c.QuotaProject != "" {
		c.QuotaProject = normalizeProjectID(c.QuotaProject)
		if c.QuotaProject == "" {
			return errors.New("credential: Antigravity data has an invalid quota_project")
		}
	}
	if c.PaidTier != nil {
		c.PaidTier.ID = strings.TrimSpace(c.PaidTier.ID)
		c.PaidTier.Name = strings.TrimSpace(c.PaidTier.Name)
		if c.PaidTier.ID == "" && c.PaidTier.Name == "" {
			c.PaidTier = nil
		}
	}
	if err := oauthcost.Validate(c.QuotaCostUsage); err != nil {
		return fmt.Errorf("credential: Antigravity data has invalid quota_cost_usage: %w", err)
	}
	if c.Type == "" {
		c.Type = ChannelType
	}
	if c.Type != ChannelType {
		return fmt.Errorf("unsupported credential type %q", c.Type)
	}
	if c.AccessToken == "" {
		return errors.New("credential: Antigravity data is missing access_token")
	}
	if c.RefreshToken == "" {
		return errors.New("credential: Antigravity data is missing refresh_token")
	}
	if c.Expired == "" && c.Timestamp > 0 && c.ExpiresIn > 0 {
		c.Expired = time.UnixMilli(c.Timestamp).UTC().Add(time.Duration(c.ExpiresIn) * time.Second).Format(time.RFC3339)
	}
	if _, err := c.Expiry(); err != nil {
		return err
	}
	return nil
}

// Expiry returns the absolute access-token expiration time.
func (c *Credential) Expiry() (time.Time, error) {
	if strings.TrimSpace(c.Expired) == "" {
		return time.Time{}, errors.New("credential: Antigravity data is missing expired")
	}
	expiresAt, err := time.Parse(time.RFC3339, strings.TrimSpace(c.Expired))
	if err != nil {
		return time.Time{}, fmt.Errorf("credential: Antigravity data has invalid expired: %w", err)
	}
	return expiresAt, nil
}

// NeedsRefresh reports whether the access token is inside the refresh window.
func (c *Credential) NeedsRefresh(now time.Time, lead time.Duration) (bool, error) {
	expiresAt, err := c.Expiry()
	if err != nil {
		return false, err
	}
	return !expiresAt.After(now.Add(lead)), nil
}

/**
 * @brief Merge rotated tokens with the account metadata that they did not replace.
 * @param refreshed Token endpoint response.
 * @return Independent merged credential with the latest reported scope.
 * @return Error for invalid merged credential data.
 */
func (c *Credential) MergeRefresh(refreshed *Credential) (*Credential, error) {
	merged := *refreshed
	if merged.RefreshToken == "" {
		merged.RefreshToken = c.RefreshToken
	}
	if merged.Scope == "" {
		merged.Scope = c.Scope
	}
	if merged.Email == "" {
		merged.Email = c.Email
	}
	if merged.ProjectID == "" {
		merged.ProjectID = c.ProjectID
	}
	if merged.AuthMode == "" {
		merged.AuthMode = c.AuthMode
		merged.QuotaProject = c.QuotaProject
	}
	if merged.PaidTier == nil && c.PaidTier != nil {
		paidTier := *c.PaidTier
		merged.PaidTier = &paidTier
	}
	merged.OAuthUsage = append(json.RawMessage(nil), c.OAuthUsage...)
	merged.QuotaCostUsage = oauthcost.Clone(c.QuotaCostUsage)
	merged.Credits = c.Credits.Clone()
	merged.StandardQuota = maps.Clone(c.StandardQuota)
	if err := merged.Normalize(); err != nil {
		return nil, err
	}
	return &merged, nil
}

// JSON returns the canonical private database payload.
func (c *Credential) JSON() (string, error) {
	if err := c.Normalize(); err != nil {
		return "", err
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("encode Antigravity credential: %w", err)
	}
	return string(raw), nil
}
