package wire

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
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