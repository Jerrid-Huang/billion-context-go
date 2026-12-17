package wire

// Canonical message identity (#3642/#3751): protocol-independent message ids,
// media fingerprints and opaque-item seeds.
//
// JSON parsing lives in internal/jsonkit and canonical rendering in
// canonical.go; this file only normalizes and hashes the identity inputs. Nothing here is
// cached: every request re-derives identities from the decoded messages so a
// changed message can never reuse a stale id.

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"io"
	"strings"
	"unicode/utf8"

	"billioncontext/internal/core"

	"golang.org/x/text/unicode/norm"
)

// CanonicalImageText is the canonical placeholder for a media part.
const CanonicalImageText = "[image]"

// CanonicalRedactedThinkingText is the canonical placeholder for a redacted thinking payload.
const CanonicalRedactedThinkingText = "[redacted_thinking]"

// MessageIDOptions holds the optional identity seed slots; nil means absent.
//
// Identity v2 is a full SHA-256 over the decoded message only: role,
// content type, tool name, tool error flag, text and media. Tool-call ids,
// model, agent, session, sequence, timestamps, thinking signatures and wire
// sidecars deliberately stay out.
type MessageIDOptions struct {
	ToolName         *string
	MediaFingerprint *string
	ToolIsError      bool
	// Media is the decoded media payload (base64 bytes or a remote URL). It is
	// hashed directly into the identity when set; MediaFingerprint remains the
	// fallback for opaque/composite media parts.
	Media *string
}

func identityHashID(s string) string {
	h := sha256.New()
	io.WriteString(h, s)
	return hex.EncodeToString(h.Sum(nil))
}

// DeriveCanonicalMessageID builds the canonical full-width message identity.
func DeriveCanonicalMessageID(role, contentType, text string, opts MessageIDOptions) string {
	h := sha256.New()
	io.WriteString(h, "bili-identity-v2\x00")
	writeIdentityField(h, "")
	writeIdentityField(h, role)
	writeIdentityField(h, contentType)
	writeIdentityOptional(h, opts.ToolName)
	if opts.ToolIsError {
		h.Write([]byte{1})
	} else {
		h.Write([]byte{0})
	}
	writeIdentityField(h, normalizeIdentityText(text))
	if opts.Media != nil {
		h.Write([]byte{2})
		writeIdentityField(h, *opts.Media)
	} else if opts.MediaFingerprint != nil {
		h.Write([]byte{1})
		writeIdentityField(h, *opts.MediaFingerprint)
	} else {
		h.Write([]byte{0})
	}
	return "h_" + hex.EncodeToString(h.Sum(nil))
}

// MessageIdentity derives the canonical identity directly from a normalized
// message. Wire codecs fill the protocol-free fields (role, content type, text,
// tool name/error and media seeds) and call this; the derivation itself never
// inspects wire-specific payloads.
func MessageIdentity(msg core.CoreMessage) string {
	text := msg.TextBody()
	if msg.ContentType == core.ContentToolCall {
		if msg.CanonicalArgs != "" {
			text = msg.CanonicalArgs
		} else {
			text = CanonicalToolArgs(text)
		}
	}
	seeds := msg.MediaSeeds
	if len(seeds) == 0 {
		switch {
		case msg.ImageBase64 != "":
			if seed := MediaSeedOfBase64(msg.ImageBase64); seed != "" {
				seeds = []string{seed}
			} else {
				seeds = []string{msg.ImageBase64}
			}
		case len(msg.MediaRefs) > 0:
			seeds = msg.MediaRefs
		}
	}
	if len(seeds) <= 1 {
		options := MessageIDOptions{ToolName: msg.ToolName, ToolIsError: msg.ToolIsError}
		if len(seeds) == 1 {
			media := seeds[0]
			options.Media = &media
		}
		return DeriveCanonicalMessageID(string(msg.Role), string(msg.ContentType), text, options)
	}
	h := sha256.New()
	io.WriteString(h, "bili-identity-v2\x00")
	writeIdentityField(h, "")
	writeIdentityField(h, string(msg.Role))
	writeIdentityField(h, string(msg.ContentType))
	writeIdentityOptional(h, msg.ToolName)
	if msg.ToolIsError {
		h.Write([]byte{1})
	} else {
		h.Write([]byte{0})
	}
	writeIdentityField(h, normalizeIdentityText(text))
	h.Write([]byte{3})
	var count [4]byte
	binary.BigEndian.PutUint32(count[:], uint32(len(seeds)))
	h.Write(count[:])
	for _, seed := range seeds {
		writeIdentityField(h, seed)
	}
	return "h_" + hex.EncodeToString(h.Sum(nil))
}

func writeIdentityField(h hash.Hash, value string) {
	var size [4]byte
	binary.BigEndian.PutUint32(size[:], uint32(len(value)))
	h.Write(size[:])
	io.WriteString(h, value)
}

func writeIdentityOptional(h hash.Hash, value *string) {
	if value == nil {
		h.Write([]byte{0})
		return
	}
	h.Write([]byte{1})
	writeIdentityField(h, *value)
}

func normalizeIdentityText(text string) string {
	if strings.IndexByte(text, '\r') >= 0 {
		text = strings.ReplaceAll(text, "\r\n", "\n")
	}
	if isASCII(text) {
		return text
	}
	return norm.NFC.String(text)
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// BaseIdentity returns the persistence key for a message id. Occurrence
// suffixes ("..._2") and rendered ref comments ("...#topic") are positional
// decorations, not identity: the same decoded message in a different position
// keeps the same identity. Non-hash ids (for example acp_summary_b1) are
// returned unchanged.
func BaseIdentity(id string) string {
	if !strings.HasPrefix(id, "h_") {
		return id
	}
	if i := strings.IndexByte(id, '#'); i >= 0 {
		id = id[:i]
	}
	for i := len(id) - 1; i > 0; i-- {
		if id[i] < '0' || id[i] > '9' {
			if i < len(id)-1 && id[i] == '_' {
				return id[:i]
			}
			return id
		}
	}
	return id
}

// ImageMediaFingerprint fingerprints an image part by its base64 payload or URL.
func ImageMediaFingerprint(base64OrURL string) string {
	return identityHashID(base64OrURL)
}
