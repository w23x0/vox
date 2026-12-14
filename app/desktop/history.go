package desktop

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

// History 是语音输入的历史：一行一条 JSON（<数据目录>/dictation-history.jsonl，权限 0600）。
// 选 jsonl：几千条线性扫足够快，坏了只坏一行。读不懂的行不显示，但删条目、清空之外的改写都原样留着它们，
// 不会因为一行坏掉就把整份历史冲掉。
type History struct {
	path string
	mu   sync.Mutex
}

// HistoryEntry 是一次语音输入。识别失败的也记（Error 非空、Text 为空），方便事后查原因。
type HistoryEntry struct {
	ID         string    `json:"id"`
	Time       time.Time `json:"time"`
	DurationMs int64     `json:"durationMs"` // 录音时长
	LatencyMs  int64     `json:"latencyMs"`  // 松开到出结果
	Model      string    `json:"model"`      // 识别模型（给人看的名字）
	Text       string    `json:"text"`
	Error      string    `json:"error,omitempty"`
	Delivery   string    `json:"delivery,omitempty"` // 文字送到了哪里（已粘贴 / 已复制 / 只记历史……）
	Retry      bool      `json:"retry,omitempty"`    // 用保留的录音重新识别出来的
	Realtime   bool      `json:"realtime,omitempty"` // 边说边出字（实时识别）的
}

// HistoryPage 是一次查询的结果：最新的在前。
type HistoryPage struct {
	Path    string         `json:"path"`
	Entries []HistoryEntry `json:"entries"`
	Total   int            `json:"total"`  // 符合条件的条数（Entries 最多 limit 条）
	All     int            `json:"all"`    // 历史一共多少条
	Broken  int            `json:"broken"` // 读不懂、原样留着的行数
	Error   string         `json:"error,omitempty"`
}

// NewHistory 用文件 path（第一次写入时才建目录和文件）。
func NewHistory(path string) *History { return &History{path: path} }

// DefaultHistoryPath 是 $XDG_DATA_HOME/vox/dictation-history.jsonl。
func DefaultHistoryPath() (string, error) {
	dir := os.Getenv("XDG_DATA_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(dir, "vox", "dictation-history.jsonl"), nil
}

func newEntryID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%x-%s", time.Now().UnixMilli(), hex.EncodeToString(b))
}

// Append 追加一条（ID 为空时生成）。
func (h *History) Append(e HistoryEntry) (HistoryEntry, error) {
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
	entry *HistoryEntry // nil = 读不懂的行
}

func (h *History) read() ([]historyLine, error) {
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
		var e HistoryEntry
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

// List 按时间倒序列出包含 query（不分大小写，查文字和错误）的条目，最多 limit 条（≤0 = 不限）。
func (h *History) List(query string, limit int) HistoryPage {
	h.mu.Lock()
	lines, err := h.read()
	h.mu.Unlock()
	p := HistoryPage{Path: h.path, Entries: []HistoryEntry{}}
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

// Get 取一条。
func (h *History) Get(id string) (HistoryEntry, bool) {
	h.mu.Lock()
	lines, _ := h.read()
	h.mu.Unlock()
	for _, l := range lines {
		if l.entry != nil && l.entry.ID == id {
			return *l.entry, true
		}
	}
	return HistoryEntry{}, false
}

// Delete 删掉一条。读不懂的行原样留着。
func (h *History) Delete(id string) error {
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

// Trim 只留最新的 limit 条（≤0 = 不限，什么也不做），返回删掉了几条。读不懂的行不算条数、也不删，
// 原样留在原来的位置：它们可能是用户还想救回来的记录，不能因为设了上限就被悄悄冲掉。
// 文件读不出来时不改写（不拿读到的一部分覆盖整个文件）。
func (h *History) Trim(limit int) (int, error) {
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
	for _, l := range lines { // 文件里越靠前越旧
		if l.entry != nil && removed < drop {
			removed++
			continue
		}
		keep = append(keep, l)
	}
	return removed, h.rewrite(keep)
}

// Clear 清空历史（连同读不懂的行：这是用户明确要求的全部删除）。
func (h *History) Clear() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	err := os.Remove(h.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func (h *History) rewrite(lines []historyLine) error {
	var b bytes.Buffer
	for _, l := range lines {
		b.Write(l.raw)
		b.WriteByte('\n')
	}
	return writeFileAtomic(h.path, b.Bytes())
}

// writeFileAtomic 原子地写入 path（权限 0600）：同目录临时文件 → 落盘 → 改名。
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
