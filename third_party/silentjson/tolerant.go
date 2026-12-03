package silentjson

import "fmt"

// Problem describes one recoverable defect the parser isolated instead
// of failing the whole input.
type Problem struct {
	// Offset is the best-effort byte position of the defect within the
	// scanned region (for streams: the decoder's current buffer window).
	Offset int
	// Record is the element index the problem relates to, or -1 when the
	// problem is structural (separator, unterminated array, trailing data).
	Record int
	// Err describes the defect.
	Err error
}

func (p Problem) String() string {
	if p.Record >= 0 {
		return fmt.Sprintf("record %d at offset %d: %v", p.Record, p.Offset, p.Err)
	}
	return fmt.Sprintf("offset %d: %v", p.Offset, p.Err)
}

// problemList is grown lazily: parsing clean input allocates nothing.
type problemList struct {
	items []Problem
}

func (l *problemList) add(offset, record int, err error) {
	l.items = append(l.items, Problem{Offset: offset, Record: record, Err: err})
}

func (l *problemList) orNil() []Problem {
	if len(l.items) == 0 {
		return nil
	}
	return l.items
}

func firstErr(problems []Problem) error {
	if len(problems) == 0 {
		return nil
	}
	return problems[0].Err
}
