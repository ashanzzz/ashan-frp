package domain

import "strings"

// SanitizeTunnelName enforces the charset ChmlFrp accepts for tunnel names
// upstream. The platform rejects anything outside [A-Za-z0-9_] with
// HTTP 200 {"code":400,"msg":"隧道名不符合规范，仅允许字母、数字和下划线"}.
//
// An empty result is not a valid tunnel, so callers get a placeholder they can
// suffixed rather than an empty string that would fail the same way.
func SanitizeTunnelName(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "tunnel"
	}
	return b.String()
}
