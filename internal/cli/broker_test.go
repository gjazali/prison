package cli

import "testing"

func TestBrokerAllowLoopbackEgress(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"", false},
		{"0", false},
		{"false", false},
		{"no", false},
		{"1", true},
		{"true", true},
		{"YES", true},
	} {
		t.Setenv("PRISON_ALLOW_LOOPBACK_EGRESS", tc.value)
		if got := brokerAllowLoopbackEgress(); got != tc.want {
			t.Errorf("brokerAllowLoopbackEgress(%q) = %v, want %v", tc.value, got, tc.want)
		}
	}
}
