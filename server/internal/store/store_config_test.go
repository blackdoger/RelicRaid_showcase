package store

import (
	"testing"
	"time"
)

// DBConfig 保留环境变量里的部署信息，超时由代码说了算（环境变量里写了别的值也覆盖）。
func TestDBConfigSetsIOTimeouts(t *testing.T) {
	cfg, err := DBConfig("fixture_user:EXAMPLE_ONLY_NOT_A_PASSWORD@tcp(127.0.0.1:3306)/relicraid?parseTime=true&readTimeout=20s")
	if err != nil {
		t.Fatalf("DBConfig: %v", err)
	}
	if cfg.ReadTimeout != 4*time.Second || cfg.WriteTimeout != 4*time.Second {
		t.Errorf("ReadTimeout = %v, WriteTimeout = %v, want 4s and 4s", cfg.ReadTimeout, cfg.WriteTimeout)
	}
	if cfg.User != "fixture_user" || cfg.Passwd != "EXAMPLE_ONLY_NOT_A_PASSWORD" || cfg.Addr != "127.0.0.1:3306" ||
		cfg.DBName != "relicraid" || !cfg.ParseTime {
		t.Error("deployment settings from the DSN were lost")
	}
}

func TestDBConfigRejectsBadDSN(t *testing.T) {
	if _, err := DBConfig("abc"); err == nil {
		t.Error(`DBConfig("abc") returned no error; main would start with a broken config`)
	}
}

// readTimeout 只兜 ctx 管不到的 COMMIT，必须比每次尝试的超时长；否则所有语句都先被它打断，ctx 的超时永远轮不到。
// 以后改 defaultRetry.timeout 时这里会提醒。
func TestDBIOTimeoutAboveAttemptTimeout(t *testing.T) {
	cfg, err := DBConfig("fixture_user:EXAMPLE_ONLY_NOT_A_PASSWORD@tcp(127.0.0.1:3306)/d")
	if err != nil {
		t.Fatalf("DBConfig: %v", err)
	}
	if cfg.ReadTimeout <= defaultRetry.timeout || cfg.WriteTimeout <= defaultRetry.timeout {
		t.Errorf("ReadTimeout = %v, WriteTimeout = %v, both must be > per-attempt timeout %v",
			cfg.ReadTimeout, cfg.WriteTimeout, defaultRetry.timeout)
	}
}
