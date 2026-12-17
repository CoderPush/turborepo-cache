// Package disk stores artifacts on the local filesystem.
//
// Each artifact is one file, <root>/<area>/<hash>. Writes go to a temporary
// file in the same directory, are fsynced, and then renamed over the
// destination. A crash leaves either the previous file or the new file.
// Eviction unlinks whole files. A Get that already opened a file keeps reading
// it after unlink; a Get that loses the race gets ErrNotFound.
package disk

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"time"

	"github.com/CoderPush/turborepo-cache/internal/storage"
)

// Disk is the local-disk Store.
type Disk struct {
	root string
	now  func() time.Time
	// beforeUnlink, when set, runs after a candidate is chosen and before the
	// inode is rechecked. Tests use it to replace a file mid-eviction. It is
	// nil in production.
	beforeUnlink func(path string) error
}

// Option configures a Disk.
type Option func(*Disk)

// WithClock sets the clock used to stamp artifacts. Eviction orders by that
// stamp. Production uses time.Now.
func WithClock(now func() time.Time) Option {
	return func(d *Disk) {
		if now != nil {
			d.now = now
		}
	}
}

// Open prepares root/{main,shared} and removes leftover temporary files.
func Open(root string, opts ...Option) (*Disk, error) {
	d := &Disk{root: root, now: time.Now}
	for _, opt := range opts {
		opt(d)
	}
	for _, area := range []string{storage.AreaMain, storage.AreaShared} {
		dir := filepath.Join(root, area)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("disk: create %s: %w", dir, err)
		}
		if err := removeTemps(dir); err != nil {
			return nil, err
		}
	}
	return d, nil
}

func removeTemps(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("disk: read %s: %w", dir, err)
	}
	for _, ent := range entries {
		if ent.IsDir() || len(ent.Name()) < 5 || ent.Name()[:5] != ".tmp-" {
			continue
		}
		path := filepath.Join(dir, ent.Name())
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("disk: remove temp %s: %w", path, err)
		}
	}
	return nil
}

func (d *Disk) Ready() error {
	info, err := os.Stat(d.root)
	if err != nil {
		return fmt.Errorf("disk: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("disk: %s is not a directory", d.root)
	}
	return nil
}

func (d *Disk) objectPath(area, hash string) (string, error) {
	if area != storage.AreaMain && area != storage.AreaShared {
		return "", fmt.Errorf("disk: unknown area %q", area)
	}
	if !storage.ValidHash(hash) {
		return "", fmt.Errorf("disk: invalid hash")
	}
	dir := filepath.Join(d.root, area)
	full := filepath.Join(dir, hash)
	rel, err := filepath.Rel(dir, full)
	if err != nil {
		return "", fmt.Errorf("disk: %w", err)
	}
	if rel == ".." || len(rel) >= 3 && rel[:3] == ".."+string(os.PathSeparator) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("disk: hash escapes area directory")
	}
	return full, nil
}

// Put writes the artifact atomically.
func (d *Disk) Put(area, hash string, body io.Reader, meta storage.Meta) (n int64, err error) {
	final, err := d.objectPath(area, hash)
	if err != nil {
		return 0, err
	}
	dir := filepath.Dir(final)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return 0, fmt.Errorf("disk: create temp: %w", err)
	}
	tmpName := tmp.Name()
	success := false
	defer func() {
		if success {
			return
		}
		if rmErr := os.Remove(tmpName); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			if err != nil {
				err = fmt.Errorf("%w (also removing temp: %v)", err, rmErr)
			} else {
				err = fmt.Errorf("disk: remove temp: %w", rmErr)
			}
		}
	}()

	written, err := storage.WriteObject(tmp, meta, body)
	if err != nil {
		if cerr := tmp.Close(); cerr != nil {
			return 0, fmt.Errorf("%w (close: %v)", err, cerr)
		}
		return 0, err
	}
	if err := tmp.Sync(); err != nil {
		cerr := tmp.Close()
		if cerr != nil {
			return 0, fmt.Errorf("disk: fsync: %w (close: %v)", err, cerr)
		}
		return 0, fmt.Errorf("disk: fsync: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return 0, fmt.Errorf("disk: close temp: %w", err)
	}
	if err := os.Rename(tmpName, final); err != nil {
		return 0, fmt.Errorf("disk: rename: %w", err)
	}
	success = true
	stamped := d.now()
	if err := os.Chtimes(final, stamped, stamped); err != nil {
		return written, fmt.Errorf("disk: set mtime: %w", err)
	}
	if err := syncDir(dir); err != nil {
		return written, err
	}
	return written, nil
}

func syncDir(dir string) (err error) {
	df, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("disk: open dir: %w", err)
	}
	defer func() {
		if cerr := df.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("disk: close dir: %w", cerr)
		}
	}()
	if err := df.Sync(); err != nil {
		return fmt.Errorf("disk: fsync dir: %w", err)
	}
	return nil
}

// Get opens the artifact body. The caller must close the reader.
func (d *Disk) Get(area, hash string) (storage.Meta, io.ReadCloser, error) {
	f, meta, err := d.open(area, hash)
	if err != nil {
		return storage.Meta{}, nil, err
	}
	return meta, &bodyFile{f: f, r: io.LimitReader(f, meta.Size)}, nil
}

// Stat reads artifact metadata without the body.
func (d *Disk) Stat(area, hash string) (storage.Meta, error) {
	f, meta, err := d.open(area, hash)
	if err != nil {
		return storage.Meta{}, err
	}
	if err := f.Close(); err != nil {
		return storage.Meta{}, fmt.Errorf("disk: close: %w", err)
	}
	return meta, nil
}

func (d *Disk) open(area, hash string) (*os.File, storage.Meta, error) {
	path, err := d.objectPath(area, hash)
	if err != nil {
		return nil, storage.Meta{}, err
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, storage.Meta{}, storage.ErrNotFound
		}
		return nil, storage.Meta{}, fmt.Errorf("disk: open: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		cerr := f.Close()
		if cerr != nil {
			return nil, storage.Meta{}, fmt.Errorf("disk: stat: %w (close: %v)", err, cerr)
		}
		return nil, storage.Meta{}, fmt.Errorf("disk: stat: %w", err)
	}
	meta, _, err := storage.ReadObject(f, info.Size())
	if err != nil {
		cerr := f.Close()
		if cerr != nil {
			return nil, storage.Meta{}, fmt.Errorf("%w (close: %v)", err, cerr)
		}
		return nil, storage.Meta{}, err
	}
	meta.ModTime = info.ModTime()
	return f, meta, nil
}

type bodyFile struct {
	f *os.File
	r io.Reader
}

func (b *bodyFile) Read(p []byte) (int, error) { return b.r.Read(p) }

func (b *bodyFile) Close() error { return b.f.Close() }

type candidate struct {
	path string
	size int64
	mod  time.Time
	ino  uint64
}

// Evict deletes the oldest artifacts until the bytes used by both areas are at
// or below maxBytes. A negative maxBytes keeps everything.
func (d *Disk) Evict(maxBytes int64) (storage.EvictStats, error) {
	if maxBytes < 0 {
		return storage.EvictStats{}, nil
	}
	var items []candidate
	var total int64
	for _, area := range []string{storage.AreaMain, storage.AreaShared} {
		dir := filepath.Join(d.root, area)
		entries, err := os.ReadDir(dir)
		if err != nil {
			return storage.EvictStats{}, fmt.Errorf("disk: read %s: %w", dir, err)
		}
		for _, ent := range entries {
			if ent.IsDir() || !storage.ValidHash(ent.Name()) {
				continue
			}
			path := filepath.Join(dir, ent.Name())
			info, err := os.Lstat(path)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return storage.EvictStats{}, fmt.Errorf("disk: stat %s: %w", path, err)
			}
			if !info.Mode().IsRegular() {
				continue
			}
			items = append(items, candidate{
				path: path,
				size: info.Size(),
				mod:  info.ModTime(),
				ino:  inodeOf(info),
			})
			total += info.Size()
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].mod.Equal(items[j].mod) {
			return items[i].path < items[j].path
		}
		return items[i].mod.Before(items[j].mod)
	})

	stats := storage.EvictStats{Remaining: total}
	for _, item := range items {
		if stats.Remaining <= maxBytes {
			break
		}
		if d.beforeUnlink != nil {
			if err := d.beforeUnlink(item.path); err != nil {
				return stats, err
			}
		}
		info, err := os.Lstat(item.path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				stats.Remaining -= item.size
				continue
			}
			return stats, fmt.Errorf("disk: restat %s: %w", item.path, err)
		}
		if !info.Mode().IsRegular() || info.Size() != item.size || !info.ModTime().Equal(item.mod) || inodeOf(info) != item.ino {
			// Replaced, or still being published, since the scan.
			continue
		}
		if err := os.Remove(item.path); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				stats.Remaining -= item.size
				continue
			}
			return stats, fmt.Errorf("disk: remove %s: %w", item.path, err)
		}
		stats.Remaining -= item.size
		stats.Freed += item.size
		stats.Removed++
	}
	return stats, nil
}

func inodeOf(info os.FileInfo) uint64 {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0
	}
	return uint64(st.Ino)
}
