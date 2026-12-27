package cache

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/hashicorp/golang-lru/v2"
	"golang.org/x/sync/singleflight"
)

const (
	textEntries  = 8
	indexStride  = 256
	maxHeadings  = 500
	headingBytes = 100
	MaxPageBytes = 2 << 20
	// Cap the disk cache even if an operator disables the provider size limit.
	MaxTextBytes = 128 << 20
)

// MaxHeadings is the shared cap for source and chapter outline entries.
const MaxHeadings = maxHeadings

var (
	ErrTextBusy     = errors.New("text preview cache is busy")
	ErrTextTooLarge = errors.New("text exceeds disk cache file limit")
)

// TextStore holds only sparse indexes in memory. Both retained files and
// simultaneous cache fills are capped independently of the in-memory LRU.
type TextStore struct {
	mu      sync.Mutex
	entries *lru.Cache[string, *TextFile]
	ttl     time.Duration
	sf      singleflight.Group
	fills   chan struct{}
	epoch   uint64
	closed  bool
}

func (c *Cache) NewTextStore() *TextStore {
	entries, err := lru.NewWithEvict(textEntries, func(_ string, t *TextFile) {
		_ = os.Remove(t.name)
	})
	if err != nil {
		panic(err)
	}
	return &TextStore{entries: entries, ttl: c.ttl, fills: make(chan struct{}, 4)}
}

// TextFile keeps the original line structure (with normalized newlines) on disk.
type TextFile struct {
	name     string
	expires  time.Time
	Size     int64
	Lines    int
	offsets  []int64
	Headings []Heading
	Chapters []Heading
}

type Heading struct {
	Line    int    `json:"line"`
	Label   string `json:"label"`
	Chapter bool   `json:"chapter,omitempty"`
}

func (s *TextStore) open(key string) (*TextFile, *os.File, error) {
	t, ok := s.entries.Get(key)
	if !ok {
		return nil, nil, os.ErrNotExist
	}
	if !time.Now().Before(t.expires) {
		s.entries.Remove(key)
		return nil, nil, os.ErrNotExist
	}
	f, err := os.Open(t.name)
	if errors.Is(err, os.ErrNotExist) {
		s.entries.Remove(key)
	}
	return t, f, err
}

// Load merges cache fills, not reads: each caller receives its own descriptor.
// Canceled callers stop waiting; the shared download is bounded by the provider timeout.
func (s *TextStore) Load(ctx context.Context, key string, indexChapters bool, fetch func() (io.ReadCloser, error)) (*TextFile, *os.File, error) {
	s.mu.Lock()
	t, f, err := s.open(key)
	s.mu.Unlock()
	if !errors.Is(err, os.ErrNotExist) {
		return t, f, err
	}
	result := s.sf.DoChan(key, func() (any, error) {
		s.mu.Lock()
		t, hit := s.entries.Get(key)
		epoch, closed := s.epoch, s.closed
		s.mu.Unlock()
		if closed {
			return nil, ErrTextBusy
		}
		if hit && time.Now().Before(t.expires) {
			return nil, nil
		}
		select {
		case s.fills <- struct{}{}:
			defer func() { <-s.fills }()
		default:
			return nil, ErrTextBusy
		}
		body, err := fetch()
		if err != nil {
			return nil, err
		}
		defer body.Close()
		t, err = writeText(body, indexChapters)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed || s.epoch != epoch {
			_ = os.Remove(t.name)
			return nil, ErrTextBusy
		}
		t.expires = time.Now().Add(s.ttl)
		s.entries.Add(key, t)
		return nil, nil
	})
	select {
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case res := <-result:
		if res.Err != nil {
			return nil, nil, res.Err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, f, err = s.open(key)
	if errors.Is(err, os.ErrNotExist) {
		err = ErrTextBusy
	}
	return t, f, err
}

func (s *TextStore) Invalidate(prefix string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.epoch++ // Never republish a snapshot fetched across an explicit refresh.
	for _, key := range s.entries.Keys() {
		if strings.HasPrefix(key, prefix) {
			s.entries.Remove(key)
		}
	}
}

func (s *TextStore) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.entries.Purge()
}

// CleanExpired removes idle entries without waiting for them to be opened again.
func (s *TextStore) CleanExpired() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for _, key := range s.entries.Keys() {
		if t, ok := s.entries.Peek(key); ok && !now.Before(t.expires) {
			s.entries.Remove(key)
		}
	}
}

func (s *TextStore) RunJanitor(ctx context.Context) {
	interval := min(s.ttl, time.Minute)
	if interval <= 0 {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			s.CleanExpired()
		case <-ctx.Done():
			return
		}
	}
}

func writeText(body io.Reader, indexChapters bool) (*TextFile, error) {
	f, err := os.CreateTemp("", "gitweb-text-*")
	if err != nil {
		return nil, err
	}
	complete := false
	defer func() {
		_ = f.Close()
		if !complete {
			_ = os.Remove(f.Name())
		}
	}()
	size, err := copyNormalized(f, io.LimitReader(body, MaxTextBytes+1))
	if err != nil {
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	text := &TextFile{name: f.Name(), Size: size, Headings: []Heading{}}
	if indexChapters {
		text.Chapters = []Heading{}
	}
	reader := bufio.NewReader(f)
	var offset, next int64
	label := make([]byte, 0, headingBytes)
	for {
		part, err := reader.ReadSlice('\n')
		if err != nil && err != io.EOF && err != bufio.ErrBufferFull {
			return nil, err
		}
		next += int64(len(part))
		if len(text.Headings) < maxHeadings {
			label = append(label, part[:min(len(part), headingBytes-len(label))]...)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if next > offset { // No phantom line after a trailing line break.
			if text.Lines%indexStride == 0 {
				text.offsets = append(text.offsets, offset)
			}
			if title := strings.TrimSpace(string(label)); title != "" && headingPattern.MatchString(title) {
				text.Headings = append(text.Headings, Heading{Line: text.Lines, Label: title})
			}
			// A candidate must fit in this single, complete read (no clipped prefix).
			if indexChapters && len(text.Chapters) < maxHeadings && next-offset == int64(len(part)) {
				if title := chapterTitle(bytes.TrimSuffix(part, []byte{'\n'}), text.Lines == 0); title != "" {
					text.Chapters = append(text.Chapters, Heading{Line: text.Lines, Label: title})
				}
			}
			label = label[:0]
			text.Lines++
			offset = next
		}
		if err == io.EOF {
			break
		}
	}
	if text.Lines == 0 {
		text.Lines = 1
		text.offsets = []int64{0}
	}
	complete = true
	return text, nil
}

var headingPattern = regexp.MustCompile(`(?i)^(?:(?:(?:export|default|async|pub|public|abstract)\s+)*(?:function|class|interface|type|enum|struct|trait|def|func|fn)\s+[\w$]+|#{1,6}\s+|\[[^\]]+\]\s*$|(?://|#|/\*|<!--)\s*(?:[-=#]+|(?:MARK|region|section)\b)|<h[1-6]\b|<[a-z][\w:-]*\b[^>]*\sid\s*=)`)

// Keep in sync with chapterTitle in viewer.html (small-file previews).
var chapterPattern = regexp.MustCompile(`^(?:第[〇零一二三四五六七八九十百千万两0-9]+[章节回卷篇部集]|[Cc][Hh][Aa][Pp][Tt][Ee][Rr][ \t　]+[0-9]+)(?:[ \t　:：、—][^.。!?！？;；<>]*)?$`)

func chapterTitle(line []byte, firstLine bool) string {
	if len(line) > 512 || !utf8.Valid(line) {
		return ""
	}
	if firstLine {
		line = bytes.TrimPrefix(line, []byte{0xef, 0xbb, 0xbf})
	}
	title := strings.Trim(string(line), " \t　")
	if utf8.RuneCountInString(title) > 80 || !chapterPattern.MatchString(title) {
		return ""
	}
	return title
}

func copyNormalized(dst io.Writer, src io.Reader) (int64, error) {
	buf := make([]byte, 32<<10)
	var read, size int64
	var cr bool
	for {
		n, rerr := src.Read(buf)
		read += int64(n)
		if read > MaxTextBytes {
			return size, ErrTextTooLarge
		}
		out := buf[:0]
		for _, b := range buf[:n] {
			if b == '\n' && cr {
				cr = false
				continue
			}
			cr = b == '\r'
			if cr {
				b = '\n'
			}
			out = append(out, b)
		}
		written, err := dst.Write(out)
		size += int64(written)
		if err != nil {
			return size, err
		}
		if rerr == io.EOF {
			return size, nil
		}
		if rerr != nil {
			return size, rerr
		}
	}
}

// Page reads the requested 0-based half-open line interval. Pathologically
// long lines are clipped on UTF-8 boundaries, without changing line numbers.
func (t *TextFile) Page(f *os.File, start, end int) (string, bool, error) {
	if start < 0 || start >= end || end > t.Lines {
		return "", false, errors.New("invalid line range")
	}
	block := start / indexStride
	if _, err := f.Seek(t.offsets[block], io.SeekStart); err != nil {
		return "", false, err
	}
	reader := bufio.NewReader(f)
	var out strings.Builder
	truncated := false
	for line := block * indexStride; line < end; line++ {
		if line > start {
			out.WriteByte('\n')
		}
		before := out.Len()
		// Reserve a separator and a small minimum budget for each remaining line.
		limit := max(0, MaxPageBytes-before-(end-line-1)*65)
		clipped := false
		for {
			part, err := reader.ReadSlice('\n')
			if err != nil && err != bufio.ErrBufferFull && err != io.EOF {
				return "", false, err
			}
			part = bytes.TrimSuffix(part, []byte{'\n'})
			if line >= start && !clipped {
				n := min(len(part), limit-(out.Len()-before))
				if n < len(part) {
					clipped = true
					for n > 0 && part[n]&0xc0 == 0x80 {
						n--
					}
				}
				out.Write(part[:n])
			}
			if err != bufio.ErrBufferFull {
				break
			}
		}
		truncated = truncated || clipped
	}
	return strings.ToValidUTF8(out.String(), "�"), truncated, nil
}
