package cache

import (
	"context"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func TestTextIndexAndPageBudget(t *testing.T) {
	// A CR at the end of one copy buffer and LF at the beginning of the next.
	body := strings.Repeat("a", (32<<10)-1) + "\r\n" + strings.Repeat("🙂\r\n", 600) + strings.Repeat("界", MaxPageBytes/3+5) + "\nlast"
	text, err := writeText(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(text.name)
	f, err := os.Open(text.name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if text.Lines != 603 {
		t.Fatalf("got %d lines", text.Lines)
	}
	content, cut, err := text.Page(f, 511, 514)
	if err != nil || cut || content != "🙂\n🙂\n🙂" {
		t.Fatalf("cross-stride page: %q, %t, %v", content, cut, err)
	}
	content, cut, err = text.Page(f, 601, 603)
	if err != nil || !cut || !utf8.ValidString(content) || len(content) > MaxPageBytes || !strings.HasSuffix(content, "\nlast") {
		t.Fatalf("clipped: bytes=%d valid=%t cut=%t err=%v", len(content), utf8.ValidString(content), cut, err)
	}
}

func TestTextStoreSharesFillAndExpires(t *testing.T) {
	s := New(time.Minute, 16).NewTextStore()
	defer s.Close()
	var fills atomic.Int64
	fetch := func() (io.ReadCloser, error) { fills.Add(1); return io.NopCloser(strings.NewReader("one\r\ntwo")), nil }
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Go(func() {
			text, f, err := s.Load(context.Background(), "site:ref:path:credential", fetch)
			if err != nil {
				t.Error(err)
				return
			}
			defer f.Close()
			data, _, err := text.Page(f, 1, 2)
			if data != "two" || err != nil {
				t.Errorf("page=%q err=%v", data, err)
			}
		})
	}
	wg.Wait()
	if fills.Load() != 1 {
		t.Fatalf("fills=%d", fills.Load())
	}
	s.mu.Lock()
	text, _ := s.entries.Peek("site:ref:path:credential")
	text.expires = time.Now().Add(-time.Second)
	s.mu.Unlock()
	s.CleanExpired()
	if _, err := os.Stat(text.name); !os.IsNotExist(err) {
		t.Fatalf("expired file still exists: %v", err)
	}
}

func TestMemoryCacheBudget(t *testing.T) {
	c := New(time.Minute, 128)
	for i := 0; i < MaxMemoryBytes/MaxItemBytes+2; i++ {
		c.Set(string(rune('a'+i)), make([]byte, MaxItemBytes))
	}
	if c.bytes > MaxMemoryBytes || c.Len() != MaxMemoryBytes/MaxItemBytes {
		t.Fatalf("bytes=%d entries=%d", c.bytes, c.Len())
	}
	if _, ok := c.Get("a"); ok {
		t.Fatal("oldest entry was not evicted")
	}
	c.Set("z", make([]byte, MaxItemBytes+1))
	if _, ok := c.Get("z"); ok {
		t.Fatal("oversized entry cached")
	}
}
