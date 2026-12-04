package common

import (
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// NormalizeCodexServiceTier canonicalizes the service tier for Codex request converters.
func NormalizeCodexServiceTier(result ojson.Result) string {
	if result.Type != ojson.String {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(result.String())) {
	case "fast", "priority":
		return "priority"
	case "ultrafast":
		return "ultrafast"
	default:
		return ""
	}
}
