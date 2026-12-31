package main

import (
	"fmt"
	"log"
	"strings"
	"time"
)

// Files forwarded together share one status message (a batch).

const (
	batchWindow = 10 * time.Second // a file arriving this soon after the previous one joins its message
	flushEvery  = 3 * time.Second  // how often changed status messages are edited
	maxListed   = 10               // names per section, to stay under Telegram's 4096-character limit

	stQueued      = "queued"
	stDownloading = "downloading"
	stDone        = "done"
	stSkipped     = "skipped" // already downloaded earlier
	stFailed      = "failed"
	stCancelled   = "cancelled"
)

type batchFile struct {
	ID    int // the forwarded message
	A     *media
	State string
	Note  string // saved path, or why it failed
}

type batch struct {
	Chat     int64
	Files    []*batchFile
	Dirty    bool // the message needs an edit
	progress string
	sent     string // text Telegram shows now
}

var (
	openBatch   int       // status message_id that new files join
	lastAdded   time.Time // when openBatch last got a file
	pausedUntil time.Time // Telegram asked us to stop editing until then
)

func (b *batch) file(id int) *batchFile {
	if b != nil {
		for _, f := range b.Files {
			if f.ID == id {
				return f
			}
		}
	}
	return nil
}

func (b *batch) count(state string) (n int) {
	for _, f := range b.Files {
		if f.State == state {
			n++
		}
	}
	return n
}

// mark records a file's state in its status message; flushBatches shows it. The caller holds mu.
func mark(m *message, a *media, status int, state, note string) {
	if status == 0 { // the status message could not be sent
		return
	}
	b := batches[status]
	if b == nil { // queued by a version without batches
		b = &batch{Chat: m.Chat.ID}
		batches[status] = b
	}
	f := b.file(m.MessageID)
	if f == nil {
		f = &batchFile{ID: m.MessageID, A: a}
		b.Files = append(b.Files, f)
	}
	f.State, f.Note, b.Dirty = state, note, true
	if b.count(stDownloading) == 0 {
		b.progress = ""
	}
}

// addToBatch puts a new file in the open status message, or sends a new one, and returns the message's ID.
// Only the poller calls it.
func addToBatch(m *message, a *media, state, note string) int {
	mu.Lock()
	defer mu.Unlock()
	b := batches[openBatch]
	// A file retried within the window needs a new message: its old jobKey may be cancelled.
	if b == nil || b.Chat != m.Chat.ID || time.Since(lastAdded) > batchWindow || b.file(m.MessageID) != nil {
		for id, old := range batches { // finished messages need no more edits or retries
			if !old.Dirty && old.count(stQueued)+old.count(stDownloading)+old.count(stFailed) == 0 {
				delete(batches, id)
			}
		}
		b = &batch{Chat: m.Chat.ID, Files: []*batchFile{{ID: m.MessageID, A: a, State: state, Note: note}}}
		b.sent = b.text()
		mu.Unlock()
		id := reply(b.Chat, b.sent)
		mu.Lock()
		openBatch = id
		if id != 0 {
			batches[id] = b
		}
	} else {
		mark(m, a, openBatch, state, note)
	}
	lastAdded = time.Now()
	persist()
	return openBatch
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// text renders the status message. The caller holds mu.
func (b *batch) text() string {
	if len(b.Files) == 1 {
		f := b.Files[0]
		name, size := fileName(f.A), human(f.A.FileSize)
		switch f.State {
		case stDownloading:
			if b.progress != "" {
				return fmt.Sprintf("⬇️ %s\n%s", name, b.progress)
			}
			return fmt.Sprintf("⬇️ %s\n%s · starting…", name, size)
		case stDone:
			return fmt.Sprintf("✅ %s\n%s 100%%\n📦 %s\n📁 %s", name, bar(100), size, f.Note)
		case stSkipped:
			return "⏭ Already downloaded, skipped:\n" + f.Note + "\n(delete that file to download it again)"
		case stFailed:
			return fmt.Sprintf("❌ %s\n%s\nReason: %s\n\n↩️ Reply /retry to this message to retry it.\n/retry alone retries every failed file.",
				name, size, clip(f.Note, 1000))
		case stCancelled:
			return fmt.Sprintf("🚫 %s\nCancelled", name)
		}
		return fmt.Sprintf("⏳ %s\n%s · queued", name, size)
	}

	var size int64
	for _, f := range b.Files {
		size += f.A.FileSize
	}
	var s strings.Builder
	fmt.Fprintf(&s, "📥 %d files · %s\n", len(b.Files), human(size))
	for _, c := range []struct{ state, label string }{
		{stDone, "✅ %d done"}, {stDownloading, "⬇️ %d downloading"}, {stQueued, "⏳ %d queued"},
		{stSkipped, "⏭ %d already downloaded"}, {stFailed, "❌ %d failed"}, {stCancelled, "🚫 %d cancelled"},
	} {
		if n := b.count(c.state); n > 0 {
			fmt.Fprintf(&s, "\n"+c.label, n)
		}
	}
	list := func(state, icon string) {
		n := 0
		for _, f := range b.Files {
			if f.State != state {
				continue
			}
			if n++; n > maxListed {
				continue
			}
			fmt.Fprintf(&s, "\n%s %s · %s", icon, clip(fileName(f.A), 60), human(f.A.FileSize))
			if f.Note != "" {
				s.WriteString("\n    " + clip(f.Note, 150))
			}
		}
		if n > maxListed {
			fmt.Fprintf(&s, "\n…and %d more", n-maxListed)
		}
	}
	if b.count(stDownloading) > 0 {
		s.WriteString("\n")
		list(stDownloading, "⬇️")
		if b.progress != "" {
			s.WriteString("\n" + b.progress)
		}
	}
	if b.count(stFailed) > 0 {
		s.WriteString("\n")
		list(stFailed, "❌")
		s.WriteString("\n\n↩️ Reply /retry to this message to retry the failed files.")
	}
	if b.count(stDone) > 0 {
		s.WriteString("\n\n📁 " + dest)
	}
	return s.String()
}

// flushBatches edits the changed status messages. An edit Telegram rate-limits, or that fails on the
// network, stays dirty and is tried again, so the final state always gets through.
func flushBatches() {
	mu.Lock()
	var ids []int
	for id, b := range batches {
		if b.Dirty {
			ids = append(ids, id)
		}
	}
	mu.Unlock()
	for _, id := range ids {
		if time.Now().Before(pausedUntil) {
			return
		}
		mu.Lock()
		b := batches[id]
		if b == nil {
			mu.Unlock()
			continue
		}
		text := b.text()
		b.Dirty = false
		same := text == b.sent
		mu.Unlock()
		if same {
			continue
		}
		err := edit(b.Chat, id, text)
		mu.Lock()
		switch {
		case err == nil:
			b.sent = text
		case strings.HasPrefix(err.Error(), "Bad Request") || strings.HasPrefix(err.Error(), "Forbidden"):
			log.Printf("status message %d not updated: %v", id, err) // e.g. deleted: retrying cannot help
		default:
			b.Dirty = true
			var secs int
			if n, _ := fmt.Sscanf(err.Error(), "Too Many Requests: retry after %d", &secs); n == 1 {
				pausedUntil = time.Now().Add(time.Duration(secs) * time.Second)
			}
		}
		mu.Unlock()
	}
}
