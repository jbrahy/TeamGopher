package verify

import "testing"

func TestGoOlderThan(t *testing.T) {
	tests := []struct {
		have, want string
		older      bool
		ok         bool
	}{
		{"go1.26.8", "1.27", true, true},
		{"go1.27", "1.27", false, true},
		{"go1.27.1", "1.27", false, true},
		{"go1.27rc1", "1.27", false, true},
		{"go1.28.0", "1.27.0", false, true},
		{"go1.27.0", "1.27.1", true, true},
		{"go1.9.7", "1.10", true, true},
		{"devel go1.28-abc", "1.27", false, false},
		{"", "1.27", false, false},
		{"go1.26.8", "", false, false},
	}
	for _, tt := range tests {
		older, ok := goOlderThan(tt.have, tt.want)
		if older != tt.older || ok != tt.ok {
			t.Errorf("goOlderThan(%q, %q) = %v, %v; want %v, %v", tt.have, tt.want, older, ok, tt.older, tt.ok)
		}
	}
}

func TestGoModDirective(t *testing.T) {
	if v := goModDirective([]byte("module x\n\ngo 1.27\n\nrequire y v1\n")); v != "1.27" {
		t.Fatalf("%q", v)
	}
	if v := goModDirective([]byte("module x\n")); v != "" {
		t.Fatalf("%q", v)
	}
}
