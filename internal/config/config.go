// Package config resolves startup settings. Priority, highest first:
// flag, environment variable, value saved in Settings, default.
// (The Settings-backed layer arrives with a later milestone; see PROGRESS.md.)
package config

import (
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Config holds all resolved startup settings.
type Config struct {
	Listen       string
	DataDir      string
	DownloadDir  string
	LogLevel     slog.Level
	Password     string
	AllowedHosts []string
	OpenBrowser  bool
}

const (
	defaultListen   = "127.0.0.1:8787"
	defaultLogLevel = "info"
)

// Load parses args and resolves the configuration.
func Load(args []string) (*Config, error) {
	fs := flag.NewFlagSet("vodka", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var (
		listenFlag      = fs.String("listen", "", "address to listen on (default 127.0.0.1:8787)")
		dataDirFlag     = fs.String("data-dir", "", "data directory for the database")
		downloadDirFlag = fs.String("download-dir", "", "folder for finished downloads")
		logLevelFlag    = fs.String("log-level", "", "debug, info, warn or error")
	)
	if err := fs.Parse(args); err != nil {
		return nil, err
	}

	cfg := &Config{
		Listen:   firstNonEmpty(*listenFlag, os.Getenv("VODKA_LISTEN"), defaultListen),
		LogLevel: slog.LevelInfo,
	}

	var err error
	if cfg.DataDir, err = defaultDataDir(); err != nil {
		return nil, err
	}
	if v := firstNonEmpty(*dataDirFlag, os.Getenv("VODKA_DATA_DIR")); v != "" {
		cfg.DataDir = v
	}

	if cfg.DownloadDir, err = defaultDownloadDir(); err != nil {
		return nil, err
	}
	if v := firstNonEmpty(*downloadDirFlag, os.Getenv("VODKA_DOWNLOAD_DIR")); v != "" {
		cfg.DownloadDir = v
	}

	level := firstNonEmpty(*logLevelFlag, os.Getenv("VODKA_LOG_LEVEL"), defaultLogLevel)
	if cfg.LogLevel, err = parseLevel(level); err != nil {
		return nil, err
	}

	cfg.Password = os.Getenv("VODKA_PASSWORD")
	if cfg.Password == "" {
		if file := os.Getenv("VODKA_PASSWORD_FILE"); file != "" {
			data, err := os.ReadFile(file)
			if err != nil {
				return nil, fmt.Errorf("read VODKA_PASSWORD_FILE: %w", err)
			}
			cfg.Password = strings.TrimSpace(string(data))
		}
	}

	if hosts := os.Getenv("VODKA_ALLOWED_HOSTS"); hosts != "" {
		for _, h := range strings.Split(hosts, ",") {
			if h = strings.TrimSpace(h); h != "" {
				cfg.AllowedHosts = append(cfg.AllowedHosts, h)
			}
		}
	}

	cfg.OpenBrowser = defaultOpenBrowser()
	if v := firstNonEmpty(os.Getenv("VODKA_OPEN_BROWSER")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("invalid VODKA_OPEN_BROWSER %q", v)
		}
		cfg.OpenBrowser = b
	}

	return cfg, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func parseLevel(s string) (slog.Level, error) {
	switch strings.ToLower(s) {
	case "debug":
		return slog.LevelDebug, nil
	case "info", "":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	}
	return 0, fmt.Errorf("invalid log level %q (want debug, info, warn or error)", s)
}

// defaultDataDir returns %LOCALAPPDATA%\vodka on Windows and
// $XDG_DATA_HOME/vodka (or ~/.local/share/vodka) elsewhere.
func defaultDataDir() (string, error) {
	if runtime.GOOS == "windows" {
		if base := os.Getenv("LOCALAPPDATA"); base != "" {
			return filepath.Join(base, "vodka"), nil
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find home directory: %w", err)
	}
	if runtime.GOOS == "windows" {
		return filepath.Join(home, "AppData", "Local", "vodka"), nil
	}
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		base = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(base, "vodka"), nil
}

// defaultDownloadDir returns "vodka" inside the user's Downloads folder.
func defaultDownloadDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find home directory: %w", err)
	}
	return filepath.Join(home, "Downloads", "vodka"), nil
}

// defaultOpenBrowser is true when a desktop session appears to be present.
func defaultOpenBrowser() bool {
	switch runtime.GOOS {
	case "windows":
		return true
	default:
		return os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != ""
	}
}
