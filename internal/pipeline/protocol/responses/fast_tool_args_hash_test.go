package responses

import (
	"bytes"
	"fmt"
	"math/rand"
	"testing"

	"billioncontext/internal/identity"
)

func TestFastToolArgsHashMatchesIdentity(t *testing.T) {
	var cases [][]byte
	base := []string{
		`{}`, `[]`, `null`, `true`, `false`, `0`, `-0`, `1`, `-123`, `1.5`, `1e3`, `1E+3`,
		`"x"`, `"a\nb"`, `"\u00e9"`, `"\ud83d\ude00"`, `"\ud800"`, `"\u0000"`,
		`{"a":"b"}`, `{"a":1,"b":2}`, `{"b":2,"a":1}`, `{"a":{"b":[1,true,null,"x"]}}`,
		`{"a":1,"a":2}`, `{"a":1,"a":"x"}`, `{"":""}`, `[1,2,3]`, `[{},[],""]`,
		`{"K":"` + string(bytes.Repeat([]byte("v"), 100)) + `"}`,
	}
	for _, c := range base {
		cases = append(cases, []byte(c))
	}
	r := rand.New(rand.NewSource(1))
	var gen func(depth int)
	gen = func(depth int) {
		switch r.Intn(6) {
		case 0:
			cases = append(cases, []byte(fmt.Sprintf(`%d`, r.Intn(100000)-50000)))
		case 1:
			cases = append(cases, []byte(fmt.Sprintf(`%g`, r.Float64()*1e6)))
		case 2:
			cases = append(cases, []byte(fmt.Sprintf(`%q`, fmt.Sprintf("s%d\n\t", r.Intn(100)))))
		case 3:
			cases = append(cases, []byte(map[bool]string{true: "true", false: "false"}[r.Intn(2) == 0]))
		case 4:
			cases = append(cases, []byte("null"))
		case 5:
			if depth < 3 {
				n := r.Intn(4)
				var b bytes.Buffer
				b.WriteByte('[')
				for i := 0; i < n; i++ {
					if i > 0 {
						b.WriteByte(',')
					}
					// inline small value
					switch r.Intn(4) {
					case 0:
						fmt.Fprintf(&b, `%d`, r.Intn(10))
					case 1:
						fmt.Fprintf(&b, `%q`, "v")
					case 2:
						b.WriteString("true")
					case 3:
						fmt.Fprintf(&b, `{"k%d":%d}`, r.Intn(3), r.Intn(10))
					}
				}
				b.WriteByte(']')
				cases = append(cases, b.Bytes())
			}
		}
	}
	for i := 0; i < 500; i++ {
		gen(0)
	}
	// add some random objects
	for i := 0; i < 500; i++ {
		n := 1 + r.Intn(5)
		var b bytes.Buffer
		b.WriteByte('{')
		for j := 0; j < n; j++ {
			if j > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `"k%d":`, r.Intn(4))
			switch r.Intn(5) {
			case 0:
				fmt.Fprintf(&b, `%d`, r.Intn(1000))
			case 1:
				fmt.Fprintf(&b, `%q`, fmt.Sprintf("val%d", r.Intn(10)))
			case 2:
				b.WriteString("false")
			case 3:
				b.WriteString("null")
			case 4:
				fmt.Fprintf(&b, `[%d,%d]`, r.Intn(10), r.Intn(10))
			}
		}
		b.WriteByte('}')
		cases = append(cases, b.Bytes())
	}
	okCount := 0
	for _, raw := range cases {
		want, werr := identity.ToolArgsHash(raw)
		var scratch []byte
		got, ok := fastToolArgsHash(raw, &scratch)
		if ok {
			okCount++
			if werr != nil {
				t.Fatalf("fast accepted %s but identity errored: %v", raw, werr)
			}
			if got != want {
				t.Fatalf("mismatch for %s: fast=%x identity=%x", raw, got, want)
			}
		} else if werr == nil && len(raw) < 200 {
			// fallback path is exercised by production; not an error if fast declines
		}
	}
	t.Logf("fast accepted %d/%d", okCount, len(cases))
}
