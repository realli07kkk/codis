// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"bytes"
	"cmp"
	stdcontext "context"
	"encoding/base64"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	rdbmodel "github.com/hdt3213/rdb/model"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/utils/assert"
	"github.com/CodisLabs/codis/pkg/utils/bytesize"
)

const rdbAnalysisFixtureBase64 = "UkVESVMwMDAz/gAAFmtleV9pbl96ZXJvdGhfZGF0YWJhc2UEemVyb/4CABZrZXlfaW5fc2Vjb25kX2RhdGFiYXNlBnNlY29uZP8="

func writeRDBAnalysisFixture(t *testing.T, dir, name string) string {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(rdbAnalysisFixtureBase64)
	assert.MustNoError(t, err)
	path := filepath.Join(dir, name)
	assert.MustNoError(t, os.MkdirAll(filepath.Dir(path), 0755))
	assert.MustNoError(t, os.WriteFile(path, data, 0644))
	return path
}

func waitRDBAnalysisJob(t *testing.T, get func() (*RDBAnalysisJob, error)) *RDBAnalysisJob {
	t.Helper()
	deadline := time.Now().Add(time.Second * 5)
	for time.Now().Before(deadline) {
		job, err := get()
		assert.MustNoError(t, err)
		switch job.Status {
		case RDBAnalysisStatusDone, RDBAnalysisStatusError, RDBAnalysisStatusCanceled:
			return job
		}
		time.Sleep(time.Millisecond * 20)
	}
	t.Fatalf("rdb analysis job did not finish")
	return nil
}

func assertRDBAnalysisJobIDV7(t *testing.T, id string) {
	t.Helper()
	u, err := uuid.Parse(id)
	assert.MustNoError(t, err)
	assert.Must(t, u.Version() == 7)
}

func openTopomWithConfig(x *testing.T, cfg *Config) *Topom {
	t, err := New(newDiskClient(x), cfg)
	assert.MustNoError(x, err)
	assert.MustNoError(x, t.Start(false))
	return t
}

func TestRDBAnalysisManagerParsesWorkspaceFile(t *testing.T) {
	cfg := NewDefaultConfig()
	cfg.RDBAnalysisWorkspace = t.TempDir()
	manager := NewRDBAnalysisManager(cfg)
	defer manager.Close()

	writeRDBAnalysisFixture(t, cfg.RDBAnalysisWorkspace, "sample.rdb")
	job, err := manager.StartWorkspace("sample.rdb", RDBAnalysisOptions{TopN: 10})
	assert.MustNoError(t, err)
	assertRDBAnalysisJobIDV7(t, job.ID)

	done := waitRDBAnalysisJob(t, func() (*RDBAnalysisJob, error) {
		return manager.Get(job.ID)
	})
	assert.Must(t, done.Status == RDBAnalysisStatusDone)
	assert.Must(t, done.ObjectsRead == 2)
	assert.Must(t, done.DBCount == 2)
	assert.Must(t, done.TotalSize > 0)
	assert.Must(t, len(done.TypeSummary) == 1)
	assert.Must(t, done.TypeSummary[0].Name == "string")
	assert.Must(t, len(done.TopBigKeys) == 2)
	assert.Must(t, done.FlameGraph != nil)
}

// TestRDBAnalysisManagerParsesValkey92RDB feeds the mixed-type Valkey 9.2
// fixture (VALKEY081) through the dashboard analysis pipeline: every type must
// be counted and a path hash must not abort the parse (acceptance A5).
func TestRDBAnalysisManagerParsesValkey92RDB(t *testing.T) {
	cfg := NewDefaultConfig()
	cfg.RDBAnalysisWorkspace = t.TempDir()
	manager := NewRDBAnalysisManager(cfg)
	defer manager.Close()

	data, err := os.ReadFile(filepath.Join("..", "..", "third_party", "rdb", "core", "testdata", "valkey92.rdb"))
	assert.MustNoError(t, err)
	assert.Must(t, bytes.HasPrefix(data, []byte("VALKEY")))
	assert.MustNoError(t, os.WriteFile(filepath.Join(cfg.RDBAnalysisWorkspace, "valkey92.rdb"), data, 0644))

	job, err := manager.StartWorkspace("valkey92.rdb", RDBAnalysisOptions{TopN: 20})
	assert.MustNoError(t, err)
	done := waitRDBAnalysisJob(t, func() (*RDBAnalysisJob, error) {
		return manager.Get(job.ID)
	})
	assert.Must(t, done.Status == RDBAnalysisStatusDone)
	assert.Must(t, done.ObjectsRead == 15)

	types := map[string]int64{}
	for _, summary := range done.TypeSummary {
		types[summary.Name] = summary.KeyCount
	}
	for typ, want := range map[string]int64{
		"string": 3, "list": 2, "zset": 2, "hash": 3, "set": 3, "pathhash": 1, "stream": 1,
	} {
		assert.Must(t, types[typ] == want)
	}
}

func TestRDBAnalysisManagerUploadGeneratesUUIDV7JobID(t *testing.T) {
	cfg := NewDefaultConfig()
	cfg.RDBAnalysisWorkspace = t.TempDir()
	manager := NewRDBAnalysisManager(cfg)
	defer manager.Close()

	data, err := base64.StdEncoding.DecodeString(rdbAnalysisFixtureBase64)
	assert.MustNoError(t, err)
	job, err := manager.StartUpload("upload.rdb", strings.NewReader(string(data)), RDBAnalysisOptions{})
	assert.MustNoError(t, err)
	assertRDBAnalysisJobIDV7(t, job.ID)
}

func TestRDBAnalysisConfigAllowsOldConfigWithoutRDBFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dashboard.toml")
	assert.MustNoError(t, os.WriteFile(path, []byte(`
coordinator_name = "etcd"
coordinator_addr = "http://127.0.0.1:2379"
product_name = "codis-demo"
product_auth = ""
admin_addr = "127.0.0.1:0"
migration_method = "semi-async"
migration_parallel_slots = 100
migration_async_maxbulks = 200
migration_async_maxbytes = "32mb"
migration_async_numkeys = 500
migration_timeout = "30s"
sentinel_client_timeout = "10s"
sentinel_quorum = 2
sentinel_parallel_syncs = 1
sentinel_down_after = "30s"
sentinel_failover_timeout = "5m"
sentinel_notification_script = ""
sentinel_client_reconfig_script = ""
`), 0644))

	cfg := &Config{}
	assert.MustNoError(t, cfg.LoadFromFile(path))
	manager := NewRDBAnalysisManager(cfg)
	defer manager.Close()
	assert.Must(t, manager.workspace != "")
	assert.Must(t, manager.maxUpload > 0)
	assert.Must(t, manager.maxConcurrent > 0)
	assert.Must(t, manager.maxRetained > 0)
	assert.Must(t, manager.maxTopN > 0)
	assert.Must(t, !cfg.RDBAnalysisRemoteFetchEnabled)
	assert.Must(t, cfg.RDBAnalysisRemoteFetchAuth == "")
}

func TestRDBAnalysisRemoteFetchConfigRequiresAuthWhenEnabled(t *testing.T) {
	cfg := NewDefaultConfig()
	cfg.RDBAnalysisRemoteFetchEnabled = true
	cfg.RDBAnalysisRemoteFetchAuth = ""
	assert.Must(t, cfg.Validate() != nil)
}

func TestRDBAnalysisManagerRejectsWorkspaceEscape(t *testing.T) {
	cfg := NewDefaultConfig()
	cfg.RDBAnalysisWorkspace = t.TempDir()
	manager := NewRDBAnalysisManager(cfg)
	defer manager.Close()

	_, err := manager.StartWorkspace("../outside.rdb", RDBAnalysisOptions{})
	assert.Must(t, err != nil)
}

func TestRDBAnalysisManagerReportsInvalidRDB(t *testing.T) {
	cfg := NewDefaultConfig()
	cfg.RDBAnalysisWorkspace = t.TempDir()
	manager := NewRDBAnalysisManager(cfg)
	defer manager.Close()

	assert.MustNoError(t, os.WriteFile(filepath.Join(cfg.RDBAnalysisWorkspace, "bad.rdb"), []byte("not an rdb"), 0644))
	job, err := manager.StartWorkspace("bad.rdb", RDBAnalysisOptions{})
	assert.MustNoError(t, err)

	done := waitRDBAnalysisJob(t, func() (*RDBAnalysisJob, error) {
		return manager.Get(job.ID)
	})
	assert.Must(t, done.Status == RDBAnalysisStatusError)
	assert.Must(t, done.Error != "")
}

func TestRDBAnalysisManagerRejectsOversizedUpload(t *testing.T) {
	cfg := NewDefaultConfig()
	cfg.RDBAnalysisWorkspace = t.TempDir()
	manager := NewRDBAnalysisManager(cfg)
	defer manager.Close()
	manager.maxUpload = 3

	_, err := manager.StartUpload("too-large.rdb", strings.NewReader("1234"), RDBAnalysisOptions{})
	assert.Must(t, err != nil)

	entries, err := os.ReadDir(filepath.Join(cfg.RDBAnalysisWorkspace, "uploads"))
	assert.MustNoError(t, err)
	assert.Must(t, len(entries) == 0)
}

func TestRDBAnalysisManagerRejectsConcurrentJobLimit(t *testing.T) {
	cfg := NewDefaultConfig()
	cfg.RDBAnalysisWorkspace = t.TempDir()
	manager := NewRDBAnalysisManager(cfg)
	defer manager.Close()
	manager.maxConcurrent = 1

	writeRDBAnalysisFixture(t, cfg.RDBAnalysisWorkspace, "sample.rdb")
	manager.jobs["busy"] = &RDBAnalysisJob{
		ID:     "busy",
		Status: RDBAnalysisStatusRunning,
		mu:     &sync.Mutex{},
	}

	_, err := manager.StartWorkspace("sample.rdb", RDBAnalysisOptions{})
	assert.Must(t, err != nil)
}

func TestRDBAnalysisOptionsAndPrefixHelpers(t *testing.T) {
	cfg := NewDefaultConfig()
	manager := NewRDBAnalysisManager(cfg)
	defer manager.Close()
	manager.maxTopN = 2

	options := manager.normalizeOptions(RDBAnalysisOptions{
		TopN:             100,
		MaxDepth:         100,
		PrefixSeparators: []string{"", "|", ":"},
	})
	assert.Must(t, options.TopN == 2)
	assert.Must(t, options.MaxDepth == rdbAnalysisMaxDepth)
	assert.Must(t, len(options.PrefixSeparators) == 2)
	assert.Must(t, options.PrefixSeparators[0] == "|")

	prefixes := analysisPrefixes(0, "svc:tenant:user:42", []string{":"}, 2)
	assert.Must(t, len(prefixes) == 2)
	assert.Must(t, prefixes[0] == "db0:svc:*")
	assert.Must(t, prefixes[1] == "db0:svc:tenant:*")
}

func TestRDBAnalysisTopHotKeysSortsByFrequency(t *testing.T) {
	top := newRDBAnalysisTopKeys(2, false)
	var seq int64
	for _, key := range []RDBAnalysisKeyEntry{
		{Key: "b", Frequency: 1},
		{Key: "c", Frequency: 2},
		{Key: "a", Frequency: 2},
	} {
		seq++
		top.add(key, seq)
	}
	got := top.export()
	assert.Must(t, len(got) == 2)
	assert.Must(t, got[0].Key == "a")
	assert.Must(t, got[1].Key == "c")
}

// fakeRDBAnalysisObject and fakeRDBAnalysisObjectLFU implement the two rdb
// object interfaces the snapshot consumes: plain objects and objects carrying
// LFU eviction metadata.
type fakeRDBAnalysisObject struct {
	typ  string
	key  string
	enc  string
	db   int
	size int
	elem int
	exp  *time.Time
}

func (o *fakeRDBAnalysisObject) GetType() string           { return o.typ }
func (o *fakeRDBAnalysisObject) GetKey() string            { return o.key }
func (o *fakeRDBAnalysisObject) GetDBIndex() int           { return o.db }
func (o *fakeRDBAnalysisObject) GetExpiration() *time.Time { return o.exp }
func (o *fakeRDBAnalysisObject) GetSize() int              { return o.size }
func (o *fakeRDBAnalysisObject) GetElemCount() int         { return o.elem }
func (o *fakeRDBAnalysisObject) GetEncoding() string       { return o.enc }

type fakeRDBAnalysisObjectLFU struct {
	fakeRDBAnalysisObject
	freq int64
}

func (o *fakeRDBAnalysisObjectLFU) GetIdleTime() int64 { return -1 }
func (o *fakeRDBAnalysisObjectLFU) GetFreq() int64     { return o.freq }

type rdbAnalysisTopKeyCaseObject struct {
	db   int
	size int
	freq int64 // -1 means the object carries no eviction info
	key  string
}

func (o rdbAnalysisTopKeyCaseObject) object() rdbmodel.RedisObject {
	base := fakeRDBAnalysisObject{typ: "string", key: o.key, enc: "raw", db: o.db, size: o.size}
	if o.freq < 0 {
		return &base
	}
	return &fakeRDBAnalysisObjectLFU{fakeRDBAnalysisObject: base, freq: o.freq}
}

func (o rdbAnalysisTopKeyCaseObject) entry(freq int64) RDBAnalysisKeyEntry {
	return RDBAnalysisKeyEntry{
		DB:           o.db,
		Key:          o.key,
		Type:         "string",
		Size:         int64(o.size),
		SizeReadable: bytesize.Int64(int64(o.size)).HumanString(),
		Encoding:     "raw",
		Frequency:    freq,
	}
}

// referenceAddTopKeyBySize / referenceAddTopKeyByFrequency are verbatim copies
// of the pre-heap implementation; they are the oracle for output equivalence.
func referenceAddTopKeyBySize(list []RDBAnalysisKeyEntry, entry RDBAnalysisKeyEntry, limit int) []RDBAnalysisKeyEntry {
	list = append(list, entry)
	slices.SortStableFunc(list, func(a, b RDBAnalysisKeyEntry) int {
		if a.Size == b.Size {
			return cmp.Compare(a.Key, b.Key)
		}
		return cmp.Compare(b.Size, a.Size)
	})
	if len(list) > limit {
		list = list[:limit]
	}
	return list
}

func referenceAddTopKeyByFrequency(list []RDBAnalysisKeyEntry, entry RDBAnalysisKeyEntry, limit int) []RDBAnalysisKeyEntry {
	list = append(list, entry)
	slices.SortStableFunc(list, func(a, b RDBAnalysisKeyEntry) int {
		if a.Frequency == b.Frequency {
			return cmp.Compare(a.Key, b.Key)
		}
		return cmp.Compare(b.Frequency, a.Frequency)
	})
	if len(list) > limit {
		list = list[:limit]
	}
	return list
}

func referenceTopKeys(objects []rdbAnalysisTopKeyCaseObject, limit int, bySize bool) []RDBAnalysisKeyEntry {
	var list []RDBAnalysisKeyEntry
	for _, o := range objects {
		if bySize {
			list = referenceAddTopKeyBySize(list, o.entry(0), limit)
			continue
		}
		if o.freq < 0 {
			continue
		}
		list = referenceAddTopKeyByFrequency(list, o.entry(o.freq), limit)
	}
	if len(list) == 0 {
		return nil
	}
	return list
}

func snapshotTopKeys(t *testing.T, objects []rdbAnalysisTopKeyCaseObject, limit int, bySize bool) []RDBAnalysisKeyEntry {
	t.Helper()
	options := RDBAnalysisOptions{TopN: limit, PrefixSeparators: []string{":"}, MaxDepth: rdbAnalysisDefaultMaxDepth}
	snapshot, err := newRDBAnalysisSnapshot(options)
	assert.MustNoError(t, err)
	for _, o := range objects {
		snapshot.add(o.object(), 0)
	}
	if bySize {
		return snapshot.topBigKeys.export()
	}
	return snapshot.topHotKeys.export()
}

func compareRDBAnalysisTopKeys(t *testing.T, name string, got, want []RDBAnalysisKeyEntry) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: top keys mismatch\n got: %+v\nwant: %+v", name, got, want)
	}
}

func TestRDBAnalysisTopKeysMatchStableSort(t *testing.T) {
	for _, c := range []struct {
		name    string
		topN    int
		objects []rdbAnalysisTopKeyCaseObject
	}{
		{
			name: "fewer than topn",
			topN: 5,
			objects: []rdbAnalysisTopKeyCaseObject{
				{key: "a", size: 10}, {key: "b", size: 30}, {key: "c", size: 20},
			},
		},
		{
			name: "exactly topn",
			topN: 3,
			objects: []rdbAnalysisTopKeyCaseObject{
				{key: "a", size: 10}, {key: "b", size: 30}, {key: "c", size: 20},
			},
		},
		{
			name: "more than topn",
			topN: 3,
			objects: []rdbAnalysisTopKeyCaseObject{
				{key: "a", size: 10}, {key: "b", size: 30}, {key: "c", size: 20},
				{key: "d", size: 40}, {key: "e", size: 5}, {key: "f", size: 25},
			},
		},
		{
			name: "size ties broken by key",
			topN: 2,
			objects: []rdbAnalysisTopKeyCaseObject{
				{key: "d", size: 10}, {key: "b", size: 10}, {key: "c", size: 10}, {key: "a", size: 10},
			},
		},
		{
			name: "same key across databases broken by arrival",
			topN: 2,
			objects: []rdbAnalysisTopKeyCaseObject{
				{db: 0, key: "dup", size: 10},
				{db: 1, key: "dup", size: 10},
				{db: 2, key: "dup", size: 10},
			},
		},
		{
			name: "same key across databases keeps larger arrival out on rank switch",
			topN: 3,
			objects: []rdbAnalysisTopKeyCaseObject{
				{db: 0, key: "dup", size: 10},
				{db: 1, key: "dup", size: 10},
				{db: 2, key: "bigger", size: 40},
				{db: 3, key: "dup", size: 10},
			},
		},
		{
			name: "topn zero",
			topN: 0,
			objects: []rdbAnalysisTopKeyCaseObject{
				{key: "a", size: 10}, {key: "b", size: 20},
			},
		},
		{
			name: "frequency ties broken by key",
			topN: 2,
			objects: []rdbAnalysisTopKeyCaseObject{
				{key: "d", size: 10, freq: 3}, {key: "b", size: 10, freq: 3},
				{key: "c", size: 10, freq: 3}, {key: "a", size: 10, freq: 1},
			},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, bySize := range []bool{true, false} {
				got := snapshotTopKeys(t, c.objects, c.topN, bySize)
				want := referenceTopKeys(c.objects, c.topN, bySize)
				compareRDBAnalysisTopKeys(t, fmt.Sprintf("%s bySize=%v", c.name, bySize), got, want)
			}
		})
	}
}

func TestRDBAnalysisTopKeysMatchStableSortRandomized(t *testing.T) {
	rng := rand.New(rand.NewSource(20240117))
	keys := []string{"alpha", "beta", "gamma", "delta", "dup", "dup", "epsilon"}
	for _, bySize := range []bool{true, false} {
		for _, topN := range []int{1, 2, 3, 7, 20} {
			for round := 0; round < 20; round++ {
				objects := make([]rdbAnalysisTopKeyCaseObject, 0, 500)
				for i := 0; i < 500; i++ {
					freq := int64(-1)
					if !bySize {
						freq = int64(rng.Intn(6))
					}
					objects = append(objects, rdbAnalysisTopKeyCaseObject{
						db:   rng.Intn(3),
						size: 1 + rng.Intn(8),
						freq: freq,
						key:  keys[rng.Intn(len(keys))],
					})
				}
				got := snapshotTopKeys(t, objects, topN, bySize)
				want := referenceTopKeys(objects, topN, bySize)
				compareRDBAnalysisTopKeys(t, fmt.Sprintf("bySize=%v topN=%d round=%d", bySize, topN, round), got, want)
			}
		}
	}
}

// TestRDBAnalysisProgressDoesNotExportSummaries pins the decoupling: in-run
// updates only carry counters, the summaries arrive with the final snapshot.
func TestRDBAnalysisProgressDoesNotExportSummaries(t *testing.T) {
	snapshot, err := newRDBAnalysisSnapshot(RDBAnalysisOptions{TopN: 10, PrefixSeparators: []string{":"}})
	assert.MustNoError(t, err)
	snapshot.add(rdbAnalysisTopKeyCaseObject{key: "svc:user:1", size: 10}.object(), 128)

	job := &RDBAnalysisJob{mu: &sync.Mutex{}}
	job.updateProgress(snapshot)
	assert.Must(t, job.ObjectsRead == 1)
	assert.Must(t, job.BytesRead == 128)
	assert.Must(t, job.TotalSize == 10)
	assert.Must(t, job.DBCount == 1)
	assert.Must(t, len(job.TypeSummary) == 0)
	assert.Must(t, len(job.DBSummary) == 0)
	assert.Must(t, len(job.TopBigKeys) == 0)
	assert.Must(t, len(job.TopHotKeys) == 0)
	assert.Must(t, len(job.PrefixSummary) == 0)
	assert.Must(t, job.FlameGraph == nil)

	job.updateSnapshot(snapshot)
	assert.Must(t, len(job.TypeSummary) == 1)
	assert.Must(t, len(job.DBSummary) == 1)
	assert.Must(t, len(job.TopBigKeys) == 1)
	assert.Must(t, len(job.PrefixSummary) == 2)
	assert.Must(t, job.FlameGraph != nil)
}

// TestRDBAnalysisPrefixAndFlameGraphSemantics pins the documented D1a
// invariant: "foo" (10 B) + "foo:bar" (20 B) yields db0:foo:* = 20 B with one
// key in the prefix summary, while the flame node for db0 -> foo aggregates
// its own value plus descendants = 30 B.
func TestRDBAnalysisPrefixAndFlameGraphSemantics(t *testing.T) {
	snapshot, err := newRDBAnalysisSnapshot(RDBAnalysisOptions{TopN: 20, PrefixSeparators: []string{":"}, MaxDepth: rdbAnalysisDefaultMaxDepth})
	assert.MustNoError(t, err)
	snapshot.add(rdbAnalysisTopKeyCaseObject{db: 0, key: "foo", size: 10}.object(), 0)
	snapshot.add(rdbAnalysisTopKeyCaseObject{db: 0, key: "foo:bar", size: 20}.object(), 0)

	prefixes := snapshot.prefixSummary()
	assert.Must(t, len(prefixes) == 1)
	assert.Must(t, prefixes[0].Name == "db0:foo:*")
	assert.Must(t, prefixes[0].Size == 20)
	assert.Must(t, prefixes[0].KeyCount == 1)
	assert.Must(t, prefixes[0].SizeReadable == bytesize.Int64(20).HumanString())

	root := snapshot.flameRoot.export()
	assert.Must(t, root != nil)
	assert.Must(t, root.Value == 30)
	assert.Must(t, len(root.Children) == 1)
	db := root.Children[0]
	assert.Must(t, db.Name == "db0")
	assert.Must(t, db.Value == 30)
	assert.Must(t, len(db.Children) == 1)
	foo := db.Children[0]
	assert.Must(t, foo.Name == "foo")
	assert.Must(t, foo.Value == 30)

	top := snapshot.topBigKeys.export()
	assert.Must(t, len(top) == 2)
	assert.Must(t, top[0].Key == "foo:bar")
	assert.Must(t, top[0].SizeReadable == bytesize.Int64(20).HumanString())
	assert.Must(t, top[1].Key == "foo")
	assert.Must(t, top[1].SizeReadable == bytesize.Int64(10).HumanString())
}

func TestApiRDBAnalysis(t *testing.T) {
	topom := openTopom(t)
	defer topom.Close()
	topom.rdbAnalysis.workspace = t.TempDir()

	writeRDBAnalysisFixture(t, topom.rdbAnalysis.workspace, "api.rdb")

	client := newApiClient(topom)
	id, err := client.StartRDBAnalysis("api.rdb", RDBAnalysisOptions{TopN: 5})
	assert.MustNoError(t, err)
	assert.Must(t, id != "")

	done := waitRDBAnalysisJob(t, func() (*RDBAnalysisJob, error) {
		return client.GetRDBAnalysis(id)
	})
	assert.Must(t, done.Status == RDBAnalysisStatusDone)
	assert.Must(t, done.Source == "workspace:api.rdb")
	assert.Must(t, done.ObjectsRead == 2)

	assert.MustNoError(t, client.CancelRDBAnalysis(id))
	assert.MustNoError(t, client.RemoveRDBAnalysis(id))
	_, err = client.GetRDBAnalysis(id)
	assert.Must(t, err != nil)
}

func TestApiRDBAnalysisRequiresXAuth(t *testing.T) {
	topom := openTopom(t)
	defer topom.Close()
	topom.rdbAnalysis.workspace = t.TempDir()
	writeRDBAnalysisFixture(t, topom.rdbAnalysis.workspace, "api.rdb")

	client := NewApiClient(topom.model.AdminAddr)
	_, err := client.StartRDBAnalysis("api.rdb", RDBAnalysisOptions{})
	assert.Must(t, err != nil)
}

func TestApiRDBAnalysisRemoteFetchDisabled(t *testing.T) {
	topom := openTopom(t)
	defer topom.Close()

	client := newApiClient(topom)
	_, err := client.StartRDBAnalysisRemoteFetch("127.0.0.1:6379", RDBAnalysisOptions{})
	assert.Must(t, err != nil)
	assert.Must(t, strings.Contains(err.Error(), "remote fetch is disabled"))
}

func TestApiRDBAnalysisRemoteFetchRejectsServerOutsideProduct(t *testing.T) {
	cfg := *config
	cfg.RDBAnalysisRemoteFetchEnabled = true
	cfg.RDBAnalysisRemoteFetchAuth = "secret"
	topom := openTopomWithConfig(t, &cfg)
	defer topom.Close()

	var hits int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hits++
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := newApiClient(topom)
	addr := strings.TrimPrefix(server.URL, "http://")
	_, err := client.StartRDBAnalysisRemoteFetch(addr, RDBAnalysisOptions{})
	assert.Must(t, err != nil)
	assert.Must(t, strings.Contains(err.Error(), "not in current product"))
	assert.Must(t, hits == 0)
}

func TestApiRDBAnalysisRemoteFetchRequiresXAuthBeforeOutbound(t *testing.T) {
	topom := openRemoteFetchTopom(t)
	defer topom.Close()

	var hits int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hits++
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	addr := remoteFetchAddr(server)
	seedGroupWithAddr(t, topom, 102, addr)

	client := NewApiClient(topom.model.AdminAddr)
	_, err := client.StartRDBAnalysisRemoteFetch(addr, RDBAnalysisOptions{})
	assert.Must(t, err != nil)
	assert.Must(t, hits == 0)
}

func TestApiRDBAnalysisRemoteFetchRejectsInvalidServerAddr(t *testing.T) {
	topom := openRemoteFetchTopom(t)
	defer topom.Close()

	var hits int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hits++
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	addr := remoteFetchAddr(server)
	client := newApiClient(topom)
	for _, serverAddr := range []string{
		"http://" + addr,
		addr + "/codis/rdb/latest",
		addr + "?auth=secret",
		addr + "#fragment",
	} {
		_, err := client.StartRDBAnalysisRemoteFetch(serverAddr, RDBAnalysisOptions{})
		assert.Must(t, err != nil)
		assert.Must(t, strings.Contains(err.Error(), "invalid rdb analysis remote fetch server_addr"))
	}
	assert.Must(t, hits == 0)
}

// seedGroupWithAddr registers addr as the only server of group gid directly in
// the store. The RDB remote-fetch tests model an HTTP export endpoint as a group
// server, so they must bypass the Valkey admission handshake.
func seedGroupWithAddr(t *testing.T, s *Topom, gid int, addr string) {
	t.Helper()
	contextCreateGroup(t, s, &models.Group{Id: gid, Servers: []*models.GroupServer{{Addr: addr}}})
}

func openRemoteFetchTopom(t *testing.T) *Topom {
	t.Helper()
	cfg := *config
	cfg.RDBAnalysisRemoteFetchEnabled = true
	cfg.RDBAnalysisRemoteFetchAuth = "secret"
	topom := openTopomWithConfig(t, &cfg)
	topom.rdbAnalysis.workspace = t.TempDir()
	return topom
}

func newRDBExportFixtureServer(t *testing.T) (*httptest.Server, []byte) {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(rdbAnalysisFixtureBase64)
	assert.MustNoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		assert.Must(t, req.URL.Path == rdbAnalysisRemoteFetchPath)
		assert.Must(t, req.Header.Get(rdbAnalysisRemoteFetchAuthHeader) == "secret")
		w.Header().Set("Content-Disposition", `attachment; filename="remote.rdb"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Write(data)
	}))
	return server, data
}

func TestApiRDBAnalysisRemoteFetchStartsJob(t *testing.T) {
	topom := openRemoteFetchTopom(t)
	defer topom.Close()
	server, _ := newRDBExportFixtureServer(t)
	defer server.Close()

	addr := remoteFetchAddr(server)
	seedGroupWithAddr(t, topom, 100, addr)

	client := newApiClient(topom)
	id, err := client.StartRDBAnalysisRemoteFetch(addr, RDBAnalysisOptions{TopN: 5})
	assert.MustNoError(t, err)
	assert.Must(t, id != "")
	assertRDBAnalysisJobIDV7(t, id)

	done := waitRDBAnalysisJob(t, func() (*RDBAnalysisJob, error) {
		return client.GetRDBAnalysis(id)
	})
	assert.Must(t, done.Status == RDBAnalysisStatusDone)
	assert.Must(t, done.Source == "remote-http:"+addr+"/remote.rdb")
	assert.Must(t, done.ObjectsRead == 2)
	// D1b: the remote body is streamed straight into the decoder, so the job
	// never creates a workspace/remote file.
	assert.Must(t, remoteFetchTempFileCount(t, topom.rdbAnalysis) == 0)

	assert.MustNoError(t, client.RemoveRDBAnalysis(id))
	assert.Must(t, remoteFetchTempFileCount(t, topom.rdbAnalysis) == 0)
}

func TestApiRDBAnalysisRemoteFetchCleansUpWhenAnalysisLimitReached(t *testing.T) {
	topom := openRemoteFetchTopom(t)
	defer topom.Close()
	topom.rdbAnalysis.maxConcurrent = 1
	topom.rdbAnalysis.jobs["busy"] = &RDBAnalysisJob{
		ID:     "busy",
		Status: RDBAnalysisStatusRunning,
		mu:     &sync.Mutex{},
	}
	server, _ := newRDBExportFixtureServer(t)
	defer server.Close()

	addr := remoteFetchAddr(server)
	seedGroupWithAddr(t, topom, 101, addr)

	client := newApiClient(topom)
	_, err := client.StartRDBAnalysisRemoteFetch(addr, RDBAnalysisOptions{})
	assert.Must(t, err != nil)
	assert.Must(t, strings.Contains(err.Error(), "too many running rdb analysis jobs"))
	assert.Must(t, remoteFetchTempFileCount(t, topom.rdbAnalysis) == 0)
}

func TestApiRDBAnalysisRemoteFetchRejectsFetchConcurrencyLimit(t *testing.T) {
	topom := openRemoteFetchTopom(t)
	defer topom.Close()
	topom.rdbAnalysis.remoteFetchMaxConcurrent = 1
	data, err := base64.StdEncoding.DecodeString(rdbAnalysisFixtureBase64)
	assert.MustNoError(t, err)

	started := make(chan struct{})
	release := make(chan struct{})
	var hits int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if atomic.AddInt32(&hits, 1) == 1 {
			close(started)
			<-release
		}
		w.Header().Set("Content-Disposition", `attachment; filename="remote.rdb"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Write(data)
	}))
	defer server.Close()

	addr := remoteFetchAddr(server)
	seedGroupWithAddr(t, topom, 103, addr)

	client := newApiClient(topom)
	type result struct {
		id  string
		err error
	}
	done := make(chan result, 1)
	go func() {
		id, err := client.StartRDBAnalysisRemoteFetch(addr, RDBAnalysisOptions{})
		done <- result{id: id, err: err}
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatalf("first remote fetch did not start")
	}
	_, err = client.StartRDBAnalysisRemoteFetch(addr, RDBAnalysisOptions{})
	assert.Must(t, err != nil)
	assert.Must(t, strings.Contains(err.Error(), "too many running rdb analysis remote fetches"))
	assert.Must(t, atomic.LoadInt32(&hits) == 1)

	close(release)
	first := <-done
	assert.MustNoError(t, first.err)
	assertRDBAnalysisJobIDV7(t, first.id)
}

func newRemoteFetchTestManager(t *testing.T) *RDBAnalysisManager {
	t.Helper()
	cfg := NewDefaultConfig()
	cfg.RDBAnalysisWorkspace = t.TempDir()
	cfg.RDBAnalysisRemoteFetchAuth = "secret"
	manager := NewRDBAnalysisManager(cfg)
	manager.maxUpload = 1024
	return manager
}

func remoteFetchAddr(server *httptest.Server) string {
	return strings.TrimPrefix(server.URL, "http://")
}

func remoteFetchTarget(server *httptest.Server) rdbAnalysisRemoteFetchTarget {
	return rdbAnalysisRemoteFetchTarget{serverAddr: remoteFetchAddr(server)}
}

func remoteFetchTempFileCount(t *testing.T, manager *RDBAnalysisManager) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(manager.workspace, "remote"))
	if os.IsNotExist(err) {
		return 0
	}
	assert.MustNoError(t, err)
	return len(entries)
}

func TestRDBAnalysisRemoteFetchStreamsBody(t *testing.T) {
	manager := newRemoteFetchTestManager(t)
	defer manager.Close()
	data, err := base64.StdEncoding.DecodeString(rdbAnalysisFixtureBase64)
	assert.MustNoError(t, err)

	var auth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		auth = req.Header.Get(rdbAnalysisRemoteFetchAuthHeader)
		w.Header().Set("Content-Disposition", `attachment; filename="dump.rdb"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Write(data)
	}))
	defer server.Close()

	file, err := manager.fetchRemoteRDB(stdcontext.Background(), remoteFetchTarget(server))
	assert.MustNoError(t, err)
	defer file.body.Close()
	assert.Must(t, auth == "secret")
	assert.Must(t, file.size == int64(len(data)))
	assert.Must(t, file.source == "remote-http:"+remoteFetchAddr(server)+"/dump.rdb")
	got, err := io.ReadAll(file.body)
	assert.MustNoError(t, err)
	assert.Must(t, string(got) == string(data))
	assert.Must(t, remoteFetchTempFileCount(t, manager) == 0)
}

func TestRDBAnalysisRemoteFetchRejectsHTTPError(t *testing.T) {
	manager := newRemoteFetchTestManager(t)
	defer manager.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte("secret path should not be relayed"))
	}))
	defer server.Close()

	_, err := manager.fetchRemoteRDB(stdcontext.Background(), remoteFetchTarget(server))
	assert.Must(t, err != nil)
	assert.Must(t, strings.Contains(err.Error(), "403 Forbidden"))
	assert.Must(t, !strings.Contains(err.Error(), "secret path"))
	assert.Must(t, remoteFetchTempFileCount(t, manager) == 0)
}

func TestRDBAnalysisRemoteFetchDoesNotFollowRedirect(t *testing.T) {
	manager := newRemoteFetchTestManager(t)
	defer manager.Close()
	var redirectedAuth string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		redirectedAuth = req.Header.Get(rdbAnalysisRemoteFetchAuthHeader)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, target.URL, http.StatusFound)
	}))
	defer server.Close()

	_, err := manager.fetchRemoteRDB(stdcontext.Background(), remoteFetchTarget(server))
	assert.Must(t, err != nil)
	assert.Must(t, strings.Contains(err.Error(), "302 Found"))
	assert.Must(t, redirectedAuth == "")
}

func TestRDBAnalysisRemoteFetchRejectsOversizedContentLength(t *testing.T) {
	manager := newRemoteFetchTestManager(t)
	defer manager.Close()
	manager.maxUpload = 3
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Length", "4")
		w.Write([]byte("1234"))
	}))
	defer server.Close()

	_, err := manager.fetchRemoteRDB(stdcontext.Background(), remoteFetchTarget(server))
	assert.Must(t, err != nil)
	assert.Must(t, strings.Contains(err.Error(), "exceeds max size"))
	assert.Must(t, remoteFetchTempFileCount(t, manager) == 0)
}

func TestRDBAnalysisRemoteFetchRejectsOversizedBody(t *testing.T) {
	manager := newRemoteFetchTestManager(t)
	defer manager.Close()
	manager.maxUpload = 3
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		// Flush first so the body is chunked and has no Content-Length: the
		// limit can then only be enforced while streaming.
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		w.Write([]byte("1234"))
	}))
	defer server.Close()

	job, err := manager.startRemoteFetch(stdcontext.Background(), remoteFetchTarget(server), RDBAnalysisOptions{})
	assert.MustNoError(t, err)
	done := waitRDBAnalysisJob(t, func() (*RDBAnalysisJob, error) {
		return manager.Get(job.ID)
	})
	assert.Must(t, done.Status == RDBAnalysisStatusError)
	assert.Must(t, strings.Contains(done.Error, "exceeds max size"))
	assert.Must(t, remoteFetchTempFileCount(t, manager) == 0)
	assert.MustNoError(t, manager.Remove(job.ID))
}

func TestRDBAnalysisRemoteFetchHonorsContextCancel(t *testing.T) {
	manager := newRemoteFetchTestManager(t)
	defer manager.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Write([]byte("REDIS0001"))
	}))
	defer server.Close()

	ctx, cancel := stdcontext.WithCancel(stdcontext.Background())
	cancel()
	_, err := manager.fetchRemoteRDB(ctx, remoteFetchTarget(server))
	assert.Must(t, err != nil)
	assert.Must(t, remoteFetchTempFileCount(t, manager) == 0)
}

func TestRDBAnalysisIntegrity(t *testing.T) {
	data, err := os.ReadFile("../../third_party/rdb/core/testdata/valkey92.rdb")
	assert.MustNoError(t, err)
	bad, zero := bytes.Clone(data), bytes.Clone(data)
	bad[len(bad)-1] ^= 1
	clear(zero[len(zero)-8:])
	for _, tc := range []struct {
		name  string
		input []byte
		want  string
	}{
		{"aux", data[:24], RDBAnalysisStatusError},
		{"resize", []byte("REDIS0009\xfb\x01"), RDBAnalysisStatusError},
		{"short", data[:len(data)-8], RDBAnalysisStatusError},
		{"checksum", bad, RDBAnalysisStatusError},
		{"disabled", zero, RDBAnalysisStatusDone},
		{"valid", data, RDBAnalysisStatusDone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newRemoteFetchTestManager(t)
			defer m.Close()
			m.maxUpload = 1 << 20
			assert.MustNoError(t, os.WriteFile(filepath.Join(m.workspace, "input.rdb"), tc.input, 0600))
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(tc.input) }))
			defer srv.Close()
			check := func(job *RDBAnalysisJob, err error) {
				t.Helper()
				assert.MustNoError(t, err)
				got := waitRDBAnalysisJob(t, func() (*RDBAnalysisJob, error) { return m.Get(job.ID) })
				if got.Status != tc.want || (tc.want == RDBAnalysisStatusDone && got.ObjectsRead != 15) {
					t.Errorf("%s: status=%s objects=%d error=%s", job.Source, got.Status, got.ObjectsRead, got.Error)
				}
			}
			check(m.StartWorkspace("input.rdb", RDBAnalysisOptions{}))
			check(m.startUploadStream("input.rdb", bytes.NewReader(tc.input), RDBAnalysisOptions{}))
			check(m.startRemoteFetch(stdcontext.Background(), remoteFetchTarget(srv), RDBAnalysisOptions{}))
		})
	}
}

func TestRDBAnalysisAdmissionAndCancel(t *testing.T) {
	m := newRemoteFetchTestManager(t)
	defer m.Close()
	m.maxConcurrent = 1
	const n = 32
	start := make(chan struct{})
	jobs := make(chan string, n)
	var wg sync.WaitGroup
	for range n {
		r, w := io.Pipe()
		defer w.Close()
		wg.Go(func() {
			<-start
			j, err := m.startStreamingJob("pipe", r, 0, 0, RDBAnalysisOptions{})
			if err == nil {
				jobs <- j.ID
			} else if !strings.Contains(err.Error(), "too many running") {
				t.Error(err)
			}
		})
	}
	close(start)
	wg.Wait()
	close(jobs)
	if len(jobs) != 1 {
		t.Errorf("admitted %d, want 1", len(jobs))
	}
	for id := range jobs {
		assert.MustNoError(t, m.Cancel(id))
	}
	deadline := time.Now().Add(time.Second)
	for {
		j, err := m.startStreamingJob("next", io.NopCloser(strings.NewReader("")), 0, 0, RDBAnalysisOptions{})
		if err == nil {
			assert.MustNoError(t, m.Remove(j.ID))
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("cancel did not release slot: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestRDBAnalysisStopBlockedRemote(t *testing.T) {
	for _, action := range []string{"cancel", "remove", "close"} {
		t.Run(action, func(t *testing.T) {
			m := newRemoteFetchTestManager(t)
			defer m.Close()
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte("REDIS0009"))
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
				case <-release:
				}
			}))
			defer srv.Close()
			defer close(release)
			job, err := m.startRemoteFetch(stdcontext.Background(), remoteFetchTarget(srv), RDBAnalysisOptions{})
			assert.MustNoError(t, err)
			switch action {
			case "cancel":
				assert.MustNoError(t, m.Cancel(job.ID))
			case "remove":
				assert.MustNoError(t, m.Remove(job.ID))
			case "close":
				m.Close()
			}
			deadline := time.Now().Add(time.Second)
			for {
				m.mu.Lock()
				active := m.remoteFetchActive
				m.mu.Unlock()
				if active == 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("remote body still held")
				}
				time.Sleep(time.Millisecond)
			}
			if action != "remove" {
				done := waitRDBAnalysisJob(t, func() (*RDBAnalysisJob, error) { return m.Get(job.ID) })
				assert.Must(t, done.Status == RDBAnalysisStatusCanceled)
			}
		})
	}
}

func TestRDBAnalysisBoundedSummaries(t *testing.T) {
	s, err := newRDBAnalysisSnapshot(RDBAnalysisOptions{TopN: 5, PrefixSeparators: []string{":"}, MaxDepth: 16})
	assert.MustNoError(t, err)
	for i := range 20000 {
		s.add(rdbAnalysisTopKeyCaseObject{key: fmt.Sprintf("%d:a:b:c:d", i), size: 1}.object(), 0)
	}
	s.add(rdbAnalysisTopKeyCaseObject{key: strings.Repeat("k", 100000), size: 50000}.object(), 0)
	j := &RDBAnalysisJob{mu: &sync.Mutex{}}
	j.updateSnapshot(s)
	var count func(*RDBAnalysisFlameNode) int
	count = func(n *RDBAnalysisFlameNode) int {
		total := 1
		for _, c := range n.Children {
			total += count(c)
		}
		return total
	}
	assert.Must(t, j.Truncated && j.Snapshot().FlameGraph.OtherSize == 50000)
	assert.Must(t, j.FlameGraph.Children[0].OtherSize > 0 && s.prefixBytes <= rdbAnalysisMaxPrefixBytes && s.flameBytes <= rdbAnalysisMaxFlameBytes)
	if len(s.prefixStats) > rdbAnalysisMaxPrefixes || count(j.FlameGraph) > rdbAnalysisMaxFlameNodes || len(j.TopBigKeys[0].Key) > rdbAnalysisMaxKeyBytes {
		t.Errorf("unbounded prefix=%d nodes=%d key length=%d", len(s.prefixStats), count(j.FlameGraph), len(j.TopBigKeys[0].Key))
	}
	assert.Must(t, j.ObjectsRead == 20001 && j.TotalSize == 70000 && j.FlameGraph.Value == 70000 && len(j.PrefixSummary) == 5)
}
