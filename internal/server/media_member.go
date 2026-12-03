package server

import (
	"billioncontext/internal/core"
	"billioncontext/internal/summary"
)

// mediaMember finds the core part that carries the image payload of the wire
// message a ref resolved to. One request message can be split into several
// core parts (text + image) that share a ref, and a ref resolves to the first
// of them, so the payload has to be searched inside the unit.
func mediaMember(refs summary.RefMap, source []core.CoreMessage, index int) (core.CoreMessage, bool) {
	if index >= 0 && index < len(source) && source[index].ImageBase64 != "" && source[index].ImageMediaType != "" {
		return source[index], true
	}
	start, end := refs.Bounds(index)
	if start < 0 || start >= len(source) {
		return core.CoreMessage{}, false
	}
	if end >= len(source) {
		end = len(source) - 1
	}
	for i := start; i <= end; i++ {
		if source[i].ImageBase64 != "" && source[i].ImageMediaType != "" {
			return source[i], true
		}
	}
	return core.CoreMessage{}, false
}
