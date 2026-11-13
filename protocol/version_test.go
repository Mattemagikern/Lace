package protocol

import "testing"

func TestCompatible(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"dfa951d", "dfa951d", true},
		{"dfa951d", "4ae0813", false},
		{"dfa951d", "dfa951", false},
		{"", "", true},
		{"", "dfa951d", false},
		{"1.2.3", "1.2.3", true},
		{"1.2.3", "1.2.9", true},
		{"v1.2.3", "1.2.0", true},
		{"1.2.3-rc1", "1.2.4+build5", true},
		{"1.2.3", "1.3.3", false},
		{"1.2.3", "2.2.3", false},
		{"1.2.3", "dfa951d", false},
		{"1.2", "1.2", true},
		{"1.2", "1.2.0", false},
		{"01.2.3", "1.2.3", false},
	}
	for _, c := range cases {
		if got := Compatible(c.a, c.b); got != c.want {
			t.Errorf("Compatible(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
		if got := Compatible(c.b, c.a); got != c.want {
			t.Errorf("Compatible(%q, %q) = %v, want %v", c.b, c.a, got, c.want)
		}
	}
}
