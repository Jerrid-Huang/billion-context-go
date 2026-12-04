package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// Settings are the user-facing knobs the console edits. They live under the
// OS config root so a restart picks them up without touching the service
// configuration: $XDG_CONFIG_HOME (or ~/.config) on Linux,
// ~/Library/Application Support on macOS, %AppData% on Windows.
type Settings struct {
	// AgentRetentionMS is how long one finished request's view stays addressable
	// by /__bili/plugin/tool in agent mode.
	AgentRetentionMS int `json:"agentRetentionMs"`
	// ContextTarget is the token count the nudge asks the model to stay under.
	ContextTarget int `json:"contextTarget"`
}

// SettingsDirName is the per-user directory under the OS config root.
const SettingsDirName = "bili-go"

// SettingsFileName is the file inside that directory.
const SettingsFileName = "settings.json"

// SettingsPath returns the per-user settings path, or "" when the OS offers
// neither a config directory nor a home directory.
func SettingsPath() string {
	dir, err := os.UserConfigDir()
	if err != nil || dir == "" {
		home, herr := os.UserHomeDir()
		if herr != nil || home == "" {
			return ""
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, SettingsDirName, SettingsFileName)
}

// LoadSettings reads the file. A missing file is an empty Settings, not an
// error: the first run simply has no user overrides yet.
func LoadSettings(path string) (Settings, error) {
	var out Settings
	if path == "" {
		return out, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return out, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, fmt.Errorf("%s: %w", path, err)
	}
	return out, nil
}

// SaveSettings writes the file atomically (temp file + rename) so a crash or a
// concurrent read never sees half a file. The directory is created 0o755 and
// the file 0o644.
func SaveSettings(path string, settings Settings) error {
	if path == "" {
		return fmt.Errorf("settings path is empty")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(dir, ".settings-*.json")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Chmod(name, 0o644); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}
