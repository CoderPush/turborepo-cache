// Package storage is the artifact backend interface.
//
// Keys are "<area>/<hash>". AreaMain is the trusted cache. AreaShared is the
// cache for pull requests and other untrusted clients. Those clients write
// only AreaShared and read AreaShared with a fallback to AreaMain. The HTTP
// layer enforces that rule; a backend stores each area independently.
//
// Object bytes are the layout documented on WriteObject. A later S3-compatible
// backend (AWS S3 or Cloudflare R2) can implement Store by signing requests
// with AWS Signature Version 4 using crypto/hmac, crypto/sha256, and net/http.
// That backend is not implemented here, and go.mod stays free of SDKs.
package storage

import (
	"errors"
	"io"
	"time"
)

const (
	// AreaMain is readable and writable by the main token only.
	AreaMain = "main"
	// AreaShared is writable by the shared token. Shared reads fall back to AreaMain.
	AreaShared = "shared"
)

// ErrNotFound is returned when an area has no artifact for a hash.
var ErrNotFound = errors.New("storage: artifact not found")

// Meta is the artifact metadata Turborepo sends and expects back.
type Meta struct {
	Size       int64
	DurationMs int64
	Tag        string
	SHA        string
	DirtyHash  string
	ModTime    time.Time
}

// EvictStats reports one oldest-first eviction pass.
type EvictStats struct {
	Removed   int
	Freed     int64
	Remaining int64
}

// Store is a content-addressed artifact backend.
//
// Put must be atomic: a concurrent Get observes either the previous complete
// object or the new complete object, never a partial write. Evict must be safe
// against concurrent Get: a reader that already opened an object finishes
// reading it, and a reader that loses the race observes ErrNotFound.
type Store interface {
	Put(area, hash string, body io.Reader, meta Meta) (int64, error)
	Get(area, hash string) (Meta, io.ReadCloser, error)
	Stat(area, hash string) (Meta, error)
	// Evict removes the oldest objects until the total on-disk size is at or
	// below maxBytes. A negative maxBytes means unlimited and removes nothing.
	Evict(maxBytes int64) (EvictStats, error)
	// Ready reports whether the backend can serve traffic.
	Ready() error
}

// ReadAreas is the area search order for a role name ("main" or "shared").
func ReadAreas(role string) []string {
	switch role {
	case AreaMain:
		return []string{AreaMain}
	case AreaShared:
		return []string{AreaShared, AreaMain}
	default:
		return nil
	}
}

// WriteArea is the only area a role may write.
func WriteArea(role string) (string, bool) {
	switch role {
	case AreaMain, AreaShared:
		return role, true
	default:
		return "", false
	}
}
