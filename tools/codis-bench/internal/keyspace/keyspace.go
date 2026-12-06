package keyspace

import (
	"bytes"
	"fmt"
	"hash/crc32"
	"math/rand"
	"strconv"
	"strings"
)

// MaxSlotNum matches Codis's fixed 1024-slot architecture (pkg/models.MaxSlotNum).
const MaxSlotNum = 1024

// DistMode controls key selection distribution during benchmarks.
type DistMode string

const (
	DistUniform DistMode = "uniform"
	DistZipf    DistMode = "zipf"
)

// ValueMode controls payload generation.
type ValueMode string

const (
	ValueModeFixed  ValueMode = "fixed"
	ValueModeRandom ValueMode = "random"
)

// forbiddenPlaceholders catches unexpanded benchmark template tokens (P-02).
var forbiddenPlaceholders = []string{
	"__rand_int__",
	"__key__",
	"{rand}",
	"%d",
	"%s",
	"rand_int",
}

// Hash computes Codis's exact CRC32-IEEE hash with {tag} support, matching
// pkg/proxy/mapper.go:Hash.
func Hash(key []byte) uint32 {
	return crc32.ChecksumIEEE(hashTagOrKey(key))
}

// Slot returns the Codis slot ID in [0, 1024) for key.
func Slot(key []byte) int {
	return int(Hash(key) % MaxSlotNum)
}

func hashTagOrKey(key []byte) []byte {
	if beg := bytes.IndexByte(key, '{'); beg >= 0 {
		if end := bytes.IndexByte(key[beg+1:], '}'); end >= 0 {
			return key[beg+1 : beg+1+end]
		}
	}
	return key
}

// FormatKey appends a deterministic, placeholder-free key to dst:
// "<prefix><9-digit zero-padded id>" (expanding naturally for id >= 1e9).
func FormatKey(dst []byte, prefix string, id uint64) []byte {
	dst = append(dst, prefix...)
	var tmp [20]byte
	digits := strconv.AppendUint(tmp[:0], id, 10)
	for pad := 9 - len(digits); pad > 0; pad-- {
		dst = append(dst, '0')
	}
	return append(dst, digits...)
}

// KeyString returns the deterministic key string for id.
func KeyString(prefix string, id uint64) string {
	var buf [64]byte
	return string(FormatKey(buf[:0], prefix, id))
}

// ValidateKeys checks a sample of generated or scanned keys to guarantee no
// unexpanded placeholder tokens (P-02) and no empty keys exist.
func ValidateKeys(keys []string) error {
	if len(keys) == 0 {
		return fmt.Errorf("key sample is empty")
	}
	seen := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		if k == "" {
			return fmt.Errorf("empty key found in sample")
		}
		lower := strings.ToLower(k)
		for _, bad := range forbiddenPlaceholders {
			if strings.Contains(lower, bad) {
				return fmt.Errorf("forbidden placeholder token %q found in key %q", bad, k)
			}
		}
		seen[k] = struct{}{}
	}
	if len(keys) > 1 && len(seen) == 1 {
		return fmt.Errorf("all %d sampled keys collapsed to a single key %q", len(keys), keys[0])
	}
	return nil
}

// ValuePool provides deterministic, zero-allocation value slices for benchmark workers.
type ValuePool struct {
	Mode ValueMode
	Size int
	pool [][]byte
}

// NewValuePool builds a deterministic payload pool (fixed or 1024 pre-generated
// pseudo-random slices) so A/B sides always transfer identical payloads.
func NewValuePool(size int, mode ValueMode) *ValuePool {
	if size <= 0 {
		size = 32
	}
	if mode != ValueModeRandom {
		mode = ValueModeFixed
	}
	const alphabet = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ-_"
	if mode == ValueModeFixed {
		val := make([]byte, size)
		for i := range val {
			val[i] = alphabet[i%len(alphabet)]
		}
		return &ValuePool{Mode: mode, Size: size, pool: [][]byte{val}}
	}
	const poolCount = 1024
	rng := rand.New(rand.NewSource(0x5A17C0D15))
	pool := make([][]byte, poolCount)
	for i := 0; i < poolCount; i++ {
		val := make([]byte, size)
		for j := range val {
			val[j] = alphabet[rng.Intn(len(alphabet))]
		}
		pool[i] = val
	}
	return &ValuePool{Mode: mode, Size: size, pool: pool}
}

// Get returns a deterministic value slice for index idx.
func (p *ValuePool) Get(idx uint64) []byte {
	if len(p.pool) == 1 {
		return p.pool[0]
	}
	return p.pool[idx%uint64(len(p.pool))]
}

// Selector picks deterministic key IDs for one worker goroutine.
type Selector struct {
	keyspace uint64
	dist     DistMode
	rng      *rand.Rand
	zipf     *rand.Zipf
}

// NewSelector creates a per-worker key ID selector.
func NewSelector(keyspace uint64, dist DistMode, zipfS float64, seed int64) (*Selector, error) {
	if keyspace == 0 {
		return nil, fmt.Errorf("keyspace must be > 0")
	}
	if dist == "" {
		dist = DistUniform
	}
	rng := rand.New(rand.NewSource(seed))
	s := &Selector{
		keyspace: keyspace,
		dist:     dist,
		rng:      rng,
	}
	if dist == DistZipf {
		if zipfS <= 1.0 {
			zipfS = 1.1
		}
		if keyspace == 1 {
			s.dist = DistUniform
		} else {
			z := rand.NewZipf(rng, zipfS, 1.0, keyspace-1)
			if z == nil {
				return nil, fmt.Errorf("invalid zipf parameters: s=%v keyspace=%d", zipfS, keyspace)
			}
			s.zipf = z
		}
	} else if dist != DistUniform {
		return nil, fmt.Errorf("unsupported key distribution %q (want uniform or zipf)", dist)
	}
	return s, nil
}

// Next returns the next key ID in [0, keyspace).
func (s *Selector) Next() uint64 {
	if s.dist == DistZipf && s.zipf != nil {
		return s.zipf.Uint64()
	}
	return uint64(s.rng.Int63n(int64(s.keyspace)))
}

// CrossSlotTable groups key IDs by their Codis slot so multikey commands
// (MGET/MSET) are guaranteed to span distinct slots across all shards.
type CrossSlotTable struct {
	Prefix   string
	Keyspace uint64
	slots    [MaxSlotNum][]uint64
	nonEmpty []int
}

// BuildCrossSlotTable indexes up to maxIndexed keys (or all of keyspace if
// smaller) into their Codis slots so multikey batches pick keys from distinct slots.
func BuildCrossSlotTable(prefix string, keyspace uint64) *CrossSlotTable {
	t := &CrossSlotTable{
		Prefix:   prefix,
		Keyspace: keyspace,
	}
	// Indexing up to 65536 keys gives ~64 keys per slot across all 1024 slots
	// while taking only a few milliseconds.
	limit := keyspace
	if limit > 65536 {
		limit = 65536
	}
	var buf [64]byte
	for id := uint64(0); id < limit; id++ {
		k := FormatKey(buf[:0], prefix, id)
		sl := Slot(k)
		t.slots[sl] = append(t.slots[sl], id)
	}
	for sl := 0; sl < MaxSlotNum; sl++ {
		if len(t.slots[sl]) > 0 {
			t.nonEmpty = append(t.nonEmpty, sl)
		}
	}
	return t
}

// FillBatch populates dst (len == batchSize) with distinct key IDs spanning
// across Codis slots, starting at slotOffset. Returns the number of distinct
// slots touched by this batch.
func (t *CrossSlotTable) FillBatch(dst []uint64, slotOffset int, pick uint64) int {
	nSlots := len(t.nonEmpty)
	if nSlots == 0 {
		return 0
	}
	// Stride across slots by a coprime step so every batch spreads across all shards.
	stride := 1
	if nSlots >= len(dst) && len(dst) > 0 {
		stride = nSlots / len(dst)
		if stride < 1 {
			stride = 1
		}
	}
	usedSlots := 0
	var seen [MaxSlotNum]bool
	for i := range dst {
		sl := t.nonEmpty[(slotOffset+i*stride)%nSlots]
		bucket := t.slots[sl]
		id := bucket[(pick+uint64(i))%uint64(len(bucket))]
		dst[i] = id
		if !seen[sl] {
			seen[sl] = true
			usedSlots++
		}
	}
	return usedSlots
}

// ShardInfo describes one shard's ownership of Codis slots.
type ShardInfo struct {
	ID     int
	Label  string
	Target string
}

// ShardMap maps each of the 1024 Codis slots to a shard index in [0, len(Shards)).
type ShardMap struct {
	Shards      []ShardInfo
	SlotToShard [MaxSlotNum]int
	SlotsPer    []int
}

// EqualShardMap splits 1024 slots contiguously across shards (matching
// scripts/validation/env/setup_cluster.py:split_slots).
func EqualShardMap(shards []ShardInfo) ShardMap {
	if len(shards) == 0 {
		shards = []ShardInfo{{ID: 1, Label: "shard-1", Target: "target"}}
	}
	m := ShardMap{
		Shards:   append([]ShardInfo(nil), shards...),
		SlotsPer: make([]int, len(shards)),
	}
	n := len(shards)
	base := MaxSlotNum / n
	rem := MaxSlotNum % n
	slot := 0
	for i := 0; i < n; i++ {
		cnt := base
		if i < rem {
			cnt++
		}
		for j := 0; j < cnt; j++ {
			m.SlotToShard[slot] = i
			m.SlotsPer[i]++
			slot++
		}
	}
	return m
}

// NewShardMapFromSlots constructs a ShardMap from explicit slot->groupID assignments.
func NewShardMapFromSlots(shards []ShardInfo, slotGroupIDs [MaxSlotNum]int) ShardMap {
	if len(shards) == 0 {
		return EqualShardMap(nil)
	}
	gidToIdx := make(map[int]int, len(shards))
	for i, s := range shards {
		gidToIdx[s.ID] = i
	}
	m := ShardMap{
		Shards:   append([]ShardInfo(nil), shards...),
		SlotsPer: make([]int, len(shards)),
	}
	assigned := 0
	for sl := 0; sl < MaxSlotNum; sl++ {
		if idx, ok := gidToIdx[slotGroupIDs[sl]]; ok {
			m.SlotToShard[sl] = idx
			m.SlotsPer[idx]++
			assigned++
		}
	}
	if assigned == 0 {
		return EqualShardMap(shards)
	}
	return m
}

// ShardCoverage summarizes one shard's share of requests or keys.
type ShardCoverage struct {
	ShardID         int     `json:"shard_id"`
	Label           string  `json:"label"`
	Target          string  `json:"target"`
	SlotsOwned      int     `json:"slots_owned"`
	CoveredSlots    int     `json:"covered_slots"`
	Count           uint64  `json:"count"`
	Share           float64 `json:"share"`
	ExpectedShare   float64 `json:"expected_share"`
	MinAllowedShare float64 `json:"min_allowed_share"`
	Balanced        bool    `json:"balanced"`
}

// SlotCoverageReport is the self-verification proof of slot & shard distribution (§3.2).
type SlotCoverageReport struct {
	TotalCount      uint64          `json:"total_count"`
	CoveredSlots    int             `json:"covered_slots"`
	TotalSlots      int             `json:"total_slots"`
	CoverageRatio   float64         `json:"coverage_ratio"`
	ShardCount      int             `json:"shard_count"`
	PerShard        []ShardCoverage `json:"per_shard"`
	Balanced        bool            `json:"balanced"`
	ImbalanceReason string          `json:"imbalance_reason,omitempty"`
}

// AnalyzeSlotCoverage checks slot coverage and enforces the §3.2 invariant:
// if any shard's share is below 50% of its expected share (slots_owned / 1024),
// Balanced is false and ImbalanceReason explains why.
func AnalyzeSlotCoverage(slotCounts [MaxSlotNum]uint64, sm ShardMap) SlotCoverageReport {
	if len(sm.Shards) == 0 {
		sm = EqualShardMap(nil)
	}
	nShards := len(sm.Shards)
	shardCounts := make([]uint64, nShards)
	shardCovered := make([]int, nShards)
	var total uint64
	covered := 0
	for sl := 0; sl < MaxSlotNum; sl++ {
		c := slotCounts[sl]
		if c > 0 {
			covered++
			total += c
			idx := sm.SlotToShard[sl]
			if idx >= 0 && idx < nShards {
				shardCounts[idx] += c
				shardCovered[idx]++
			}
		}
	}

	report := SlotCoverageReport{
		TotalCount:    total,
		CoveredSlots:  covered,
		TotalSlots:    MaxSlotNum,
		CoverageRatio: float64(covered) / float64(MaxSlotNum),
		ShardCount:    nShards,
		PerShard:      make([]ShardCoverage, nShards),
		Balanced:      total > 0,
	}
	if total == 0 {
		report.ImbalanceReason = "zero total requests/keys recorded"
	}

	var reasons []string
	for i, s := range sm.Shards {
		expected := float64(sm.SlotsPer[i]) / float64(MaxSlotNum)
		minAllowed := expected * 0.5
		var share float64
		if total > 0 {
			share = float64(shardCounts[i]) / float64(total)
		}
		ok := true
		if sm.SlotsPer[i] > 0 && total > 0 && share < minAllowed {
			ok = false
			report.Balanced = false
			reasons = append(reasons, fmt.Sprintf("%s share %.2f%% < min %.2f%% (expected %.2f%%)",
				s.Label, share*100, minAllowed*100, expected*100))
		}
		report.PerShard[i] = ShardCoverage{
			ShardID:         s.ID,
			Label:           s.Label,
			Target:          s.Target,
			SlotsOwned:      sm.SlotsPer[i],
			CoveredSlots:    shardCovered[i],
			Count:           shardCounts[i],
			Share:           round4(share),
			ExpectedShare:   round4(expected),
			MinAllowedShare: round4(minAllowed),
			Balanced:        ok,
		}
	}
	if len(reasons) > 0 {
		report.ImbalanceReason = strings.Join(reasons, "; ")
	}
	return report
}

func round4(v float64) float64 {
	return float64(int64(v*10000+0.5)) / 10000
}
