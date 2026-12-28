package marker

import "time"

// FormatTagTime renders an epoch-millisecond timestamp as the tag's time
// attribute value, "yyyy-mm-dd hh:mm:ss", in the process's local time zone.
// The stored value is always epoch ms; only the display is zoned, so
// re-rendering the same value produces identical bytes.
func FormatTagTime(ms int64) string {
	return time.UnixMilli(ms).In(time.Local).Format("2006-01-02 15:04:05")
}

// Tag builds the ACP tag for one message, exactly like the kernel's acpTag:
//
//	<acp type="TYPE">REF</acp>
//
// ts, when non-nil, adds a time="yyyy-mm-dd hh:mm:ss" attribute formatted from
// that epoch-millisecond value. A nil ts means "no attribute". Tag does not
// append a newline; use TagLine for the renderer's prefix form.
func Tag(ref, msgType string, ts *int64) string {
	tag := `<acp type="` + msgType + `"`
	if ts != nil {
		tag += ` time="` + FormatTagTime(*ts) + `"`
	}
	return tag + ">" + ref + "</acp>"
}

// TagLine is Tag plus the trailing newline the kernel's renderer prepends
// before the message text.
func TagLine(ref, msgType string, ts *int64) string {
	return Tag(ref, msgType, ts) + "\n"
}
