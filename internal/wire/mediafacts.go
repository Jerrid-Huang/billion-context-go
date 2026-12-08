package wire

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"regexp"
	"strings"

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
// MediaSeedOfBase64 returns the content identity of an inline payload: the
// sha256 of its decoded bytes. Every lane uses it, so the same image has the
// same identity whichever agent sends it, and a re-encode changes the seed
// exactly as the bytes changed. Computing it once at parse time also keeps the
// unit hash from hashing megabytes of base64 on every request.
func MediaSeedOfBase64(data string) string {
	if data == "" {
		return ""
	}
	decoded, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		sum := sha256.Sum256([]byte(data))
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	sum := sha256.Sum256(decoded)
	return "sha256:" + hex.EncodeToString(sum[:])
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
