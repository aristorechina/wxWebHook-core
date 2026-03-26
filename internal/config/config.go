package config

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	ServerAddr     string
	PanelOrigin    string
	DataDir        string
	DatabasePath   string
	CookieName     string
	SessionTTL     time.Duration
	AdminToken     string
	DefaultBaseURL string
	DefaultCDNURL  string
}

func Load() (Config, error) {
	dataDir, databasePath, err := resolveDataPaths()
	if err != nil {
		return Config{}, err
	}

	return Config{
		ServerAddr:     env("WXWEBHOOK_SERVER_ADDR", ":18731"),
		PanelOrigin:    env("WXWEBHOOK_PANEL_ORIGIN", "http://localhost:5173"),
		DataDir:        dataDir,
		DatabasePath:   databasePath,
		CookieName:     env("WXWEBHOOK_COOKIE_NAME", "wxwebhook_session"),
		SessionTTL:     envDuration("WXWEBHOOK_SESSION_TTL_HOURS", 24*30) * time.Hour,
		AdminToken:     env("WXWEBHOOK_ADMIN_TOKEN", ""),
		DefaultBaseURL: env("WXWEBHOOK_BASE_URL", "https://ilinkai.weixin.qq.com"),
		DefaultCDNURL:  env("WXWEBHOOK_CDN_URL", "https://novac2c.cdn.weixin.qq.com/c2c"),
	}, nil
}

func resolveDataPaths() (string, string, error) {
	dataDir := strings.TrimSpace(os.Getenv("WXWEBHOOK_DATA_DIR"))
	databasePath := strings.TrimSpace(os.Getenv("WXWEBHOOK_DB_PATH"))

	switch {
	case dataDir != "" && databasePath != "":
		return dataDir, databasePath, nil
	case dataDir != "":
		return dataDir, filepath.Join(dataDir, "wxwebhook.db"), nil
	case databasePath != "":
		return filepath.Dir(databasePath), databasePath, nil
	}

	dataDir = defaultDataDir()
	databasePath = filepath.Join(dataDir, "wxwebhook.db")
	if err := migrateLegacyDatabase(databasePath); err != nil {
		return "", "", err
	}
	return dataDir, databasePath, nil
}

func defaultDataDir() string {
	if localAppData := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localAppData != "" {
		return filepath.Join(localAppData, "wxwebhook")
	}
	if configDir, err := os.UserConfigDir(); err == nil && strings.TrimSpace(configDir) != "" {
		return filepath.Join(configDir, "wxwebhook")
	}
	return filepath.Join(".", "data")
}

func migrateLegacyDatabase(targetPath string) error {
	if fileExists(targetPath) {
		return nil
	}

	targetAbs, err := filepath.Abs(targetPath)
	if err != nil {
		return err
	}

	candidates := []string{
		filepath.Join(".", "data", "wxwebhook.db"),
		filepath.Join(".", "backend", "data", "wxwebhook.db"),
		filepath.Join(".", "wxwebhook-core", "data", "wxwebhook.db"),
	}
	for _, candidate := range candidates {
		if !fileExists(candidate) {
			continue
		}

		candidateAbs, err := filepath.Abs(candidate)
		if err != nil {
			return err
		}
		if samePath(candidateAbs, targetAbs) {
			return nil
		}

		return copyFile(candidateAbs, targetAbs)
	}
	return nil
}

func copyFile(sourcePath, targetPath string) error {
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return err
	}

	source, err := os.Open(sourcePath)
	if err != nil {
		return err
	}
	defer source.Close()

	target, err := os.Create(targetPath)
	if err != nil {
		return err
	}
	defer target.Close()

	if _, err := io.Copy(target, source); err != nil {
		return err
	}
	return target.Close()
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func samePath(left, right string) bool {
	return strings.EqualFold(filepath.Clean(left), filepath.Clean(right))
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func envDuration(key string, fallback int) time.Duration {
	value := os.Getenv(key)
	if value == "" {
		return time.Duration(fallback)
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed <= 0 {
		return time.Duration(fallback)
	}
	return time.Duration(parsed)
}
