package nodegw

import (
	"bufio"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/w23x0/Vox/stream"
)

// RevocationFile 是放在磁盘上的撤销名单：一行一个凭证层编号（十六进制，即 stream.TokenID.String()），
// 行里第一个空格之后的内容和 # 开头的行都忽略（可以写备注）。
//
// 用文件而不是接口，是因为撤销要在节点不重启、甚至另一个进程（vox node revoke）里也能生效；
// 文件改了下一次验证时重读，握手时最多每秒看一次，检查长连接前用 Refresh 主动刷新。
// 读不到文件按「没有撤销」处理——
// 节点第一次撤销之前文件本来就不存在。文件存在但读出错时保留上一次的名单，宁可旧也不清空。
type RevocationFile struct {
	path string

	mu      sync.Mutex
	ids     map[stream.TokenID]bool
	mod     time.Time
	checked time.Time
}

// NewRevocationFile 创建名单（不要求文件已存在）。
func NewRevocationFile(path string) *RevocationFile {
	return &RevocationFile{path: path, ids: map[stream.TokenID]bool{}}
}

// Revoked 可以直接作为 Server.Revoked。
func (r *RevocationFile) Revoked(id stream.TokenID) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if time.Since(r.checked) >= time.Second {
		r.reload()
	}
	return r.ids[id]
}

// Refresh 在一次 Recheck 前统一检查磁盘，避免握手的节流再推迟一轮撤权。
func (r *RevocationFile) Refresh() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reload()
}

func (r *RevocationFile) reload() {
	r.checked = time.Now()
	st, err := os.Stat(r.path)
	if err != nil {
		if os.IsNotExist(err) {
			r.ids, r.mod = map[stream.TokenID]bool{}, time.Time{}
		}
		return
	}
	if st.ModTime().Equal(r.mod) {
		return
	}
	ids, err := ReadRevocations(r.path)
	if err != nil {
		return
	}
	r.ids, r.mod = ids, st.ModTime()
}

// ReadRevocations 读一个撤销名单文件。格式不对的行直接报错：名单写错了应该让人看见，而不是悄悄少撤销一张。
func ReadRevocations(path string) (map[stream.TokenID]bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	ids := map[stream.TokenID]bool{}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		field, _, _ := strings.Cut(line, " ")
		id, err := ParseTokenID(field)
		if err != nil {
			return nil, &lineError{path: path, line: n, err: err}
		}
		ids[id] = true
	}
	return ids, sc.Err()
}

// AppendRevocation 把一个编号追加到名单文件（不存在就创建），附一句备注。
func AppendRevocation(path string, id stream.TokenID, note string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	line := id.String()
	if note = strings.ReplaceAll(note, "\n", " "); note != "" {
		line += " " + note
	}
	if _, err := f.WriteString(line + "\n"); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// ParseTokenID 解析 TokenID 的文本形式。
func ParseTokenID(s string) (stream.TokenID, error) {
	var id stream.TokenID
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != len(id) {
		return id, errBadID
	}
	copy(id[:], b)
	return id, nil
}

var errBadID = errors.New("nodegw: 凭证编号应为 32 位十六进制")

type lineError struct {
	path string
	line int
	err  error
}

func (e *lineError) Error() string { return fmt.Sprintf("%s:%d: %v", e.path, e.line, e.err) }
func (e *lineError) Unwrap() error { return e.err }
