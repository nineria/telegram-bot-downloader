package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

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
	if s := stuck(now); len(s) != 1 || s[0].m != old {
		t.Fatalf("want only the old file stuck, got %+v", s)
	}
	if _, ok := failed[1]; !ok || origin[101] != old {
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
