package httpgw

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway"
	"github.com/w23x0/Vox/node"
)

// 本机名下的字幕流（「B 直接看 A 的字」）：建流、给听的人签邀请、撤销。开会话时在 /v1/unary、/v1/stream
// 的 deliver 或 /v1/ws 的 ?deliver= 里写流 ID，选中的中继就把字直接写进这条流，听的人在中继上收。
// 流和凭证都由本机身份签，所以这些接口和开会话一样要本机令牌。

func (s *server) deliverer() gateway.Deliverer {
	if s.captions == nil {
		return nil // 别把 nil 指针装进接口：那样接口不为 nil
	}
	return s.captions
}

func (s *server) captionRoutes(mux *http.ServeMux) {
	need := func(h func(http.ResponseWriter, *http.Request, *engine.Tenant)) http.HandlerFunc {
		return s.withTenant(func(w http.ResponseWriter, r *http.Request, t *engine.Tenant) {
			if s.captions == nil {
				writeErr(w, http.StatusServiceUnavailable, "这台没有机器身份，不能持有字幕流")
				return
			}
			h(w, r, t)
		})
	}
	mux.HandleFunc("GET /v1/captions", need(func(w http.ResponseWriter, _ *http.Request, _ *engine.Tenant) {
		writeJSON(w, http.StatusOK, s.captions.List())
	}))
	mux.HandleFunc("POST /v1/captions", need(func(w http.ResponseWriter, r *http.Request, _ *engine.Tenant) {
		var req struct {
			ID    string `json:"id"`
			Plain bool   `json:"plain"`
		}
		if !decode(w, r, &req) {
			return
		}
		ci, err := s.captions.Create(strings.TrimSpace(req.ID), req.Plain)
		if errors.Is(err, node.ErrCaptionDup) {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, ci)
	}))
	mux.HandleFunc("GET /v1/captions/{id}", need(func(w http.ResponseWriter, r *http.Request, _ *engine.Tenant) {
		ci, ok := s.captions.Get(r.PathValue("id"))
		if !ok {
			writeErr(w, http.StatusNotFound, "no such caption stream")
			return
		}
		writeJSON(w, http.StatusOK, ci)
	}))
	mux.HandleFunc("DELETE /v1/captions/{id}", need(func(w http.ResponseWriter, r *http.Request, _ *engine.Tenant) {
		if err := s.captions.Remove(r.PathValue("id")); err != nil {
			writeErr(w, gateway.HTTPStatus(err), err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("POST /v1/captions/{id}/listeners", need(s.addListener))
	mux.HandleFunc("DELETE /v1/captions/{id}/listeners/{machine}", need(func(w http.ResponseWriter, r *http.Request, _ *engine.Tenant) {
		err := s.captions.RemoveListener(r.Context(), r.PathValue("id"), r.PathValue("machine"))
		switch {
		case errors.Is(err, node.ErrNoListener):
			writeErr(w, http.StatusNotFound, err.Error())
		case err != nil:
			writeErr(w, gateway.HTTPStatus(err), err.Error())
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
}

// addListener 把听的人加进名单（已在名单里就沿用他的订阅凭证），按现在的中继生成邀请。
// profile 是开会话时要用的路线：候选中继从它里面取；不写就取这个租户经过的所有能代送的机器。
func (s *server) addListener(w http.ResponseWriter, r *http.Request, t *engine.Tenant) {
	var req struct {
		Machine string `json:"machine"`
		Name    string `json:"name"`
		Profile string `json:"profile"`
		TTL     string `json:"ttl"`
	}
	if !decode(w, r, &req) {
		return
	}
	var ttl time.Duration
	if req.TTL != "" {
		var err error
		if ttl, err = time.ParseDuration(req.TTL); err != nil || ttl <= 0 {
			writeErr(w, http.StatusBadRequest, "ttl 要写成 720h 这样的时长")
			return
		}
	}
	id, machine := r.PathValue("id"), strings.TrimSpace(req.Machine)
	if _, ok := s.captions.Get(id); !ok {
		writeErr(w, http.StatusNotFound, "no such caption stream")
		return
	}
	// 先取中继再加听众：一台中继都没有时不往名单里加人。「只能量」凭证和新签的订阅凭证一样长（沿用旧订阅凭证时
	// 可能比它长一点，只能量延迟，无妨），也不会晚于本机调那台的凭证。
	if ttl <= 0 {
		ttl = node.DefaultInviteTTL
	}
	relays, err := t.ListenRelays(req.Profile, machine, time.Now().Add(ttl))
	if err != nil {
		code := gateway.HTTPStatus(err)
		if errors.Is(err, engine.ErrNoRoute) {
			code = http.StatusUnprocessableEntity
		}
		writeErr(w, code, err.Error())
		return
	}
	l, err := s.captions.AddListener(id, machine, strings.TrimSpace(req.Name), ttl)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	lr := make([]node.ListenRelay, len(relays))
	for i, x := range relays {
		lr[i] = node.ListenRelay{URL: x.URL, Probe: x.Probe}
	}
	inv, err := s.captions.Invite(id, machine, lr)
	if err != nil {
		writeErr(w, gateway.HTTPStatus(err), err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"listener": l, "invite": inv.String(), "relays": relays})
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "bad JSON: "+err.Error())
		return false
	}
	return true
}
