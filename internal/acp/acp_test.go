package acp

import (
	"strings"
	"testing"
)

func TestDecompressSchemaOnlyBlockID(t *testing.T) {
	schema := schemaFor("decompress")
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("decompress properties = %#v", schema["properties"])
	}
	if len(props) != 1 {
		t.Fatalf("decompress properties = %#v, want only blockId", props)
	}
	if _, ok := props["blockId"]; !ok {
		t.Fatalf("decompress blockId missing: %#v", props)
	}
	required, ok := schema["required"].([]any)
	if !ok || len(required) != 1 || required[0] != "blockId" {
		t.Fatalf("decompress required = %#v, want [blockId]", schema["required"])
	}
	desc := Description("decompress")
	if !strings.Contains(desc, "appendix") {
		t.Fatalf("decompress description missing appendix semantics: %q", desc)
	}
	for _, forbidden := range []string{"toFile", "imageRef", "next upstream round only", "full"} {
		if strings.Contains(desc, forbidden) {
			t.Fatalf("decompress description still mentions %q: %q", forbidden, desc)
		}
	}
}

func TestACPNamesAndRetiredTools(t *testing.T) {
	for _, name := range Names {
		if name == "acp_status" || name == "acp_cache" {
			t.Fatalf("retired tool %q still in Names", name)
		}
		if Description(name) == "" {
			t.Fatalf("tool %q has no description", name)
		}
		if props, _ := schemaFor(name)["properties"].(map[string]any); len(props) == 0 {
			t.Fatalf("tool %q has no schema properties", name)
		}
	}
	if Description("acp_status") != "" || Description("acp_cache") != "" {
		t.Fatal("retired cache/status tools still have descriptions")
	}
}

func TestCompressDescriptionMentionsJSONArray(t *testing.T) {
	desc := Description("compress")
	if !strings.Contains(desc, "JSON-encoded array of block strings") {
		t.Fatalf("compress description does not document the array shape: %q", desc)
	}
	props := compressSchema["properties"].(map[string]any)
	content := props["content"].(map[string]any)
	if schemaDesc, _ := content["description"].(string); !strings.Contains(schemaDesc, "JSON-encoded array of block strings") {
		t.Fatalf("compress schema description does not document the array shape: %q", schemaDesc)
	}
}

func TestCompressSchemaRequiresContent(t *testing.T) {
	required, ok := compressSchema["required"].([]any)
	if !ok || len(required) != 1 || required[0] != "content" {
		t.Fatalf("compress required = %#v, want [content]", compressSchema["required"])
	}
}

func TestDecompressDescriptionDocumentsImageMarkers(t *testing.T) {
	desc := Description("decompress")
	for _, marker := range []string{"[image: <url>]", "[image content: <content or prefix>...]", "[image data URL: <prefix>...]"} {
		if !strings.Contains(desc, marker) {
			t.Fatalf("decompress description missing image marker %q: %q", marker, desc)
		}
	}
}

func TestSystemPromptNewSemantics(t *testing.T) {
	for _, timestamps := range []bool{false, true} {
		prompt := PromptFor(timestamps)
		for _, want := range []string{
			"newest user message",
			"matching is split into the units before the newest user message",
			"appendix",
			"Permanently delete one block from the ledger",
			"mN and bN belong only to the current view and are always unstable",
			"JSON-encoded array of block strings",
		} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("prompt(timestamps=%v) missing %q", timestamps, want)
			}
		}
		for _, forbidden := range []string{
			"Generation boundary",
			"Mark a block dead",
			"next upstream round only",
			"acp_status",
			"acp_cache",
		} {
			if strings.Contains(prompt, forbidden) {
				t.Fatalf("prompt(timestamps=%v) still mentions %q", timestamps, forbidden)
			}
		}
	}
}
