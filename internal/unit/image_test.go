package unit

import "testing"

func TestCanonicalImageTextMatchesOmissionRewrite(t *testing.T) {
	const digest = "sha256:56204ccd9f2b5c1e4a7d3b8f6e2a1c0d5b9f8e7a6c5d4b3a2f1e0d9c8b7a6f5e"
	original := `Image "o5_002.png" (` + digest + `); request preview 400x300px. Normalized copy (read-only): /tmp/x.png (400x300px, image/png).`
	omitted := `[image omitted to fit request image limits; "o5_002.png" (` + digest + `). Normalized copy (read-only): /tmp/x.png (400x300px, image/png).]`
	if canonicalText(original) != canonicalText(omitted) {
		t.Fatalf("image handle identity differs: %q vs %q", canonicalText(original), canonicalText(omitted))
	}
	other := `Image "l11p4.png" (` + digest + `); request preview 400x300px.`
	if canonicalText(other) == canonicalText(original) {
		t.Fatal("different attachments must not collapse")
	}
}
