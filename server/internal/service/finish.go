package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 마무리 — 판단 저장 + 후속 등록 + 항목 종료 + 자원 반납을 **한 호출, 한 트랜잭션**으로.
//
// 기존 규율은 이 순서를 산문으로 강제했고(문서 → done → add → unregister),
// 순서를 어긴 세션이 실제로 있었다. 원자화하면 **검산할 순서 자체가 사라진다**.

// HandoffGuidance 는 body 없이 finish 를 부른 세션에게 그 자리에서 내는 문구다.
//
// 규율 산문을 도구 설명이나 스킬에 넣지 않는다(컨텍스트 예산 — 설계 §6).
// **필요할 때, 그 자리에서** 응답에 싣는다. 넷의 문구는 설계 §5 "남는 손 기재 넷"의
// judgment(kind=handoff) 줄 그대로다.
const HandoffGuidance = `무엇을 적어야 하는가 — 넷이다:
  ① 왜 그렇게 했나
  ② 무엇을 기각했나
  ③ 일부러 안 한 것
  ④ 확인했으나 못 한 것
안 남기면 다음 세션이 같은 조사를 처음부터 다시 하거나,
더 나쁘게는 **의도적으로 남긴 자리를 결함으로 보고 고치러 간다.**
후속이 있으면 followups 로 같은 호출에 넣어라(이미 있는 항목이면 id 만, 이 선점 뒤 이 세션이 만든 열린 항목만 이어진다) — 그러면 판단과 후속이 판단 링크로 이어진다.`

// FollowupInput 은 마무리와 같은 호출에 넣는 후속 항목이다.
type FollowupInput struct {
	ID     string
	Title  string
	Body   string
	Paths  []string
	Labels []string
	After  []model.After
	// Project 는 이 후속을 **어느 프로젝트에 만드나**다. 비면 마무리하는 항목과 같은
	// 프로젝트이고, 워크스페이스가 아닌 전건이 그 상태다.
	//
	// ★ 판단과의 링크(followup_created)는 프로젝트를 넘어 이어진다 — 총괄 항목의 판단이
	// 멤버 레포의 세부 항목을 가리키는 것이 다중 레포 배치의 기본 작업 형태이고,
	// 그 링크가 끊기면 「왜 이 항목이 생겼나」의 답이 사라진다(judgment_link.target_project
	// 가 증분 009 에서 같은 결함을 고쳤다).
	Project string
	// Card 는 카드 칸이다(결정 · 규약 줄 - 전용 경로 /finish/card). 있으면 Body 는 자유 본문이고 서버가 정본 본문을 짓는다. 잇는 후속에는
	// 못 싣는다(followup_link_fields - 기존 카드 본문을 안 덮는다).
	Card *board.CardFields
}

// FinishInput 은 마무리 한 번의 인자다.
type FinishInput struct {
	Project   string
	SessionID string
	// SessionCC 는 이 요청을 만든 대화다(요청을 만들 때 본 그 세션 행의 cc - 비면 밝히지 않음, judge.WriterOf). 물은 차례 관문이 쓴 대화로 잰다.
	SessionCC   string
	ItemID      string
	Outcome     model.ItemState // done | dropped
	Title       string
	Body        string // 핸드오프 본문. **비면 거절한다**
	CloseReason string // dropped 면 필수
	Followups   []FollowupInput
	Links       []model.JudgmentLink // 커밋 등 추가 링크
	// ExpectTurn 은 그 카드의 물은 차례(처음 진입 id)가 이것일 때만 닫으라는 조건이다(0 이면 없음). 작업자 닫기의 다시 태우기만 싣는다 -
	// 어긋나면 409 turn_changed(TurnChangedError, 쓰기 0).
	ExpectTurn int64
	// ExpectMark 는 그 카드의 물은 세션 세대(물은 세션을 정한 기록 id - 진입 · 이동 경계 · 넘기기)가 이것일 때만 닫으라는 조건이다(0 이면
	// 없음). 다시 태우기만 싣는다 - 어긋나면 409 receiver_changed(ReceiverChangedError, 쓰기 0): 넘기기 앞에 막혔던 옛 보고로 넘겨진 카드를
	// 닫지 않는다.
	ExpectMark int64
	// Idem 은 REST 의 멱등 몫이다 - 마무리와 같은 Tx 에 그 키의 기록을 남긴다(sealCommitted). 비면 안 남긴다.
	Idem TxIdem
}

// FinishResult 는 마무리 결과다.
type FinishResult struct {
	Item      model.Item     `json:"item"`
	Judgment  model.Judgment `json:"judgment"`
	Followups []model.Item   `json:"followups,omitempty"`
	Released  []string       `json:"released,omitempty"` // 함께 반납한 자원
	// SkippedFollowups 는 판단을 지키려고 tx 안에서 건너뛴 후속이다. 사유는 다섯이다:
	// 새로 만들려던 id 가 분류 뒤 이 트랜잭션 사이에 이미 생겼다 · 이을 대상이
	// 사라졌거나 못 읽었다 · 이을 대상이 분류 뒤 닫혔다 · 새 후속의 꼬리표를 쓸 수
	// 없다(담당자로 정할 계정이 없다 · 사람 상태가 둘이다) · 선행(after)으로 가리킨 같은
	// 요청의 후속이 꼬리표 거절로 빠졌다(사슬로). 각 사유는 원장
	// item.followup_skipped 에 남는다(이 칸은 id 만 낸다). Released 와 같은 성격의
	// 칸이다: "요청한 것과 실제로 된 것이 다르다"를 그 자리에서 말한다.
	SkippedFollowups []string `json:"skipped_followups,omitempty"`

	// LinkedFollowups 는 **새로 만들지 않고 판단에 이은** 기존 항목이다.
	//
	// ★ Followups 와 갈라 두는 이유가 둘이다.
	//   ① 계측: 이것들은 큐를 안 늘린다. len(out.Followups) 가 그대로 QueueBalance 의
	//     added 이고(아래), 같은 축이 원장 item.finish 의 count 를 거쳐 재생산율 R 의
	//     분자가 된다(store/event.go:203). 여기 섞으면 만들지 않은 항목이 R 을 부풀린다.
	//   ② 화면: 세션은 "만들었다"와 "이었다"를 구분해서 봐야 한다. 같은 칸에 담으면
	//     응답이 "후속 2건 등록"이라고 말하는데 큐에는 1건만 는다.
	LinkedFollowups []string `json:"linked_followups,omitempty"`

	// FollowupTurns 는 새로 만든 후속 가운데 결정 칸이 있어 사람 차례(status:human)로 든 것이다(id → "entered", 등록 응답의 turn 칸과 같은
	// 값). 없으면 칸째 빠진다.
	FollowupTurns map[string]string `json:"followup_turns,omitempty"`

	// FollowupParents 는 이 마무리가 후속(만든 것 · 이은 것)에 건 기본 부모의 결과다 - 실제로 바꾼 수 · 최종 부모(펴진 뿌리) · 그대로
	// 둔 것 · 건너뛴 것(finish_parent.go). 후속이 하나도 없으면 칸이 없다(옛 서버도 칸이 없다 - 화면은 아무 줄도 안 낸다).
	FollowupParents *FollowupParents `json:"followup_parents,omitempty"`

	// StillHeld 는 이 finish 뒤에도 **이 세션이 여전히 쥐고 있는** 항목 id 다
	// (방금 닫은 항목은 뺀다).
	//
	// ★ 왜 이 칸이 필요한가. finish 는 항목을 **하나만** 닫는다 — 항목마다 자기
	// 판단이 필요하기 때문이고 그 설계는 안 바꾼다. 그런데 pick 은 이제 묶음을
	// 집는다. 그래서 묶음 3건을 집은 세션이 finish 를 한 번 부르면 2건이 선점된
	// 채로 남는데, 지금까지 **그 사실을 말하는 표면이 하나도 없었다**:
	// Tx.FinishItem 은 닫은 항목의 선점만 반납하고, RenderFinish 에는 나머지를
	// 말하는 갈래가 없고, 세션이 생존 창을 벗어나면 보드에서도 사라진다.
	// schema.sql 에는 만료가 없고 세션 종료가 선점을 풀지도 않으므로, 그 2건은
	// **사람이 강제로 풀 때까지 다른 어떤 세션도 못 집는다.**
	//
	// ★ **포인터다.** QueueOpen·PathCheck·Bundle 과 같은 계약이다:
	//   nil        = 이 응답은 그 축을 못 읽었다(조회 실패 · 이 필드 이전의 구서버·캐시)
	//   빈 목록     = 읽었고, 남은 선점이 정말 0건이다
	// 슬라이스만 두면 그 둘이 같은 값으로 접혀, 조회가 실패한 응답이 "남은 선점
	// 없음"을 단정한다 — 이 프로젝트가 반복해서 닫아 온 실패 모양 그대로다.
	StillHeld *[]string `json:"still_held,omitempty"`

	// ConversationHeld 는 이 finish 뒤에도 같은 대화의 **다른** 카드가 쥔 선점 가운데 이 카드에서 끝낼 수 있는 것이다(store.ConversationClaims
	// - 선점 주인 판정과 같은 함수). StillHeld(이 카드 것 - fd close · 종료 훅 가드와 같은 단위)와 따로 둔다. 같은 계약의 포인터다: nil =
	// 못 읽었다(옛 서버 포함), 빈 목록 = 없다. 「남은 선점 없음」은 둘 다 빈 목록일 때만 말한다.
	ConversationHeld *[]store.ConversationClaim `json:"conversation_held,omitempty"`

	// HolderCard 는 이 finish 가 끝낸 선점을 쥐었던 같은 대화의 다른 카드다(형제의 finish - 비면 이 카드 자신이거나 선점이 없었다).
	// HolderWorktree 는 그 카드의 워크트리 끝 이름이다(표시 전용 - store.WorktreeTail, 형제 pick 거절 문구와 같은 읽기). 레인 · 랜딩 줄 행은
	// 카드 단위라 이 finish 가 놓지 않는다 - 그 카드에 남은 레인(HolderLanes)과 살아 있는 줄 행(HolderQueued)을 같은 Tx 에서 읽어 알린다.
	HolderCard     string   `json:"holder_card,omitempty"`
	HolderWorktree string   `json:"holder_worktree,omitempty"`
	HolderLanes    []string `json:"holder_lanes,omitempty"`
	HolderQueued   bool     `json:"holder_queued,omitempty"`

	// QueueBalance 는 이 마무리가 큐에 한 일과, 그 직후 큐가 어떤 상태인가다.
	//
	// ★ **포인터다** — StillHeld 와 같은 계약이다. nil 은 "수지 0"이 아니라
	// "이 응답이 그 축을 못 읽었다"이고, 0으로 접으면 조회가 실패한 응답이
	// "큐가 안 늘었다"를 단정한다.
	// 타입·상수는 finish_balance.go 에 있다 — 이 파일의 import 블록을 안 늘리려는 것이다
	// (finish_followups.go 가 갈라진 것과 같은 이유).
	QueueBalance *QueueBalance `json:"queue_balance,omitempty"`

	// AfterCandidate 는 이번에 만든 후속이 선행(`dep_sha`)으로 걸 수 있는 sha 다.
	// **이 세션의 브랜치 head 가 실제로 기본 브랜치의 조상일 때만** 채워진다.
	//
	// ★ 왜 이 칸이 있나. `landed_ref` 는 Tier A 에서 영영 NULL 이다(§3 — "러너가 실제로
	// fast-forward 한 sha 만" 들어가는데 Tier A 에 러너가 없다). 그것 자체는 의도인데,
	// **대가로 후속을 쓰는 사람이 걸 sha 를 어디서도 못 얻는다.** 실측된 사고가 있다:
	// 전제가 3일 미랜딩인 항목이 선행 없이 큐에 남아 기아 78h 1순위로 추천됐고, 집은
	// 세션이 코드를 열고서야 전제 부재를 발견했다. 배제 축(`after-unmet-sha`)은 살아
	// 있었다 — 그 축에 **넣을 값이 안 나오는 것**이 병목이었다.
	//
	// ★ **기본 브랜치의 지금 HEAD 가 아니라 이 브랜치의 head 다.** §3 이 없앤 결함이
	// 정확히 "메인 트리의 지금 HEAD 를 적어 남의 커밋이 박히던"(3회 관측) 것이다.
	// 브랜치 head 는 이 작업 자신이라 그 결함을 원리적으로 안 밟고, 조건도 더 정확하다 —
	// "내 작업이 랜딩된 뒤"이지 "그 시각에 우연히 tip 이던 남의 커밋 뒤"가 아니다.
	//
	// ★ **조상일 때만 낸다.** 랜딩 전에 내면 후속이 그 sha 를 걸어도 이미 충족이라
	// 아무것도 안 기다린다 — 안 내느니만 못하다(거짓 안심).
	//
	// 빈 문자열은 "안 냈다"이고 그 사유는 Failures 에 있다(못 읽었나 · 아직 조상이
	// 아닌가). 후속을 안 만든 호출에서는 아예 계산하지 않는다 — 아래 afterCandidate 참조.
	AfterCandidate string `json:"after_candidate,omitempty"`

	// SubprojectDrift 는 서브 프로젝트 낡음 꼬리다(subproject_tail.go) - 랜딩 전이면 이 브랜치 몫, 랜딩 뒤면 기본 브랜치 몫의 경고 수.
	// 첫 응답 바이트에 실리므로 같은 키의 재생은 지금 상태를 다시 재지 않고 같은 꼬리를 낸다. 정의가 없으면 칸이 없다.
	SubprojectDrift *BranchDrift `json:"subproject_drift,omitempty"`

	// ParentTurn 은 이 마무리가 부모의 마지막 열린 자식을 닫았을 때의 「닫을 차례」 꼬리다(finish_parent_turn.go). 없으면 이 마무리가
	// 그 전이를 안 열었다(부모 없음 · 열린 형제 있음 · 부모 이미 닫힘) 또는 옛 서버다. 첫 응답 바이트에 실리므로 같은 키의 재생은 같은
	// 꼬리를 낸다(지금 상태를 다시 재지 않는다).
	ParentTurn *model.ParentTurn `json:"parent_turn,omitempty"`

	Derived
}

// FinishVerdict 는 마무리 요청의 판정이다. Reason 은 항상 채운다.
type FinishVerdict struct {
	OK       bool
	Reason   string
	Guidance string // 거절일 때 무엇을 하면 되는지. 없을 수 있다
}

// JudgeFinish 는 마무리 인자가 성립하는지 판정한다. 순수 함수다.
//
// 불리언이 아니라 **사유와 처방**을 돌려준다. body 누락은 이 도구가 지키려는 것의 핵심이라
// 사유만으로 끝내지 않고 "무엇을 적어야 하는지"까지 낸다 —
// 판단은 원리적으로 파생 불가한 유일한 자산이고, 안 남으면 다음 세션이
// **의도적으로 남긴 자리를 결함으로 보고 고치러 간다.**
func JudgeFinish(outcome model.ItemState, itemID, body, closeReason string) FinishVerdict {
	switch {
	case strings.TrimSpace(itemID) == "":
		return FinishVerdict{Reason: "item_id 가 비었다 — 무엇을 끝내는지 없이는 종료도 판단 링크도 좌표가 없다"}

	case outcome != model.ItemDone && outcome != model.ItemDropped:
		return FinishVerdict{Reason: fmt.Sprintf(
			"outcome 은 done 또는 dropped 여야 한다(받은 값 %q)", clip(string(outcome), 32))}

	case strings.TrimSpace(body) == "":
		return FinishVerdict{
			Reason:   "판단 본문(body)이 비어 있어 끝낼 수 없다",
			Guidance: HandoffGuidance,
		}

	case outcome == model.ItemDropped && strings.TrimSpace(closeReason) == "":
		return FinishVerdict{
			Reason:   "outcome=dropped 에는 폐기 사유(close_reason)가 필수다",
			Guidance: "사유 없는 폐기는 나중에 왜 버렸는지 되짚을 수 없다 — 한 줄이면 된다.",
		}

	default:
		return FinishVerdict{OK: true, Reason: "항목 좌표·종료 상태·판단 본문이 전부 있다"}
	}
}

// Finish 는 판단 저장 + 후속 등록 + 항목 종료 + 자원 반납을 한 트랜잭션에서 한다.
//
// ★ 넷 중 하나라도 실패하면 **전부 롤백된다.** 판단만 남고 항목이 안 닫히거나,
// 항목은 닫혔는데 후속이 안 들어간 상태는 만들어지지 않는다 —
// 그 반쪽 상태가 기존 도구에서 "핸드오프는 했는데 후속이 유입되지 않은" 결함이었다.
func (s *Service) Finish(ctx context.Context, in FinishInput) (FinishResult, error) {
	if err := s.actOnSession(ctx, in.SessionID, "finish"); err != nil {
		return FinishResult{}, err
	}
	begin := time.Now() // 응답 기한의 시작(driftTail) - 실시계다
	// 세션의 있음은 처음 볼 때 한 번 잰다(labelwrite.go 의 probeWriter, add · label 과 같은 자리) - 후속 유무와 상관없이 모든 마무리가
	// 쓰기 Tx 머리에서 다시 잰다(requireWriterAs). 관문 뒤에 재면 그 사이에 지워진 세션을 「처음부터 미등록」으로 오인한다.
	pr, err := s.probeWriter(ctx, in.SessionID)
	if err != nil {
		return FinishResult{}, err
	}
	// ★ 워크스페이스 관문 — 대상 프로젝트가 이 세션이 쓸 수 있는 곳인가(service/workspace.go).
	//   명부 밖 이름은 여기서 끊긴다: 통과시키면 오타 하나가 프로젝트를 하나 만든다.
	project, err := s.GateTargetProject(ctx, in.SessionID, in.Project)
	if err != nil {
		return FinishResult{}, err
	}
	in.Project = project // 그 뒤의 조회 · 쓰기 · 기록은 관문이 판정한 값으로만 한다
	if v := JudgeFinish(in.Outcome, in.ItemID, in.Body, in.CloseReason); !v.OK {
		s.logFinishRefused(ctx, in, GateJudge)
		s.log.WarnContext(ctx, "마무리 거절",
			"project", clip(in.Project, 64), "session_id", clip(in.SessionID, 64),
			"item", clip(in.ItemID, 64), "reason", v.Reason)
		return FinishResult{}, &RefusedError{What: "finish", Reason: v.Reason, Guidance: v.Guidance}
	}
	// ★ 이미 닫힌 항목은 여기서 끊는다 - 쓰기 · 이벤트 0(거절 계측도 안 남긴다). 트랜잭션 안의 종료 술어까지 가면 판단 · 후속을 다 지은 뒤
	//   되감고, 그 사이 예약한 시도 이벤트(item.finish · 후속 …)와 실패 계측이 원장에 남는다 - 첫 종료가 정본이라는 약속은
	//   「이벤트도 그대로」다. 이 읽기와 잠금 사이에 닫히는 경합은 트랜잭션 머리의 ★ 가 같은 결말로 맞춘다.
	if err := s.refuseClosedFinish(ctx, in); err != nil {
		return FinishResult{}, err
	}
	// 종속을 남긴 채 폐기하면 **한 번** 붙잡는다 — 판정과 사유는 finish_dropped_deps.go 에 있다.
	// 후속 관문보다 먼저 본다: 이쪽은 **되돌릴 수 없는 손실**(기대던 항목들이 영구 미충족이 된다)이고
	// 저쪽은 큐에 남는 항목이라, 둘 다 걸릴 때 먼저 보여야 할 사유는 이쪽이다.
	if refused := s.judgeDroppedWithDependents(ctx, in); refused != nil {
		s.logFinishRefused(ctx, in, GateDroppedDeps)
		s.log.WarnContext(ctx, "마무리 거절 — 이 항목을 기다리는 항목이 있다",
			"project", clip(in.Project, 64), "session_id", clip(in.SessionID, 64),
			"item", clip(in.ItemID, 64))
		return FinishResult{}, refused
	}
	// 후속을 안 실었으면 **한 번** 붙잡는다 — 판정과 사유는 finish_followups.go 에 있다.
	// body 관문(위 JudgeFinish)과 같은 자리·같은 모양이다: 빠진 것을 그 자리에서 말한다.
	if len(in.Followups) == 0 {
		if refused := s.judgeMissingFollowups(ctx, in); refused != nil {
			s.logFinishRefused(ctx, in, GateFollowupsPending)
			s.log.WarnContext(ctx, "마무리 거절 — 후속이 안 실렸다",
				"project", clip(in.Project, 64), "session_id", clip(in.SessionID, 64),
				"item", clip(in.ItemID, 64))
			return FinishResult{}, refused
		}
	}
	// ① id 자체는 전부 본다 — 잇기든 만들기든 브랜치 이름 규칙을 지나야 한다.
	// ★ 같은 호출에 같은 후속 id 가 두 번 실리면 여기서 끊는다. 링크는 dedupeLinks 가
	//   살리지만, 두 번째 AddItem 은 **자기 트랜잭션의 첫 INSERT** 때문에 중복 흡수로 빠져
	//   "남이 만든 것이라 건너뛰었다"는 거짓 사유가 응답에 나간다.
	seen := make(map[string]bool, len(in.Followups))
	for i, f := range in.Followups {
		if err := ValidateItemID(f.ID); err != nil {
			s.logFinishRefused(ctx, in, GateFollowupID)
			return FinishResult{}, &RefusedError{What: "finish",
				Reason:   fmt.Sprintf("%d번째 후속: %v", i+1, err),
				Guidance: "후속 항목 id 도 브랜치 이름으로 그대로 쓰인다."}
		}
		if seen[f.ID] {
			s.logFinishRefused(ctx, in, GateFollowupDuplicate)
			return FinishResult{}, &RefusedError{What: "finish",
				Reason:   fmt.Sprintf("%d번째 후속(%s)이 같은 호출에 두 번 실렸다", i+1, clip(f.ID, 64)),
				Guidance: "같은 항목을 두 번 만들 수도, 두 번 이을 수도 없다 — 한 번만 실어라."}
		}
		seen[f.ID] = true
	}
	// ② 만들 것과 이을 것을 가른다. **부적격이면 여기서 거절한다** — 트랜잭션 진입 전이라
	//    아무것도 안 쓴다. 자격 정의와 사유는 finish_followups.go 에 있다.
	plan, refused := s.classifyFollowups(ctx, in)
	if refused != nil {
		s.logFinishRefused(ctx, in, GateFollowupIneligible)
		s.log.WarnContext(ctx, "마무리 거절 — 이을 자격이 없는 후속",
			"project", clip(in.Project, 64), "session_id", clip(in.SessionID, 64),
			"item", clip(in.ItemID, 64))
		return FinishResult{}, refused
	}
	// ②' 카드 규약 - 교차 프로젝트 후속 관문(classifyFollowups) 뒤, 트랜잭션 앞. 거절은 통째다(업무 행 · 선점 · 자원 변화 0, 거절 이벤트 1).
	//    통과면 지은 본문을 **저장 고리가 읽는 원소**(plan.Create[i].Item.Body)에 대입한다(card_convention.go).
	if err := judgeFollowupCards(in, &plan); err != nil {
		s.logFinishRefused(ctx, in, GateCardConvention)
		s.log.WarnContext(ctx, "마무리 거절 — 후속 카드 규약",
			"project", clip(in.Project, 64), "session_id", clip(in.SessionID, 64),
			"item", clip(in.ItemID, 64))
		return FinishResult{}, err
	}
	// ③ 제목·본문·경로 좌표는 **새로 만드는 것에만** 건다. 잇기는 기존 항목의 본문을
	//    안 덮으므로 다시 적게 할 이유가 없다 — 적게 하고 버리는 것이 조용한 거짓이다.
	//
	//    ★ **근거가 2026-09-16 에 바뀌었다.** 옛 근거는 "store 에 그럴 메서드가 아예 없다"
	//    였는데 이제 있다(`store.AmendItem`). 그래도 결론은 그대로다 — finish 가 그것을
	//    안 부르고, **불러서도 안 된다.** 본문 고침은 `reason` 을 요구하고 옛 값을
	//    item_revision 에 쌓는데, finish 에 얹혀 나가는 덮어쓰기에는 둘 다 없다. 사유 없이
	//    남의 본문을 갈아 끼우는 것이 정확히 그 표면이 막으려고 만들어진 것이다.
	for _, c := range plan.Create {
		f := c.Item
		if strings.TrimSpace(f.Title) == "" || strings.TrimSpace(f.Body) == "" {
			s.logFinishRefused(ctx, in, GateFollowupBody)
			return FinishResult{}, &RefusedError{What: "finish",
				Reason: fmt.Sprintf("%d번째 후속(%s)에 제목이나 본문이 없다", c.Index, clip(f.ID, 64)),
				Guidance: "후속은 다음 세션이 집을 항목이다 — 제목만 있으면 " +
					"그 세션이 무엇을 해야 하는지 다시 조사해야 한다.\n" +
					linkableHint(plan.Eligible)}
		}
		// ★ followup.paths 도 add(item.paths)와 같은 관문(judgeItemPathsCoordinate,
		// pick.go)을 거친다. Finish 는 tx 안에서 t.AddItem 을 직접 불러 Service.AddItem 의
		// 검증 루프를 거치지 않으므로, 여기서 따로 부르지 않으면 같은 사람이 같은
		// 세션에서 add 는 거절당하고 finish followup 은 조용히 통과하는 우회 문이
		// 된다 — 반쪽 발화는 균일한 부재보다 나쁘다(관문이 발화한다는 것만 가르치고
		// 다른 문에서 배신한다).
		//
		// ★ 이제 **새로 만드는 것에만** 건다. 잇기는 기존 항목의 경로를 안 건드리므로
		// 통과시킬 우회 문 자체가 없다 — finish 의 어느 갈래도 만들어진 뒤의 paths 를
		// 안 덮는다. (덮는 자리는 `amend` 하나뿐이고 이 동사는 그것을 안 부른다.)
		if err := judgeItemPathsCoordinate(f.Paths); err != nil {
			s.logFinishRefused(ctx, in, GateFollowupPaths)
			return FinishResult{}, &RefusedError{What: "finish",
				Reason: fmt.Sprintf("%d번째 후속(%s)의 %s", c.Index, clip(f.ID, 64), err),
				Guidance: "경로는 저장소 상대(internal/api/x.go) 또는 POSIX 절대경로여야 한다 — " +
					"좌표계가 다르면 이 후속 항목의 겹침 축이 조용히 죽는다."}
		}
		// ★ 선행 형식도 **여기서** 본다. 이 판정은 store.ValidateAfter 가 이미 갖고 있는데,
		// 그것을 부르는 자리가 tx 안 addAfter 뿐이었다 — 거기서 오류가 되면 ① 의 판단이
		// 함께 롤백돼 **파생 불가한 자산이 사라진다.** MCP 로 도달 가능한 갈래다(afterSchema 에
		// required 가 없어 클라이언트가 빈 객체를 막지 못한다).
		//
		// **잇기에는 안 건다** — 위 ③ 과 같은 논거다. 잇기는 기존 항목의 선행을 안 덮으므로
		// 통과시킬 우회 문 자체가 없고, 적게 하고 버리는 것이 조용한 거짓이다.
		// (만들어진 뒤의 item_after 를 무는 자리는 `store.RemoveAfter` 하나이고 그것은 **끊기만**
		// 한다 — 거는 문은 AddItem 밖에 없다. `amend` 도 이 축은 안 건드린다, DESIGN §11.)
		for k, a := range f.After {
			if err := store.ValidateAfter(a); err != nil {
				s.logFinishRefused(ctx, in, GateFollowupAfter)
				return FinishResult{}, &RefusedError{What: "finish",
					Reason: fmt.Sprintf("%d번째 후속(%s)의 %d번째 선행: %v",
						c.Index, clip(f.ID, 64), k+1, err),
					Guidance: "선행 하나에는 item·job·sha 중 **정확히 하나**를 채운다 — " +
						"미랜딩 항목은 item, 이미 랜딩된 커밋은 sha, Tier B 잡은 job 이다."}
			}
		}
	}
	// ★ 판단 링크의 종류도 tx 진입 전에 본다. 열거 위반은 judgment_link 의 CHECK 가 잡지만
	// 그 자리는 tx 안이고, 거기서 죽으면 방금 쓴 판단이 함께 롤백된다. HTTP 경로
	// (internal/api/handlers_items.go 가 target_kind 를 문자열로 그대로 받는다)로 도달한다.
	//
	// item_id 로 자동 생성되는 링크는 검사하지 않는다 — 그것은 이 함수가 만들고 종류가
	// 상수("item")다. 여기서 보는 것은 **호출자가 실은 것**뿐이다.
	for i, l := range in.Links {
		if err := store.ValidateLink(l); err != nil {
			s.logFinishRefused(ctx, in, GateJudgmentLinkKind)
			return FinishResult{}, &RefusedError{What: "finish",
				Reason:   fmt.Sprintf("%d번째 링크: %v", i+1, err),
				Guidance: "링크의 target_kind 는 " + strings.Join(store.LinkTargetKinds, "·") + " 중 하나다."}
		}
	}

	now := s.now()
	if s.afterGate != nil {
		s.afterGate() // 시험의 끼움 자리 - 잠금 밖 관문(닫힌 항목 포함)을 지난 뒤 · 쓰기 Tx 앞
	}

	var out FinishResult
	err = s.st.Tx(ctx, func(t *store.Tx) (err error) {
		// ★ 쓰기 전의 거절(잠금 안 재인가 · 부모 쓰기의 쓰는 쪽 관문)로 서면 원장 변화가 종류 불문 0 이다 - 아래 예약 이벤트(item.finish ·
		//   건너뛰기 …)도 버리고, 트랜잭션 뒤 item.finish.fail 도 안 남긴다(add 의 거절과 같은 결말). 부모 쓰기의 관문은 후속을 돌다
		//   예약 뒤에야 날 수 있어 순서만으로는 못 맞춘다. 앞 관문(refuseClosedFinish)을 지난 뒤 잠금 전에 닫힌 항목의 다시 닫기(종료 술어의
		//   ItemClosedError)도 같은 결말이다 - 앞 관문과 같은 「쓰기 · 이벤트 0」이다(finishLeavesNoTrace).
		defer func() {
			if finishLeavesNoTrace(err) {
				t.DiscardReserved()
			}
		}()
		// ★ 주체 · 세션 재인가는 **늘** 한다 - 아래 관문 · 재조회 · 거르기 **전에**, 예약 이벤트보다도 먼저. 후속이 있을 때만 하면 두 길이
		//   샌다: 철회된 주체의 판단 · 종료가 커밋되고(이을 후속이 분류 뒤 닫혀 재인가를 건너뛴 경합과 같은 꼴), 물은 차례 관문이 철회된
		//   주체에게 403 · 401 대신 409 asker_only 와 물은 대화의 current 를 낸다(DESIGN 「처리 자격 관문」의 순서). 카드가 물은 차례인지는
		//   관문이 이 뒤에 읽으므로 재인가를 그것으로 가르지 않는다. 후속의 꼬리표 · 담당자 · 띄운 세션과 기본 부모 쓰기가 이 쓰는 쪽(fw)을
		//   쓴다.
		fw, err := s.requireWriterAs(ctx, t, pr, "finish")
		if err != nil {
			return err
		}
		// ★ 물은 차례 관문 - 재인가 뒤 · 예약 이벤트 앞이다(asker_gate.go). 열린 물은 차례가 아닌 카드는 카드 한 줄 읽고 지난다. 차례
		//   · 세대 조건(ExpectTurn · ExpectMark - 다시 태우기만 싣는다)도 여기서 잰다. 그 판정이 닫기 흔적이 확인하지 않을 차례(heldTurn)를 정한다 - 닫은 뒤에는
		//   카드의 열린 차례를 다시 읽을 수 없다.
		gateIn, gateV, err := s.askerGate(ctx, t, judge.GateFinish, in.Project, in.ItemID, in.SessionID, in.SessionCC,
			judge.GateWant{Turn: in.ExpectTurn, Mark: in.ExpectMark})
		if err != nil {
			return err
		}
		heldTurn := judge.CloseHeldTurn(gateIn, gateV)
		if err := refuseDroppingAnsweredAsk(t, in); err != nil {
			return err
		}
		// ★ 시도를 **먼저** 예약한다. Tx.LogEvent 는 롤백된 뒤에도 흘러가므로
		//   "무엇을 시도했다 실패했나"가 원장에 남는다 — 끝에 두면 성공한 것만 세게 되고,
		//   그러면 §10 의 "세션당 쓰기 호출 수"가 실패를 못 본다.
		finishEv := map[string]any{
			"item": in.ItemID, "mode": string(in.Outcome),
			// ★ count 는 **실제로 만든 후속의 수**다(아래 후속 등록이 끝난 뒤 out.Followups 로 채운다). 잇기를 여기 세면
			//   store.QueueReproduction 이 만들지도 않은 항목을 재생산율 R 의 분자로 더한다 — DESIGN §10 이 R 을 이 설계의
			//   판정 축으로 세운 자리라 조용히 거짓이 된다. 같은 이유로 tx 안에서 건너뛴 후속(꼬리표 거절 · 중복 · 그 선행을
			//   잃은 후속)도 세지 않는다 - 계획값을 적으면 만든 것이 0 인 마무리가 R 에 1 을 더한다.
			//
			// ★ attempted 는 **만들려 한 수**다(분류가 정한 계획). 이 줄이 예약한 이벤트는 tx 가 롤백돼도 흘러가고(store.go 의
			//   flushDeferred), 그때 payload 에 결말이 찍혀(store.TxOutcomeKey) QueueReproduction 이 분모·분자에서 뺀다 - 무엇을
			//   시도했는지는 롤백된 행에서도 attempted 로 남는다. 그것이 이 이벤트의 존재 이유라 count 와 따로 둔다.
			//   예약된 payload 는 흘릴 때 복사하므로(store 의 withOutcome) 아래에서 count 를 고친 값이 실린다.
			"count": 0, "attempted": len(plan.Create), "linked": len(plan.Link),
			"bytes": len(in.Body), // §10 "세션당 판단 바이트" — 0 에 수렴하면 위험 신호다
		}
		t.LogEvent("item.finish", in.Project, in.SessionID, finishEv)

		// ★ 무엇을 만들고 무엇을 이을지 **이 안에서** 확정한다. 트랜잭션 밖 분류는 참고값이고,
		//   BEGIN IMMEDIATE(store/store.go:211)가 다른 커넥션을 막는 이 안쪽이 정본이다.
		//
		// ★ **여기서는 거절하지 않는다.** 오류를 올리면 ① 의 판단이 함께 롤백된다.
		//   어긋난 것은 건너뛰고 원장에 남긴다 — 자격 거절은 tx 진입 전에 이미 끝났다.
		//
		// ★ 그래서 이 절에서 DB 오류를 받고 이어 가는 자리(아래 읽기 둘 · 후속 등록)는 전부 t.Savepoint 안이다.
		//   Postgres 는 문장 하나가 실패하면 트랜잭션을 통째로 버려(25P02) 판단까지 커밋되지 않는다.
		//   ON CONFLICT 로 오류를 안 만드는 길을 안 고른 까닭: 읽기 오류는 충돌이 아니고, 후속 등록은
		//   중복이 거절이어야 하는 다른 호출자(add)와 같은 store 메서드다.
		//
		// ★ 건너뛰는 것은 뜻이 정해진 오류뿐이다. 저장점 안에서 받았어도 store.Unabsorbable(잠금 · 직렬화 · 교착 ·
		//   문맥 끝 · 스키마 어긋남 같은 저장층 실패)이면 판단과 함께 올린다. 건너뛰면 「이 후속은 못 만들었다 ·
		//   못 이었다」가 원인 없이 추가 전용 원장에 굳는데, 그 실패는 같은 요청을 다시 보내면 풀리는 것이다.
		// ★ 후속은 원래 카드(마무리하는 항목)를 띄운 대화를 그대로 물려받는다(띄운 세션 · 띄운 순간의 cc → item.inherited_by · inherited_cc)
		//   - 독립 cc 무인 작업자의 후속은 쓴 대화 · 만든 대화가 모두 그 작업자라, 물려받지 않으면 후속이 사람 차례에 들어갈 때 물은 대화가
		//   없다(DESIGN 「물은 세션」). dispatched_by 는 안 건드린다(띄우지 않은 후속을 작업 중으로 올리지 않는다) - 후속이 나중에 띄워지면
		//   그 띄운 대화가 이긴다. 원래 카드가 물려받은 쌍도 사슬로 넘긴다(store.HeritableOf - judge.Heritable). 읽기는 실제로 만들 후속이
		//   있을 때 한 번뿐이다(heritable) - 후속 없는 · 잇기만 하는 마무리의 잠금 구간에 질의를 더하지 않는다.
		heritable := finishHeritable(t, in)
		creates := make([]model.Item, 0, len(plan.Create))
		for _, c := range plan.Create {
			// ★ **c.Project 로 본다 — in.Project 가 아니다.** 후속이 멤버 레포로 갈 수
			//   있고(증분 015), 여기서 요청 프로젝트로 존재를 물으면 «남의 레포에 같은
			//   id 가 있나»를 엉뚱한 곳에서 묻게 된다. 그러면 이미 있는 항목 위에 덮어
			//   쓰려다 아래 AddItem 의 중복 갈래로 빠지고, 그 이벤트는 원인을 틀리게 적는다.
			//
			// 없음과 행 값을 못 푼 것은 「없다」와 같이 만들기로 간다 - 실제로 있으면 아래 중복 갈래가 받는다.
			_, err := store.SavepointValue(t, func(sp *store.Tx) (model.Item, error) {
				return sp.GetItem(c.Project, c.Item.ID)
			})
			switch {
			case err == nil:
				out.SkippedFollowups = append(out.SkippedFollowups, c.Item.ID)
				t.LogEvent("item.followup_skipped", c.Project, in.SessionID, map[string]any{
					"item": c.Item.ID,
					"why":  "분류 뒤 이 트랜잭션 사이에 같은 id 의 항목이 생겼다 — 판단을 지키려고 이 후속만 건너뛴다",
				})
				continue
			case store.Unabsorbable(err):
				return fmt.Errorf("후속 %s 가 이미 있는지 못 읽었다: %w", c.Item.ID, err)
			}
			creates = append(creates, model.Item{
				Project: c.Project, ID: c.Item.ID, Title: c.Item.Title, Body: c.Item.Body,
				Paths: c.Item.Paths, Labels: c.Item.Labels, State: model.ItemOpen,
				After: c.Item.After, CreatedAt: now, CreatedSession: in.SessionID,
			})
		}
		linked := make([]string, 0, len(plan.Link))
		swapped := map[string]bool{} // 분류 때 본 카드가 아닌 이은 후속(같은 좌표에 다른 카드) - 부모를 안 쓴다(finish_parent.go)
		for _, l := range plan.Link {
			id := l.ID
			it, err := store.SavepointValue(t, func(sp *store.Tx) (model.Item, error) {
				return sp.GetItem(in.Project, id)
			})
			// ★ **사유를 셋으로 가른다.** judgment·event 는 추가 전용이라 여기 적은 원인이
			//   영구히 남는다 — "사라졌거나 닫혔다" 한 문구로 접으면 DB 를 못 읽었을 뿐인 것이
			//   "닫혔다"로 굳고, 그 거짓은 나중에 되짚을 방법이 없다. 같은 파일의 itemExists 가
			//   (exists, observed) 로 가르고 refuseIneligibleFollowup 이 사유를 셋으로 가르는
			//   것과 같은 규율이다. DB 가 못 읽은 것(Unabsorbable)은 사유로 적지 않고 올린다(위 ★).
			//
			// ★ "item" 키는 세 갈래 모두에 남긴다 — 빼면 나중에 **어느** 후속이 빠졌는지 못 되짚는다.
			//
			// ★ 이 갈래들은 **분류 뒤 이 트랜잭션 사이**에만 도달한다. 그 창은 Service.now 가
			//   불리는 자리라 시계 후크로 결정론적으로 벌릴 수 있다 — 닫힘 갈래는
			//   TestFinishSkipsALinkTargetThatClosedBetweenClassifyAndTx 가, 올리는 갈래는
			//   TestFinishRaisesALinkTargetReadFailure 가 잠근다. 지워짐 · 값을 못 푼 갈래는 아직 시험이 못 밟는다.
			var why string
			switch {
			case store.Unabsorbable(err):
				return fmt.Errorf("이을 후속 %s 를 못 읽었다: %w", id, err)
			case errors.Is(err, store.ErrNotFound):
				why = "이을 대상이 분류 뒤 지워졌다 — 판단을 지키려고 이 후속만 건너뛴다"
			case err != nil:
				why = "이을 대상의 행을 못 풀었다(값 해석 실패) — 판단을 지키려고 이 후속만 건너뛴다"
			case it.State != model.ItemOpen:
				why = "이을 대상이 분류 뒤 닫혔다 — 판단을 지키려고 이 후속만 건너뛴다"
			}
			if why != "" {
				out.SkippedFollowups = append(out.SkippedFollowups, id)
				t.LogEvent("item.followup_skipped", in.Project, in.SessionID, map[string]any{
					"item": id, "why": why,
				})
				continue
			}
			if !it.CreatedAt.Equal(l.CreatedAt) {
				swapped[id] = true
			}
			linked = append(linked, id)
		}

		// ② 후속 등록 — **새로 만들 것만** 돈다. **① 의 판단보다 먼저** 돈다.
		//
		// ★ 순서가 링크의 정직성이다. 판단의 링크는 이 마무리가 **실제로 만든** 항목만 가리켜야 한다. 판단을 먼저
		//   쓰면 아래 중복 갈래로 건너뛴 후속에도 링크가 이미 박혀, 이 판단이 먼저 있던 남의 항목을 「이 마무리의
		//   후속」으로 영구히 가리킨다(judgment_link 도 추가 전용이다). 같은 트랜잭션이라 무엇을 먼저 써도 커밋은
		//   함께다 - 번호(① 판단 · ② 후속)는 자산의 이름으로 두고(다른 파일이 그 번호로 부른다) 실행 순서만 바꿨다.
		//
		// ★ 중복 흡수 갈래는 남는다. 바로 위 t.GetItem 이 "없다"고 본 뒤에도 같은
		//   트랜잭션 안에서 부딪히는 길이 남아 있고(같은 호출의 중복은 tx 전에 거절하지만
		//   그 거절이 미래에 느슨해질 수 있다), 무엇보다 여기서 오류를 올리면 ① 의 판단이
		//   함께 죽는다. lane.release_skipped 갈래와 같은 성격의 최후 방어다.
		//
		// ★ 이 갈래는 바로 위 t.GetItem 선검사와 쓰기 직렬화(전역 잠금) 때문에 운영에서는 거의 안 밟힌다.
		//   시험은 앞 후속이 들어가는 순간 뒤 후속과 같은 id 의 항목을 만드는 트리거로 갈래를 결정론적으로 고른다
		//   (finish_savepoint_test.go, 두 엔진).
		//
		// ★ 저장점 안에서 부른다. 저장점이 없으면 Postgres 에서 이 중복 흡수가 트랜잭션을 버려 ① 의 판단까지
		//   사라지고, SQLite 에서도 AddItem 이 선행 행을 쓰다 실패하면 반쯤 만든 항목이 남는다.
		//
		// ★ 건너뛰는 것은 **item 표의 중복**뿐이다(ConflictError.Target, store/constraint.go). AddItem 은 item_after 도
		//   쓰므로, 대상을 안 보면 선행 행의 키 충돌까지 「같은 id 의 항목이 이미 있다」로 접어 거짓 사유를 원장에
		//   굳히고 커밋한다. 다른 표의 중복은 이 후속을 만들다 서버가 불변식을 깬 것이라 올린다.
		// ★ 후속의 꼬리표 · 담당자 · 띄운 세션은 add · label 과 같은 길이다(labelwrite.go) - 후속에 옛 이름 status:owner 가 오면 새
		//   이름으로, 사람 차례면 담당자를 채운다. 그 쓰는 쪽(fw)은 이 Tx 머리에서 다시 쟀다.
		// ★ 꼬리표 판정이 그 후속만의 거절(담당자로 정할 계정이 없다 · 사람 상태가 둘이다)이면 그 후속만 건너뛰고 판단은 남긴다 -
		//   위 중복 갈래와 같은 규율이다. 그 밖의 오류(저장층 실패)는 판단과 함께 올린다.
		labeled := creates[:0]
		refused := map[[2]string]bool{} // 꼬리표 거절로 빠진 후속(프로젝트, id)
		for _, it := range creates {
			// 저장점 안에서 부른다 - 소유자 조회 같은 읽기 오류를 받고 이어 가면 Postgres 는 트랜잭션을 버린다(아래 AddItem 과 같은 규율)
			// 결정 칸 후속은 꼬리표 계획 앞에서 사람 차례로 들인다(admitDecisionTurn - add 와 같은 자리). 담당자를 정할 수 없으면 아래
			// 꼬리표 거절 갈래로 그 후속만 빠진다.
			admitDecisionTurn(&it)
			if err := t.Savepoint(func(sp *store.Tx) error { return labelItem(sp, fw, &it) }); err != nil {
				why, ok := labelRefusal(err)
				if !ok {
					return err
				}
				out.SkippedFollowups = append(out.SkippedFollowups, it.ID)
				t.LogEvent("item.followup_skipped", it.Project, in.SessionID, map[string]any{
					"item": it.ID,
					"why":  "후속의 꼬리표를 쓸 수 없다(" + clip(why, 200) + ") — 판단을 지키려고 이 후속만 건너뛴다",
				})
				refused[[2]string{it.Project, it.ID}] = true
				continue
			}
			inherit, err := heritable()
			if err != nil {
				return err
			}
			it.InheritedBy, it.InheritedCC = inherit.By, inherit.CC
			labeled = append(labeled, it)
		}
		// ★ 빠진 후속을 선행(after)으로 가리키는 같은 요청의 후속도 건너뛴다(사슬로). 만들면 그 선행이 원장에 영영 없어 아무도 집을 수
		//   없는 항목이 큐에 남는다. 좌표(프로젝트/id)와 사유를 원장에 남긴다.
		kept, orphaned := dropFollowupsAfter(labeled, refused)
		for _, d := range orphaned {
			out.SkippedFollowups = append(out.SkippedFollowups, d.Item.ID)
			t.LogEvent("item.followup_skipped", d.Item.Project, in.SessionID, map[string]any{
				"item": d.Item.ID, "after": d.After,
				"why": "선행 후속 " + clip(d.After, 200) + " 를 이 마무리에서 건너뛰어 이 후속은 집을 수 없다 — 판단을 지키려고 이 후속도 건너뛴다",
			})
		}
		creates = kept
		var parents followupParentTally
		for _, it := range creates {
			// ★ 기본 부모(마무리 항목)는 같은 저장점 안에서 판정 → INSERT → 쓰기다(finish_parent.go). 부모의 업무 거절은 부모만 빼고,
			//   그 밖의 부모 쪽 오류는 중복 흡수로 접지 않고 묶음 전체를 올린다.
			child := model.ItemRef{Project: it.Project, Item: it.ID}
			pw := followupParentWrite(ctx, in, fw, child, viaFollowup, now)
			var pres *store.ParentResult
			var pskip *FollowupParentSkip
			if err := t.Savepoint(func(sp *store.Tx) error {
				var err error
				pres, pskip, err = addFollowupWithParent(sp, it, pw, in.SessionID)
				return err
			}); err != nil {
				var perr *followupParentError
				if errors.As(err, &perr) {
					return perr.Err
				}
				var conflict *store.ConflictError
				if errors.As(err, &conflict) && conflict.Kind == store.ConflictDuplicate && conflict.Target == store.TargetItem {
					out.SkippedFollowups = append(out.SkippedFollowups, it.ID)
					t.LogEvent("item.followup_skipped", in.Project, in.SessionID, map[string]any{
						"item": it.ID,
						"why":  "같은 id 의 항목이 이미 있다 — 판단을 지키려고 이 후속만 건너뛴다",
					})
					continue
				}
				// ★ 타입 있는 껍데기다. 나르는 것은 **단계**이고, 그 단계를 원장의 갈래가
				//   읽는다(service/logfail.go 의 failCause). fmt.Errorf 로 감싸면 leaf 오류의
				//   종류만 남아 "후속 인자가 틀렸다"가 "끝내려는 항목이 없다"로 굳는다.
				//   문구는 앞 판과 글자 그대로 같다 — 그것을 단정하는 시험이 있다.
				return &followupWriteError{ID: it.ID, Err: err}
			}
			// ★ **이 세션이 만들었다**를 원장에 남긴다(2026-08-11). 이 이벤트가 없던 동안
			// sessionSpawnedOpen 이 item.add 만 봤고, 그래서 **같은 세션이 앞선 마무리에서
			// 만든 후속을 다음 마무리에서 이을 수 없었다** — 이 기능이 권하는 사용법이 정확히
			// 막혀 있었다.
			//
			// ★ **item.add 를 쓰지 않는다.** 그 이벤트는 Service.AddItem 하나가 남기는 것으로
			// 두고 별도 kind 로 가른다. 이유는 소비자가 둘이고 요구가 다르기 때문이다 —
			// 자격(classifyFollowups)은 이 항목을 **봐야** 하고, 관문(judgeMissingFollowups)이
			// 보는 "바닥에 떨어뜨린 것"에는 **들지 않아야** 한다(이미 판단에 매달렸으므로).
			// 한 kind 로 접으면 그 둘을 가를 축이 원장에서 사라진다. 술어를 가르는 자리는
			// followupCandidates 이고, 그 짝을 시험 둘이 잠근다
			// (finish_followup_created_eligibility_test.go).
			// ★ **이벤트의 project 는 항목이 앉은 곳이다.** 자격 조회(sessionSpawnedOpen)가
			//   프로젝트로 자르므로, 여기에 요청 프로젝트를 적으면 멤버 레포에 만든 후속이
			//   그 레포에서는 「이 세션이 만든 적 없는 항목」이 된다.
			t.LogEvent(followupCreatedEvent, it.Project, in.SessionID, map[string]any{
				"item": it.ID,
				"why":  "이 마무리의 followups 로 만들었다 — 다음 마무리에서 이을 수 있다",
			})
			parents.record(child, pres, pskip)
			if pres != nil {
				it.Parent = pres.After // 응답 항목의 부모는 같은 Tx 에서 다시 읽은 행의 것이다
			}
			out.Followups = append(out.Followups, it)
			if turn := decisionTurnOf(it); turn != "" {
				if out.FollowupTurns == nil {
					out.FollowupTurns = map[string]string{}
				}
				out.FollowupTurns[it.ID] = turn
			}
		}
		// ★ 이은 후속은 지금 부모가 없을 때만 붙인다(KeepParent - 이미 있는 부모를 덮지 않는다). 쓰는 쪽 관문은 붙이든 그대로 두든
		//   SetParent 가 먼저 다시 잰다. 분류 때 본 카드가 아니면(swapped) 부모를 쓰지 않고 건너뛴다.
		for _, id := range linked {
			child := model.ItemRef{Project: in.Project, Item: id}
			var res store.ParentResult
			var skip *FollowupParentSkip
			if swapped[id] {
				sk := linkTargetChangedSkip(child)
				skip = &sk
			} else {
				var refusal *judge.ParentRefusal
				res, err = t.SetParent(followupParentWrite(ctx, in, fw, child, viaFollowupLink, now))
				if refusal, err = parentRefusalOf(err); err != nil {
					return err
				}
				if refusal != nil {
					sk := skipOfRefusal(child, refusal)
					skip = &sk
				}
			}
			if skip != nil {
				if err := recordFollowupParentSkip(t, in.SessionID, *skip); err != nil {
					return err
				}
				parents.record(child, nil, skip)
				continue
			}
			parents.record(child, &res, nil)
		}
		out.FollowupParents = parents.result()
		finishEv["count"] = len(out.Followups) // 실제로 만든 수(위 finishEv 의 ★)

		// ① 판단 — 이것이 원리적으로 파생 불가한 유일한 자산이다. 실행은 ② 뒤다(② 머리의 ★).
		//
		// 링크 = 이 항목 + 호출자가 준 링크 + **실제로 만든 것**(out.Followups) + **실제로 이을 것**.
		// dedupeLinks 를 지나는 이유는 그 함수 주석에 있다(겹치면 판단이 통째로 사라진다).
		links := append([]model.JudgmentLink{{TargetKind: "item", TargetID: in.ItemID}}, in.Links...)
		for _, it := range out.Followups {
			// ★ **교차 프로젝트 링크는 target_project 를 채운다**(증분 009). 안 채우면
			//   읽는 쪽이 판단 자신의 project 로 잘라서, 멤버 레포에 만든 후속을 집는
			//   세션에게 「왜 이것이 생겼나」가 영영 안 보인다 — 그 침묵이 009 를 만든
			//   결함 자체다. 같은 프로젝트면 비운다(옛 링크 4240건과 같은 모양).
			tp := ""
			if it.Project != in.Project {
				tp = it.Project
			}
			links = append(links, model.JudgmentLink{
				TargetKind: "item", TargetID: it.ID, TargetProject: tp,
			})
		}
		for _, id := range linked {
			links = append(links, model.JudgmentLink{TargetKind: "item", TargetID: id})
		}
		j, err := t.AddJudgment(model.Judgment{
			Project: in.Project, SessionID: in.SessionID, At: now,
			Kind: model.JudgmentHandoff, Title: in.Title, Body: in.Body, Links: dedupeLinks(links),
		})
		if err != nil {
			return err
		}
		out.Judgment = j

		// ②' 잇기는 원장에만 남는다 — 항목을 안 만들었으므로 out.Followups 에 안 담는다.
		for _, id := range linked {
			t.LogEvent("item.followup_linked", in.Project, in.SessionID, map[string]any{
				"item": id,
				"why":  "이 세션이 이 선점 뒤에 만든 열린 항목이라 새로 만들지 않고 판단에 이었다",
			})
		}
		out.LinkedFollowups = linked

		// ③ 앞: 끝낼 선점의 회차(쥔 카드 · 취득 시각 - store.FinishHolderKey)를 시도 기록에 싣는다. 행위 카드는 이벤트의 세션이라 같은
		//   대화의 형제 카드가 집은 선점을 이 카드가 끝내면(store.Tx.ClaimOwned) 둘이 갈리고, 선점 이력 접기는 이 회차의 구간만 닫는다.
		//   선점 행은 옮기지 않는다. 쥔 카드가 다르면 그 카드의 레인 · 줄 행(카드 단위 - 아래 ④ 는 이 카드 것만 놓는다)을 같은 Tx 에서
		//   읽어 응답에 알린다(HolderCard).
		holderCard := ""
		switch live, lerr := t.LiveClaim(in.Project, in.ItemID); {
		case lerr == nil:
			finishEv[store.FinishHolderKey] = store.RoundOf(live)
			if live.SessionID != in.SessionID {
				holderCard = live.SessionID
			}
		case !errors.Is(lerr, store.ErrNotFound):
			return lerr
		}
		// ③ 항목 종료(선점 반납을 포함한다). 이것이 부모의 마지막 열린 자식이었으면 같은 트랜잭션에 item.children_closed 가 들어가고
		//   (전이 판정 · 기록의 실패는 이 마무리 전체를 되감는다 - store 의 closeTurn), 꼬리 칸만 저장점에서 읽는다(parentTurnTail).
		turn, err := t.FinishItemAs(model.ItemRef{Project: in.Project, Item: in.ItemID}, in.Outcome, in.CloseReason,
			store.Closer{Via: store.CloseViaFinish, Actor: principalOf(ctx), SessionID: in.SessionID, SessionCC: in.SessionCC, At: now,
				HeldTurn: heldTurn})
		if err != nil {
			return err
		}
		// 대화를 밝힌 쓰기는 그 대화의 떠난 뒤 신호로도 센다(넘겨받기의 holder_signaled 재료 - store.Tx.NoteWriteAfterLeave).
		if err := t.NoteWriteAfterLeave(in.SessionID, in.SessionCC, now); err != nil {
			return err
		}
		if turn != nil {
			if out.ParentTurn, err = s.parentTurnTail(ctx, t, *turn,
				store.ClaimWriter{Session: in.SessionID, CC: in.SessionCC, At: now}); err != nil {
				return err
			}
		}

		// ④ 이 세션이 쥔 자원 반납. 규율 산문이 강제하던 마지막 단계다.
		//
		// ★ holds 를 **트랜잭션 안에서** 읽는다. 밖에서 읽으면 그 사이에 사람이 레인을
		//   강제 회수했을 때 아래 반납이 ErrNotFound 를 올리고, 그 오류가 ①②③ 을 통째로
		//   롤백시켜 **원리적으로 파생 불가한 유일한 자산인 판단이 사라진다.**
		holds, err := t.ListHeld(in.Project)
		if err != nil {
			return err
		}
		for _, h := range holds {
			if holderCard != "" && h.SessionID == holderCard {
				out.HolderLanes = append(out.HolderLanes, h.Resource)
			}
			if h.SessionID != in.SessionID {
				continue
			}
			if err := t.ReleaseResource(in.Project, h.Resource, store.Holder{SessionID: in.SessionID}); err != nil {
				var held *store.ResourceHeldError
				if errors.Is(err, store.ErrNotFound) || errors.As(err, &held) {
					// ★ 남이 이미 반납했거나 강제로 회수했다. 그것은 finish 를 실패시킬
					//   이유가 아니다 — 원장에만 남기고 Released 에서 뺀다.
					//
					// ★ **개정 — 인용이 두 갈래 중 하나에서만 맞았다.** 원래 이 자리는 위 두 줄
					//   뒤에 "(item.go 의 ReleaseClaim 과 같은 규율)" 한 마디로 두 갈래를 함께
					//   인용했다. 갈래마다 선례가 갈린다:
					//
					//   ⓐ ErrNotFound — 선례가 **맞다.** 여기서 뜨는 ErrNotFound 는 바로 위
					//     ListHeld 가 살아 있는 행으로 내준 뒤 사라진 것이므로 "이미 반납됐다"
					//     하나뿐이고, ReleaseClaim 도 그 상황을 `return nil` 로 삼킨다(item.go 의
					//     "이미 반납됐다. 멱등하게 통과시킨다"). 계층만 다르다 — 그쪽은 저장층
					//     안에서 삼키고, 이쪽은 heldBy 가 `released_at IS NULL` 만 보므로 같은
					//     상황이 ErrNotFound 로 올라와 호출자인 여기가 삼킨다.
					//     같은 문장이 service/landing.go 의 이탈 갈래에도 있는데 **그쪽은 옳다** —
					//     거기 갈래는 이 ⓐ 하나뿐이라 통째로 인용해도 어긋날 데가 없다.
					//
					//   ⓑ ResourceHeldError — 선례가 **정반대다.** ReleaseClaim 은 바로 그 상황
					//     (남이 쥐고 있다)에서 ClaimHeldError 를 **올린다.** 이 흡수는 선례를 못
					//     빌리고, 빌리지 않고 서는 근거가 셋이다:
					//     · 배타를 하나도 안 약화시킨다 — ReleaseResource 는 점유자가 다르면
					//       UPDATE 를 아예 안 친다(store/resource.go). 남의 점유는 그대로 남는다.
					//     · 여기는 **지목 반납이 아니라 쓸어담기다.** ReleaseClaim 은 호출자가
					//       항목을 지목해 명령한 자리라 "그건 남의 것이다"를 반드시 알려야 하지만,
					//       이 루프는 ListHeld 를 훑어 자기 것만 걷는 청소라 걷을 것이 이미
					//       사라졌다는 사실이 명령 실패가 아니다. 같은 함수의 ③(FinishItem)이
					//       ClaimHeldError 를 그대로 올리는 것(TestFinishRefusesSomeoneElsesItem)과
					//       여기가 갈리는 이유가 그 구분이다.
					//     · 롤백 대가가 비대칭이다 — 오류를 올리면 ① 의 판단이 함께 사라지고,
					//       넷 중 그것만이 원리적으로 파생 불가하다.
					//
					// ★ **두 갈래 다 지금은 안 밟힌다. 단 그것은 바로 위 전제에 달려 있다** —
					//   holds 를 트랜잭션 **안에서** 읽는 한 ListHeld 와 ReleaseResource 사이에
					//   남이 못 끼어들어 어느 쪽도 안 뜬다. 그 읽기를 트랜잭션 밖으로 되돌리면
					//   둘 다 살아나므로 이 분기는 지우지 않는다. 전제를 잠근 것은
					//   TestFinishSurvivesAForcedReleaseRacingIt 이고, 그 시험이 단정하는 값이
					//   바로 아래 lane.release_skipped 가 **0건**이라는 것이다.
					//
					// ★ 아래 사유 문자열은 두 갈래를 한 문장으로 적는다. **일부러 안 갈랐다** —
					//   가르려면 코드가 늘고, 늘어난 그 코드를 밟는 시험은 위 전제 때문에 쓸 수 없다.
					t.LogEvent("lane.release_skipped", in.Project, in.SessionID,
						map[string]any{"resource": h.Resource, "why": "이미 반납되었거나 남이 회수했다"})
					continue
				}
				return fmt.Errorf("자원 %s 반납 실패: %w", clip(h.Resource, 64), err)
			}
			out.Released = append(out.Released, h.Resource)
		}

		// ★ 줄 행 닫기는 **반납 루프 밖에서 조건 없이** 한다. 루프 안에 두면 레인을 안 쥔 채
		//   줄만 서 있던 세션(대기 중 마무리)의 유령 행이 안 닫힌다. 살아 있는 행이 없으면
		//   무동작으로 통과하므로 줄을 한 번도 안 선 세션에도 안전하다.
		if err := t.CloseLandingRowBySession(
			in.Project, in.SessionID, model.LandingLeftFinish, ""); err != nil {
			return err
		}
		if holderCard != "" {
			out.HolderCard = holderCard
			switch sess, serr := t.GetSession(holderCard); {
			case serr == nil:
				out.HolderWorktree = store.WorktreeTail(sess.Worktree)
			case !errors.Is(serr, store.ErrNotFound):
				return serr
			}
			switch _, qerr := t.LiveLandingRow(in.Project, holderCard); {
			case qerr == nil:
				out.HolderQueued = true
			case !errors.Is(qerr, store.ErrNotFound):
				return qerr
			}
		}

		// 멱등 기록을 마무리와 한 Tx 에 남긴다(sealCommitted). 커밋 뒤에 재는 칸(남은 선점 · 같은 대화의 선점 · 큐 수지 · 선행 후보 ·
		// 낡음 꼬리)은 비어 「못 읽었다」로 읽히고, 항목은 이 Tx 가 커밋하는 사실(id · 상태 · 폐기 사유)이다 - 되읽기 실패와 같은 꼴.
		sealed := out
		sealed.Item = model.Item{Project: in.Project, ID: in.ItemID, State: in.Outcome, CloseReason: in.CloseReason}
		sealed.Derived = sealedDerived(now, "item")
		return sealCommitted(t, in.Idem, http.StatusOK, sealed)
	})
	if err != nil {
		if finishLeavesNoTrace(err) {
			return FinishResult{}, err // 쓰기 전의 거절 · 다시 닫기 - 실패 이벤트도 안 남긴다(위 Tx 머리의 ★)
		}
		s.logFail(ctx, "item.finish", in.Project, in.SessionID, err, finishAbout(in))
		s.log.ErrorContext(ctx, "마무리 실패",
			"project", clip(in.Project, 64), "session_id", clip(in.SessionID, 64),
			"item", clip(in.ItemID, 64), "error", err.Error())
		return FinishResult{}, err
	}

	// ★ 트랜잭션이 커밋된 **바로 다음**에 부른다. 이 자리 뒤의 GetItem 이 실패해도
	// handoff 판단은 이미 남았으므로 열린 처방은 닫혀야 한다 — Note(finish.go 아래)와
	// 같은 규율이다: 커밋됐으면 그 뒤 무엇이 실패하든 ack 은 반드시 시도한다.
	s.ackPrescriptions(ctx, in.Project, in.SessionID)

	// ★ 남은 선점을 **커밋 뒤에** 읽는다. 앞에서 읽으면 방금 닫은 항목이 아직 반납
	// 전이라 목록에 들어오고, 그러면 응답이 "아직 쥐고 있다"고 말하는 항목 중 하나가
	// 바로 이 호출이 닫은 것이 된다.
	//
	// **실패해도 finish 를 실패시키지 않는다** — 트랜잭션은 이미 커밋됐고, 표시용
	// 목록 하나 때문에 "판단은 저장됐는데 오류가 났다"는 응답을 내면 세션이 같은
	// finish 를 다시 부른다. 대신 nil 로 두어 렌더가 "못 읽었다"고 정확히 말한다 —
	// 빈 목록으로 접으면 관측한 적 없는 "남은 선점 0건"을 단정하게 된다.
	//
	// derive 에 안 넣는 이유: 이 축의 계약은 **필드 자신이** nil(못 읽음)과 빈 목록(0건)을
	// 가르는 것이다 — derive 로 옮기면 필드가 그 구분을 잃고 소비자가 Failures 목록을
	// 뒤져야 한다. (앞 판 주석은 "FreshnessOf 가 failures>0 을 git 축 Stale 로 접는다"를
	// 이유로 댔는데, 그것은 reads>0 인 Board 이야기다 — 마무리는 git 읽기가 0이라
	// FreshnessOf 가 어차피 db·낡음을 내고, 아래 GetItem 은 실제로 derive 에 고백한다.)
	// ★ **ClaimedItemsLabeled 다.** 이 목록은 화면에 그대로 실려(「아직 N건 쥐고 있다」)
	//   사람이 읽고 다음 행동을 정한다. 다른 프로젝트의 선점이 이름만 나오면 그 항목을
	//   자기 큐에서 찾다가 못 찾는다 — 선점 조회 자체는 원래부터 프로젝트 무관이라
	//   **세어지기는 했다**. 세는 것과 어디 있는지 말하는 것은 다르다.
	if held, herr := s.st.ClaimedItemsLabeled(ctx, in.SessionID); herr != nil {
		s.log.WarnContext(ctx, "마무리 뒤 남은 선점 조회 실패 — 응답은 그 축을 안 낸다",
			"project", clip(in.Project, 64), "session_id", clip(in.SessionID, 64),
			"error", herr.Error())
	} else {
		// ★ 방금 닫은 것을 뺄 때 **두 표기를 다 본다.** 라벨 목록은 다른 프로젝트일 때만
		//   접두가 붙으므로, 이 마무리가 교차 프로젝트였으면(project 인자) 그 항목은
		//   `프로젝트/항목` 으로 온다. id 만 비교하면 방금 닫은 것이 「아직 쥐고 있다」로
		//   화면에 남는다.
		closedLabel := in.Project + "/" + in.ItemID
		rest := make([]string, 0, len(held))
		for _, id := range held {
			if id == in.ItemID || id == closedLabel {
				continue // 방금 닫은 것. FinishItem 이 반납했으면 애초에 안 오지만, 두 번 세지 않는다
			}
			rest = append(rest, id)
		}
		out.StillHeld = &rest
	}

	// 같은 대화의 **다른** 카드가 아직 쥔 선점(이 카드에서 끝낼 수 있는 것)도 커밋 뒤에 읽는다 - StillHeld 는 이 카드 것(fd close · 종료
	// 훅 가드와 같은 단위)이라, 주 트리에서 묶음을 집고 워크트리 카드로 하나를 끝낸 대화에 「남은 선점 없음」을 단정하지 않게 따로 낸다.
	// 못 읽으면 nil(모름)이다.
	if conv, cerr := s.st.ConversationClaims(ctx, in.SessionID, store.OwnerAuthOf(principalOf(ctx))); cerr != nil {
		s.log.WarnContext(ctx, "마무리 뒤 같은 대화의 선점 조회 실패 — 응답은 그 축을 안 낸다",
			"project", clip(in.Project, 64), "session_id", clip(in.SessionID, 64), "error", cerr.Error())
	} else {
		if conv == nil {
			conv = []store.ConversationClaim{}
		}
		out.ConversationHeld = &conv
	}

	// ★ 큐 수지도 **커밋 뒤에** 읽는다 — 방금 만든 후속이 열린 목록에 들어와야
	// "이 마무리 직후의 큐"가 된다. 실패하면 nil 이고, 렌더가 "못 읽었다"를 말한다.
	//
	// ★ added 는 len(out.Followups) 다 — **이은 항목은 안 센다.** 이미 큐에 있던 것이라
	//   순증이 0이기 때문이다. 이 줄을 out.LinkedFollowups 까지 세도록 고치면 "이 마무리가
	//   큐를 늘렸나"가 거짓이 된다.
	out.QueueBalance = s.queueBalance(ctx, in.Project, len(out.Followups), now)

	// ★ 되읽기 실패로 **결과를 버리지 않는다.** 트랜잭션은 위 Tx 블록에서 이미 커밋됐다 —
	// 여기서 오류를 올리면 세션이 같은 finish 를 다시 부르고(위 ClaimedItems 가 무르게
	// 실패하는 이유 그대로다), 판단은 추가 전용이라 두 행이 남고 FinishItem 은 선점이 이미
	// 반납돼 거절된다. id·상태·폐기 사유는 방금 커밋한 트랜잭션의 것이므로 응답이 그대로
	// 말할 수 있고, 못 읽은 것은 항목 **전문**(제목·본문·경로)뿐이다 — 그 사실을 item 축으로
	// 고백한다.
	//
	// ★ derive 에 넣어도 신선도는 안 다친다 — 마무리는 **git reads 를 0으로 유지하므로**
	// FreshnessOf 가 어차피 db·낡음을 낸다(failures 로 git 축이 낡는 것은 reads>0 일 때다.
	// StillHeld 주석의 우려는 Board 쪽 이야기다). 실리는 것은 Failures 목록뿐이고 렌더가
	// 그것을 낸다. (afterCandidate 가 git 을 부를 수 있지만 reads 를 안 올린다 — 이유는
	// 그 함수와 아래 d.result 줄에 있다.)
	d := &derive{}
	if item, ierr := s.st.GetItem(ctx, in.Project, in.ItemID); ierr != nil {
		s.log.WarnContext(ctx, "마무리 뒤 항목 되읽기 실패 — 커밋된 사실로 응답한다",
			"project", clip(in.Project, 64), "session_id", clip(in.SessionID, 64),
			"item", clip(in.ItemID, 64), "error", ierr.Error())
		d.fail("item", ierr)
		out.Item = model.Item{
			Project: in.Project, ID: in.ItemID,
			State: in.Outcome, CloseReason: in.CloseReason,
		}
	} else {
		out.Item = item
	}
	// ★ 후속을 만들었을 때만 선행 후보를 잰다. 후속이 0건이면 git 을 한 번도 안 부른다.
	out.AfterCandidate = s.afterCandidate(ctx, in.Project, in.SessionID, len(out.Followups), d)
	// ★ 낡음 꼬리는 마지막이다 - 앞의 되읽기까지 쓴 뒤 남은 응답 기한 몫만 쓰고, 넘기면 꼬리만 미확인이다(마무리는 이미 커밋됐다).
	out.SubprojectDrift = s.driftTail(ctx, begin, finishSite, in.Project, in.SessionID)

	// ★ 마무리는 **git reads 를 0으로 유지한 채** 신선도를 낸다 — afterCandidate 가 git 을
	// 부를 때도 사유만 옮기고 reads 는 안 올린다. 그 축이 내는 것은 부가 한 줄이고 화면의
	// 주 값(항목·판단·후속·수지)은 전부 DB 라, reads 를 올리면 Freshness 가 Source="git" 으로
	// 승격해 **DB 에서 온 값들이 git 관측인 것처럼 말한다.**
	out.Derived = d.result(now)
	s.log.InfoContext(ctx, "마무리",
		"project", in.Project, "session_id", in.SessionID, "item", in.ItemID,
		"mode", string(in.Outcome), "count", len(out.Followups), "released", len(out.Released))
	return out, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// 판단 · 발번
// ─────────────────────────────────────────────────────────────────────────────

// NoteInput 은 판단 하나를 남기는 인자다.
type NoteInput struct {
	Project    string
	SessionID  string
	Kind       model.JudgmentKind
	Title      string
	Body       string
	ItemID     string // 있으면 항목에 링크한다
	Supersedes string // 정정은 새 행 + supersedes. **덮어쓰기는 없다**
	Links      []model.JudgmentLink

	// ItemProject 는 ItemID 가 **어느 프로젝트의** 것인지를 손으로 못박는 자리다.
	//
	// ★ 평소에는 비워 둔다 — 서버가 자기 프로젝트를 먼저 보고, 없으면 그 id 를 가진
	// 프로젝트를 찾아 **정확히 하나일 때만** 그리로 건다. 이 인자가 필요한 경우는
	// 그 id 가 여러 프로젝트에 있어 서버가 고를 근거가 없을 때뿐이고, 그때는 거절이
	// 이 인자를 가리킨다. 접두 없는 동명 id 가 이 원장에 실제로 여럿 있다.
	ItemProject string

	// Idem 은 REST 의 멱등 몫이다 - 판단과 같은 Tx 에 그 키의 기록을 남긴다(sealCommitted). 비면 안 남긴다.
	Idem TxIdem
}

// NoteResult 는 저장 확인과 이 노트를 받을 세션이다.
type NoteResult struct {
	Judgment   model.Judgment `json:"judgment"`
	Recipients []string       `json:"recipients"` // 지금 살아 있는 다른 세션들

	// CrossProject 는 이 판단이 **남의 프로젝트** 항목에 걸렸을 때 그 프로젝트다.
	// 자기 프로젝트에 걸렸으면 빈 값이다.
	//
	// ★ 화면이 이것을 말해야 한다. 좌표를 안 말한 채 성공만 내는 것이 이 항목이
	// 겨냥한 병이고, 같은 병의 선례가 add 에 있다(RenderAdd 주석: 항목 10건이 남의
	// 프로젝트에 등록됐고 그중 하나는 id 가 영구히 죽었다).
	CrossProject string `json:"cross_project,omitempty"`

	// Derived 는 수신자 파생의 신선도다. **Recipients 가 비었을 때 이것이 뜻을 가른다** —
	// recipients 축 실패가 있으면 "못 읽었다"이고, 없으면 정말 받을 세션이 없는 것이다.
	// 슬라이스 하나로 접으면 그 둘이 같은 화면이 된다(0과 못 잼을 가르는 이 저장소의 규율).
	Derived
}

// ValidateNoteKind 는 판단 종류가 열거에 있는지 본다. 순수 함수다.
func ValidateNoteKind(k model.JudgmentKind) error {
	switch k {
	case model.JudgmentHandoff, model.JudgmentDecision, model.JudgmentBlocked,
		model.JudgmentAsk, model.JudgmentNow, model.JudgmentRejected,
		model.JudgmentNotDone, model.JudgmentVerified, model.JudgmentDraft:
		return nil
	case "":
		return fmt.Errorf("판단 종류가 비었다 — handoff|decision|blocked|ask|now|rejected|not-done|verified|draft 중 하나여야 한다")
	default:
		return fmt.Errorf("판단 종류 %q 가 열거에 없다 — "+
			"handoff|decision|blocked|ask|now|rejected|not-done|verified|draft 중 하나여야 한다",
			clip(string(k), 32))
	}
}

// Recipients 는 이 노트를 받을 세션들이다. 순수 함수다.
//
// 자기 자신은 뺀다 — 자기가 쓴 것을 자기가 받는다고 세면 그 숫자가 항상 1 이상이 되어
// "아무도 안 보고 있다"는 사실이 화면에서 사라진다.
func Recipients(cards []SessionCard, self string) []string {
	var out []string
	for _, c := range cards {
		if c.View.Session.ID == self {
			continue
		}
		out = append(out, c.View.Session.ID)
	}
	return out
}

// Note 는 판단 하나를 남긴다. **추가 전용이다** — 정정은 새 행 + Supersedes 다.
// resolveItemProject 는 note 의 item_id 가 **어느 프로젝트의** 것인지를 정한다.
//
// 반환은 (링크에 실을 프로젝트, 교차 프로젝트, 오류)다. 첫째가 빈 값이면 자기 프로젝트이고
// 링크는 지금까지와 똑같은 모양(target_project NULL)으로 들어간다 — 옛 링크 4240건이
// 그 모양이라 그 대칭을 깨면 안 된다.
//
// ★ **여기서 거절하는 것이 이 항목의 처방이다.** 앞 판은 검증 없이 붙였고, 읽는 쪽은
// 프로젝트로 자르므로 그 판단은 어디서도 안 읽혔다. 성공 응답까지 받은 채로. 판단은
// 추가 전용이라 되돌릴 수 없어 **복구 경로가 0인 조용한 실패**였다.
//
// ★ 거절은 두 갈래뿐이다 — "어디에도 없다"(오타)와 "여럿에 있다"(모호). "남의 것 하나"는
// 거절하지 않는다. 그것은 실제 요구이고, 원장 전수 실측(2026-08-19)에서 죽은 링크 10건이
// 전부 그 모양이었다(실재처가 정확히 1곳). 그 10건을 막는 처방은 병보다 나쁘다.
func (s *Service) resolveItemProject(ctx context.Context, project, itemID, explicit string) (target, cross string, err error) {
	refuse := func(reason, guidance string) (string, string, error) {
		return "", "", &RefusedError{What: "note", Reason: reason, Guidance: guidance}
	}

	// ① 손으로 못박았으면 그것만 본다 — 실재는 확인한다. 명시가 오타를 통과시키면
	//    이 인자가 검증을 **우회하는 문**이 된다.
	if explicit != "" {
		if _, e := s.st.GetItem(ctx, explicit, itemID); e != nil {
			if errors.Is(e, store.ErrNotFound) {
				return refuse(
					fmt.Sprintf("프로젝트 %s 에 항목 %s 가 없다", clip(explicit, 64), clip(itemID, 64)),
					"item_project 를 지운 채 다시 불러라 — 서버가 그 id 를 가진 프로젝트를 찾는다.")
			}
			return "", "", e
		}
		if explicit == project {
			return "", "", nil
		}
		return explicit, explicit, nil
	}

	// ② 내 프로젝트에 있으면 그것이다. 가장 흔한 길이라 먼저 본다.
	if _, e := s.st.GetItem(ctx, project, itemID); e == nil {
		return "", "", nil
	} else if !errors.Is(e, store.ErrNotFound) {
		return "", "", e
	}

	// ③ 내게 없다 — 그 id 를 가진 프로젝트를 찾는다.
	projects, e := s.st.ItemProjects(ctx, itemID)
	if e != nil {
		return "", "", e
	}
	switch len(projects) {
	case 0:
		return refuse(
			fmt.Sprintf("항목 %s 가 어느 프로젝트에도 없다", clip(itemID, 64)),
			"id 를 확인해라. 이대로 저장하면 그 판단은 어느 항목에서도 안 읽히고, "+
				"판단은 추가 전용이라 지울 수도 없다. 항목 없이 남길 판단이면 item_id 를 빼라 — 그것은 정식 경로다.")
	case 1:
		return projects[0], projects[0], nil
	default:
		return refuse(
			fmt.Sprintf("항목 %s 가 프로젝트 %d곳에 있다(%s) — 서버가 고를 근거가 없다",
				clip(itemID, 64), len(projects), strings.Join(projects, "·")),
			"item_project 로 어느 것인지 못박아라. 항목 id 는 프로젝트마다 독립이라 동명이인이 생긴다.")
	}
}

func (s *Service) Note(ctx context.Context, in NoteInput) (NoteResult, error) {
	if err := s.actOnSession(ctx, in.SessionID, "note"); err != nil {
		return NoteResult{}, err
	}
	if err := ValidateNoteKind(in.Kind); err != nil {
		return NoteResult{}, &RefusedError{What: "note", Reason: err.Error()}
	}
	if strings.TrimSpace(in.Body) == "" {
		return NoteResult{}, &RefusedError{What: "note",
			Reason:   "판단 본문이 비었다",
			Guidance: "무엇을 왜 그렇게 했는지가 이 표의 존재 이유다 — 한 줄이라도 남겨라."}
	}
	now := s.now()

	links := in.Links
	var crossProject string
	if strings.TrimSpace(in.ItemID) != "" {
		// ★ **tx 진입 전에** 판정한다. 거절이 tx 안에서 나면 함께 있던 판단이 롤백되고,
		//   판단은 원리적으로 파생 불가한 자산이다(ValidateLink 가 순수 함수로 나와 있는
		//   것과 같은 이유 — store/judgment.go 의 그 ★ 참고).
		target, cross, rerr := s.resolveItemProject(ctx, in.Project, in.ItemID, in.ItemProject)
		if rerr != nil {
			s.logFail(ctx, "judgment.note", in.Project, in.SessionID, rerr,
				failAbout{Item: in.ItemID, Mode: string(in.Kind)})
			return NoteResult{}, rerr
		}
		crossProject = cross
		links = append(links, model.JudgmentLink{
			TargetKind: "item", TargetID: in.ItemID, TargetProject: target,
		})
	}
	if strings.TrimSpace(in.SessionID) != "" {
		links = append(links, model.JudgmentLink{TargetKind: "session", TargetID: in.SessionID})
	}

	draft := model.Judgment{
		Project: in.Project, SessionID: in.SessionID, At: now,
		Kind: in.Kind, Title: in.Title, Body: in.Body,
		Supersedes: in.Supersedes, Links: links,
	}
	var j model.Judgment
	err := s.st.Tx(ctx, func(t *store.Tx) error {
		// 인가 시각은 쓰기 잠금을 얻은 뒤에 잰다(새 길 HumanAct 와 같다) - 노트의 때(now)는 잠금 밖에서 잰 값이라, 그것으로 재면 잠금을
		// 기다리는 사이 끝난 화면 세션이 노트를 남긴다.
		if err := authorizeTurnNote(t, principalOf(ctx), s.now(), draft); err != nil {
			return err
		}
		if err := refuseSpentTurnNote(t, draft); err != nil {
			return err
		}
		var err error
		j, _, err = s.addNoteTx(t, principalOf(ctx).AccountID, in.ItemID, draft)
		if err != nil {
			return err
		}
		// 멱등 기록을 판단과 한 Tx 에 남긴다(sealCommitted) - 받을 세션은 커밋 뒤에 재므로 이 기록에서는 「못 쟀다」다.
		if err := sealCommitted(t, in.Idem, http.StatusCreated,
			NoteResult{Judgment: j, CrossProject: crossProject, Derived: sealedDerived(now, "recipients")}); err != nil {
			return err
		}
		// 여기 있던 Beat(SignalMCP) 는 지웠다 — 판단 저장은 도구 호출이 아니다.
		// 원장 전 기간 실측(fd-note-beat-masquerades-as-mcp): note 647건 중 이 비트가
		// 유일한 생존 신호였던 세션은 0건이다(MCP 경로는 callTool 이 따로 찍고, 훅
		// 경로는 방금 prompt/tool 비트를 찍었다). 잃는 것은 REST·CLI 로 세션 id 를
		// 달고 직접 note 하는 드문 경로의 하트비트뿐 — 실현 실측 0건.
		return nil
	})
	if err != nil {
		s.logFail(ctx, "judgment.note", in.Project, in.SessionID, err,
			failAbout{Item: in.ItemID, Mode: string(in.Kind)})
		s.log.ErrorContext(ctx, "판단 저장 실패",
			"project", clip(in.Project, 64), "session_id", clip(in.SessionID, 64),
			"mode", string(in.Kind), "error", err.Error())
		return NoteResult{}, err
	}

	// 처방을 받고 판단을 남겼다 — 열린 처방을 닫는다. 실패해도 판단은 이미 저장됐다.
	//
	// ★ **수신자 파생보다 먼저 부른다.** 지금 수신자 파생은 실패해도 조기 반환하지
	// 않지만(아래 — 고백하고 계속 간다), 이 순서는 그 사실에 기대지 않는다:
	// 커밋 여부만이 ack 을 가르는 조건이어야 하고, 그 뒤의 다른 축 실패는 아니다.
	// 파생 실패가 다시 조기 반환으로 바뀌는 날에도 ack 은 이미 지나갔어야 한다.
	s.ackPrescriptions(ctx, in.Project, in.SessionID)

	// 받을 세션은 조정 정보다 — 못 읽어도 판단 저장 확인은 낸다.
	//
	// ★ **여기서 오류를 올리면 안 된다.** 판단은 위 트랜잭션에서 이미 커밋됐고 판단 표는
	// 추가 전용이다("덮어쓰기는 없다"). 오류 응답을 받은 세션이 재시도하면 같은 판단이
	// 두 행 남는다 — 파생 불가한 유일한 자산에 유령 중복이 쌓인다. 앞 판은 GetProject
	// 실패는 무르게 넘기면서 sessionCards 실패는 500 이었다 — 한 함수 안에 정반대의
	// 실패 정책 둘(pick.go 의 notesOrNote 가 없앤 그 모양). 지금은 둘 다 같은 축으로
	// 고백한다.
	//
	// ★ 침묵으로도 안 접는다. recipients=nil 만 두면 화면이 "받을 세션이 없다"고 말한다 —
	// 0(없다)과 못 잼이 같아진다. recipients 축의 파생 실패가 그 둘을 가른다.
	d := &derive{}
	var recipients []string
	if proj, perr := s.st.GetProject(ctx, in.Project); perr != nil {
		s.log.WarnContext(ctx, "판단 저장 뒤 수신자 파생 실패 — 저장 확인은 그대로 낸다",
			"project", clip(in.Project, 64), "session_id", clip(in.SessionID, 64),
			"error", perr.Error())
		d.fail("recipients", perr)
	} else if cards, cerr := s.sessionCards(ctx, proj, s.cut(now, 0), in.SessionID, d); cerr != nil {
		s.log.WarnContext(ctx, "판단 저장 뒤 수신자 파생 실패 — 저장 확인은 그대로 낸다",
			"project", clip(in.Project, 64), "session_id", clip(in.SessionID, 64),
			"error", cerr.Error())
		d.fail("recipients", cerr)
	} else {
		recipients = Recipients(cards, in.SessionID)
	}
	s.log.InfoContext(ctx, "판단 저장",
		"project", in.Project, "session_id", in.SessionID, "mode", string(in.Kind),
		"count", len(recipients), "bytes", len(in.Body))

	return NoteResult{
		Judgment: j, Recipients: recipients,
		CrossProject: crossProject, Derived: d.result(now),
	}, nil
}

// addNoteTx 는 판단 하나를 이 Tx 에 남긴다: 계측 이벤트 judgment.note(종류 · 바이트 수 · 걸린 항목 itemID)와 판단 행, 그리고 사람
// 차례를 끝내는 꼴(board.TurnAct - 고르기 · 했어)이면 걸린 항목마다 사람 동작 기록(store.RecordHumanAct), 사람 노트(board.HumanNoteAct -
// 고르기 · 했어 · 옮기기 · 댓글)면 걸린 카드마다 알림 하나(store.Tx.Notify - actor 는 동작한 계정). Note(옛 길 /judgments)와 사람
// 동작(HumanAct, 새 길 /act)이 같은 길로 쓴다 - 판단을 쓰는 자리가 둘이면 이벤트 꼴이 갈리고, 한 길만 기록 · 알림을 남기면 다른 길로 쓴
// 고르기가 그 차례를 닫거나 받는 사람을 깨우지 못한다. 알림은 링크한 첫 카드의 것을 돌려준다(새 길은 카드 하나다).
func (s *Service) addNoteTx(t *store.Tx, actor, itemID string, j model.Judgment) (model.Judgment, *store.NotifyRecord, error) {
	return s.addNoteTxAs(t, actor, itemID, j, store.HumanActMeta{}, false)
}

// addNoteTxAs 는 addNoteTx 에 사람 동작 기록의 출처(meta - 채팅 답의 쓴 대화 · 순번 등)와 알림 끄기(silent - 물은 대화 자신의 채팅 답)를
// 싣는다. 사람 동작(service 의 HumanAct)만 meta · silent 를 싣는다.
func (s *Service) addNoteTxAs(t *store.Tx, actor, itemID string, j model.Judgment, meta store.HumanActMeta,
	silent bool) (model.Judgment, *store.NotifyRecord, error) {
	t.LogEvent("judgment.note", j.Project, j.SessionID, map[string]any{
		"mode": string(j.Kind), "bytes": len(j.Body), "item": clip(itemID, 64),
	})
	saved, err := t.AddJudgment(j)
	if err != nil {
		return saved, nil, err
	}
	cards := noteCards(saved)
	if act := board.TurnAct(saved); act != "" {
		for _, c := range cards {
			actID, err := t.RecordHumanActAs(c.Project, c.Item, saved.ID, act, meta)
			if err != nil {
				return saved, nil, err
			}
			if err := enqueueChoiceDelivery(t, c, actID, saved, act, meta); err != nil {
				return saved, nil, err
			}
		}
	}
	act := board.HumanNoteAct(saved)
	if act == "" || silent {
		return saved, nil, nil
	}
	if s.notifyGap != nil {
		if err := s.notifyGap(); err != nil {
			return saved, nil, err
		}
	}
	var first *store.NotifyRecord
	for i, c := range cards {
		rec, err := t.Notify(store.NotifyWrite{Project: c.Project, ItemID: c.Item, Kind: humanActNotifyKind(act), Actor: actor,
			JudgmentID: saved.ID, At: saved.At})
		if err != nil {
			return saved, nil, err
		}
		if i == 0 {
			first = rec
		}
	}
	return saved, first, nil
}

// enqueueChoiceDelivery 는 고르기 기록 하나의 보드 답 전달 줄을 같은 Tx 에 쓴다(store.EnqueueAnswerDelivery - 그 차례의 물은 대화가 있고 답을
// 쓴 대화가 그 대화가 아닐 때만). 고르기가 남는 길(보드 /act · 옛 /judgments 노트 · 채팅 답)이 모두 이 한 자리(addNoteTxAs)를 지난다 - 한
// 길만 걸면 다른 길의 답이 물은 대화에 안 닿는다. 했어는 답이 아니라 전달하지 않는다.
func enqueueChoiceDelivery(t *store.Tx, c model.ItemRef, actID int64, note model.Judgment, act string, meta store.HumanActMeta) error {
	if act != board.ActChoose {
		return nil
	}
	w := store.DeliveryWrite{Project: c.Project, Item: c.Item, ActEvent: actID, Judgment: note.ID,
		Choice: board.ChosenOf(model.HumanTurn{Acted: board.ActChoose, Note: &note}), At: note.At}
	if model.HumanActVia(meta.Via) == model.HumanActViaChat {
		w.WriterMachine, w.WriterCC = meta.Machine, meta.CC
	}
	_, err := t.EnqueueAnswerDelivery(w)
	return err
}

// noteCards 는 노트가 건 카드들이다(링크 순, 같은 카드는 한 번 - 프로젝트가 비면 판단의 프로젝트).
func noteCards(j model.Judgment) []model.ItemRef {
	var out []model.ItemRef
	for _, l := range j.Links {
		if l.TargetKind != "item" {
			continue
		}
		ref := model.ItemRef{Project: cmp.Or(l.TargetProject, j.Project), Item: l.TargetID}
		if !slices.Contains(out, ref) {
			out = append(out, ref)
		}
	}
	return out
}

// authorizeTurnNote 는 옛 길(Note - /judgments)로 남기는 사람 차례 꼴 노트(board.TurnAct - 고르기 · 했어)의 인가다. 새 길(HumanAct)과
// 같은 판정(CanHumanAct - 쓰기 Tx 안에서 다시 읽은 지금 주체 · 걸린 카드의 지금 담당자)을 걸린 항목마다 잰다. 이 판정이 없으면 회원이
// 제목을 손으로 지은 노트로 남이 맡은 카드의 보기를 고르고 그 차례를 닫는다. 전환 단계 주체(공용 토큰 · 무인증)와 서버 안 호출은
// CanHumanAct 가 통과시킨다(옛 동작). 그 꼴이 아닌 노트는 아무것도 안 읽는다. 걸린 항목이 원장에 없으면 담당자가 없는 카드로 잰다
// (닫히는 쪽 - 소유자 · 관리자만).
func authorizeTurnNote(t *store.Tx, p auth.Principal, at time.Time, j model.Judgment) error {
	act := board.TurnAct(j)
	if act == "" {
		return nil
	}
	now, err := t.RequireActor(store.Actor{Principal: p}, at)
	if err != nil {
		return err
	}
	owner, err := t.OwnerAccount()
	if err != nil {
		return err
	}
	for _, l := range j.Links {
		if l.TargetKind != "item" {
			continue
		}
		assignee := ""
		switch it, err := t.GetItem(cmp.Or(l.TargetProject, j.Project), l.TargetID); {
		case err == nil:
			assignee = it.Assignee
		case !errors.Is(err, store.ErrNotFound):
			return err
		}
		if err := authorizeHumanAct(now, owner, assignee, act); err != nil {
			return err
		}
	}
	return nil
}

// refuseSpentTurnNote 는 옛 길(Note - /judgments)의 사람 차례 꼴 노트(board.TurnAct - 고르기 · 했어)가 이미 끝난 차례를 덮지 않게 한다: 걸린
// 카드 가운데 지금 차례에 고르기 · 했어가 이미 남았거나(model.HumanTurn.Acted) 닫힌 카드가 있으면 409 다(쓰기 0). 새 길(/act)은 이 자리를
// judgeAnswer · judgeHumanAct 가 잰다(엇갈림 기록 · 정정 · 닫힘) - 옛 길은 화면이 본 표지도 출처도 없어 그 갈래를 못 가르므로, 아직 안 끝난 열린
// 차례에만 적는다. 걸린 항목이 원장에 없으면 건너뛴다(인가가 이미 그 꼴을 잰다). 인가(authorizeTurnNote) 뒤에 불러 남의 카드 상태를 403 앞에서
// 알려 주지 않는다.
func refuseSpentTurnNote(t *store.Tx, j model.Judgment) error {
	act := board.TurnAct(j)
	if act == "" {
		return nil
	}
	for _, ref := range noteCards(j) {
		it, err := t.GetItem(ref.Project, ref.Item)
		switch {
		case errors.Is(err, store.ErrNotFound):
			continue
		case err != nil:
			return err
		}
		if it.State.Closed() {
			return &HumanActConflictError{Code: CodeItemClosed, Reason: fmt.Sprintf("항목 %s 는 이미 %s 다 - 닫힌 카드의 차례는 안 바꾼다",
				clip(ref.Item, 64), it.State), Guidance: "남길 것이 있으면 댓글을 달아라."}
		}
		turn, err := t.HumanTurn(ref.Project, ref.Item)
		if err != nil {
			return err
		}
		switch turn.Acted {
		case "":
		case board.ActChoose:
			return &HumanActConflictError{Code: CodeAlreadyChosen, Reason: fmt.Sprintf("항목 %s 의 이 차례에 이미 고른 보기가 있다", clip(ref.Item, 64)),
				Guidance: "바꾸려면 보드 · /act 의 정정(correct)을 쓴다."}
		default:
			return &HumanActConflictError{Code: CodeTurnChanged, Reason: fmt.Sprintf("항목 %s 의 이 차례는 이미 「했어」로 끝났다", clip(ref.Item, 64)),
				Guidance: "조정자가 다시 물은 뒤 답하라."}
		}
	}
	return nil
}

// refuseDroppingAnsweredAsk 는 답이 있는 물음 카드의 폐기를 잠금 안에서 거절한다(409 already_chosen - 쓰기 · 이벤트 0): 채팅 · 도구가 연
// 묻기 카드(board.ClosesOnChatAnswer)의 지금 차례에 고른 답이 있거나, 아직 고르지 않은 지금 차례에 채팅 답 후보(item.answer_candidate -
// CurrentCandidate, 확인 줄을 기다리는 답)가 있으면 dropped 로 닫지 않는다. 고른 답은 받을 대화에 전달 중이고, 후보는 사람이 확인 줄에 「예」로
// 굳힐 답이다 - 같은 질문을 다시 물어 앞 카드를 대체하는 닫기(cmd/fd 의 supersedeAsks)가 그 사이 사람이 보드에서 고른 카드나 채팅 답이
// 후보로 닿은 카드를 「폐기」로 덮지 않게. 물은 차례 조건(expect_turn)은 고르기 · 후보로 바뀌지 않아 이 경합을 못 가른다. 후보는 지금 차례
// (사람 차례 진입 id - 정정 · 다시 묻기로 바뀐다)의 것만 센다 - 지난 차례의 후보는 승격도 못 하는 낡은 기록이다. 작업 카드 · done 마무리는
// 그대로다. 이 거절은 세션의 finish 만이다 - 사람의 보드 [폐기](DropItem)는 사람 판단이라 지나고, 닫기(store.CloseItem 의 dropped)가 그
// 카드의 열린 전달 줄을 같은 Tx 로 덮는다. 순수하지 않다(잠금 안 읽기).
func refuseDroppingAnsweredAsk(t *store.Tx, in FinishInput) error {
	if in.Outcome != model.ItemDropped {
		return nil
	}
	// 차례를 먼저 본다 - 고른 답도 후보도 없는 흔한 폐기는 카드 행(선행 표 포함)을 더 읽지 않는다. 후보 읽기는 항목 키 색인 한 행이다.
	turn, err := t.HumanTurn(in.Project, in.ItemID)
	if err != nil {
		return err
	}
	why, next := "", "답은 받을 대화에 전달되고 받으면 닫힌다."
	switch turn.Acted {
	case board.ActChoose:
		why = "이미 고른 답이 있다"
	case "":
		cand, err := t.CurrentCandidate(in.Project, in.ItemID, turn.Turn)
		if err != nil {
			return err
		}
		if cand != "" {
			why, next = "확인을 기다리는 채팅 답 후보가 있다", "사람이 확인 줄에 답하면 굳거나 낡는다."
		}
	}
	if why == "" {
		return nil
	}
	it, err := t.GetItem(in.Project, in.ItemID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil // 없는 항목은 종료 술어가 낸다
	case err != nil:
		return err
	case !board.ClosesOnChatAnswer(it.Labels):
		return nil
	}
	return &HumanActConflictError{Code: CodeAlreadyChosen, Reason: fmt.Sprintf("항목 %s 의 이 차례에 %s - 폐기로 닫지 않는다",
		clip(in.ItemID, 64), why), Guidance: next + " 지금 닫아야 하면 done 으로 마무리하라."}
}

// Alloc 은 논리 카운터의 다음 번호를 발급한다.
//
// ★ 락이 원리적으로 못 지키는 자리다 — 파일 접근을 직렬화해도
// 두 세션이 각자 "지금 값"을 읽고 각자 +1 하면 둘 다 같은 번호를 쓴다.
// 그래서 이 계층은 값을 읽어 더하지 않고 store 의 원자 발번을 그대로 부른다.
func (s *Service) Alloc(ctx context.Context, project, counter string) (int64, error) {
	res, err := s.AllocSealed(ctx, project, counter, TxIdem{})
	return res.Value, err
}

// AllocResult 는 발번 한 번의 응답이다(REST POST /api/v1/counters/{name}/next 의 본문).
type AllocResult struct {
	Project string `json:"project"`
	Counter string `json:"counter"`
	Value   int64  `json:"value"`
}

// AllocSealed 는 Alloc 에 REST 의 멱등 몫(idem)을 싣는다 - 번호와 같은 Tx 에 그 키의 기록(이 응답)을 남긴다(sealCommitted). 번호는
// 되돌릴 수 없어, 커밋 뒤의 미들웨어 기록만으로는 그 사이 재기동이 낀 같은 키의 재시도가 번호를 하나 더 태운다.
func (s *Service) AllocSealed(ctx context.Context, project, counter string, idem TxIdem) (AllocResult, error) {
	if strings.TrimSpace(project) == "" {
		return AllocResult{}, &RefusedError{What: "alloc", Reason: "project 가 비었다"}
	}
	if strings.TrimSpace(counter) == "" {
		return AllocResult{}, &RefusedError{What: "alloc", Reason: "카운터 이름이 비었다"}
	}
	res := AllocResult{Project: project, Counter: counter}
	err := s.st.Tx(ctx, func(t *store.Tx) error {
		n, err := t.NextCounter(project, counter)
		if err != nil {
			return err
		}
		res.Value = n
		t.LogEvent("counter.alloc", project, "", map[string]any{"mode": clip(counter, 64), "count": n})
		return sealCommitted(t, idem, http.StatusOK, res)
	})
	if err != nil {
		s.log.ErrorContext(ctx, "발번 실패",
			"project", clip(project, 64), "mode", clip(counter, 64), "error", err.Error())
		return AllocResult{}, err
	}
	s.log.InfoContext(ctx, "발번", "project", project, "mode", clip(counter, 64), "count", res.Value)
	return res, nil
}

// orphanedFollowup 은 선행 후속을 잃어 함께 건너뛴 후속이다. After 는 잃은 선행의 좌표(프로젝트/id)다.
type orphanedFollowup struct {
	Item  model.Item
	After string
}

// dropFollowupsAfter 는 items 가운데 선행(after)이 gone(프로젝트, id)을 가리키는 것을 빼고, 뺀 것도 gone 에 더해 사슬로 뺀다. 순수
// 함수다(gone 은 고치지 않는다). 선행의 프로젝트가 비면 그 후속과 같은 프로젝트다(model.After). 남은 것은 받은 순서 그대로다.
func dropFollowupsAfter(items []model.Item, gone map[[2]string]bool) (kept []model.Item, dropped []orphanedFollowup) {
	g := make(map[[2]string]bool, len(gone))
	for k := range gone {
		g[k] = true
	}
	lost := func(it model.Item) (string, bool) {
		for _, a := range it.After {
			if a.Item == "" {
				continue
			}
			p := a.Project
			if p == "" {
				p = it.Project
			}
			if g[[2]string{p, a.Item}] {
				return p + "/" + a.Item, true
			}
		}
		return "", false
	}
	kept = items
	for {
		var next []model.Item
		n := len(dropped)
		for _, it := range kept {
			if at, ok := lost(it); ok {
				dropped = append(dropped, orphanedFollowup{Item: it, After: at})
				g[[2]string{it.Project, it.ID}] = true
				continue
			}
			next = append(next, it)
		}
		kept = next
		if len(dropped) == n {
			return kept, dropped
		}
	}
}

// finishHeritable 은 마무리하는 항목을 띄운 대화(후속이 물려받는다 - store.HeritableOf)를 처음 부를 때 한 번만 같은 Tx 에서 읽는 함수를 낸다.
// 항목 없는 마무리는 읽지 않고 빈 값이다.
func finishHeritable(t *store.Tx, in FinishInput) func() (judge.Dispatch, error) {
	var (
		done bool
		d    judge.Dispatch
		err  error
	)
	return func() (judge.Dispatch, error) {
		if !done && strings.TrimSpace(in.ItemID) != "" {
			d, err = t.HeritableOf(in.Project, in.ItemID)
		}
		done = true
		return d, err
	}
}
