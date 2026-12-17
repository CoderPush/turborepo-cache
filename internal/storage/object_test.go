package storage

import (
	"bytes"
	"errors"
	"io"
	"os"
	"testing"
)

func TestValidHash(t *testing.T) {
	for _, hash := range []string{"a", "A", "abcDEF012", "0123456789abcdef"} {
		if !ValidHash(hash) {
			t.Fatalf("rejected %q", hash)
		}
	}
	for _, hash := range []string{"", "..", "../etc/passwd", "abc/def", "abc..", "zzzz", "ab cd", "abc\n", string(bytes.Repeat([]byte("a"), 129))} {
		if ValidHash(hash) {
			t.Fatalf("accepted %q", hash)
		}
	}
}

func TestObjectRoundTrip(t *testing.T) {
	meta := Meta{DurationMs: 42, Tag: "dGFn", SHA: "abc123", DirtyHash: "def456"}
	body := []byte("artifact-bytes")
	f, err := os.CreateTemp(t.TempDir(), "obj")
	if err != nil {
		t.Fatal(err)
	}
	n, err := WriteObject(f, meta, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if n != int64(len(body)) {
		t.Fatalf("wrote %d", n)
	}
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	got, r, err := ReadObject(f, info.Size())
	if err != nil {
		t.Fatal(err)
	}
	if got.DurationMs != 42 || got.Tag != "dGFn" || got.SHA != "abc123" || got.DirtyHash != "def456" || got.Size != int64(len(body)) {
		t.Fatalf("meta %+v", got)
	}
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b, body) {
		t.Fatalf("body %q", b)
	}
}

func TestObjectRejectsPartial(t *testing.T) {
	if _, _, err := ReadObject(bytes.NewReader([]byte("nope")), 4); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("err = %v", err)
	}
	f, err := os.CreateTemp(t.TempDir(), "obj")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := WriteObject(f, Meta{Tag: "t"}, bytes.NewReader([]byte("body"))); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	short := raw[:len(raw)-1]
	if _, _, err := ReadObject(bytes.NewReader(short), int64(len(short))); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("short object err = %v", err)
	}
}

func TestReadAreas(t *testing.T) {
	if got := ReadAreas(AreaMain); len(got) != 1 || got[0] != AreaMain {
		t.Fatalf("main reads %v", got)
	}
	got := ReadAreas(AreaShared)
	if len(got) != 2 || got[0] != AreaShared || got[1] != AreaMain {
		t.Fatalf("shared reads %v", got)
	}
	if ReadAreas("other") != nil {
		t.Fatal("unknown role has areas")
	}
	area, ok := WriteArea(AreaShared)
	if !ok || area != AreaShared {
		t.Fatalf("shared write %q %v", area, ok)
	}
	if _, ok := WriteArea(AreaMain); !ok {
		t.Fatal("main cannot write")
	}
	if _, ok := WriteArea("nope"); ok {
		t.Fatal("unknown role can write")
	}
}
