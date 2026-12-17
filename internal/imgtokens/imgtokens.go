// Package imgtokens estimates the image share of a raw request body.
//
// The kernel's token model only sees text: wire codecs move inline media into
// sidecars while the bytes are forwarded verbatim. Every fit decision built on
// the text-only estimate therefore undercounts image-bearing payloads. This
// package mirrors src/image-tokens.ts in the TypeScript product:
//
//   - pixels (default): parse the container header and charge the OpenAI
//     high-detail tile model, 85 + 170 tiles, with a flat fallback when the
//     container cannot be parsed.
//   - bytes: charge ceil(base64Length/4), matching chars/4 token estimation.
//
// Remote URLs get a flat conservative cost; opaque/custom parts are charged
// proportionally to their serialized size so small carrier parts do not get
// overpriced by orders of magnitude. Every per-image cost is clamped by the
// configured cap (0 means no cap; BILI_IMAGE_TOKEN_CAP wins over config).
package imgtokens

import (
	"billioncontext/internal/jsonkit"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"math"
	"os"
	"strconv"
	"strings"
)

// Billing modes.
const (
	BillingAuto   = "auto"
	BillingPixels = "pixels"
	BillingBytes  = "bytes"
)

// Costs mirror the TypeScript constants.
const (
	RemoteImageTokens        = 4096
	PixelImageFallbackTokens = 16384
	tileEdge                 = 512
	tileShortSide            = 768
	tileMaxEdge              = 2048
	headerScanChars          = 64
	jpegScanChars            = 350000
)

// ResolveBilling maps a configured mode to the effective mode. Explicit
// "bytes" opts into byte billing; everything else resolves to pixels.
func ResolveBilling(mode string) string {
	if strings.EqualFold(strings.TrimSpace(mode), BillingBytes) {
		return BillingBytes
	}
	return BillingPixels
}

// EffectiveCap applies the env override first, then the configured cap.
func EffectiveCap(configured int) int {
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv("BILI_IMAGE_TOKEN_CAP"))); err == nil && v > 0 {
		return v
	}
	if configured > 0 {
		return configured
	}
	return 0
}

func applyCap(cost, configured int) int {
	if cap := EffectiveCap(configured); cap > 0 && cost > cap {
		return cap
	}
	return cost
}

// DecodeImageDims parses PNG/GIF/BMP/WebP/JPEG dimensions from the leading
// base64 characters without decoding the whole image.
func DecodeImageDims(b64 string) (int, int, bool) {
	return imageDimsFromB64([]byte(b64))
}

// Base64ImageCost returns the estimated token cost of one inline base64 image
// under the configured billing mode and cap.
func Base64ImageCost(b64, billing string, configuredCap int) int {
	return base64ImageCost(b64, ResolveBilling(billing), configuredCap)
}

// ImageCost uses dimensions already obtained from the image decode/hash pass
// when available, avoiding a second image-header parse. It falls back to
// Base64ImageCost for callers that only have the encoded payload.
func ImageCost(b64 string, width, height int, billing string, configuredCap int) int {
	mode := ResolveBilling(billing)
	if mode == BillingPixels && width > 0 && height > 0 {
		return applyCap(PixelTileEstimate(width, height), configuredCap)
	}
	if mode == BillingBytes {
		return applyCap((len(b64)+3)/4, configuredCap)
	}
	return base64ImageCost(b64, mode, configuredCap)
}

// ImagePartCost estimates one ordered content-part image without re-decoding
// it. Width/height/encodedLen come from the pixel-hash pass.
func ImagePartCost(width, height, encodedLen int, billing string, configuredCap int) int {
	mode := ResolveBilling(billing)
	if mode == BillingPixels {
		if width > 0 && height > 0 {
			return applyCap(PixelTileEstimate(width, height), configuredCap)
		}
		return applyCap(RemoteImageTokens, configuredCap)
	}
	if encodedLen > 0 {
		return applyCap((encodedLen+3)/4, configuredCap)
	}
	return applyCap(RemoteImageTokens, configuredCap)
}

// imageDimsFromB64 is DecodeImageDims over raw bytes, so the request walkers
// never copy a payload just to read its header.
func imageDimsFromB64(b64 []byte) (int, int, bool) {
	head := decodeB64PrefixBytes(b64, headerScanChars)
	if w, h, ok := pngDims(head); ok {
		return w, h, true
	}
	if w, h, ok := gifDims(head); ok {
		return w, h, true
	}
	if w, h, ok := bmpDims(head); ok {
		return w, h, true
	}
	if w, h, ok := webpDims(head); ok {
		return w, h, true
	}
	if len(head) >= 2 && head[0] == 0xff && head[1] == 0xd8 {
		return jpegDims(decodeB64PrefixBytes(b64, jpegScanChars))
	}
	return 0, 0, false
}

func decodeB64PrefixBytes(s []byte, chars int) []byte {
	if len(s) > chars {
		s = s[:chars]
	}
	s = bytes.TrimSpace(s)
	if n := len(s) % 4; n != 0 {
		s = s[:len(s)-n]
	}
	if out, err := base64.StdEncoding.DecodeString(string(s)); err == nil {
		return out
	}
	if out, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(string(s), "=")); err == nil {
		return out
	}
	return nil
}

func pngDims(b []byte) (int, int, bool) {
	if len(b) < 24 || b[0] != 0x89 || b[1] != 0x50 || b[2] != 0x4e || b[3] != 0x47 {
		return 0, 0, false
	}
	w := int(binary.BigEndian.Uint32(b[16:20]))
	h := int(binary.BigEndian.Uint32(b[20:24]))
	return dimsOK(w, h)
}

func gifDims(b []byte) (int, int, bool) {
	if len(b) < 10 || b[0] != 'G' || b[1] != 'I' || b[2] != 'F' {
		return 0, 0, false
	}
	w := int(binary.LittleEndian.Uint16(b[6:8]))
	h := int(binary.LittleEndian.Uint16(b[8:10]))
	return dimsOK(w, h)
}

func bmpDims(b []byte) (int, int, bool) {
	if len(b) < 26 || b[0] != 'B' || b[1] != 'M' {
		return 0, 0, false
	}
	w := int(binary.LittleEndian.Uint32(b[18:22]))
	h := int(int32(binary.LittleEndian.Uint32(b[22:26])))
	if h < 0 {
		h = -h
	}
	return dimsOK(w, h)
}

func webpDims(b []byte) (int, int, bool) {
	if len(b) < 30 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WEBP" {
		return 0, 0, false
	}
	fourcc := string(b[12:16])
	switch fourcc {
	case "VP8 ":
		if b[23] != 0x9d || b[24] != 0x01 || b[25] != 0x2a {
			return 0, 0, false
		}
		w := int(binary.LittleEndian.Uint16(b[26:28]) & 0x3fff)
		h := int(binary.LittleEndian.Uint16(b[28:30]) & 0x3fff)
		return dimsOK(w, h)
	case "VP8L":
		if b[20] != 0x2f {
			return 0, 0, false
		}
		w := ((int(b[22])&0x3f)<<8 | int(b[21])) + 1
		h := (((int(b[24]) & 0x0f) << 10) | (int(b[23]) << 2) | ((int(b[22]) & 0xc0) >> 6)) + 1
		return dimsOK(w, h)
	case "VP8X":
		w := (int(b[24]) | int(b[25])<<8 | int(b[26])<<16) + 1
		h := (int(b[27]) | int(b[28])<<8 | int(b[29])<<16) + 1
		return dimsOK(w, h)
	}
	return 0, 0, false
}

func jpegDims(b []byte) (int, int, bool) {
	if len(b) < 4 || b[0] != 0xff || b[1] != 0xd8 {
		return 0, 0, false
	}
	off := 2
	for off+4 <= len(b) {
		if b[off] != 0xff {
			off++
			continue
		}
		marker := b[off+1]
		if marker == 0xd8 || marker == 0x01 || (marker >= 0xd0 && marker <= 0xd9) {
			off += 2
			continue
		}
		if marker == 0xda {
			break
		}
		segLen := int(binary.BigEndian.Uint16(b[off+2 : off+4]))
		if segLen < 2 {
			break
		}
		if marker >= 0xc0 && marker <= 0xcf && marker != 0xc4 && marker != 0xc8 && marker != 0xcc {
			if off+9 > len(b) {
				break
			}
			h := int(binary.BigEndian.Uint16(b[off+5 : off+7]))
			w := int(binary.BigEndian.Uint16(b[off+7 : off+9]))
			return dimsOK(w, h)
		}
		off += 2 + segLen
	}
	return 0, 0, false
}

func dimsOK(w, h int) (int, int, bool) {
	if w > 0 && h > 0 {
		return w, h, true
	}
	return 0, 0, false
}

// PixelTileEstimate implements OpenAI's high-detail tile model.
func PixelTileEstimate(w, h int) int {
	sw, sh := float64(w), float64(h)
	shortSide := math.Min(sw, sh)
	if shortSide > 0 && shortSide < tileShortSide {
		s := tileShortSide / shortSide
		sw *= s
		sh *= s
	}
	longSide := math.Max(sw, sh)
	if longSide > tileMaxEdge {
		s := tileMaxEdge / longSide
		sw *= s
		sh *= s
	}
	tiles := math.Ceil(sw/tileEdge) * math.Ceil(sh/tileEdge)
	return 85 + 170*int(tiles)
}

func base64ImageCost(b64, billing string, cap int) int {
	return base64ImageCostBytes([]byte(b64), billing, cap)
}

func base64ImageCostBytes(b64 []byte, billing string, cap int) int {
	if billing == BillingPixels {
		if w, h, ok := imageDimsFromB64(b64); ok {
			return applyCap(PixelTileEstimate(w, h), cap)
		}
		return applyCap(PixelImageFallbackTokens, cap)
	}
	return applyCap((len(b64)+3)/4, cap)
}

func costForURL(url, billing string, cap int) int {
	return costForURLBytes([]byte(url), billing, cap)
}

func costForURLBytes(url []byte, billing string, cap int) int {
	if bytes.HasPrefix(url, []byte("data:")) {
		if i := bytes.Index(url, []byte("base64,")); i >= 0 {
			return base64ImageCostBytes(url[i+len("base64,"):], billing, cap)
		}
	}
	return applyCap(RemoteImageTokens, cap)
}

func oc(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func arr(v any) []any {
	a, _ := v.([]any)
	return a
}

func urlOf(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	if m := oc(v); m != nil {
		if s, ok := m["url"].(string); ok {
			return s
		}
	}
	return ""
}

func opaquePartCost(part map[string]any, cap int) int {
	raw, err := jsonkit.Marshal(part)
	if err != nil {
		return 0
	}
	return applyCap((len(raw)+3)/4, cap)
}

// TokensInParsedBody walks a decoded wire body. Billing must be the resolved
// mode ("pixels" or "bytes"); an empty value resolves to pixels.
func TokensInParsedBody(protocol string, body any, billing string, configuredCap int) int {
	root := oc(body)
	if root == nil {
		return 0
	}
	billing = ResolveBilling(billing)
	total := 0

	if protocol == "google" {
		contents := arr(root["contents"])
		for _, c := range contents {
			cm := oc(c)
			if cm == nil {
				continue
			}
			for _, p := range arr(cm["parts"]) {
				part := oc(p)
				if part == nil {
					continue
				}
				if inline := oc(part["inlineData"]); inline != nil {
					if data, ok := inline["data"].(string); ok {
						total += base64ImageCost(data, billing, configuredCap)
						continue
					}
				}
				if file := oc(part["fileData"]); file != nil {
					if uri, ok := file["fileUri"].(string); ok {
						total += costForURL(uri, billing, configuredCap)
						continue
					}
				}
				if _, ok := part["text"].(string); ok {
					continue
				}
				if oc(part["functionCall"]) != nil || oc(part["functionResponse"]) != nil || oc(part["videoMetadata"]) != nil {
					continue
				}
				total += opaquePartCost(part, configuredCap)
			}
		}
		return total
	}

	if protocol == "responses" {
		for _, itemValue := range arr(root["input"]) {
			item := oc(itemValue)
			if item == nil {
				continue
			}
			parts := arr(item["content"])
			if parts == nil {
				parts = responsesToolImageParts(item)
			}
			for _, p := range parts {
				part := oc(p)
				if part == nil {
					continue
				}
				if part["type"] == "input_image" {
					if url := urlOf(part["image_url"]); url != "" {
						total += costForURL(url, billing, configuredCap)
					}
					continue
				}
				if item["type"] == "message" && item["role"] == "user" && part["type"] != "input_text" && part["type"] != "output_text" {
					total += opaquePartCost(part, configuredCap)
				}
			}
		}
		return total
	}

	for _, mValue := range arr(root["messages"]) {
		m := oc(mValue)
		if m == nil {
			continue
		}
		for _, p := range arr(m["content"]) {
			part := oc(p)
			if part == nil {
				continue
			}
			switch protocol {
			case "openai":
				if part["type"] == "image_url" {
					if url := urlOf(part["image_url"]); url != "" {
						total += costForURL(url, billing, configuredCap)
					}
					continue
				}
				if part["type"] == "file" {
					file := oc(part["file"])
					ref := ""
					if s, ok := file["file_data"].(string); ok {
						ref = s
					} else if s, ok := file["url"].(string); ok {
						ref = s
					}
					if ref != "" {
						total += costForURL(ref, billing, configuredCap)
					} else {
						total += applyCap(RemoteImageTokens, configuredCap)
					}
					continue
				}
				if part["type"] == "text" {
					continue
				}
				if m["role"] == "user" {
					total += opaquePartCost(part, configuredCap)
				}
			case "anthropic":
				if part["type"] == "image" {
					src := oc(part["source"])
					if src != nil && src["type"] == "base64" {
						if data, ok := src["data"].(string); ok {
							total += base64ImageCost(data, billing, configuredCap)
							continue
						}
					} else if src != nil && src["type"] == "url" {
						if url, ok := src["url"].(string); ok {
							total += costForURL(url, billing, configuredCap)
						}
					}
					continue
				}
				if part["type"] == "redacted_thinking" {
					if data, ok := part["data"].(string); ok {
						total += applyCap((len(data)+3)/4, configuredCap)
						continue
					}
				}
				if part["type"] == "tool_result" {
					if nested := arr(part["content"]); nested != nil {
						for _, cValue := range nested {
							c := oc(cValue)
							if c == nil || c["type"] == "text" {
								continue
							}
							src := oc(c["source"])
							if src != nil && src["type"] == "base64" {
								if data, ok := src["data"].(string); ok {
									total += base64ImageCost(data, billing, configuredCap)
									continue
								}
							}
							if src != nil && src["type"] == "url" {
								if url, ok := src["url"].(string); ok {
									total += costForURL(url, billing, configuredCap)
									continue
								}
							}
							total += opaquePartCost(c, configuredCap)
						}
						continue
					}
				}
			}
		}
	}
	return total
}

func responsesToolImageParts(item map[string]any) []any {
	if item["type"] != "function_call_output" && item["type"] != "custom_tool_call_output" {
		return nil
	}
	output := arr(item["output"])
	if output == nil {
		return nil
	}
	hasImage := false
	for _, p := range output {
		part := oc(p)
		if part == nil {
			return nil
		}
		if part["type"] == "input_text" {
			if _, ok := part["text"].(string); ok {
				continue
			}
			return nil
		}
		if part["type"] == "input_image" {
			if _, ok := part["image_url"].(string); ok {
				hasImage = true
				continue
			}
		}
		return nil
	}
	if !hasImage {
		return nil
	}
	return output
}

// CountImagesInParsedBody mirrors the TypeScript #1843 L1 walkers. The branch
// shapes must stay in lockstep with TokensInParsedBody or learned per-image
// costs would attribute text mass to images.
func CountImagesInParsedBody(protocol string, body any) int {
	root := oc(body)
	if root == nil {
		return 0
	}
	count := 0
	if protocol == "google" {
		for _, c := range arr(root["contents"]) {
			cm := oc(c)
			if cm == nil {
				continue
			}
			for _, p := range arr(cm["parts"]) {
				part := oc(p)
				if part == nil {
					continue
				}
				if inline := oc(part["inlineData"]); inline != nil {
					if _, ok := inline["data"].(string); ok {
						count++
						continue
					}
				}
				if file := oc(part["fileData"]); file != nil {
					if _, ok := file["fileUri"].(string); ok {
						count++
						continue
					}
				}
				if _, ok := part["text"].(string); ok {
					continue
				}
				if oc(part["functionCall"]) != nil || oc(part["functionResponse"]) != nil || oc(part["videoMetadata"]) != nil {
					continue
				}
				count++
			}
		}
		return count
	}
	if protocol == "responses" {
		for _, itemValue := range arr(root["input"]) {
			item := oc(itemValue)
			if item == nil {
				continue
			}
			parts := arr(item["content"])
			if parts == nil {
				parts = responsesToolImageParts(item)
			}
			for _, p := range parts {
				part := oc(p)
				if part == nil {
					continue
				}
				if part["type"] == "input_image" {
					if urlOf(part["image_url"]) != "" {
						count++
					}
					continue
				}
				if item["type"] == "message" && item["role"] == "user" && part["type"] != "input_text" && part["type"] != "output_text" {
					count++
				}
			}
		}
		return count
	}
	for _, mValue := range arr(root["messages"]) {
		m := oc(mValue)
		if m == nil {
			continue
		}
		for _, p := range arr(m["content"]) {
			part := oc(p)
			if part == nil {
				continue
			}
			if protocol == "openai" {
				if part["type"] == "image_url" {
					if urlOf(part["image_url"]) != "" {
						count++
					}
					continue
				}
				if part["type"] == "file" {
					count++
					continue
				}
				if part["type"] == "text" {
					continue
				}
				if m["role"] == "user" {
					count++
				}
				continue
			}
			if part["type"] == "image" {
				src := oc(part["source"])
				if src != nil {
					if src["type"] == "base64" {
						if _, ok := src["data"].(string); ok {
							count++
						}
					} else if src["type"] == "url" {
						if _, ok := src["url"].(string); ok {
							count++
						}
					}
				}
				continue
			}
			if part["type"] == "redacted_thinking" {
				if _, ok := part["data"].(string); ok {
					count++
				}
				continue
			}
			if part["type"] == "tool_result" {
				for _, c := range arr(part["content"]) {
					inner := oc(c)
					if inner == nil || inner["type"] == "text" {
						continue
					}
					count++
				}
			}
		}
	}
	return count
}

// CountImagesInRawBody is the raw-buffer entry point, gated by the same
// cheap probe as TokensInRawBody.
func CountImagesInRawBody(protocol string, raw []byte) int {
	if !bodyHasImagesProbe(protocol, raw) {
		return 0
	}
	w := &rawWalker{proto: protocol, mode: modeCount}
	return w.run(raw)
}

// TokensInRawBody is the raw-buffer entry point. It probes for image markers
// before paying for a JSON scan; most bodies carry no images.
func TokensInRawBody(protocol string, raw []byte, billing string, configuredCap int) int {
	if !bodyHasImagesProbe(protocol, raw) {
		return 0
	}
	w := &rawWalker{proto: protocol, billing: ResolveBilling(billing), cap: configuredCap, mode: modeCost}
	return w.run(raw)
}

func bodyHasImagesProbe(protocol string, s []byte) bool {
	contains := func(needle string) bool { return bytes.Contains(s, []byte(needle)) }
	switch protocol {
	case "google":
		return contains("inlineData") || contains("fileData")
	case "responses":
		return contains("input_image") || contains(`"content":[`) || contains(`"content": [`)
	case "openai":
		return contains("image_url") || contains(`"type":"file"`) || contains(`"type": "file"`) || contains(`"content":[`) || contains(`"content": [`)
	default:
		return contains(`"type":"image"`) || contains(`"type": "image"`) || contains(`"type":"redacted_thinking"`) || contains(`"type":"document"`)
	}
}
