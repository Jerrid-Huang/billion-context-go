package probe

// Package probe implements the TCP-like window probe used to compress a
// sequence that already exceeds the upstream context. It is deliberately
// storage-free: the caller supplies opaque refs and a ProbeFunc, and the
// runner only segments, parallelizes, commits match-replacements and adapts W.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
)

// Ref is one addressable item in the sequence. ID is opaque; Size is the
// rendered/encoded size used for window accounting.
type Ref struct {
	ID   string
	Size int
}

// Replacement replaces segment indices [Start, End] with New.
type Replacement struct {
	Start   int
	End     int
	Summary []byte
	New     Ref
}

// Request is one probe call. First marks the segment that must return
// NextIndex; NextStart is the ref after the first segment (nil at the tail).
// Oversized marks a single ref that alone exceeds W.
type Request struct {
	Refs      []Ref
	First     bool
	NextStart *Ref
	Oversized bool
}

// Reply is one probe result. NextIndex is relative to the post-replacement
// first segment; -1 means absent. Sent is the actual encoded request size.
type Reply struct {
	Replacements []Replacement
	NextIndex    int
	Sent         int
	Err          error
}

// ProbeFunc performs one upstream probe. It may be called concurrently.
type ProbeFunc func(ctx context.Context, req Request) Reply

// Options configures the runner. Zero values fall back to the defaults.
type Options struct {
	W, WMin, WMax, MSS     int
	MinSummary, MaxSummary int
	MaxPasses              int
}

var (
	// ErrTooLong is returned when a single oversized ref cannot be sent.
	ErrTooLong = errors.New("probe: context too long")
	// ErrNoProgress is returned when a full pass commits no compression.
	ErrNoProgress = errors.New("probe: no compression committed")
)

// Result is the compressed sequence and the final window.
type Result struct {
	Refs   []Ref
	W      int
	Passes int
}

func (o Options) withDefaults() Options {
	if o.W <= 0 {
		o.W = 2 << 20
	}
	if o.WMin <= 0 {
		o.WMin = 64 << 10
	}
	if o.WMax <= 0 {
		o.WMax = 7500000
	}
	if o.MSS <= 0 {
		o.MSS = 256 << 10
	}
	if o.MinSummary <= 0 {
		o.MinSummary = 32
	}
	if o.MaxSummary <= 0 {
		o.MaxSummary = 65536
	}
	if o.MaxPasses <= 0 {
		o.MaxPasses = 1000
	}
	return o
}

// Run compresses refs until one window covers the whole sequence. It never
// re-matches blocks from storage: replacements are committed positionally.
func Run(ctx context.Context, refs []Ref, opt Options, probe ProbeFunc) (Result, error) {
	opt = opt.withDefaults()
	refs = append([]Ref(nil), refs...)
	i := 0
	passes := 0
	for {
		passes++
		if passes > opt.MaxPasses {
			return Result{Refs: refs, W: opt.W, Passes: passes}, ErrNoProgress
		}
		if i >= len(refs) {
			break
		}
		suf := suffixSizes(refs)
		reachesTail := suf[i] <= opt.W
		if reachesTail {
			i = findJ(suf, i, opt.W)
		}
		var segs [][]Ref
		if reachesTail {
			segs = [][]Ref{append([]Ref(nil), refs[i:]...)}
		} else {
			segs = split(refs[i:], opt.W)
			if len(segs) > 1 && size(segs[len(segs)-1]) < opt.W/2 {
				segs = segs[:len(segs)-1]
			}
		}
		if len(segs) == 0 {
			break
		}
		oversized := make([]bool, len(segs))
		for k := range segs {
			oversized[k] = len(segs[k]) == 1 && segs[k][0].Size > opt.W
		}
		replies := make([]Reply, len(segs))
		var wg sync.WaitGroup
		for k := range segs {
			var next *Ref
			if k == 0 && len(segs) > 1 {
				r := segs[1][0]
				next = &r
			}
			wg.Add(1)
			go func(k int, next *Ref) {
				defer wg.Done()
				replies[k] = probe(ctx, Request{Refs: segs[k], First: k == 0, NextStart: next, Oversized: oversized[k]})
			}(k, next)
		}
		wg.Wait()

		failed := false
		minFail := 0
		maxOK := 0
		for k := range replies {
			if replies[k].Err != nil {
				if oversized[k] && errors.Is(replies[k].Err, ErrTooLong) {
					return Result{Refs: refs, W: opt.W, Passes: passes}, ErrTooLong
				}
				failed = true
				sent := replies[k].Sent
				if sent <= 0 {
					sent = size(segs[k])
				}
				if minFail == 0 || sent < minFail {
					minFail = sent
				}
				continue
			}
			if replies[k].Sent > maxOK {
				maxOK = replies[k].Sent
			}
		}
		if failed {
			if minFail/2 > opt.WMin {
				opt.W = minFail / 2
			} else {
				opt.W = opt.WMin
			}
			if opt.W > opt.WMax {
				opt.W = opt.WMax
			}
		} else {
			next := maxOK + opt.MSS
			if next < opt.W {
				next = opt.W
			}
			if next > opt.WMax {
				next = opt.WMax
			}
			opt.W = next
		}

		committed := 0
		delta := 0
		firstLocal := []Ref(nil)
		firstOK := replies[0].Err == nil
		for k := range segs {
			if replies[k].Err != nil {
				continue
			}
			local, n, err := applyLocal(segs[k], replies[k].Replacements, opt)
			if err != nil {
				return Result{Refs: refs, W: opt.W, Passes: passes}, err
			}
			if k == 0 {
				firstLocal = local
			}
			if n == 0 {
				continue
			}
			refs = splice(refs, i+delta, len(segs[k]), local)
			delta += len(local) - len(segs[k])
			committed += n
		}
		if firstLocal == nil && firstOK {
			firstLocal = segs[0]
		}

		if reachesTail {
			if i == 0 {
				if committed == 0 {
					if failed {
						continue
					}
					return Result{Refs: refs, W: opt.W, Passes: passes}, ErrNoProgress
				}
				break
			}
			i = 0
			continue
		}
		if firstOK {
			next := replies[0].NextIndex
			if next < 0 || next > len(firstLocal) {
				next = len(firstLocal)
			}
			i += next
			if i >= len(refs) {
				break
			}
		}
		if committed == 0 && !failed {
			return Result{Refs: refs, W: opt.W, Passes: passes}, ErrNoProgress
		}
	}
	return Result{Refs: refs, W: opt.W, Passes: passes}, nil
}

func findJ(suf []int, i, w int) int {
	j := i
	for j > 0 && suf[j-1] <= w {
		j--
	}
	return j
}

func suffixSizes(refs []Ref) []int {
	suf := make([]int, len(refs)+1)
	for i := len(refs) - 1; i >= 0; i-- {
		suf[i] = suf[i+1] + refs[i].Size
	}
	return suf
}

func split(refs []Ref, w int) [][]Ref {
	var out [][]Ref
	for len(refs) > 0 {
		if refs[0].Size > w {
			out = append(out, refs[:1])
			refs = refs[1:]
			continue
		}
		sum, k := 0, 0
		for k < len(refs) && sum+refs[k].Size <= w {
			sum += refs[k].Size
			k++
		}
		out = append(out, refs[:k])
		refs = refs[k:]
	}
	return out
}

func size(refs []Ref) int {
	s := 0
	for _, r := range refs {
		s += r.Size
	}
	return s
}

func applyLocal(seg []Ref, reps []Replacement, opt Options) ([]Ref, int, error) {
	if len(reps) == 0 {
		return seg, 0, nil
	}
	sorted := append([]Replacement(nil), reps...)
	sort.Slice(sorted, func(a, b int) bool { return sorted[a].Start < sorted[b].Start })
	lastEnd := -1
	for _, r := range sorted {
		if r.Start < 0 || r.End < r.Start || r.End >= len(seg) {
			return nil, 0, fmt.Errorf("probe: replacement [%d,%d] outside segment %d", r.Start, r.End, len(seg))
		}
		if r.Start <= lastEnd {
			return nil, 0, fmt.Errorf("probe: overlapping replacement at %d", r.Start)
		}
		if len(r.Summary) < opt.MinSummary || len(r.Summary) > opt.MaxSummary {
			return nil, 0, fmt.Errorf("probe: summary %d bytes outside [%d,%d]", len(r.Summary), opt.MinSummary, opt.MaxSummary)
		}
		if r.New.ID == "" || r.New.Size <= 0 {
			return nil, 0, fmt.Errorf("probe: replacement has empty id or size")
		}
		lastEnd = r.End
	}
	out := append([]Ref(nil), seg...)
	for k := len(sorted) - 1; k >= 0; k-- {
		r := sorted[k]
		out = splice(out, r.Start, r.End-r.Start+1, []Ref{r.New})
	}
	return out, len(sorted), nil
}

func splice(refs []Ref, pos, n int, repl []Ref) []Ref {
	out := make([]Ref, 0, len(refs)-n+len(repl))
	out = append(out, refs[:pos]...)
	out = append(out, repl...)
	out = append(out, refs[pos+n:]...)
	return out
}
