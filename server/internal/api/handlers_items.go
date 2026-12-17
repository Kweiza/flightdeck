package api

import (
	"fmt"
	"github.com/kweiza/flightdeck/internal/board"
	"net/http"
	"strings"

	"github.com/kweiza/flightdeck/internal/blob"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 큐 표면 — Q 계층.
//
// 사람이 주는 것은 title·body·paths·after 뿐이다. 상태·랜딩 sha·종속 수·
// 탈락 사유는 전부 서버가 채운다(설계 §3 의 쓰기 권한).

// afterInput 은 선행 조건 하나다. **브랜치 이름을 담을 필드가 없다** —
// 랜딩이 끝나면 브랜치가 지워져 조건이 충족되는 바로 그 순간 해석 불가가 되기 때문이다.
type afterInput struct {
	Item string `json:"item"`
	Job  string `json:"job"`
	SHA  string `json:"sha"`
	// Project 는 **선행 항목이 사는 프로젝트**다(증분 015). 비면 이 항목과 같다.
	Project string `json:"project"`
}

func toAfter(in []afterInput) []model.After {
	if len(in) == 0 {
		return nil
	}
	out := make([]model.After, 0, len(in))
	for _, a := range in {
		out = append(out, model.After{Item: a.Item, Job: a.Job, SHA: a.SHA, Project: a.Project})
	}
	return out
}

type linkInput struct {
	TargetKind string `json:"target_kind"`
	TargetID   string `json:"target_id"`
}

func toLinks(in []linkInput) []model.JudgmentLink {
	if len(in) == 0 {
		return nil
	}
	out := make([]model.JudgmentLink, 0, len(in))
	for _, l := range in {
		out = append(out, model.JudgmentLink{TargetKind: l.TargetKind, TargetID: l.TargetID})
	}
	return out
}

// handleNextItem 은 추천 1건과 **탈락 사유 전부**를 낸다.
//
// ★ 이 경로는 **선점하지 않는다**(Mode=recommended). 설계 §6 의 표가
// "인자 없으면 추천, 인자 있으면 선점"이고, 응답의 Reason 이 그 사실을 문장으로 말한다.
// 집으려면 POST /items/{id}/claim 이다.
func (s *server) handleNextItem(w http.ResponseWriter, r *http.Request) {
	clientDeadline := clientDeadlineOf(r)
	project, ok := s.requireQuery(w, r, "project", "어느 프로젝트의 큐인지 없이는 후보 집합이 없다.")
	if !ok {
		return
	}
	sessionID, ok := s.requireQuery(w, r, "session_id",
		"겹침·선점 판정이 '나'를 알아야 한다 — 자기 발자국을 남의 것으로 세면 자기가 자기를 막는다.")
	if !ok {
		return
	}
	// ★ 형제 큐 미리보기. 기본값 false 이고, 켜도 **추천은 이 프로젝트의 것 하나**다
	//   (service.PickResult.WorkspaceQueues 의 머리말 — 프로젝트를 넘어 순위를 섞지 않는다).
	workspace, werr := queryBool(r, "workspace", false)
	if werr != nil {
		s.writeError(w, r, badRequest("bad_workspace", "workspace 가 불리언이 아니다", "예: workspace=true"))
		return
	}
	infoFrom(r.Context()).setSession(sessionID)
	sessionCC := r.URL.Query().Get("session_cc")
	if !s.checkSessionCC(w, r, sessionID, sessionCC) {
		return
	}
	res, err := s.svc.Pick(r.Context(), service.PickInput{
		Project: project, SessionID: sessionID, SessionCC: sessionCC, Workspace: workspace, ClientDeadline: clientDeadline,
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, res)
}

// handleShowItem 은 항목 하나의 지금 본문 + 개정 이력 + 걸린 판단을 낸다.
//
// ★ **읽기다.** 선점하지 않고 상태를 안 건드린다 — 그래서 **닫힌 항목도 준다**.
// 그것이 이 표면의 존재 이유다: `judgment_link` 를 역방향으로 읽는 길이 `pick` 하나뿐이었고
// 그쪽은 `state='open'` 만 준다. 실측 2026-09-17 — 닫힌 항목에 걸린 판단 1,985건(열린 것은
// 125건)이 그래서 도달 불가였고 그중 ask 가 5건이다.
//
// ★ 자르지 않는다. REST 는 정본이고 예산은 표시 계층(mcpsrv.RenderShow)이 건다 —
// 여기서 자르면 잘렸다는 사실을 아는 계층이 화면 하나로 줄어든다.
func (s *server) handleShowItem(w http.ResponseWriter, r *http.Request) {
	project, ok := s.requireQuery(w, r, "project",
		"항목 id 는 프로젝트마다 독립이라 어느 프로젝트인지 없이는 좌표가 없다.")
	if !ok {
		return
	}
	// ★ session_id 는 **선택**이다. 이 축이 하는 일은 워크스페이스 관문 하나뿐이고
	//   (service.GateTargetProject), 그 관문은 세션을 모르면 판정 근거가 없어 통과시킨다.
	//   읽기라 원장에 귀속할 행도 없다 — `/items/next` 처럼 필수로 두면 세션 없이 셸에서
	//   되짚으려는 사람만 막힌다.
	sessionID := strings.TrimSpace(r.URL.Query().Get("session_id"))
	if sessionID != "" {
		infoFrom(r.Context()).setSession(sessionID)
	}
	res, err := s.svc.ShowItem(r.Context(), service.ShowInput{
		Project: project, SessionID: sessionID, ItemID: r.PathValue("id"),
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, res)
}

// handleListClosedItems 는 닫힌 항목을 최근에 닫힌 순으로 낸다(읽기 전용).
//
// ★ state 는 closed(기본, done·dropped 둘 다) · done · dropped 셋뿐이다. open 을 받지 않는
// 이유: 열린 항목의 정본 목록은 dashboard.json 의 open_items 이고, 여기서도 내면 같은 이름의
// 목록이 두 표면에서 갈린다. 모르는 값은 조용히 기본값으로 접지 않고 거절한다 — 오타가
// "끝난 것이 없다"로 읽히면 안 된다.
func (s *server) handleListClosedItems(w http.ResponseWriter, r *http.Request) {
	project, ok := s.requireQuery(w, r, "project",
		"항목 id 는 프로젝트마다 독립이라 어느 프로젝트의 목록인지 없이는 좌표가 없다.")
	if !ok {
		return
	}
	var state model.ItemState
	switch raw := strings.TrimSpace(r.URL.Query().Get("state")); raw {
	case "", "closed":
	case string(model.ItemDone), string(model.ItemDropped):
		state = model.ItemState(raw)
	default:
		s.writeError(w, r, badRequest("bad_state", "state 는 closed · done · dropped 중 하나다",
			"열린 항목은 GET /api/v1/dashboard.json?project=… 의 open_items 가 낸다."))
		return
	}
	limit, err := queryInt(r, "limit", 50)
	if err != nil {
		s.writeError(w, r, badRequest("bad_limit", "limit 이 정수가 아니다", "예: limit=50"))
		return
	}
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	items, total, err := s.st.ListClosed(r.Context(), project, state, limit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if items == nil {
		items = []model.Item{}
	}
	stateName := string(state)
	if stateName == "" {
		stateName = "closed"
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"project": project, "state": stateName, "limit": limit, "count": len(items), "total": total, "items": items,
	})
}

type addItemRequest struct {
	Project   string       `json:"project"`
	SessionID string       `json:"session_id"`
	ID        string       `json:"id"`
	Title     string       `json:"title" nul:"text"`
	Body      string       `json:"body" nul:"text"`
	Paths     []string     `json:"paths"`
	Labels    []string     `json:"labels" nul:"text"`
	After     []afterInput `json:"after"`
	// Parent 는 이 항목의 부모다(생략 · null 이면 부모 없음). after 원소와 같은 낱말이다 - item 필수, project 는 다른 프로젝트일 때만.
	Parent *parentInput `json:"parent"`
	// Decision · Lines 는 카드 칸이다 - 전용 경로 POST /api/v1/items/card 만 받는다(card_convention.go). 옛 경로에 오면 400 card_fields_route.
	Decision *board.DecisionInput `json:"decision"`
	Lines    *board.LinesInput    `json:"lines"`
}

// parentInput 은 부모 좌표 하나다(after 원소의 item · project 와 같은 낱말). 문자열 하나(「프로젝트/id」)로 받지 않는다 - 항목 id 에
// `/` 가 들어간다.
type parentInput struct {
	Item    string `json:"item"`
	Project string `json:"project"`
}

func (p *parentInput) ref() *model.ItemRef {
	if p == nil {
		return nil
	}
	return &model.ItemRef{Project: p.Project, Item: p.Item}
}

// handleAddItem 은 큐 항목을 만든다(칸 없는 등록 - 칸이 오면 400 card_fields_route).
func (s *server) handleAddItem(w http.ResponseWriter, r *http.Request) {
	var req addItemRequest
	if s.decode(w, r, &req) {
		s.addItemOn(w, r, req, false)
	}
}

// handleAddItemCard 는 카드 칸(decision · lines)이 있는 등록이다(POST /api/v1/items/card).
func (s *server) handleAddItemCard(w http.ResponseWriter, r *http.Request) {
	var req addItemRequest
	if s.decode(w, r, &req) {
		s.addItemOn(w, r, req, true)
	}
}

// addItemOn 은 두 경로(칸 없음 · 칸)의 같은 처리다. card 면 칸을 받고, 아니면 칸이 오면 400 card_fields_route 다.
func (s *server) addItemOn(w http.ResponseWriter, r *http.Request, req addItemRequest, card bool) {
	infoFrom(r.Context()).setSession(req.SessionID)
	cf := cardFieldsOf(req.Decision, req.Lines)
	if s.refuseCardFieldsRoute(w, r, card, hasCardFields(req.Decision, req.Lines), "POST /api/v1/items/card") {
		return
	}
	s.serveAddItem(w, r, service.AddItemInput{
		Project: req.Project, SessionID: req.SessionID, ID: req.ID,
		Title: req.Title, Body: req.Body, Paths: req.Paths, Labels: req.Labels,
		After: toAfter(req.After), Parent: req.Parent.ref(), Card: cf,
	})
}

// serveAddItem 은 REST 등록 하나를 하고 응답한다(201 service.AddedItem - 서버 보드의 새 카드 handleUIAdd 와 같은 꼴 · 같은 알림 publishAdd).
//
// ★ 멱등은 업무 트랜잭션이 정본이다(replayItemAdd - txLedgerRule, service.AddAsk): 첫 201 을 카드 · 알림과 같은 트랜잭션에 봉인한다.
// 미들웨어 기록은 커밋 뒤라, 그 틈에 재기동이 끼면 같은 키의 재시도가 첫 201 대신 중복 거절을 받고, 그사이 카드가 다른 프로젝트로
// 옮겨졌으면 옛 좌표에 카드와 알림이 다시 생겼다. 같은 키의 재시도는 지금 주체 · 세션 관문을 지난 뒤 첫 응답 바이트를 받는다.
func (s *server) serveAddItem(w http.ResponseWriter, r *http.Request, in service.AddItemInput) {
	out, err := s.svc.AddAsk(r.Context(), in, s.uiTxIdem(r, nil))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if out.Replayed {
		w.Header().Set("Idempotency-Replayed", "true")
	} else {
		s.publishAdd(r, out.Result.Item, in.SessionID)
	}
	s.writeBody(w, r, out.Status, out.ContentType, out.Body)
}

// publishAdd 는 등록의 SSE 알림이다(REST 등록 · 보드의 새 카드). 알림은 등록이 판정한 프로젝트(쓴 뒤 다시 읽은 행)로 낸다 - 요청 글자가 아니다.
func (s *server) publishAdd(r *http.Request, it model.Item, sessionID string) {
	s.publish(r, "item.add", it.Project, sessionID, map[string]any{"item": clip(it.ID, 100)})
}

type claimRequest struct {
	Project   string `json:"project"`
	SessionID string `json:"session_id"`
	// SessionCC 는 이 요청을 만든 대화다(요청을 만들 때 본 session_id 행의 cc). 생략은 밝히지 않음이다(옛 클라이언트) - checkSessionCC.
	SessionCC string `json:"session_cc"`
	// ItemIDs 는 묶음 선점이다. **선두를 포함한 순서대로**이고, 비면 경로 id 단독 선점이다.
	//
	// ★ 라우트를 안 늘린 이유: 새 라우트는 "어느 것을 써야 하나"를 새 개념으로 만든다(설계 §1②).
	// 경로에 선두가 남아 있으므로 멱등 키·오프라인 거절·이벤트 라벨이 그대로 산다.
	ItemIDs []string `json:"item_ids"`
	// Window · WindowCred 는 요청 창의 좌표 · 증표다(선택 - 표시 전용). 남의 선점 거절(claim_held)이 이 창의 앞 대화가 쥔 선점이면 처방에
	// `--take` 한 줄을 덧붙인다(service.markTakeable). 선점 판정에는 안 쓴다 - 옛 서버는 이 칸을 버리고 표시가 없을 뿐이다.
	Window     string `json:"window,omitempty"`
	WindowCred string `json:"window_cred,omitempty"`
	// Visit 는 요청 창의 지금 방문 순번이다(선택 - 표시 전용, service.PickInput.Visit). 비면 넘겨받기 한 줄이 서지 않는다.
	Visit int64 `json:"visit,omitempty"`
}

// handleClaimItem 은 지정한 항목을 선점하거나 **맥락을 다시 낸다**(재개 경로).
//
// 이미 자기 선점이면 거절이 아니다 — 컨텍스트가 날아가 같은 워크트리로 돌아온 세션이
// 가장 절실하게 맥락을 부르는 순간이라, 거기서 거절하면 되찾을 길이 없다.
func (s *server) handleClaimItem(w http.ResponseWriter, r *http.Request) {
	clientDeadline := clientDeadlineOf(r)
	var req claimRequest
	if !s.decode(w, r, &req) {
		return
	}
	infoFrom(r.Context()).setSession(req.SessionID)

	// 경로의 항목과 item_ids 의 선두가 어긋나면 거절한다. 합치거나 한쪽을 우선하면
	// "무엇을 집었는가"가 모호해지고, 선두 id 가 곧 브랜치 이름이 된다 — pick 응답이
	// 나르는 것 중 가장 중요한 사실이라 짐작으로 메우지 않는다. 아직 s.svc.Pick 을
	// 안 불렀으니 쓰기는 하나도 안 열렸다.
	//
	// ★ 비교는 **트림한 값끼리** 한다 — service 가 이미 그렇게 보기 때문이다.
	//
	// 아래 s.svc.Pick 이 받는 item_ids 는 service 의 dedupeIDs 를 지나며 TrimSpace
	// 된다(service/pick.go). 그래서 여기서 바이트로 비교하면 선두에 공백 하나 붙은
	// 같은 요청이 **문에 따라 답이 갈린다**: REST 는 400 으로 걷어내고, service 를
	// 직접 부르는 쪽(mcpsrv 하네스 등)은 통과시켜 트림된 값을 브랜치로 삼는다.
	// 두 파일 중 어느 쪽만 봐도 그 자리는 옳아 보여, 이 빈 칸은 어느 diff 에도
	// 안 나타난다. 정규화 지점을 한 군데로 맞추는 것이 유일한 봉합이다.
	//
	// 사유에도 **트림한 값**을 찍는다. 원문 바이트를 그대로 내면 화면에서 두 값이
	// 똑같아 보이는데 거절된 꼴이 되고, 그러면 고칠 곳을 못 찾는다.
	pathID := r.PathValue("id")
	if len(req.ItemIDs) > 0 {
		lead, want := strings.TrimSpace(req.ItemIDs[0]), strings.TrimSpace(pathID)
		if lead != want {
			s.fail(w, r, &service.RefusedError{What: "claim",
				Reason: fmt.Sprintf("경로의 항목(%s)과 item_ids 의 선두(%s)가 다르다",
					clip(want, 64), clip(lead, 64)),
				Guidance: "선두가 브랜치 이름이 된다 — 경로와 item_ids[0] 을 같게 맞춰라."})
			return
		}
	}

	if !s.checkSessionCC(w, r, req.SessionID, req.SessionCC) {
		return
	}
	in := service.PickInput{Project: req.Project, SessionID: req.SessionID, SessionCC: req.SessionCC, ItemID: pathID}
	if len(req.ItemIDs) > 0 {
		in = service.PickInput{Project: req.Project, SessionID: req.SessionID, SessionCC: req.SessionCC, ItemIDs: req.ItemIDs}
	}
	in.Window, in.Visit = store.LaunchWindow{Window: req.Window, Cred: req.WindowCred}, req.Visit
	in.ClientDeadline = clientDeadline
	// 거절 구성원이 있는 묶음의 200 은 서비스가 이 키 · 지문으로 영속 공통 표에 남긴다(service.sealPartialClaim) - 미들웨어는 이 라우트를
	// 메모리 표에만 남기므로(JudgePersistIdempotency), 재기동 뒤 같은 키는 그 기록을 영속 조회로 찾아 재생한다.
	key, fp := idemTxCallOf(r.Context())
	in.Idem = service.TxIdem{Key: key, FP: fp, ContentType: contentTypeJSON, TTL: s.idem.ttl, Max: s.idem.max}
	res, err := s.svc.Pick(r.Context(), in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.publishPick(r, req.Project, req.SessionID, res, false)
	s.writeJSON(w, r, http.StatusOK, res)
}

// publishPick 은 선점 한 번(claim · take)의 발행 자리 하나다 - 두 경로가 같은 꼴(item.<mode>, 항목 · 겹침 수)을 내고, 넘겨받기만 take 를
// 더 싣는다.
func (s *server) publishPick(r *http.Request, project, sessionID string, res service.PickResult, take bool) {
	payload := map[string]any{"item": clip(r.PathValue("id"), 100), "overlaps": len(res.Overlaps)}
	if take {
		payload["take"] = true
	}
	s.publish(r, "item."+string(res.Mode), project, sessionID, payload)
}

// takeRequest 는 POST /api/v1/items/{id}/take 의 본문이다: 요청 카드 · 그 대화와 이 창의 좌표 · 증표 · 지금 방문 순번(클라이언트가 호출을
// 시작할 때 증표 파일에서 읽은 그 대화의 방문 - 필수, service.TakeInput.Visit). 항목은 경로의 하나뿐이다(묶음 · 반납 · 회수 사유 칸이 없다 -
// 넘겨받기는 항목 하나를 지목해서만).
type takeRequest struct {
	Project    string `json:"project"`
	SessionID  string `json:"session_id"`
	SessionCC  string `json:"session_cc"`
	Window     string `json:"window"`
	WindowCred string `json:"window_cred"`
	Visit      int64  `json:"visit"`
}

// handleTakeItem 은 같은 창의 앞 대화가 쥔 선점 하나를 넘겨받는다(service.Take). 응답은 지정 pick 과 같은 꼴에 taken_from 을 싣는다.
func (s *server) handleTakeItem(w http.ResponseWriter, r *http.Request) {
	var req takeRequest
	if !s.decode(w, r, &req) {
		return
	}
	infoFrom(r.Context()).setSession(req.SessionID)
	if !s.checkSessionCC(w, r, req.SessionID, req.SessionCC) {
		return
	}
	res, err := s.svc.Take(r.Context(), service.TakeInput{Project: req.Project, SessionID: req.SessionID, SessionCC: req.SessionCC,
		ItemID: r.PathValue("id"), Window: store.LaunchWindow{Window: req.Window, Cred: req.WindowCred}, Visit: req.Visit})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	project := req.Project
	if res.Item != nil {
		project = res.Item.Project
	}
	s.publishPick(r, project, req.SessionID, res, true)
	s.writeJSON(w, r, http.StatusOK, res)
}

// claimReleaseRequest 는 POST /api/v1/items/{id}/claim/release 의 본문이다.
//
// session_id 가 **없다**(레인 회수와 같은 판정) — 세션 정체가 (machine, worktree,
// cc_session_id) 라 죽은 세션 명의로는 아무 호출도 못 하고, 회수하는 사람은 대개
// 그 세션이 아니다. 세션을 요구하는 순간 탈출구가 다시 막힌다.
type claimReleaseRequest struct {
	Project string `json:"project"`
	Actor   string `json:"actor" nul:"text"`  // 자기 신고(누가 회수했다고 적었나). 행위자는 주체다 - 이 값은 판단 본문의 「자기 신고」로만 남는다
	Reason  string `json:"reason" nul:"text"` // 왜. **비면 service 가 거절한다**
}

// handleReclaimClaim 은 사람이 선점 하나를 회수한다.
//
// 로직의 정본은 service.ReclaimClaim — web 대시보드 폼·CLI `fd claim release` 와
// **같은 함수**다. 자동 만료가 아니다: 사람이 신호 나이·발자국을 본 뒤 부르는 자리라
// 사유가 필수이고, 회수 행위가 judgment(decision) 하나로 원장에 남는다.
func (s *server) handleReclaimClaim(w http.ResponseWriter, r *http.Request) {
	var req claimReleaseRequest
	if !s.decode(w, r, &req) {
		return
	}
	// REST 는 본 상태 · 업무 Tx 키 없이 부른다(멱등은 미들웨어 메모리 표 - JudgePersistIdempotency 의 회수 갈래).
	s.serveReclaim(w, r, service.ReclaimInput{Project: req.Project, ItemID: strings.TrimSpace(r.PathValue("id")),
		Claimed: req.Actor, Reason: req.Reason})
}

// serveReclaim 은 선점 회수 하나를 하고 낸다 - REST(handleReclaimClaim)와 화면(handleUIReclaim)이 같이 쓴다. 응답은 서비스가 지은 바이트
// 그대로다(첫 처리는 결과를 직렬화한 것, 재생은 첫 응답). SSE 알림은 첫 처리만 한다.
func (s *server) serveReclaim(w http.ResponseWriter, r *http.Request, in service.ReclaimInput) {
	out, err := s.svc.Reclaim(r.Context(), in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// 회수당한 세션을 액세스 로그의 좌표로 삼는다 — 요청 본문에는 그 세션이 없고,
	// "누구의 선점이 끊겼나"가 이 한 줄에서 답해져야 한다.
	infoFrom(r.Context()).setSession(out.Result.Holder)
	if out.Replayed {
		w.Header().Set("Idempotency-Replayed", "true")
	} else {
		s.publish(r, "claim.reclaim", in.Project, out.Result.Holder, store.ActorPayload(principal(r), in.Claimed, map[string]any{
			"item": clip(out.Result.Item, 100),
		}))
	}
	s.writeBody(w, r, out.Status, out.ContentType, out.Body)
}

// claimLeaveRequest 는 POST /api/v1/claims/leave 의 본문이다.
//
// ★ 회수와 정반대로 **session_id 가 필수다.** 회수는 세션을 요구하면 탈출구가 막히지만
// (죽은 세션 명의로는 아무 호출도 못 한다), 반납은 "누구 것을 놓는가"가 세션으로만
// 정해진다 — 세션 없는 반납은 반납이 아니라 회수다. item_id 는 선택이고, 비면 이
// 세션이 쥔 전부가 대상이다(묶음은 함께 집히므로 함께 놓인다).
type claimLeaveRequest struct {
	Project   string `json:"project"`
	SessionID string `json:"session_id"`
	// SessionCC 는 이 놓기를 만든 대화다(비면 밝히지 않음 - 같은 대화의 다른 카드가 쥔 선점을 놓는 갈래가 없다, service.LeaveInput).
	SessionCC string `json:"session_cc"`
	ItemID    string `json:"item_id"`
	Reason    string `json:"reason" nul:"text"` // 왜 안 했나. **비면 service 가 거절한다**
}

// handleLeaveClaim 은 살아 있는 세션이 자기 선점을 놓는다.
//
// 로직의 정본은 service.LeaveClaim — MCP 의 `pick(leave:…)` 가 이 경로로 온다.
// 회수(handleReclaimClaim)와 **다른 함수**인 이유는 판정이 반대이기 때문이다:
// 회수는 "관측한 점유자 == 지금 점유자"를 방벽으로 세우고, 반납은 "점유자 == 나"를 세운다.
func (s *server) handleLeaveClaim(w http.ResponseWriter, r *http.Request) {
	var req claimLeaveRequest
	if !s.decode(w, r, &req) {
		return
	}
	res, err := s.svc.LeaveClaim(r.Context(), service.LeaveInput{
		Project: req.Project, SessionID: strings.TrimSpace(req.SessionID), SessionCC: req.SessionCC,
		ItemID: strings.TrimSpace(req.ItemID), Reason: req.Reason,
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.publish(r, "claim.leave", req.Project, res.Session, map[string]any{
		"items": res.Items, "count": len(res.Items),
	})
	s.writeJSON(w, r, http.StatusOK, res)
}

type followupRequest struct {
	ID     string       `json:"id"`
	Title  string       `json:"title" nul:"text"`
	Body   string       `json:"body" nul:"text"`
	Paths  []string     `json:"paths"`
	Labels []string     `json:"labels" nul:"text"`
	After  []afterInput `json:"after"`
	// Project 는 이 후속이 만들어질 프로젝트다(증분 015). 비면 마무리하는 항목과 같다.
	Project string `json:"project"`
	// Decision · Lines 는 카드 칸이다 - 전용 경로 POST /api/v1/items/{id}/finish/card 만 받는다.
	Decision *board.DecisionInput `json:"decision"`
	Lines    *board.LinesInput    `json:"lines"`
}

type finishRequest struct {
	Project   string `json:"project"`
	SessionID string `json:"session_id"`
	// SessionCC 는 이 요청을 만든 대화다(요청을 만들 때 본 session_id 행의 cc). 생략은 밝히지 않음이다(옛 클라이언트) - checkSessionCC.
	SessionCC   string            `json:"session_cc"`
	Outcome     string            `json:"outcome"`
	Title       string            `json:"title" nul:"text"`
	Body        string            `json:"body" nul:"text"`
	CloseReason string            `json:"close_reason" nul:"text"`
	Followups   []followupRequest `json:"followups"`
	Links       []linkInput       `json:"links"`
	// ExpectTurn 은 차례 조건이다(작업자 닫기의 다시 태우기만 싣는다 - 처음 진입 id, 0 · 생략은 조건 없음). 지금 열린 물은 차례가 다르면
	// 409 turn_changed. 음수는 400 이다.
	ExpectTurn int64 `json:"expect_turn"`
	// ExpectMark 는 세대 조건이다(다시 태우기만 싣는다 - 물은 세션을 정한 기록 id, 0 · 생략은 조건 없음). 그 사이 넘겨졌거나 옮겨졌으면
	// 409 receiver_changed. 음수는 400 이다.
	ExpectMark int64 `json:"expect_mark"`
}

// handleFinishItem 은 판단 저장 + 후속 등록 + 항목 종료 + 자원 반납을 **한 호출**로 한다.
//
// 넷 중 하나라도 실패하면 전부 롤백된다 — 그래서 검산할 순서 자체가 없다.
// body 없이 부르면 무엇을 적어야 하는지가 거절 사유의 처방으로 그 자리에서 나온다.
func (s *server) handleFinishItem(w http.ResponseWriter, r *http.Request) {
	var req finishRequest
	if s.decode(w, r, &req) {
		s.finishItemOn(w, r, req, false)
	}
}

// handleFinishItemCard 는 후속에 카드 칸이 있는 마무리다(POST /api/v1/items/{id}/finish/card).
func (s *server) handleFinishItemCard(w http.ResponseWriter, r *http.Request) {
	var req finishRequest
	if s.decode(w, r, &req) {
		s.finishItemOn(w, r, req, true)
	}
}

// finishItemOn 은 두 경로(칸 없음 · 칸)의 같은 처리다. card 면 칸을 받고, 아니면 칸이 오면 400 card_fields_route 다.
func (s *server) finishItemOn(w http.ResponseWriter, r *http.Request, req finishRequest, card bool) {
	infoFrom(r.Context()).setSession(req.SessionID)
	has := false
	for _, f := range req.Followups {
		has = has || hasCardFields(f.Decision, f.Lines)
	}
	if s.refuseCardFieldsRoute(w, r, card, has, "POST /api/v1/items/{id}/finish/card") {
		return
	}
	if req.ExpectTurn < 0 {
		s.writeError(w, r, badRequest("bad_expect_turn", "expect_turn 은 0 이상이다",
			"차례 조건은 물은 차례의 처음 진입 id(양수)다. 조건 없이 닫으려면 칸을 빼라."))
		return
	}
	if req.ExpectMark < 0 {
		s.writeError(w, r, badRequest("bad_expect_mark", "expect_mark 은 0 이상이다",
			"세대 조건은 물은 세션을 정한 기록 id(양수)다. 조건 없이 닫으려면 칸을 빼라."))
		return
	}
	if !s.checkSessionCC(w, r, req.SessionID, req.SessionCC) {
		return
	}
	in := service.FinishInput{
		Project: req.Project, SessionID: req.SessionID, SessionCC: req.SessionCC, ItemID: r.PathValue("id"),
		Outcome: model.ItemState(req.Outcome), Title: req.Title, Body: req.Body,
		CloseReason: req.CloseReason, Links: toLinks(req.Links), ExpectTurn: req.ExpectTurn, ExpectMark: req.ExpectMark,
		Idem: s.sealIdem(r),
	}
	for _, f := range req.Followups {
		in.Followups = append(in.Followups, service.FollowupInput{
			ID: f.ID, Title: f.Title, Body: f.Body,
			Paths: f.Paths, Labels: f.Labels, After: toAfter(f.After), Project: f.Project,
			Card: cardFieldsOf(f.Decision, f.Lines),
		})
	}
	res, err := s.svc.Finish(r.Context(), in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.publish(r, "item.finish", req.Project, req.SessionID, map[string]any{
		"item": clip(in.ItemID, 100), "mode": req.Outcome,
		"count": len(res.Followups), "released": len(res.Released),
	})
	s.writeJSON(w, r, http.StatusOK, res)
}

// moveRequest 는 항목을 다른 프로젝트로 옮기는 요청이다.
//
// PATCH 를 열지 않고 전용 동사를 쓴다 — 항목 표면에 PATCH 가 생기면 "무엇까지
// 고칠 수 있나"가 열린 질문이 되고, 그 질문은 이 자리에서 답할 것이 아니다.
type moveRequest struct {
	Project   string `json:"project"`
	SessionID string `json:"session_id"`
	To        string `json:"to"`
}

func (s *server) handleMoveItem(w http.ResponseWriter, r *http.Request) {
	var req moveRequest
	if !s.decode(w, r, &req) {
		return
	}
	infoFrom(r.Context()).setSession(req.SessionID)
	res, err := s.svc.MoveItem(r.Context(), service.MoveInput{
		Project: req.Project, SessionID: req.SessionID,
		ItemID: r.PathValue("id"), To: req.To,
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// ★ 원장에 남긴다. 조용히 옮기면 "왜 이 항목이 여기 있나"에 답할 자리가 없어진다 —
	// 그리고 이 명령이 존재하는 이유 자체가 그 질문에 답하지 못해서다.
	s.publish(r, "item.move", req.Project, req.SessionID, map[string]any{
		"item": clip(res.Item.ID, 100), "from": clip(res.From, 64), "to": clip(res.To, 64),
		"count": res.CrossRefs,
	})
	s.writeJSON(w, r, http.StatusOK, res)
}

// cutAfterRequest 는 항목에 걸린 선행 하나를 끊는 요청이다.
//
// move 와 같은 규율으로 **전용 동사**다 — item_after 에 일반 PATCH/DELETE 를 열면
// "무엇까지 고칠 수 있나"가 다시 열린 질문이 되고, 그 질문은 항목 본문까지 번진다.
// 항목 본문은 일반 PATCH 가 아니라 **전용 동사 `amend`** 가 고친다(DESIGN §11 이
// 2026-09-16 에 열었고, 축은 title·body·paths 셋으로 못박혀 있다). 전용 동사라는 것이
// 핵심이다 — 그래야 "무엇을 고칠 수 있나"가 표면마다 안 갈린다.
type cutAfterRequest struct {
	Project   string     `json:"project"`
	SessionID string     `json:"session_id"`
	Dep       afterInput `json:"dep"` // item·job·sha 중 정확히 하나
}

func (s *server) handleCutAfter(w http.ResponseWriter, r *http.Request) {
	var req cutAfterRequest
	if !s.decode(w, r, &req) {
		return
	}
	infoFrom(r.Context()).setSession(req.SessionID)
	res, err := s.svc.CutAfter(r.Context(), service.CutAfterInput{
		Project: req.Project, SessionID: req.SessionID,
		ItemID: r.PathValue("id"),
		Dep:    model.After{Item: req.Dep.Item, Job: req.Dep.Job, SHA: req.Dep.SHA},
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// ★ 화면에도 낸다. 이 쓰기는 **무엇이 걸려 있었는지를 지우는** 유일한 동사라,
	// 보고 있는 세션이 자기 항목의 전제가 방금 바뀐 것을 즉시 알아야 한다.
	// (원장은 store 가 item.after.cut 으로 따로 남긴다 — SSE 는 지금 보는 사람에게만 가고 사라진다.)
	s.publish(r, "item.after.cut", req.Project, req.SessionID, map[string]any{
		"item": clip(res.Item.ID, 100), "count": len(res.Item.After),
	})
	s.writeJSON(w, r, http.StatusOK, res)
}

// labelRequest 는 항목의 꼬리표를 고치는 요청이다.
//
// move·after/cut 과 같은 규율으로 **전용 동사**다 — 일반 PATCH 를 열면 "무엇까지
// 고칠 수 있나"가 다시 열린 질문이 되고, 그 질문은 항목 본문까지 번진다.
// 항목 본문은 일반 PATCH 가 아니라 **전용 동사 `amend`** 가 고친다(DESIGN §11 이
// 2026-09-16 에 열었고, 축은 title·body·paths 셋으로 못박혀 있다). 전용 동사라는 것이
// 핵심이다 — 그래야 "무엇을 고칠 수 있나"가 표면마다 안 갈린다.
//
// 필드 이름이 cmd/fd 의 labelReq 와 어긋나면 서버가 조용히 0값을 받는다 —
// add·rm 이 둘 다 빈 채 닿으면 "하나는 줘라"로 거절되는데, 사람은 자기가 방금 친
// `--add` 를 다시 들여다본다. 이음매 시험이 잠근다.
type labelRequest struct {
	Project   string `json:"project"`
	SessionID string `json:"session_id"`
	// SessionCC 는 이 요청을 만든 대화다(요청을 만들 때 본 session_id 행의 cc). 생략은 밝히지 않음이다(옛 클라이언트) - checkSessionCC.
	SessionCC string   `json:"session_cc"`
	Add       []string `json:"add" nul:"text"`
	Rm        []string `json:"rm" nul:"text"`
}

func (s *server) handleLabelItem(w http.ResponseWriter, r *http.Request) {
	var req labelRequest
	if !s.decode(w, r, &req) {
		return
	}
	infoFrom(r.Context()).setSession(req.SessionID)
	if !s.checkSessionCC(w, r, req.SessionID, req.SessionCC) {
		return
	}
	res, err := s.svc.SetLabels(r.Context(), service.LabelInput{
		Project: req.Project, SessionID: req.SessionID, SessionCC: req.SessionCC,
		ItemID: r.PathValue("id"), Add: req.Add, Rm: req.Rm,
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// ★ SSE 알림용이다. 원장 행 자체는 store 가 트랜잭션 안에서 남긴다(item.label) —
	// before 를 아는 것이 거기뿐이기 때문이다. 여기서 다시 publish 하면 같은 사실이
	// 원장에 두 줄이 되므로, 이 호출은 **알림 축만** 태운다.
	s.publish(r, "item.label", req.Project, req.SessionID, map[string]any{
		"item": clip(res.Item.ID, 100), "added": res.Added, "removed": res.Removed,
	})
	s.writeJSON(w, r, http.StatusOK, res)
}

// assignRequest 는 항목의 담당자를 바꾸는 요청이다. 행위자 칸은 없다 - 행위자는 게이트가 실은 주체다(DESIGN 「원칙 ①」).
// 필드 이름이 cmd/fd 의 assignReq 와 어긋나면 서버가 조용히 0값을 받는다(이음매 시험이 잠근다).
type assignRequest struct {
	Project string `json:"project"`
	Login   string `json:"login" nul:"text"`
}

// itemAssignPattern 은 assign 라우트다. 멱등 재생의 재판정(ReplayRule)이 같은 글자로 고른다.
const itemAssignPattern = "POST /api/v1/items/{id}/assign"

func (s *server) handleAssignItem(w http.ResponseWriter, r *http.Request) {
	var req assignRequest
	if !s.decode(w, r, &req) {
		return
	}
	s.serveAssign(w, r, req.input(r.PathValue("id")))
}

// input 은 항목 id 와 이 본문의 담당자 바꾸기다. 처음 처리(REST · 화면)와 멱등 재생의 재인가가 이 한 함수로 같은 입력을 짓는다.
func (req assignRequest) input(itemID string) service.AssignInput {
	return service.AssignInput{Project: req.Project, ItemID: itemID, Login: req.Login}
}

// serveAssign 은 담당자 바꾸기 하나를 하고 응답한다. REST(handleAssignItem)와 서버 보드(handleUIAssign)가 이 한 함수다. 멱등은 업무
// 트랜잭션이 정본이다(사람 동작과 같은 꼴 - 담당자 · 알림 · 첫 응답 바이트가 한 Tx). 응답은 서비스가 지은 바이트 그대로이고 재생은 SSE 0 이다.
func (s *server) serveAssign(w http.ResponseWriter, r *http.Request, in service.AssignInput) {
	key, fp := idemTxCallOf(r.Context())
	in.Idem = service.TxIdem{Key: key, FP: fp, ContentType: contentTypeJSON, TTL: s.idem.ttl, Max: s.idem.max}
	out, err := s.svc.Assign(r.Context(), in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if out.Replayed {
		w.Header().Set("Idempotency-Replayed", "true")
		s.writeBody(w, r, out.Status, out.ContentType, out.Body)
		return
	}
	res := out.Result
	// SSE 알림용이다. 원장 행(item.assign)은 store 가 트랜잭션 안에서 남긴다. 프로젝트는 쓴 뒤 다시 읽은 행의 것이다.
	s.publish(r, "item.assign", res.Item.Project, "", map[string]any{
		"item": clip(res.Item.ID, 100), "before": res.Before, "after": res.After,
	})
	s.writeBody(w, r, out.Status, out.ContentType, out.Body)
}

// actRequest 는 사람 동작 하나다(POST /api/v1/items/{id}/act, service.HumanAct). 행위자 칸은 없다 - 행위자는 게이트가 실은
// 주체다. expected_* 는 화면이 본 표지(GET 항목의 view · board 의 open_marks)를 그대로 싣는다 - 포인터라 「안 보냄」과 세대 0 · 빈
// 사람 상태("")를 가른다. 서버 보드의 화면 쓰기(/ui/act)가 같은 판정(service.HumanAct)을 지난다.
type actRequest struct {
	Project            string  `json:"project"`
	Action             string  `json:"action"`
	ExpectedRev        *int64  `json:"expected_rev"`
	ExpectedColumn     *string `json:"expected_column"`
	ExpectedTurn       *int64  `json:"expected_turn"`
	ExpectedHumanState *string `json:"expected_human_state"`
	Choice             string  `json:"choice" nul:"text"`
	To                 string  `json:"to"`
	Text               string  `json:"text" nul:"text"`
	// 여럿 고름 · 채팅 답의 출처와 결박 칸(service.HumanActInput 의 같은 이름 칸 - 꼴 검사는 서비스의 checkChatBinding).
	Choices    []string `json:"choices" nul:"text"`
	Via        string   `json:"via"`
	Interp     string   `json:"interp"`
	Quote      string   `json:"quote" nul:"text"`
	Session    string   `json:"session"`
	SessionCC  string   `json:"session_cc"`
	Seq        int64    `json:"seq"`
	ExpectMark *int64   `json:"expect_mark"`
	OptsHash   string   `json:"opts_hash"`
	AskHash    string   `json:"ask_hash"`
	Candidate  string   `json:"candidate"`
	TakeQueue  bool     `json:"take_queue"`
}

// input 은 경로의 항목 id 와 이 본문의 사람 동작이다. 처음 처리(handleHumanAct)와 멱등 재생의 재인가(replayAuthorized)가 이 한 함수로
// 같은 입력을 짓는다 - 칸을 다듬는 것은 서비스의 한 함수다(service.HumanActInput 의 normalized).
func (req actRequest) input(itemID string) service.HumanActInput {
	return service.HumanActInput{
		Project: req.Project, ItemID: itemID, Action: req.Action,
		ExpectedRev: req.ExpectedRev, ExpectedColumn: req.ExpectedColumn, ExpectedTurn: req.ExpectedTurn,
		ExpectedHumanState: req.ExpectedHumanState,
		Choice:             req.Choice, To: req.To, Text: req.Text,
		Choices: req.Choices, Via: req.Via, Interp: req.Interp, Quote: req.Quote, Session: req.Session, SessionCC: req.SessionCC,
		Seq: req.Seq, ExpectMark: req.ExpectMark, OptsHash: req.OptsHash, AskHash: req.AskHash, Candidate: req.Candidate, TakeQueue: req.TakeQueue,
	}
}

// itemActPattern 은 사람 동작 라우트다. 멱등 재생의 재판정(ReplayRule)이 같은 글자로 고른다.
const itemActPattern = "POST /api/v1/items/{id}/act"

func (s *server) handleHumanAct(w http.ResponseWriter, r *http.Request) {
	var req actRequest
	if !s.decode(w, r, &req) {
		return
	}
	s.serveHumanAct(w, r, req.input(r.PathValue("id")))
}

// serveHumanAct 는 사람 동작 하나를 하고 응답한다. REST(handleHumanAct)와 서버 보드(handleUIAct)가 이 한 함수다 - SSE 알림 · 응답 꼴이
// 한 자리라 두 표면이 같은 사건을 낸다. 멱등은 업무 트랜잭션이 정본이다(카드 부모와 같은 꼴) - 미들웨어가 넘긴 키 · 지문(idemTxCallOf)으로
// 서비스가 같은 트랜잭션에서 기록을 읽어 재생하거나 첫 응답 바이트를 남긴다. 응답은 서비스가 지은 바이트 그대로다. 재생은 알림 0 이다.
func (s *server) serveHumanAct(w http.ResponseWriter, r *http.Request, in service.HumanActInput) {
	key, fp := idemTxCallOf(r.Context())
	in.Idem = service.TxIdem{Key: key, FP: fp, ContentType: contentTypeJSON, TTL: s.idem.ttl, Max: s.idem.max}
	in.Reporter = reporterCC(r) // 보낸 실행의 대화(채팅 답의 떠난 뒤 쓰기 셈 - ReporterCCHeader). 화면 쓰기(/ui/act)는 안 싣는다
	out, err := s.svc.HumanAct(r.Context(), in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if out.Replayed {
		w.Header().Set("Idempotency-Replayed", "true")
		s.writeBody(w, r, out.Status, out.ContentType, out.Body)
		return
	}
	res := out.Result
	// SSE 알림용이다. 원장 행(item.label · judgment.note)은 store 가 트랜잭션 안에서 남긴다. 프로젝트는 쓴 뒤 다시 읽은 행의 것이다.
	if len(res.Labels.Added)+len(res.Labels.Removed) > 0 {
		s.publish(r, "item.label", res.Item.Project, "", map[string]any{
			"item": clip(res.Item.ID, 100), "added": res.Labels.Added, "removed": res.Labels.Removed,
		})
	}
	if res.Judgment != nil {
		s.publish(r, "judgment.note", res.Item.Project, "", map[string]any{
			"mode": string(res.Judgment.Kind), "count": 0, "bytes": len(res.Judgment.Body),
		})
	}
	s.writeBody(w, r, out.Status, out.ContentType, out.Body)
}

// amendRequest 는 항목 본문을 고치는 요청이다.
//
// label·move·after/cut 과 같은 규율로 **전용 동사**다 — 일반 PATCH 를 열면 "무엇까지
// 고칠 수 있나"가 다시 열린 질문이 된다. 이 동사가 무는 축은 셋으로 못박혀 있고
// (DESIGN §11, 2026-09-16 에 열렸다) 그 좁기를 store 의 유일 작성자 관문이 지킨다.
//
// ★ 포인터 셋이 핵심이다. **생략과 "빈 값으로 바꿔라"를 가른다** — 값 타입으로 받으면
// title 만 고치려던 요청이 본문을 통째로 지운다.
//
// 필드 이름이 cmd/fd 의 amendReq 와 어긋나면 서버가 조용히 0값을 받는다(이음매 시험이 잠근다).
type amendRequest struct {
	Project   string    `json:"project"`
	SessionID string    `json:"session_id"`
	Title     *string   `json:"title" nul:"text"`
	Body      *string   `json:"body" nul:"text"`
	Paths     *[]string `json:"paths"`
	Reason    string    `json:"reason" nul:"text"`
	// Decision · Lines 는 카드 칸이다 - 전용 경로 POST /api/v1/items/{id}/amend/card 만 받는다. body 와 함께면 body 는 자유 본문, 없으면 지금
	// 본문 위에 칸만 갈아 끼운다. lines 의 키는 생략 = 그대로, [] = 지움.
	Decision *board.DecisionInput `json:"decision"`
	Lines    *board.LinesInput    `json:"lines"`
}

func (s *server) handleAmendItem(w http.ResponseWriter, r *http.Request) {
	var req amendRequest
	if s.decode(w, r, &req) {
		s.amendItemOn(w, r, req, false)
	}
}

// handleAmendItemCard 는 카드 칸이 있는 개정이다(POST /api/v1/items/{id}/amend/card).
func (s *server) handleAmendItemCard(w http.ResponseWriter, r *http.Request) {
	var req amendRequest
	if s.decode(w, r, &req) {
		s.amendItemOn(w, r, req, true)
	}
}

// amendItemOn 은 두 경로(칸 없음 · 칸)의 같은 처리다. card 면 칸을 받고, 아니면 칸이 오면 400 card_fields_route 다.
func (s *server) amendItemOn(w http.ResponseWriter, r *http.Request, req amendRequest, card bool) {
	infoFrom(r.Context()).setSession(req.SessionID)
	cf := cardFieldsOf(req.Decision, req.Lines)
	if s.refuseCardFieldsRoute(w, r, card, hasCardFields(req.Decision, req.Lines), "POST /api/v1/items/{id}/amend/card") {
		return
	}
	res, err := s.svc.AmendItem(r.Context(), service.AmendInput{
		Project: req.Project, SessionID: req.SessionID,
		ItemID: r.PathValue("id"),
		Title:  req.Title, Body: req.Body, Paths: req.Paths,
		Reason: req.Reason, Card: cf,
	})
	s.amended(w, r, req.Project, req.SessionID, res, err)
}

// conditionalAmendRequest 는 POST /api/v1/items/{id}/amend/conditional 의 본문이다: 열린 · 선점된 항목의 본문을, 지금 본문의 sha256(hex)이
// expected_body_sha256 일 때만 바꾼다(fd attach --backfill). 어긋나면 409(amend_body_changed · amend_item_closed)이고 쓰기 0 이다.
// ★ 일반 amend 에 조건 칸을 얹지 않고 **전용 경로**로 둔다: 이 경로를 모르는 옛 서버에 닿은 쓰기는 404(no_route)로 실패한다. 조건 칸이면 옛
// 서버가 모르는 칸을 버리고 덮는다 - 목록을 새 서버에서 읽은 뒤 옛 판으로 되돌아간 서버에도 덮지 않는다.
type conditionalAmendRequest struct {
	Project            string  `json:"project"`
	SessionID          string  `json:"session_id"`
	Body               *string `json:"body" nul:"text"`
	Reason             string  `json:"reason" nul:"text"`
	ExpectedBodySHA256 string  `json:"expected_body_sha256"`
	// Decision · Lines 는 이 경로가 받지 않는 칸이다 - 실려 오면 버리지 않고 400 card_fields_route.
	Decision *board.DecisionInput `json:"decision"`
	Lines    *board.LinesInput    `json:"lines"`
}

func (s *server) handleConditionalAmend(w http.ResponseWriter, r *http.Request) {
	var req conditionalAmendRequest
	if !s.decode(w, r, &req) {
		return
	}
	infoFrom(r.Context()).setSession(req.SessionID)
	if s.refuseCardFieldsRoute(w, r, false, cardFieldsOf(req.Decision, req.Lines) != nil, "POST /api/v1/items/{id}/amend/card") {
		return
	}
	if req.Body == nil || !blob.ValidSHA(req.ExpectedBodySHA256) {
		s.writeError(w, r, badRequest("bad_conditional_amend", "본문(body)과 기대 본문 해시(expected_body_sha256 - 소문자 hex 64자)가 다 있어야 한다",
			"지금 본문을 읽어 그 store.BodyDigest 를 실어라 - 조건 없는 개정은 POST /api/v1/items/{id}/amend 다."))
		return
	}
	res, err := s.svc.AmendItem(r.Context(), service.AmendInput{
		Project: req.Project, SessionID: req.SessionID, ItemID: r.PathValue("id"),
		Body: req.Body, Reason: req.Reason, ExpectBodySHA256: req.ExpectedBodySHA256, ExpectOpen: true,
	})
	s.amended(w, r, req.Project, req.SessionID, res, err)
}

// amended 는 개정 두 경로(조건 없음 · 조건부)의 응답이다.
func (s *server) amended(w http.ResponseWriter, r *http.Request, project, sessionID string, res service.AmendResult, err error) {
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// ★ SSE 알림용이다. 원장 행 자체는 store 가 트랜잭션 안에서 남긴다(item.amend) —
	// before 를 아는 것이 거기뿐이기 때문이다. 여기서 다시 publish 하면 같은 사실이
	// 원장에 두 줄이 되므로, 이 호출은 **알림 축만** 태운다.
	s.publish(r, "item.amend", project, sessionID, map[string]any{
		"item": clip(res.Item.ID, 100), "rev": res.Rev, "changed": res.Changed,
	})
	s.writeJSON(w, r, http.StatusOK, res)
}
