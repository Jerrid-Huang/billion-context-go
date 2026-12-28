package marker

import (
	"strings"
	"testing"
)

func TestTagLine(t *testing.T) {
	if got := TagLine("m3", "text", nil); got != "<acp type=\"text\">m3</acp>\n" {
		t.Fatalf("TagLine nil ts = %q", got)
	}
	ts := int64(0)
	got := TagLine("b5", "text", &ts)
	want := "<acp type=\"text\" time=\"" + FormatTagTime(ts) + "\">b5</acp>\n"
	if got != want {
		t.Fatalf("TagLine ts = %q, want %q", got, want)
	}
}

func TestDecoratePrompt(t *testing.T) {
	got := DecoratePrompt("base")
	if !strings.HasPrefix(got, "base"+SummaryBudgetNote+MarkerIntegrityNote+MarkerSilenceClause) {
		t.Fatalf("DecoratePrompt prefix = %q", got)
	}
	if !strings.Contains(got, ProjectAttributionLine) {
		t.Fatalf("DecoratePrompt missing attribution: %q", got)
	}
}
