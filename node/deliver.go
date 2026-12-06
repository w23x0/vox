package node

import (
	"context"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/stream"
)

// DeliverTTL 是给调模型那台签的写流凭证的有效期。它只在一次调用里用，长到够一场实时翻译即可。
const DeliverTTL = 24 * time.Hour

// Delivery 让 p 的字由调模型的那台直接写进流，听的人在那台上订阅（「B 直接看 A 的字」）。
// 交给 engine.OpenOptions.Deliver。p 是发起方自己内核里的发布：它持有流密钥，负责验听的人、
// 包密钥、撤销；调模型的那台只拿到一张绑定它的凭证。
func Delivery(p *stream.Publication) *contract.Delivery {
	return &contract.Delivery{
		Stream: p.Addr().String(),
		Sealed: p.Sealed(),
		Token: func(node string) (string, error) {
			pub, err := stream.ParseID(node)
			if err != nil {
				return "", err
			}
			r := stream.RightPublish
			if p.Sealed() {
				r |= stream.RightSubscribe // 订阅才能报到、拿到密钥
			}
			t, err := p.Issue(stream.Caveats{Rights: r, NotAfter: time.Now().Add(DeliverTTL), Holder: pub})
			if err != nil {
				return "", err
			}
			return t.String(), nil
		},
		Owner: func(ctx context.Context, conn contract.MsgConn) error {
			return p.Forward(ctx, conn, stream.ForwardOptions{})
		},
	}
}
