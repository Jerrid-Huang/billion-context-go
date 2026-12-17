package server

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"billioncontext/internal/core"
	"billioncontext/internal/summary"
)

func kbImage(n int) int {
	return (n + 512) / 1024
}

// decompressImageRef restores an image payload by mNNNNN ref. Unlike the
// decompress text path it writes bytes to a host file; the model can then open
// that file with the read tool. "list" enumerates every restorable image.
func decompressImageRef(ref, toFile string, source []core.CoreMessage, lane string) (string, bool, bool) {
	refs := summary.BuildRefMap(source, lane)
	if strings.EqualFold(ref, "list") {
		var b strings.Builder
		b.WriteString("Restorable images:\n")
		count := 0
		for index, message := range source {
			if message.ImageBase64 == "" || message.ImageMediaType == "" {
				continue
			}
			count++
			fmt.Fprintf(&b, "%s %s %dKB\n", refs.At(index), message.ImageMediaType, kbImage(len(message.ImageBase64)*3/4))
		}
		if count == 0 {
			return "No restorable images in the current request.", false, true
		}
		return b.String(), false, true
	}
	index, ok := refs.Lookup(ref)
	if !ok || index >= len(source) {
		return "No image found for " + ref + ".", true, true
	}
	message, found := mediaMember(refs, source, index)
	if !found {
		return "Message " + ref + " has no image payload.", true, true
	}
	decoded, err := base64.StdEncoding.DecodeString(message.ImageBase64)
	if err != nil {
		return "Image for " + ref + " could not be decoded.", true, true
	}
	path := strings.TrimSpace(toFile)
	if path == "" {
		ext := ".bin"
		switch message.ImageMediaType {
		case "image/png":
			ext = ".png"
		case "image/jpeg":
			ext = ".jpg"
		case "image/webp":
			ext = ".webp"
		case "image/gif":
			ext = ".gif"
		}
		file, err := os.CreateTemp("", "bili-image-*"+ext)
		if err != nil {
			return "failed to create image file: " + err.Error(), true, true
		}
		path = file.Name()
		if _, err := file.Write(decoded); err != nil {
			file.Close()
			return "failed to write image file: " + err.Error(), true, true
		}
		if err := file.Close(); err != nil {
			return "failed to close image file: " + err.Error(), true, true
		}
	} else {
		path = filepath.Clean(path)
		if err := os.WriteFile(path, decoded, 0o644); err != nil {
			return "failed to write image file: " + err.Error(), true, true
		}
	}
	return fmt.Sprintf("Wrote %d bytes of %s (%s) to %s", len(decoded), message.ImageMediaType, ref, path), false, true
}
