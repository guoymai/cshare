package hostname

import "testing"

func TestLooksRandom(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"087190f67d18", true},
		{"087190F67D18.local", true},
		{"abcdef0123456789", true},
		{"yms-Mac-mini", false},
		{"guoymdeMacBook-Pro", false},
		{"DESKTOP-CEFTFI2", false},
		{"mac", false},
		{"deadbeef", true},
		{"cafe1234", true}, // still all hex: treated as generated
		{"office-pc", false},
	}
	for _, c := range cases {
		if got := LooksRandom(c.in); got != c.want {
			t.Errorf("LooksRandom(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}
