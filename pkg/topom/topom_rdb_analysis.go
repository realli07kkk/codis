// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"bufio"
	"cmp"
	"container/heap"
	stdcontext "context"
	stderrors "errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	rdbmodel "github.com/hdt3213/rdb/model"
	"github.com/hdt3213/rdb/parser"

	"github.com/CodisLabs/codis/pkg/utils/bytesize"
	"github.com/CodisLabs/codis/pkg/utils/errors"
	"github.com/CodisLabs/codis/pkg/utils/log"
)

const (
	RDBAnalysisStatusQueued   = "queued"
	RDBAnalysisStatusRunning  = "running"
	RDBAnalysisStatusDone     = "done"
	RDBAnalysisStatusError    = "error"
	RDBAnalysisStatusCanceled = "canceled"

	rdbAnalysisDefaultTopN      = 20
	rdbAnalysisDefaultMaxDepth  = 3
	rdbAnalysisMaxDepth         = 16
	rdbAnalysisProgressInterval = 128

	// 分别约束聚合基数和名称字节数，避免长键或宽树撑大常驻结果。
	rdbAnalysisMaxKeyBytes    = 1024
	rdbAnalysisMaxPrefixes    = 16384
	rdbAnalysisMaxPrefixBytes = 4 << 20
	rdbAnalysisMaxFlameNodes  = 1024
	rdbAnalysisMaxFlameBytes  = 256 << 10
	// rdbAnalysisReadBufferSize is the D1c read buffer used by parseJob. The
	// decoder wraps its reader in its own small bufio.Reader, so handing it a
	// large buffered reader is what turns the OS reads into 4 MiB chunks.
	rdbAnalysisReadBufferSize = 4 << 20
)

type RDBAnalysisOptions struct {
	TopN             int      `json:"top_n"`
	PrefixSeparators []string `json:"prefix_separators"`
	MaxDepth         int      `json:"max_depth"`
	Regex            string   `json:"regex"`
	IncludeExpired   bool     `json:"include_expired"`
}

type RDBAnalysisSummary struct {
	Name         string `json:"name"`
	DB           int    `json:"db,omitempty"`
	Size         int64  `json:"size"`
	SizeReadable string `json:"size_readable"`
	KeyCount     int64  `json:"key_count"`
}

type RDBAnalysisKeyEntry struct {
	DB           int    `json:"db"`
	Key          string `json:"key"`
	Type         string `json:"type"`
	Size         int64  `json:"size"`
	SizeReadable string `json:"size_readable"`
	ElementCount int    `json:"element_count"`
	Encoding     string `json:"encoding,omitempty"`
	Frequency    int64  `json:"frequency,omitempty"`
}

type RDBAnalysisFlameNode struct {
	OtherSize int64                   `json:"other_size,omitempty"`
	Name      string                  `json:"name"`
	Value     int64                   `json:"value"`
	Children  []*RDBAnalysisFlameNode `json:"children,omitempty"`
}

type RDBAnalysisJob struct {
	Truncated   bool               `json:"truncated,omitempty"`
	ID          string             `json:"id"`
	CreatedAt   time.Time          `json:"created_at"`
	UpdatedAt   time.Time          `json:"updated_at"`
	Status      string             `json:"status"`
	Source      string             `json:"source"`
	Options     RDBAnalysisOptions `json:"options"`
	FileSize    int64              `json:"file_size"`
	BytesRead   int64              `json:"bytes_read"`
	ObjectsRead int64              `json:"objects_read"`
	DBCount     int                `json:"db_count"`
	TotalSize   int64              `json:"total_size"`

	TypeSummary   []RDBAnalysisSummary  `json:"type_summary"`
	DBSummary     []RDBAnalysisSummary  `json:"db_summary"`
	TopBigKeys    []RDBAnalysisKeyEntry `json:"top_big_keys"`
	TopHotKeys    []RDBAnalysisKeyEntry `json:"top_hot_keys"`
	PrefixSummary []RDBAnalysisSummary  `json:"prefix_summary"`
	FlameGraph    *RDBAnalysisFlameNode `json:"flamegraph,omitempty"`
	Error         string                `json:"error,omitempty"`

	mu      *sync.Mutex
	cancel  stdcontext.CancelFunc
	done    chan struct{}
	path    string
	cleanup bool
	// reader is set only for jobs whose payload is streamed (uploaded multipart
	// body or a remote-fetch HTTP body); such jobs never hit the disk.
	reader io.ReadCloser
	// maxBytes, when positive, caps a streamed reader and makes parseJob report
	// an "exceeds max size" error once the payload goes past the limit.
	maxBytes int64
}

func (j *RDBAnalysisJob) Snapshot() *RDBAnalysisJob {
	j.mu.Lock()
	defer j.mu.Unlock()

	x := *j
	x.TypeSummary = append([]RDBAnalysisSummary(nil), j.TypeSummary...)
	x.DBSummary = append([]RDBAnalysisSummary(nil), j.DBSummary...)
	x.TopBigKeys = append([]RDBAnalysisKeyEntry(nil), j.TopBigKeys...)
	x.TopHotKeys = append([]RDBAnalysisKeyEntry(nil), j.TopHotKeys...)
	x.PrefixSummary = append([]RDBAnalysisSummary(nil), j.PrefixSummary...)
	x.FlameGraph = cloneRDBAnalysisFlameNode(j.FlameGraph)
	x.mu = nil
	x.cancel = nil
	x.done = nil
	x.path = ""
	x.cleanup = false
	x.reader = nil
	x.maxBytes = 0
	return &x
}

func (j *RDBAnalysisJob) setStatus(status string, err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.Status = status
	j.UpdatedAt = time.Now()
	if err != nil {
		j.Error = err.Error()
	}
}

// updateProgress publishes only the lightweight counters while a job runs. The
// summaries are exported once by updateSnapshot when the parse loop ends, so
// progress reporting never pays for a full export.
func (j *RDBAnalysisJob) updateProgress(snapshot *rdbAnalysisSnapshot) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.applyProgressLocked(snapshot)
}

// updateSnapshot publishes the final summaries. It is only called when the job
// finishes parsing.
func (j *RDBAnalysisJob) updateSnapshot(snapshot *rdbAnalysisSnapshot) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.applyProgressLocked(snapshot)
	j.TypeSummary = snapshot.typeSummary()
	j.DBSummary = snapshot.dbSummary()
	j.TopBigKeys = snapshot.topBigKeys.export()
	j.TopHotKeys = snapshot.topHotKeys.export()
	j.PrefixSummary = snapshot.prefixSummary()
	j.FlameGraph = snapshot.flameRoot.export()
	if j.FileSize <= 0 {
		// Streamed payloads have no known length up front (chunked remote
		// fetch or a multipart file part); publish the decoded byte count.
		j.FileSize = snapshot.bytesRead
	}
}

func (j *RDBAnalysisJob) applyProgressLocked(snapshot *rdbAnalysisSnapshot) {
	j.UpdatedAt = time.Now()
	j.BytesRead = snapshot.bytesRead
	j.ObjectsRead = snapshot.objectsRead
	j.DBCount = len(snapshot.dbSet)
	j.TotalSize = snapshot.totalSize
	j.Truncated = snapshot.truncated
}

type RDBAnalysisManager struct {
	mu            sync.Mutex
	jobs          map[string]*RDBAnalysisJob
	workspace     string
	maxUpload     int64
	maxConcurrent int
	closed        bool
	maxRetained   int
	maxTopN       int

	remoteFetchAuth          string
	remoteFetchTimeout       time.Duration
	remoteFetchMaxConcurrent int
	remoteFetchActive        int
}

func NewRDBAnalysisManager(config *Config) *RDBAnalysisManager {
	workspace := strings.TrimSpace(config.RDBAnalysisWorkspace)
	if workspace == "" {
		workspace = filepath.Join(os.TempDir(), "codis-rdb-analysis")
	}
	if abs, err := filepath.Abs(workspace); err == nil {
		workspace = abs
	}
	maxUpload := config.RDBAnalysisMaxUploadSize.Int64()
	if maxUpload <= 0 {
		maxUpload = bytesize.GB
	}
	maxConcurrent := config.RDBAnalysisMaxConcurrentJobs
	if maxConcurrent <= 0 {
		maxConcurrent = 1
	}
	maxRetained := config.RDBAnalysisMaxJobsRetained
	if maxRetained <= 0 {
		maxRetained = 16
	}
	maxTopN := config.RDBAnalysisMaxTopN
	if maxTopN <= 0 {
		maxTopN = 100
	}
	remoteFetchTimeout := config.RDBAnalysisRemoteFetchTimeout.Duration()
	if remoteFetchTimeout <= 0 {
		remoteFetchTimeout = 30 * time.Minute
	}
	remoteFetchMaxConcurrent := config.RDBAnalysisRemoteFetchMaxConcurrent
	if remoteFetchMaxConcurrent <= 0 {
		remoteFetchMaxConcurrent = 1
	}
	return &RDBAnalysisManager{
		jobs:          make(map[string]*RDBAnalysisJob),
		workspace:     workspace,
		maxUpload:     maxUpload,
		maxConcurrent: maxConcurrent,
		maxRetained:   maxRetained,
		maxTopN:       maxTopN,

		remoteFetchAuth:          config.RDBAnalysisRemoteFetchAuth,
		remoteFetchTimeout:       remoteFetchTimeout,
		remoteFetchMaxConcurrent: remoteFetchMaxConcurrent,
	}
}

func (m *RDBAnalysisManager) MaxUploadSize() int64 {
	return m.maxUpload
}

func (m *RDBAnalysisManager) StartWorkspace(path string, options RDBAnalysisOptions) (*RDBAnalysisJob, error) {
	abs, rel, err := m.resolveWorkspacePath(path)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(abs)
	if err != nil {
		return nil, errors.Trace(err)
	}
	if !st.Mode().IsRegular() {
		return nil, errors.Errorf("rdb analysis path must be a regular file")
	}
	return m.startJob("workspace:"+rel, abs, st.Size(), false, options)
}

func rdbAnalysisUploadName(filename string) string {
	name := filepath.Base(filename)
	if name == "." || name == string(filepath.Separator) {
		return "upload.rdb"
	}
	return name
}

// spillUpload writes reader to exactly one controlled file under uploads/ and
// enforces the same max upload size as the streaming parser. It is used by the
// legacy file-before-options upload order, where the options are not known yet
// and the payload therefore has to be held somewhere until they arrive.
func (m *RDBAnalysisManager) spillUpload(filename string, reader io.Reader) (path, name string, size int64, err error) {
	if err = os.MkdirAll(filepath.Join(m.workspace, "uploads"), 0755); err != nil {
		return "", "", 0, errors.Trace(err)
	}
	name = rdbAnalysisUploadName(filename)
	tmp, err := os.CreateTemp(filepath.Join(m.workspace, "uploads"), "rdb-analysis-*.rdb")
	if err != nil {
		return "", "", 0, errors.Trace(err)
	}
	path = tmp.Name()
	limited := &io.LimitedReader{R: reader, N: m.maxUpload + 1}
	n, copyErr := io.Copy(tmp, limited)
	if closeErr := tmp.Close(); copyErr == nil && closeErr != nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		os.Remove(path)
		return "", "", 0, errors.Trace(copyErr)
	}
	if n > m.maxUpload {
		os.Remove(path)
		return "", "", 0, errors.Errorf("rdb upload exceeds max size %s", bytesize.Int64(m.maxUpload).HumanString())
	}
	return path, name, n, nil
}

func (m *RDBAnalysisManager) StartUpload(filename string, reader io.Reader, options RDBAnalysisOptions) (*RDBAnalysisJob, error) {
	path, name, n, err := m.spillUpload(filename, reader)
	if err != nil {
		return nil, err
	}
	return m.startJob("upload:"+name, path, n, true, options)
}

// startUploadStream parses a multipart file part directly. Nothing is written
// to disk: the part is pumped through an in-memory pipe into the parse job and
// the handler only returns once the body has been consumed.
func (m *RDBAnalysisManager) startUploadStream(filename string, part io.Reader, options RDBAnalysisOptions) (*RDBAnalysisJob, error) {
	name := rdbAnalysisUploadName(filename)
	pr, pw := io.Pipe()
	job, err := m.startStreamingJob("upload:"+name, pr, 0, 0, options)
	if err != nil {
		pw.Close()
		return nil, err
	}
	limited := &io.LimitedReader{R: part, N: m.maxUpload + 1}
	n, copyErr := io.Copy(pw, limited)
	if copyErr != nil {
		_ = pw.CloseWithError(copyErr)
		if stderrors.Is(copyErr, io.ErrClosedPipe) {
			// The parser stopped reading (invalid RDB, concurrency cancel,
			// early parse error); surface the job so the caller polls it
			// exactly like a normal parse failure. startStreamingJob already
			// returned a snapshot.
			return job, nil
		}
		m.Remove(job.ID)
		return nil, errors.Trace(copyErr)
	}
	if n > m.maxUpload {
		err := errors.Errorf("rdb upload exceeds max size %s", bytesize.Int64(m.maxUpload).HumanString())
		_ = pw.CloseWithError(err)
		m.Remove(job.ID)
		return nil, err
	}
	_ = pw.Close()
	return job, nil
}

func (m *RDBAnalysisManager) newRemoteFetchHTTPClient() *http.Client {
	return &http.Client{
		Timeout: m.remoteFetchTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (m *RDBAnalysisManager) Get(id string) (*RDBAnalysisJob, error) {
	m.mu.Lock()
	job := m.jobs[id]
	m.mu.Unlock()
	if job == nil {
		return nil, errors.Errorf("rdb analysis job %s not found", id)
	}
	return job.Snapshot(), nil
}

func (m *RDBAnalysisManager) Cancel(id string) error {
	m.mu.Lock()
	job := m.jobs[id]
	m.mu.Unlock()
	if job == nil {
		return errors.Errorf("rdb analysis job %s not found", id)
	}
	job.mu.Lock()
	cancel := job.cancel
	status := job.Status
	job.mu.Unlock()
	if status == RDBAnalysisStatusDone || status == RDBAnalysisStatusError || status == RDBAnalysisStatusCanceled {
		return nil
	}
	if cancel != nil {
		cancel()
	}
	return nil
}

func (m *RDBAnalysisManager) Remove(id string) error {
	m.mu.Lock()
	job := m.jobs[id]
	m.mu.Unlock()
	if job == nil {
		return errors.Errorf("rdb analysis job %s not found", id)
	}
	job.mu.Lock()
	cancel := job.cancel
	path := job.path
	cleanup := job.cleanup
	job.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	// 解析退出前保留登记和并发名额，等待期间不得持有管理器锁。
	if job.done != nil {
		<-job.done
	}
	m.mu.Lock()
	delete(m.jobs, id)
	m.mu.Unlock()
	if cleanup && path != "" {
		_ = os.Remove(path)
	}
	return nil
}

func (m *RDBAnalysisManager) Close() {
	m.mu.Lock()
	m.closed = true
	jobs := make([]*RDBAnalysisJob, 0, len(m.jobs))
	for _, job := range m.jobs {
		jobs = append(jobs, job)
	}
	m.mu.Unlock()
	for _, job := range jobs {
		job.mu.Lock()
		cancel := job.cancel
		job.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	}
}

func (m *RDBAnalysisManager) startJob(source, path string, fileSize int64, cleanup bool, options RDBAnalysisOptions) (*RDBAnalysisJob, error) {
	return m.startJobWithReader(source, path, nil, 0, fileSize, cleanup, options)
}

// startStreamingJob creates a job that parses reader directly. The job owns
// the reader and closes it when parsing finishes or fails. maxBytes, when
// positive, caps the streamed payload.
func (m *RDBAnalysisManager) startStreamingJob(source string, reader io.ReadCloser, fileSize, maxBytes int64, options RDBAnalysisOptions) (*RDBAnalysisJob, error) {
	return m.startJobWithReader(source, "", reader, maxBytes, fileSize, false, options)
}

func (m *RDBAnalysisManager) startJobWithReader(source, path string, reader io.ReadCloser, maxBytes, fileSize int64, cleanup bool, options RDBAnalysisOptions) (*RDBAnalysisJob, error) {
	options = m.normalizeOptions(options)
	cleanupOnError := func() {
		if reader != nil {
			_ = reader.Close()
		}
		if cleanup && path != "" {
			_ = os.Remove(path)
		}
	}
	id, err := newRDBAnalysisJobID()
	if err != nil {
		cleanupOnError()
		return nil, err
	}

	m.mu.Lock()
	if err := m.checkConcurrentLimitLocked(); err != nil {
		m.mu.Unlock()
		cleanupOnError()
		return nil, err
	}
	ctx, cancel := stdcontext.WithCancel(stdcontext.Background())
	// 关闭输入才能唤醒阻塞在文件头或对象中间的读取，远程名额只归还一次。
	closeInput := sync.OnceFunc(func() {
		if reader != nil {
			_ = reader.Close()
		}
	})
	now := time.Now()
	job := &RDBAnalysisJob{
		ID:        id,
		CreatedAt: now,
		UpdatedAt: now,
		Status:    RDBAnalysisStatusQueued,
		Source:    source,
		Options:   options,
		FileSize:  fileSize,
		mu:        &sync.Mutex{},
		cancel:    func() { cancel(); closeInput() },
		done:      make(chan struct{}),
		path:      path,
		cleanup:   cleanup,
		reader:    reader,
		maxBytes:  maxBytes,
	}
	m.jobs[id] = job
	m.pruneLocked()
	m.mu.Unlock()

	go func() {
		defer close(job.done)
		defer cancel()
		m.runJob(ctx, job, closeInput)
	}()
	return job.Snapshot(), nil
}

func newRDBAnalysisJobID() (string, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return "", errors.Trace(err)
	}
	return id.String(), nil
}

func (m *RDBAnalysisManager) checkConcurrentLimitLocked() error {
	if m.closed {
		return errors.New("rdb analysis manager closed")
	}
	var n int
	for _, job := range m.jobs {
		job.mu.Lock()
		status := job.Status
		job.mu.Unlock()
		if status == RDBAnalysisStatusQueued || status == RDBAnalysisStatusRunning {
			n++
		}
	}
	if n >= m.maxConcurrent {
		return errors.Errorf("too many running rdb analysis jobs")
	}
	return nil
}

func (m *RDBAnalysisManager) pruneLocked() {
	if len(m.jobs) <= m.maxRetained {
		return
	}
	jobs := make([]*RDBAnalysisJob, 0, len(m.jobs))
	for _, job := range m.jobs {
		job.mu.Lock()
		status := job.Status
		job.mu.Unlock()
		if status != RDBAnalysisStatusQueued && status != RDBAnalysisStatusRunning {
			jobs = append(jobs, job)
		}
	}
	slices.SortStableFunc(jobs, func(a, b *RDBAnalysisJob) int {
		return a.CreatedAt.Compare(b.CreatedAt)
	})
	for len(m.jobs) > m.maxRetained && len(jobs) > 0 {
		job := jobs[0]
		jobs = jobs[1:]
		delete(m.jobs, job.ID)
		job.mu.Lock()
		path := job.path
		cleanup := job.cleanup
		job.mu.Unlock()
		if cleanup && path != "" {
			_ = os.Remove(path)
		}
	}
}

func (m *RDBAnalysisManager) normalizeOptions(options RDBAnalysisOptions) RDBAnalysisOptions {
	if options.TopN <= 0 {
		options.TopN = rdbAnalysisDefaultTopN
	}
	if options.TopN > m.maxTopN {
		options.TopN = m.maxTopN
	}
	options.PrefixSeparators = normalizeRDBAnalysisSeparators(options.PrefixSeparators)
	if options.MaxDepth < 0 {
		options.MaxDepth = 0
	} else {
		options.MaxDepth = maxRDBAnalysisDepth(options.MaxDepth)
	}
	return options
}

func (m *RDBAnalysisManager) resolveWorkspacePath(path string) (string, string, error) {
	if strings.TrimSpace(path) == "" {
		return "", "", errors.New("missing rdb analysis path")
	}
	workspace, err := filepath.Abs(m.workspace)
	if err != nil {
		return "", "", errors.Trace(err)
	}
	if resolved, err := filepath.EvalSymlinks(workspace); err == nil {
		workspace = resolved
	}
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		clean = filepath.Join(workspace, clean)
	}
	abs, err := filepath.Abs(clean)
	if err != nil {
		return "", "", errors.Trace(err)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	rel, err := filepath.Rel(workspace, abs)
	if err != nil {
		return "", "", errors.Trace(err)
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", "", errors.Errorf("rdb analysis path is outside workspace")
	}
	return abs, rel, nil
}

func (m *RDBAnalysisManager) runJob(ctx stdcontext.Context, job *RDBAnalysisJob, closeInput func()) {
	job.setStatus(RDBAnalysisStatusRunning, nil)
	start := time.Now()
	log.Warnf("rdb analysis job-[%s] start source=%s size=%d", job.ID, job.Source, job.FileSize)

	err := m.parseJob(ctx, job)
	closeInput()
	job.mu.Lock()
	job.reader, job.cancel = nil, nil
	job.mu.Unlock()
	switch {
	case ctx.Err() != nil:
		job.setStatus(RDBAnalysisStatusCanceled, nil)
		log.Warnf("rdb analysis job-[%s] canceled in %v", job.ID, time.Since(start))
	case err != nil:
		job.setStatus(RDBAnalysisStatusError, err)
		log.WarnErrorf(err, "rdb analysis job-[%s] failed in %v", job.ID, time.Since(start))
	default:
		job.setStatus(RDBAnalysisStatusDone, nil)
		log.Warnf("rdb analysis job-[%s] done in %v", job.ID, time.Since(start))
	}
}

func (m *RDBAnalysisManager) parseJob(ctx stdcontext.Context, job *RDBAnalysisJob) error {
	var source io.Reader
	if job.reader != nil {
		source = job.reader
	} else {
		file, err := os.Open(job.path)
		if err != nil {
			return errors.Trace(err)
		}
		defer file.Close()
		source = file
	}
	var limiter *rdbAnalysisLimitReader
	if job.maxBytes > 0 {
		limiter = &rdbAnalysisLimitReader{r: source, remaining: job.maxBytes}
		source = limiter
	}
	buffered := bufio.NewReaderSize(source, rdbAnalysisReadBufferSize)

	decoder := parser.NewDecoder(buffered)
	snapshot, err := newRDBAnalysisSnapshot(job.Options)
	if err != nil {
		return err
	}
	now := time.Now()
	err = decoder.Parse(func(object rdbmodel.RedisObject) bool {
		if ctx.Err() != nil {
			return false
		}
		if snapshot.accept(object, now) {
			snapshot.add(object, int64(decoder.GetReadCount()))
			if snapshot.objectsRead%rdbAnalysisProgressInterval == 0 {
				job.updateProgress(snapshot)
			}
		} else {
			snapshot.bytesRead = int64(decoder.GetReadCount())
		}
		return true
	})
	snapshot.bytesRead = int64(decoder.GetReadCount())
	if ctx.Err() != nil {
		return nil
	}
	job.updateSnapshot(snapshot)
	if limiter != nil && limiter.exceeded {
		return errors.Errorf("rdb remote fetch exceeds max size %s", bytesize.Int64(m.maxUpload).HumanString())
	}
	if err != nil {
		return errors.Trace(err)
	}
	return nil
}

// rdbAnalysisLimitReader caps a streamed payload. It only reports exceeded when
// a byte past the limit actually arrives, so a payload of exactly the limit is
// still accepted.
type rdbAnalysisLimitReader struct {
	r         io.Reader
	remaining int64
	exceeded  bool
}

func (l *rdbAnalysisLimitReader) Read(p []byte) (int, error) {
	if l.remaining <= 0 {
		var probe [1]byte
		n, err := l.r.Read(probe[:])
		if n > 0 {
			l.exceeded = true
			return 0, io.ErrUnexpectedEOF
		}
		return 0, err
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.r.Read(p)
	l.remaining -= int64(n)
	return n, err
}

type rdbAnalysisSnapshot struct {
	truncated   bool
	prefixBytes int
	flameNodes  int
	flameBytes  int
	options     RDBAnalysisOptions
	regex       *regexp.Regexp
	bytesRead   int64
	objectsRead int64
	totalSize   int64
	dbSet       map[int]bool
	typeStats   map[string]*RDBAnalysisSummary
	dbStats     map[int]*RDBAnalysisSummary
	prefixStats map[string]*RDBAnalysisSummary
	topBigKeys  *rdbAnalysisTopKeys
	topHotKeys  *rdbAnalysisTopKeys
	seq         int64
	flameRoot   *rdbAnalysisFlameBuilder
}

func newRDBAnalysisSnapshot(options RDBAnalysisOptions) (*rdbAnalysisSnapshot, error) {
	var reg *regexp.Regexp
	var err error
	if options.Regex != "" {
		reg, err = regexp.Compile(options.Regex)
		if err != nil {
			return nil, errors.Errorf("illegal regex expression: %s", options.Regex)
		}
	}
	return &rdbAnalysisSnapshot{
		options:     options,
		regex:       reg,
		dbSet:       make(map[int]bool),
		typeStats:   make(map[string]*RDBAnalysisSummary),
		dbStats:     make(map[int]*RDBAnalysisSummary),
		prefixStats: make(map[string]*RDBAnalysisSummary),
		topBigKeys:  newRDBAnalysisTopKeys(options.TopN, true),
		topHotKeys:  newRDBAnalysisTopKeys(options.TopN, false),
		flameRoot:   newRDBAnalysisFlameBuilder("root"),
	}, nil
}

func (s *rdbAnalysisSnapshot) accept(object rdbmodel.RedisObject, now time.Time) bool {
	if s.regex != nil && !s.regex.MatchString(object.GetKey()) {
		return false
	}
	if !s.options.IncludeExpired {
		if expiration := object.GetExpiration(); expiration != nil && !expiration.After(now) {
			return false
		}
	}
	return true
}

func (s *rdbAnalysisSnapshot) add(object rdbmodel.RedisObject, bytesRead int64) {
	size := int64(object.GetSize())
	db := object.GetDBIndex()
	typ := object.GetType()
	s.bytesRead = bytesRead
	s.objectsRead++
	s.totalSize += size
	s.dbSet[db] = true

	typeStat := s.typeStats[typ]
	if typeStat == nil {
		typeStat = &RDBAnalysisSummary{Name: typ}
		s.typeStats[typ] = typeStat
	}
	typeStat.Size += size
	typeStat.KeyCount++

	dbStat := s.dbStats[db]
	if dbStat == nil {
		dbStat = &RDBAnalysisSummary{Name: fmt.Sprintf("db%d", db), DB: db}
		s.dbStats[db] = dbStat
	}
	dbStat.Size += size
	dbStat.KeyCount++

	s.seq++
	entry := newRDBAnalysisKeyEntry(object)
	longKey := len(entry.Key) > rdbAnalysisMaxKeyBytes
	if longKey {
		entry.Key = entry.Key[:rdbAnalysisMaxKeyBytes-len("…")] + "…"
		s.truncated = true
	}
	s.topBigKeys.add(entry, s.seq)
	if evict, ok := object.(rdbmodel.EvictionInfo); ok {
		if freq := evict.GetFreq(); freq >= 0 {
			entry.Frequency = freq
			s.topHotKeys.add(entry, s.seq)
		}
	}

	// 超长键不参与按名称分组，避免显示截断后误合并两个不同的键。
	if longKey {
		s.flameRoot.value += size
		s.flameRoot.otherSize += size
		return
	}
	for _, prefix := range analysisPrefixes(db, entry.Key, s.options.PrefixSeparators, s.options.MaxDepth) {
		stat := s.prefixStats[prefix]
		if stat == nil {
			if len(s.prefixStats) >= rdbAnalysisMaxPrefixes || s.prefixBytes+len(prefix) > rdbAnalysisMaxPrefixBytes {
				s.truncated = true
				break
			}
			s.prefixBytes += len(prefix)
			stat = &RDBAnalysisSummary{Name: prefix, DB: db}
			s.prefixStats[prefix] = stat
		}
		stat.Size += size
		stat.KeyCount++
	}
	s.addFlame(db, entry.Key, size)
}

func (s *rdbAnalysisSnapshot) typeSummary() []RDBAnalysisSummary {
	list := make([]RDBAnalysisSummary, 0, len(s.typeStats))
	for _, stat := range s.typeStats {
		list = append(list, exportRDBAnalysisSummary(stat))
	}
	slices.SortStableFunc(list, func(a, b RDBAnalysisSummary) int {
		if a.Size == b.Size {
			return cmp.Compare(a.Name, b.Name)
		}
		return cmp.Compare(b.Size, a.Size)
	})
	return list
}

func (s *rdbAnalysisSnapshot) dbSummary() []RDBAnalysisSummary {
	list := make([]RDBAnalysisSummary, 0, len(s.dbStats))
	for _, stat := range s.dbStats {
		list = append(list, exportRDBAnalysisSummary(stat))
	}
	slices.SortStableFunc(list, func(a, b RDBAnalysisSummary) int {
		return cmp.Compare(a.DB, b.DB)
	})
	return list
}

func (s *rdbAnalysisSnapshot) prefixSummary() []RDBAnalysisSummary {
	list := make([]RDBAnalysisSummary, 0, len(s.prefixStats))
	for _, stat := range s.prefixStats {
		list = append(list, *stat)
	}
	slices.SortStableFunc(list, func(a, b RDBAnalysisSummary) int {
		if a.Size == b.Size {
			return cmp.Compare(a.Name, b.Name)
		}
		return cmp.Compare(b.Size, a.Size)
	})
	if len(list) > s.options.TopN {
		list = slices.Clone(list[:s.options.TopN])
	}
	for i := range list {
		list[i] = exportRDBAnalysisSummary(&list[i])
	}
	return list
}

// exportRDBAnalysisSummary copies a live aggregate and renders its human size,
// keeping HumanString out of the per-key ingest loop.
func exportRDBAnalysisSummary(stat *RDBAnalysisSummary) RDBAnalysisSummary {
	out := *stat
	out.SizeReadable = bytesize.Int64(out.Size).HumanString()
	return out
}

func newRDBAnalysisKeyEntry(object rdbmodel.RedisObject) RDBAnalysisKeyEntry {
	return RDBAnalysisKeyEntry{
		DB:           object.GetDBIndex(),
		Key:          object.GetKey(),
		Type:         object.GetType(),
		Size:         int64(object.GetSize()),
		ElementCount: object.GetElemCount(),
		Encoding:     object.GetEncoding(),
	}
}

// rdbAnalysisTopKey is a key-entry candidate plus the monotonically increasing
// input-arrival sequence number used to break ties between records that compare
// equal on the primary metric and key name (for example the same key name in
// two different databases).
type rdbAnalysisTopKey struct {
	entry RDBAnalysisKeyEntry
	seq   int64
}

// rdbAnalysisTopKeys keeps the best limit candidates in a min-heap whose root
// is the worst retained candidate. bySize selects Size as the primary metric
// (top big keys); otherwise Frequency is used (top hot keys).
type rdbAnalysisTopKeys struct {
	bySize bool
	limit  int
	items  []rdbAnalysisTopKey
}

func newRDBAnalysisTopKeys(limit int, bySize bool) *rdbAnalysisTopKeys {
	return &rdbAnalysisTopKeys{bySize: bySize, limit: limit}
}

func (h *rdbAnalysisTopKeys) metric(rec rdbAnalysisTopKey) int64 {
	if h.bySize {
		return rec.entry.Size
	}
	return rec.entry.Frequency
}

// rankCompare orders candidates exactly like the previous stable full sort:
// larger metric first, then smaller key, then earlier arrival (smaller seq).
func (h *rdbAnalysisTopKeys) rankCompare(a, b rdbAnalysisTopKey) int {
	if av, bv := h.metric(a), h.metric(b); av != bv {
		return cmp.Compare(bv, av)
	}
	if c := cmp.Compare(a.entry.Key, b.entry.Key); c != 0 {
		return c
	}
	return cmp.Compare(a.seq, b.seq)
}

func (h *rdbAnalysisTopKeys) add(entry RDBAnalysisKeyEntry, seq int64) {
	if h.limit <= 0 {
		return
	}
	rec := rdbAnalysisTopKey{entry: entry, seq: seq}
	if len(h.items) < h.limit {
		heap.Push(h, rec)
		return
	}
	if h.rankCompare(rec, h.items[0]) < 0 {
		h.items[0] = rec
		heap.Fix(h, 0)
	}
}

// export returns the retained candidates in final order (best first) and
// renders their human-readable sizes. The heap itself is left untouched.
func (h *rdbAnalysisTopKeys) export() []RDBAnalysisKeyEntry {
	if len(h.items) == 0 {
		return nil
	}
	tmp := &rdbAnalysisTopKeys{
		bySize: h.bySize,
		limit:  h.limit,
		items:  append([]rdbAnalysisTopKey(nil), h.items...),
	}
	out := make([]RDBAnalysisKeyEntry, len(tmp.items))
	for i := len(out) - 1; i >= 0; i-- {
		out[i] = heap.Pop(tmp).(rdbAnalysisTopKey).entry
	}
	for i := range out {
		out[i].SizeReadable = bytesize.Int64(out[i].Size).HumanString()
	}
	return out
}

func (h *rdbAnalysisTopKeys) Len() int {
	return len(h.items)
}

// Less reports whether heap[i] ranks after heap[j], so the heap root is the
// candidate that would be evicted first.
func (h *rdbAnalysisTopKeys) Less(i, j int) bool {
	return h.rankCompare(h.items[i], h.items[j]) > 0
}

func (h *rdbAnalysisTopKeys) Swap(i, j int) {
	h.items[i], h.items[j] = h.items[j], h.items[i]
}

func (h *rdbAnalysisTopKeys) Push(x any) {
	h.items = append(h.items, x.(rdbAnalysisTopKey))
}

func (h *rdbAnalysisTopKeys) Pop() any {
	n := len(h.items)
	rec := h.items[n-1]
	h.items = h.items[:n-1]
	return rec
}

func analysisPrefixes(db int, key string, separators []string, maxDepth int) []string {
	parts := splitAnalysisKey(key, separators)
	if len(parts) <= 1 {
		return nil
	}
	limit := len(parts) - 1
	maxDepth = maxRDBAnalysisDepth(maxDepth)
	if limit > maxDepth {
		limit = maxDepth
	}
	prefixes := make([]string, 0, limit)
	sep := primaryRDBAnalysisSeparator(separators)
	for depth := 1; depth <= limit; depth++ {
		prefixes = append(prefixes, fmt.Sprintf("db%d:%s%s*", db, strings.Join(parts[:depth], sep), sep))
	}
	return prefixes
}

func splitAnalysisKey(key string, separators []string) []string {
	sep := primaryRDBAnalysisSeparator(separators)
	normalized := key
	for i := 1; i < len(separators); i++ {
		if separators[i] != "" {
			normalized = strings.ReplaceAll(normalized, separators[i], sep)
		}
	}
	return strings.SplitN(normalized, sep, rdbAnalysisMaxDepth+1)
}

type rdbAnalysisFlameBuilder struct {
	otherSize int64
	name      string
	value     int64
	children  map[string]*rdbAnalysisFlameBuilder
}

func newRDBAnalysisFlameBuilder(name string) *rdbAnalysisFlameBuilder {
	return &rdbAnalysisFlameBuilder{name: name, children: make(map[string]*rdbAnalysisFlameBuilder)}
}

func (s *rdbAnalysisSnapshot) addFlame(db int, key string, size int64) {
	n := s.flameRoot
	separators, maxDepth := s.options.PrefixSeparators, s.options.MaxDepth
	parts := append([]string{fmt.Sprintf("db%d", db)}, splitAnalysisKey(key, separators)...)
	maxDepth = maxRDBAnalysisDepth(maxDepth)
	limit := maxDepth + 1
	if limit > len(parts) {
		limit = len(parts)
	}
	node := n
	node.value += size
	for _, part := range parts[:limit] {
		child := node.children[part]
		if child == nil {
			// 达到预算后仍更新已有路径，未保留的分支只累计字节数。
			if s.flameNodes+1 >= rdbAnalysisMaxFlameNodes || s.flameBytes+len(part) > rdbAnalysisMaxFlameBytes {
				node.otherSize += size
				s.truncated = true
				break
			}
			s.flameNodes++
			s.flameBytes += len(part)
			part = strings.Clone(part)
			child = newRDBAnalysisFlameBuilder(part)
			node.children[part] = child
		}
		child.value += size
		node = child
	}
}

func (n *rdbAnalysisFlameBuilder) export() *RDBAnalysisFlameNode {
	if n == nil {
		return nil
	}
	out := &RDBAnalysisFlameNode{Name: n.name, Value: n.value, OtherSize: n.otherSize}
	names := make([]string, 0, len(n.children))
	for name := range n.children {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		out.Children = append(out.Children, n.children[name].export())
	}
	return out
}

func cloneRDBAnalysisFlameNode(n *RDBAnalysisFlameNode) *RDBAnalysisFlameNode {
	if n == nil {
		return nil
	}
	x := &RDBAnalysisFlameNode{Name: n.Name, Value: n.Value, OtherSize: n.OtherSize}
	for _, child := range n.Children {
		x.Children = append(x.Children, cloneRDBAnalysisFlameNode(child))
	}
	return x
}

func parseRDBAnalysisBool(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes", "y", "on":
		return true
	default:
		return false
	}
}

func parseRDBAnalysisInt(s string) int {
	text := strings.TrimSpace(s)
	if text == "" {
		return 0
	}
	n, err := strconv.Atoi(text)
	if err != nil {
		log.WarnErrorf(err, "parse rdb analysis integer %q failed", text)
		return 0
	}
	return n
}

func splitRDBAnalysisSeparators(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func normalizeRDBAnalysisSeparators(separators []string) []string {
	out := make([]string, 0, len(separators))
	for _, sep := range separators {
		if sep = strings.TrimSpace(sep); sep != "" {
			out = append(out, sep)
		}
	}
	if len(out) == 0 {
		return []string{":"}
	}
	return out
}

func primaryRDBAnalysisSeparator(separators []string) string {
	if len(separators) == 0 || separators[0] == "" {
		return ":"
	}
	return separators[0]
}

func maxRDBAnalysisDepth(maxDepth int) int {
	if maxDepth <= 0 {
		return rdbAnalysisDefaultMaxDepth
	}
	return int(math.Min(float64(maxDepth), rdbAnalysisMaxDepth))
}
