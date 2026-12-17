package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"log/slog"

	"github.com/CoderPush/turborepo-cache/internal/auth"
	"github.com/CoderPush/turborepo-cache/internal/storage"
	"github.com/CoderPush/turborepo-cache/internal/storage/disk"
)

const (
	mainToken   = "main-token"
	sharedToken = "shared-token"
	hashOK      = "abc123def456"
)

type testEnv struct {
	srv  *httptest.Server
	api  *Server
	disk *disk.Disk
	logs *bytes.Buffer
	clk  *lockedClock
}

type lockedClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *lockedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *lockedClock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newEnv(t *testing.T, opts Options) *testEnv {
	t.Helper()
	if opts.MaxArtifactBytes == 0 {
		opts.MaxArtifactBytes = 1 << 20
	}
	var logs bytes.Buffer
	clk := &lockedClock{t: time.Unix(1_700_000_000, 0)}
	store, err := disk.Open(t.TempDir(), disk.WithClock(clk.Now))
	if err != nil {
		t.Fatal(err)
	}
	authn, err := auth.New(mainToken, sharedToken)
	if err != nil {
		t.Fatal(err)
	}
	api := New(store, authn, opts, slog.New(slog.NewJSONHandler(&logs, nil)))
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)
	return &testEnv{srv: srv, api: api, disk: store, logs: &logs, clk: clk}
}

func call(t *testing.T, base, method, path, token string, body []byte, hdr map[string]string) (int, http.Header, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, base+path, r)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(res.Body)
	cerr := res.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if cerr != nil {
		t.Fatal(cerr)
	}
	return res.StatusCode, res.Header, b
}

func signed(extra map[string]string) map[string]string {
	h := map[string]string{
		"x-artifact-tag":      "dGFn",
		"x-artifact-duration": "15",
		"Content-Type":        "application/octet-stream",
	}
	for k, v := range extra {
		h[k] = v
	}
	return h
}

func TestHealthzAndStatus(t *testing.T) {
	env := newEnv(t, Options{MaxBytes: -1, RequireTag: true})
	status, _, body := call(t, env.srv.URL, http.MethodGet, "/healthz", "", nil, nil)
	if status != http.StatusOK || !bytes.Contains(body, []byte(`"status":"ok"`)) {
		t.Fatalf("healthz %d %s", status, body)
	}
	status, _, body = call(t, env.srv.URL, http.MethodGet, "/v8/artifacts/status", "", nil, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("status without token %d %s", status, body)
	}
	status, _, body = call(t, env.srv.URL, http.MethodGet, "/v8/artifacts/status?teamId=team_123&slug=acme", mainToken, nil, nil)
	if status != http.StatusOK {
		t.Fatalf("status %d %s", status, body)
	}
	var got map[string]string
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got["status"] != "enabled" {
		t.Fatalf("status body %s", body)
	}
	status, _, body = call(t, env.srv.URL, http.MethodGet, "/v8/artifacts/status?slug="+strings.Repeat("a", 300), mainToken, nil, nil)
	if status != http.StatusBadRequest {
		t.Fatalf("long slug %d %s", status, body)
	}
}

func TestPutGetHeadRoundTrip(t *testing.T) {
	env := newEnv(t, Options{MaxBytes: -1, RequireTag: true})
	payload := []byte("gzip-tarball-bytes")
	path := "/v8/artifacts/" + hashOK + "?teamId=team_123&slug=acme"
	status, _, body := call(t, env.srv.URL, http.MethodPut, path, mainToken, payload, signed(map[string]string{
		"x-artifact-sha":        "abcdef",
		"x-artifact-dirty-hash": "aabbcc",
	}))
	if status != http.StatusOK {
		t.Fatalf("put %d %s", status, body)
	}
	var uploaded struct {
		URLs []string `json:"urls"`
	}
	if err := json.Unmarshal(body, &uploaded); err != nil {
		t.Fatal(err)
	}
	if uploaded.URLs == nil {
		t.Fatalf("urls missing: %s", body)
	}

	status, hdr, body := call(t, env.srv.URL, http.MethodGet, path, mainToken, nil, nil)
	if status != http.StatusOK {
		t.Fatalf("get %d %s", status, body)
	}
	if !bytes.Equal(body, payload) {
		t.Fatalf("body %q", body)
	}
	if hdr.Get("Content-Length") != strconv.Itoa(len(payload)) {
		t.Fatalf("content-length %q", hdr.Get("Content-Length"))
	}
	if hdr.Get("x-artifact-duration") != "15" || hdr.Get("x-artifact-tag") != "dGFn" {
		t.Fatalf("headers duration=%q tag=%q", hdr.Get("x-artifact-duration"), hdr.Get("x-artifact-tag"))
	}
	if hdr.Get("x-artifact-sha") != "abcdef" || hdr.Get("x-artifact-dirty-hash") != "aabbcc" {
		t.Fatalf("sha=%q dirty=%q", hdr.Get("x-artifact-sha"), hdr.Get("x-artifact-dirty-hash"))
	}
	if !hasLog(env.logs, `"op":"get"`, `"result":"hit"`, `"area":"main"`, `"role":"main"`) {
		t.Fatalf("logs %s", env.logs.String())
	}

	status, hdr, body = call(t, env.srv.URL, http.MethodHead, path, mainToken, nil, nil)
	if status != http.StatusOK {
		t.Fatalf("head %d %s", status, body)
	}
	if len(body) != 0 {
		t.Fatalf("head body %q", body)
	}
	if hdr.Get("Content-Length") != strconv.Itoa(len(payload)) || hdr.Get("x-artifact-tag") != "dGFn" || hdr.Get("x-artifact-duration") != "15" {
		t.Fatalf("head headers %v", hdr)
	}
}

func TestAuthAndTagAndHash(t *testing.T) {
	env := newEnv(t, Options{MaxBytes: -1, RequireTag: true})
	path := "/v8/artifacts/" + hashOK
	status, _, body := call(t, env.srv.URL, http.MethodPut, path, "", []byte("x"), signed(nil))
	if status != http.StatusUnauthorized {
		t.Fatalf("missing token %d %s", status, body)
	}
	status, _, body = call(t, env.srv.URL, http.MethodPut, path, "nope", []byte("x"), signed(nil))
	if status != http.StatusUnauthorized {
		t.Fatalf("bad token %d %s", status, body)
	}
	status, _, body = call(t, env.srv.URL, http.MethodPut, path, mainToken, []byte("x"), map[string]string{"Content-Type": "application/octet-stream"})
	if status != http.StatusBadRequest || !bytes.Contains(body, []byte("x-artifact-tag")) {
		t.Fatalf("missing tag %d %s", status, body)
	}
	status, _, _ = call(t, env.srv.URL, http.MethodGet, path, mainToken, nil, nil)
	if status != http.StatusNotFound {
		t.Fatalf("stored untagged artifact, get %d", status)
	}
	status, _, body = call(t, env.srv.URL, http.MethodPut, path, mainToken, []byte("x"), signed(map[string]string{
		"x-artifact-duration": "-1",
	}))
	if status != http.StatusBadRequest {
		t.Fatalf("negative duration %d %s", status, body)
	}
	status, _, body = call(t, env.srv.URL, http.MethodPut, path, mainToken, []byte("x"), signed(map[string]string{
		"x-artifact-duration": "nope",
	}))
	if status != http.StatusBadRequest {
		t.Fatalf("bad duration %d %s", status, body)
	}
	status, _, body = call(t, env.srv.URL, http.MethodPut, path, mainToken, []byte("x"), signed(map[string]string{
		"x-artifact-tag": strings.Repeat("a", 601),
	}))
	if status != http.StatusBadRequest {
		t.Fatalf("long tag %d %s", status, body)
	}
	for _, hash := range []string{"zzzz", "abcd..", "ABC-123"} {
		status, _, body = call(t, env.srv.URL, http.MethodPut, "/v8/artifacts/"+hash, mainToken, []byte("x"), signed(nil))
		if status != http.StatusBadRequest {
			t.Fatalf("hash %s put %d %s", hash, status, body)
		}
		status, _, body = call(t, env.srv.URL, http.MethodGet, "/v8/artifacts/"+hash, mainToken, nil, nil)
		if status != http.StatusBadRequest {
			t.Fatalf("hash %s get %d %s", hash, status, body)
		}
	}
	status, _, body = call(t, env.srv.URL, http.MethodGet, "/v8/artifacts/..%2F..%2Fetc%2Fpasswd", mainToken, nil, nil)
	if status != http.StatusBadRequest && status != http.StatusNotFound {
		t.Fatalf("traversal %d %s", status, body)
	}
	if bytes.Contains(body, []byte("root:")) {
		t.Fatalf("traversal returned file contents: %s", body)
	}
}

func TestTagOptionalAndSizeLimit(t *testing.T) {
	env := newEnv(t, Options{MaxArtifactBytes: 4, MaxBytes: -1, RequireTag: false})
	path := "/v8/artifacts/" + hashOK
	status, _, body := call(t, env.srv.URL, http.MethodPut, path, mainToken, []byte("hello"), nil)
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize %d %s", status, body)
	}
	status, _, _ = call(t, env.srv.URL, http.MethodGet, path, mainToken, nil, nil)
	if status != http.StatusNotFound {
		t.Fatalf("oversize artifact stored, get %d", status)
	}
	status, _, body = call(t, env.srv.URL, http.MethodPut, path, mainToken, []byte("hey"), nil)
	if status != http.StatusOK {
		t.Fatalf("put %d %s", status, body)
	}
	var hdr http.Header
	status, hdr, body = call(t, env.srv.URL, http.MethodGet, path, mainToken, nil, nil)
	if status != http.StatusOK || string(body) != "hey" {
		t.Fatalf("get %d %q", status, body)
	}
	if hdr.Get("x-artifact-tag") != "" {
		t.Fatalf("unexpected tag %q", hdr.Get("x-artifact-tag"))
	}
	if hdr.Get("x-artifact-duration") != "0" {
		t.Fatalf("duration %q", hdr.Get("x-artifact-duration"))
	}

	// Declared Content-Length above the cap is rejected before the body is stored.
	req := httptest.NewRequest(http.MethodPut, path, strings.NewReader("x"))
	req.Header.Set("Authorization", "Bearer "+mainToken)
	req.ContentLength = 1 << 30
	rr := httptest.NewRecorder()
	env.api.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("declared length %d %s", rr.Code, rr.Body.String())
	}
	status, _, body = call(t, env.srv.URL, http.MethodGet, path, mainToken, nil, nil)
	if status != http.StatusOK || string(body) != "hey" {
		t.Fatalf("declared-length put replaced artifact: %d %q", status, body)
	}
}

func TestAreas(t *testing.T) {
	env := newEnv(t, Options{MaxBytes: -1, RequireTag: true})
	mainOnly := "111aaa"
	sharedOnly := "222bbb"
	both := "333ccc"
	hdr := signed(nil)

	status, _, body := call(t, env.srv.URL, http.MethodPut, "/v8/artifacts/"+mainOnly, mainToken, []byte("from-main"), hdr)
	if status != http.StatusOK {
		t.Fatalf("main put %d %s", status, body)
	}
	env.logs.Reset()
	status, _, body = call(t, env.srv.URL, http.MethodGet, "/v8/artifacts/"+mainOnly, sharedToken, nil, nil)
	if status != http.StatusOK || string(body) != "from-main" {
		t.Fatalf("shared fallback %d %q", status, body)
	}
	if !hasLog(env.logs, `"op":"get"`, `"result":"miss"`, `"role":"shared"`, `"area":"shared"`) {
		t.Fatalf("missing shared miss: %s", env.logs.String())
	}
	if !hasLog(env.logs, `"op":"get"`, `"result":"hit"`, `"role":"shared"`, `"area":"main"`) {
		t.Fatalf("missing main fallback hit: %s", env.logs.String())
	}

	status, _, body = call(t, env.srv.URL, http.MethodPut, "/v8/artifacts/"+sharedOnly, sharedToken, []byte("from-shared"), hdr)
	if status != http.StatusOK {
		t.Fatalf("shared put %d %s", status, body)
	}
	if !hasLog(env.logs, `"op":"put"`, `"result":"write"`, `"role":"shared"`, `"area":"shared"`) {
		t.Fatalf("shared write log: %s", env.logs.String())
	}
	env.logs.Reset()
	status, _, body = call(t, env.srv.URL, http.MethodGet, "/v8/artifacts/"+sharedOnly, mainToken, nil, nil)
	if status != http.StatusNotFound {
		t.Fatalf("main saw shared artifact %d %q", status, body)
	}
	if hasLog(env.logs, `"result":"hit"`) {
		t.Fatalf("main hit a shared artifact: %s", env.logs.String())
	}
	if !hasLog(env.logs, `"result":"miss"`, `"role":"main"`, `"area":"main"`) {
		t.Fatalf("main miss log: %s", env.logs.String())
	}
	status, _, body = call(t, env.srv.URL, http.MethodGet, "/v8/artifacts/"+sharedOnly, sharedToken, nil, nil)
	if status != http.StatusOK || string(body) != "from-shared" {
		t.Fatalf("shared read own %d %q", status, body)
	}

	status, _, body = call(t, env.srv.URL, http.MethodPut, "/v8/artifacts/"+both, mainToken, []byte("MAIN"), hdr)
	if status != http.StatusOK {
		t.Fatal(body)
	}
	status, _, body = call(t, env.srv.URL, http.MethodPut, "/v8/artifacts/"+both, sharedToken, []byte("SHARED"), hdr)
	if status != http.StatusOK {
		t.Fatal(body)
	}
	_, _, body = call(t, env.srv.URL, http.MethodGet, "/v8/artifacts/"+both, sharedToken, nil, nil)
	if string(body) != "SHARED" {
		t.Fatalf("shared preferred %q", body)
	}
	_, _, body = call(t, env.srv.URL, http.MethodGet, "/v8/artifacts/"+both, mainToken, nil, nil)
	if string(body) != "MAIN" {
		t.Fatalf("main saw %q", body)
	}
}

func TestQueryAndEvents(t *testing.T) {
	env := newEnv(t, Options{MaxBytes: -1, RequireTag: true})
	path := "/v8/artifacts/" + hashOK + "?slug=acme"
	status, _, body := call(t, env.srv.URL, http.MethodPut, path, mainToken, []byte("payload"), signed(map[string]string{
		"x-artifact-sha": "abc123",
	}))
	if status != http.StatusOK {
		t.Fatalf("put %d %s", status, body)
	}
	query := []byte(`{"hashes":["` + hashOK + `","deadbeef","` + hashOK + `"]}`)
	status, _, body = call(t, env.srv.URL, http.MethodPost, "/v8/artifacts?teamId=team_9&slug=acme", sharedToken, query, map[string]string{"Content-Type": "application/json"})
	if status != http.StatusOK {
		t.Fatalf("query %d %s", status, body)
	}
	var got map[string]*struct {
		Size           int64  `json:"size"`
		TaskDurationMs int64  `json:"taskDurationMs"`
		Tag            string `json:"tag"`
		SHA            string `json:"sha"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	hit := got[hashOK]
	if hit == nil || hit.Size != 7 || hit.TaskDurationMs != 15 || hit.Tag != "dGFn" || hit.SHA != "abc123" {
		t.Fatalf("hit %+v body %s", hit, body)
	}
	if _, ok := got["deadbeef"]; !ok || got["deadbeef"] != nil {
		t.Fatalf("miss entry %#v body %s", got["deadbeef"], body)
	}
	if !hasLog(env.logs, `"op":"query"`, `"result":"hit"`, `"role":"shared"`, `"area":"main"`) {
		t.Fatalf("query hit log: %s", env.logs.String())
	}
	if !hasLog(env.logs, `"op":"query"`, `"result":"miss"`, `"area":"main"`) {
		t.Fatalf("query miss log: %s", env.logs.String())
	}

	status, _, body = call(t, env.srv.URL, http.MethodPost, "/v8/artifacts", "", query, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("query auth %d %s", status, body)
	}
	status, _, body = call(t, env.srv.URL, http.MethodPost, "/v8/artifacts", mainToken, []byte(`{"hashes":["../x"]}`), nil)
	if status != http.StatusBadRequest {
		t.Fatalf("bad query hash %d %s", status, body)
	}
	status, _, body = call(t, env.srv.URL, http.MethodPost, "/v8/artifacts", mainToken, []byte(`{}`), nil)
	if status != http.StatusBadRequest {
		t.Fatalf("missing hashes %d %s", status, body)
	}

	events := []byte(`[{"sessionId":"s","source":"REMOTE","event":"HIT","hash":"` + hashOK + `","duration":15}]`)
	status, _, body = call(t, env.srv.URL, http.MethodPost, "/v8/artifacts/events?slug=acme", mainToken, events, nil)
	if status != http.StatusOK {
		t.Fatalf("events %d %s", status, body)
	}
	status, _, body = call(t, env.srv.URL, http.MethodPost, "/v8/artifacts/events", sharedToken, []byte("not-json"), nil)
	if status != http.StatusOK {
		t.Fatalf("ignored events %d %s", status, body)
	}
	status, _, _ = call(t, env.srv.URL, http.MethodPost, "/v8/artifacts/events", "", events, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("events auth %d", status)
	}
	status, _, body = call(t, env.srv.URL, http.MethodPost, "/v8/artifacts/events", mainToken, bytes.Repeat([]byte("a"), maxJSONBytes+2), nil)
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("big events %d %s", status, body)
	}
}

func TestEvictOldestOnPut(t *testing.T) {
	env := newEnv(t, Options{MaxArtifactBytes: 10000, MaxBytes: 2500, RequireTag: true})
	oldHash := "aaa111"
	newHash := "bbb222"
	body := bytes.Repeat([]byte("z"), 2000)
	status, _, resp := call(t, env.srv.URL, http.MethodPut, "/v8/artifacts/"+oldHash, mainToken, body, signed(nil))
	if status != http.StatusOK {
		t.Fatalf("old put %d %s", status, resp)
	}
	env.clk.Add(time.Minute)
	status, _, resp = call(t, env.srv.URL, http.MethodPut, "/v8/artifacts/"+newHash, sharedToken, body, signed(nil))
	if status != http.StatusOK {
		t.Fatalf("new put %d %s", status, resp)
	}
	status, _, _ = call(t, env.srv.URL, http.MethodGet, "/v8/artifacts/"+oldHash, mainToken, nil, nil)
	if status != http.StatusNotFound {
		t.Fatalf("old artifact survived eviction: %d", status)
	}
	status, _, resp = call(t, env.srv.URL, http.MethodGet, "/v8/artifacts/"+newHash, sharedToken, nil, nil)
	if status != http.StatusOK || !bytes.Equal(resp, body) {
		t.Fatalf("new artifact %d %d bytes", status, len(resp))
	}
	if !hasLog(env.logs, `"msg":"evict"`, `"removed":1`) {
		t.Fatalf("evict log: %s", env.logs.String())
	}
}

func TestRunEvictionTick(t *testing.T) {
	env := newEnv(t, Options{MaxArtifactBytes: 10000, MaxBytes: 0, RequireTag: true})
	// A cap of 0 cannot hold the prefix plus a body, so the put is rejected.
	// Seed directly, then let one eviction tick remove it.
	if _, err := env.disk.Put(storage.AreaMain, hashOK, bytes.NewReader([]byte("seed")), storage.Meta{Tag: "dGFn"}); err != nil {
		t.Fatal(err)
	}
	ticks := make(chan time.Time, 1)
	ticks <- time.Unix(0, 0)
	close(ticks)
	env.api.RunEviction(context.Background(), ticks)
	_, err := env.disk.Stat(storage.AreaMain, hashOK)
	if !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("stat after tick: %v", err)
	}
}

func hasLog(buf *bytes.Buffer, parts ...string) bool {
	for _, line := range bytes.Split(buf.Bytes(), []byte("\n")) {
		ok := len(line) > 0
		for _, part := range parts {
			if !bytes.Contains(line, []byte(part)) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}
