package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// historyStore 是 dictate 插件自己的历史：一行一条 JSON，放在插件数据目录，
// 不碰宿主原来的历史文件。读不懂的行不显示，删除和裁剪时原样保留。
type historyStore struct {
	path string
	mu   sync.Mutex
}

// historyEntry 是插件记录的一次语音输入，字段和 Vox 页面习惯保持一致。
type historyEntry struct {
	ID         string    `json:"id"`
	Time       time.Time `json:"time"`
	DurationMs int64     `json:"durationMs"`
	LatencyMs  int64     `json:"latencyMs"`
	Model      string    `json:"model"`
	Text       string    `json:"text"`
	Error      string    `json:"error,omitempty"`
	Delivery   string    `json:"delivery,omitempty"`
	Retry      bool      `json:"retry,omitempty"`
	Realtime   bool      `json:"realtime,omitempty"`
}

type historyPage struct {
	Path    string         `json:"path"`
	Entries []historyEntry `json:"entries"`
	Total   int            `json:"total"`
	All     int            `json:"all"`
	Broken  int            `json:"broken"`
	Error   string         `json:"error,omitempty"`
}

func newHistoryStore(path string) *historyStore { return &historyStore{path: path} }

func newEntryID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%x-%s", time.Now().UnixMilli(), hex.EncodeToString(b))
}

func (h *historyStore) append(e historyEntry) (historyEntry, error) {
	if e.ID == "" {
		e.ID = newEntryID()
	}
	b, err := json.Marshal(e)
	if err != nil {
		return e, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(h.path), 0o700); err != nil {
		return e, err
	}
	f, err := os.OpenFile(h.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return e, err
	}
	_, err = f.Write(append(b, '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return e, err
}

type historyLine struct {
	raw   []byte
	entry *historyEntry
}

func (h *historyStore) read() ([]historyLine, error) {
	b, err := os.ReadFile(h.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []historyLine
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		raw := bytes.TrimSpace(sc.Bytes())
		if len(raw) == 0 {
			continue
		}
		l := historyLine{raw: append([]byte(nil), raw...)}
		var e historyEntry
		if json.Unmarshal(raw, &e) == nil && e.ID != "" {
			l.entry = &e
		}
		out = append(out, l)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (h *historyStore) list(query string, limit int) historyPage {
	h.mu.Lock()
	lines, err := h.read()
	h.mu.Unlock()
	p := historyPage{Path: h.path, Entries: []historyEntry{}}
	if err != nil {
		p.Error = err.Error()
		return p
	}
	q := strings.ToLower(strings.TrimSpace(query))
	for i := len(lines) - 1; i >= 0; i-- {
		e := lines[i].entry
		if e == nil {
			p.Broken++
			continue
		}
		p.All++
		if q != "" && !strings.Contains(strings.ToLower(e.Text+"\n"+e.Error), q) {
			continue
		}
		p.Total++
		if limit <= 0 || len(p.Entries) < limit {
			p.Entries = append(p.Entries, *e)
		}
	}
	return p
}

func (h *historyStore) get(id string) (historyEntry, bool) {
	h.mu.Lock()
	lines, _ := h.read()
	h.mu.Unlock()
	for _, l := range lines {
		if l.entry != nil && l.entry.ID == id {
			return *l.entry, true
		}
	}
	return historyEntry{}, false
}

func (h *historyStore) delete(id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	lines, err := h.read()
	if err != nil {
		return err
	}
	var keep []historyLine
	found := false
	for _, l := range lines {
		if l.entry != nil && l.entry.ID == id {
			found = true
			continue
		}
		keep = append(keep, l)
	}
	if !found {
		return errors.New("这条历史已经不在了")
	}
	return h.rewrite(keep)
}

func (h *historyStore) trim(limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	lines, err := h.read()
	if err != nil {
		return 0, err
	}
	valid := 0
	for _, l := range lines {
		if l.entry != nil {
			valid++
		}
	}
	drop := valid - limit
	if drop <= 0 {
		return 0, nil
	}
	keep := lines[:0:0]
	removed := 0
	for _, l := range lines {
		if l.entry != nil && removed < drop {
			removed++
			continue
		}
		keep = append(keep, l)
	}
	return removed, h.rewrite(keep)
}

func (h *historyStore) rewrite(lines []historyLine) error {
	var b bytes.Buffer
	for _, l := range lines {
		b.Write(l.raw)
		b.WriteByte('\n')
	}
	return writeFileAtomic(h.path, b.Bytes())
}

func writeFileAtomic(path string, b []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
