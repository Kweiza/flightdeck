package api

import (
	"bytes"
	"encoding/json"
	"net/http"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// itemParentRequest 는 카드 부모 쓰기의 본문이다(POST /api/v1/items/{id}/parent). 행위자 칸은 없다 - 서버가 주체와 세션에서 정한다.
// parent 와 expected_parent 는 「안 보냄」 · null · 좌표 셋을 가르려고 원문으로 받는다(포인터 한 겹은 앞의 둘을 합친다):
//   - parent: 좌표 {item, project?} 면 붙이기, null 이면 떼기, 안 보내면 400.
//   - expected_parent: 안 보내면 맞대지 않음, null 이면 「부모가 없었다」, 좌표면 「그 부모였다」.
//
// session_id 는 본문 최상위다(세션 쓰기 재인가 · 소유 감사가 그 자리를 읽는다).
type itemParentRequest struct {
	Project        string          `json:"project"`
	Parent         json.RawMessage `json:"parent"`
	ExpectedParent json.RawMessage `json:"expected_parent"`
	SessionID      string          `json:"session_id"`
}

// handleItemParent 는 카드의 부모를 바꾸거나 뗀다. 멱등은 업무 트랜잭션이 정본이다 - 미들웨어가 넘긴 키 · 지문(idemTxCallOf)으로
// 서비스가 같은 트랜잭션에서 기록을 읽어 재생하거나 첫 응답 바이트를 남긴다. 응답은 서비스가 지은 바이트 그대로다. 보드 알림(SSE)은
// 바꾼 첫 처리만이다 - unchanged · 재생은 원장 기록도 알림도 0 이다.
func (s *server) handleItemParent(w http.ResponseWriter, r *http.Request) {
	var req itemParentRequest
	if !s.decode(w, r, &req) {
		return
	}
	infoFrom(r.Context()).setSession(req.SessionID)
	in := service.ItemParentInput{Project: req.Project, ItemID: r.PathValue("id"), SessionID: req.SessionID}
	sent, parent, err := parentWire(req.Parent, "parent")
	if err != nil {
		s.fail(w, r, err)
		return
	}
	in.Parent, in.Detach = parent, sent && parent == nil // 안 보냈으면 둘 다 비어 서비스가 400 으로 거절한다
	sent, expected, err := parentWire(req.ExpectedParent, "expected_parent")
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if sent {
		in.Expected = &service.ParentExpect{Parent: expected}
	}
	key, fp := idemTxCallOf(r.Context())
	in.Idem = service.TxIdem{Key: key, FP: fp, ContentType: contentTypeJSON, TTL: s.idem.ttl, Max: s.idem.max}
	s.serveItemParent(w, r, in)
}

// serveItemParent 는 부모 쓰기 한 건을 서비스에 넘기고 응답을 낸다(REST 와 화면의 /ui/parent 가 이 하나를 지난다). 응답은 서비스가 지은
// 바이트 그대로이고, 보드 알림(SSE)은 바꾼 첫 처리만이다 - unchanged · 재생은 원장 기록도 알림도 0 이다.
func (s *server) serveItemParent(w http.ResponseWriter, r *http.Request, in service.ItemParentInput) {
	out, err := s.svc.SetItemParent(r.Context(), in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	switch {
	case out.Replayed:
		w.Header().Set("Idempotency-Replayed", "true")
	case !out.Result.Unchanged:
		// SSE 알림용이다(커밋 뒤). 원장 행(item.parent)은 store 가 부모 칸과 같은 트랜잭션에서 남겼다.
		s.publish(r, store.EventItemParent, out.Result.Project, out.Result.SessionID, map[string]any{
			"item": clip(out.Result.Item, 100), "before": out.Result.Before, "after": out.Result.After,
		})
	}
	s.writeBody(w, r, out.Status, out.ContentType, out.Body) // 재생이면 기록의 상태 그대로다
}

// parentWire 는 원문 칸 하나(parent · expected_parent)를 읽는다: 안 보냈으면 sent 거짓, null 이면 sent 참 · ref nil, 좌표면 그 좌표다
// (item · project 는 다듬지 않는다 - 꼴 판정은 서비스의 parentRefOf 하나). 객체도 null 도 아니면 400 refused 다(쓰기 0).
func parentWire(raw json.RawMessage, field string) (sent bool, ref *model.ItemRef, err error) {
	v := bytes.TrimSpace(raw)
	switch {
	case len(v) == 0:
		return false, nil, nil
	case bytes.Equal(v, []byte("null")):
		return true, nil, nil
	}
	var p parentInput
	if v[0] != '{' || json.Unmarshal(v, &p) != nil {
		return true, nil, &service.RefusedError{What: "parent", Reason: field + " 는 {item, project?} 객체나 null 이어야 한다",
			Guidance: "붙이기는 {\"item\": \"<부모 id>\"}(다른 프로젝트면 project 도), 떼기 · 부모 없음은 null 이다."}
	}
	// project 칸을 빈 글로 보낸 것은 생략(카드의 프로젝트)이 아니다 - 꼴 거절이다. 나머지 꼴(공백 · 제어 문자)은 서비스의 parentRefOf
	// 하나가 잰다(빈 글과 생략은 거기서 구별되지 않아 원문을 가진 여기서만 가른다).
	var named struct {
		Project *string `json:"project"`
	}
	if json.Unmarshal(v, &named) == nil && named.Project != nil && *named.Project == "" {
		return true, nil, &service.RefusedError{What: "parent", Reason: field + " 의 project 가 빈 글이다",
			Guidance: "같은 프로젝트면 project 칸을 빼고, 다른 프로젝트면 그 id 를 준다."}
	}
	return true, p.ref(), nil
}
