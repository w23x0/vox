package stream

import (
	"sync"
	"time"
)

// Revocations 是签发方（或它托付的服务器上的节点）手里的撤销名单。
//
// 每条记到被撤销凭证本来的过期时间为止：过期后凭证本来就用不了，名单不用再记，
// 所以名单大小只和「有效期内被撤销的凭证」有关，不会无限增长。
// 撤销只挡得住「之后来连接 / 之后的验证」；已经拿到流密钥的订阅方要靠换密钥踢掉（见 Key）。
type Revocations struct {
	mu sync.Mutex
	m  map[TokenID]time.Time
}

// NewRevocations 创建空名单。
func NewRevocations() *Revocations { return &Revocations{m: map[TokenID]time.Time{}} }

// Revoke 撤销 id，记到 until（通常是那张凭证的 NotAfter）。
func (r *Revocations) Revoke(id TokenID, until time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if old, ok := r.m[id]; !ok || until.After(old) {
		r.m[id] = until
	}
}

// Revoked 报告 id 是否在名单里，可以直接作为 VerifyOptions.Revoked。
func (r *Revocations) Revoked(id TokenID) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.m[id]
	return ok
}

// Prune 删掉已过期的条目（过期时间再加上允许的时钟偏差）。
func (r *Revocations) Prune(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, until := range r.m {
		if now.After(until.Add(DefaultSkew)) {
			delete(r.m, id)
		}
	}
}

// Len 返回名单里的条目数。
func (r *Revocations) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.m)
}

// entries 返回名单的快照（转发链路建立时，把已有的撤销一次性告诉负责转发的节点）。
func (r *Revocations) entries() map[TokenID]time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[TokenID]time.Time, len(r.m))
	for id, until := range r.m {
		out[id] = until
	}
	return out
}
