package core

import (
	"context"
	"io"
	"os"
	"strings"
	"time"
)

// DiffInfo describes a publisher diff that turns one version of a file into
// the source's current version.
type DiffInfo struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	// Cached is false when the source would first have to download it from
	// the official server, using internet data.
	Cached bool `json:"cached"`
}

// Differ is a Remote that can offer publisher diffs.
type Differ interface {
	Diff(ctx context.Context, path, from string) (DiffInfo, error)
	OpenDiff(ctx context.Context, path, from string, offset, n int64) (io.ReadCloser, error)
	FetchDiff(ctx context.Context, path, from string) error
}

// FindDiffs asks the source for a diff for every file that is being replaced.
// A source that cannot offer one is not an error.
func (p *Plan) FindDiffs(ctx context.Context) {
	d, ok := p.Source.Remote.(Differ)
	if !ok {
		return
	}
	known := map[string]Entry{}
	for k, e := range p.Local {
		known[strings.ToLower(k)] = e
	}
	for i := range p.Changes {
		c := &p.Changes[i]
		old, ok := known[strings.ToLower(c.Path)]
		if c.Kind != Replace || !ok || old.Size != c.OldSize {
			continue
		}
		// The result is verified, so a wrong recorded hash only costs a fallback.
		info, err := d.Diff(ctx, c.Path, old.SHA256)
		if err == nil && info.Size > 0 && info.Size < c.Entry.Size {
			c.Diff, c.From = &info, old.SHA256
		}
	}
}

// Fetches returns the internet data the source would use to fetch diffs.
func (p *Plan) Fetches() (n int64) {
	for _, c := range p.Changes {
		if c.Diff != nil && !c.Diff.Cached {
			n += c.Diff.Size
		}
	}
	return n
}

// applyDiff gets a publisher diff and rebuilds the file into out. Any error
// other than cancellation means the caller should use another method.
func applyDiff(ctx context.Context, p *Plan, c Change, stage, out string, pr Progress,
	report func(Progress), count func(int)) error {
	d := p.Source.Remote.(Differ)
	if !c.Diff.Cached {
		pr.Status = "the other PC is fetching the diff from the internet"
		report(pr)
		if err := waitBusy(ctx, p.Source.Remote, pr, report, func() error { return d.FetchDiff(ctx, c.Path, c.From) }); err != nil {
			return err
		}
	}
	part := full(stage, strings.ToLower(c.Diff.SHA256)+".diff")
	open := func(ctx context.Context, from int64) (io.ReadCloser, error) {
		r, err := d.OpenDiff(ctx, c.Path, c.From, from, c.Diff.Size-from)
		if err != nil {
			return nil, err
		}
		return counted{r, count}, nil
	}
	// A source that stops offering the diff must not be retried forever.
	get, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	entry := Entry{Size: c.Diff.Size, SHA256: c.Diff.SHA256}
	dp := pr
	dp.FileAll, dp.Done, dp.All = c.Diff.Size, 0, c.Diff.Size
	if err := download(get, open, part, entry, dp, report); err != nil {
		return err
	}
	last := int64(-1)
	sum, err := Rebuild(ctx, full(p.Target, c.Path), part, out, c.Entry.Size, func(n int64) {
		if percent := n * 100 / max(c.Entry.Size, 1); percent != last {
			last = percent
			rp := pr
			rp.FileDone, rp.Done, rp.Status = n, pr.Done+n, "rebuilding from the diff"
			report(rp)
		}
	})
	if err == nil && !strings.EqualFold(sum, c.Entry.SHA256) {
		err = ErrBadDiff
	}
	if err != nil {
		os.Remove(out)
		return err
	}
	return os.Remove(part)
}
