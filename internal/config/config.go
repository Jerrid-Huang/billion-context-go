// Package config loads the bili config file and applies environment overrides.
package config

import (
	"billioncontext/internal/jsonkit"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// FileConfig is the raw JSON config document. Unknown keys are preserved so
// newer config fields survive a rewrite by this process.
type FileConfig struct {
	Path string
	Raw  map[string]any
}

// Path resolves the config file path: flag > BILI_CONFIG_FILE > XDG location.
func Path(flagPath string) (string, error) {
	if flagPath != "" {
		return flagPath, nil
	}
	if env := os.Getenv("BILI_CONFIG_FILE"); env != "" {
		return env, nil
	}
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "billion-context", "billion-context.json"), nil
}

// Load reads the config file. A missing file is not an error (defaults apply).
func Load(path string) (*FileConfig, error) {
	cfg := &FileConfig{Path: path, Raw: map[string]any{}}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, nil
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return cfg, nil
	}
	if err := jsonkit.Unmarshal(data, &cfg.Raw); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return cfg, nil
}

// Section returns a nested object, or nil when absent or not an object.
func (c *FileConfig) Section(key string) map[string]any {
	if c == nil || c.Raw == nil {
		return nil
	}
	value, ok := c.Raw[key]
	if !ok {
		return nil
	}
	section, _ := value.(map[string]any)
	return section
}

// Int reads an integer from the top level or a section.
func (c *FileConfig) Int(section, key string, fallback int) int {
	src := c.Raw
	if section != "" {
		src = c.Section(section)
	}
	value, ok := src[key]
	if !ok {
		return fallback
	}
	switch v := value.(type) {
	case float64:
		return int(v)
	case string:
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}

// String reads a string from the top level or a section.
func (c *FileConfig) String(section, key, fallback string) string {
	src := c.Raw
	if section != "" {
		src = c.Section(section)
	}
	value, ok := src[key]
	if !ok {
		return fallback
	}
	if s, ok := value.(string); ok {
		return s
	}
	return fallback
}
