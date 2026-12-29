package transcript

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeCloud answers as Azure's and Google's storage do, over one set of objects.
type fakeCloud struct {
	mu      sync.Mutex
	objects map[string]string
	kinds   map[string]string // Azure's
	sent    int               // bytes that went up
	refuse  func(r *http.Request) int
	lose    int // answers to appends that are lost after the bytes landed
}

func (f *fakeCloud) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	answer := func(status int, body string, header ...string) (*http.Response, error) {
		response := &http.Response{StatusCode: status, Status: strconv.Itoa(status) + " " + http.StatusText(status), Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}
		for i := 0; i+1 < len(header); i += 2 {
			response.Header.Set(header[i], header[i+1])
		}
		return response, nil
	}
	if f.refuse != nil {
		if status := f.refuse(r); status != 0 {
			return answer(status, "refused")
		}
	}
	if strings.HasSuffix(r.URL.Host, "googleapis.com") || strings.Contains(r.URL.Host, "metadata") {
		return f.google(r, body, answer)
	}
	return f.azure(r, body, answer)
}

type answerer func(status int, body string, header ...string) (*http.Response, error)

func (f *fakeCloud) google(r *http.Request, body []byte, answer answerer) (*http.Response, error) {
	query := r.URL.Query()
	name, _ := url.PathUnescape(r.URL.EscapedPath()[strings.LastIndex(r.URL.EscapedPath(), "/")+1:])
	content, there := f.objects[name]
	switch {
	case strings.Contains(r.URL.Host, "metadata"):
		return answer(200, `{"access_token":"t","expires_in":3600}`)
	case r.Header.Get("Authorization") != "Bearer t":
		return answer(401, "")
	case r.Method == http.MethodPost:
		return answer(200, "", "Location", "https://storage.googleapis.com/session/"+url.PathEscape(query.Get("name")))
	case r.Method == http.MethodPut:
		f.objects[name] = string(body)
		f.sent += len(body)
		return answer(200, "{}")
	case query.Has("prefix"):
		var items []map[string]string
		for name := range f.objects {
			if strings.HasPrefix(name, query.Get("prefix")) {
				items = append(items, map[string]string{"name": name})
			}
		}
		list, _ := json.Marshal(map[string]any{"items": items})
		return answer(200, string(list))
	case !there:
		return answer(404, "")
	case r.Method == http.MethodDelete:
		delete(f.objects, name)
		return answer(204, "")
	case query.Get("alt") == "media":
		return answer(206, content[:rangeEnd(r.Header.Get("Range"), len(content))])
	}
	return answer(200, fmt.Sprintf(`{"size":"%d"}`, len(content)))
}

func rangeEnd(spec string, size int) int {
	var last int
	_, _ = fmt.Sscanf(spec, "bytes=0-%d", &last)
	return min(last+1, size)
}

func (f *fakeCloud) azure(r *http.Request, body []byte, answer answerer) (*http.Response, error) {
	query := r.URL.Query()
	name := strings.TrimPrefix(r.URL.Path, "/transcripts/")
	content, there := f.objects[name]
	switch {
	case !strings.HasPrefix(r.Header.Get("Authorization"), "SharedKey account:"):
		return answer(403, "")
	case query.Get("comp") == "list":
		list := "<EnumerationResults><Blobs>"
		for name := range f.objects {
			if strings.HasPrefix(name, query.Get("prefix")) {
				list += "<Blob><Name>" + name + "</Name></Blob>"
			}
		}
		return answer(200, list+"</Blobs></EnumerationResults>")
	case r.Method == http.MethodPut && query.Get("comp") == "appendblock":
		if f.kinds[name] != "AppendBlob" {
			return answer(409, "InvalidBlobType")
		}
		if r.Header.Get("x-ms-blob-condition-appendpos") != strconv.Itoa(len(content)) {
			return answer(412, "AppendPositionConditionNotMet")
		}
		f.objects[name] = content + string(body)
		f.sent += len(body)
		if f.lose > 0 {
			f.lose--
			return answer(500, "")
		}
		return answer(201, "")
	case r.Method == http.MethodPut:
		if kind := r.Header.Get("x-ms-blob-type"); there && f.kinds[name] != kind {
			return answer(409, "InvalidBlobType")
		}
		f.objects[name], f.kinds[name] = "", r.Header.Get("x-ms-blob-type")
		return answer(201, "")
	case !there:
		return answer(404, "")
	case r.Method == http.MethodDelete:
		delete(f.objects, name)
		return answer(202, "")
	case r.Method == http.MethodHead:
		return answer(200, "", "Content-Length", strconv.Itoa(len(content)), "x-ms-blob-type", f.kinds[name])
	}
	return answer(206, content[:rangeEnd(r.Header.Get("x-ms-range"), len(content))])
}

// holds is what the objects whose names begin so hold together.
func (f *fakeCloud) holds(prefix string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var all []string
	for name, content := range f.objects {
		if strings.HasPrefix(name, prefix) {
			all = append(all, content)
		}
	}
	slices.Sort(all)
	return strings.Join(all, "")
}

// spool is a folder of transcripts whose files are as old as a test says.
type spool struct {
	t   *testing.T
	dir string
}

func (s spool) write(name, content string, age time.Duration) string {
	s.t.Helper()
	path := filepath.Join(s.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		s.t.Fatal(err)
	}
	at := time.Now().Add(-age)
	if err := os.Chtimes(path, at, at); err != nil {
		s.t.Fatal(err)
	}
	return path
}

func isThere(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// eachCloud runs a test against both, with a new folder and a cloud that knows nothing yet.
func eachCloud(t *testing.T, run func(t *testing.T, fake *fakeCloud, cloud Cloud, spool spool)) {
	for _, which := range []string{"Azure", "Google"} {
		t.Run(which, func(t *testing.T) {
			fake := &fakeCloud{objects: map[string]string{}, kinds: map[string]string{}}
			run(t, fake, cloudAt(t, which, fake), spool{t, t.TempDir()})
		})
	}
}

func cloudAt(t *testing.T, which string, fake *fakeCloud) Cloud {
	t.Helper()
	client := &http.Client{Transport: fake}
	if which == "Google" {
		cloud, err := NewGCSBucket("gs://transcripts/host")
		if err != nil {
			t.Fatal(err)
		}
		cloud.(*gcsBucket).client = client
		return cloud
	}
	cloud, err := NewAzureBlobClient(AzureBlobClientConfig{
		Destination: "https://account.blob.core.windows.net/transcripts/host", AccountKey: "a2V5", MaxBytesPerSecond: -1, Client: client,
		Backoff: func(int) time.Duration { return 0 },
	})
	if err != nil {
		t.Fatal(err)
	}
	return cloud
}

func pass(t *testing.T, copier *Copier) {
	t.Helper()
	if err := copier.SyncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// docs/production.md promises that a file is deleted here only once the cloud has it. Until 2026-12-29 the first part of a chat
// that went on after that was lost in Azure, and Google's copy was not looked at before the file went.
func TestAChatsLifeIsWholeInTheCloud(t *testing.T) {
	eachCloud(t, func(t *testing.T, fake *fakeCloud, cloud Cloud, spool spool) {
		const name = "by-agent/claude/by-session/chat.jsonl"
		copier := NewCopier(CopierConfig{Dir: spool.dir, Clouds: []Cloud{cloud}, Retention: 24 * time.Hour})
		first := "{\"at\":1}\n{\"at\":2}\n"
		spool.write(name, "{\"at\":1}\n", time.Hour)
		pass(t, copier)
		path := spool.write(name, first, time.Hour)
		pass(t, copier)
		if got := fake.holds("host/"); got != first || !isThere(path) {
			t.Fatalf("the cloud holds %q, the file is here: %v", got, isThere(path))
		}

		// The daemon is off for two days in which the chat went on, and the cloud refuses the first tries.
		whole := first + "{\"at\":3}\n"
		spool.write(name, whole, 48*time.Hour)
		copier = NewCopier(copier.CopierConfig)
		fake.refuse = func(r *http.Request) int {
			if r.Method == http.MethodPut {
				return 503
			}
			return 0
		}
		if err := copier.SyncOnce(t.Context()); err == nil || !isThere(path) {
			t.Fatalf("the cloud took nothing: error %v, the file is here: %v", err, isThere(path))
		}
		fake.refuse = nil
		pass(t, copier)
		if got := fake.holds("host/"); got != whole || isThere(path) {
			t.Fatalf("the cloud holds %q, the file is here: %v", got, isThere(path))
		}

		// It goes on again, in a new file: shorter than the old one at first, then longer.
		for _, resumed := range []string{"{\"at\":5}\n", "{\"at\":5}\n{\"at\":6}\n{\"at\":7}\n{\"at\":8}\n"} {
			spool.write(name, resumed, time.Hour)
			pass(t, copier)
			if got := fake.holds("host/"); got != whole+resumed {
				t.Fatalf("the cloud holds %q, want %q", got, whole+resumed)
			}
		}
		again := fake.holds("host/")
		spool.write(name, strings.TrimPrefix(again, whole), 48*time.Hour)
		pass(t, NewCopier(copier.CopierConfig))
		if got := fake.holds("host/"); got != again || isThere(path) {
			t.Fatalf("the cloud holds %q, want %q; the file is here: %v", got, again, isThere(path))
		}
	})
}

// A chat that was quiet for days goes on while the clouds are asked whether they have it.
func TestAFileThatIsWrittenToWhileItIsBeingDeletedStays(t *testing.T) {
	eachCloud(t, func(t *testing.T, fake *fakeCloud, cloud Cloud, spool spool) {
		const old, more = "{\"at\":1}\n", "{\"at\":2}\n"
		path := spool.write("chat.jsonl", old, 48*time.Hour)
		wrote := false
		fake.refuse = func(*http.Request) int { // each request comes by here
			if fake.objects["host/chat.jsonl"] == old && !wrote {
				wrote = true
				spool.write("chat.jsonl", old+more, 0)
			}
			return 0
		}
		copier := NewCopier(CopierConfig{Dir: spool.dir, Clouds: []Cloud{cloud}, Retention: 24 * time.Hour})
		pass(t, copier)
		if here, err := os.ReadFile(path); !wrote || string(here) != old+more {
			t.Fatalf("written to: %v; the file holds %q, %v", wrote, here, err)
		}
		spool.write("chat.jsonl", old+more, 48*time.Hour)
		pass(t, copier)
		if got := fake.holds("host/"); got != old+more || isThere(path) {
			t.Errorf("the cloud holds %q, the file is here: %v", got, isThere(path))
		}
	})
}

// Two clouds are set, and one of them is behind.
func TestAFileGoesOnlyWhenEveryCloudHasIt(t *testing.T) {
	azure, google := &fakeCloud{objects: map[string]string{}, kinds: map[string]string{}}, &fakeCloud{objects: map[string]string{}}
	google.refuse = func(*http.Request) int { return 503 }
	files := spool{t, t.TempDir()}
	path := files.write("chat.jsonl", "{}\n", 48*time.Hour)
	copier := NewCopier(CopierConfig{Dir: files.dir, Clouds: []Cloud{cloudAt(t, "Azure", azure), cloudAt(t, "Google", google)}, Retention: time.Hour})
	if err := copier.SyncOnce(t.Context()); err == nil || !isThere(path) || azure.holds("host/") != "{}\n" {
		t.Fatalf("error %v, the file is here: %v, Azure holds %q", err, isThere(path), azure.holds("host/"))
	}
	google.refuse = nil
	pass(t, copier)
	if isThere(path) || google.holds("host/") != "{}\n" {
		t.Fatalf("the file is here: %v, Google holds %q", isThere(path), google.holds("host/"))
	}
}

func TestOneFileThatIsRefusedHoldsUpNoOther(t *testing.T) {
	eachCloud(t, func(t *testing.T, fake *fakeCloud, cloud Cloud, spool spool) {
		bad := spool.write("a-bad.jsonl", "{\"bad\":1}\n", 48*time.Hour)
		good := spool.write("b-good.jsonl", "{\"good\":1}\n", 47*time.Hour)
		live := spool.write("c-live.jsonl", "{\"live\":1}\n", 0)
		fake.refuse = func(r *http.Request) int {
			if strings.Contains(r.URL.String(), "a-bad") {
				return 403
			}
			return 0
		}
		copier := NewCopier(CopierConfig{Dir: spool.dir, Clouds: []Cloud{cloud}, MaxBytes: 1})
		if err := copier.SyncOnce(t.Context()); err == nil {
			t.Error("the refused file is not reported")
		}
		if got := fake.holds("host/"); got != "{\"good\":1}\n" || isThere(good) || !isThere(bad) || !isThere(live) {
			t.Errorf("the cloud holds %q; here are bad %v, good %v, live %v", got, isThere(bad), isThere(good), isThere(live))
		}
	})
}

// A tenant that is deleted takes the copies along, and nobody else's.
func TestForgetDeletesAFolderAndNothingElse(t *testing.T) {
	eachCloud(t, func(t *testing.T, fake *fakeCloud, cloud Cloud, spool spool) {
		for _, name := range []string{"tenants/a/chat.jsonl", "tenants/ab/chat.jsonl", "by-agent/chat.jsonl"} {
			spool.write(name, "{\"in\":\""+name+"\"}\n", time.Hour)
		}
		copier := NewCopier(CopierConfig{Dir: spool.dir, Clouds: []Cloud{cloud}})
		pass(t, copier)
		if err := copier.Forget(t.Context(), "tenants/a"); err != nil {
			t.Fatal(err)
		}
		if fake.holds("host/tenants/a/") != "" || fake.holds("host/tenants/ab/") == "" || fake.holds("host/by-agent/") == "" {
			t.Errorf("left: %q", fake.holds(""))
		}
	})
}

// Each byte goes up once: Azure answered 503 for hours when whole files of gigabytes went up each time.
func TestAzureGetsEachByteOnce(t *testing.T) {
	fake := &fakeCloud{objects: map[string]string{}, kinds: map[string]string{}}
	files := spool{t, t.TempDir()}
	copier := NewCopier(CopierConfig{Dir: files.dir, Clouds: []Cloud{cloudAt(t, "Azure", fake)}})
	content := strings.Repeat("{\"n\":1}\n", 700_000) // more than one block
	files.write("chat.jsonl", content[:len(content)/2], time.Hour)
	pass(t, copier)
	fake.lose = 1 // the bytes land and the answer does not come back
	files.write("chat.jsonl", content, time.Hour)
	pass(t, copier)
	pass(t, copier)
	if fake.holds("") != content || fake.sent != len(content) {
		t.Errorf("Azure holds %d bytes and was sent %d, want %d", len(fake.holds("")), fake.sent, len(content))
	}
}

// What stands under a file's name and is no copy of it is left alone, and the file still goes up.
func TestAzureLeavesABlobOfSomebodyElse(t *testing.T) {
	fake := &fakeCloud{objects: map[string]string{"host/chat.jsonl": "an older uploader's"}, kinds: map[string]string{"host/chat.jsonl": "BlockBlob"}}
	files := spool{t, t.TempDir()}
	path := files.write("chat.jsonl", "{}\n", 48*time.Hour)
	pass(t, NewCopier(CopierConfig{Dir: files.dir, Clouds: []Cloud{cloudAt(t, "Azure", fake)}, Retention: time.Hour}))
	if fake.objects["host/chat.jsonl"] != "an older uploader's" || !strings.Contains(fake.holds(""), "{}\n") || isThere(path) {
		t.Errorf("Azure holds %q, the file is here: %v", fake.holds(""), isThere(path))
	}
}

// With a long queue a pass ends by its time every few minutes. That is no failure, and would bury those that are.
func TestAPassThatUsesUpItsTimeIsNoFailure(t *testing.T) {
	eachCloud(t, func(t *testing.T, fake *fakeCloud, cloud Cloud, spool spool) {
		spool.write("a.jsonl", "{}\n", time.Hour)
		copier := NewCopier(CopierConfig{Dir: spool.dir, Clouds: []Cloud{endless{cloud}}, Timeout: time.Millisecond})
		if err := copier.SyncOnce(t.Context()); err != nil {
			t.Errorf("the pass says %v", err)
		}
		ended, cancel := context.WithCancel(t.Context())
		cancel()
		if err := copier.SyncOnce(ended); !errors.Is(err, context.Canceled) {
			t.Errorf("a pass that the daemon ends says %v", err)
		}
	})
}

type endless struct{ Cloud }

func (endless) extend(ctx context.Context, _ string, _ *os.File, _, _ int64) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestUploadPacerSpreadsBytesOverTime(t *testing.T) {
	now := time.Unix(0, 0)
	var waits []time.Duration
	pacer := newUploadPacer(1024,
		func(_ context.Context, wait time.Duration) error {
			waits = append(waits, wait)
			now = now.Add(wait)
			return nil
		},
		func() time.Time { return now })

	// The first reservation is free; the next one waits for the first to drain.
	if err := pacer.reserve(context.Background(), 1024); err != nil {
		t.Fatal(err)
	}
	if len(waits) != 0 {
		t.Fatalf("waits = %v, want the first block to go straight out", waits)
	}
	if err := pacer.reserve(context.Background(), 512); err != nil {
		t.Fatal(err)
	}
	if len(waits) != 1 || waits[0] != time.Second {
		t.Fatalf("waits = %v, want one second for 1024 bytes at 1024 B/s", waits)
	}

	// A negative cap disables pacing entirely, and a nil pacer never waits.
	if newUploadPacer(-1, nil, nil) != nil {
		t.Fatal("a negative cap did not disable pacing")
	}
	var absent *uploadPacer
	if err := absent.reserve(context.Background(), 1<<20); err != nil {
		t.Fatal(err)
	}
}
