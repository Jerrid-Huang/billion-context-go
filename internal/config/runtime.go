package config

import (
	"billioncontext/internal/jsonkit"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Runtime is the resolved host-side configuration the server and proxy need.
type Runtime struct {
	File          *FileConfig
	ImageBilling  string
	ImageTokenCap int
	// MessageTimestamps appends the tag time attribute (and the prompt's
	// ordering rule). Off leaves both byte-identical to pre-timestamp builds.
	MessageTimestamps bool
	// AgentMode switches the ACP tool loop to the host: the harness executes
	// compress/decompress/delete/search_context through /__bili/plugin/tool
	// instead of the proxy intercepting them in the wire lanes. Proxy mode is
	// the default. Requests that do not carry the plugin header keep proxy-mode
	// interception even when agent mode is on.
	AgentMode bool
	// AgentRetentionMS is how long one finished request's view stays addressable
	// by that endpoint. The harness calls it right after the response, so the
	// window only has to cover that gap.
	AgentRetentionMS int
}

// Resolve reads the environment and the optional config file.
func Resolve(flagPath string) (*Runtime, error) {
	file, err := Load(flagPath)
	if err != nil {
		return nil, err
	}
	r := &Runtime{File: file}

	r.ImageBilling = "auto"
	if v, ok := rawString(file.Raw, "imageBilling"); ok && strings.TrimSpace(v) != "" {
		r.ImageBilling = strings.ToLower(strings.TrimSpace(v))
	}
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("BILI_IMAGE_BILLING"))); v == "pixels" || v == "bytes" {
		r.ImageBilling = v
	}
	if v, ok := rawInt(file.Raw, "imageTokenCap"); ok && v > 0 {
		r.ImageTokenCap = v
	}
	if v := strings.TrimSpace(os.Getenv("BILI_IMAGE_TOKEN_CAP")); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
			r.ImageTokenCap = parsed
		}
	}
	r.MessageTimestamps = true
	if v, ok := rawBool(file.Raw, "compress", "messageTimestamps"); ok {
		r.MessageTimestamps = v
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("BILI_MESSAGE_TIMESTAMPS"))) {
	case "0", "false", "no", "off":
		r.MessageTimestamps = false
	case "1", "true", "yes", "on":
		r.MessageTimestamps = true
	}
	r.AgentRetentionMS = 30000
	if v, ok := rawInt(file.Raw, "agentRetentionMs"); ok && v >= 1000 && v <= 600000 {
		r.AgentRetentionMS = v
	}
	if v := strings.TrimSpace(os.Getenv("BILI_AGENT_RETENTION_MS")); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed >= 1000 && parsed <= 600000 {
			r.AgentRetentionMS = parsed
		}
	}
	mode := ""
	if v, ok := rawString(file.Raw, "mode"); ok {
		mode = strings.ToLower(strings.TrimSpace(v))
	}
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("BILI_MODE"))); v != "" {
		mode = v
	}
	switch mode {
	case "agent":
		r.AgentMode = true
	case "", "proxy":
		r.AgentMode = false
	default:
		return nil, fmt.Errorf("mode %q: expected proxy or agent", mode)
	}

	return r, nil
}

func rawInt(raw map[string]any, key string) (int, bool) {
	if raw == nil {
		return 0, false
	}
	switch v := raw[key].(type) {
	case float64:
		return int(v), true
	case jsonkit.Number:
		n, err := v.Int64()
		return int(n), err == nil
	}
	return 0, false
}

func rawString(raw map[string]any, key string) (string, bool) {
	if raw == nil {
		return "", false
	}
	v, ok := raw[key].(string)
	return v, ok
}

func rawBool(raw map[string]any, keys ...string) (bool, bool) {
	if raw == nil {
		return false, false
	}
	var cur any = raw
	for _, key := range keys {
		m, ok := cur.(map[string]any)
		if !ok {
			return false, false
		}
		cur = m[key]
	}
	v, ok := cur.(bool)
	return v, ok
}
