# CoreMessage / ContentPart Redesign Requirements

> **Superseded (historical).** This was a working agreement during an earlier
> refactor; it conflicts with the current design in several places (whitespace
> stripping, domain-separated hashes, parsed token metadata, generation
> boundary handling) and is kept only as a historical record. The authoritative
> specification is [pipeline-redesign-spec.md](pipeline-redesign-spec.md).

Status: historical working agreement, written 2026-12-24. Superseded.
## Safety / deployment
- Do NOT replace or restart the running bili-go service during development. Do not overwrite build/bili or run systemctl restart bili-go.service until explicitly told.
- Keep code changes buildable/testable with go test ./... and go build ./... without touching the live service binary.
- No old-persisted-block compatibility is required; legacy hash/fallback code must be removed, not kept alongside the new model.

## Core data model
- ContentPart is a content BLOCK, not a message: it has only type/kind + raw original protocol JSON block.
  - raw is the complete original protocol JSON block for that content block.
  - No parsed fields cached on ContentPart (no text/image seed/url/width/height/len).
- CoreMessage is the message-level object:
  - remove Text, CanonicalArgs, ImagePart, HasImage, ImageBase64, ImageMediaType, ImageWidth, ImageHeight, MediaRefs, MediaSeeds, MediaPayload, MediaUnrecoverable, and all message-level Raw* fields.
  - remove RawUnchangedBlock, RawUnchangedText, RawAnthropicBlock/Message, RawOpenaiContent/Parts, RawResponsesItem, RawGoogleParts from the message model/render hints.
  - ContentParts is the only body content representation (plus tool-call/reasoning structures as applicable).
  - message-level metadata is limited to speaker/role (plus tool semantic fields on tool messages: tool name, call id, canonicalized args temporarily, output).
- Tool call arguments are handled separately, not as ContentParts. CanonicalArgs must be computed temporarily during unit identity calculation, not stored on CoreMessage.
- Per-message protocol metadata to drop: OpenAI extra/raw/refusal/audio/annotations/legacy fields; Anthropic extra/raw and cache_control; Google extra/raw; Responses message item id/status/type/extra/raw envelope.

## Speaker identity / merging
- OpenAI message.name is folded into speaker role/identity.
- Speaker identity = role + optional name; it must be part of unit hash (different speakers saying identical content are different identities).
- Wire rendering must still emit separate protocol role and name fields (e.g. OpenAI role + name), not a composite string.
- Merge consecutive messages from the same speaker when they are ordinary non-reasoning/non-tool/non-tool-result messages.
- Never merge across reasoning, tool call, tool result, or role/speaker change.
- Merged CoreMessage holds all original ContentParts in order; do not flatten to one text field.

## Per-lane decoding and Responses mapping
- Decoders produce ContentParts from protocol content blocks, not whole message envelopes.
- Responses:
  - a type=message item maps to one CoreMessage: role/name -> speaker; inner content entries (input_text/input_image/output_text/...) -> ContentParts.
  - discard message item id/status/type/extra/raw envelope.
  - atomic function_call/custom_tool_call -> tool call structures; call_id/name/arguments|input are kept.
  - atomic function_call_output/custom_tool_call_output -> tool result structures; call_id/output are kept.
  - reasoning item -> reasoning structure; keep only fields needed for reasoning replay; discard id/status/extra.
  - cache_control is not supported; strip it from raw blocks during decode/render too, not just from CoreMessage fields.
  - previous_response_id is request-level; reject it immediately at inbound (400-style client error) and never forward it upstream.
- OpenAI: keep role(+name merged), tool_calls/tool_call_id; drop other message-level metadata.
- Anthropic: message-level only role; block content becomes ContentParts; strip cache_control from block raw as well.
- Google: message-level only role; parts become ContentParts; inlineData and fileData handled as image raw types.

## Lane interfaces (one parse per raw block at unit build)
- Each lane provides two extraction interfaces:
  1. text raw block -> decoded text hash + token count;
  2. image raw block -> hash + token count.
- Google must also handle inlineData and fileData through the image interface.
- Text extraction: decode the raw text once; strip all whitespace and all invisible characters; hash the resulting UTF-8 bytes; compute token count on the original text content (tokenization must reflect what is sent, not the whitespace-stripped hash form).
- NO Unicode NFC/NFD normalization. No other canonicalization of text codepoints.
- Image extraction:
  - URL image: hash the URL string directly (SHA-256 with a clear domain prefix); no URL normalization, no signed-URL special handling, no fetching.
  - inlineData/fileData/embedded image data: hash the original data / original base64 content directly (NO image pixel decoding, NO image re-encoding, NO pixel hash).
  - Hash must use a domain separator / type tag to distinguish text, URL image, raw-data image.
  - Token estimation can temporarily parse metadata needed for image token billing (e.g. header width/height, encoded length) but must not decode pixels or retain these fields on CoreMessage/ContentPart.
- ContentParts are parsed exactly once during unit construction/finalization; hash, token count, image count and image token metadata are computed from that single parse and temporary values are discarded.
- Unit token count is cached on the unit/session as previously agreed; no per-render retokenization.

## Identity hashing
- Do not special-case sha256 strings or image handle/placeholder text: treat them as ordinary text.
- Remove canonicalImageText / image handle regex / placeholder normalization.
- Remove stripToolMarkup / DSML cleanup; no evidence supports DSML cross-protocol divergence, and DSML in body is protocol-stable.
- Strip all whitespace and all invisible Unicode characters (not only unicode.IsSpace + BOM/ZWSP; include Zero-width joiner/non-joiner, soft hyphen, bidi controls, format/control characters, variation selectors, etc.) in the one-pass text decode.
- Hash per part, then concatenate parts in order with fixed-length/type-tagged part hashes, then outer unit hash.
- Outer unit hash includes speaker identity (role+name) and content type; tool unit hash includes tool name, canonicalized args computed temporarily, result part hashes, call image hashes.
- Remove legacy hash compatibility (legacyHashUnit/LegacyIDs/DroppedLegacyIDs/flat_compat/timing legacy_hash already removed; confirm no remnants).

## Unit building and metadata
- Unit construction parses each raw ContentPart once and computes:
  - image count,
  - temporary image width/height/encoded length for token billing (not stored),
  - per-part hash and unit identity hash,
  - unit text/image token total (cached on unit).
- No image seed/width/height/encoded length persisted in CoreMessage/ContentPart.
- Tool call args canonicalized temporarily while building tool unit; no CanonicalArgs field on CoreMessage.
- Message-level metadata that does not enter unit hash must not cause matching changes; but renderer must use the kept protocol fields + ContentParts raw to reconstruct wire envelopes.

## Rendering
- Render from CoreMessage speaker/role + tool fields + ContentParts raw blocks; reconstruct protocol message envelope.
- OpenAI renderer splits composite speaker back into role + name fields.
- Do not emit cache_control, message id/status, previous_response_id, or discarded extra/raw metadata.
- Raw content blocks stay byte-faithful to original; do not strip whitespace/invisible characters for rendering.
- Tool calls/results render using separate tool structures, not ContentParts.

## Verification
- Update/add tests for all decoders/renderers (OpenAI, Anthropic, Google, Responses), unit builder, hash, token cache, flat view, ledger.
- Cover: speaker name in hash; cache_control stripped from raw; previous_response_id inbound rejection; Responses message item -> CoreMessage + ContentParts; mixed tool/text/reasoning split; invisible char stripping; URL/inlineData/fileData direct hash; single parse/temporary metadata; merge never crosses reasoning/tool/role; no legacy compatibility.
- Run go test -count=1 ./... and go build ./...; do NOT deploy/restart live service.
