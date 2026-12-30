package config_test

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"vodka/internal/config"
)

func TestDefaults(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("VODKA_LISTEN", "")
	t.Setenv("VODKA_DATA_DIR", "")
	t.Setenv("VODKA_LOG_LEVEL", "")
	cfg, err := config.Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:8787" {
		t.Errorf("Listen = %q, want 127.0.0.1:8787", cfg.Listen)
	}
	if cfg.LogLevel != slog.LevelInfo {
		t.Errorf("LogLevel = %v, want info", cfg.LogLevel)
	}
}

func TestFlagBeatsEnv(t *testing.T) {
	t.Setenv("VODKA_LISTEN", "127.0.0.1:9999")
	cfg, err := config.Load([]string{"-listen", "127.0.0.1:8000"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:8000" {
		t.Errorf("Listen = %q, want flag value 127.0.0.1:8000", cfg.Listen)
	}
}

func TestEnvBeatsDefault(t *testing.T) {
	t.Setenv("VODKA_LISTEN", "127.0.0.1:9999")
	t.Setenv("VODKA_LOG_LEVEL", "debug")
	cfg, err := config.Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:9999" || cfg.LogLevel != slog.LevelDebug {
		t.Errorf("env not applied: %+v", cfg)
	}
}

func TestPasswordFile(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "pw")
	os.WriteFile(f, []byte("s3cret\n"), 0o600)
	t.Setenv("VODKA_PASSWORD_FILE", f)
	cfg, err := config.Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Password != "s3cret" {
		t.Errorf("Password = %q, want s3cret", cfg.Password)
	}
}

func TestAllowedHosts(t *testing.T) {
	t.Setenv("VODKA_ALLOWED_HOSTS", "vodka.example, tray.example")
	cfg, err := config.Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.AllowedHosts) != 2 || cfg.AllowedHosts[0] != "vodka.example" || cfg.AllowedHosts[1] != "tray.example" {
		t.Errorf("AllowedHosts = %v", cfg.AllowedHosts)
	}
}
