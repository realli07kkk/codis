// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// assetCache is the read-only, in-memory snapshot of the assets directory that
// codis-fe serves from.
//
// The cache is built once at startup by loadAssets and is never written again,
// so serving a request performs no disk I/O at all. Before O1 every request
// opened its asset path first, which made /list and ?forward= API requests pay
// a failing os.Open() syscall (and directory walk) before they reached their
// route; the same lookup is now an in-memory map read.
//
// files maps a cleaned URL path ("/index.html") to its entry. dirs holds every
// directory path, cleaned and without the trailing slash ("/" for the root).
type assetCache struct {
	files map[string]*assetEntry
	dirs  map[string]struct{}
}

// assetEntry is one immutable asset. gzipBody is the pre-compressed variant,
// nil when the file does not benefit from compression; gzipETag tags that
// distinct representation so conditional requests stay correct per encoding.
type assetEntry struct {
	modTime  time.Time
	etag     string
	body     []byte
	gzipBody []byte
	gzipETag string
}

// maxPrecompressSize bounds the extra memory the gzip variants may take. It is
// well above the largest real frontend asset (index.html and the app *.js) and
// keeps huge source maps / type declarations from being stored twice.
const maxPrecompressSize = 2 << 20 // 2 MiB

// compressibleExt lists the extensions worth pre-compressing, mirroring what a
// gzip middleware would compress on the fly.
var compressibleExt = map[string]bool{
	".css": true, ".htm": true, ".html": true, ".js": true, ".json": true,
	".map": true, ".md": true, ".mjs": true, ".svg": true, ".ts": true,
	".txt": true, ".xml": true,
}

// stats reports how many assets were cached and how many have a gzip variant.
func (c *assetCache) stats() (files, compressed int) {
	for _, e := range c.files {
		if e.gzipBody != nil {
			compressed++
		}
	}
	return len(c.files), compressed
}

// loadAssets walks dir and returns its immutable in-memory snapshot. The walk
// order is deterministic, so the cache is identical for identical trees.
func loadAssets(dir string) (*assetCache, error) {
	c := &assetCache{
		files: make(map[string]*assetEntry),
		dirs:  map[string]struct{}{"/": {}},
	}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, err := assetURLPath(dir, p)
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name != "/" {
				c.dirs[name] = struct{}{}
			}
			return nil
		}
		// os.Stat (not d.Info) follows a symlink, exactly like the previous
		// http.Dir did.
		info, err := os.Stat(p)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		body, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		e := &assetEntry{
			modTime: info.ModTime(),
			etag:    etagOf(body),
			body:    body,
		}
		if shouldPrecompress(name, body) {
			if gz, err := gzipBytes(body); err == nil && len(gz) < len(body) {
				e.gzipBody, e.gzipETag = gz, etagOf(gz)
			}
		}
		c.files[name] = e
		return nil
	})
	if err != nil {
		return nil, err
	}
	return c, nil
}

// assetURLPath maps a filesystem path below root to the URL path it was served
// under. The root itself is "/".
func assetURLPath(root, p string) (string, error) {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return "", err
	}
	if rel == "." {
		return "/", nil
	}
	return "/" + filepath.ToSlash(rel), nil
}

// shouldPrecompress reports whether body is worth storing in its gzip form.
func shouldPrecompress(name string, body []byte) bool {
	if len(body) < 512 || len(body) > maxPrecompressSize {
		return false
	}
	return compressibleExt[strings.ToLower(path.Ext(name))]
}

// gzipBytes compresses body with the same level httpx uses for its pooled
// writers, so the bytes stay deterministic across restarts.
func gzipBytes(body []byte) ([]byte, error) {
	var buf bytes.Buffer
	gw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	if _, err := gw.Write(body); err != nil {
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// etagOf returns a strong entity tag for body.
func etagOf(body []byte) string {
	sum := sha256.Sum256(body)
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

// serve answers req from the cache and reports whether it was handled. It
// keeps the previous http.Dir + http.ServeContent contract exactly:
//
//   - only GET and HEAD are considered;
//   - a directory requested without a trailing slash redirects (302, keeping
//     the query) to the slash form;
//   - a directory with a trailing slash serves its index.html;
//   - anything that cannot be served reports false so the caller falls through
//     to the API routes.
//
// Unlike the old implementation the lookup below never touches the disk, and a
// file added after startup is not served until the next restart (the assets are
// baked in at build time).
func (c *assetCache) serve(w http.ResponseWriter, req *http.Request) bool {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		return false
	}
	// http.Dir.Open normalized the name with path.Clean("/" + name) too, which
	// is also what keeps "../" from escaping the asset tree.
	name := req.URL.Path
	clean := path.Clean("/" + name)
	if e, ok := c.files[clean]; ok {
		e.serve(w, req, name)
		return true
	}
	if _, ok := c.dirs[clean]; !ok {
		return false
	}
	if !strings.HasSuffix(name, "/") {
		dest := url.URL{
			Path:     name + "/",
			RawQuery: req.URL.RawQuery,
			Fragment: req.URL.Fragment,
		}
		http.Redirect(w, req, dest.String(), http.StatusFound)
		return true
	}
	name = path.Join(name, "index.html")
	e, ok := c.files[name]
	if !ok {
		return false
	}
	e.serve(w, req, name)
	return true
}

// serve writes the entry through http.ServeContent, which keeps the previous
// response semantics (content type by extension, Last-Modified, Range,
// conditional requests and 304) and adds the two headers O1 introduces.
func (e *assetEntry) serve(w http.ResponseWriter, req *http.Request, name string) {
	header := w.Header()
	// The assets are not fingerprinted, so a client that revalidates gets a
	// cheap 304 instead of a stale file after an upgrade.
	header.Set("Cache-Control", "public, max-age=0, must-revalidate")
	header.Set("ETag", e.etag)
	body := e.body
	if e.gzipBody != nil {
		header.Add("Vary", "Accept-Encoding")
		if acceptsGzip(req.Header.Get("Accept-Encoding")) {
			header.Set("Content-Encoding", "gzip")
			header.Set("ETag", e.gzipETag)
			body = e.gzipBody
		}
	}
	http.ServeContent(w, req, name, e.modTime, bytes.NewReader(body))
}

// acceptsGzip reports whether the Accept-Encoding header selects the gzip
// transfer coding. An explicit "gzip;q=0" refuses it; a wildcard only applies
// when gzip was not named explicitly.
func acceptsGzip(header string) bool {
	wildcard := false
	for _, part := range strings.Split(header, ",") {
		fields := strings.Split(part, ";")
		coding := strings.ToLower(strings.TrimSpace(fields[0]))
		q, hasQ := encodingQuality(fields[1:])
		enabled := !hasQ || q > 0
		switch coding {
		case "gzip":
			return enabled
		case "*":
			wildcard = enabled
		}
	}
	return wildcard
}

// encodingQuality extracts the q-value of one Accept-Encoding parameter list.
func encodingQuality(params []string) (float64, bool) {
	for _, p := range params {
		p = strings.TrimSpace(p)
		if len(p) < 2 || !strings.EqualFold(p[:2], "q=") {
			continue
		}
		q, err := strconv.ParseFloat(strings.TrimSpace(p[2:]), 64)
		if err != nil {
			return 0, false
		}
		return q, true
	}
	return 0, false
}
