package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 후속 관문 — `finish` 가 후속을 바닥에 떨어뜨리는 것을 한 번은 붙잡는다.
//
// ★ 이 파일이 finish.go 와 따로 있는 이유는 **import 하나** 때문이다. 여기는
// encoding/json 이 필요한데(이벤트 payload), finish.go 의 import 블록은 지금
// fd-landing-order-queue 가 미랜딩으로 쥐고 있다. 한 줄 때문에 남의 훅과 부딪히느니
// 파일을 가른다 — finish.go 에는 호출 세 줄만 남는다.

// followupsMissingEvent 는 이 관문이 **한 번 발화했다**는 사실이다.
//
// 이 이벤트가 관문을 "벽"이 아니라 "관문"으로 만든다 — 아래 judgeMissingFollowups 를 보라.
const followupsMissingEvent = "item.finish_followups_missing"

// followupCreatedEvent 는 **이 마무리가 후속 항목을 만들었다**는 사실이다.
//
// ★ item.add 와 **다른 kind 로 두는 것이 판정이다.** 소비자 둘의 요구가 정반대다 —
// 자격(classifyFollowups)은 이 항목을 봐야 하고, 관문(judgeMissingFollowups)의 "바닥에
// 떨어뜨린 것"에는 들지 않아야 한다(이미 판단에 매달렸으므로 떨어진 것이 아니다).
// 한 kind 로 접으면 그 둘을 가를 축이 원장에서 사라진다.
const followupCreatedEvent = "item.followup_created"

// FollowupsGuidance 는 후속을 안 실은 세션에게 그 자리에서 내는 문구다.
//
// HandoffGuidance 와 같은 자리에서 같은 이유로 나간다: 규율 산문을 도구 설명이나
// 스킬에 넣지 않고 **필요할 때 그 자리에서** 응답에 싣는다(설계 §6, 컨텍스트 예산).
const FollowupsGuidance = `후속은 followups 로 **같은 호출에** 넣어라 — 그래야 판단과 후속이 판단 링크로 이어지고,
다음 세션의 pick 이 그 항목과 함께 "왜 이것이 생겼나"를 낸다.

★ 위에 이름이 나온 항목들은 **이미 만들어져 있으니 followups 에 id 만 넣어라** — 새로 만들지
않고 이 판단에 잇는다. 제목·본문은 다시 안 적는다(그 항목의 것을 안 덮는다).
이을 수 있는 것은 **이 선점 뒤에 이 세션이 만든, 아직 열린 항목**뿐이다(add 로 만든 것과
앞선 finish 의 followups 로 만든 것 둘 다다) —
그 밖의 id 를 실으면 거절한다(오타로 남의 항목이 이 판단에 붙는 것을 막는 유일한 자리다).
이번 작업의 후속이 아닌 항목은 그대로 두고, 판단만 걸려면 note(kind='handoff', item_id=…) 를 쓴다.

이 관문은 **한 번만** 막는다. 그 항목들이 이 작업의 후속이 아니라면 그대로 다시 불러라.`

// TriageGuidance 는 후속 규율의 **유일한 거르는 기준**이다.
//
// 실측(2026-08-07 조사): 이 규율에는 항목화를 미는 문장 10곳 + 강제 기구 2개가 있는데
// 거르는 기준이 0곳이었다 — 세션이 규율에 순응할수록 R>1 이 나오는 미시 기전이다.
// 기준을 "선언 경로 안인가"로 잡지 않는다: 백테스트(버스트 후속 13건, 눈가림)에서 세션들은
// 경로 밖도 즉석에서 소화했고, do-now 를 맞힌 예측자는 경로 소속이 아니라 **본문 완성도**였다.
// 이것은 관문이 아니라 기준이다 — 거르는 판단은 세션이 한다(finish_balance.go 의 원칙 그대로).
//
// ★ **"물으면 정해지는 것" 부류를 더했다(2026-08-21).** "전제 미확정"의 상당 부분이 조사가
// 필요한 것이 아니라 **한 번 물으면 끝나는 것**이었다. 실측(창 2026-08-11~08-20): 결정 지시형
// 강신호 155건 중 손검증 14건(+경계 2)이 그 부류이고, 그 14건은 열림 64% · 나이 중앙 6.3일
// (전체 3.0일의 2.1배)로 굶는다. 반대로 **답이 온 5건은 전부 1시간 안에 코드 0줄로 닫혔다.**
//
// ★ **도구 이름을 안 박는다.** fd 에는 세션→사람 채널이 없다 — note(kind='ask') 는 FilterNotes 가
// self 를 빼서 정의상 다른 세션에게 가고(기존 1,439건의 수신자 표기가 전부 세션이다), 훅의
// additionalContext·decision:block 은 둘 다 모델이 읽는다(후자의 실측은 "사람 개입 없이 턴을
// 되살렸다"였다). 그리고 fd 는 세션의 대화형 여부를 모른다 — 근사인 signal 'prompt' 는 표시
// 전용이고 처방 수신 세션 252건 중 16건(6.3%)이 그 신호가 0이다. 그래서 **행위로만** 말하고
// 못 묻는 갈래의 행동도 함께 적는다 — 한쪽에서만 참인 문구는 나머지 세션에게 없는 통로를
// 가리키고, 그것은 이 레포가 결함으로 분류하는 부류다(mcpsrv/render.go 의 RenderLand 주석).
const TriageGuidance = `싣기 전에 하나만 걸러라 — **본문이 곧 패치인 항목은 후속이 아니라 지금 할 일이다.**
고칠 문장·해법이 본문에 이미 완성돼 있으면 등록하지 말고 지금 하고, finish 를 그만큼 미뤄라.
선언 경로 밖이면 note(kind='decision') 로 범위가 왜 늘었는지 남기면 된다.
후속은 "이 세션이 지금 못 하는 이유"가 있는 것만이다 — 별도 검증 축 · 미래 기한 · 전제 미확정.
**물으면 정해지는 것도 후속이 아니다** — 지금 물어서 그 자리에서 정하고, 못 물으면 무엇을 못 물었는지 본문에 적어라.
(기존 항목을 **잇는** 것은 거를 것이 없다 — 큐를 안 늘린다.)`

// judgeMissingFollowups 는 후속을 바닥에 떨어뜨리는 finish 를 **한 번** 막는다.
//
// ★★ **한 번만 막는 것이 이 설계의 전부다.**
//
// 영영 막으면 관문이 아니라 벽이다 — 세션이 작업 중에 딴 축을 발견해 항목을 올리는 것은
// 정상이고, 그것이 이번 작업의 후속이 **아닐** 수 있다. 그때 finish 가 안 되면 세션은
// 항목을 지우거나 거짓 후속을 만들어 빠져나간다. 둘 다 원장을 더럽힌다.
//
// 반대로 안 막으면 지금과 같다. 지금도 응답 꼬리에 "후속 0건" 이 나가는데, 그 줄은
// **성공 응답에 섞여** 나가서 안 읽힌다. 이 항목 자체가 그 실패의 산물이다 —
// 그 줄을 보고도 넘어간 세션이 이 관문을 만들고 있다.
//
// 그래서 한 번은 멈춰 세워 목록을 보게 하고, 두 번째는 통과시킨다. 사람이 "아니다"라고
// 판단할 자유를 남기되, 그 판단을 **의식적으로** 하게 만든다.
//
// 관측을 못 하면 막지 않는다(fail-open). 선점 시각을 못 읽거나 이벤트 조회가 실패하면
// 그냥 통과다 — 계측 하나가 실패했다고 마무리를 잃는 것이 훨씬 나쁘고, 그 판정은
// 이 파일이 아니라 원장이 내려야 한다.
func (s *Service) judgeMissingFollowups(ctx context.Context, in FinishInput) *RefusedError {
	open := s.followupCandidates(ctx, in)
	if len(open) == 0 {
		return nil
	}
	if s.alreadyWarnedFollowups(ctx, in) {
		return nil // 이미 한 번 말했다. 두 번째는 사람의 판단이다
	}
	s.st.LogEvent(ctx, followupsMissingEvent, in.Project, in.SessionID,
		map[string]any{"item": clip(in.ItemID, 100), "pending": len(open)})

	return &RefusedError{
		What: "finish",
		Reason: fmt.Sprintf(
			"후속 없이 마무리하려는데, 이 세션이 %s 를 선점한 뒤 만든 항목 %d건이 아직 열려 있다: %s",
			clip(in.ItemID, 64), len(open), strings.Join(open, ", ")),
		// 트리아지를 같은 표면에 싣는다 — 거절-시점 안내는 이 저장소에서 준수가 실측된
		// 유일한 표면 부류다(관측 전 사례 준수 vs 성공 응답 산문 8%). 문구 둘이 한
		// 방향("실어라")과 기준("이건 싣지 마라")을 함께 내야 관문이 증식 엔진이 안 된다 —
		// 이 관문의 전신이 add 를 followups 로 전환만 시키고 총유입을 못 줄인 실측이 있다.
		Guidance: FollowupsGuidance + "\n\n" + TriageGuidance,
	}
}

// sessionSpawnedOpen 은 "이 세션이 이 선점 뒤에 만들었고 아직 열려 있는" 항목 id 들과,
// **그 판정을 실제로 관측했는지**다.
//
// ★ **닫힌 것은 세지 않는다.** 실측 사례가 있다: 한 세션이 만든
// `fd-footprint-has-no-containment-gate` 를 남이 집어 랜딩까지 해서, 그 세션이 마무리할
// 때는 이미 닫혀 있었다. 그것까지 세면 거짓 거절이 된다.
//
// ★ **선점 뒤로 자른다.** 오래 사는 세션은 앞선 작업에서 만든 항목을 갖고 있다.
// 그것까지 세면 항목 하나를 끝낼 때마다 과거 전부가 딸려 온다.
//
// ★ **관측 여부를 값으로 나르는 이유.** 소비자 둘이 같은 빈 목록에 정반대로 반응해야 한다 —
// 관문(judgeMissingFollowups)은 못 읽었으면 **안 막고**(마무리를 잃지 않는 쪽), 잇기
// (classifyFollowups)는 못 읽었으면 **안 잇는다**(거짓 링크를 안 만드는 쪽). 빈 슬라이스
// 하나로 접으면 그 둘이 같은 값이 되어, 다음 개정이 한쪽을 고치며 다른 쪽을 조용히 뒤집는다.
// FinishResult 의 StillHeld·QueueBalance 를 포인터로 둔 것과 같은 규율이다(finish.go:78·97).
//
// ★ **두 kind 를 본다: item.add 와 item.followup_created**(2026-08-11에 둘째가 들어왔다).
// 앞 판은 `item.add` 만 봤고, 그 이벤트를 남기는 자리가 Service.AddItem 하나였다 — 그래서
// **finish 의 후속으로 만들어진 항목이 여기 안 걸리고, 같은 세션이 앞선 마무리에서 만든
// 후속을 다음 마무리에서 이을 수 없었다.** 만든 경로가 add 든 finish 든 성질은 같다:
// 같은 세션이 같은 작업 중에 만든 열린 항목이다.
//
// ★ **그때 걱정한 "관문 사정거리가 함께 넓어진다"는 여기서 안 막는다 — followupCandidates
// 가 막는다.** 그 함수가 술어를 갈라 "아직 어느 판단에도 안 매달린 것"만 관문에 넘긴다.
// 이 함수는 **자격의 정의**이고, 자격은 넓은 것이 맞다.
func (s *Service) sessionSpawnedOpen(ctx context.Context, in FinishInput) ([]string, bool) {
	items, observed := s.sessionSpawnedOpenItems(ctx, in)
	if !observed {
		return nil, false
	}
	var out []string
	for _, it := range items {
		out = append(out, it.ID)
	}
	return out, true
}

// sessionSpawnedOpenItems 는 sessionSpawnedOpen 의 항목 행이다(id 순). 잇기(classifyFollowups)는 그 행의 정체(만든 시각)를 함께
// 가져가 트랜잭션 안 재조회와 맞댄다 - 같은 좌표에 다른 카드가 들어선 것을 가른다.
func (s *Service) sessionSpawnedOpenItems(ctx context.Context, in FinishInput) ([]model.Item, bool) {
	claim, err := s.st.GetClaim(ctx, in.Project, in.ItemID)
	if err != nil || claim.At.IsZero() {
		return nil, false // 언제부터 쥐었는지 모르면 자를 지점이 없다
	}
	// ★ 두 질의를 합친다. kind 를 빈 문자열로 주면 전 kind 가 오는데(ListSessionEvents 의
	// `? = ''` 갈래) 그러면 이 세션의 beat 수천 건을 훑게 된다 — kind 를 명시해 둘만 읽는다.
	// ★ 이 프로젝트의 생성만 읽는다(sessionEventsIn). 아래 GetItem 이 in.Project 에서 찾으므로, 멤버 프로젝트에 만든
	//   x 를 섞으면 이 프로젝트에 있는 남의 열린 x 가 「이 세션이 만든 것」이 된다.
	var evs []model.Event
	for _, kind := range []string{"item.add", followupCreatedEvent} {
		part, err := s.sessionEventsIn(ctx, in.Project, in.SessionID, kind, claim.At)
		if err != nil {
			return nil, false // 한쪽이라도 못 읽으면 "관측 못 했다"다 — 반쪽 목록은 거짓이다
		}
		evs = append(evs, part...)
	}
	seen := map[string]bool{}
	var out []model.Item
	for _, e := range evs {
		id := eventItemID(e)
		// ★ **커밋이 확인된 생성만 만든 것이다.** 두 kind 다 Tx.LogEvent 로 예약돼 롤백 뒤에도 원장에 남고, 결말은
		//   payload 의 표시(store.TxOutcomeKey)만 말한다. 실패한 시도를 세면 그 id 를 남이 만들었을 때(먼저 있던 남의 id 를
		//   add 하다 실패했거나, 판단 저장이 실패해 롤백된 마무리의 후속 id 를 남이 나중에 만들었을 때) 그 남의 항목이
		//   「이 세션이 만든 열린 항목」이 된다 - 잇기가 남의 항목에 판단을 걸고, 관문은 남의 항목을 바닥에 떨어뜨렸다고 막는다.
		//
		// ★ 표시가 없는 행도 인정하지 않는다(store.PayloadCommitted). 표시 이전 코드도 삽입 전에 예약하고 롤백 뒤에 흘렸으므로
		//   그 행에는 실패한 시도가 섞여 있고 가를 길이 없다. 계측(QueueReproduction)은 같은 행을 세는데, 그쪽은 안 세면 표시
		//   이전 구간이 0이 되고 여기는 세면 남의 항목에 판단이 걸린다 - 틀렸을 때의 대가가 반대라 접는 방향도 반대다.
		//   대가: 표시가 없는 생성(표시가 들어온 2026-08-09 전의 item.add. item.followup_created 는 그 뒤에 생겨 늘 표시가
		//   있다)은 그 선점을 아직 쥔 세션도 후속으로 잇지 못하고, 관문도 그 항목을 안 본다(관문이 덜 막는 쪽). 그 항목에
		//   판단을 걸 길은 note(kind='handoff', item_id=…) 다.
		if id == "" || id == in.ItemID || seen[id] || !store.PayloadCommitted(e.Payload) {
			continue
		}
		seen[id] = true
		it, err := s.st.GetItem(ctx, in.Project, id)
		if err != nil || it.State != model.ItemOpen {
			continue // 못 읽었거나 이미 닫혔다
		}
		out = append(out, it)
	}
	// 두 질의를 이어 붙였으므로 시각 순서가 깨져 있다. 정렬해 둔다 — 이 목록이 거절
	// 문구와 안내에 그대로 실리고, 순서가 흔들리면 같은 상태에 다른 응답이 나간다.
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, true
}

// followupCandidates 는 위에서 **이번 followups 에 실린 것을 뺀** 목록이다.
// 관문이 "바닥에 떨어뜨린 후속"이라고 부르는 것이 이것이다.
//
// 관측을 못 하면 빈 목록이다 — 관문은 그때 **안 막는다**(fail-open). 계측 하나가
// 실패했다고 마무리를 잃는 것이 훨씬 나쁘고, 그 판정은 이 파일이 아니라 원장이 내려야 한다.
// ★★ **여기가 자격과 관문을 가르는 자리다**(2026-08-11). sessionSpawnedOpen 은 "이 세션이
// 이 선점 뒤 만든 열린 항목"을 전부 낸다 — 자격은 그것이 맞다. 그러나 관문이 묻는 것은
// 다른 질문이다: **바닥에 떨어뜨린 것이 있나.**
//
// `finish` 의 후속으로 만들어진 항목은 **이미 그 마무리의 판단에 매달려 있다.** 떨어진 것이
// 아니라 이어진 것이다. 그것을 관문이 붙잡으면 성실하게 후속을 남긴 세션이 다음 마무리에서
// "후속을 안 실었다"는 거짓 거절을 받는다 — 앞 판이 finish 에 창설 이벤트를 안 남긴 이유가
// 그 두려움이었고, 그 두려움은 옳았다. 틀린 것은 처방이다: 이벤트를 안 남기는 대신
// **술어를 갈라야** 한다.
//
// 그래서 자격 목록에서 **판단에 매달린 것을 뺀다.** 판정 축은 judgment_link 이고, 그것은
// 형제 색인(pick 의 siblingIndex)이 쓰는 것과 같은 조회다.
//
// ★ 링크를 못 읽으면 **관문을 끈다**(빈 목록). 이 함수의 계약이 이미 그쪽이다 — 계측 하나가
// 실패했다고 마무리를 잃는 것이 훨씬 나쁘다. 반대로 접으면 조회 실패가 거짓 거절이 된다.
func (s *Service) followupCandidates(ctx context.Context, in FinishInput) []string {
	ids, observed := s.sessionSpawnedOpen(ctx, in)
	if !observed {
		return nil
	}
	given := make(map[string]bool, len(in.Followups))
	for _, f := range in.Followups {
		given[f.ID] = true
	}
	rest := make([]string, 0, len(ids))
	for _, id := range ids {
		if given[id] {
			continue
		}
		rest = append(rest, id)
	}
	if len(rest) == 0 {
		return nil
	}
	linked, err := s.st.JudgmentLinksForItems(ctx, in.Project, rest)
	if err != nil {
		s.log.WarnContext(ctx, "후속 관문 — 판단 링크를 못 읽어 관문을 끈다",
			"project", clip(in.Project, 64), "session_id", clip(in.SessionID, 64),
			"count", len(rest), "error", err.Error())
		return nil
	}
	out := make([]string, 0, len(rest))
	for _, id := range rest {
		if len(linked[id]) > 0 {
			continue // 이미 어느 판단에 매달렸다 — 바닥에 떨어진 것이 아니다
		}
		out = append(out, id)
	}
	return out
}

// alreadyWarnedFollowups 는 이 (세션·항목) 조합에 이 관문이 이미 발화했는지다.
//
// 항목 id 까지 보는 이유: 한 세션이 항목 여럿을 마무리한다(실측: 한 세션이 두 건을
// 연달아 닫았다). 세션만 보면 첫 항목에서 발화한 뒤 둘째 항목은 조용히 지나간다.
func (s *Service) alreadyWarnedFollowups(ctx context.Context, in FinishInput) bool {
	evs, err := s.sessionEventsIn(ctx, in.Project, in.SessionID, followupsMissingEvent, time.Time{})
	if err != nil {
		return true // 못 읽었으면 막지 않는다 — 관문의 실패가 마무리를 막으면 안 된다
	}
	for _, e := range evs {
		if eventItemID(e) == in.ItemID {
			return true
		}
	}
	return false
}

// sessionEventsIn 은 이 세션이 project 에 남긴 kind 이벤트다(since 이후, 오래된 순).
//
// ★ 이벤트를 항목 id 로 맞추는 소비자는 이것으로 읽는다. ListSessionEvents 는 프로젝트를 안 거르는데 항목은 프로젝트와
// id 의 짝으로 하나다 - 세션은 멤버 프로젝트에도 항목을 만들고 마무리하므로, 거르지 않으면 다른 프로젝트의 같은 id 가
// 이 프로젝트의 항목으로 맞춰진다. 이벤트의 project 는 쓰는 쪽이 그 항목이 앉은 곳으로 적는다(item.add 는 등록 대상,
// item.followup_created 는 후속이 앉은 곳, 두 관문의 발화는 마무리하는 항목의 프로젝트).
func (s *Service) sessionEventsIn(ctx context.Context, project, sessionID, kind string, since time.Time) ([]model.Event, error) {
	evs, err := s.st.ListSessionEvents(ctx, sessionID, kind, since)
	if err != nil {
		return nil, err
	}
	out := evs[:0]
	for _, e := range evs {
		if e.Project == project {
			out = append(out, e)
		}
	}
	return out, nil
}

// eventItemID 는 이벤트 payload 의 "item" 값이다. 못 읽으면 빈 문자열이다.
//
// payload 는 자유 JSON 이라 스키마가 없다 — 실패를 오류로 올리지 않고 빈 값으로 접는다.
// 이 축의 소비자는 전부 "비면 안 센다" 로 동작한다.
func eventItemID(e model.Event) string {
	var p struct {
		Item string `json:"item"`
	}
	if json.Unmarshal([]byte(e.Payload), &p) != nil {
		return ""
	}
	return strings.TrimSpace(p.Item)
}

// dedupeLinks 는 판단 링크에서 같은 (종류·대상)을 처음 것만 남긴다.
//
// ★ 이것이 없으면 **판단이 사라진다.** judgment_link 의 PK 는
// (judgment_id, target_kind, target_id)(schema.sql:271) 이고 AddJudgment 는 평범한
// INSERT 다(store/judgment.go:59). finish 는 in.ItemID · in.Links · 후속 id 를 이어 붙이므로
// 셋 중 무엇이든 겹치면 ① 이 ConflictDuplicate 를 내고 Store.Tx 가 ①②③④ 를 통째로
// 롤백한다 — 넷 중 판단만이 원리적으로 파생 불가하다.
//
// ★ **잠금으로는 못 닫는 창이다.** _txlock=immediate(store/store.go:211)가 배제하는 것은
// 다른 커넥션이고, 이 겹침은 한 호출이 자기와 부딪히는 것이다.
//
// 저장층에 OR IGNORE 를 넣지 않는 이유: 그러면 "링크가 겹쳤다"가 어느 호출에서도 안 보이게
// 되고, 판단 링크를 조립하는 책임이 있는 이 계층이 자기 실수를 못 배운다.
func dedupeLinks(links []model.JudgmentLink) []model.JudgmentLink {
	seen := make(map[model.JudgmentLink]bool, len(links))
	out := make([]model.JudgmentLink, 0, len(links))
	for _, l := range links {
		if seen[l] {
			continue
		}
		seen[l] = true
		out = append(out, l)
	}
	return out
}

// followupCreate 는 "새로 만들 후속"이다. Index 는 **요청에서 몇 번째였나**(1-based) —
// 분류로 순서가 갈려도 오류 문구가 요청 좌표를 잃지 않게 나른다.
//
// ★ Project 는 이 후속이 앉을 프로젝트다 — 요청이 비웠으면 마무리하는 항목의 것으로
// 이미 채워져 있다(followupProject). 여기서 다시 «비면 기본값» 판정을 하지 않는다:
// 같은 판정이 두 자리에 있으면 한쪽만 고쳐지고, 그 어긋남은 후속이 엉뚱한 레포에
// 생기는 것으로만 나타난다.
type followupCreate struct {
	Index int
	Item  FollowupInput
	// Project 는 이 후속이 앉을 프로젝트다 — 요청이 비웠으면 마무리하는 항목의 것으로
	// **이미 채워져 있다**(followupProject). 여기서 다시 «비면 기본값» 판정을 하지 않는다:
	// 같은 판정이 두 자리에 있으면 한쪽만 고쳐지고, 그 어긋남은 후속이 엉뚱한 레포에
	// 생기는 것으로만 나타난다.
	Project string
}

// followupPlan 은 이번 마무리의 후속을 만들 것과 이을 것으로 가른 결과다.
//
// ★ Eligible 은 **이 호출에서 이을 수 있었던 것 전부**다. 거절 문구가 이름을 내는 데 쓴다 —
// id 만 실었는데 그 id 의 항목이 아예 없으면(오타) 분류는 '만들기'로 떨어지고, 그때
// "이으려던 것이 없다"는 진짜 사유를 낼 자리가 finish.go 의 ③ 밖에 없다.
type followupPlan struct {
	Create   []followupCreate
	Link     []followupLink
	Eligible []string
}

// followupLink 는 이을 후속 하나다. CreatedAt 은 분류 때 읽은 카드의 만든 시각이다 - 트랜잭션 안 재조회가 같은 카드인지 이것으로
// 맞댄다(옮겨지고 같은 좌표에 새 카드가 들어서면 id 는 같아도 다르다).
type followupLink struct {
	ID        string
	CreatedAt time.Time
}

// followupProject 는 후속 하나가 만들어질 프로젝트다.
//
// 비면 마무리하는 항목과 같다 — 워크스페이스가 아닌 전건이 그 상태이고, 그래서 이
// 함수가 있어도 기존 동작은 한 글자도 안 바뀐다.
func followupProject(in FinishInput, f FollowupInput) string {
	if p := strings.TrimSpace(f.Project); p != "" {
		return p
	}
	return in.Project
}

// classifyFollowups 는 후속마다 만들기·잇기·거절 중 하나를 고른다.
//
// ★ **여기가 거절할 수 있는 마지막 자리다.** 트랜잭션 안에서 거절하면 Store.Tx 가 ①②③④ 를
// 통째로 롤백해 판단이 함께 죽는다. 그래서 자격 판정은 tx **밖**에 있고, tx 안의 같은 판정은
// 분기에만 쓴다(finish.go 의 tx 절을 보라).
//
// ★ 거절이 안전한 이유. 이 자리는 트랜잭션 전이라 **아무것도 안 쓴다.** 판단 본문은 아직
// 세션 손에 있으므로 그 후속만 빼고 다시 부르면 된다 — title·body 누락 거절(finish.go:204)과
// 같은 자리·같은 성격이다.
func (s *Service) classifyFollowups(ctx context.Context, in FinishInput) (followupPlan, *RefusedError) {
	var plan followupPlan
	if len(in.Followups) == 0 {
		return plan, nil
	}
	spawned, observed := s.sessionSpawnedOpenItems(ctx, in)
	var eligible []string
	canLink := make(map[string]model.Item, len(spawned))
	for _, it := range spawned {
		eligible = append(eligible, it.ID)
		canLink[it.ID] = it
	}
	plan.Eligible = eligible // 거절 문구가 이름을 내는 데 쓴다 — 위 followupPlan 주석
	for i, f := range in.Followups {
		fp := followupProject(in, f)
		// ★ **잇기는 자기 프로젝트만이다.** 잇기의 자격은 「이 세션이 이 선점 뒤에 만든
		//   열린 항목」인데(sessionSpawnedOpen) 그 조회는 이 프로젝트의 원장을 본다.
		//   교차 프로젝트로 넓히려면 그 술어부터 넓혀야 하고, 그것은 이 항목의 축이 아니다
		//   — 여기서 그냥 통과시키면 **남의 프로젝트의 같은 id 가 내 판단에 이어진다**.
		//   그래서 대상 프로젝트가 다르면 잇기 후보에서 아예 뺀다(아래 거절이 이름을 댄다).
		if it, ok := canLink[f.ID]; ok && fp == in.Project {
			plan.Link = append(plan.Link, followupLink{ID: f.ID, CreatedAt: it.CreatedAt})
			continue
		}
		// ★ 워크스페이스 관문 — 명부 밖 프로젝트를 지목한 후속은 여기서 끊긴다.
		//   통과시키면 오타 하나가 프로젝트를 만들고, 그 프로젝트에 후속이 한 건 앉는다.
		//   그 뒤의 있음 조회 · 만들기는 관문이 판정한 값으로만 한다.
		if fp != in.Project {
			gated, err := s.GateTargetProject(ctx, in.SessionID, fp)
			if err != nil {
				var ref *RefusedError
				if errors.As(err, &ref) {
					return followupPlan{}, &RefusedError{What: "finish",
						Reason:   fmt.Sprintf("%d번째 후속(%s)의 project: %s", i+1, clip(f.ID, 64), ref.Reason),
						Guidance: ref.Guidance}
				}
				return followupPlan{}, &RefusedError{What: "finish",
					Reason: fmt.Sprintf("%d번째 후속(%s)의 프로젝트를 판정하지 못했다: %s",
						i+1, clip(f.ID, 64), clip(err.Error(), 160))}
			}
			fp = gated
		}
		exists, itemObserved := s.itemExists(ctx, fp, f.ID)
		switch {
		case !itemObserved:
			// ★ **fail-closed 다 — 아래 있음/없음 갈래와 반대 방향.** sessionSpawnedOpen 의
			// observed 와 같은 이유다: 여기서 "없다"로 접으면 그 후속은 '만들기'로 간다.
			// 판단 링크는 이제 **트랜잭션 안에서 확정한 것으로만** 짜이므로(finish.go 의 tx 절)
			// 남의 항목에 링크가 걸리지는 않는다 — 그 자리의 선검사가 잡아 건너뛴다. 그래도
			// 접으면 안 되는 이유는, 그 건너뜀이 **경합을 위한 최후 방어**라 원장에 "분류 뒤
			// 같은 id 가 생겼다"고 적기 때문이다. 못 읽었을 뿐인 것이 경합으로 굳고, event 는
			// 추가 전용이라 그 거짓이 영구히 남는다. 반대로 여기서 거절하면 트랜잭션 전이라
			// 아무것도 안 쓴다 — title·body 누락 거절과 같은 자리·같은 성격이고, 그 후속만
			// 빼면 그대로 되부를 수 있다. 비대칭이 fail-closed 를 요구한다.
			return followupPlan{}, refuseUnreadableFollowupExistence(i+1, f.ID)
		case exists:
			return followupPlan{}, refuseIneligibleFollowup(i+1, f.ID, in.ItemID, eligible, observed)
		default:
			plan.Create = append(plan.Create, followupCreate{Index: i + 1, Item: f, Project: fp})
		}
	}
	return plan, nil
}

// itemExists 는 그 id 의 항목이 지금 있는지와, 그 판정을 실제로 관측했는지다.
//
// ★ **개정 — 원래 이 함수는 모든 조회 실패를 "없다"로 접었다.** 그러면 그 id 는 '만들기'로
// 분류되는데, 그 판(판단 링크가 in.Followups 전수로 짜이던 판)에서는 조회가 DB 오류 등으로
// 실패했을 뿐인 **남의 항목에 링크가 그대로 걸렸다**(리뷰 실측: 링크 1건). 같은 파일의
// sessionSpawnedOpen 은 관측 실패를 observed=false 로 나르는데 이 함수만 반대 방향으로
// fail-open 이었던 것이 그 안전 축을 되열었다.
//
// ★ **링크 조립이 바뀐 지금도 fail-closed 다 — 근거가 옮겨갔을 뿐이다.** 링크는 이제
// 트랜잭션 안에서 확정한 것으로만 짜여(finish.go 의 tx 절) 잘못된 링크는 안 걸린다. 대신
// 남는 것이 원장이다: 못 읽은 것을 '만들기'로 보내면 tx 안 선검사가 그 항목을 건너뛰며
// **"분류 뒤 같은 id 가 생겼다"**고 적는다. 원인이 경합이 아니라 조회 실패인데 event 는
// 추가 전용이라 그 거짓을 나중에 되짚을 수 없다. 거절은 트랜잭션 전이라 아무것도 안 쓴다.
//
// ★ **store.ErrNotFound 만 "없다"로 접는다.** 그 밖의 오류(DB 접속 실패 등)는 "있는지 모른다"
// 로 나르고, classifyFollowups 가 그것을 거절로 접는다 — 정본 판정이 트랜잭션 안의 INSERT 가
// 내는 *store.ConflictError 라는 것(store 패키지 머리의 "제약을 미리 흉내 내 판정하지 않는다"
// 규율)은 안 바뀐다. 여기서 가르는 것은 그 판정 이전에, **거절할지 만들러 보낼지를 고르는
// 참고값 자체를 못 읽었을 때** 어느 쪽으로 접느냐다.
func (s *Service) itemExists(ctx context.Context, project, id string) (exists, observed bool) {
	_, err := s.st.GetItem(ctx, project, id)
	switch {
	case err == nil:
		return true, true
	case errors.Is(err, store.ErrNotFound):
		return false, true
	default:
		return false, false
	}
}

// refuseIneligibleFollowup 은 "이미 있는데 이을 자격이 없는" 후속을 거절한다.
//
// ★ **사유를 셋으로 가른다.** 관측을 못 한 것과 남의 항목인 것을 같은 문구로 접으면 세션이
// 없는 사고를 쫓는다. 그리고 이을 수 있는 것의 **이름을 전부** 낸다 — 수만 말하면 무엇을
// 실을지 다시 조사해야 한다(관문 judgeMissingFollowups 가 같은 규율을 쓴다).
func refuseIneligibleFollowup(nth int, id, itemID string, eligible []string, observed bool) *RefusedError {
	var why string
	switch {
	case !observed:
		why = fmt.Sprintf("%s 를 언제 선점했는지 원장에서 못 읽어 자격을 판정할 수 없다", clip(itemID, 64))
	case len(eligible) == 0:
		why = "이 세션이 이 선점 뒤에 만든 열린 항목이 하나도 없다"
	default:
		why = fmt.Sprintf("이을 수 있는 것은 %s 뿐이다", strings.Join(eligible, ", "))
	}
	return &RefusedError{
		What: "finish",
		Reason: fmt.Sprintf("%d번째 후속(%s)은 이미 있는 항목인데 이을 자격이 없다 — %s",
			nth, clip(id, 64), why),
		Guidance: `이을 수 있는 것은 **이 세션이 이 선점 뒤에 만든, 아직 열린 항목**뿐이다 —
add 로 만든 것과 **앞선 finish 의 followups 로 만든 것** 둘 다다.
남의 항목 · 이미 닫힌 항목 · 선점 전에 만든 항목은 못 잇는다 — 오타 하나로 남의 항목이
내 판단에 이어지는 것을 막는 유일한 자리다.

내용이 다르면 다른 id 로 add 해서 이번 followups 에 실어라.
그 항목에 판단만 걸고 싶으면 note(kind='handoff', item_id=<그 항목>) 를 쓴다.`,
	}
}

// refuseUnreadableFollowupExistence 는 "그 id 의 항목이 있는지조차 못 읽은" 후속을 거절한다.
//
// ★ itemExists 의 fail-closed 갈래가 여기로 온다 — 왜 fail-closed 인지는 그 함수 주석에
// 있다. 요약: 여기서 "없다"로 접으면 남의 항목에 거짓 링크가 tx 안에서 커밋돼 되돌릴 수
// 없고, 거절은 트랜잭션 전이라 그 후속만 빼고 그대로 되부를 수 있다 — 비대칭이 명확하다.
func refuseUnreadableFollowupExistence(nth int, id string) *RefusedError {
	return &RefusedError{
		What: "finish",
		Reason: fmt.Sprintf("%d번째 후속(%s)은 그 id 의 항목이 있는지 못 읽어 자격을 판정할 수 없다",
			nth, clip(id, 64)),
		Guidance: "원장 조회가 실패했다 — 잠시 뒤 같은 followups 로 다시 불러라. " +
			"계속 이 사유로 거절되면 원장 조회 자체가 막혔다는 뜻이니 그 자리에서 알려라.",
	}
}

// linkableHint 는 "이을 수 있었던 것"의 이름을 낸다.
//
// ★ id 만 실은 후속이 **만들기**로 떨어지는 길은 하나뿐이다 — 그 id 의 항목이 없다(오타).
// 그때 "제목이나 본문이 없다"만 내면 세션은 제목·본문을 지어내 옆에 새 항목을 만든다.
// 이으려던 항목은 큐에 그대로 남고 쌍둥이가 하나 는다 — 이 도구가 없애려는 부류의
// 조용한 거짓이다. 이름을 내는 이유는 refuseIneligibleFollowup 과 같다(수만 말하면
// 무엇을 실을지 다시 조사해야 한다).
func linkableHint(eligible []string) string {
	if len(eligible) == 0 {
		return "이을 셈이었다면 — 이 선점 뒤 이 세션이 add 로 만든 열린 항목이 하나도 없어 이을 것이 없다."
	}
	return "이을 셈이었다면 그 id 의 항목이 없다는 뜻이다 — 지금 이을 수 있는 것은 " +
		strings.Join(eligible, ", ") + " 뿐이다."
}
