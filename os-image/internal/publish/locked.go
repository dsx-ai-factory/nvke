// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package publish

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dsx-ai-factory/nvke/os-image/internal/aptrepo"
	"github.com/dsx-ai-factory/nvke/os-image/internal/catalog"
	"github.com/dsx-ai-factory/nvke/os-image/internal/release"
)

// ErrChecksum is a deb whose size or sha256 is not the lock's.
var ErrChecksum = errors.New("deb does not match the lock")

// ErrStaleLock is a lock that no longer matches the debs it is published with.
var ErrStaleLock = errors.New("the lock is stale")

// ErrUnavailable is an archive that stayed unreachable after every retry.
var ErrUnavailable = errors.New("archive unavailable")

// errStalled cancels an attempt that waited too long for the archive.
var errStalled = errors.New("the archive sent nothing")

// sha256Hex is a lowercase hex sha256.
var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

const (
	// fetchAttempts is how often one deb is tried.
	fetchAttempts = 4
	// stallTimeout bounds the wait for response headers and between body
	// reads; a slow transfer that keeps moving is not cut off.
	stallTimeout = time.Minute
	// fetchWorkers is how many debs download at once.
	fetchWorkers = 8
	// ubuntuOrigin is the lock's origin for a package from the snapshot.
	ubuntuOrigin = "ubuntu"
)

// ValidateLock checks what publish reads from l: the snapshot, and each Ubuntu
// entry's version, size, sha256 and filename. The error wraps
// release.ErrInvalidLock.
func ValidateLock(l *release.Lock) error {
	var errs []error
	if l.Inputs.Ubuntu.Archive == "" || l.Inputs.Ubuntu.Snapshot == "" {
		errs = append(errs, errors.New("inputs.ubuntu: archive and snapshot are required"))
	}
	for arch, pkgs := range l.Packages {
		for _, p := range pkgs {
			if p.Origin != ubuntuOrigin {
				continue
			}
			if p.Version == "" || p.Size <= 0 || !sha256Hex.MatchString(p.SHA256) || p.Filename == "" {
				errs = append(errs, fmt.Errorf("packages.%s: %s:%s needs version, size, sha256 and filename", arch, p.Name, p.Arch))
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("%w: %w", release.ErrInvalidLock, err)
	}
	return nil
}

// locked returns main as the lock lists it for arch: our debs the lock names,
// and every locked Ubuntu package, fetched into dir. A locked Ubuntu name that
// our debs also hold means the lock is stale, since lock refuses that
// collision unless the spec prefers our deb, and then records ours.
func locked(ctx context.Context, deps Deps, log *slog.Logger, opts Options, ours []aptrepo.Deb, dir string) ([]aptrepo.Deb, error) {
	l := opts.Lock
	entries := l.Packages[opts.Arch]
	if len(entries) == 0 {
		return nil, fmt.Errorf("%w: the lock has no %s packages", aptrepo.ErrInvalidInput, opts.Arch)
	}
	byName := map[string]aptrepo.Deb{}
	for _, d := range ours {
		if prev, dup := byName[d.Package]; dup {
			return nil, fmt.Errorf("%w: %s and %s are both %s", aptrepo.ErrInvalidInput, prev.Path, d.Path, d.Package)
		}
		byName[d.Package] = d
	}
	listed := map[string]release.LockedPackage{}
	var main []aptrepo.Deb
	var fetch []release.LockedPackage
	for _, e := range entries {
		// The catalog is the kubernetes component, which split already chose.
		if e.Component == catalog.Component {
			continue
		}
		// reprepro would refuse a repeated name too, but not naming the entries.
		if prev, dup := listed[e.Name]; dup {
			return nil, fmt.Errorf("%w: the lock lists %s twice for %s: %s %s (%s) and %s %s (%s)", aptrepo.ErrInvalidInput,
				e.Name, opts.Arch, prev.Arch, prev.Version, prev.Origin, e.Arch, e.Version, e.Origin)
		}
		listed[e.Name] = e
		d, have := byName[e.Name]
		switch {
		case have && e.Origin == ubuntuOrigin:
			// The rendered base pins Ubuntu's version, which our deb would not meet.
			return nil, fmt.Errorf("%w: %s holds %s, which the lock takes from Ubuntu; run nvke-os lock", ErrStaleLock, d.Path, e.Name)
		case have:
			if err := matchLock(d, e); err != nil {
				return nil, err
			}
			main = append(main, d)
		case e.Origin == ubuntuOrigin:
			fetch = append(fetch, e)
		default:
			return nil, fmt.Errorf("%w: the lock lists %s (%s, %s) but %s holds no deb of it",
				aptrepo.ErrInvalidInput, e.Name, e.Arch, e.Origin, opts.Debs)
		}
	}
	for _, d := range ours {
		if _, ok := listed[d.Package]; !ok {
			log.InfoContext(ctx, "leaving out a deb the lock does not list", "package", d.Package)
		}
	}

	log.InfoContext(ctx, "fetching the locked Ubuntu packages", "count", len(fetch), "dir", dir)
	fetched, err := fetchAll(ctx, deps, l.Inputs.Ubuntu, fetch, dir)
	if err != nil {
		return nil, err
	}
	main = append(main, fetched...)
	slices.SortFunc(main, func(a, b aptrepo.Deb) int {
		return cmp.Or(cmp.Compare(a.Package, b.Package), cmp.Compare(a.Path, b.Path))
	})
	return main, nil
}

// matchLock checks our deb against what the lock pins for it.
func matchLock(d aptrepo.Deb, e release.LockedPackage) error {
	if e.Version != "" && d.Version != e.Version {
		return fmt.Errorf("%w: %s is %s, the lock says %s", ErrChecksum, d.Path, d.Version, e.Version)
	}
	if e.SHA256 == "" {
		return nil
	}
	f, err := os.Open(d.Path)
	if err != nil {
		return fmt.Errorf("%w: %w", aptrepo.ErrInvalidInput, err)
	}
	defer f.Close()
	return check(f, d.Path, e)
}

// check reads r to the end and fails unless its size and sha256 are e's.
func check(r io.Reader, name string, e release.LockedPackage) error {
	h := sha256.New()
	n, err := io.Copy(h, r)
	if err != nil {
		return fmt.Errorf("reading %s: %w", name, err)
	}
	if sum := hex.EncodeToString(h.Sum(nil)); (e.Size != 0 && n != e.Size) || sum != e.SHA256 {
		return fmt.Errorf("%w: %s is %d bytes, sha256 %s; the lock says %d bytes, sha256 %s",
			ErrChecksum, name, n, sum, e.Size, e.SHA256)
	}
	return nil
}

// fetchAll fetches every entry into dir, a few at a time.
func fetchAll(ctx context.Context, deps Deps, snap release.LockedSnapshot, entries []release.LockedPackage, dir string) ([]aptrepo.Deb, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	out := make([]aptrepo.Deb, len(entries))
	errs := make([]error, len(entries))
	work := make(chan int)
	var wg sync.WaitGroup
	for range fetchWorkers {
		wg.Go(func() {
			for i := range work {
				out[i], errs[i] = fetchOne(ctx, deps, snap, entries[i], dir)
				if errs[i] != nil {
					cancel()
				}
			}
		})
	}
feed:
	for i := range entries {
		select {
		case work <- i:
		case <-ctx.Done():
			break feed
		}
	}
	close(work)
	wg.Wait()
	// The first failure, not the cancellations it caused.
	for _, err := range errs {
		if err != nil && !errors.Is(err, context.Canceled) {
			return nil, err
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	// Canceled before every entry was sent: out has gaps.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// fetchOne returns e from dir, downloading it there first unless a copy with
// the lock's sha256 is already there.
func fetchOne(ctx context.Context, deps Deps, snap release.LockedSnapshot, e release.LockedPackage, dir string) (aptrepo.Deb, error) {
	deb := aptrepo.Deb{Path: filepath.Join(dir, e.SHA256+".deb"), Package: e.Name, Version: e.Version, Architecture: e.Arch}
	if f, err := os.Open(deb.Path); err == nil {
		err = check(f, deb.Path, e)
		f.Close()
		if err == nil {
			return deb, nil
		}
	}
	url := strings.TrimSuffix(snap.Archive, "/") + "/" + snap.Snapshot + "/" + e.Filename
	wait := cmp.Or(deps.RetryWait, time.Second)
	var err error
	for attempt := range fetchAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return aptrepo.Deb{}, ctx.Err()
			case <-time.After(wait << (attempt - 1)):
			}
		}
		var retry bool
		retry, err = download(ctx, deps.HTTP, cmp.Or(deps.Stall, stallTimeout), url, deb.Path, e)
		if err == nil || !retry {
			break
		}
	}
	if err != nil {
		return aptrepo.Deb{}, fmt.Errorf("fetching %s: %w", url, err)
	}
	return deb, nil
}

// download writes url to path if it matches e, and says whether a failure is
// worth retrying.
func download(ctx context.Context, client *http.Client, stall time.Duration, url, path string, e release.LockedPackage) (retry bool, err error) {
	if client == nil {
		client = http.DefaultClient
	}
	attempt, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := time.AfterFunc(stall, func() { cancel(errStalled) })
	defer timer.Stop()
	req, err := http.NewRequestWithContext(attempt, http.MethodGet, url, nil)
	if err != nil {
		return false, fmt.Errorf("%w: %w", aptrepo.ErrInvalidInput, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return true, fmt.Errorf("%w: %w", ErrUnavailable, cmp.Or(context.Cause(attempt), err))
	}
	defer resp.Body.Close()
	// The headers arrived, so the body gets a full interval of its own.
	timer.Reset(stall)
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusRequestTimeout, http.StatusTooManyRequests:
		return true, fmt.Errorf("%w: the archive answers %s", ErrUnavailable, resp.Status)
	default:
		if resp.StatusCode >= 500 {
			return true, fmt.Errorf("%w: the archive answers %s", ErrUnavailable, resp.Status)
		}
		// 404 or 410 is a snapshot without what the lock names; 401 or 403 will
		// not pass on a retry either.
		return false, fmt.Errorf("%w: the archive answers %s", aptrepo.ErrInvalidInput, resp.Status)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".fetch-")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	// One byte past the size is enough to fail the check.
	err = check(io.TeeReader(&idleReader{r: io.LimitReader(resp.Body, e.Size+1), timer: timer, d: stall}, tmp), url, e)
	timer.Stop()
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	switch {
	case ctx.Err() != nil:
		return false, ctx.Err()
	case errors.Is(context.Cause(attempt), errStalled):
		return true, fmt.Errorf("%w: %w", ErrUnavailable, errStalled)
	case errors.Is(err, ErrChecksum):
		// A cut-off transfer looks the same as a moved file; try again.
		return true, err
	case err != nil:
		return true, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return false, os.Rename(tmp.Name(), path)
}

// idleReader restarts timer at every read, so it fires only when the body
// stops moving for d.
type idleReader struct {
	r     io.Reader
	timer *time.Timer
	d     time.Duration
}

func (i *idleReader) Read(p []byte) (int, error) {
	n, err := i.r.Read(p)
	i.timer.Reset(i.d)
	return n, err
}
