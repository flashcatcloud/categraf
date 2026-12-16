//go:build !no_logs

package logs

import "testing"

func TestLogFormatValidation(t *testing.T) {
	tests := []struct {
		name      string
		config    LogsConfig
		wantError bool
	}{
		{
			name:   "default format",
			config: LogsConfig{Type: FileType, Path: "/var/log/app.log"},
		},
		{
			name:   "logstash",
			config: LogsConfig{Type: FileType, Path: "/var/log/app.log", LogFormat: LogFormatLogstash},
		},
		{
			name:   "spring boot",
			config: LogsConfig{Type: FileType, Path: "/var/log/app.log", LogFormat: LogFormatSpringBoot},
		},
		{
			name:   "case insensitive",
			config: LogsConfig{Type: FileType, Path: "/var/log/app.log", LogFormat: "Logstash"},
		},
		{
			name:      "unsupported format",
			config:    LogsConfig{Type: FileType, Path: "/var/log/app.log", LogFormat: "json"},
			wantError: true,
		},
		{
			name:      "file only",
			config:    LogsConfig{Type: TCPType, Port: 1234, LogFormat: LogFormatLogstash},
			wantError: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.config.Validate()
			if tc.wantError && err == nil {
				t.Fatal("expected an error")
			}
			if !tc.wantError && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestKeepRawContentEnabled(t *testing.T) {
	cfg := &LogsConfig{}
	if !cfg.KeepRawContentEnabled() {
		t.Fatal("default should be true")
	}
	v := false
	cfg.KeepRawContent = &v
	if cfg.KeepRawContentEnabled() {
		t.Fatal("expected false")
	}
	v = true
	cfg.KeepRawContent = &v
	if !cfg.KeepRawContentEnabled() {
		t.Fatal("expected true")
	}
}
