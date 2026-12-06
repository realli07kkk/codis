// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	stdcontext "context"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/CodisLabs/codis/pkg/utils/bytesize"
	"github.com/CodisLabs/codis/pkg/utils/errors"
	"github.com/CodisLabs/codis/pkg/utils/log"
)

const (
	rdbAnalysisRemoteFetchPath            = "/codis/rdb/latest"
	rdbAnalysisRemoteFetchAuthHeader      = "X-Codis-RDB-Auth"
	rdbAnalysisRemoteFetchDefaultFilename = "dump.rdb"
)

// rdbAnalysisRemoteFetchFile is an open, validated remote RDB stream. It is
// consumed directly by the parse job; nothing is written to disk.
type rdbAnalysisRemoteFetchFile struct {
	source string
	size   int64
	body   io.ReadCloser
}

// rdbAnalysisRemoteFetchBody keeps the fetch concurrency slot until the parse
// job (or an error path) closes the response body.
type rdbAnalysisRemoteFetchBody struct {
	io.ReadCloser
	release func()
}

func (b *rdbAnalysisRemoteFetchBody) Close() error {
	err := b.ReadCloser.Close()
	if b.release != nil {
		release := b.release
		b.release = nil
		release()
	}
	return err
}

type rdbAnalysisRemoteFetchTarget struct {
	serverAddr string
}

// verifyRDBAnalysisRemoteFetchServer resolves the server against the published
// topology snapshot, lock-free: an RDB analysis request must not queue behind a
// slow topology write.
func (s *Topom) verifyRDBAnalysisRemoteFetchServer(addr string) (rdbAnalysisRemoteFetchTarget, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return rdbAnalysisRemoteFetchTarget{}, errors.New("missing rdb analysis remote fetch server_addr")
	}
	if strings.Contains(addr, "://") || strings.ContainsAny(addr, "/?#") {
		return rdbAnalysisRemoteFetchTarget{}, errors.Errorf("invalid rdb analysis remote fetch server_addr = %s", addr)
	}

	snap, err := s.readTopoSnapshot()
	if err != nil {
		return rdbAnalysisRemoteFetchTarget{}, err
	}
	ctx := snap.newContext()
	if _, _, err := ctx.getGroupByServer(addr); err != nil {
		return rdbAnalysisRemoteFetchTarget{}, errors.Errorf("rdb analysis remote fetch server %s is not in current product", addr)
	}
	return rdbAnalysisRemoteFetchTarget{serverAddr: addr}, nil
}

func (s *Topom) startRDBAnalysisRemoteFetch(ctx stdcontext.Context, serverAddr string, options RDBAnalysisOptions) (*RDBAnalysisJob, error) {
	if s == nil || s.rdbAnalysis == nil {
		return nil, errors.New("rdb analysis is not initialized")
	}
	target, err := s.verifyRDBAnalysisRemoteFetchServer(serverAddr)
	if err != nil {
		return nil, err
	}
	log.Warnf("rdb analysis remote fetch product=[%s] server-[%s] accepted", s.Config().ProductName, target.serverAddr)
	return s.rdbAnalysis.startRemoteFetch(ctx, target, options)
}

func (m *RDBAnalysisManager) acquireRemoteFetch() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.remoteFetchActive >= m.remoteFetchMaxConcurrent {
		return errors.Errorf("too many running rdb analysis remote fetches")
	}
	m.remoteFetchActive++
	return nil
}

func (m *RDBAnalysisManager) releaseRemoteFetch() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.remoteFetchActive > 0 {
		m.remoteFetchActive--
	}
}

func (m *RDBAnalysisManager) fetchRemoteRDB(ctx stdcontext.Context, target rdbAnalysisRemoteFetchTarget) (*rdbAnalysisRemoteFetchFile, error) {
	serverAddr := target.serverAddr
	start := time.Now()
	if m.remoteFetchAuth == "" {
		err := errors.New("missing rdb_analysis_remote_fetch_auth")
		log.Warnf("rdb analysis remote fetch server-[%s] reject err=%s", serverAddr, err)
		return nil, err
	}
	if err := m.acquireRemoteFetch(); err != nil {
		log.Warnf("rdb analysis remote fetch server-[%s] reject err=%s", serverAddr, err)
		return nil, err
	}
	// The concurrency slot is normally transferred to the returned body and
	// released when the parse job closes it; every error path releases here.
	slotHandedOff := false
	defer func() {
		if !slotHandedOff {
			m.releaseRemoteFetch()
		}
	}()
	log.Warnf("rdb analysis remote fetch server-[%s] start", serverAddr)

	u := &url.URL{
		Scheme: "http",
		Host:   serverAddr,
		Path:   rdbAnalysisRemoteFetchPath,
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		err = errors.Trace(err)
		log.Warnf("rdb analysis remote fetch server-[%s] create request failed in %v err=%s", serverAddr, time.Since(start), err)
		return nil, err
	}
	req.Header.Set(rdbAnalysisRemoteFetchAuthHeader, m.remoteFetchAuth)

	rsp, err := m.newRemoteFetchHTTPClient().Do(req)
	if err != nil {
		err = errors.Trace(err)
		log.Warnf("rdb analysis remote fetch server-[%s] http failed in %v err=%s", serverAddr, time.Since(start), err)
		return nil, err
	}
	handedOff := false
	defer func() {
		if !handedOff {
			_ = rsp.Body.Close()
		}
	}()

	if rsp.StatusCode != http.StatusOK {
		err := errors.Errorf("redis rdb export returned %d %s", rsp.StatusCode, http.StatusText(rsp.StatusCode))
		log.Warnf("rdb analysis remote fetch server-[%s] status=%d content_length=%d failed in %v err=%s",
			serverAddr, rsp.StatusCode, rsp.ContentLength, time.Since(start), err)
		return nil, err
	}
	if rsp.ContentLength > m.maxUpload {
		err := errors.Errorf("rdb remote fetch exceeds max size %s", bytesize.Int64(m.maxUpload).HumanString())
		log.Warnf("rdb analysis remote fetch server-[%s] content_length=%d max_size=%d failed in %v err=%s",
			serverAddr, rsp.ContentLength, m.maxUpload, time.Since(start), err)
		return nil, err
	}

	source := "remote-http:" + serverAddr + "/" + rdbAnalysisRemoteFetchFilename(rsp.Header.Get("Content-Disposition"))
	log.Warnf("rdb analysis remote fetch server-[%s] streaming content_length=%d source=%s in %v",
		serverAddr, rsp.ContentLength, source, time.Since(start))
	handedOff = true
	slotHandedOff = true
	return &rdbAnalysisRemoteFetchFile{
		source: source,
		size:   rsp.ContentLength,
		body: &rdbAnalysisRemoteFetchBody{
			ReadCloser: rsp.Body,
			release:    m.releaseRemoteFetch,
		},
	}, nil
}

func (m *RDBAnalysisManager) startRemoteFetch(ctx stdcontext.Context, target rdbAnalysisRemoteFetchTarget, options RDBAnalysisOptions) (*RDBAnalysisJob, error) {
	// The body is consumed by the background parse job after this handler
	// returns, so strip the request cancellation while keeping its values.
	fetchCtx := stdcontext.WithoutCancel(ctx)
	file, err := m.fetchRemoteRDB(fetchCtx, target)
	if err != nil {
		return nil, err
	}
	size := file.size
	if size < 0 {
		size = 0
	}
	job, err := m.startStreamingJob(file.source, file.body, size, m.maxUpload, options)
	if err != nil {
		_ = file.body.Close()
		log.Warnf("rdb analysis remote fetch server-[%s] create job failed source=%s size=%d err=%s",
			target.serverAddr, file.source, file.size, err)
		return nil, err
	}
	log.Warnf("rdb analysis remote fetch server-[%s] create job-[%s] source=%s size=%d",
		target.serverAddr, job.ID, file.source, file.size)
	return job, nil
}

func rdbAnalysisRemoteFetchFilename(disposition string) string {
	if disposition != "" {
		if _, params, err := mime.ParseMediaType(disposition); err == nil {
			if name := strings.TrimSpace(filepath.Base(params["filename"])); name != "" && name != "." && name != string(filepath.Separator) {
				return name
			}
		}
	}
	return rdbAnalysisRemoteFetchDefaultFilename
}
