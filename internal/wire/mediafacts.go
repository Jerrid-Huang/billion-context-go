package wire

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"image"
	"image/draw"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"regexp"
	"strings"
	"sync"
	"unsafe"

	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/webp"

	"billioncontext/internal/core"
)

var (
	mediaDataURLRE   = regexp.MustCompile(`(?i)^data:[^;,]*?(;base64)?,.+$`)
	mediaHTTPRE      = regexp.MustCompile(`^https?://`)
	mediaEphemeralRE = regexp.MustCompile(`(?i)^(x-(amz|goog|ms|cf|r2|oss|azure|obs|cos|bce)-.*|(expires?|expiry|exp|ttl|signature|sig|session-token|security-token|token|auth))$`)
)

// IsInlineDataURL reports whether s is a data: URL whose payload is embedded.
func IsInlineDataURL(s string) bool {
	return s != "" && mediaDataURLRE.MatchString(s)
}

// LooksEphemeralSignedURL reports whether ref is an HTTP(S) URL carrying a
// signed/expiring query marker. Such handles are not durable re-access paths.
func LooksEphemeralSignedURL(ref string) bool {
	if !mediaHTTPRE.MatchString(ref) {
		return false
	}
	q := strings.Index(ref, "?")
	if q == -1 {
		return false
	}
	for _, pair := range strings.Split(ref[q+1:], "&") {
		name := pair
		if eq := strings.Index(pair, "="); eq != -1 {
			name = pair[:eq]
		}
		if name != "" && mediaEphemeralRE.MatchString(name) {
			return true
		}
	}
	return false
}

// AddMediaRef records one durable re-access handle on msg. Inline data URLs and
// ephemeral signed URLs are ignored, matching the kernel's fold contract.
func AddMediaRef(msg *core.CoreMessage, ref string) {
	if msg == nil || ref == "" || IsInlineDataURL(ref) || LooksEphemeralSignedURL(ref) {
		return
	}
	for _, existing := range msg.MediaRefs {
		if existing == ref {
			msg.MediaPayload = true
			return
		}
	}
	msg.MediaRefs = append(msg.MediaRefs, ref)
	msg.MediaSeeds = append(msg.MediaSeeds, ref)
	msg.MediaPayload = true
}

// AddMediaSeed records one media payload (decoded bytes or a durable reference)
// for identity hashing. It is protocol-free: wire codecs call it while
// projecting, and MessageIdentity hashes the resulting sequence.
//
// ImageFacts is what one decode pass yields for an inline image: the canonical
// pixel identity and the dimensions needed for image-token estimation. The
// decoded pixels themselves are discarded after the pass.
type ImageFacts struct {
	Seed   string
	Width  int
	Height int
}

// imageFactsCacheMaxEntries bounds the process-wide cache of decode results.
// Each entry holds only the hash identity and dimensions, never decoded pixels.
const imageFactsCacheMaxEntries = 4096

var imageFactsCache = struct {
	mu      sync.RWMutex
	entries map[[sha256.Size]byte]ImageFacts
}{entries: make(map[[sha256.Size]byte]ImageFacts)}

func imageFactsCacheKey(data string) [sha256.Size]byte {
	return sha256.Sum256(unsafe.Slice(unsafe.StringData(data), len(data)))
}

// ImageFactsOfBase64 returns the content identity and dimensions of an inline
// image payload. The image is decoded to canonical NRGBA pixels once: the same
// traversal hashes the pixels and records their width/height. Payloads that are
// not decodable images keep the decoded-byte hash fallback and zero dimensions.
// Results are memoized by payload bytes so repeated history replay does not
// decode the same image again.
func ImageFactsOfBase64(data string) ImageFacts {
	if data == "" {
		return ImageFacts{}
	}
	key := imageFactsCacheKey(data)
	imageFactsCache.mu.RLock()
	cached, ok := imageFactsCache.entries[key]
	imageFactsCache.mu.RUnlock()
	if ok {
		return cached
	}
	facts := computeImageFactsOfBase64(data)
	imageFactsCache.mu.Lock()
	if len(imageFactsCache.entries) >= imageFactsCacheMaxEntries {
		for existing := range imageFactsCache.entries {
			delete(imageFactsCache.entries, existing)
			break
		}
	}
	imageFactsCache.entries[key] = facts
	imageFactsCache.mu.Unlock()
	return facts
}

func computeImageFactsOfBase64(data string) ImageFacts {
	decoded, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		sum := sha256.Sum256([]byte(data))
		return ImageFacts{Seed: "sha256:" + hex.EncodeToString(sum[:])}
	}
	if seed, width, height, ok := pixelMediaSeed(decoded); ok {
		return ImageFacts{Seed: seed, Width: width, Height: height}
	}
	sum := sha256.Sum256(decoded)
	return ImageFacts{Seed: "sha256:" + hex.EncodeToString(sum[:])}
}

// MediaSeedOfBase64 is ImageFactsOfBase64's identity-only view.
func MediaSeedOfBase64(data string) string { return ImageFactsOfBase64(data).Seed }

// TextContentPart builds one ordered text segment in the shared
// user/tool-result content shape.
func TextContentPart(text string) core.ContentPart {
	return core.ContentPart{Kind: core.ContentPartText, Text: text}
}

// ImageContentPartFromBase64 builds one image segment and reuses the single
// decode/hash pass for its width, height and encoded length.
func ImageContentPartFromBase64(data, mediaType string) core.ContentPart {
	facts := ImageFactsOfBase64(data)
	return core.ContentPart{
		Kind:            core.ContentPartImage,
		ImageSeed:       facts.Seed,
		ImageWidth:      facts.Width,
		ImageHeight:     facts.Height,
		ImageEncodedLen: len(data),
		ImageMediaType:  mediaType,
	}
}

// ImageContentPartFromSeed builds one image segment whose identity is a URL,
// opaque seed or already-computed pixel hash.
func ImageContentPartFromSeed(seed, mediaType string) core.ContentPart {
	return core.ContentPart{Kind: core.ContentPartImage, ImageSeed: seed, ImageMediaType: mediaType}
}

// pixelMediaSeed decodes an image and hashes its canonical NRGBA pixels. The
// hash includes dimensions so differently shaped images cannot collide. Only
// this hash is kept; the decoded image is not reused or re-encoded anywhere.
func pixelMediaSeed(data []byte) (string, int, int, bool) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return "", 0, 0, false
	}
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return "", 0, 0, false
	}
	normalized := image.NewNRGBA(image.Rect(0, 0, w, h))
	draw.Draw(normalized, normalized.Bounds(), img, bounds.Min, draw.Src)
	digest := sha256.New()
	digest.Write([]byte("bili-image-pixels-v1\x00"))
	var dims [8]byte
	binary.BigEndian.PutUint32(dims[0:4], uint32(w))
	binary.BigEndian.PutUint32(dims[4:8], uint32(h))
	digest.Write(dims[:])
	digest.Write(normalized.Pix)
	return "sha256:" + hex.EncodeToString(digest.Sum(nil)), w, h, true
}
func AddMediaSeed(msg *core.CoreMessage, seed string) {
	if msg == nil || seed == "" {
		return
	}
	msg.MediaSeeds = append(msg.MediaSeeds, seed)
	msg.MediaPayload = true
}

// MarkMedia records that msg carries payload outside Text.
func MarkMedia(msg *core.CoreMessage) {
	if msg != nil {
		msg.MediaPayload = true
	}
}

// MarkMediaUnrecoverable records that folding msg would destroy a payload with
// no durable re-access handle.
func MarkMediaUnrecoverable(msg *core.CoreMessage) {
	if msg != nil {
		msg.MediaPayload = true
		msg.MediaUnrecoverable = true
		if len(msg.MediaSeeds) == 0 {
			msg.MediaSeeds = append(msg.MediaSeeds, "\x00unrecoverable")
		}
	}
}
