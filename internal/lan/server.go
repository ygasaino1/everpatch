// Package lan serves a game folder read-only over HTTP and talks to such a
// server. Traffic is not encrypted; use it only on a network you trust.
package lan

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ygasaino1/everpatch/internal/core"
)

// Port is used for HTTP (TCP) and discovery (UDP).
var Port = 47800

const (
	codeHeader = "X-Everglow-Code"
	hello      = "everglow-sync?"
	reply      = "everglow-sync! "
)

type state struct {
	Hashes    []byte `json:"hashes"`
	Installed []byte `json:"installed"`
}

// Server shares one game folder.
type Server struct {
	Root string
	Code string
	Log  func(string)
	Fail func(string) // optional: also receives errors
	// Diffs, if set, offers publisher diffs.
	Diffs Diffs

	index sync.Mutex // one file is chunked at a time
	guess sync.Mutex // slows down code guessing
	track tracker

	fetching, fetchMu sync.Mutex
	fetch             string // progress of a diff download
}

// Diffs supplies publisher diffs for the shared folder.
type Diffs interface {
	// Lookup finds a diff from version from to the current file e.
	Lookup(path string, e core.Entry, from string) (core.DiffInfo, bool)
	// File returns the cached diff's location.
	File(info core.DiffInfo, e core.Entry, from string) string
	// Fetch downloads the diff from the official server.
	Fetch(ctx context.Context, path string, e core.Entry, from string, progress func(done, size int64)) error
}

// LoadCode returns the folder's pairing code, creating it on first use.
func LoadCode(root string) (string, error) {
	p := filepath.Join(root, core.StageDir, "code")
	if b, err := os.ReadFile(p); err == nil && len(strings.TrimSpace(string(b))) == 6 {
		return strings.TrimSpace(string(b)), nil
	}
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return "", err
	}
	code := fmt.Sprintf("%06d", n)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	return code, os.WriteFile(p, []byte(code), 0o600)
}

// Status reports the server's threshold and indexing progress.
func (s *Server) Status() Status {
	st := s.track.status()
	st.DeltaMin = core.DeltaMin
	s.fetchMu.Lock()
	st.Fetching = s.fetch
	s.fetchMu.Unlock()
	return st
}

func (s *Server) chunks(ctx context.Context, path string, e core.Entry) ([]core.Chunk, error) {
	// A cached list never waits behind a file that is being indexed.
	if list, ok := core.ReadCache(s.Root, e.SHA256, e.Size); ok {
		s.track.finish(path)
		return list, nil
	}
	s.index.Lock()
	defer s.index.Unlock()
	if list, ok := core.ReadCache(s.Root, e.SHA256, e.Size); ok {
		s.track.finish(path)
		return list, nil
	}
	s.Log("indexing " + path)
	s.track.begin(path, e.Size)
	defer s.track.end()
	list, err := core.Index(ctx, s.Root, path, e, s.track.progress)
	if err == nil {
		s.track.finish(path)
	}
	return list, err
}

// Prepare prunes the cache and indexes every large file that is not cached.
func (s *Server) Prepare(ctx context.Context) {
	src, err := core.LoadSource(s.Root)
	if err != nil {
		s.Log("not ready: " + err.Error())
		return
	}
	core.PruneCache(s.Root, src.Files)
	pending := map[string]int64{}
	var paths []string
	for p, e := range src.Files {
		if e.Size < core.DeltaMin {
			continue
		}
		if _, ok := core.ReadCache(s.Root, e.SHA256, e.Size); !ok {
			pending[p] = e.Size
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	s.track.queue(pending)
	for _, p := range paths {
		if ctx.Err() != nil {
			return
		}
		if _, err := s.chunks(ctx, p, src.Files[p]); err != nil && ctx.Err() == nil {
			s.Log(err.Error())
			if s.Fail != nil {
				s.Fail(err.Error())
			}
			s.track.finish(p) // it cannot be indexed; do not count it as left
		}
	}
	s.Log("background indexing finished")
}

// Handler serves only files listed in the current manifest, and only reads.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get(codeHeader)), []byte(s.Code)) != 1 {
			s.guess.Lock()
			time.Sleep(time.Second)
			s.guess.Unlock()
			http.Error(w, "wrong pairing code", http.StatusUnauthorized)
			return
		}
		// The one request that is not a read: it spends internet data, and only
		// writes a verified diff into our own cache.
		fetch := r.Method == http.MethodPost && r.URL.Path == "/v1/diff/fetch"
		if r.Method != http.MethodGet && !fetch {
			http.Error(w, "read only", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path == "/v1/status" {
			json.NewEncoder(w).Encode(s.Status())
			return
		}
		// Reread on every request: the launcher may have updated the folder.
		src, err := core.LoadSource(s.Root)
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path == "/v1/state" {
			s.Log("state requested by " + r.RemoteAddr)
			json.NewEncoder(w).Encode(state{src.Raw, src.Installed})
			return
		}
		path := r.URL.Query().Get("path")
		e, ok := src.Files[path] // the map lookup also rules out path traversal
		if !ok {
			http.NotFound(w, r)
			return
		}
		switch r.URL.Path {
		case "/v1/diff", "/v1/difffile", "/v1/diff/fetch":
			s.diff(w, r, path, e)
		case "/v1/chunks":
			list, err := s.chunks(r.Context(), path, e)
			if err != nil {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
			json.NewEncoder(w).Encode(list)
		case "/v1/file":
			f, err := os.Open(filepath.Join(s.Root, filepath.FromSlash(path)))
			if err != nil {
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
				return
			}
			defer f.Close()
			w.Header().Set("Content-Type", "application/octet-stream")
			http.ServeContent(w, r, "", time.Time{}, io.ReadSeeker(f))
		default:
			http.NotFound(w, r)
		}
	})
}

// Answer replies to discovery broadcasts until ctx ends.
func Answer(ctx context.Context) error {
	c, err := net.ListenPacket("udp4", fmt.Sprintf(":%d", Port))
	if err != nil {
		return err
	}
	go func() { <-ctx.Done(); c.Close() }()
	name, _ := os.Hostname()
	buf := make([]byte, 64)
	for {
		n, from, err := c.ReadFrom(buf)
		if err != nil {
			return err
		}
		if string(buf[:n]) == hello {
			c.WriteTo([]byte(reply+name), from)
		}
	}
}

func (s *Server) diff(w http.ResponseWriter, r *http.Request, path string, e core.Entry) {
	from := r.URL.Query().Get("from")
	if s.Diffs == nil {
		http.NotFound(w, r)
		return
	}
	info, ok := s.Diffs.Lookup(path, e, from)
	if !ok {
		http.NotFound(w, r)
		return
	}
	switch r.URL.Path {
	case "/v1/diff":
		json.NewEncoder(w).Encode(info)
	case "/v1/difffile":
		if !info.Cached {
			http.NotFound(w, r)
			return
		}
		f, err := os.Open(s.Diffs.File(info, e, from))
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, r, "", time.Time{}, f)
	default:
		if r.Method != http.MethodPost {
			http.Error(w, "use POST", http.StatusMethodNotAllowed)
			return
		}
		s.fetching.Lock()
		defer s.fetching.Unlock()
		s.Log(fmt.Sprintf("fetching a %.1f MB diff for %s from the internet", float64(info.Size)/(1<<20), path))
		err := s.Diffs.Fetch(r.Context(), path, e, from, func(done, size int64) {
			s.setFetch(fmt.Sprintf("fetching the diff from the internet %d%%", done*100/max(size, 1)))
		})
		s.setFetch("")
		if err != nil {
			s.Log("diff fetch failed: " + err.Error())
			if s.Fail != nil {
				s.Fail("diff fetch: " + err.Error())
			}
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		s.Log("diff cached")
	}
}

func (s *Server) setFetch(text string) {
	s.fetchMu.Lock()
	defer s.fetchMu.Unlock()
	s.fetch = text
}
