package imgtokens

import (
	"billioncontext/internal/jsonkit"
	"bytes"
	"encoding/binary"
	"strconv"
)

// This file walks the raw request body directly instead of decoding it into a
// generic any tree. It reproduces TokensInParsedBody and
// CountImagesInParsedBody member for member, including encoding/json's
// duplicate-key rule (last one wins), its string/number/object type
// assertions, and its rejection rules: the reference implementation returns 0
// for every body encoding/json refuses, so the scanner validates syntax,
// escapes, control characters in strings, numeric float64 range and nesting
// depth exactly as encoding/json does.

const (
	protoOpenAI    = "openai"
	protoAnthropic = "anthropic"
	protoGoogle    = "google"
	protoResponses = "responses"
)

// jsonMaxDepth mirrors encoding/json's maxNestingDepth.
const jsonMaxDepth = 10000

// rawScanner is a strict reader over an already validated or still to be
// validated JSON buffer. Every method reports ok=false on malformed input.
type rawScanner struct {
	b     []byte
	i     int
	depth int
}

func (p *rawScanner) at(c byte) bool { return p.i < len(p.b) && p.b[p.i] == c }

func (p *rawScanner) skipSpace() {
	for p.i < len(p.b) {
		switch p.b[p.i] {
		case ' ', '\t', '\n', '\r':
			p.i++
		default:
			return
		}
	}
}

// readString consumes the JSON string at the opening quote and returns its raw
// interior (escapes still encoded) plus whether any escape was present.
func (p *rawScanner) readString() (inner []byte, escaped, ok bool) {
	if !p.at('"') {
		return nil, false, false
	}
	start := p.i + 1
	p.i++
	for {
		q := bytes.IndexByte(p.b[p.i:], '"')
		if q < 0 {
			return nil, false, false
		}
		q += p.i
		r := bytes.IndexByte(p.b[p.i:q], '\\')
		if r < 0 {
			if hasControlByte(p.b[p.i:q]) {
				return nil, false, false
			}
			p.i = q + 1
			return p.b[start:q], escaped, true
		}
		escaped = true
		r += p.i
		if hasControlByte(p.b[p.i:r]) {
			return nil, false, false
		}
		if r+1 >= len(p.b) {
			return nil, false, false
		}
		switch e := p.b[r+1]; e {
		case 'u':
			if r+6 > len(p.b) {
				return nil, false, false
			}
			for k := r + 2; k < r+6; k++ {
				if !isHexDigit(p.b[k]) {
					return nil, false, false
				}
			}
			p.i = r + 6
		case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			p.i = r + 2
		default:
			return nil, false, false
		}
	}
}

func (p *rawScanner) skipLiteral(lit string) bool {
	if p.i+len(lit) > len(p.b) || string(p.b[p.i:p.i+len(lit)]) != lit {
		return false
	}
	p.i += len(lit)
	return true
}

// skipNumber consumes a JSON number. encoding/json reports an error only when
// strconv.ParseFloat both returns ErrRange and a non-zero value (overflow);
// underflow to zero is accepted. Numbers too short to overflow skip ParseFloat.
func (p *rawScanner) skipNumber() bool {
	start := p.i
	if p.at('-') {
		p.i++
	}
	if p.i >= len(p.b) {
		return false
	}
	switch c := p.b[p.i]; {
	case c == '0':
		p.i++
	case c >= '1' && c <= '9':
		for p.i < len(p.b) && isDigit(p.b[p.i]) {
			p.i++
		}
	default:
		return false
	}
	if p.at('.') {
		p.i++
		if p.i >= len(p.b) || !isDigit(p.b[p.i]) {
			return false
		}
		for p.i < len(p.b) && isDigit(p.b[p.i]) {
			p.i++
		}
	}
	risky := p.i-start > 24
	if p.at('e') || p.at('E') {
		p.i++
		if p.at('+') || p.at('-') {
			p.i++
		}
		if p.i >= len(p.b) || !isDigit(p.b[p.i]) {
			return false
		}
		exp := 0
		for p.i < len(p.b) && isDigit(p.b[p.i]) {
			if exp <= 1<<20 {
				exp = exp*10 + int(p.b[p.i]-'0')
			}
			p.i++
		}
		if exp > 250 {
			risky = true
		}
	}
	if !risky {
		return true
	}
	n, err := strconv.ParseFloat(string(p.b[start:p.i]), 64)
	if err == nil {
		return true
	}
	ne, ok := err.(*strconv.NumError)
	return ok && ne.Err == strconv.ErrRange && n == 0
}

func (p *rawScanner) skipValue() bool {
	p.skipSpace()
	if p.i >= len(p.b) {
		return false
	}
	switch c := p.b[p.i]; c {
	case '"':
		_, _, ok := p.readString()
		return ok
	case '{':
		return p.skipObject()
	case '[':
		return p.skipArray()
	case 't':
		return p.skipLiteral("true")
	case 'f':
		return p.skipLiteral("false")
	case 'n':
		return p.skipLiteral("null")
	default:
		return p.skipNumber()
	}
}

func (p *rawScanner) skipObject() bool {
	if !p.at('{') {
		return false
	}
	p.depth++
	if p.depth > jsonMaxDepth {
		return false
	}
	p.i++
	p.skipSpace()
	if p.at('}') {
		p.i++
		p.depth--
		return true
	}
	for {
		if !p.at('"') {
			return false
		}
		if _, _, ok := p.readString(); !ok {
			return false
		}
		p.skipSpace()
		if !p.at(':') {
			return false
		}
		p.i++
		if !p.skipValue() {
			return false
		}
		p.skipSpace()
		if p.i >= len(p.b) {
			return false
		}
		switch p.b[p.i] {
		case ',':
			p.i++
			p.skipSpace()
		case '}':
			p.i++
			p.depth--
			return true
		default:
			return false
		}
	}
}

func (p *rawScanner) skipArray() bool {
	if !p.at('[') {
		return false
	}
	p.depth++
	if p.depth > jsonMaxDepth {
		return false
	}
	p.i++
	p.skipSpace()
	if p.at(']') {
		p.i++
		p.depth--
		return true
	}
	for {
		if !p.skipValue() {
			return false
		}
		p.skipSpace()
		if p.i >= len(p.b) {
			return false
		}
		switch p.b[p.i] {
		case ',':
			p.i++
			p.skipSpace()
		case ']':
			p.i++
			p.depth--
			return true
		default:
			return false
		}
	}
}

// objStart consumes an object's opening brace. empty reports an already closed
// object.
func (p *rawScanner) objStart() (empty, ok bool) {
	if !p.at('{') {
		return false, false
	}
	p.depth++
	if p.depth > jsonMaxDepth {
		return false, false
	}
	p.i++
	p.skipSpace()
	if p.at('}') {
		p.i++
		p.depth--
		return true, true
	}
	return false, true
}

// objKey parses the next member key and the colon after it.
func (p *rawScanner) objKey() (key []byte, ok bool) {
	if !p.at('"') {
		return nil, false
	}
	key, _, ok = p.readString()
	if !ok {
		return nil, false
	}
	p.skipSpace()
	if !p.at(':') {
		return nil, false
	}
	p.i++
	p.skipSpace()
	return key, true
}

// objSep consumes the separator after a member value.
func (p *rawScanner) objSep() (more, ok bool) {
	p.skipSpace()
	if p.i >= len(p.b) {
		return false, false
	}
	switch p.b[p.i] {
	case ',':
		p.i++
		p.skipSpace()
		return true, true
	case '}':
		p.i++
		p.depth--
		return false, true
	}
	return false, false
}

func (p *rawScanner) arrStart() (empty, ok bool) {
	if !p.at('[') {
		return false, false
	}
	p.depth++
	if p.depth > jsonMaxDepth {
		return false, false
	}
	p.i++
	p.skipSpace()
	if p.at(']') {
		p.i++
		p.depth--
		return true, true
	}
	return false, true
}

func (p *rawScanner) arrSep() (more, ok bool) {
	p.skipSpace()
	if p.i >= len(p.b) {
		return false, false
	}
	switch p.b[p.i] {
	case ',':
		p.i++
		p.skipSpace()
		return true, true
	case ']':
		p.i++
		p.depth--
		return false, true
	}
	return false, false
}

// valueExtent consumes one value and returns its raw bytes.
func (p *rawScanner) valueExtent() ([]byte, bool) {
	p.skipSpace()
	start := p.i
	if !p.skipValue() {
		return nil, false
	}
	return p.b[start:p.i], true
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isHexDigit(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// hasControlByte reports whether b holds a byte below 0x20, which JSON forbids
// inside string literals. Eight bytes are tested per iteration.
func hasControlByte(b []byte) bool {
	i := 0
	for ; i+8 <= len(b); i += 8 {
		w := binary.LittleEndian.Uint64(b[i:])
		if (w-0x2020202020202020)&^w&0x8080808080808080 != 0 {
			return true
		}
	}
	for ; i < len(b); i++ {
		if b[i] < 0x20 {
			return true
		}
	}
	return false
}

// keyIs compares a member key to a literal without allocating.
func keyIs(key []byte, lit string) bool { return string(key) == lit }

func isJSONString(v []byte) bool { return len(v) > 0 && v[0] == '"' }

func isJSONObject(v []byte) bool { return len(v) > 0 && v[0] == '{' }

func isJSONArray(v []byte) bool { return len(v) > 0 && v[0] == '[' }

// isEmptyJSONString reports whether the raw string value decodes to "".
func isEmptyJSONString(v []byte) bool { return len(v) == 2 }

// rawStringValue splits a validated JSON string value into its interior bytes
// and reports whether escapes remain encoded in them.
func rawStringValue(v []byte) (inner []byte, escaped, ok bool) {
	if len(v) < 2 || v[0] != '"' {
		return nil, false, false
	}
	inner = v[1 : len(v)-1]
	return inner, bytes.IndexByte(inner, '\\') >= 0, true
}

// rawStringIs reports whether v is a JSON string equal to want.
func rawStringIs(v []byte, want string) bool {
	inner, escaped, ok := rawStringValue(v)
	if !ok {
		return false
	}
	if !escaped {
		return string(inner) == want
	}
	var s string
	if jsonkit.Unmarshal(v, &s) != nil {
		return false
	}
	return s == want
}

// rawStringLen returns the length of the decoded string value.
func rawStringLen(v []byte) (int, bool) {
	inner, escaped, ok := rawStringValue(v)
	if !ok {
		return 0, false
	}
	if !escaped {
		return len(inner), true
	}
	var s string
	if jsonkit.Unmarshal(v, &s) != nil {
		return 0, false
	}
	return len(s), true
}

// lastValues returns the last raw value of each wanted member, in the order of
// want. Missing members, non-objects and malformed objects yield nil entries.
func lastValues(obj []byte, want ...string) [][]byte {
	out := make([][]byte, len(want))
	if !isJSONObject(obj) {
		return out
	}
	p := &rawScanner{b: obj}
	empty, ok := p.objStart()
	if !ok {
		return out
	}
	for !empty {
		key, ok := p.objKey()
		if !ok {
			return out
		}
		ext, ok := p.valueExtent()
		if !ok {
			return out
		}
		for j := range want {
			if keyIs(key, want[j]) {
				out[j] = ext
			}
		}
		more, ok := p.objSep()
		if !ok {
			return out
		}
		empty = !more
	}
	return out
}

// fieldValue returns the last raw value of the named member.
func fieldValue(obj []byte, name string) []byte {
	return lastValues(obj, name)[0]
}

// fieldString returns the last raw value of the named member when it is a
// string. A non-object obj behaves like a missing member, matching oc().
func fieldString(obj []byte, name string) ([]byte, bool) {
	v := fieldValue(obj, name)
	if !isJSONString(v) {
		return nil, false
	}
	return v, true
}

// urlOfRaw mirrors urlOf: a string value, or the "url" member of an object.
// ok reports whether a string was found at all.
func urlOfRaw(v []byte) ([]byte, bool) {
	if !isJSONString(v) {
		if !isJSONObject(v) {
			return nil, false
		}
		return fieldString(v, "url")
	}
	return v, true
}

// jsonFields holds the member values the walkers inspect. Every field keeps the
// last occurrence of its member, like encoding/json's object decoding.
type jsonFields struct {
	typ, role, content, parts     []byte
	imageURL, file, source, data  []byte
	inlineData, fileData, text    []byte
	fnCall, fnResp, video, output []byte
}

// collectFields consumes one object and captures the members the walkers use.
func collectFields(p *rawScanner) (jsonFields, bool) {
	var f jsonFields
	empty, ok := p.objStart()
	if !ok {
		return f, false
	}
	for !empty {
		key, ok := p.objKey()
		if !ok {
			return f, false
		}
		var good bool
		switch {
		case keyIs(key, "type"):
			f.typ, good = p.valueExtent()
		case keyIs(key, "role"):
			f.role, good = p.valueExtent()
		case keyIs(key, "content"):
			f.content, good = p.valueExtent()
		case keyIs(key, "parts"):
			f.parts, good = p.valueExtent()
		case keyIs(key, "image_url"):
			f.imageURL, good = p.valueExtent()
		case keyIs(key, "file"):
			f.file, good = p.valueExtent()
		case keyIs(key, "source"):
			f.source, good = p.valueExtent()
		case keyIs(key, "data"):
			f.data, good = p.valueExtent()
		case keyIs(key, "inlineData"):
			f.inlineData, good = p.valueExtent()
		case keyIs(key, "fileData"):
			f.fileData, good = p.valueExtent()
		case keyIs(key, "text"):
			f.text, good = p.valueExtent()
		case keyIs(key, "functionCall"):
			f.fnCall, good = p.valueExtent()
		case keyIs(key, "functionResponse"):
			f.fnResp, good = p.valueExtent()
		case keyIs(key, "videoMetadata"):
			f.video, good = p.valueExtent()
		case keyIs(key, "output"):
			f.output, good = p.valueExtent()
		default:
			good = p.skipValue()
		}
		if !good {
			return f, false
		}
		more, ok := p.objSep()
		if !ok {
			return f, false
		}
		empty = !more
	}
	return f, true
}

// walkMode selects between charging tokens and tallying images. Both walkers
// fire on exactly the same shapes, so one traversal serves each entry point.
type walkMode int

const (
	modeCost walkMode = iota
	modeCount
)

// rawWalker accumulates the media share of one raw body.
type rawWalker struct {
	proto   string
	billing string
	cap     int
	mode    walkMode
	bad     bool
}

// run walks body and returns the image cost or image count. It returns 0 both
// for image-free bodies and for bodies encoding/json would reject.
func (w *rawWalker) run(body []byte) int {
	var mediaKey string
	switch w.proto {
	case protoGoogle:
		mediaKey = "contents"
	case protoResponses:
		mediaKey = "input"
	case protoOpenAI, protoAnthropic:
		mediaKey = "messages"
	default:
		// TokensInParsedBody has no branch for any other protocol, so such a
		// body charges nothing whether or not it parses. CountImagesInParsedBody
		// instead falls through to its Anthropic branch for every protocol other
		// than openai/google/responses, so counting must walk it that way.
		if w.mode == modeCost {
			return 0
		}
		mediaKey = "messages"
	}
	p := &rawScanner{b: body}
	p.skipSpace()
	if !p.at('{') {
		return 0
	}
	empty, ok := p.objStart()
	if !ok {
		return 0
	}
	total := 0
	for !empty {
		key, ok := p.objKey()
		if !ok {
			return 0
		}
		if keyIs(key, mediaKey) {
			if !p.at('[') {
				if !p.skipValue() {
					return 0
				}
				total = 0
			} else {
				var media int
				switch w.proto {
				case protoGoogle:
					media = w.contents(p)
				case protoResponses:
					media = w.items(p)
				default:
					media = w.messages(p)
				}
				if w.bad {
					return 0
				}
				total = media
			}
		} else if !p.skipValue() {
			return 0
		}
		more, ok := p.objSep()
		if !ok {
			return 0
		}
		empty = !more
	}
	p.skipSpace()
	if p.i != len(p.b) {
		return 0
	}
	return total
}

func (w *rawWalker) messages(p *rawScanner) int {
	total := 0
	empty, ok := p.arrStart()
	if !ok {
		w.bad = true
		return 0
	}
	for !empty {
		if p.at('{') {
			total += w.message(p)
			if w.bad {
				return 0
			}
		} else if !p.skipValue() {
			w.bad = true
			return 0
		}
		more, ok := p.arrSep()
		if !ok {
			w.bad = true
			return 0
		}
		empty = !more
	}
	return total
}

func (w *rawWalker) message(p *rawScanner) int {
	f, ok := collectFields(p)
	if !ok {
		w.bad = true
		return 0
	}
	if !isJSONArray(f.content) {
		// arr(content) is nil for a plain string or any other shape: no parts.
		return 0
	}
	roleIsUser := rawStringIs(f.role, "user")
	q := &rawScanner{b: f.content}
	return w.parts(q, roleIsUser)
}

func (w *rawWalker) parts(p *rawScanner, roleIsUser bool) int {
	total := 0
	empty, ok := p.arrStart()
	if !ok {
		w.bad = true
		return 0
	}
	for !empty {
		if p.at('{') {
			total += w.part(p, roleIsUser)
			if w.bad {
				return 0
			}
		} else if !p.skipValue() {
			w.bad = true
			return 0
		}
		more, ok := p.arrSep()
		if !ok {
			w.bad = true
			return 0
		}
		empty = !more
	}
	return total
}

// part consumes one content part object and charges it.
func (w *rawWalker) part(p *rawScanner, roleIsUser bool) int {
	start := p.i
	f, ok := collectFields(p)
	if !ok {
		w.bad = true
		return 0
	}
	extent := p.b[start:p.i]
	if w.proto == protoOpenAI {
		return w.openAIPart(f, extent, roleIsUser)
	}
	// Anthropic, plus the protocols CountImagesInParsedBody walks as Anthropic.
	return w.anthropicPart(f, extent)
}

func (w *rawWalker) openAIPart(f jsonFields, extent []byte, roleIsUser bool) int {
	switch {
	case rawStringIs(f.typ, "image_url"):
		url, ok := urlOfRaw(f.imageURL)
		if !ok || isEmptyJSONString(url) {
			return 0
		}
		if w.mode == modeCount {
			return 1
		}
		return w.urlCost(url)
	case rawStringIs(f.typ, "file"):
		if w.mode == modeCount {
			return 1
		}
		ref, ok := fieldString(f.file, "file_data")
		if !ok {
			ref, ok = fieldString(f.file, "url")
		}
		if ok && !isEmptyJSONString(ref) {
			return w.urlCost(ref)
		}
		return applyCap(RemoteImageTokens, w.cap)
	case rawStringIs(f.typ, "text"):
		return 0
	}
	if !roleIsUser {
		return 0
	}
	if w.mode == modeCount {
		return 1
	}
	return w.opaqueCost(extent)
}

func (w *rawWalker) anthropicPart(f jsonFields, extent []byte) int {
	switch {
	case rawStringIs(f.typ, "image"):
		st := fieldValue(f.source, "type")
		switch {
		case rawStringIs(st, "base64"):
			data := fieldValue(f.source, "data")
			if !isJSONString(data) {
				return 0
			}
			if w.mode == modeCount {
				return 1
			}
			return w.b64Cost(data)
		case rawStringIs(st, "url"):
			url := fieldValue(f.source, "url")
			if !isJSONString(url) {
				return 0
			}
			if w.mode == modeCount {
				return 1
			}
			return w.urlCost(url)
		}
		return 0
	case rawStringIs(f.typ, "redacted_thinking"):
		n, ok := rawStringLen(f.data)
		if !ok {
			return 0
		}
		if w.mode == modeCount {
			return 1
		}
		return applyCap((n+3)/4, w.cap)
	case rawStringIs(f.typ, "tool_result"):
		return w.toolResult(f.content, extent)
	}
	return 0
}

// toolResult walks the parts nested in an Anthropic tool_result.
func (w *rawWalker) toolResult(content, extent []byte) int {
	if !isJSONArray(content) {
		return 0
	}
	p := &rawScanner{b: content}
	total := 0
	empty, ok := p.arrStart()
	if !ok {
		w.bad = true
		return 0
	}
	for !empty {
		if p.at('{') {
			start := p.i
			f, ok := collectFields(p)
			if !ok {
				w.bad = true
				return 0
			}
			inner := p.b[start:p.i]
			if !rawStringIs(f.typ, "text") {
				st := fieldValue(f.source, "type")
				switch {
				case rawStringIs(st, "base64") && isJSONString(fieldValue(f.source, "data")):
					if w.mode == modeCount {
						total++
					} else {
						total += w.b64Cost(fieldValue(f.source, "data"))
					}
				case rawStringIs(st, "url") && isJSONString(fieldValue(f.source, "url")):
					if w.mode == modeCount {
						total++
					} else {
						total += w.urlCost(fieldValue(f.source, "url"))
					}
				default:
					if w.mode == modeCount {
						total++
					} else {
						total += w.opaqueCost(inner)
					}
				}
			}
		} else if !p.skipValue() {
			w.bad = true
			return 0
		}
		more, ok := p.arrSep()
		if !ok {
			w.bad = true
			return 0
		}
		empty = !more
	}
	return total
}

func (w *rawWalker) contents(p *rawScanner) int {
	total := 0
	empty, ok := p.arrStart()
	if !ok {
		w.bad = true
		return 0
	}
	for !empty {
		if p.at('{') {
			f, ok := collectFields(p)
			if !ok {
				w.bad = true
				return 0
			}
			if isJSONArray(f.parts) {
				total += w.googleParts(f.parts)
				if w.bad {
					return 0
				}
			}
		} else if !p.skipValue() {
			w.bad = true
			return 0
		}
		more, ok := p.arrSep()
		if !ok {
			w.bad = true
			return 0
		}
		empty = !more
	}
	return total
}

func (w *rawWalker) googleParts(parts []byte) int {
	p := &rawScanner{b: parts}
	total := 0
	empty, ok := p.arrStart()
	if !ok {
		w.bad = true
		return 0
	}
	for !empty {
		if p.at('{') {
			start := p.i
			f, ok := collectFields(p)
			if !ok {
				w.bad = true
				return 0
			}
			total += w.googlePart(f, p.b[start:p.i])
			if w.bad {
				return 0
			}
		} else if !p.skipValue() {
			w.bad = true
			return 0
		}
		more, ok := p.arrSep()
		if !ok {
			w.bad = true
			return 0
		}
		empty = !more
	}
	return total
}

func (w *rawWalker) googlePart(f jsonFields, extent []byte) int {
	if data, ok := fieldString(f.inlineData, "data"); ok {
		if w.mode == modeCount {
			return 1
		}
		return w.b64Cost(data)
	}
	if uri, ok := fieldString(f.fileData, "fileUri"); ok {
		if w.mode == modeCount {
			return 1
		}
		return w.urlCost(uri)
	}
	if isJSONString(f.text) {
		return 0
	}
	if isJSONObject(f.fnCall) || isJSONObject(f.fnResp) || isJSONObject(f.video) {
		return 0
	}
	if w.mode == modeCount {
		return 1
	}
	return w.opaqueCost(extent)
}

func (w *rawWalker) items(p *rawScanner) int {
	total := 0
	empty, ok := p.arrStart()
	if !ok {
		w.bad = true
		return 0
	}
	for !empty {
		if p.at('{') {
			total += w.item(p)
			if w.bad {
				return 0
			}
		} else if !p.skipValue() {
			w.bad = true
			return 0
		}
		more, ok := p.arrSep()
		if !ok {
			w.bad = true
			return 0
		}
		empty = !more
	}
	return total
}

func (w *rawWalker) item(p *rawScanner) int {
	f, ok := collectFields(p)
	if !ok {
		w.bad = true
		return 0
	}
	parts := f.content
	if !isJSONArray(parts) {
		parts = responsesToolParts(f.typ, f.output)
	}
	if parts == nil {
		return 0
	}
	userMessage := rawStringIs(f.typ, "message") && rawStringIs(f.role, "user")
	q := &rawScanner{b: parts}
	total := 0
	empty, ok := q.arrStart()
	if !ok {
		w.bad = true
		return 0
	}
	for !empty {
		if q.at('{') {
			start := q.i
			pf, ok := collectFields(q)
			if !ok {
				w.bad = true
				return 0
			}
			extent := q.b[start:q.i]
			switch {
			case rawStringIs(pf.typ, "input_image"):
				url, ok := urlOfRaw(pf.imageURL)
				if ok && !isEmptyJSONString(url) {
					if w.mode == modeCount {
						total++
					} else {
						total += w.urlCost(url)
					}
				}
			case userMessage && !rawStringIs(pf.typ, "input_text") && !rawStringIs(pf.typ, "output_text"):
				if w.mode == modeCount {
					total++
				} else {
					total += w.opaqueCost(extent)
				}
			}
		} else if !q.skipValue() {
			w.bad = true
			return 0
		}
		more, ok := q.arrSep()
		if !ok {
			w.bad = true
			return 0
		}
		empty = !more
	}
	return total
}

// responsesToolParts mirrors responsesToolImageParts: a function-call output
// contributes only when every element is text or an image and at least one is
// an image.
func responsesToolParts(itemType, output []byte) []byte {
	if !rawStringIs(itemType, "function_call_output") && !rawStringIs(itemType, "custom_tool_call_output") {
		return nil
	}
	if !isJSONArray(output) {
		return nil
	}
	p := &rawScanner{b: output}
	empty, ok := p.arrStart()
	if !ok {
		return nil
	}
	hasImage := false
	for !empty {
		if !p.at('{') {
			return nil
		}
		f, ok := collectFields(p)
		if !ok {
			return nil
		}
		switch {
		case rawStringIs(f.typ, "input_text"):
			if !isJSONString(f.text) {
				return nil
			}
		case rawStringIs(f.typ, "input_image"):
			if !isJSONString(f.imageURL) {
				return nil
			}
			hasImage = true
		default:
			return nil
		}
		more, ok := p.arrSep()
		if !ok {
			return nil
		}
		empty = !more
	}
	if !hasImage {
		return nil
	}
	return output
}

// b64Cost charges one inline base64 payload.
func (w *rawWalker) b64Cost(v []byte) int {
	inner, escaped, ok := rawStringValue(v)
	if !ok {
		return 0
	}
	if !escaped {
		return base64ImageCostBytes(inner, w.billing, w.cap)
	}
	var s string
	if jsonkit.Unmarshal(v, &s) != nil {
		return 0
	}
	return base64ImageCost(s, w.billing, w.cap)
}

// urlCost charges one media URL reference.
func (w *rawWalker) urlCost(v []byte) int {
	inner, escaped, ok := rawStringValue(v)
	if !ok {
		return 0
	}
	if !escaped {
		return costForURLBytes(inner, w.billing, w.cap)
	}
	var s string
	if jsonkit.Unmarshal(v, &s) != nil {
		return 0
	}
	return costForURL(s, w.billing, w.cap)
}

// opaqueCost charges an unrecognised part by its serialized length, exactly as
// opaquePartCost does after re-marshalling the decoded part.
func (w *rawWalker) opaqueCost(extent []byte) int {
	var v any
	if jsonkit.Unmarshal(extent, &v) != nil {
		return 0
	}
	part := oc(v)
	if part == nil {
		return 0
	}
	return opaquePartCost(part, w.cap)
}
