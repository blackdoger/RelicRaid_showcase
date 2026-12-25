package auth

func isLetter(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}

func isDigit(c byte) bool {
	return '0' <= c && c <= '9'
}

// ValidateUsername 只允许 1～15 个 ASCII 字母、数字或下划线。
func ValidateUsername(username string) bool {
	if len(username) < 1 || len(username) > 15 {
		return false
	}
	for i := 0; i < len(username); i++ {
		c := username[i]
		if !isLetter(c) && !isDigit(c) && c != '_' {
			return false
		}
	}
	return true
}

// ValidatePassword 要求 8～15 个可打印 ASCII 字符，至少包含一个字母和一个数字。
func ValidatePassword(password string) bool {
	if len(password) < 8 || len(password) > 15 {
		return false
	}
	var hasLetter, hasDigit bool
	for i := 0; i < len(password); i++ {
		c := password[i]
		if c < ' ' || c > '~' {
			return false
		}
		hasLetter = hasLetter || isLetter(c)
		hasDigit = hasDigit || isDigit(c)
	}
	return hasLetter && hasDigit
}
