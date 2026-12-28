package identity

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

func hexHash(t *testing.T, raw []byte) string {
	t.Helper()
	h, err := TextHash(raw)
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h[:])
}

func TestTextHashRules(t *testing.T) {
	if got, want := hexHash(t, []byte(`"a\r\nb\n"`)), "fb8e20fc2e4c3f248c60c39bd652f3c1347298bb977b8b4d5903b85055620603"; got != want {
		t.Fatalf("text hash = %s, want %s", got, want)
	}
	exact, err := ExactTextHash([]byte(`"a\r\nb\n"`))
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(exact[:]) != "953bba9ac9726eaea07e844abcf144a0afe998039257c7a88b6665819597f39d" {
		t.Fatalf("exact text hash = %x", exact)
	}
	spaceExact, err := ExactTextHash([]byte(`"\r\n"`))
	if err != nil {
		t.Fatal(err)
	}
	wantCRLF := sha256.Sum256([]byte("\r\n"))
	if spaceExact != wantCRLF {
		t.Fatalf("exact CRLF = %x", spaceExact)
	}
	empty, err := IsEmptyTextPart([]byte(`"\r\n"`))
	if err != nil || !empty {
		t.Fatalf("LF/CR-only empty = %v err=%v", empty, err)
	}
	emptyStr, err := IsEmptyTextPart([]byte(`""`))
	if err != nil || !emptyStr {
		t.Fatalf("empty string must be empty: %v err=%v", emptyStr, err)
	}
	space, err := IsEmptyTextPart([]byte(`" "`))
	if err != nil || space {
		t.Fatalf("space must not be dropped: empty=%v err=%v", space, err)
	}
	if _, err := IsEmptyTextPart([]byte("null")); err == nil {
		t.Fatal("null text token must error")
	}
}

func TestStringValueHash(t *testing.T) {
	got := StringValueHash("print(1)")
	if hex.EncodeToString(got[:]) != "21ab77295706acc5fe00635ee6608da122e6a152743cd36c878a19243c415a00" {
		t.Fatalf("string value hash = %x", got)
	}
	if StringValueHash("\xff") != StringValueHash("\uFFFD") {
		t.Fatal("invalid UTF-8 string must normalize to U+FFFD")
	}
}

func TestURLHashRules(t *testing.T) {
	got, isData, err := URLHash([]byte(`"https://example.com/a\nb"`))
	if err != nil || isData {
		t.Fatalf("url decode: isData=%v err=%v", isData, err)
	}
	if want, _ := hex.DecodeString("a6ca2faa461cc95460f99a9d20e96686943a352289a2f0ecc02aab3783567682"); string(got[:]) != string(want) {
		t.Fatalf("url hash = %x", got)
	}
	_, isData, err = URLHash([]byte(`"data:image/png;base64,aGVsbG8="`))
	if err != nil || !isData {
		t.Fatalf("data URL must be reported as data: isData=%v err=%v", isData, err)
	}
}

func TestImageHashRules(t *testing.T) {
	got, err := Base64ImageHash("aGVsbG8=")
	if err != nil || hex.EncodeToString(got[:]) != "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824" {
		t.Fatalf("base64 hash = %x err=%v", got, err)
	}
	got, err = DataURLImageHash("data:image/png;base64,aGVsbG8=")
	if err != nil || hex.EncodeToString(got[:]) != "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824" {
		t.Fatalf("data url base64 hash = %x err=%v", got, err)
	}
	got, err = DataURLImageHash("data:image/png,hello%20world")
	if err != nil || hex.EncodeToString(got[:]) != "b94d27b9934d3e08a52e52d7da7dabfac484efe37a5380ee9088f7ace2efcde9" {
		t.Fatalf("data url percent hash = %x err=%v", got, err)
	}
	if _, err := Base64ImageHash("not base64!"); err == nil {
		t.Fatal("invalid base64 must error")
	}
	if _, err := DataURLImageHash("data:image/png;base64,not base64!"); err == nil {
		t.Fatal("invalid data URL base64 must error")
	}
	if _, err := DataURLImageHash("data:image/png,%zz"); err == nil {
		t.Fatal("invalid data URL percent encoding must error")
	}
}

func TestFileHashRules(t *testing.T) {
	got, err := HashFileData("aGVsbG8=", "file.txt", true)
	if err != nil || hex.EncodeToString(got[:]) != "8ffecb1c166d61e2c7ee7a177736a13881570ef6487109f938976ab5d6174613" {
		t.Fatalf("file data+name hash = %x err=%v", got, err)
	}
	got, err = HashFileData("data:text/plain;base64,aGVsbG8=", "", false)
	if err != nil || hex.EncodeToString(got[:]) != "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824" {
		t.Fatalf("file data URL hash = %x err=%v", got, err)
	}
	got, err = HashFileData("aGVsbG8=", "", false)
	if err != nil || hex.EncodeToString(got[:]) != "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824" {
		t.Fatalf("file data hash = %x err=%v", got, err)
	}
	if got := HashFileReference("file-id", "name.pdf", true); hex.EncodeToString(got[:]) != hex.EncodeToString(func() []byte { h := sha256.Sum256(append([]byte("file-id"), []byte("name.pdf")...)); return h[:] }()) {
		t.Fatalf("file reference hash = %x", got)
	}
	if _, err := HashFileData("not base64!", "", false); err == nil {
		t.Fatal("invalid file base64 must error")
	}
	if _, err := HashFileData("data:text/plain;base64,%%%", "", false); err == nil {
		t.Fatal("invalid file data URL must error")
	}
}

func TestToolArgsHashRules(t *testing.T) {
	base, err := ToolArgsHash([]byte(`{"a":1,"b":[true,null,"x"],"c":{"z":-0,"y":1.50}}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, same := range []string{
		`{"c":{"y":1.5,"z":0},"b":[true,null,"\u0078"],"a":1.0}`,
		`{"a":1e0,"b":[true,null,"x"],"c":{"z":0,"y":15e-1}}`,
		`{"a":1,"b":[true,null,"x"],"c":{"z":0,"y":1.5},"a":1}`,
	} {
		got, err := ToolArgsHash([]byte(same))
		if err != nil || got != base {
			t.Fatalf("canonical mismatch for %s: %x err=%v", same, got, err)
		}
	}
	for _, diff := range []string{
		`{"a":2,"b":[true,null,"x"],"c":{"z":0,"y":1.5}}`,
		`{"a":1,"b":[null,true,"x"],"c":{"z":0,"y":1.5}}`,
		`{"a":1,"b":[true,null,"y"],"c":{"z":0,"y":1.5}}`,
	} {
		got, err := ToolArgsHash([]byte(diff))
		if err != nil || got == base {
			t.Fatalf("different value collided for %s", diff)
		}
	}
	if _, err := ToolArgsHash([]byte(`{"a":`)); err == nil {
		t.Fatal("invalid args JSON must error")
	}
	if _, err := ToolArgsHash([]byte(`1e999999999999999999999999`)); err == nil {
		t.Fatal("unrepresentable exponent must error without panicking")
	}
	if _, err := ToolArgsHash([]byte(`{"x":1e999999999999999999999999}`)); err == nil {
		t.Fatal("unrepresentable nested exponent must error without panicking")
	}
}

func TestToolArgsHashNumbersAndDuplicateKeys(t *testing.T) {
	// Duplicate keys: last value wins.
	got, err := ToolArgsHash([]byte(`{"a":1,"a":2}`))
	if err != nil {
		t.Fatal(err)
	}
	want, err := ToolArgsHash([]byte(`{"a":2}`))
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatal("duplicate key must be last-wins")
	}
	// Arbitrary precision integer.
	got, err = ToolArgsHash([]byte(`123456789012345678901234567890`))
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(got[:]) != "f54e5c8f810648e7638d25eb7ed6d24b7e5999d588e88826f2aa837d2ee52ecd" {
		t.Fatalf("big integer hash = %x", got)
	}
	// Large but representable exponent: 1e100000 is exact decimal 1 + 100000 zeros.
	got, err = ToolArgsHash([]byte(`1e100000`))
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(got[:]) != "f9f9b25a595645124bcd7931ffe927c51ebd91f278470673be9973c64967f79b" {
		t.Fatalf("1e100000 hash = %x", got)
	}
	// Fractional exponent and leading-zero exponent forms.
	got, err = ToolArgsHash([]byte(`0.0001230e0`))
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(got[:]) != "3aba4dfa0aa049a0c6740bcc9f8c87a4460d158015a9b683300103ea555fd6ca" {
		t.Fatalf("fraction hash = %x", got)
	}
	got, err = ToolArgsHash([]byte(`1e0000000000000000000000000000000000000000001`))
	if err != nil {
		t.Fatal(err)
	}
	wantTen, err := ToolArgsHash([]byte(`10`))
	if err != nil {
		t.Fatal(err)
	}
	if got != wantTen {
		t.Fatal("leading-zero exponent must parse exactly")
	}
}

func TestToolArgsHashInvalidUTF8Normalization(t *testing.T) {
	badKey := []byte{'{', '"', 0xff, '"', ':', '"', 0xff, '"', '}'}
	goodKey := []byte(`{"\uFFFD":"\uFFFD"}`)
	got, err := ToolArgsHash(badKey)
	if err != nil {
		t.Fatal(err)
	}
	want, err := ToolArgsHash(goodKey)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatal("invalid UTF-8 key/string must fold to U+FFFD")
	}
	// Raw invalid UTF-8 inside a larger value normalizes the same way.
	got, err = ToolArgsHash([]byte{'[', '"', 'a', 0xfe, 'b', '"', ']'})
	if err != nil {
		t.Fatal(err)
	}
	want, err = ToolArgsHash([]byte(`["a\uFFFDb"]`))
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatal("invalid UTF-8 value must fold to U+FFFD")
	}
}

func TestToolCallHashLayout(t *testing.T) {
	var args [32]byte
	for i := range args {
		args[i] = 0xaa
	}
	got := ToolCallHash("bash", args)
	want := sha256.Sum256(append([]byte("bash"), args[:]...))
	if got != want {
		t.Fatalf("tool call hash = %x", got)
	}
	escapedName, err := DecodeStringToken([]byte(`"b\u0061sh"`))
	if err != nil {
		t.Fatal(err)
	}
	if escapedName != "bash" {
		t.Fatalf("decoded escaped name = %q", escapedName)
	}
	if ToolCallHash(escapedName, args) != got {
		t.Fatal("escaped name must hash like decoded name")
	}
	if ToolCallHash("\xff", args) != ToolCallHash("\uFFFD", args) {
		t.Fatal("invalid UTF-8 tool name must normalize to U+FFFD")
	}
}

func TestUnitHashLayout(t *testing.T) {
	var part [32]byte
	got := UnitHash(MessageTypeMessage, "user", nil, [][32]byte{part})
	if hex.EncodeToString(got[:]) != "89caeb574d59080a64d36523ff31b0aff4819160a55c7ad8a4565b200b3e68ea" {
		t.Fatalf("unit hash = %x", got)
	}
	if strings.Repeat("00", 32) == hex.EncodeToString(got[:]) {
		t.Fatal("unexpected zero hash")
	}
	part1 := bytes.Repeat([]byte{0x11}, 32)
	part2 := bytes.Repeat([]byte{0x22}, 32)
	var tc [32]byte
	copy(tc[:], bytes.Repeat([]byte{0x33}, 32))
	got = UnitHash(MessageTypeToolCall, "assistant", &tc, [][32]byte{bytesTo32(part1), bytesTo32(part2)})
	if hex.EncodeToString(got[:]) != "6455b44a0658317ff28635e56fb3d7b4e4f5510fdcfc43629ec1c687997048e8" {
		t.Fatalf("toolcall unit hash = %x", got)
	}
	unplanned := UnitHash("computer_call", "assistant", nil, [][32]byte{bytesTo32(part1)})
	if hex.EncodeToString(unplanned[:]) != "d8ffccbd76152d0240ce38c0fd1ffbd201e60d63b94474f21e7764392f104838" {
		t.Fatalf("unplanned unit hash = %x", unplanned)
	}
	orderA := UnitHash(MessageTypeMessage, "user", nil, [][32]byte{bytesTo32(part1), bytesTo32(part2)})
	orderB := UnitHash(MessageTypeMessage, "user", nil, [][32]byte{bytesTo32(part2), bytesTo32(part1)})
	if hex.EncodeToString(orderA[:]) != "d20a4b5e6b76bff71b7b79ad79a15edf762cb8529a6f38f06fd91c9033c4178b" ||
		hex.EncodeToString(orderB[:]) != "f0c229f51f7b12152551a8f4263e2da672fd5da13025286b65ee100a04b78179" ||
		orderA == orderB {
		t.Fatalf("parts order hashes = %x / %x", orderA, orderB)
	}
}

func bytesTo32(b []byte) [32]byte {
	var out [32]byte
	copy(out[:], b)
	return out
}
