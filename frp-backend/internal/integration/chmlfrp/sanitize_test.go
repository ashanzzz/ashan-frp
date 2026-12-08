package chmlfrp

import "testing"

// ChmlFrp rejects any tunnel name outside [A-Za-z0-9_] with
// {"code":400,"msg":"隧道名不符合规范，仅允许字母、数字和下划线"}.
// The old "[ashan-frp]name" convention silently broke every create, so the
// sanitizer is the single guarantee that a rendered name is accepted upstream.
func TestSanitizeTunnelName(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"hermes", "hermes"},
		{"[ashan-frp]hermes", "ashanfrphermes"},
		{"my-tunnel-01", "mytunnel01"},
		{"a.b/c d", "abcd"},
		{"UPPER_lower_09", "UPPER_lower_09"},
		{"", "tunnel"},
		{"[]-", "tunnel"},
		{"隧道", "tunnel"},
	}
	for _, c := range cases {
		if got := SanitizeTunnelName(c.in); got != c.want {
			t.Errorf("SanitizeTunnelName(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// Retry suffixes must stay inside the accepted charset; a '-' here would make
// attempt 2 and 3 fail for the same reason as the original name.
func TestSanitizeTunnelNameKeepsRetrySuffixValid(t *testing.T) {
	base := SanitizeTunnelName("[ashan-frp]drive")
	suffixed := base + "_" + "ab12"
	if got := SanitizeTunnelName(suffixed); got != suffixed {
		t.Errorf("retry name %q is not upstream-valid, sanitized to %q", suffixed, got)
	}
}
