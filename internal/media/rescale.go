// Package media downscales outbound image payloads before they leave bili.
// The caller's request body is never modified; only the egress copy is
// re-encoded, so identity and token accounting keep seeing the original bytes.
package media

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"math"
	"strconv"
	"strings"
	"sync"

	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
)

// Constants mirror the TypeScript image-rescale pass.
const (
	RescaleTriggerBytes = 100 * 1024
	KeepRatio           = 0.8
	JPEGQuality         = 80
	EncodeCacheMax      = 512
	DefaultMaxDim       = 1600
	MinMaxDim           = 128
)

// Result is one successful downscale.
type Result struct {
	Base64     string
	Width      int
	Height     int
	OrigWidth  int
	OrigHeight int
	OrigBytes  int
	NewBytes   int
	Mime       string
	Fresh      bool
}

// Engine owns the per-process encode cache. It is safe for concurrent use.
type Engine struct {
	mu     sync.Mutex
	maxDim int
	cache  map[string]*Result
	order  []string
}

// NewEngine builds an engine. maxDim below MinMaxDim falls back to the default.
func NewEngine(maxDim int) *Engine {
	if maxDim < MinMaxDim {
		maxDim = DefaultMaxDim
	}
	return &Engine{maxDim: maxDim, cache: map[string]*Result{}}
}

// MaxDim returns the effective longest-edge limit.
func (e *Engine) MaxDim() int {
	if e == nil {
		return DefaultMaxDim
	}
	return e.maxDim
}

// Resize returns a downscaled copy of a base64 image, or nil when the image is
// unsupported, below the gate, or the re-encode does not save enough bytes.
func (e *Engine) Resize(mediaType, b64 string) *Result {
	if e == nil || b64 == "" {
		return nil
	}
	mime := normalizeMime(mediaType)
	if mime == "" {
		return nil
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil
	}
	gated := cfg.Width > e.maxDim || cfg.Height > e.maxDim || len(raw) > RescaleTriggerBytes
	if !gated {
		return nil
	}

	hash := sha256.Sum256([]byte(b64))
	key := hex.EncodeToString(hash[:])

	e.mu.Lock()
	if cached, ok := e.cache[key]; ok {
		e.mu.Unlock()
		if cached == nil {
			return nil
		}
		copy := *cached
		copy.Fresh = false
		return &copy
	}
	e.mu.Unlock()

	result := e.encode(mime, raw, cfg, b64)

	e.mu.Lock()
	if len(e.order) >= EncodeCacheMax {
		oldest := e.order[0]
		e.order = e.order[1:]
		delete(e.cache, oldest)
	}
	if result == nil {
		e.cache[key] = nil
	} else {
		copy := *result
		e.cache[key] = &copy
	}
	e.order = append(e.order, key)
	e.mu.Unlock()

	if result == nil {
		return nil
	}
	out := *result
	out.Fresh = true
	return &out
}

func (e *Engine) encode(mime string, raw []byte, cfg image.Config, b64 string) *Result {
	src, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil
	}
	ow, oh := cfg.Width, cfg.Height
	scale := math.Min(1, float64(e.maxDim)/float64(max(ow, oh)))
	if scale >= 1 && len(raw) <= RescaleTriggerBytes {
		return nil
	}
	tw := max(1, int(math.Round(float64(ow)*scale)))
	th := max(1, int(math.Round(float64(oh)*scale)))
	var target image.Image = src
	if tw != ow || th != oh {
		dst := image.NewRGBA(image.Rect(0, 0, tw, th))
		draw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Over, nil)
		target = dst
	}
	var out bytes.Buffer
	switch mime {
	case "image/jpeg":
		if err := jpeg.Encode(&out, target, &jpeg.Options{Quality: JPEGQuality}); err != nil {
			return nil
		}
	case "image/png":
		if err := png.Encode(&out, target); err != nil {
			return nil
		}
	default:
		// bmp has no stdlib/x-image encoder; leave it untouched.
		return nil
	}
	if float64(out.Len()) >= float64(len(raw))*KeepRatio {
		return nil
	}
	return &Result{
		Base64:     base64.StdEncoding.EncodeToString(out.Bytes()),
		Width:      tw,
		Height:     th,
		OrigWidth:  ow,
		OrigHeight: oh,
		OrigBytes:  len(raw),
		NewBytes:   out.Len(),
		Mime:       mime,
	}
}

func normalizeMime(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "image/png":
		return "image/png"
	case "image/jpeg", "image/jpg":
		return "image/jpeg"
	case "image/bmp":
		return "image/bmp"
	default:
		return ""
	}
}

// BuildNote renders the human-readable downscale note inserted next to the
// resized image. ref is empty when no readable anchor exists; toolArmed must be
// true only when acp_read_original_image is actually callable.
func BuildNote(r *Result, ref string, toolArmed bool) string {
	if r == nil {
		return ""
	}
	head := fmt.Sprintf("[bili][resized] \u672c\u56fe\u5df2\u964d\u91c7\u6837/downsampled: now %d\u00d7%d (%dKB), original %d\u00d7%d (%dKB)",
		r.Width, r.Height, kb(r.NewBytes), r.OrigWidth, r.OrigHeight, kb(r.OrigBytes))
	if ref != "" && toolArmed {
		ratio := float64(r.OrigBytes) / float64(r.NewBytes)
		return fmt.Sprintf("%s. (\u2248%s\u00d7) Call acp_read_original_image(%q) to read the original when full-resolution detail matters (small text, colors, alignment). \u9700\u8981\u539f\u5206\u8fa8\u7387\u7ec6\u8282\u65f6\u8c03\u7528\u8be5\u5de5\u5177\u8bfb\u53d6\u539f\u56fe,\u6309\u9700\u8bfb\u53d6\u3002",
			head, strconv.FormatFloat(ratio, 'f', 1, 64), ref)
	}
	return head + "\u3002"
}

func kb(n int) int {
	return int(math.Floor(float64(n)/1024 + 0.5))
}
