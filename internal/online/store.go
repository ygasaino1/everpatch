package online

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/ygasaino1/everpatch/internal/core"
)

const (
	diffDir = Dir + "/diffs"
	applied = Dir + "/applied.json" // the signed release this folder was updated to
)

// Store offers the publisher's diffs that lead to a folder's current files. It
// implements lan.Diffs.
type Store struct {
	Game   string
	Server Server
}

func diffName(to, from string) string { return to + "-" + strings.ToLower(from) }

// delta finds a signed release entry that builds the current file from from.
func (s Store) delta(path string, e core.Entry, from string) (Delta, bool) {
	for _, name := range []string{applied, Dir + "/manifest.json"} {
		raw, err := os.ReadFile(full(s.Game, name))
		if err != nil {
			continue
		}
		r, err := s.Server.parse(raw)
		if err != nil {
			continue
		}
		for _, f := range r.Files {
			if f.Path != path || !strings.EqualFold(f.SHA256, e.SHA256) {
				continue
			}
			for _, d := range f.Deltas {
				if strings.EqualFold(d.FromSHA256, from) {
					return d, true
				}
			}
		}
	}
	return Delta{}, false
}

// Lookup reports a cached diff, or one the official server offers.
func (s Store) Lookup(path string, e core.Entry, from string) (core.DiffInfo, bool) {
	to := strings.ToLower(e.SHA256)
	if !isHash(to) || !isHash(strings.ToLower(from)) {
		return core.DiffInfo{}, false
	}
	// The cache is named by the versions; the blob's own hash is stored beside it.
	cached := full(s.Game, diffDir+"/"+diffName(to, from))
	if sha, err := os.ReadFile(cached + ".sha256"); err == nil && isHash(string(sha)) {
		if st, err := os.Stat(cached); err == nil {
			return core.DiffInfo{SHA256: string(sha), Size: st.Size(), Cached: true}, true
		}
	}
	if d, ok := s.delta(path, e, from); ok {
		return core.DiffInfo{SHA256: d.SHA256, Size: d.Size}, true
	}
	return core.DiffInfo{}, false
}

// File is where a cached diff is.
func (s Store) File(_ core.DiffInfo, e core.Entry, from string) string {
	return full(s.Game, diffDir+"/"+diffName(strings.ToLower(e.SHA256), from))
}

// Fetch downloads a diff, resuming an earlier attempt.
func (s Store) Fetch(ctx context.Context, path string, e core.Entry, from string, progress func(done, size int64)) error {
	if info, ok := s.Lookup(path, e, from); ok && info.Cached {
		return nil
	}
	d, ok := s.delta(path, e, from)
	if !ok {
		return errors.New("the official server offers no such diff")
	}
	err := s.Server.download(ctx, s.Game, d.Blob, func(done int64, _ string) { progress(done, d.Size) })
	if err != nil {
		return err
	}
	return keep(s.Game, blobPath(s.Game, d.Blob), d.SHA256, strings.ToLower(e.SHA256), from)
}

// keep moves a verified diff into the cache.
func keep(game, blob, sha, to, from string) error {
	dst := full(game, diffDir+"/"+diffName(to, from))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := os.Rename(blob, dst); err != nil {
		return err
	}
	return core.WriteAtomic(dst+".sha256", []byte(sha))
}

// prune drops diffs that no longer lead to a current file.
func prune(game string, hashes core.Manifest) {
	current := map[string]bool{}
	for _, e := range hashes {
		current[strings.ToLower(e.SHA256)] = true
	}
	list, _ := os.ReadDir(full(game, diffDir))
	for _, f := range list {
		if to, _, _ := strings.Cut(f.Name(), "-"); !current[to] {
			_ = os.Remove(full(game, diffDir+"/"+f.Name()))
		}
	}
}

// keepApplied saves what a finished update can later offer over the LAN.
func keepApplied(p *Plan) {
	// Losing any of this only means the other PC compares chunks instead.
	if raw, err := os.ReadFile(full(p.Game, Dir+"/manifest.json")); err == nil {
		if r, err := p.Server.parse(raw); err == nil && r.Version == p.Release.Version {
			_ = core.WriteAtomic(full(p.Game, applied), raw)
		}
	}
	for _, c := range p.Changes {
		if c.Delta != nil {
			_ = keep(p.Game, blobPath(p.Game, c.Delta.Blob), c.Delta.SHA256, c.File.SHA256, c.Delta.FromSHA256)
		}
	}
	prune(p.Game, p.Hashes)
}
