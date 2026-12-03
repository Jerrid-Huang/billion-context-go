package imgtokens

import (
	"math"
	"time"
)

// Learned image-cost constants mirror src/cache-ledger.ts #1843/#4153.
const (
	LearnedImageCostTTL = 24 * time.Hour
	LearnedImageAlpha   = 0.5
	LearnedPerImageMax  = 100_000
	LearnedVarianceBand = 15
)

// LearnedImageCost is one host's EMA of the per-image share of a billed prompt.
// Fp pins the billing/cap configuration so a reconfigured route starts fresh.
type LearnedImageCost struct {
	Cost float64 `json:"cost"`
	Seen int     `json:"seen"`
	Ts   int64   `json:"ts"`
	Fp   string  `json:"fp"`
}

// SettleLearnedImageCost turns one provider usage report into a learned
// per-image cost. billedTotal is the whole prompt bill, textSide the estimate of
// everything that is not image mass. ok is false when the sample carries no
// usable signal or falls outside the sanity band.
func SettleLearnedImageCost(prev *LearnedImageCost, billedTotal, textSide, nImages int, fp string, nowMS int64) (LearnedImageCost, bool) {
	if nImages <= 0 || billedTotal <= 0 {
		return LearnedImageCost{}, false
	}
	observed := float64(billedTotal - textSide)
	if observed <= 0 {
		return LearnedImageCost{}, false
	}
	per := observed / float64(nImages)
	if !(per >= 1 && per <= LearnedPerImageMax) {
		return LearnedImageCost{}, false
	}
	fresh := prev == nil || prev.Fp != fp
	cost := per
	seen := 1
	if !fresh {
		cost = prev.Cost*(1-LearnedImageAlpha) + per*LearnedImageAlpha
		seen = prev.Seen + 1
	}
	return LearnedImageCost{Cost: cost, Seen: seen, Ts: nowMS, Fp: fp}, true
}

// LearnedImageReserve returns the learned reserve for this payload, or false
// when no fresh matching evidence exists and the caller should keep its prior.
// prior is the payload's own pixel/byte estimate; when positive it bounds the
// learned value to LearnedVarianceBand x the prior per-image cost (#4153).
func LearnedImageReserve(entry *LearnedImageCost, nImages, cap, prior int, fp string, nowMS int64) (int, bool) {
	if entry == nil || nImages <= 0 || entry.Seen < 1 {
		return 0, false
	}
	if nowMS-entry.Ts > int64(LearnedImageCostTTL/time.Millisecond) {
		return 0, false
	}
	if entry.Fp != fp {
		return 0, false
	}
	per := entry.Cost
	if cap > 0 && float64(cap) < per {
		per = float64(cap)
	}
	if prior > 0 {
		per = math.Min(per, float64(LearnedVarianceBand*prior)/float64(nImages))
	} else {
		per = math.Min(per, LearnedPerImageMax)
	}
	return int(math.Round(per * float64(nImages))), true
}
