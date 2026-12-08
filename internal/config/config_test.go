package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestApplyString(t *testing.T) {
	tests := []struct {
		name     string
		envVal   string
		setEnv   bool
		initial  string
		expected string
	}{
		{"set", "hello", true, "default", "hello"},
		{"unset", "", false, "default", "default"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.setEnv {
				t.Setenv("TEST_VAR", tt.envVal)
			}
			s := tt.initial
			applyString("TEST_VAR", &s)
			if s != tt.expected {
				t.Fatalf("got %q, want %q", s, tt.expected)
			}
		})
	}
}

func TestApplyInt(t *testing.T) {
	tests := []struct {
		name     string
		envVal   string
		initial  int
		expected int
		wantErr  bool
	}{
		{"valid", "9999", 3456, 9999, false},
		{"invalid", "notanumber", 3456, 3456, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("TEST_PORT", tt.envVal)
			n := tt.initial
			err := applyInt("TEST_PORT", &n)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if n != tt.expected {
				t.Fatalf("got %d, want %d", n, tt.expected)
			}
		})
	}
}

func TestApplyBool(t *testing.T) {
	tests := []struct {
		name     string
		envVal   string
		setEnv   bool
		initial  bool
		expected bool
		wantErr  bool
	}{
		{"1", "1", true, false, true, false},
		{"true", "true", true, false, true, false},
		{"false", "false", true, true, false, false},
		{"0", "0", true, true, false, false},
		{"invalid", "notabool", true, false, false, true},
		{"unset", "", false, false, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.setEnv {
				t.Setenv("TEST_DEBUG", tt.envVal)
			}
			b := tt.initial
			err := applyBool("TEST_DEBUG", &b)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if b != tt.expected {
				t.Fatalf("got %v, want %v", b, tt.expected)
			}
		})
	}
}

func TestApplyEnvOverrides_KeepAliveInterval(t *testing.T) {
	tests := []struct {
		name         string
		value        string
		want         time.Duration
		wantApplyErr bool
		wantValidErr bool
	}{
		{name: "duration", value: "15s", want: 15 * time.Second},
		{name: "disabled", value: "0", want: 0},
		{name: "negative", value: "-1s", want: -time.Second, wantValidErr: true},
		{name: "invalid", value: "not-a-duration", wantApplyErr: true},
		{name: "too small", value: "500ms", want: 500 * time.Millisecond, wantValidErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("KIROCC_KEEPALIVE_INTERVAL", tt.value)
			cfg := Config{Host: "127.0.0.1", Port: 3456, KeepAliveInterval: DefaultKeepAliveInterval}

			err := ApplyEnvOverrides(&cfg)
			if (err != nil) != tt.wantApplyErr {
				t.Fatalf("ApplyEnvOverrides() err = %v, wantApplyErr = %v", err, tt.wantApplyErr)
			}
			if tt.wantApplyErr {
				return
			}
			if cfg.KeepAliveInterval != tt.want {
				t.Fatalf("KeepAliveInterval = %v, want %v", cfg.KeepAliveInterval, tt.want)
			}
			if err := cfg.Validate(); (err != nil) != tt.wantValidErr {
				t.Fatalf("Validate() err = %v, wantValidErr = %v", err, tt.wantValidErr)
			}
		})
	}
}

func TestDefaultDBPathFor(t *testing.T) {
	tests := []struct {
		name         string
		goos         string
		home         string
		localAppData string
		want         string
	}{
		{
			name: "darwin",
			goos: "darwin",
			home: "/Users/dkuro",
			want: filepath.Join(
				"/Users/dkuro", "Library", "Application Support", "kiro-cli", "data.sqlite3",
			),
		},
		{
			name: "linux",
			goos: "linux",
			home: "/home/dkuro",
			want: filepath.Join(
				"/home/dkuro", ".local", "share", "kiro-cli", "data.sqlite3",
			),
		},
		{
			name:         "windows",
			goos:         "windows",
			home:         `C:\Users\dkuro`,
			localAppData: `D:\Profiles\dkuro\AppData\Local`,
			want: filepath.Join(
				`D:\Profiles\dkuro\AppData\Local`, "kiro-cli", "data.sqlite3",
			),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := DefaultDBPathFor(tt.goos, tt.home, tt.localAppData); got != tt.want {
				t.Fatalf(
					"DefaultDBPathFor(%q, %q, %q) = %q, want %q",
					tt.goos,
					tt.home,
					tt.localAppData,
					got,
					tt.want,
				)
			}
		})
	}
}

func TestApplyEnvOverrides_LogFields(t *testing.T) {
	t.Setenv("KIROCC_LOG_FILE", "/tmp/test.log")
	t.Setenv("KIROCC_LOG_MAX_SIZE", "50")
	t.Setenv("KIROCC_LOG_MAX_BACKUPS", "10")
	t.Setenv("KIROCC_LOG_MAX_AGE", "30")
	t.Setenv("KIROCC_LOG_COMPRESS", "true")
	t.Setenv("KIROCC_LOG_CONSOLE", "true")

	cfg := Config{}
	if err := ApplyEnvOverrides(&cfg); err != nil {
		t.Fatalf("ApplyEnvOverrides: %v", err)
	}
	if cfg.LogFile.Path != "/tmp/test.log" {
		t.Errorf("LogFile.Path = %q, want %q", cfg.LogFile.Path, "/tmp/test.log")
	}
	if cfg.LogFile.MaxSize != 50 {
		t.Errorf("LogFile.MaxSize = %d, want 50", cfg.LogFile.MaxSize)
	}
	if cfg.LogFile.MaxBackups != 10 {
		t.Errorf("LogFile.MaxBackups = %d, want 10", cfg.LogFile.MaxBackups)
	}
	if cfg.LogFile.MaxAge != 30 {
		t.Errorf("LogFile.MaxAge = %d, want 30", cfg.LogFile.MaxAge)
	}
	if !cfg.LogFile.Compress {
		t.Error("LogFile.Compress = false, want true")
	}
	if !cfg.LogFile.Console {
		t.Error("LogFile.Console = false, want true")
	}
}

func TestApplyEnvOverrides_KiroAPIRegion(t *testing.T) {
	t.Setenv("KIRO_API_REGION", "eu-central-1")
	cfg := Config{Host: "127.0.0.1", Port: 3456}
	if err := ApplyEnvOverrides(&cfg); err != nil {
		t.Fatalf("ApplyEnvOverrides: %v", err)
	}
	if cfg.KiroAPIRegion != "eu-central-1" {
		t.Errorf("KiroAPIRegion = %q, want %q", cfg.KiroAPIRegion, "eu-central-1")
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("Validate() = %v, want nil", err)
	}
}

func TestApplyEnvOverrides_ModelDiscovery(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		initial bool
		want    bool
		wantErr bool
	}{
		{name: "disable", value: "false", initial: true, want: false},
		{name: "enable", value: "1", initial: false, want: true},
		{name: "unset keeps flag default", value: "", initial: true, want: true},
		{name: "invalid", value: "maybe", initial: true, want: true, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("KIROCC_MODEL_DISCOVERY", tt.value)
			cfg := Config{Host: "127.0.0.1", Port: 3456, ModelDiscovery: tt.initial}
			err := ApplyEnvOverrides(&cfg)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ApplyEnvOverrides() err = %v, wantErr = %v", err, tt.wantErr)
			}
			if cfg.ModelDiscovery != tt.want {
				t.Errorf("ModelDiscovery = %v, want %v", cfg.ModelDiscovery, tt.want)
			}
		})
	}
}

func TestApplyEnvOverrides_MaxRequestBody(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		initial int64
		want    int64
		wantErr bool
	}{
		{name: "raise", value: "67108864", initial: DefaultMaxRequestBody, want: 64 << 20},
		{name: "unlimited", value: "0", initial: DefaultMaxRequestBody, want: 0},
		{name: "unset keeps flag default", value: "", initial: DefaultMaxRequestBody, want: DefaultMaxRequestBody},
		{name: "beyond int32", value: "5368709120", initial: DefaultMaxRequestBody, want: 5 << 30},
		{name: "invalid", value: "32MB", initial: DefaultMaxRequestBody, want: DefaultMaxRequestBody, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("KIROCC_MAX_REQUEST_BODY", tt.value)
			cfg := Config{Host: "127.0.0.1", Port: 3456, MaxRequestBody: tt.initial}
			err := ApplyEnvOverrides(&cfg)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ApplyEnvOverrides() err = %v, wantErr = %v", err, tt.wantErr)
			}
			if cfg.MaxRequestBody != tt.want {
				t.Errorf("MaxRequestBody = %d, want %d", cfg.MaxRequestBody, tt.want)
			}
		})
	}
}

func TestApplyEnvOverrides_ResponseHeaderTimeout(t *testing.T) {
	tests := []struct {
		name         string
		value        string
		want         time.Duration
		wantApplyErr bool
		wantValidErr bool
	}{
		{name: "duration", value: "90s", want: 90 * time.Second},
		{name: "no limit", value: "0", want: 0},
		{name: "unset keeps flag default", value: "", want: 30 * time.Second},
		{name: "negative", value: "-1s", want: -time.Second, wantValidErr: true},
		{name: "invalid", value: "not-a-duration", wantApplyErr: true},
		{name: "too small", value: "90ms", want: 90 * time.Millisecond, wantValidErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("KIROCC_RESPONSE_HEADER_TIMEOUT", tt.value)
			cfg := Config{Host: "127.0.0.1", Port: 3456, ResponseHeaderTimeout: 30 * time.Second}

			err := ApplyEnvOverrides(&cfg)
			if (err != nil) != tt.wantApplyErr {
				t.Fatalf("ApplyEnvOverrides() err = %v, wantApplyErr = %v", err, tt.wantApplyErr)
			}
			if tt.wantApplyErr {
				return
			}
			if cfg.ResponseHeaderTimeout != tt.want {
				t.Fatalf("ResponseHeaderTimeout = %v, want %v", cfg.ResponseHeaderTimeout, tt.want)
			}
			if err := cfg.Validate(); (err != nil) != tt.wantValidErr {
				t.Fatalf("Validate() err = %v, wantValidErr = %v", err, tt.wantValidErr)
			}
		})
	}
}

func TestConfig_Validate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{"valid defaults", Config{Host: "127.0.0.1", Port: 3456}, false},
		{"empty host", Config{Port: 3456}, true},
		{"port zero", Config{Host: "127.0.0.1", Port: 0}, true},
		{"port negative", Config{Host: "127.0.0.1", Port: -1}, true},
		{"port too large", Config{Host: "127.0.0.1", Port: 70000}, true},
		{"negative otel body limit", Config{Host: "127.0.0.1", Port: 3456, OTelBodyLimit: -1}, true},
		{"negative max request body", Config{Host: "127.0.0.1", Port: 3456, MaxRequestBody: -1}, true},
		{"max request body unlimited", Config{Host: "127.0.0.1", Port: 3456, MaxRequestBody: 0}, false},
		{"max request body set", Config{Host: "127.0.0.1", Port: 3456, MaxRequestBody: DefaultMaxRequestBody}, false},
		{"keep-alive disabled", Config{Host: "127.0.0.1", Port: 3456, KeepAliveInterval: 0}, false},
		{"keep-alive minimum", Config{Host: "127.0.0.1", Port: 3456, KeepAliveInterval: time.Second}, false},
		{"keep-alive negative", Config{Host: "127.0.0.1", Port: 3456, KeepAliveInterval: -time.Second}, true},
		{"keep-alive too small", Config{Host: "127.0.0.1", Port: 3456, KeepAliveInterval: 500 * time.Millisecond}, true},
		{"header timeout no limit", Config{Host: "127.0.0.1", Port: 3456, ResponseHeaderTimeout: 0}, false},
		{"header timeout minimum", Config{Host: "127.0.0.1", Port: 3456, ResponseHeaderTimeout: time.Second}, false},
		{"header timeout negative", Config{Host: "127.0.0.1", Port: 3456, ResponseHeaderTimeout: -time.Second}, true},
		{"header timeout too small", Config{Host: "127.0.0.1", Port: 3456, ResponseHeaderTimeout: 500 * time.Millisecond}, true},
		{"region unset", Config{Host: "127.0.0.1", Port: 3456}, false},
		{"region us-east-1", Config{Host: "127.0.0.1", Port: 3456, KiroAPIRegion: "us-east-1"}, false},
		{"region us-gov-west-1", Config{Host: "127.0.0.1", Port: 3456, KiroAPIRegion: "us-gov-west-1"}, false},
		{"region eu-central-1", Config{Host: "127.0.0.1", Port: 3456, KiroAPIRegion: "eu-central-1"}, false},
		{"region uppercase", Config{Host: "127.0.0.1", Port: 3456, KiroAPIRegion: "US-EAST-1"}, true},
		{"region with path traversal", Config{Host: "127.0.0.1", Port: 3456, KiroAPIRegion: "us-east-1/../evil"}, true},
		{"region with host injection", Config{Host: "127.0.0.1", Port: 3456, KiroAPIRegion: "x.evil.com"}, true},
		{"region with userinfo injection", Config{Host: "127.0.0.1", Port: 3456, KiroAPIRegion: "a@evil.com"}, true},
		{"region with leading hyphen", Config{Host: "127.0.0.1", Port: 3456, KiroAPIRegion: "-us-east-1"}, true},
		{"region too long", Config{Host: "127.0.0.1", Port: 3456, KiroAPIRegion: strings.Repeat("a", maxRegionLen+1)}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() err = %v, wantErr = %v", err, tt.wantErr)
			}
		})
	}
}

func TestApplyEnvOverrides_EmptyRetry(t *testing.T) {
	tests := []struct {
		name         string
		mode         string
		delay        string
		wantMode     string
		wantDelay    time.Duration
		wantApplyErr bool
		wantValidErr bool
	}{
		{name: "unset keeps flag defaults", wantMode: EmptyRetryImmediate, wantDelay: time.Second},
		{name: "nudge with delay", mode: "nudge", delay: "2s", wantMode: EmptyRetryNudge, wantDelay: 2 * time.Second},
		{name: "delayed without delay", mode: "delayed", wantMode: EmptyRetryDelayed, wantDelay: time.Second},
		{name: "zero delay", mode: "delayed", delay: "0", wantMode: EmptyRetryDelayed, wantDelay: 0},
		{name: "upper bound", delay: "10s", wantMode: EmptyRetryImmediate, wantDelay: 10 * time.Second},
		{name: "unknown mode", mode: "fast", wantMode: "fast", wantDelay: time.Second, wantValidErr: true},
		{name: "delay too long", delay: "11s", wantMode: EmptyRetryImmediate, wantDelay: 11 * time.Second, wantValidErr: true},
		{name: "negative delay", delay: "-1s", wantMode: EmptyRetryImmediate, wantDelay: -time.Second, wantValidErr: true},
		{name: "invalid delay", delay: "soon", wantApplyErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("KIROCC_EMPTY_RETRY_MODE", tt.mode)
			t.Setenv("KIROCC_EMPTY_RETRY_DELAY", tt.delay)
			cfg := Config{Host: "127.0.0.1", Port: 3456, EmptyRetryMode: EmptyRetryImmediate, EmptyRetryDelay: DefaultEmptyRetryDelay}

			err := ApplyEnvOverrides(&cfg)
			if (err != nil) != tt.wantApplyErr {
				t.Fatalf("ApplyEnvOverrides() err = %v, wantApplyErr = %v", err, tt.wantApplyErr)
			}
			if tt.wantApplyErr {
				return
			}
			if cfg.EmptyRetryMode != tt.wantMode || cfg.EmptyRetryDelay != tt.wantDelay {
				t.Fatalf("mode/delay = %q/%v, want %q/%v", cfg.EmptyRetryMode, cfg.EmptyRetryDelay, tt.wantMode, tt.wantDelay)
			}
			err = cfg.Validate()
			if (err != nil) != tt.wantValidErr {
				t.Fatalf("Validate() err = %v, wantValidErr = %v", err, tt.wantValidErr)
			}
			if err != nil && !strings.Contains(err.Error(), "empty-retry") {
				t.Fatalf("Validate() error %q does not name the option", err)
			}
		})
	}
}
