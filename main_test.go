package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngestgo"
)

type cancelClient struct {
	inngestgo.Client
	statuses []int
	all      int
}

func (c *cancelClient) Send(ctx context.Context, value any) (string, error) {
	e := value.(inngestgo.Event)
	if e.Name == cancelAllEvent {
		c.all++
		return "ok", nil
	}
	if e.Name != cancelEvent {
		return "", errors.New("wrong event name")
	}
	c.statuses = append(c.statuses, e.Data["status"].(int))
	return "ok", nil
}

func TestCancelTasks(t *testing.T) {
	t.Chdir(t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true,"result":{"message_id":500}}`))
	}))
	defer srv.Close()
	oldURL, oldToken, oldClient := apiURL, token, client
	apiURL, token = srv.URL, "test"
	fake := &cancelClient{}
	client = fake
	defer func() { apiURL, token, client = oldURL, oldToken, oldClient }()
	mu.Lock()
	tasks = map[int]queuedJob{
		1: {M: &message{MessageID: 1}, A: &media{FileName: "one"}, Status: 101},
		2: {M: &message{MessageID: 2}, A: &media{FileName: "two"}, Status: 102},
	}
	waiting = map[int]string{1: "one", 2: "two"}
	queued = map[int]queuedJob{}
	failed, origin, done = map[int]job{}, map[int]*message{}, map[string]string{}
	cancelled, cancelCalls, finalizing = map[string]bool{}, map[string]context.CancelFunc{}, map[string]bool{}
	cancelAllAt = 0
	mu.Unlock()
	cancelTasks(1, &message{MessageID: 101})
	if len(fake.statuses) != 1 || fake.statuses[0] != 101 || !cancelled["101/1"] || len(tasks) != 1 {
		t.Fatalf("reply cancellation: events=%v tasks=%v", fake.statuses, tasks)
	}
	cancelTasks(1, nil)
	if fake.all != 1 || len(fake.statuses) != 2 || fake.statuses[1] != 102 || len(tasks) != 0 || len(waiting) != 0 || cancelAllAt == 0 {
		t.Fatalf("all cancellation: events=%v tasks=%v waiting=%v", fake.statuses, tasks, waiting)
	}
}

func TestAPIContextCancellation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	}))
	defer srv.Close()
	defer close(release)
	oldURL, oldToken := apiURL, token
	apiURL, token = srv.URL, "test"
	defer func() { apiURL, token = oldURL, oldToken }()
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- apiContext(ctx, "getFile", url.Values{"file_id": {"test"}}, nil) }()
	<-started
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("getFile error = %v, want context.Canceled", err)
	}
}

func TestUnfinishedTasksSurviveRestart(t *testing.T) {
	t.Chdir(t.TempDir())
	m := &message{MessageID: 42}
	a := &media{FileName: "video.mp4"}
	mu.Lock()
	failed, origin, done = map[int]job{}, map[int]*message{}, map[string]string{}
	tasks = map[int]queuedJob{42: {M: m, A: a, Status: 99, Since: time.Now()}}
	cancelled = map[string]bool{"17/3": true}
	cancelAllAt = 12345
	persist()
	tasks, cancelled, cancelAllAt = map[int]queuedJob{}, map[string]bool{}, 0
	waiting, queued = map[int]string{}, map[int]queuedJob{}
	loadState()
	got := tasks[42]
	wasCancelled := cancelled["17/3"]
	mu.Unlock()
	if got.Status != 99 || got.A.FileName != "video.mp4" || !wasCancelled || cancelAllAt != 12345 {
		t.Fatalf("restored task = %+v, cancelled = %v", got, wasCancelled)
	}
}

func TestCancelAllCutoff(t *testing.T) {
	mu.Lock()
	cancelled = map[string]bool{}
	cancelAllAt = 100
	old := isCancelled(fileEvent{M: &message{}, Status: 1, TS: 99})
	newJob := isCancelled(fileEvent{M: &message{}, Status: 2, TS: 101})
	mu.Unlock()
	if !old || newJob {
		t.Fatalf("cutoff: old=%v new=%v", old, newJob)
	}
}

func TestCancelAllEventStopsExistingTasks(t *testing.T) {
	t.Chdir(t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true,"result":true}`))
	}))
	defer srv.Close()
	oldURL, oldToken := apiURL, token
	apiURL, token = srv.URL, "test"
	defer func() { apiURL, token = oldURL, oldToken }()
	cutoff := time.Now().UnixMilli()
	stopped := false
	mu.Lock()
	tasks = map[int]queuedJob{
		1: {M: &message{MessageID: 1}, A: &media{FileName: "old"}, Status: 101, Since: time.UnixMilli(cutoff - 1000)},
		2: {M: &message{MessageID: 2}, A: &media{FileName: "new"}, Status: 102, Since: time.UnixMilli(cutoff + 1000)},
	}
	waiting = map[int]string{1: "old", 2: "new"}
	queued, cancelled, finalizing = map[int]queuedJob{}, map[string]bool{}, map[string]bool{}
	cancelCalls = map[string]context.CancelFunc{"101/1": func() { stopped = true }}
	mu.Unlock()
	in := inngestgo.Input[struct{}]{}
	in.Event.Timestamp = cutoff
	if _, err := onCancelAll(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if !stopped || !cancelled["101/1"] || cancelled["102/2"] || len(tasks) != 1 || cancelAllAt != cutoff {
		t.Fatalf("cancel event: stopped=%v cancelled=%v tasks=%v cutoff=%d", stopped, cancelled, tasks, cancelAllAt)
	}
}

func TestMove(t *testing.T) {
	d := t.TempDir()
	src, dst := filepath.Join(d, "a"), filepath.Join(d, "b")
	os.WriteFile(src, []byte("data"), 0o600)
	if err := move(src, dst); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "data" {
		t.Fatalf("dst = %q", b)
	}
	if _, err := os.Stat(src); err == nil {
		t.Fatal("src still exists")
	}
	if err := move(filepath.Join(d, "missing"), filepath.Join(d, "c")); err == nil {
		t.Fatal("want error for missing src")
	}
}

func TestSafeName(t *testing.T) {
	for in, want := range map[string]string{"a:b?.mp4": "a_b_.mp4", "ok_ไทย.mp4": "ok_ไทย.mp4", "x|y*z": "x_y_z"} {
		if got := safeName(in); got != want {
			t.Errorf("safeName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEnvInt(t *testing.T) {
	t.Setenv("X_N", "5")
	if envInt("X_N", 2) != 5 {
		t.Fatal("want 5")
	}
	for _, bad := range []string{"", "0", "-3", "abc"} {
		t.Setenv("X_N", bad)
		if envInt("X_N", 2) != 2 {
			t.Fatalf("%q should fall back to 2", bad)
		}
	}
}

func TestStatusText(t *testing.T) {
	mu.Lock()
	downloading = map[int]string{1: "a.mp4"}
	waiting = map[int]string{2: "b.mp4", 3: "c.mp4"}
	failed = map[int]job{}
	doneCount = 4
	mu.Unlock()
	got := statusText()
	for _, want := range []string{"downloading: 1", "• a.mp4", "waiting: 2", "• b.mp4", "failed: 0", "done since start: 4"} {
		if !strings.Contains(got, want) {
			t.Errorf("status missing %q in:\n%s", want, got)
		}
	}
}

func TestAlreadyHave(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f.mp4")
	os.WriteFile(p, []byte("x"), 0o600)
	mu.Lock()
	done = map[string]string{"u1": p, "u2": filepath.Join(t.TempDir(), "gone.mp4")}
	mu.Unlock()
	if got, ok := alreadyHave(&media{UniqueID: "u1"}); !ok || got != p {
		t.Errorf("u1: got %q %v", got, ok)
	}
	for _, id := range []string{"u2", "unknown", ""} { // file deleted, never seen, no id (old events)
		if _, ok := alreadyHave(&media{UniqueID: id}); ok {
			t.Errorf("%q should not count as downloaded", id)
		}
	}
}

func TestStuck(t *testing.T) {
	t.Chdir(t.TempDir()) // stuck persists failed.json
	now := time.Now()
	old, fresh := &message{MessageID: 1}, &message{MessageID: 2}
	mu.Lock()
	defer mu.Unlock()
	failed, origin = map[int]job{}, map[int]*message{}
	waiting = map[int]string{1: "old", 2: "fresh"}
	queued = map[int]queuedJob{
		1: {old, &media{}, 101, now.Add(-stuckAfter - time.Minute)},
		2: {fresh, &media{}, 102, now},
	}
	downloading = map[int]string{3: "busy"}
	if s := stuck(now); s != nil {
		t.Fatalf("a download is running, want no stuck files, got %d", len(s))
	}
	downloading = map[int]string{}
	if s := stuck(now); len(s) != 1 || s[0].M != old {
		t.Fatalf("want only the old file stuck, got %+v", s)
	}
	if _, ok := failed[1]; !ok || batches[101].file(1).State != stFailed {
		t.Error("stuck file should be on the failed list with its status message, for /retry")
	}
	if _, ok := waiting[1]; ok {
		t.Error("stuck file still counted as waiting")
	}
	if s := stuck(now); len(s) != 0 {
		t.Errorf("stuck file reported twice")
	}
}

func TestSniffExt(t *testing.T) {
	d := t.TempDir()
	for name, c := range map[string]struct{ data, want string }{
		"jpg":     {"\xff\xd8\xff\xe0\x00\x10JFIF\x00", ".jpg"},
		"png":     {"\x89PNG\x0d\x0a\x1a\x0a", ".png"},
		"zip":     {"PK\x03\x04", ".zip"},
		"rar":     {"Rar!\x1a\x07\x00", ".rar"},
		"unknown": {"hello", ""},
	} {
		p := filepath.Join(d, name)
		os.WriteFile(p, []byte(c.data), 0o600)
		if got := sniffExt(p); got != c.want {
			t.Errorf("%s: sniffExt = %q, want %q", name, got, c.want)
		}
	}
	if got := sniffExt(filepath.Join(d, "missing")); got != "" {
		t.Errorf("missing file: got %q", got)
	}
}
