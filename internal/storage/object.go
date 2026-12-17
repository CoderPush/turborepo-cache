package storage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// On-disk and future object-store layout, one object per artifact:
//
//	"TRB1" | duration u64be | bodyLen u64be | tagLen u16be | shaLen u16be | dirtyLen u16be
//	       | tag | sha | dirtyHash | body
//
// bodyLen is patched after the body is streamed, at a fixed offset, so the
// writer still publishes the object with one atomic replace. A reader rejects
// the object when the recorded body length does not match the object size.
const (
	magic          = "TRB1"
	fixedPrefixLen = 4 + 8 + 8 + 2 + 2 + 2
	bodyLenOffset  = 12
	maxTagLen      = 600
	maxSHALen      = 64
	maxDirtyLen    = 128
)

// ErrCorrupt means the stored object is not a complete artifact.
var ErrCorrupt = errors.New("storage: corrupt artifact")

// ValidHash reports whether hash is a hex artifact id safe to use as a file name.
// The check rejects empty strings, separators, and ".." so a hash cannot escape
// its area directory.
func ValidHash(hash string) bool {
	if len(hash) < 1 || len(hash) > 128 {
		return false
	}
	for i := 0; i < len(hash); i++ {
		c := hash[i]
		switch {
		case c >= '0' && c <= '9':
		case c >= 'a' && c <= 'f':
		case c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return true
}

// ValidTokenValue reports whether s can be stored and echoed as an HTTP header value.
func ValidTokenValue(s string, max int) bool {
	if len(s) > max {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return false
		}
	}
	return true
}

func validateMeta(meta Meta) error {
	if meta.DurationMs < 0 {
		return fmt.Errorf("storage: negative duration")
	}
	if !ValidTokenValue(meta.Tag, maxTagLen) {
		return fmt.Errorf("storage: invalid artifact tag")
	}
	if meta.SHA != "" && !ValidHash(meta.SHA) {
		return fmt.Errorf("storage: invalid artifact sha")
	}
	if len(meta.SHA) > maxSHALen {
		return fmt.Errorf("storage: artifact sha is too long")
	}
	if !ValidTokenValue(meta.DirtyHash, maxDirtyLen) {
		return fmt.Errorf("storage: invalid dirty hash")
	}
	return nil
}

// PrefixSize is the number of bytes WriteObject writes before the body.
func PrefixSize(meta Meta) (int, error) {
	prefix, err := encodePrefix(meta)
	if err != nil {
		return 0, err
	}
	return len(prefix), nil
}

func encodePrefix(meta Meta) ([]byte, error) {
	if err := validateMeta(meta); err != nil {
		return nil, err
	}
	buf := make([]byte, fixedPrefixLen+len(meta.Tag)+len(meta.SHA)+len(meta.DirtyHash))
	copy(buf[:4], magic)
	binary.BigEndian.PutUint64(buf[4:12], uint64(meta.DurationMs))
	// bodyLen at offset 12 is filled in by WriteObject after the body is copied.
	binary.BigEndian.PutUint16(buf[20:22], uint16(len(meta.Tag)))
	binary.BigEndian.PutUint16(buf[22:24], uint16(len(meta.SHA)))
	binary.BigEndian.PutUint16(buf[24:26], uint16(len(meta.DirtyHash)))
	off := fixedPrefixLen
	off += copy(buf[off:], meta.Tag)
	off += copy(buf[off:], meta.SHA)
	copy(buf[off:], meta.DirtyHash)
	return buf, nil
}

// WriteObject writes one complete artifact object to w.
// It returns the number of body bytes written.
func WriteObject(w io.WriteSeeker, meta Meta, body io.Reader) (int64, error) {
	prefix, err := encodePrefix(meta)
	if err != nil {
		return 0, err
	}
	if _, err := w.Write(prefix); err != nil {
		return 0, err
	}
	n, err := io.Copy(w, body)
	if err != nil {
		return n, err
	}
	if _, err := w.Seek(bodyLenOffset, io.SeekStart); err != nil {
		return n, err
	}
	var sizeBuf [8]byte
	binary.BigEndian.PutUint64(sizeBuf[:], uint64(n))
	if _, err := w.Write(sizeBuf[:]); err != nil {
		return n, err
	}
	return n, nil
}

// ReadObject reads the prefix from r. size is the total object size.
// The returned reader yields exactly the body and must be read from r.
func ReadObject(r io.Reader, size int64) (Meta, io.Reader, error) {
	if size < fixedPrefixLen {
		return Meta{}, nil, ErrCorrupt
	}
	var fixed [fixedPrefixLen]byte
	if _, err := io.ReadFull(r, fixed[:]); err != nil {
		return Meta{}, nil, ErrCorrupt
	}
	if string(fixed[:4]) != magic {
		return Meta{}, nil, ErrCorrupt
	}
	rawLen := binary.BigEndian.Uint64(fixed[bodyLenOffset : bodyLenOffset+8])
	if rawLen > uint64(^uint64(0)>>1) {
		return Meta{}, nil, ErrCorrupt
	}
	bodyLen := int64(rawLen)
	tagLen := int(binary.BigEndian.Uint16(fixed[20:22]))
	shaLen := int(binary.BigEndian.Uint16(fixed[22:24]))
	dirtyLen := int(binary.BigEndian.Uint16(fixed[24:26]))
	if tagLen > maxTagLen || shaLen > maxSHALen || dirtyLen > maxDirtyLen {
		return Meta{}, nil, ErrCorrupt
	}
	rest := tagLen + shaLen + dirtyLen
	if size != int64(fixedPrefixLen+rest)+bodyLen {
		return Meta{}, nil, ErrCorrupt
	}
	varStr := make([]byte, rest)
	if _, err := io.ReadFull(r, varStr); err != nil {
		return Meta{}, nil, ErrCorrupt
	}
	meta := Meta{
		DurationMs: int64(binary.BigEndian.Uint64(fixed[4:12])),
		Tag:        string(varStr[:tagLen]),
		SHA:        string(varStr[tagLen : tagLen+shaLen]),
		DirtyHash:  string(varStr[tagLen+shaLen:]),
		Size:       bodyLen,
	}
	if err := validateMeta(meta); err != nil {
		return Meta{}, nil, ErrCorrupt
	}
	return meta, io.LimitReader(r, meta.Size), nil
}
