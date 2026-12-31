package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngestgo"
)

type okClient struct {
	inngestgo.Client
	cancels []map[string]any
}

func (c *okClient) Send(ctx context.Context, value any) (string, error) {
	if e := value.(inngestgo.Event); e.Name == cancelEvent {
		c.cancels = append(c.cancels, e.Data)
	}
	return "ok", nil
}

func TestBatchSharesOneMessage(t *testing.T) {
	t.Chdir(t.TempDir())
	var sends, edits int
	var last string
	limited := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/sendMessage") {
			sends++
			fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, 500+sends)
			return
		}
		edits++
		if limited {
			w.Write([]byte(`{"ok":false,"description":"Too Many Requests: retry after 41"}`))
			return
		}
		last = r.FormValue("text")
		w.Write([]byte(`{"ok":true,"result":true}`))
	}))
	defer srv.Close()
	oldURL, oldToken, oldClient := apiURL, token, client
	fake := &okClient{}
	apiURL, token, client = srv.URL, "test", fake
	defer func() { apiURL, token, client = oldURL, oldToken, oldClient }()
	failed, done, tasks = map[int]job{}, map[string]string{}, map[int]queuedJob{}
	waiting, queued = map[int]string{}, map[int]queuedJob{}
	cancelled, finalizing = map[string]bool{}, map[string]bool{}
	cancelCalls = map[string]context.CancelFunc{}
	batches, openBatch, pausedUntil, cancelAllAt = map[int]*batch{}, 0, time.Time{}, 0

	msgs := map[int]*message{}
	for id := 1; id <= 3; id++ {
		msgs[id] = &message{MessageID: id, Document: &media{FileName: fmt.Sprintf("f%d.mp4", id), FileSize: 1 << 20}}
		enqueue(msgs[id], msgs[id].Document, fmt.Sprint(id))
	}
	flushBatches()
	if sends != 1 || edits != 1 || !strings.Contains(last, "3 files") || !strings.Contains(last, "3 queued") {
		t.Fatalf("sends=%d edits=%d text=%q", sends, edits, last)
	}

	// Cancelling one file leaves the others in the same message alone.
	cancelTasks(0, msgs[1])
	if len(fake.cancels) != 1 || fake.cancels[0]["msg"] != 1 || len(tasks) != 2 ||
		isCancelled(fileEvent{M: msgs[2], Status: 501}) || !isCancelled(fileEvent{M: msgs[1], Status: 501}) {
		t.Fatalf("cancels=%v tasks=%v", fake.cancels, tasks)
	}

	// A rate-limited final edit is kept and sent once the pause is over.
	mark(msgs[2], msgs[2].Document, 501, stDone, "/d/f2.mp4")
	mark(msgs[3], msgs[3].Document, 501, stFailed, "boom")
	failed[3] = job{msgs[3], msgs[3].Document}
	limited = true
	flushBatches()
	before := edits
	flushBatches() // paused: no request
	if edits != before || !batches[501].Dirty {
		t.Fatalf("edits=%d want %d, dirty=%v", edits, before, batches[501].Dirty)
	}
	limited, pausedUntil = false, time.Time{}
	flushBatches()
	for _, want := range []string{"1 done", "1 failed", "1 cancelled", "f3.mp4", "boom"} {
		if !strings.Contains(last, want) {
			t.Errorf("missing %q in:\n%s", want, last)
		}
	}

	// The batch survives a restart, and /retry on its message requeues only the failed file, in a new message.
	persist()
	batches = map[int]*batch{}
	loadState()
	retryFailed(0, &message{MessageID: 501})
	if len(failed) != 0 || tasks[3].Status == 501 || tasks[3].Status == 0 {
		t.Fatalf("failed=%v task=%+v", failed, tasks[3])
	}
}

func TestBatchTextFitsTelegram(t *testing.T) {
	b := &batch{progress: strings.Repeat("p", 150)}
	for i := range 200 {
		f := &batchFile{ID: i, A: &media{FileName: strings.Repeat("ไ", 255)}, State: stDownloading}
		if i%2 == 0 {
			f.State, f.Note = stFailed, strings.Repeat("x", 500)
		}
		b.Files = append(b.Files, f)
	}
	if n := len([]rune(b.text())); n > 4096 {
		t.Fatalf("text is %d characters", n)
	}
}
