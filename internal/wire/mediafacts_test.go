package wire

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func TestMediaSeedOfBase64IsContentAddressed(t *testing.T) {
	data := base64.StdEncoding.EncodeToString([]byte("one exact image payload"))
	seed := MediaSeedOfBase64(data)
	sum := sha256.Sum256([]byte("one exact image payload"))
	if seed != "sha256:"+hex.EncodeToString(sum[:]) {
		t.Fatalf("seed %q is not the content digest", seed)
	}
	if MediaSeedOfBase64(data) != seed {
		t.Fatal("the same bytes must hash alike")
	}
	other := base64.StdEncoding.EncodeToString([]byte("one exact image payloae"))
	if MediaSeedOfBase64(other) == seed {
		t.Fatal("different bytes must not collapse")
	}
	if MediaSeedOfBase64("not base64!!") == "" {
		t.Fatal("undecodable payloads still need a stable seed")
	}
}

func TestMediaSeedOfBase64HashesDecodedPixels(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 64, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			c := color.NRGBA{R: uint8(x * 4), G: uint8(y * 4), B: uint8((x + y) * 2), A: 255}
			img.SetNRGBA(x, y, c)
		}
	}
	var fast, best bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&fast, img); err != nil {
		t.Fatal(err)
	}
	if err := (&png.Encoder{CompressionLevel: png.BestCompression}).Encode(&best, img); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(fast.Bytes(), best.Bytes()) {
		t.Fatal("expected the two PNG encodings to differ")
	}
	seedFast := MediaSeedOfBase64(base64.StdEncoding.EncodeToString(fast.Bytes()))
	seedBest := MediaSeedOfBase64(base64.StdEncoding.EncodeToString(best.Bytes()))
	if seedFast != seedBest {
		t.Fatalf("same pixels in different encodings changed identity: %s != %s", seedFast, seedBest)
	}
	img.SetNRGBA(0, 0, color.NRGBA{R: 255, G: 0, B: 0, A: 255})
	var changed bytes.Buffer
	if err := png.Encode(&changed, img); err != nil {
		t.Fatal(err)
	}
	if got := MediaSeedOfBase64(base64.StdEncoding.EncodeToString(changed.Bytes())); got == seedFast {
		t.Fatal("different pixels shared an image identity")
	}
}

func TestImageFactsCacheReusesResult(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(x * 30), G: uint8(y * 30), B: 90, A: 255})
		}
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, img); err != nil {
		t.Fatal(err)
	}
	data := base64.StdEncoding.EncodeToString(encoded.Bytes())
	key := imageFactsCacheKey(data)
	facts := ImageFactsOfBase64(data)
	if facts.Seed == "" || facts.Width != 8 || facts.Height != 8 {
		t.Fatalf("unexpected facts %+v", facts)
	}
	imageFactsCache.mu.RLock()
	cached, ok := imageFactsCache.entries[key]
	imageFactsCache.mu.RUnlock()
	if !ok {
		t.Fatal("decode result was not cached")
	}
	if cached != facts {
		t.Fatalf("cache entry %+v differs from result %+v", cached, facts)
	}
	if again := ImageFactsOfBase64(data); again != facts {
		t.Fatalf("cached result changed: %+v != %+v", again, facts)
	}
}
