package auth

import "testing"

func TestValidateUsername(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  bool
	}{
		{"", false}, {"_", true}, {"Alice", true}, {"12345678", true},
		{"Az_012345678901", true}, {"Az_0123456789012", false},
		{"abc@1234", false}, {"abc 1234", false}, {"玩家123456", false},
	} {
		if got := ValidateUsername(tc.input); got != tc.want {
			t.Errorf("ValidateUsername(%q) = %t, want %t", tc.input, got, tc.want)
		}
	}
}

func TestValidatePassword(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  bool
	}{
		{"", false}, {"a123456", false}, {"a1234567", true},
		{"A12345678901234", true}, {"A123456789012345", false},
		{"12345678", false}, {"abcdefgh", false}, {"abc_1234", true},
		{"abc@1234", true}, {" A12345~", true}, {"abc1234\n", false},
		{"abc1234\x7f", false}, {"abc1234中", false},
	} {
		if got := ValidatePassword(tc.input); got != tc.want {
			t.Errorf("ValidatePassword(%q) = %t, want %t", tc.input, got, tc.want)
		}
	}
}
