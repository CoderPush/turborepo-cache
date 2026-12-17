package disk

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CoderPush/turborepo-cache/internal/storage"
)

func testMeta() storage.Meta {
	return storage.Meta{DurationMs: 15, Tag: "dGFn", SHA: "abc123", DirtyHash: "dirty1"}
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func openClock(t *testing.T, start time.Time) (*Disk, *clock) {
	t.Helper()
	c := &clock{t: start}
	d, err := Open(t.TempDir(), WithClock(c.Now))
	if err != nil {
		t.Fatal(err)
	}
	return d, c
}

func TestPutGetRoundTrip(t *testing.T) {
	d, _ := openClock(t, time.Unix(1_700_000_000, 0))
	body := []byte("hello-artifact")
	n, err := d.Put(storage.AreaMain, "abc123", bytes.NewReader(body), testMeta())
	if err != nil {
		t.Fatal(err)
	}
	if n != int64(len(body)) {
		t.Fatalf("wrote %d", n)
	}
	meta, rc, err := d.Get(storage.AreaMain, "abc123")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, body) {
		t.Fatalf("body %q", got)
	}
	if meta.DurationMs != 15 || meta.Tag != "dGFn" || meta.SHA != "abc123" || meta.DirtyHash != "dirty1" || meta.Size != int64(len(body)) {
		t.Fatalf("meta %+v", meta)
	}
	st, err := d.Stat(storage.AreaShared, "abc123")
	if !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("shared stat = %+v %v", st, err)
	}
}

func TestPutRejectsEscapingHash(t *testing.T) {
	d, _ := openClock(t, time.Unix(1_700_000_000, 0))
	dir := d.root
	for _, hash := range []string{"../x", "..", "abc/def", "not-hex"} {
		if _, err := d.Put(storage.AreaMain, hash, bytes.NewReader([]byte("x")), testMeta()); err == nil {
			t.Fatalf("put %q succeeded", hash)
		}
	}
	outside := filepath.Join(filepath.Dir(dir), "x")
	if _, err := os.Stat(outside); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("escaped file exists: %v", err)
	}
}

func TestFailedPutLeavesNothing(t *testing.T) {
	d, _ := openClock(t, time.Unix(1_700_000_000, 0))
	dir := d.root
	_, err := d.Put(storage.AreaMain, "abc123", errReader{err: errors.New("boom")}, testMeta())
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v", err)
	}
	if _, err := d.Stat(storage.AreaMain, "abc123"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("stat err = %v", err)
	}
	for _, area := range []string{storage.AreaMain, storage.AreaShared} {
		entries, err := os.ReadDir(filepath.Join(dir, area))
		if err != nil {
			t.Fatal(err)
		}
		for _, ent := range entries {
			if strings.HasPrefix(ent.Name(), ".tmp-") || ent.Name() == "abc123" {
				t.Fatalf("leftover %s/%s", area, ent.Name())
			}
		}
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func TestOpenRemovesTemps(t *testing.T) {
	root := t.TempDir()
	main := filepath.Join(root, storage.AreaMain)
	if err := os.MkdirAll(main, 0o755); err != nil {
		t.Fatal(err)
	}
	leftover := filepath.Join(main, ".tmp-leftover")
	if err := os.WriteFile(leftover, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(leftover); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temp still present: %v", err)
	}
}

func TestReadSurvivesUnlinkAndReplace(t *testing.T) {
	d, c := openClock(t, time.Unix(1_700_000_000, 0))
	original := []byte("original-body")
	if _, err := d.Put(storage.AreaMain, "abc123", bytes.NewReader(original), testMeta()); err != nil {
		t.Fatal(err)
	}
	_, rc, err := d.Get(storage.AreaMain, "abc123")
	if err != nil {
		t.Fatal(err)
	}
	c.Add(time.Second)
	replacement := []byte("replacement-body")
	if _, err := d.Put(storage.AreaMain, "abc123", bytes.NewReader(replacement), testMeta()); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, original) {
		t.Fatalf("in-flight reader saw %q", got)
	}
	meta, rc2, err := d.Get(storage.AreaMain, "abc123")
	if err != nil {
		t.Fatal(err)
	}
	got, err = io.ReadAll(rc2)
	if err != nil {
		t.Fatal(err)
	}
	if err := rc2.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, replacement) || meta.Size != int64(len(replacement)) {
		t.Fatalf("new object %q meta %+v", got, meta)
	}

	_, held, err := d.Get(storage.AreaMain, "abc123")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Evict(0); err != nil {
		t.Fatal(err)
	}
	got, err = io.ReadAll(held)
	if err != nil {
		t.Fatal(err)
	}
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, replacement) {
		t.Fatalf("reader after unlink saw %q", got)
	}
	if _, err := d.Stat(storage.AreaMain, "abc123"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("stat after evict: %v", err)
	}
}

func TestEvictOldestFirst(t *testing.T) {
	d, c := openClock(t, time.Unix(1_700_000_000, 0))
	oldBody := bytes.Repeat([]byte("a"), 2000)
	newBody := bytes.Repeat([]byte("b"), 2000)
	if _, err := d.Put(storage.AreaMain, "aaa111", bytes.NewReader(oldBody), testMeta()); err != nil {
		t.Fatal(err)
	}
	c.Add(time.Minute)
	if _, err := d.Put(storage.AreaShared, "bbb222", bytes.NewReader(newBody), testMeta()); err != nil {
		t.Fatal(err)
	}
	// One object is about 2KiB plus a small prefix. Two do not fit in 2500 bytes.
	stats, err := d.Evict(2500)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Removed != 1 {
		t.Fatalf("removed %d freed %d remaining %d", stats.Removed, stats.Freed, stats.Remaining)
	}
	if _, err := d.Stat(storage.AreaMain, "aaa111"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("old artifact err = %v", err)
	}
	meta, rc, err := d.Get(storage.AreaShared, "bbb222")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, newBody) || meta.Size != int64(len(newBody)) {
		t.Fatalf("newest damaged: %d bytes", len(got))
	}
	if _, err := d.Evict(-1); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Stat(storage.AreaShared, "bbb222"); err != nil {
		t.Fatal(err)
	}
}

func TestEvictSkipsReplacedFile(t *testing.T) {
	d, c := openClock(t, time.Unix(1_700_000_000, 0))
	hash := "abc123"
	if _, err := d.Put(storage.AreaMain, hash, bytes.NewReader([]byte("old")), testMeta()); err != nil {
		t.Fatal(err)
	}
	d.beforeUnlink = func(path string) error {
		if !strings.HasSuffix(path, hash) {
			return nil
		}
		d.beforeUnlink = nil
		c.Add(time.Hour)
		_, err := d.Put(storage.AreaMain, hash, bytes.NewReader([]byte("fresh")), testMeta())
		return err
	}
	if _, err := d.Evict(0); err != nil {
		t.Fatal(err)
	}
	meta, rc, err := d.Get(storage.AreaMain, hash)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	if string(got) != "fresh" || meta.Size != 5 {
		t.Fatalf("got %q meta %+v", got, meta)
	}
}

func TestConcurrentPutGetEvict(t *testing.T) {
	d, _ := openClock(t, time.Unix(1_700_000_000, 0))
	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			hash := strings.Repeat("ab"[i%2:i%2+1], 32)
			body := bytes.Repeat([]byte{byte('a' + i)}, 64)
			for n := 0; n < 30; n++ {
				if _, err := d.Put(storage.AreaMain, hash, bytes.NewReader(body), testMeta()); err != nil {
					errCh <- err
					return
				}
				meta, rc, err := d.Get(storage.AreaMain, hash)
				if errors.Is(err, storage.ErrNotFound) {
					continue
				}
				if err != nil {
					errCh <- err
					return
				}
				got, err := io.ReadAll(rc)
				closeErr := rc.Close()
				if err != nil {
					errCh <- err
					return
				}
				if closeErr != nil {
					errCh <- closeErr
					return
				}
				if int64(len(got)) != meta.Size {
					errCh <- errors.New("size mismatch")
					return
				}
				if _, err := d.Evict(1 << 20); err != nil {
					errCh <- err
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestReady(t *testing.T) {
	d, _ := openClock(t, time.Unix(0, 0))
	if err := d.Ready(); err != nil {
		t.Fatal(err)
	}
}
