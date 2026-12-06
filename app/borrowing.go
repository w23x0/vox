package main

// 「经别的电脑」：把别人（或自己另一台电脑）借给本机的模型加进来。主人在「模型」页填对方的地址和对方签给本机的凭证，
// App 交给内核：内核问出对方有哪些模型，和本机同名的合成路线，开会话时按延迟和安全等级选在哪台机器上调。
// App 不选路，只在面板上显示内核选了谁（用这里起的名字）。

import (
	"context"
	"errors"
	"fmt"
	"log"

	"github.com/w23x0/Vox/app/borrow"
	"github.com/w23x0/Vox/app/pipeline"
	"github.com/w23x0/Vox/contract"
	nodedrv "github.com/w23x0/Vox/drivers/node"
	"github.com/w23x0/Vox/stream"
)

// BorrowStatus 是「经别的电脑」的整块状态。
type BorrowStatus struct {
	Machines []BorrowedMachine `json:"machines"`
	Error    string            `json:"error,omitempty"` // 名单读不出来的原因
}

// BorrowedMachine 是一台借来的机器，加上正经它调模型的会话数。
type BorrowedMachine struct {
	borrow.Status
	Active int `json:"active"`
}

func (s *VoxService) loadBorrow() {
	p, err := borrow.DefaultPath()
	if err == nil {
		s.borrow, err = borrow.Load(p)
	}
	if err != nil {
		log.Printf("借来的机器：%v", err)
		s.borrow, s.bErr = nil, err.Error()
	}
}

// Borrowed 列出借来的机器。
func (s *VoxService) Borrowed() BorrowStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.borrowStatusLocked()
}

func (s *VoxService) borrowStatusLocked() BorrowStatus {
	st := BorrowStatus{Machines: []BorrowedMachine{}, Error: s.bErr}
	if s.borrow == nil {
		return st
	}
	active := map[string]int{}
	if s.tenant != nil {
		for _, si := range s.tenant.Sessions() {
			if si.Node != "" {
				active[si.Node]++
			}
		}
	}
	for _, m := range s.borrow.Status() {
		st.Machines = append(st.Machines, BorrowedMachine{Status: m, Active: active[m.ID]})
	}
	return st
}

func selfIdentity() (*stream.Identity, error) {
	p, err := stream.DefaultIdentityPath()
	if err != nil {
		return nil, err
	}
	return stream.LoadOrCreateIdentity(p)
}

// AddBorrowed 加一台借来的机器：先连上对方问它借给本机哪些模型，问到了才存。同一台机器再加一次 = 更新它的地址和凭证。
func (s *VoxService) AddBorrowed(r borrow.Request) (BorrowStatus, error) {
	s.mu.Lock()
	ok := s.borrow != nil
	s.mu.Unlock()
	if !ok {
		return s.Borrowed(), errors.New("借来的机器的名单不可用：" + s.bErr)
	}
	self, err := selfIdentity()
	if err != nil {
		return s.Borrowed(), fmt.Errorf("读取本机的机器身份失败：%w", err)
	}
	// 连对方不拿锁：可能要等好几秒。
	e, err := borrow.Discover(context.Background(), r, self, "")
	if err != nil {
		return s.Borrowed(), err
	}
	return s.changeBorrow("添加别的电脑", func() error { return s.borrow.Put(e) })
}

// RefreshBorrowed 重新问一台机器借给本机哪些模型（对方填了新的密钥之后）。
func (s *VoxService) RefreshBorrowed(id string) (BorrowStatus, error) {
	s.mu.Lock()
	var e borrow.Entry
	var ok bool
	if s.borrow != nil {
		e, ok = s.borrow.Get(id)
	}
	s.mu.Unlock()
	if !ok {
		return s.Borrowed(), errors.New("名单里没有这台电脑")
	}
	self, err := selfIdentity()
	if err != nil {
		return s.Borrowed(), fmt.Errorf("读取本机的机器身份失败：%w", err)
	}
	ne, err := borrow.Discover(context.Background(), borrow.Request{Name: e.Name, Addr: e.URL, Token: e.Token, Mine: e.Mine}, self, e.Identity)
	if err != nil {
		return s.Borrowed(), err
	}
	return s.changeBorrow("刷新", func() error { return s.borrow.Put(ne) })
}

// SetBorrowedMine 标记一台借来的机器是不是自己的电脑（只影响显示的安全等级和「最低安全等级」的判断）。
func (s *VoxService) SetBorrowedMine(id string, mine bool) (BorrowStatus, error) {
	return s.changeBorrow("修改", func() error {
		e, ok := s.borrow.Get(id)
		if !ok {
			return errors.New("名单里没有这台电脑")
		}
		e.Mine = mine
		return s.borrow.Put(e)
	})
}

// SetBorrowedSend 打开或关闭「把我说的话送过去」：本机说话时字也推到这台机器上显示。
// 正在说话时立即生效（由谁调模型不变），不用重建租户。
func (s *VoxService) SetBorrowedSend(id string, on bool) (BorrowStatus, error) {
	s.mu.Lock()
	if s.borrow == nil {
		defer s.mu.Unlock()
		return s.borrowStatusLocked(), errors.New("借来的机器的名单不可用：" + s.bErr)
	}
	if err := s.borrow.SetSend(id, on); err != nil {
		defer s.mu.Unlock()
		return s.borrowStatusLocked(), err
	}
	p := s.running[pipeline.Speak]
	var recv []contract.Receiver
	if p != nil {
		recv = s.receiversLocked()
	}
	st := s.borrowStatusLocked()
	s.mu.Unlock()
	// 不持锁交给会话：对方调模型时要把新的一组发过去，状态回调里还要用到名字。
	if p != nil {
		if err := p.SetDeliver(recv); err != nil {
			return st, fmt.Errorf("已记下，但这次说话里没换成：%w（下次开始说话时生效）", err)
		}
	}
	return st, nil
}

// receiversLocked 是这次说话字还要送到的机器。凭证坏了的跳过（记日志），不挡说话。
func (s *VoxService) receiversLocked() []contract.Receiver {
	if s.borrow == nil {
		return nil
	}
	cfgs, names := s.borrow.Receivers()
	var out []contract.Receiver
	for i, c := range cfgs {
		r, err := nodedrv.NewReceiver(c)
		if err != nil {
			log.Printf("送字给 %s：%v", names[i], err)
			continue
		}
		out = append(out, r)
	}
	return out
}

// RemoveBorrowed 不再借这台机器的模型。
func (s *VoxService) RemoveBorrowed(id string) (BorrowStatus, error) {
	return s.changeBorrow("移除", func() error { return s.borrow.Remove(id) })
}

// changeBorrow 改名单并重建租户。重建会打断进行中的会话，所以和换密钥一样，有会话在用时不改。
func (s *VoxService) changeBorrow(what string, f func() error) (BorrowStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.borrow == nil {
		return s.borrowStatusLocked(), errors.New("借来的机器的名单不可用：" + s.bErr)
	}
	if err := s.busyLocked(what + "别的电脑"); err != nil {
		return s.borrowStatusLocked(), err
	}
	if err := f(); err != nil {
		return s.borrowStatusLocked(), fmt.Errorf("保存失败：%w", err)
	}
	if err := s.rebuild(); err != nil {
		return s.borrowStatusLocked(), err
	}
	return s.borrowStatusLocked(), nil
}

// borrowedName 给面板显示路线用：借来的机器显示这里起的名字。
func (s *VoxService) borrowedName(id string) string {
	s.mu.Lock()
	b := s.borrow
	s.mu.Unlock()
	if b == nil {
		return ""
	}
	return b.Name(id)
}
