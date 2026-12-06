// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"bytes"
	stdcontext "context"
	"encoding/base64"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"github.com/CodisLabs/codis/pkg/utils/assert"
)

type rdbAnalysisMultipartPart struct {
	field    string
	filename string
	data     []byte
}

// buildRDBAnalysisMultipart encodes parts in exactly the given order so the
// tests can exercise both the new options-first order and the legacy
// file-first form.
func buildRDBAnalysisMultipart(t *testing.T, parts []rdbAnalysisMultipartPart) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, part := range parts {
		var (
			dst io.Writer
			err error
		)
		if part.filename != "" {
			dst, err = w.CreateFormFile(part.field, part.filename)
		} else {
			dst, err = w.CreateFormField(part.field)
		}
		assert.MustNoError(t, err)
		_, err = dst.Write(part.data)
		assert.MustNoError(t, err)
	}
	assert.MustNoError(t, w.Close())
	return buf.Bytes(), w.FormDataContentType()
}

func serveRDBAnalysisUpload(t *testing.T, h http.Handler, xauth string, body []byte, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/topom/rdb-analysis/upload/"+xauth, bytes.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func rdbAnalysisFixtureBytes(t *testing.T) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(rdbAnalysisFixtureBase64)
	assert.MustNoError(t, err)
	return data
}

func countDirEntries(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return 0
	}
	assert.MustNoError(t, err)
	return len(entries)
}

// TestRDBAnalysisUploadOptionsBeforeFileStreamsWithoutDisk pins D1b: when the
// options part precedes the file part the handler feeds the multipart body
// straight into the decoder and writes nothing under uploads/.
func TestRDBAnalysisUploadOptionsBeforeFileStreamsWithoutDisk(t *testing.T) {
	topom := openTopom(t)
	defer topom.Close()
	workspace := t.TempDir()
	topom.rdbAnalysis.workspace = workspace
	h := newApiServer(topom)

	body, contentType := buildRDBAnalysisMultipart(t, []rdbAnalysisMultipartPart{
		{field: "options", data: []byte(`{"top_n":5}`)},
		{field: "file", filename: "stream.rdb", data: rdbAnalysisFixtureBytes(t)},
	})
	rec := serveRDBAnalysisUpload(t, h, topom.XAuth(), body, contentType)
	requireTopomAPIStatus(t, rec, http.StatusOK)
	var resp RDBAnalysisStartResponse
	decodeTopomAPIResponse(t, rec, &resp)
	assert.Must(t, resp.ID != "")

	done := waitRDBAnalysisJob(t, func() (*RDBAnalysisJob, error) {
		return topom.rdbAnalysis.Get(resp.ID)
	})
	assert.Must(t, done.Status == RDBAnalysisStatusDone)
	assert.Must(t, done.ObjectsRead == 2)
	assert.Must(t, done.Source == "upload:stream.rdb")
	assert.Must(t, countDirEntries(t, filepath.Join(workspace, "uploads")) == 0)
	assert.MustNoError(t, topom.rdbAnalysis.Remove(resp.ID))
}

// TestRDBAnalysisUploadLegacyFileBeforeOptionsWritesOneTempFile pins the
// compatibility path: a file-first client still parses correctly and costs at
// most one controlled uploads/ file (no ParseMultipartForm temp file).
func TestRDBAnalysisUploadLegacyFileBeforeOptionsWritesOneTempFile(t *testing.T) {
	topom := openTopom(t)
	defer topom.Close()
	workspace := t.TempDir()
	topom.rdbAnalysis.workspace = workspace
	h := newApiServer(topom)
	uploads := filepath.Join(workspace, "uploads")

	body, contentType := buildRDBAnalysisMultipart(t, []rdbAnalysisMultipartPart{
		{field: "file", filename: "legacy.rdb", data: rdbAnalysisFixtureBytes(t)},
		{field: "options", data: []byte(`{"top_n":5}`)},
	})
	rec := serveRDBAnalysisUpload(t, h, topom.XAuth(), body, contentType)
	requireTopomAPIStatus(t, rec, http.StatusOK)
	var resp RDBAnalysisStartResponse
	decodeTopomAPIResponse(t, rec, &resp)
	assert.Must(t, resp.ID != "")

	assert.Must(t, countDirEntries(t, uploads) == 1)
	done := waitRDBAnalysisJob(t, func() (*RDBAnalysisJob, error) {
		return topom.rdbAnalysis.Get(resp.ID)
	})
	assert.Must(t, done.Status == RDBAnalysisStatusDone)
	assert.Must(t, done.ObjectsRead == 2)
	assert.Must(t, done.Source == "upload:legacy.rdb")
	assert.Must(t, countDirEntries(t, uploads) == 1)

	assert.MustNoError(t, topom.rdbAnalysis.Remove(resp.ID))
	assert.Must(t, countDirEntries(t, uploads) == 0)
}

func TestRDBAnalysisUploadRejectsOversizedUpload(t *testing.T) {
	topom := openTopom(t)
	defer topom.Close()
	workspace := t.TempDir()
	topom.rdbAnalysis.workspace = workspace
	topom.rdbAnalysis.maxUpload = 3
	h := newApiServer(topom)

	body, contentType := buildRDBAnalysisMultipart(t, []rdbAnalysisMultipartPart{
		{field: "options", data: []byte(`{"top_n":5}`)},
		{field: "file", filename: "too-large.rdb", data: []byte("1234")},
	})
	rec := serveRDBAnalysisUpload(t, h, topom.XAuth(), body, contentType)
	requireTopomAPIStatus(t, rec, 800)
	assert.Must(t, countDirEntries(t, filepath.Join(workspace, "uploads")) == 0)
}

func TestRDBAnalysisUploadRejectsInvalidXAuth(t *testing.T) {
	topom := openTopom(t)
	defer topom.Close()
	workspace := t.TempDir()
	topom.rdbAnalysis.workspace = workspace
	h := newApiServer(topom)

	body, contentType := buildRDBAnalysisMultipart(t, []rdbAnalysisMultipartPart{
		{field: "options", data: []byte(`{"top_n":5}`)},
		{field: "file", filename: "auth.rdb", data: rdbAnalysisFixtureBytes(t)},
	})
	rec := serveRDBAnalysisUpload(t, h, "not-the-xauth", body, contentType)
	requireTopomAPIStatus(t, rec, 800)
	requireTopomAPIContains(t, rec.Body.String(), "invalid xauth")
	assert.Must(t, countDirEntries(t, filepath.Join(workspace, "uploads")) == 0)
}

// TestRDBAnalysisRemoteFetchMatchesWorkspaceAnalysis pins invariant (d): the
// streamed remote path produces byte-for-byte the same analysis as the
// disk-backed workspace path for the same RDB.
func TestRDBAnalysisRemoteFetchMatchesWorkspaceAnalysis(t *testing.T) {
	manager := newRemoteFetchTestManager(t)
	defer manager.Close()
	writeRDBAnalysisFixture(t, manager.workspace, "disk.rdb")

	options := RDBAnalysisOptions{
		TopN:             5,
		PrefixSeparators: []string{":"},
		MaxDepth:         rdbAnalysisDefaultMaxDepth,
	}
	wsJob, err := manager.StartWorkspace("disk.rdb", options)
	assert.MustNoError(t, err)
	wsDone := waitRDBAnalysisJob(t, func() (*RDBAnalysisJob, error) {
		return manager.Get(wsJob.ID)
	})
	assert.Must(t, wsDone.Status == RDBAnalysisStatusDone)

	data := rdbAnalysisFixtureBytes(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="disk.rdb"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Write(data)
	}))
	defer server.Close()

	rfJob, err := manager.startRemoteFetch(stdcontext.Background(), remoteFetchTarget(server), options)
	assert.MustNoError(t, err)
	rfDone := waitRDBAnalysisJob(t, func() (*RDBAnalysisJob, error) {
		return manager.Get(rfJob.ID)
	})
	assert.Must(t, rfDone.Status == RDBAnalysisStatusDone)

	assert.Must(t, rfDone.ObjectsRead == wsDone.ObjectsRead)
	assert.Must(t, rfDone.DBCount == wsDone.DBCount)
	assert.Must(t, rfDone.TotalSize == wsDone.TotalSize)
	assert.Must(t, rfDone.FileSize == wsDone.FileSize)
	assert.Must(t, reflect.DeepEqual(rfDone.TypeSummary, wsDone.TypeSummary))
	assert.Must(t, reflect.DeepEqual(rfDone.DBSummary, wsDone.DBSummary))
	assert.Must(t, reflect.DeepEqual(rfDone.TopBigKeys, wsDone.TopBigKeys))
	assert.Must(t, reflect.DeepEqual(rfDone.TopHotKeys, wsDone.TopHotKeys))
	assert.Must(t, reflect.DeepEqual(rfDone.PrefixSummary, wsDone.PrefixSummary))
	assert.Must(t, reflect.DeepEqual(rfDone.FlameGraph, wsDone.FlameGraph))
	assert.Must(t, remoteFetchTempFileCount(t, manager) == 0)
}
