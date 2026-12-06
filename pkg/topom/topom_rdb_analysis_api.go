// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"encoding/json"
	"io"
	"net/http"
	"os"

	"github.com/CodisLabs/codis/pkg/utils/errors"
	"github.com/CodisLabs/codis/pkg/utils/rpc"
)

type RDBAnalysisStartRequest struct {
	Path    string             `json:"path"`
	Options RDBAnalysisOptions `json:"options"`
}

type RDBAnalysisStartResponse struct {
	ID string `json:"id"`
}

type RDBAnalysisRemoteFetchRequest struct {
	ServerAddr string             `json:"server_addr"`
	Options    RDBAnalysisOptions `json:"options"`
}

func (s *apiServer) rdbAnalysisManager() (*RDBAnalysisManager, error) {
	if s.topom == nil || s.topom.rdbAnalysis == nil {
		return nil, errors.New("rdb analysis is not initialized")
	}
	return s.topom.rdbAnalysis, nil
}

func (s *apiServer) RDBAnalysisUpload(w http.ResponseWriter, req *http.Request) {
	if err := s.verifyXAuth(req); err != nil {
		s.writeError(w, err)
		return
	}
	manager, err := s.rdbAnalysisManager()
	if err != nil {
		s.writeError(w, err)
		return
	}
	req.Body = http.MaxBytesReader(w, req.Body, manager.MaxUploadSize()+1)
	reader, err := req.MultipartReader()
	if err != nil {
		s.writeError(w, errors.Trace(err))
		return
	}

	// FormValue used to merge URL query values with the multipart body, with
	// the body taking precedence on the first occurrence. Reproduce that here
	// so field-based legacy clients keep working.
	values := make(map[string]string)
	for name, list := range req.URL.Query() {
		if len(list) > 0 {
			values[name] = list[0]
		}
	}
	bodyFields := make(map[string]bool)

	var (
		gotFile   bool
		spillPath string
		spillName string
		spillSize int64
	)
	discardSpill := func() {
		if spillPath != "" {
			_ = os.Remove(spillPath)
			spillPath = ""
		}
	}
	defer discardSpill()

	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			s.writeError(w, errors.Trace(err))
			return
		}
		field := part.FormName()
		if field != "file" || part.FileName() == "" {
			text, err := io.ReadAll(part)
			part.Close()
			if err != nil {
				s.writeError(w, errors.Trace(err))
				return
			}
			if !bodyFields[field] {
				bodyFields[field] = true
				values[field] = string(text)
			}
			continue
		}
		if gotFile {
			part.Close()
			continue
		}
		gotFile = true
		name := rdbAnalysisUploadName(part.FileName())
		if !hasRDBAnalysisOptionValues(values) {
			// Legacy order (file before options): the options are still
			// unknown, so park the payload in exactly one controlled file
			// under uploads/ and parse it once options arrive.
			path, spilledName, size, spillErr := manager.spillUpload(name, part)
			part.Close()
			if spillErr != nil {
				s.writeError(w, spillErr)
				return
			}
			spillPath, spillName, spillSize = path, spilledName, size
			continue
		}

		// Options arrived before the file: stream the multipart part straight
		// into the decoder with zero disk writes.
		options, optErr := parseRDBAnalysisOptionsFromValues(values)
		if optErr != nil {
			part.Close()
			s.writeError(w, optErr)
			return
		}
		job, err := manager.startUploadStream(name, part, options)
		part.Close()
		if err != nil {
			s.writeError(w, err)
			return
		}
		s.writeJSON(w, &RDBAnalysisStartResponse{ID: job.ID})
		return
	}

	if !gotFile {
		s.writeError(w, errors.Trace(http.ErrMissingFile))
		return
	}

	options, err := parseRDBAnalysisOptionsFromValues(values)
	if err != nil {
		s.writeError(w, err)
		return
	}
	path, name, size := spillPath, spillName, spillSize
	spillPath = "" // ownership moves to the job
	job, err := manager.startJob("upload:"+name, path, size, true, options)
	if err != nil {
		s.writeError(w, err)
		return
	}
	s.writeJSON(w, &RDBAnalysisStartResponse{ID: job.ID})
}

func (s *apiServer) RDBAnalysisStart(w http.ResponseWriter, req *http.Request) {
	if err := s.verifyXAuth(req); err != nil {
		s.writeError(w, err)
		return
	}
	manager, err := s.rdbAnalysisManager()
	if err != nil {
		s.writeError(w, err)
		return
	}
	var request RDBAnalysisStartRequest
	if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
		s.writeError(w, errors.Trace(err))
		return
	}
	job, err := manager.StartWorkspace(request.Path, request.Options)
	if err != nil {
		s.writeError(w, err)
		return
	}
	s.writeJSON(w, &RDBAnalysisStartResponse{ID: job.ID})
}

func (s *apiServer) RDBAnalysisRemoteFetch(w http.ResponseWriter, req *http.Request) {
	if err := s.verifyXAuth(req); err != nil {
		s.writeError(w, err)
		return
	}
	if _, err := s.rdbAnalysisManager(); err != nil {
		s.writeError(w, err)
		return
	}
	config := s.topom.Config()
	if !config.RDBAnalysisRemoteFetchEnabled {
		s.writeError(w, errors.New("rdb analysis remote fetch is disabled"))
		return
	}
	if config.RDBAnalysisRemoteFetchAuth == "" {
		s.writeError(w, errors.New("missing rdb_analysis_remote_fetch_auth"))
		return
	}

	var request RDBAnalysisRemoteFetchRequest
	if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
		s.writeError(w, errors.Trace(err))
		return
	}
	job, err := s.topom.startRDBAnalysisRemoteFetch(req.Context(), request.ServerAddr, request.Options)
	if err != nil {
		s.writeError(w, err)
		return
	}
	s.writeJSON(w, &RDBAnalysisStartResponse{ID: job.ID})
}

func (s *apiServer) RDBAnalysisGet(w http.ResponseWriter, req *http.Request) {
	if err := s.verifyXAuth(req); err != nil {
		s.writeError(w, err)
		return
	}
	manager, err := s.rdbAnalysisManager()
	if err != nil {
		s.writeError(w, err)
		return
	}
	job, err := manager.Get(req.PathValue("id"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	s.writeJSON(w, job)
}

func (s *apiServer) RDBAnalysisCancel(w http.ResponseWriter, req *http.Request) {
	if err := s.verifyXAuth(req); err != nil {
		s.writeError(w, err)
		return
	}
	manager, err := s.rdbAnalysisManager()
	if err != nil {
		s.writeError(w, err)
		return
	}
	if err := manager.Cancel(req.PathValue("id")); err != nil {
		s.writeError(w, err)
		return
	}
	s.writeJSON(w, "OK")
}

func (s *apiServer) RDBAnalysisRemove(w http.ResponseWriter, req *http.Request) {
	if err := s.verifyXAuth(req); err != nil {
		s.writeError(w, err)
		return
	}
	manager, err := s.rdbAnalysisManager()
	if err != nil {
		s.writeError(w, err)
		return
	}
	if err := manager.Remove(req.PathValue("id")); err != nil {
		s.writeError(w, err)
		return
	}
	s.writeJSON(w, "OK")
}

// rdbAnalysisOptionFields are the multipart fields that carry analysis
// options. When at least one has arrived before the file part, the upload can
// stream straight into the decoder.
var rdbAnalysisOptionFields = []string{
	"options", "top_n", "max_depth", "regex", "include_expired", "prefix_separators",
}

func hasRDBAnalysisOptionValues(values map[string]string) bool {
	for _, name := range rdbAnalysisOptionFields {
		if _, ok := values[name]; ok {
			return true
		}
	}
	return false
}

func parseRDBAnalysisOptionsFromValues(values map[string]string) (RDBAnalysisOptions, error) {
	var options RDBAnalysisOptions
	if text := values["options"]; text != "" {
		if err := json.Unmarshal([]byte(text), &options); err != nil {
			return options, errors.Trace(err)
		}
		return options, nil
	}
	options.TopN = parseRDBAnalysisInt(values["top_n"])
	options.MaxDepth = parseRDBAnalysisInt(values["max_depth"])
	options.Regex = values["regex"]
	options.IncludeExpired = parseRDBAnalysisBool(values["include_expired"])
	options.PrefixSeparators = splitRDBAnalysisSeparators(values["prefix_separators"])
	return options, nil
}

func (c *ApiClient) StartRDBAnalysis(path string, options RDBAnalysisOptions) (string, error) {
	url := c.encodeURL("/api/topom/rdb-analysis/start/%s", c.xauth)
	var resp RDBAnalysisStartResponse
	if err := rpc.ApiPutJson(url, &RDBAnalysisStartRequest{Path: path, Options: options}, &resp); err != nil {
		return "", err
	}
	return resp.ID, nil
}

func (c *ApiClient) StartRDBAnalysisRemoteFetch(serverAddr string, options RDBAnalysisOptions) (string, error) {
	url := c.encodeURL("/api/topom/rdb-analysis/remote-fetch/%s", c.xauth)
	var resp RDBAnalysisStartResponse
	if err := rpc.ApiPutJson(url, &RDBAnalysisRemoteFetchRequest{ServerAddr: serverAddr, Options: options}, &resp); err != nil {
		return "", err
	}
	return resp.ID, nil
}

func (c *ApiClient) GetRDBAnalysis(id string) (*RDBAnalysisJob, error) {
	url := c.encodeURL("/api/topom/rdb-analysis/%s/%s", c.xauth, id)
	job := &RDBAnalysisJob{}
	if err := rpc.ApiGetJson(url, job); err != nil {
		return nil, err
	}
	return job, nil
}

func (c *ApiClient) CancelRDBAnalysis(id string) error {
	url := c.encodeURL("/api/topom/rdb-analysis/cancel/%s/%s", c.xauth, id)
	return rpc.ApiPutJson(url, nil, nil)
}

func (c *ApiClient) RemoveRDBAnalysis(id string) error {
	url := c.encodeURL("/api/topom/rdb-analysis/remove/%s/%s", c.xauth, id)
	return rpc.ApiPutJson(url, nil, nil)
}
