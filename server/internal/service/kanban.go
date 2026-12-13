package service

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 서버 보드(스펙 「서버 보드」)의 읽기 데이터: 칸반 한 장(Kanban)과 카드 상세(KanbanItem). 화면 경로 /ui/board.json · /ui/item.json 이
// 그대로 낸다. 쓰기는 없다 - 화면의 사람 동작은 HumanAct 한 길이다(다음 판의 /ui/* 쓰기).
//
// ★ 열 · 표지 · 카드 본문 판정은 internal/board 의 순수 함수(CardOf · MarkOf · ViewOf · PeopleOf · MyTurn) 그대로다 - MCP show/board 와
//   같은 함수 · 같은 표다. 여기서 판정을 새로 짓지 않는다.
// ★ 열람: 세션 없는 화면 요청이라 GateTargetProject(세션 없음) - GET /api/v1/dashboard.json · items/{id} 와 같은 문턱이다. 질의는 관문이
//   돌려준 프로젝트의 행만 읽는다.

// 끝남 열에 싣는 장 수다(걷은 옛 Python 보드의 「30장씩 더 보기」 · done 상한을 이었다).
const (
	KanbanDoneStep = 30
	KanbanDoneMax  = 500
)

// KanbanDone 은 요청한 끝남 장 수를 1..KanbanDoneMax 로 접는다(0 이하는 기본 한 장 묶음). 순수 함수다.
func KanbanDone(n int) int {
	switch {
	case n <= 0:
		return KanbanDoneStep
	case n > KanbanDoneMax:
		return KanbanDoneMax
	}
	return n
}

// axisCloseDeclared 는 칸반 · 카드 상세의 종료 선언 축 이름이다(못 읽으면 Failures 한 줄).
const axisCloseDeclared = "close_declared"

// KanbanCard 는 칸반 카드 하나다: 본문 판정(board.Card) + 읽은 프로젝트 + 화면이 본 표지 + 사람 축 + 내 차례.
//
// Mark 는 BoardSnapshot 한 스냅숏의 개정 번호 · 선점으로 지은 board.MarkOf 다 - 끌어 옮기기(사람 동작 move)가 이것을 그대로 기대값으로
// 보낸다. 사람 축의 브랜치는 다른 시점(세션 카드 파생)일 수 있어 표시 전용이다.
type KanbanCard struct {
	board.Card
	Project string `json:"project"`
	// Mark 는 칸반(board.json)에서 늘 있다. 카드 상세(item.json)는 표지 스냅숏(ShowItem 의 View)을 못 읽었으면 null 이다 - 다른 시점의
	// 선점과 rev 0 으로 지어 내지 않는다(안 보임 ≠ 없음).
	Mark *board.Mark `json:"mark"`
	// Receiver 는 열린 물은 차례 카드의 받을 세션 칸이다(그 밖이거나 못 읽었으면 null - 못 읽은 것은 receiver 축의 파생 실패 한 줄).
	// 표지(Mark) 밖에 두는 것은 표지가 끌어 옮기기의 기대값이라서다 - 표시 전용 칸을 섞지 않는다(ShowResult.Receiver 와 같은 칸).
	Receiver *board.Receiver `json:"receiver,omitempty"`
	People   board.People    `json:"people"`
	MyTurn   string          `json:"my_turn"` // board.MyTurn: todo · back · 빈 글
	// CloseDeclared 는 열린 · 선점 카드의 종료 선언(닫으려다 롤백된 finish - closeDeclarations 와 같은 규칙)이다. 선점이 아니라 항목에 붙는다
	// - 사람이 그 선점을 회수해도 카드에 남아, 같은 일을 다시 하거나 끝난 일을 폐기할 근거가 된다. 닫힌 카드는 null, 못 읽었으면 null 이고
	// 그 축이 Failures 한 줄(close_declared)이다. 읽었고 0건이면 0 값이다.
	CloseDeclared *model.CloseDeclaration `json:"close_declared"`
	// Subproject 는 이 카드의 갈래와 그 글이다(judge.AttachOf - 고정 · 걸침 · 고정 잃음까지, 카드 머리 칩의 재료). 갈래 재료를 못
	// 읽었으면 null 이고 실패 한 줄(subproject)이다.
	Subproject *KanbanAttach `json:"subproject"`
	// Family 는 가족 칩 재료(부모 요약 · 자식 n/m · 닫을 차례)다. 못 읽었으면 null 이고 실패 한 줄(family)이다.
	Family *KanbanFamily `json:"family"`
	// After 는 이 카드의 선행 조건이다(item_after - 원장 순서 그대로, 없으면 빈 목록). 표 · 타임라인의 선행 칩(이 카드를 막는 것) 재료다.
	// 선행 좌표를 못 읽었으면 null 이고 실패 한 줄(after)이다. 칸반 한 장(board.json)은 이 축을 안 읽어 늘 null 이다(실패가 아니다).
	After []KanbanAfter `json:"after"`
	// Blocks 는 이 카드를 선행으로 거는 살아 있는 카드다(이 카드가 막는 것 - 표의 선행 칩). 끝난 카드는 아무것도 막지 않는다(빈 목록 -
	// 선행 판정 judge.ItemDepSatisfied 와 같은 규칙, 버린 카드는 그대로 센다). 선행 축을 못 읽었으면 null 이고 실패 한 줄(after)이다. 칸반 한
	// 장(board.json)과 카드 상세(item.json)의 카드는 싣지 않는다(null - 상세는 판단 · 가족 전문을 따로 싣는다).
	Blocks *KanbanBlocks `json:"blocks"`
	// LastJudgment 는 이 카드에 걸린 가장 늦은 판단 한 줄이다(상세 판단 전문의 첫 판단과 같은 판정). 판단이 없으면 null, 축을 못 읽었으면
	// null 이고 실패 한 줄(last_judgment · 상세는 judgments)이다. 칸반 한 장 · 표 · 대시보드 · 카드 상세가 싣는다(막힘의 재료 - judgeCard).
	// 타임라인의 카드는 싣지 않는다(null).
	LastJudgment *KanbanJudgmentLine `json:"last_judgment"`
	// Blocked 는 막혔는가다(cardBlocked - 대시보드 막힘 타일과 같은 판정: 끝나지 않았고 마지막 판단이 blocked). 카드 상세도 같은 판정이다
	// (judgeCard - 막힘 판에서 연 카드의 서랍도 「막힘」). 마지막 판단 축을 안 읽은 보기(타임라인)와 못 읽은 때(실패 한 줄 last_judgment ·
	// judgments)는 null 이다(「모름 ≠ 막히지 않음」).
	Blocked *bool `json:"blocked"`
	// TurnAt 은 할 일(owner_state todo) 카드가 마지막으로 사람 차례에 들어간 시각이다(원장의 진입 기록 - store.readLastHumanTurns, 지금 카드의
	// 생성 뒤 것만 - store.RecordOfCard). 열과 무관하다(board.InHumanTurnState - 차례는 꼬리표가 정한다): 선점돼 진행 중 열에 있는 할 일도, 꼬리표 그대로
	// 풀린 카드도 선점 전의 그 진입 그대로다. 할 일이 아니거나 닫혔거나 진입 기록이 없거나(배포 전 카드) 축을 못 읽었으면(실패 한 줄 turn_at)
	// null 이다. 칸반 한 장(board.json)만 읽는다.
	TurnAt *time.Time `json:"turn_at"`
	// BackAt 은 돌아간(owner_state back - human-done · human-ask) 카드가 조정자에게 돌아간 때다: 마지막 진입 뒤 마지막 사람
	// 동작(고르기 · 했어) 시각, 그 기록이 없으면 마지막 진입, 그것도 없으면 생성 시각(humanTurnTimes - 기록 없는 대체는 하한이다). 한눈
	// answered 의 시각과 같은 값이고, 돌아간 카드의 기다림(조정자 차례)은 이것에서 잰다. 돌아간 것이 아니거나 축을 못 읽었으면 null 이다.
	// 칸반 한 장(board.json)만 읽는다.
	BackAt *time.Time `json:"back_at"`
	// AtUnknown 은 turn_at · back_at 을 원장 기록으로 확정하지 못했는가다: 그 카드의 쓰는 기록이 있는데 시각을 못 읽었거나(빈 글 · 망가진 글)
	// 지금 뒤이거나, 이동이 옛 시각을 못 읽고 하한을 실은 기록(at_unknown 표지)을 이어 받았다. 그때 할 일의 turn_at 은 null(「진입 없음」이
	// 아니라 「모름」), 돌아간 것의 back_at 은 다음 하한이다(store.HumanTurnStamps 사슬). 망가진 시각 하나로 축 전체(turn_at)를 실패시키지
	// 않고 그 카드만 가리려고 카드마다 싣는다 - 키가 없으면(false) 확정한 값이거나 축을 안 읽었다(그때는 실패 한 줄 turn_at · null 이 말한다).
	AtUnknown bool `json:"at_unknown,omitempty"`
	// Thumbs 는 칸반 카드의 그림 썸네일이다(본문 그림 줄 가운데 이 카드의 참조가 있고 저장된 바이트가 그림인 것, 앞 KanbanThumbsMax 개 -
	// kanbanThumbs). 칸반 한 장(board.json)만 싣는다. 없으면 null, 참조 대조를 못 읽었으면 null 이고 실패 한 줄(attachments)이다.
	Thumbs []KanbanMedia `json:"thumbs"`
	// Delivery 는 「전달 미확인」 표지다: 이 카드의 보드 답이 받을 대화에 출력 시도만 judge.DeliveryBadgeEmits 번 이상 되고 수령이 없다
	// (store.UnconfirmedDeliveries - 놓침을 사람이 본다). 칸반 한 장(board.json)과 카드 상세(item.json)가 싣는다. 없으면 null, 못 읽었으면
	// null 이고 실패 한 줄(deliveries)이다.
	Delivery *KanbanDelivery `json:"delivery_unconfirmed"`
}

// KanbanDelivery 는 카드의 「전달 미확인」 전달 줄 하나다(출력 시도가 가장 많은 것).
type KanbanDelivery struct {
	ID         string    `json:"id"`
	EmitCount  int64     `json:"emit_count"`
	LastEmitAt time.Time `json:"last_emit_at"`
}

// axisDeliveries 는 보드 답 전달 상태의 파생 축이다(못 읽으면 「전달 미확인」 표지를 모른다 - 「다 닿았다」가 아니다).
const axisDeliveries = "deliveries"

// kanbanDeliveries 는 칸반 카드마다 「전달 미확인」 표지를 싣는다(열린 전달 줄만 센다 - 카드 상태와 무관하다).
func (s *Service) kanbanDeliveries(ctx context.Context, project string, cards []KanbanCard, d *derive) {
	ids := make([]string, 0, len(cards))
	for _, c := range cards {
		ids = append(ids, c.ID)
	}
	if len(ids) == 0 {
		return
	}
	rows, err := s.st.UnconfirmedDeliveries(ctx, project, ids)
	if err != nil {
		d.fail(axisDeliveries, err)
		return
	}
	for i := range cards {
		if r, ok := rows[cards[i].ID]; ok {
			cards[i].Delivery = &KanbanDelivery{ID: r.ID, EmitCount: r.EmitCount, LastEmitAt: r.LastEmitAt}
		}
	}
}

// KanbanAfter 는 선행 조건 하나다 - Item · Job · SHA 셋 중 정확히 하나가 찬다. 카드 선행이면 프로젝트를 늘 채운다(원장의 「빈 값 = 같은
// 프로젝트」를 읽는 쪽이 몰라도 되게). 카드 선행의 요약(제목 · 상태 · 원장에 없음 · 읽기 범위 밖)은 같은 스냅숏의 카드 요약
// (store.readBoardBriefs - 부모 요약과 같은 범위 판정)에서 오고, 범위 밖이면 제목 · 상태가 비고 OutOfScope 다. 선행 축을 못 읽었으면 요약
// 칸이 모두 비고 실패 한 줄(after)이다(좌표만 그린다 - 「원장에 없음」으로 지어 내지 않는다).
type KanbanAfter struct {
	Project        string          `json:"project,omitempty"`
	Item           string          `json:"item,omitempty"`
	Job            string          `json:"job,omitempty"`
	SHA            string          `json:"sha,omitempty"`
	Title          string          `json:"title,omitempty"`
	TitleTruncated bool            `json:"title_truncated,omitempty"`
	State          model.ItemState `json:"state,omitempty"`
	Missing        bool            `json:"missing,omitempty"`
	OutOfScope     bool            `json:"out_of_scope,omitempty"`
}

// KanbanBlocks 는 이 카드가 막는 카드(이 카드를 선행으로 거는 open · claimed 카드 - 폐기 관문 store.Dependents 와 같은 판정)다. Items 는
// 읽기 범위 안의 것 중 앞 BoardBlocksLimit 개(프로젝트 · id 순 요약), Total 은 전부의 수, Hidden 은 그중 읽기 범위 밖이라 좌표 · 제목 없이
// 센 수다(가족 자식 셈의 범위 밖과 같은 꼴). 원장도 그 상한까지만 좌표 · 요약을 읽는다(store.readBoardDependents - 수는 셈 질의).
type KanbanBlocks struct {
	Items  []model.ItemBrief `json:"items"`
	Total  int               `json:"total"`
	Hidden int               `json:"hidden"`
}

// BoardBlocksLimit 는 카드 하나의 막는 카드 목록 상한이다(셈은 상한 없이 전부 - 응답 크기가 카드 수 × 이 상한 × 제목 상한으로 묶인다).
const BoardBlocksLimit = store.BoardDependentsLimit

// KanbanJudgmentLine 은 카드의 마지막 판단 한 줄이다: 판단 id · 종류 · 한 줄(board.JudgmentLine) · 시각. 본문 · 쓴 세션은 싣지 않는다.
type KanbanJudgmentLine struct {
	ID   string             `json:"id"`
	Kind model.JudgmentKind `json:"kind"`
	Line string             `json:"line"`
	At   time.Time          `json:"at"`
}

// kanbanAfters 는 프로젝트 project 의 카드 선행 목록을 카드 꼴로 옮긴다(없으면 빈 목록 - JSON 이 늘 배열이다). briefs 는 같은 스냅숏의 카드
// 요약이다(nil 이면 선행 축을 못 읽었거나 안 읽었다 - 좌표만 싣는다). 순수 함수다.
func kanbanAfters(project string, as []model.After, briefs map[model.ItemRef]store.BoardBrief) []KanbanAfter {
	out := make([]KanbanAfter, 0, len(as))
	for _, a := range as {
		k := KanbanAfter{Item: a.Item, Job: a.Job, SHA: a.SHA}
		if a.Item != "" {
			ref := store.AfterRef(project, a)
			k.Project = ref.Project
			if b, ok := briefs[ref]; ok {
				k.Title, k.TitleTruncated, k.State, k.Missing, k.OutOfScope = b.Brief.Title, b.Brief.TitleTruncated, b.Brief.State, b.Missing,
					b.OutOfScope
			}
		}
		out = append(out, k)
	}
	return out
}

// kanbanBlocks 는 카드 하나를 선행으로 거는 살아 있는 카드 deps(셈 · 범위 안 앞 몇 개 좌표 - 프로젝트 · id 순)를 칸 꼴로 옮긴다: 수는 원장
// 셈 그대로, 좌표는 요약으로(요약이 범위 밖이라 하면 그 좌표도 수로만). 순수 함수다.
func kanbanBlocks(deps store.BoardDeps, briefs map[model.ItemRef]store.BoardBrief) *KanbanBlocks {
	out := &KanbanBlocks{Items: []model.ItemBrief{}, Total: deps.Total, Hidden: deps.Hidden}
	for _, ref := range deps.Refs {
		b, ok := briefs[ref]
		if !ok {
			b = store.BoardBrief{Brief: model.ItemBrief{ItemRef: ref}, Missing: true}
		}
		if b.OutOfScope {
			out.Hidden++
			continue
		}
		if len(out.Items) < BoardBlocksLimit {
			out.Items = append(out.Items, b.Brief)
		}
	}
	return out
}

// kanbanJudgmentLine 은 마지막 판단 재료를 한 줄 칸으로 옮긴다(재료가 없으면 nil): 제목 · 본문의 토큰 꼴을 먼저 가리고(auth.RedactTokens -
// 판단 첫 줄에 붙여 넣은 토큰이 목록 응답에 실리지 않게) 줄을 짓는다(board.JudgmentLine - 첫 줄 · 상한에서 자름). 순수 함수다.
func kanbanJudgmentLine(l store.BoardJudgmentLine, ok bool) *KanbanJudgmentLine {
	if !ok {
		return nil
	}
	return &KanbanJudgmentLine{ID: l.ID, Kind: l.Kind, Line: board.JudgmentLine(auth.RedactTokens(l.Title), auth.RedactTokens(l.Body)), At: l.At}
}

// judgeCard 는 카드 kc 에 마지막 판단(l · ok - 판단이 없으면 ok 거짓)과 그것으로 판정한 막힘(cardBlocked)을 싣는다 - 칸반 · 표 · 대시보드 카드
// (마지막 판단 축)와 카드 상세(판단 전문의 첫 판단)가 이 하나를 지난다: 목록에서 막힌 카드는 상세에서도 막혔다. 판단을 못 읽었으면 부르지
// 않는다(둘 다 null - 「모름 ≠ 막히지 않음」).
func judgeCard(kc *KanbanCard, l store.BoardJudgmentLine, ok bool) {
	kc.LastJudgment = kanbanJudgmentLine(l, ok)
	blocked := cardBlocked(*kc)
	kc.Blocked = &blocked
}

// KanbanViewer 는 화면을 보는 주체다. Account 가 nil 이면 계정 없는 주체(전환 단계의 공용 토큰 · 무인증)이거나 그 계정 행을 못 찾았다 -
// 「내 차례」가 사람으로 거르지 않는다(board.MyTurn).
type KanbanViewer struct {
	Account *board.Person `json:"account"`
	Kind    string        `json:"kind"`
}

// KanbanView 는 칸반 한 장이다: 거르기 · 질의 한 장(BoardQueryView - 칸반 · 표 · 타임라인 · 대시보드가 같이 쓰는 카드 집합)에 칸반 머리
// (갈래 집계 · 낡음 건강 줄)를 더한 것이다. Counts 의 done 은 원장의 닫힌 항목 전체 수다(실은 장 수가 아니다).
type KanbanView struct {
	BoardQueryView
	// Glance 는 거르기 전 카드의 한눈 목록이다(BoardGlance - 내 차례로 걸러도 상태 띠 · 아래 판이 전체를 말한다). 칸반 한 장(board.json)만
	// 싣는다(boardShape.glance) - 질의 한 장(/ui/query.json)에는 키가 없다.
	Glance *BoardGlance `json:"glance"`
	// SubprojectHealth 는 서브 프로젝트 낡음과 그 한 줄이다(정의가 없으면 null - 갈래 거르기 머리의 건강 줄).
	SubprojectHealth *KanbanHealth `json:"subproject_health"`
	// Sent 는 보는 계정이 보낸 원장 알림의 전달 집계다(카드 칩 · 머리 한 줄 - kanban_sent.go). 계정 없는 주체 · 못 읽음이면 null 이다.
	Sent *KanbanSent `json:"sent"`
	// ReceiverWaits 는 받을 세션 없는 카드의 답 대기 집계다(머리 「받을 세션 없음 n장 · 가장 오래 t」 - receivers.go). 못 읽으면 null 이고 실패
	// 한 줄(receiver)이다. 원장 「전달 대기」(Sent)와 따로 센다.
	ReceiverWaits *ReceiverWaits `json:"receiver_waits"`
}

// Kanban 은 프로젝트 하나의 거르지 않은 칸반 한 장을 낸다. done 은 끝남 열에 실을 장 수다(KanbanDone 으로 접는다).
func (s *Service) Kanban(ctx context.Context, project string, done int) (KanbanView, error) {
	return s.KanbanQuery(ctx, BoardQueryInput{Filter: board.Filter{Project: project}, Done: done})
}

// KanbanQuery 는 거른 칸반 한 장이다: 카드 집합은 BoardQuery 와 같은 함수(buildBoardQuery)가 짓고, 머리(갈래 집계 · 낡음 · 조정 세션)와
// 못 채운 사람 축 게이지는 거르기 전 카드로 짓는다 - 거르기가 머리 · 게이지를 바꾸지 않는다.
func (s *Service) KanbanQuery(ctx context.Context, in BoardQueryInput) (KanbanView, error) {
	q, err := s.buildBoardQuery(ctx, in, shapeKanban)
	if err != nil {
		return KanbanView{}, err
	}
	project := q.view.Project
	view := KanbanView{BoardQueryView: q.view, Glance: q.glance, ReceiverWaits: q.waits}
	view.SubprojectHealth = s.kanbanHealth(ctx, project, q.snap, q.axes.HealthBy, q.d)
	s.branchCoordinators(ctx, project, q.branchView, q.snap.Sessions, q.accounts, q.d)
	s.setUnfilled(project, q.owed)
	view.Sent = s.kanbanSent(ctx, project, q.view.At, q.d)
	s.kanbanThumbs(ctx, project, view.Cards, q.d)
	s.kanbanDeliveries(ctx, project, view.Cards, q.d)
	view.Derived = q.d.result(q.view.At)
	return view, nil
}

// KanbanJudgment 는 카드 상세의 판단 하나다(전문). Author 는 judgment.author 의 계정(nil 이면 미확인 - 옛 행), Via 는 어느 표면이 썼나
// (session · web · cli, 빈 글이면 원장에 칸이 없다), Act 는 보드 사람 노트면 그 동작(board.HumanNoteAct)이다.
type KanbanJudgment struct {
	model.Judgment
	Author *board.Person `json:"author"`
	Via    string        `json:"via"`
	Act    string        `json:"act"`
	// Media 는 이 판단 본문의 첨부 줄이다(MediaFor - 이 판단의 참조와 맞댄 꼴). 참조 대조를 못 읽었으면 att 줄만 「확인 못 함」(unchecked)이고
	// 실패 한 줄(attachments)이다 - 나머지 줄은 그대로다.
	Media []KanbanMedia `json:"media"`
	// BodyRest 는 이 판단 본문에서 첨부 줄을 뺀 나머지다(board.MediaRest) - 첨부 줄은 Media 로 한 번만 그린다(경로 · 못 올림 원문이 본문에 또
	// 안 나온다). 빈 글이면 본문이 없다.
	BodyRest string `json:"body_rest"`
}

// KanbanRevision 은 개정 이력 한 줄이다(고친 계정 - nil 이면 미확인).
type KanbanRevision struct {
	model.ItemRevision
	Author *board.Person `json:"author"`
}

// KanbanItemView 는 카드 상세다. View 는 ShowItem 의 표지(같은 스냅숏) - 고르기 · 했어 · 옮기기가 그대로 기대값으로 보낸다. Card 의 열 ·
// 고른 보기는 그 표지에서 온다(목록 표지와 같은 규칙: 사람이 본 열과 보내는 열이 같다).
type KanbanItemView struct {
	Project   string           `json:"project"`
	At        time.Time        `json:"at"` // 이 상세를 지은 서버 시각 - 화면의 나이(「신호 N분 전」)가 이 시각 기준이다
	Item      model.Item       `json:"item"`
	Card      KanbanCard       `json:"card"`
	View      *board.View      `json:"view"`
	Judgments []KanbanJudgment `json:"judgments"`
	Revisions []KanbanRevision `json:"revisions"`
	Viewer    KanbanViewer     `json:"viewer"`
	// Claim 은 살아 있는 선점이다(없으면 null) - 표지(View)와 같은 스냅숏이다. 상세의 [폐기]가 본 상태(expected_holder · expected_since)로
	// 그대로 싣는다. 스냅숏을 못 읽었으면(View 가 null) 이것도 null 이고 화면은 [폐기]를 안 단다.
	Claim *ClaimNow `json:"claim"`
	// Family 는 show 의 가족 칸 전체다(부모 요약 · 자식 n/m · 자식 목록 앞 model.FamilyChildLimit 개 - ShowItem 과 같은 스냅숏). 못 읽었으면
	// null 이고 실패 한 줄(family)이다. 카드 머리 칩은 Card.Family(같은 값을 칸반 꼴로)다.
	Family *model.ItemFamily `json:"family"`
	// Route 는 이 카드의 「알림이 갈 칸」이다(받는 세션 사다리 첫 칸 - 다른 스냅숏 · 표시 전용). 못 읽었으면 null 이고 실패 한 줄(route)이다.
	Route *ProgressCoordinator `json:"route"`
	// Media 는 카드 본문의 첨부 줄이다(MediaFor - 이 카드의 참조와 맞댄 꼴, 적힌 순서). 참조 대조를 못 읽었으면 att 줄만 「확인 못 함」
	// (unchecked)이고 실패 한 줄(attachments)이다 - 첨부 줄은 BodyRest 에서 빠지므로 목록째 비우지 않는다.
	Media []KanbanMedia `json:"media"`
	// BodyRest 는 본문에서 규약 줄과 결정 묶음을 뺀 나머지다(board.BodyRest) - 상세의 「본문」 절이 이것만 그린다(규약 줄 · 결정 묶음은 제
	// 자리에 따로 그려진다). 빈 글이면 본문 절이 없다.
	BodyRest string `json:"body_rest"`
	// Answers 는 지금 차례의 채팅 답 칸이다(store.AnswerFactsOf - 후보 · 답 엇갈림, 표지 view.turn 뒤의 것만). 표지가 없거나 못 읽었으면
	// null 이고 못 읽음은 실패 한 줄(answers)이다. 화면의 [이대로 확정] 은 후보의 토큰을, [정정] 은 엇갈림의 뒤 답을 싣는다 - 판정은 서버가
	// 고르기와 같은 관문(humanAnswerTx)에서 다시 한다.
	Answers *store.AnswerFacts `json:"answers"`
	Derived
}

// axisAnswers 는 카드 상세의 채팅 답 칸(후보 · 엇갈림)의 파생 축이다(못 읽으면 「후보 없음」이 아니다).
const axisAnswers = "answers"

// KanbanItem 은 카드 상세를 낸다. 관문 · 표지 · 판단 · 개정은 ShowItem 그대로이고, 사람 축만 따로 읽는다(store.ItemPeople - 표시 전용).
func (s *Service) KanbanItem(ctx context.Context, project, itemID string) (KanbanItemView, error) {
	res, err := s.ShowItem(ctx, ShowInput{Project: project, ItemID: itemID})
	if err != nil {
		return KanbanItemView{}, err
	}
	it := res.Item
	project = it.Project
	now := s.now()
	d := &derive{}
	d.failures = append(d.failures, res.Failures...)
	ppl, err := s.st.ItemPeople(ctx, project, it.ID)
	if err != nil {
		return KanbanItemView{}, err
	}
	accounts := boardPersons(ppl.Accounts)
	viewerID, viewer := kanbanViewer(ctx, accounts)
	claimed := ppl.Claim != nil
	// 프로젝트 등록은 커밋 링크(remote_url)와 작업 중 브랜치의 재료다. 못 읽으면 커밋은 sha 글자만, 브랜치는 미확인이고 Failures 한 줄이다.
	proj, perr := s.st.GetProject(ctx, project)
	if perr != nil {
		d.fail("project", perr)
	}
	c, rest := board.CardWithRest(it, claimed, board.Bases{Repo: proj.RemoteURL})
	var mark *board.Mark
	if res.View != nil {
		m := res.View.Mark
		mark = &m
		c.Column = m.Column
		if c.Decision != nil {
			c.Decision.Chosen = res.View.Chosen
		}
	}
	var branches map[string]string
	if claimed && perr == nil {
		branches = s.sessionBranches(ctx, proj, now, d)
	}
	facts := peopleFacts(it, c.Column, ppl.CreatedBy, workerFacts(it, c.Column, ppl.Claim, ppl.Sessions, branches), accounts)
	out := KanbanItemView{Project: project, At: now, Item: it, View: res.View, Viewer: viewer, Family: res.Family,
		Card: KanbanCard{Card: c, Project: project, Mark: mark, Receiver: res.Receiver, People: board.PeopleOf(facts),
			MyTurn: board.MyTurn(facts, viewerID),
			Family: kanbanFamilyFrom(it.State, res.Family), After: kanbanAfters(project, it.After, nil)},
		Judgments: make([]KanbanJudgment, 0, len(res.Judgments)), Revisions: make([]KanbanRevision, 0, len(res.Revisions)),
		BodyRest: rest}
	if res.Subproject != nil {
		out.Card.Subproject = kanbanAttach(*res.Subproject)
	}
	if !slices.ContainsFunc(res.Failures, func(f DerivedFailure) bool { return f.Axis == axisJudgments }) {
		// 판단 전문(최신 먼저 - 마지막 판단 축과 같은 판정 · 같은 차례)의 첫 판단으로 목록과 같은 막힘을 싣는다(judgeCard).
		var l store.BoardJudgmentLine
		ok := len(res.Judgments) > 0
		if ok {
			j := res.Judgments[0]
			l = store.BoardJudgmentLine{ID: j.ID, Kind: j.Kind, At: j.At, Title: j.Title, Body: j.Body}
		}
		judgeCard(&out.Card, l, ok)
	}
	if out.Route = s.cardRoute(ctx, project, it.ID, d); out.Route != nil {
		if err := s.addSessions(ctx, ppl.Sessions, out.Route.sessionIDs()); err != nil {
			d.fail(axisRoute, err) // 줄의 세션이 「세션 행 없음」으로 그려지지 않게 줄째 미확인으로 둔다(안 보임 ≠ 없음)
			out.Route = nil
		} else {
			fillCoordFacts(ppl.Sessions, accounts, out.Route)
		}
	}
	if res.Claim != nil {
		at := res.Claim.At
		out.Claim = &ClaimNow{Holder: res.Claim.SessionID, Since: &at}
	}
	if it.State == model.ItemOpen || it.State == model.ItemClaimed { // 닫힌 카드의 종료 선언은 뜻이 없다(null)
		decls, err := s.closeDeclarationsOf(ctx, project, []model.Item{it})
		if err != nil {
			d.fail(axisCloseDeclared, err)
		}
		out.Card.CloseDeclared = closeDeclaredOf(decls, it.ID, err == nil)
	}
	refs, mediaOK := s.itemMedia(ctx, project, it, res.Judgments, d)
	out.Media = MediaFor(it.Body, refs.item(it.ID, mediaOK))
	for _, j := range res.Judgments {
		a := ppl.JudgmentAuthors[j.ID]
		kj := KanbanJudgment{Judgment: j, Author: board.PersonOf(accounts, a.Author), Via: a.Via, Act: board.HumanNoteAct(j),
			BodyRest: board.MediaRest(j.Body)}
		kj.Media = MediaFor(j.Body, refs.judgment(j.ID, mediaOK))
		out.Judgments = append(out.Judgments, kj)
	}
	for _, r := range res.Revisions {
		out.Revisions = append(out.Revisions, KanbanRevision{ItemRevision: r, Author: board.PersonOf(accounts, ppl.RevisionAuthors[r.Rev])})
	}
	if res.View != nil {
		if facts, err := s.st.AnswerFactsOf(ctx, project, it.ID, res.View.Turn); err != nil {
			d.fail(axisAnswers, err)
		} else {
			out.Answers = &facts
		}
	}
	one := []KanbanCard{out.Card} // 상세도 칸반과 같은 「전달 미확인」 표지(같은 판정 한 자리)
	s.kanbanDeliveries(ctx, project, one, d)
	out.Card.Delivery = one[0].Delivery
	out.Derived = d.result(now)
	return out, nil
}

// workerFacts 는 진행 중 카드의 작업 중 세션 사실이다: 살아 있는 선점의 세션, 선점이 없으면 status:running 을 단 세션(dispatched_by -
// 작업자를 띄운 세션, 그 계정 · 기기에서 돈다). 띄운 세션의 브랜치는 작업자의 것이 아니라 싣지 않는다(미확인). 진행 중이 아니거나 둘 다
// 없으면 nil 이다.
func workerFacts(it model.Item, column string, claim *store.BoardClaim, sessions map[string]store.BoardSession,
	branches map[string]string) *board.WorkerFacts {
	if column != board.ColumnRunning {
		return nil
	}
	sid, dispatched := "", false
	switch {
	case claim != nil:
		sid = claim.SessionID
	case it.DispatchedBy != "":
		sid, dispatched = it.DispatchedBy, true
	default:
		return nil
	}
	bs := sessions[sid]
	f := &board.WorkerFacts{Found: bs.Found, MachineName: bs.MachineName, Hostname: bs.Hostname, AccountID: bs.AccountID,
		LastSignal: bs.LastSignal, Dispatched: dispatched}
	if !dispatched {
		f.Branch = branches[sid]
	}
	return f
}

// peopleFacts 는 항목 · 열 · 만든 계정 · 작업 중 세션을 사람 축 판정의 입력으로 묶는다.
func peopleFacts(it model.Item, column, createdBy string, w *board.WorkerFacts, accounts map[string]board.Person) board.PeopleFacts {
	return board.PeopleFacts{CreatedBy: createdBy, Assignee: it.Assignee, Column: column, HumanState: board.HumanState(it.Labels),
		Worker: w, Accounts: accounts}
}

// sessionBranches 는 프로젝트의 창 안 세션마다 git 이 읽은 브랜치다(세션 카드 파생 - 옛 GET / 대시보드가 렌더마다 돌던 그 길, 같은 보관본).
// 못 읽은 세션은 키가 없다(미확인). 파생 전체가 실패하면 빈 표와 파생 실패 한 줄이다 - 칸반을 죽이지 않는다.
func (s *Service) sessionBranches(ctx context.Context, proj model.Project, now time.Time, d *derive) map[string]string {
	cards, _, err := s.sessionCardsAndRoots(ctx, proj, s.cut(now, 0), "", readScreen, d)
	if err != nil {
		d.fail("branch", err)
		return nil
	}
	out := make(map[string]string, len(cards))
	for _, c := range cards {
		if c.BranchKnown && c.View.Branch != "" {
			out[c.View.Session.ID] = c.View.Branch
		}
	}
	return out
}

// boardPersons 는 원장 계정 칸을 사람 축의 계정으로 옮긴다.
func boardPersons(in map[string]store.BoardAccount) map[string]board.Person {
	out := make(map[string]board.Person, len(in))
	for id, a := range in {
		out[id] = board.Person{ID: a.ID, Login: a.Login, Name: a.DisplayName, Disabled: a.Disabled}
	}
	return out
}

// kanbanViewer 는 요청 주체(게이트가 ctx 에 실은 것)의 계정 id 와 화면에 그릴 꼴이다. 주체가 없는 ctx(서버 안 호출)는 계정 없는 주체다.
func kanbanViewer(ctx context.Context, accounts map[string]board.Person) (string, KanbanViewer) {
	p, _ := auth.FromContext(ctx)
	return p.AccountID, KanbanViewer{Account: board.PersonOf(accounts, p.AccountID), Kind: string(p.Kind)}
}

// BoardViewer 는 요청 주체를 화면에 그릴 꼴과, 담당자로 고를 수 있는 계정(켜진 계정 · 로그인 순)이다(화면 머리 - /ui/projects.json). 둘은
// 계정 표 한 읽기에서 낸다. 고를 수 있는지는 표시일 뿐이다 - 담당자 쓰기(Assign)가 쓰기 Tx 안에서 대상 계정을 다시 잰다.
func (s *Service) BoardViewer(ctx context.Context) (KanbanViewer, []board.Person, error) {
	accts, err := s.st.BoardAccounts(ctx)
	if err != nil {
		return KanbanViewer{}, nil, err
	}
	persons := boardPersons(accts)
	_, v := kanbanViewer(ctx, persons)
	pick := make([]board.Person, 0, len(persons))
	for _, p := range persons {
		if !p.Disabled {
			pick = append(pick, p)
		}
	}
	slices.SortFunc(pick, func(a, b board.Person) int { return strings.Compare(a.Login, b.Login) }) // 맵 순회 순서에 맡기지 않는다
	return v, pick, nil
}

// boardUnfilled 는 서버 보드의 「사람 축 못 채움」 게이지다: 프로젝트마다 마지막으로 그린 칸반 한 장의 축별 수(board.OwedUnfilled). 렌더마다
// 쌓지 않는다 - 같은 카드의 같은 칸을 읽기마다 다시 세면 탭 수 × 갱신 수만큼 부푼 수가 「지금 못 채운 것」을 가린다.
type boardUnfilled struct {
	mu sync.Mutex
	n  map[string]map[string]int // 프로젝트 -> 축 -> 수
}

// setUnfilled 는 프로젝트 하나의 마지막 칸반의 못 채움으로 그 몫을 갈아 끼운다.
func (s *Service) setUnfilled(project string, owed map[string]int) {
	s.unfilled.mu.Lock()
	defer s.unfilled.mu.Unlock()
	if s.unfilled.n == nil {
		s.unfilled.n = map[string]map[string]int{}
	}
	s.unfilled.n[project] = owed
}

// BoardUnfilled 는 프로젝트마다 마지막으로 그린 칸반의 못 채운 사람 축 수의 합이다(축 이름 -> 수, board.OwedAxes 의 축만). 게이지다 -
// 원장 · 관측이 채우면 다음 칸반에서 줄어든다. 스펙 V2 는 이것이 0 이다.
func (s *Service) BoardUnfilled() map[string]int {
	s.unfilled.mu.Lock()
	defer s.unfilled.mu.Unlock()
	out := map[string]int{}
	for _, axes := range s.unfilled.n {
		for a, n := range axes {
			out[a] += n
		}
	}
	return out
}
