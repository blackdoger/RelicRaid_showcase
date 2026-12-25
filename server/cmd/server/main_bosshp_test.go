package main

import "testing"

// 开发模式的 boss 血量：parseBossHP 把环境变量 RELICRAID_BOSS_HP 的原始字符串变成血量。
// 没设（空字符串）返回 0 表示用默认值；能解析成正整数就用它；其余一律报错，由 main 在启动时 log.Fatalf。
// 写错就退出而不是悄悄用 10000：设了这个变量的人想要短局，悄悄回退要打一分钟才发现。
func TestParseBossHP(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		want    int
		wantErr bool
	}{
		{"", 0, false},
		{"500", 500, false},
		{"1", 1, false},
		{"abc", 0, true},
		{"0", 0, true}, // 0 血的 boss 开战即死，这种状态没测过
		{"-5", 0, true},
		{"12.5", 0, true},
		{" 500", 0, true}, // 不替人去空格：写错就让人看见
	} {
		got, err := parseBossHP(tc.raw)
		if tc.wantErr {
			if err == nil {
				t.Errorf("parseBossHP(%q) = %d, nil; want an error", tc.raw, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("parseBossHP(%q) = %d, %v; want %d, nil", tc.raw, got, err, tc.want)
		}
	}
}
