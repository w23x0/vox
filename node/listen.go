package node

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamws"
)

// 听的人这一侧（「B 直接看 A 的字」）：A 选哪台中继调模型、字就在哪台的流入口上。听的人不知道 A 这次选了谁，
// 所以手里有 A 给的候选中继名单：定期 ping 每一台（中继借此量出听的人离它多远，报给 A 选路），
// 在托管着 A 的流的那台上订阅，断了就换一台再找。

// ListenRelay 是一台候选中继。
type ListenRelay struct {
	URL   string `json:"url"`   // 它的节点调用入口（ws(s)://…/v1/node），流入口由此得出（StreamURL）
	Probe string `json:"probe"` // A 往下分给本机的「只能量」凭证（RightProbe，绑定本机）
}

// ListenOptions 是 Listen 的配置。
type ListenOptions struct {
	Identity *stream.Identity
	// Token 是 A 签给本机的订阅凭证（流地址从凭证里取）。
	Token string
	// Key：事先拿到的流密钥（可选；不给就由 A 包给本机）。
	Key    *stream.Key
	Relays []ListenRelay
	// ProbeEvery：多久 ping 一轮候选中继，零值 30 秒（中继两分钟没收到就当本机不在了）。
	ProbeEvery time.Duration
	// OnSubscribe：在某台上订阅上了（err 为 nil）或订阅结束（err 为结束原因）时调用，给日志用；可为 nil。
	OnSubscribe func(relay string, err error)
	// OnProbe：量完一台时调用；可为 nil。
	OnProbe func(relay string, rtt time.Duration, err error)
}

// listenRetry 是没找到流、或订阅断了之后多久再找一遍。
const listenRetry = 500 * time.Millisecond

// Listen 把 A 的字幕流里的帧送到 out，直到 ctx 取消或凭证不再有效（过期、撤销、无权，返回该错误）。
func Listen(ctx context.Context, o ListenOptions, out chan<- contract.Frame) error {
	if o.Identity == nil || o.Token == "" || len(o.Relays) == 0 {
		return errors.New("node: 听需要本机身份、订阅凭证和至少一台候选中继")
	}
	if o.ProbeEvery <= 0 {
		o.ProbeEvery = 30 * time.Second
	}
	var mu sync.Mutex
	rtt := map[string]time.Duration{}
	probe := func() {
		var wg sync.WaitGroup
		for _, r := range o.Relays {
			wg.Add(1)
			go func() {
				defer wg.Done()
				pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				d, err := pingRelay(pctx, o.Identity, r)
				mu.Lock()
				if err == nil {
					rtt[r.URL] = d
				} else {
					delete(rtt, r.URL)
				}
				mu.Unlock()
				if o.OnProbe != nil {
					o.OnProbe(r.URL, d, err)
				}
			}()
		}
		wg.Wait()
	}
	probe()
	go func() {
		t := time.NewTicker(o.ProbeEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				probe()
			}
		}
	}()

	for {
		// 近的先试：A 选路时听的人这一段占了分量，它选中的多半离大家都不远。量不到的排后面。
		mu.Lock()
		order := slices.Clone(o.Relays)
		slices.SortStableFunc(order, func(a, b ListenRelay) int {
			da, oka := rtt[a.URL]
			db, okb := rtt[b.URL]
			switch {
			case oka && okb:
				return int(da - db)
			case oka:
				return -1
			case okb:
				return 1
			}
			return 0
		})
		mu.Unlock()
		for _, r := range order {
			err := subscribeAt(ctx, o, r, out)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if credential(err) {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(listenRetry):
		}
	}
}

func pingRelay(ctx context.Context, id *stream.Identity, r ListenRelay) (time.Duration, error) {
	conn, err := streamws.Dial(ctx, r.URL)
	if err != nil {
		return 0, err
	}
	res, err := Ping(ctx, conn, DialOptions{Identity: id, Token: r.Probe}, 5)
	if err != nil {
		return 0, err
	}
	return res.Median(), nil
}

// subscribeAt 在 r 上订阅，把帧送到 out 直到订阅结束。流不在这台上时很快返回 stream.ErrNoStream。
func subscribeAt(ctx context.Context, o ListenOptions, r ListenRelay, out chan<- contract.Frame) error {
	u, err := StreamURL(r.URL)
	if err != nil {
		return err
	}
	conn, err := streamws.Dial(ctx, u)
	if err != nil {
		return err
	}
	sub, err := stream.Subscribe(ctx, conn, stream.SubscribeOptions{Token: o.Token, Identity: o.Identity, Key: o.Key})
	if err != nil {
		return err
	}
	defer sub.Close()
	if o.OnSubscribe != nil {
		o.OnSubscribe(r.URL, nil)
	}
	for f := range sub.C() {
		select {
		case out <- f:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	err = sub.Err()
	if o.OnSubscribe != nil {
		o.OnSubscribe(r.URL, fmt.Errorf("订阅结束：%w", errOr(err, stream.ErrStreamClosed)))
	}
	return err
}

func errOr(err, def error) error {
	if err == nil {
		return def
	}
	return err
}

func credential(err error) bool {
	for _, e := range []error{stream.ErrBadToken, stream.ErrExpired, stream.ErrRevoked, stream.ErrForbidden, stream.ErrHolder, stream.ErrHolderMissing, stream.ErrWrongStream} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}
