package cases

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/CodisLabs/codis/tools/codis-bench/internal/evidence"
	"github.com/CodisLabs/codis/tools/codis-bench/internal/stats"
	"github.com/CodisLabs/codis/tools/codis-bench/internal/sysinfo"
)

// ABOptions configures an alternating A/B comparison run (§9).
type ABOptions struct {
	LabelA   string // default "base"
	LabelB   string // default "head"
	ClusterA string
	ClusterB string
	BinDirA  string
	BinDirB  string
	RepoA    string
	RepoB    string
	TargetsA []string
	TargetsB []string
	Order    string // "ABAB", "BABA", "AB"
	Rounds   int    // used when Order is empty (default 2 -> ABAB)
	BaseOpts Options
	Selected []string
}

// RunAB executes alternating A/B rounds and produces a statistical significance
// report with binary sha256 verification on both sides (§9).
func RunAB(ctx context.Context, doc *evidence.Document, ab ABOptions, host sysinfo.HostFingerprint) error {
	if ab.LabelA == "" {
		ab.LabelA = "base"
	}
	if ab.LabelB == "" {
		ab.LabelB = "head"
	}
	seq, err := resolveABSequence(ab.Order, ab.Rounds)
	if err != nil {
		return err
	}

	optsA := ab.BaseOpts
	optsA.ClusterPath = ab.ClusterA
	optsA.BinDir = ab.BinDirA
	optsA.RepoDir = ab.RepoA
	optsA.StandaloneTargets = ab.TargetsA

	optsB := ab.BaseOpts
	optsB.ClusterPath = ab.ClusterB
	optsB.BinDir = ab.BinDirB
	optsB.RepoDir = ab.RepoB
	optsB.StandaloneTargets = ab.TargetsB

	ctxA, err := BuildContext(optsA, host)
	if err != nil {
		return fmt.Errorf("build side A (%s) context: %w", ab.LabelA, err)
	}
	ctxB, err := BuildContext(optsB, host)
	if err != nil {
		return fmt.Errorf("build side B (%s) context: %w", ab.LabelB, err)
	}

	// Verify and record binary digests on both sides (§9.4).
	shaA := ctxA.Binaries["codis-proxy"].SHA256
	shaB := ctxB.Binaries["codis-proxy"].SHA256
	if shaA != "" && shaB != "" && shaA == shaB {
		doc.Note(fmt.Sprintf("WARNING: both sides (%s and %s) have identical codis-proxy sha256=%s", ab.LabelA, ab.LabelB, shaA))
	}
	doc.Note(fmt.Sprintf("A/B sequence: %s (A=%s bin_dir=%s, B=%s bin_dir=%s)",
		strings.Join(seq, "->"), ab.LabelA, ctxA.BinDir, ab.LabelB, ctxB.BinDir))

	// Accumulate valid sample values across all rounds per side/case/metric.
	type metricBucket struct {
		higherIsBetter bool
		valuesA        []float64
		valuesB        []float64
		genLimA        bool
		genLimB        bool
	}
	buckets := map[string]*metricBucket{} // key: "<caseID>:<metric>"

	roundLogs := make([]map[string]any, 0, len(seq))
	for rIdx, side := range seq {
		if ctx.Err() != nil {
			break
		}
		var sideLabel string
		var sideCtx *Context
		if side == "A" {
			sideLabel = ab.LabelA
			sideCtx = ctxA
		} else {
			sideLabel = ab.LabelB
			sideCtx = ctxB
		}
		// Clone workdir per round so pprof/mirror files never collide.
		roundCtx := *sideCtx
		roundCtx.Opts.Workdir = filepath.Join(ab.BaseOpts.Workdir, fmt.Sprintf("ab-r%d-%s", rIdx+1, sideLabel))
		roundCtx.Measured = map[string]CaseMetrics{}

		roundDoc := evidence.NewDocument("codis-bench", "ab-round", "single A/B round", roundCtx.Opts.ClusterPath, host, nil)
		RunSelected(ctx, roundDoc, &roundCtx, ab.Selected)

		roundLogs = append(roundLogs, map[string]any{
			"round":   rIdx + 1,
			"side":    side,
			"label":   sideLabel,
			"bin_dir": roundCtx.BinDir,
			"status":  roundDoc.ComputeStatus(),
			"cases":   roundDoc.Cases,
		})

		for caseID, cm := range roundCtx.Measured {
			for mName, ms := range cm.Metrics {
				key := caseID + ":" + mName
				b, ok := buckets[key]
				if !ok {
					b = &metricBucket{higherIsBetter: ms.HigherIsBetter}
					buckets[key] = b
				}
				if side == "A" {
					b.valuesA = append(b.valuesA, ms.Values...)
					if cm.GeneratorLimited {
						b.genLimA = true
					}
				} else {
					b.valuesB = append(b.valuesB, ms.Values...)
					if cm.GeneratorLimited {
						b.genLimB = true
					}
				}
			}
		}
	}

	// Build final A/B comparison summary case.
	c := doc.StartCase("ab-comparison", fmt.Sprintf("A/B alternating comparison (%s vs %s, order=%s)", ab.LabelA, ab.LabelB, strings.Join(seq, "")))
	defer c.Finish()
	c.Set("command", ab.BaseOpts.CommandLine)
	c.Set("sequence", seq)
	c.Set("side_a", map[string]any{
		"label":    ab.LabelA,
		"cluster":  ab.ClusterA,
		"bin_dir":  ctxA.BinDir,
		"binaries": ctxA.Binaries,
		"head":     ctxA.Head,
	})
	c.Set("side_b", map[string]any{
		"label":    ab.LabelB,
		"cluster":  ab.ClusterB,
		"bin_dir":  ctxB.BinDir,
		"binaries": ctxB.Binaries,
		"head":     ctxB.Head,
	})
	c.Set("rounds", roundLogs)

	keys := make([]string, 0, len(buckets))
	for k := range buckets {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	maxCV := ab.BaseOpts.BaseConfig.WithDefaults().MaxCV
	comparisons := make([]stats.ABComparison, 0, len(keys))
	var summaryLines []string
	anyInvalid := false
	for _, k := range keys {
		b := buckets[k]
		cmp := stats.CompareAB(k, b.valuesA, b.valuesB, maxCV, b.genLimA, b.genLimB, b.higherIsBetter)
		comparisons = append(comparisons, cmp)
		if cmp.Verdict == "invalid" {
			anyInvalid = true
		}
		summaryLines = append(summaryLines, fmt.Sprintf("%s: %s=%.2f %s=%.2f ratio=%.3fx [%s%s]",
			k, ab.LabelA, cmp.Base.Median, ab.LabelB, cmp.Head.Median, cmp.HeadOverBase, cmp.Verdict, formatReason(cmp.Reason)))
	}
	c.Set("comparisons", comparisons)
	c.Set("summary_table", summaryLines)
	if len(summaryLines) > 0 {
		c.Set("summary_line", strings.Join(summaryLines, " ; "))
	}
	if anyInvalid || len(comparisons) == 0 {
		c.Blocked("one or more A/B metrics had no valid samples")
	}
	return nil
}

func resolveABSequence(order string, rounds int) ([]string, error) {
	if strings.TrimSpace(order) != "" {
		up := strings.ToUpper(strings.TrimSpace(order))
		seq := make([]string, 0, len(up))
		hasA, hasB := false, false
		for _, ch := range up {
			switch ch {
			case 'A':
				seq = append(seq, "A")
				hasA = true
			case 'B':
				seq = append(seq, "B")
				hasB = true
			case ',', '-', ' ':
				continue
			default:
				return nil, fmt.Errorf("invalid character %q in --ab-order %q (only A and B allowed)", ch, order)
			}
		}
		if !hasA || !hasB {
			return nil, fmt.Errorf("--ab-order %q must contain both A and B", order)
		}
		return seq, nil
	}
	if rounds <= 0 {
		rounds = 2
	}
	seq := make([]string, 0, rounds*2)
	for i := 0; i < rounds; i++ {
		seq = append(seq, "A", "B")
	}
	return seq, nil
}

func formatReason(r string) string {
	if r == "" {
		return ""
	}
	return ":" + r
}
