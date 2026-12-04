package web

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/nulesc"
	"github.com/kweiza/flightdeck/internal/screen"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 쓰기는 다섯뿐이고 전부 사유가 필수다(설계 §6). 그중 **셋**이 Tier A 에 있다 —
// 선점 회수 · 항목 폐기 · 레인 회수. 남은 하나(잡 우회 기록)는 여전히 Tier B 다.
//
// ★ 파생물에 손대는 폼을 하나라도 만들면 대시보드가 다시 손 기재 저장소가 되고,
// 그 순간 이 제품이 없애려던 병목 1위가 그대로 돌아온다. 그래서 여기 있는 쓰기는
// **회수 둘과 폐기 하나뿐**이고, 셋 다 사유를 원장(judgment)에 추가 전용으로 남긴다.

// ActionKind 는 대시보드가 허용하는 쓰기 종류다.
type ActionKind string

const (
	ActionReclaim ActionKind = "reclaim" // 선점 회수
	ActionDrop    ActionKind = "drop"    // 항목 폐기
	// ActionLaneRelease 는 랜딩 줄 행의 회수다.
	//
	// ★ 이름이 lane·lane-stop·lane-resume 이면 **안 된다.** 아래 JudgeAction 이 그 셋을
	// 이름으로 알고 "Tier B 라 거절"하는데 그 거절은 **여전히 참이다** — 정지/재개는
	// 러너의 일이고 이 서버에 러너가 없다. 열린 것은 회수 하나뿐이라 이름도 하나뿐이다.
	ActionLaneRelease ActionKind = "lane-release"
)

// reasonMin 은 사유의 최소 길이다. 한 글자짜리 사유는 사유가 아니다 —
// 나중에 되짚을 수 없는 기록은 원장의 부피만 늘린다.
const reasonMin = 4

// reasonMax 는 사유의 상한이다. 서사는 note 의 몫이라 여기서 잘라 두면
// 원장의 이 자리가 무엇을 담는 자리인지 흐려지지 않는다.
const reasonMax = 2000

// ActionInput 은 폼에서 온 것 전부다. 사유만 자유 글이다(`nul:"text"` - checkInput).
type ActionInput struct {
	Kind    ActionKind
	Project string
	Item    string
	Reason  string `nul:"text"`
}

// ActionVerdict 는 쓰기 요청의 판정이다. **불리언이 아니라 사유를 담는다** —
// 사유가 없으면 "사유를 안 적었다"와 "그런 항목이 없다"와 "이 축을 안 본다"가 같은 실패로 접힌다.
type ActionVerdict struct {
	OK     bool
	Reason string // 항상 채운다
}

// JudgeAction 은 대시보드 쓰기 요청이 성립하는지 판정한다. 순수 함수다.
//
// Tier B 버튼(레인 정지/재개 · 잡 우회 기록)의 이름을 **알고 거절한다**.
// 모르는 것으로 뭉개면 "아직 없다"와 "그런 것은 없다"가 구분되지 않는다.
func JudgeAction(in ActionInput) ActionVerdict {
	switch in.Kind {
	case ActionReclaim, ActionDrop, ActionLaneRelease:
		// 통과. 아래에서 인자를 본다
	case "lane", "lane-stop", "lane-resume":
		// ★ 이 거절은 **여전히 참이다.** 열린 것은 회수 하나뿐이라, 문구를 갈라
		// 무엇이 열렸고 무엇이 안 열렸는지를 한 문장에서 다 말한다. 뭉개면
		// 사람이 "레인은 화면에서 못 만진다"로 읽고 열린 길을 안 쓴다.
		return ActionVerdict{false, "레인 정지/재개는 여전히 Tier B(러너)다 — 지금 서버에 러너가 없다. " +
			"줄 행 회수(" + string(ActionLaneRelease) + ")는 열려 있다"}
	case "bypass":
		return ActionVerdict{false, "잡 우회 기록은 Tier B(러너)다 — 지금 서버에 잡이 없다"}
	default:
		return ActionVerdict{false, fmt.Sprintf("모르는 쓰기 종류다: %q", Clip(string(in.Kind), 64))}
	}
	if strings.TrimSpace(in.Project) == "" {
		return ActionVerdict{false, "프로젝트가 비었다"}
	}
	if strings.TrimSpace(in.Item) == "" {
		return ActionVerdict{false, "대상 항목이 비었다"}
	}
	if len([]rune(in.Item)) > 200 {
		return ActionVerdict{false, "항목 id 가 너무 길다(최대 200자)"}
	}
	// ★ 레인 회수의 대상은 항목 id 가 아니라 **줄 행 번호**다. 여기서 안 보면
	// 문자열이 그대로 서비스까지 가서 0 으로 파싱되고, "줄 행 0" 거절 문구가
	// 사람이 실제로 친 것과 무관한 말을 한다.
	if in.Kind == ActionLaneRelease {
		if v := JudgeLaneRowID(in.Item); !v.OK {
			return v
		}
	}
	reason := strings.TrimSpace(in.Reason)
	switch {
	case reason == "":
		return ActionVerdict{false, "사유가 비었다 — 사유 없는 회수·폐기는 나중에 되짚을 수 없다"}
	case len([]rune(reason)) < reasonMin:
		return ActionVerdict{false, fmt.Sprintf("사유가 너무 짧다(최소 %d자) — 무엇을 왜 했는지가 이 기록의 존재 이유다", reasonMin)}
	case len([]rune(reason)) > reasonMax:
		return ActionVerdict{false, fmt.Sprintf("사유가 너무 길다(최대 %d자) — 서사는 note 로 남겨라", reasonMax)}
	}
	return ActionVerdict{true, "인자가 성립한다(대상·사유가 있다)"}
}

// JudgeLaneRowID 는 폼이 보낸 회수 대상이 줄 행 번호인지 본다. 순수 함수다.
func JudgeLaneRowID(s string) ActionVerdict {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return ActionVerdict{false, fmt.Sprintf(
			"회수 대상이 줄 행 번호가 아니다: %q — 레인 회수의 대상은 레인도 세션도 아닌 줄 행 하나다",
			Clip(s, 64))}
	}
	if n <= 0 {
		return ActionVerdict{false, fmt.Sprintf("줄 행 번호가 %d 다 — 번호는 1부터다", n)}
	}
	return ActionVerdict{true, fmt.Sprintf("줄 행 %d 를 대상으로 읽었다", n)}
}

// JudgeDropTarget 은 그 항목을 지금 폐기해도 되는지 본다. 순수 함수다.
//
// 이미 끝난 항목을 다시 폐기하면 close_reason 이 덮이고 closed_at 이 오늘로 밀린다 —
// 즉 **이력이 조용히 거짓이 된다.** 그래서 상태를 보고 거절한다.
func JudgeDropTarget(state model.ItemState) ActionVerdict {
	switch state {
	case model.ItemOpen, model.ItemClaimed:
		return ActionVerdict{true, fmt.Sprintf("아직 열려 있다(state=%s)", state)}
	case model.ItemDone, model.ItemDropped:
		return ActionVerdict{false, fmt.Sprintf("이미 종료된 항목이다(state=%s) — 종료는 되돌리지 않는다", state)}
	default:
		return ActionVerdict{false, fmt.Sprintf("모르는 항목 상태다(state=%q) — 스키마 CHECK 와 코드가 어긋났다는 뜻이다",
			Clip(string(state), 64))}
	}
}

// JudgeDropObservation 은 폐기를 판정한 관측(항목 상태 sawState · 점유자 sawHolder)이 쓰기 잠금 안의 지금(nowState · nowHolder)과
// 같은가다. 순수 함수다. 점유자는 살아 있는 선점의 세션이고 없으면 빈 글이다.
//
// ★ 둘 다 본다. 점유자만 보면 관측한 점유자가 그 사이 finish 해 선점이 사라진 갈래가 「선점 없음」으로 지나고, 그 폐기가 방금 끝난
// 항목의 done · 종료 사유를 dropped 로 덮는다. 상태만 보면 같은 claimed 인데 점유자가 바뀐 갈래(판정하지 않은 세션의 선점을 푼다)가
// 지난다.
func JudgeDropObservation(sawState model.ItemState, sawHolder string, nowState model.ItemState, nowHolder string) ActionVerdict {
	switch {
	case nowState != sawState:
		return ActionVerdict{false, fmt.Sprintf("항목 상태가 폐기 직전에 바뀌었다(판정 때 %s, 지금 %s)", sawState, nowState)}
	case nowHolder != sawHolder:
		return ActionVerdict{false, fmt.Sprintf("선점이 폐기 직전에 바뀌었다(판정한 점유자 %q, 지금 %q)",
			Clip(sawHolder, 64), Clip(nowHolder, 64))}
	}
	return ActionVerdict{true, "판정한 관측 그대로다"}
}

// staleObservationError 는 판정한 관측이 쓰기 잠금 안에서 달라진 거절이다(409). 아무것도 쓰기 전에 난다.
type staleObservationError struct{ reason string }

func (e *staleObservationError) Error() string {
	return "판정한 관측이 바뀌었다: " + e.reason
}

// NoticeText 는 리다이렉트 뒤에 띄울 알림 문장을 만든다. 순수 함수다.
//
// **코드 목록이 고정이다.** 질의 문자열의 문장을 그대로 찍으면 링크 하나로 아무 말이나
// 대시보드에 띄울 수 있게 된다(이스케이프와 별개의 축이다 — 이스케이프는 태그를 막지 문장을 안 막는다).
func NoticeText(code, item string) string {
	it := Clip(item, 120)
	switch code {
	case string(ActionReclaim):
		return fmt.Sprintf("선점을 회수했다: %s. 회수 사유는 판단(decision)으로 원장에 남았다.", it)
	case string(ActionDrop):
		return fmt.Sprintf("항목을 폐기했다: %s. 사유는 close_reason 과 판단(decision) 양쪽에 남았다.", it)
	case string(ActionLaneRelease):
		return fmt.Sprintf("랜딩 줄 행 %s 를 회수했다. 사유와 함께 **서버가 관측한 것**"+
			"(획득 경과 · 마지막 신호 나이 · 그때 줄에 있던 사람)이 판단(decision)으로 남았다.", it)
	// ★ 아래 넷은 projectAxes 의 값과 그대로 같다 — projectView 핸들러가 notice 코드로
	// 축 이름 자체를 싣는다. 사유가 없는 축이라 판단(decision)에는 안 남지만, 화면에
	// "무엇을 했다"는 확인 문장은 있어야 클릭이 씹혔는지 실제로 됐는지가 구분된다.
	case "pin":
		return fmt.Sprintf("핀을 켰다: %s. 프로젝트 줄에 남는다.", it)
	case "unpin":
		return fmt.Sprintf("핀을 껐다: %s. 다른 핀이 남아 있으면 접힌 쪽으로 옮겨간다.", it)
	case "archive":
		return fmt.Sprintf("보관했다: %s. 프로젝트 줄에서 뺐다 — 접근은 그대로 열려 있고 언제든 되돌릴 수 있다.", it)
	case "unarchive":
		return fmt.Sprintf("보관을 풀었다: %s. 핀이 없으면 접힌 쪽에, 있으면 보통 줄로 돌아간다.", it)
	default:
		return ""
	}
}

// laneRelease 는 랜딩 줄 행 하나를 회수한다.
//
// ★ **CLI 와 같은 함수를 부른다**(service.ReleaseLaneRow). 화면이 자기 경로를 따로
// 만들면 "회수했는데 판단이 안 남았다"거나 "CLI 로는 되는데 화면으로는 안 된다"가
// 생기고, 그 어긋남은 원장에서만 보인다 — 즉 아무도 안 볼 때 생긴다.
//
// ★ 자기 신고(claimed actor)는 **빈 문자열로 준다** - 화면에는 그런 칸이 없다. 행위자는 게이트가 ctx 에 실은 주체이고,
// 판단 본문의 「행위자: 대시보드(사람) · <주체>」 는 그 주체가 화면 표면으로 왔다는 사실(auth.Principal.Screen)이 고른다
// (service.ActorLine). 여기서 무언가를 채우면 불변으로 남는 기록에 화면이 지어낸 자기 신고가 적힌다.
func (h *handler) laneRelease(w http.ResponseWriter, r *http.Request) {
	in, ok := h.formInput(w, r, ActionLaneRelease)
	if !ok {
		return
	}
	// JudgeAction 이 이미 번호로 읽었다(JudgeLaneRowID). 여기서 다시 실패할 수 없다.
	rowID, err := strconv.ParseInt(strings.TrimSpace(in.Item), 10, 64)
	if err != nil {
		h.refuse(w, in, JudgeLaneRowID(in.Item))
		return
	}

	ctx := r.Context()
	res, err := h.svc.ReleaseLaneRow(ctx, in.Project, rowID, "", in.Reason)
	if err != nil {
		h.fail(w, r, "web.lane.release", in, err)
		return
	}
	h.log.InfoContext(ctx, "랜딩 줄 행 회수", "route", "POST /actions/lane-release",
		"project", in.Project, "count", rowID, "session_id", Clip(res.SessionID, 64))
	h.back(w, r, in, ActionLaneRelease)
}

// reclaim 은 선점을 회수한다. 회수 행위 자체가 judgment(decision) 으로 남는다(설계 §4).
//
// 로직은 service.ReclaimClaim 하나다 — CLI 의 `fd claim release` 와 **같은 함수**를
// 부른다(레인 회수가 web·CLI 에서 ReleaseLaneRow 하나를 부르는 것과 같은 결선).
// 점유자·선점 나이·마지막 신호를 판단에 남기는 일도 그 함수가 한다.
func (h *handler) reclaim(w http.ResponseWriter, r *http.Request) {
	in, ok := h.formInput(w, r, ActionReclaim)
	if !ok {
		return
	}
	ctx := r.Context()
	// 자기 신고는 빈 문자열로 준다 - 행위자 문장은 주체와 화면 표면(Principal.Screen)이 고른다
	// (레인 회수와 같은 갈래, service.ActorLine 주석 참고).
	if _, err := h.svc.ReclaimClaim(ctx, in.Project, in.Item, "", in.Reason); err != nil {
		h.fail(w, r, "web.claim.reclaim", in, err)
		return
	}
	h.log.InfoContext(ctx, "선점 회수", "route", "POST /actions/reclaim",
		"project", in.Project, "item", Clip(in.Item, 64))
	h.back(w, r, in, ActionReclaim)
}

// drop 은 항목을 폐기한다. 사유는 close_reason 과 판단 양쪽에 남는다.
func (h *handler) drop(w http.ResponseWriter, r *http.Request) {
	in, ok := h.formInput(w, r, ActionDrop)
	if !ok {
		return
	}
	st := h.svc.Store()
	ctx := r.Context()
	principal, _ := auth.FromContext(ctx)

	it, err := st.GetItem(ctx, in.Project, in.Item)
	if err != nil {
		h.fail(w, r, "web.item.drop", in, err)
		return
	}
	if v := JudgeDropTarget(it.State); !v.OK {
		h.refuse(w, in, v)
		return
	}
	// ★ 폐기는 살아 있는 선점을 함께 닫는다 - 남의 세션 몫을 푸는 사람 동작이라 회수와 같은 판정(service.AuthorizeReclaim)을 쓰기 전에
	//   지난다. 판정한 점유자와 트랜잭션 안 점유자가 다르면 아래에서 거절한다.
	holder := ""
	if c, cerr := st.GetClaim(ctx, in.Project, in.Item); cerr == nil && c.ReleasedAt == nil {
		holder = c.SessionID
	}
	if err := h.svc.AuthorizeReclaim(ctx, holder, "item drop"); err != nil {
		h.fail(w, r, "web.item.drop", in, err)
		return
	}

	if h.beforeWriteTx != nil {
		h.beforeWriteTx()
	}
	err = st.Tx(ctx, func(t *store.Tx) error {
		// ★ 판정(JudgeDropTarget · AuthorizeReclaim)은 트랜잭션 밖의 관측(항목 상태 · 점유자)으로 했다 - 쓰기 잠금 안에서 그 관측이
		//   그대로인지 다시 잰다(JudgeDropObservation). 관측한 점유자가 그 사이 finish 하면 「선점 없음」으로 지나 방금 기록된 done 과
		//   종료 사유를 dropped 로 덮는다. 바뀌었으면 아무것도 안 쓰고 거절한다(화면을 다시 보고 판정하라).
		now, gerr := t.GetItem(in.Project, in.Item)
		if gerr != nil {
			return gerr
		}
		liveHolder := ""
		switch live, lerr := t.LiveClaim(in.Project, in.Item); {
		case lerr == nil:
			liveHolder = live.SessionID
		case !errors.Is(lerr, store.ErrNotFound):
			return lerr
		}
		if v := JudgeDropObservation(it.State, holder, now.State, liveHolder); !v.OK {
			return &staleObservationError{reason: v.Reason}
		}

		// ★ 시도를 **먼저** 예약한다 — 예약 이벤트는 롤백 뒤에도 흘러서(store/store.go:346-352)
		//   아래가 통째로 죽어도 "누가 무엇을 폐기하려 했나"가 원장에 남는다.
		//   그래서 이 payload 에는 아래에서야 알게 되는 것(선점을 실제로 닫았는지)을 안 싣는다.
		t.LogEvent("web.item.drop", in.Project, "", store.ActorPayload(principal, "", map[string]any{
			"item": in.Item, "state": string(it.State),
		}))

		// ★ 선점을 **SetItemState 앞에서** 닫는다. 순서에 두 가지가 걸려 있다.
		//
		//   ⓐ ForceReleaseClaim 은 `UPDATE item SET state='open' … AND state='claimed'` 를
		//     함께 친다(store/item.go:857). 폐기를 먼저 찍고 뒤에 회수하면 방금 닫은 항목이
		//     다시 열린다.
		//   ⓑ 그런데 지금 그 되돌림은 실제로는 안 일어난다 — SetItemState 가 종료 상태에서
		//     살아 있는 선점을 스스로 반납하므로(store/item.go:562-577) 뒤에 놓인
		//     ForceReleaseClaim 은 `released_at IS NULL` 가드에 0행으로 걸려 ⓐ 의 UPDATE 에
		//     닿기 전에 NFLiveClaim 으로 빠진다. 즉 **틀린 순서가 오류도 증상도 안 낸다.**
		//     그 갈래에서 유일하게 사라지는 것이 force_reason 이고, 그래서 시험의 관측점이
		//     released_at 이 아니라 force_reason 이다(actions_test.go 의 같은 이름 시험).
		//
		// ★ 사유는 폐기 사유를 **그대로** 나른다. ForceReleaseClaim 이 빈 사유를 거절하기
		//   때문만이 아니다(store/item.go:838) — 회수 경로가 이미 사람이 친 문장을 가공 없이
		//   넘긴다(service/reclaim.go:129). 같은 컬럼에 두 경로가 다른 모양을 쓰면 나중에
		//   force_reason 을 읽는 쪽이 접두를 벗겨 가며 읽어야 한다.
		claimLine := "선점: 폐기 시점에 살아 있는 선점이 없었다."
		switch err := t.ForceReleaseClaim(in.Project, in.Item, in.Reason); {
		case err == nil:
			claimLine = "선점: 살아 있던 선점을 이 폐기와 같은 트랜잭션에서 함께 닫았다. " +
				"사유는 claim.force_reason 에도 그대로 남았다."
		case errors.Is(err, store.ErrNotFound):
			// ★ NFLiveClaim 이다. "선점이 원래 없었다"는 **정상 갈래**이지 폐기의 실패가 아니다 —
			//   열린 항목의 폐기가 이 경로에서 제일 흔하다. 여기서 올리면 큐를 정리하는 유일한
			//   화면 경로가 정확히 정상 입력에 대해 500 을 낸다.
			//   같은 모양의 흡수가 service/finish.go:373 에 있고, 거기와 달리 여기는 갈래가
			//   이 하나뿐이라 errors.As 짝이 없다.
		default:
			return err
		}

		// 닫는 쓰기는 CloseItem 하나다 - 이것이 마지막 자식이었으면 부모의 닫을 차례(item.children_closed)를 같은 트랜잭션에 넣는다.
		// 화면 폐기에는 세션 꼬리가 없으니 그 이벤트와 보드 칩이 부모 몫을 알린다(입구 web · 행위자가 이벤트에 실린다).
		if _, err := t.CloseItem(model.ItemRef{Project: in.Project, Item: in.Item}, model.ItemDropped, in.Reason,
			store.Closer{Via: store.CloseViaWeb, Actor: principal}); err != nil {
			return err
		}

		// ★ 선점을 어떻게 처리했는지는 **판단 본문**에 남긴다. 새 이벤트 종류를 만들지 않고
		//   위 payload 도 안 늘린다(그 자리는 롤백돼도 남는 시도 기록이라 결과를 못 싣는다).
		//   claim.force_reason 은 지금 어느 화면도 안 읽으므로(page.go·dashboard.gohtml 전수
		//   확인) 원장에만 두면 선점을 잃은 세션 쪽에서는 그 사실이 영영 안 보인다.
		//   판단은 이 폐기의 서사를 담는 자리이고 커밋된 사실만 담기므로 여기가 맞다.
		//
		// ★ 본문에 항목 제목을 안 붙인다. 제목은 원장에서 읽은 글이라 이미 원장의 꼴(NUL 이 `\x00` 표기)이고, 받은 사유에
		//   NUL 이 있으면 관문이 본문 전체를 한 글로 바꾸면서 제목 안의 `\x00` 를 `\\x00` 로 한 번 더 옮긴다 - 이관이 SQLite
		//   판 본문을 옮긴 값과 갈린다. 항목은 id 와 링크로 가리키고, 제목은 항목에서 읽는다.
		_, err := t.AddJudgment(model.Judgment{
			Project: in.Project, Kind: model.JudgmentDecision,
			Title: "항목 폐기: " + in.Item,
			Body: fmt.Sprintf("대시보드에서 항목을 폐기했다.\n항목: %s\n사유: %s\n%s\n%s",
				in.Item, in.Reason, claimLine, service.ActorLine(principal, "")),
			Links: []model.JudgmentLink{{TargetKind: "item", TargetID: in.Item}},
		})
		return err
	})
	if err != nil {
		h.fail(w, r, "web.item.drop", in, err)
		return
	}
	h.log.InfoContext(ctx, "항목 폐기", "route", "POST /actions/drop",
		"project", in.Project, "item", Clip(in.Item, 64))
	h.back(w, r, in, ActionDrop)
}

// formInput 은 폼을 읽어 판정까지 끝낸다. 거절이면 그 자리에서 응답하고 false 를 돌려준다.
func (h *handler) formInput(w http.ResponseWriter, r *http.Request, kind ActionKind) (ActionInput, bool) {
	if err := r.ParseForm(); err != nil {
		// 4xx 라 로그 의무는 없지만 사용자에게는 사유를 준다.
		http.Error(w, "폼을 읽지 못했다: "+Clip(err.Error(), 200), http.StatusBadRequest)
		return ActionInput{}, false
	}
	in := ActionInput{
		Kind:    kind,
		Project: strings.TrimSpace(r.PostFormValue("project")),
		Item:    strings.TrimSpace(r.PostFormValue("item")),
		Reason:  strings.TrimSpace(r.PostFormValue("reason")),
	}
	if !h.checkInput(w, r, "POST /actions/"+string(kind), &in) {
		return ActionInput{}, false
	}
	if v := JudgeAction(in); !v.OK {
		h.refuse(w, in, v)
		return ActionInput{}, false
	}
	return in, true
}

// checkInput 은 폼 값 in(구조체를 가리키는 포인터)에 쓰기 길의 입력 규칙을 건다 - api 의 요청 풀기와 같은 nulesc.Fields 다(이름
// 칸의 NUL, 어느 칸이든 깨진 UTF-8 은 거절). 값은 바꾸지 않는다 - 사유 같은 자유 글의 NUL 은 원장에 담길 때 store 의 원장 칸
// 관문이 `\x00` 표기로 옮기므로, 길이 판정(JudgeAction)은 받은 원문으로 잰다. 거절이면 그 자리에서 응답하고 false 다.
func (h *handler) checkInput(w http.ResponseWriter, r *http.Request, route string, in any) bool {
	err := nulesc.Fields(in)
	var refused *nulesc.Refusal
	switch {
	case errors.As(err, &refused) && errors.Is(err, nulesc.ErrUTF8):
		http.Error(w, fmt.Sprintf("폼 칸 %s 이 올바른 UTF-8 이 아니다.\n뒤로 가서 고쳐 다시 보내라.", refused.Pointer), http.StatusBadRequest)
		return false
	case refused != nil:
		http.Error(w, fmt.Sprintf("폼 칸 %s 에 NUL(U+0000)이 있다 - 이름 칸의 NUL 은 받지 않는다(사유 같은 자유 글의 NUL 은 \\x00 "+
			"표기로 담긴다).\n뒤로 가서 고쳐 다시 보내라.", refused.Pointer), http.StatusBadRequest)
		return false
	case err != nil:
		h.log.ErrorContext(r.Context(), "폼 값에 입력 규칙을 걸지 못했다", "route", route, "error", err.Error())
		http.Error(w, "폼을 읽지 못했다. 서버 로그의 원인 전문을 보라.", http.StatusInternalServerError)
		return false
	}
	return true
}

// refuse 는 판정 거절을 사유째로 돌려준다.
func (h *handler) refuse(w http.ResponseWriter, in ActionInput, v ActionVerdict) {
	http.Error(w, fmt.Sprintf("%s 거절: %s\n대상: %s/%s\n뒤로 가서 고쳐 다시 보내라.",
		in.Kind, v.Reason, Clip(in.Project, 64), Clip(in.Item, 200)), http.StatusBadRequest)
}

// fail 은 쓰기 실패를 원인 전문째로 남기고 사용자에게는 고칠 거리만 준다.
//
// 응답 본문에 내부 이름(SQL·드라이버 원문)을 넣지 않는다 — 원인 전문은 로그로,
// 고칠 거리는 응답으로.
func (h *handler) fail(w http.ResponseWriter, r *http.Request, kind string, in ActionInput, err error) {
	// ★ 판정한 관측이 쓰기 직전에 바뀌었다(JudgeDropObservation) - 아무것도 안 쓴 거절이고 서버 결함이 아니다(409).
	var stale *staleObservationError
	if errors.As(err, &stale) {
		h.log.WarnContext(r.Context(), "대시보드 쓰기를 거절했다(판정한 관측이 바뀌었다)",
			"route", "POST /actions/"+string(in.Kind), "project", in.Project, "item", Clip(in.Item, 64), "reason", stale.reason)
		http.Error(w, fmt.Sprintf("%s 거절: %s\n대상: %s/%s\n화면을 다시 보고 판정해라.",
			in.Kind, stale.reason, Clip(in.Project, 64), Clip(in.Item, 200)), http.StatusConflict)
		return
	}
	// ★ 회수 판정의 거절(service.CanReclaim)은 아무것도 쓰기 전의 403 이다 - 실패 이벤트도 남기지 않는다(원장 변화 0).
	var forbidden *service.ReclaimForbiddenError
	if errors.As(err, &forbidden) {
		h.log.WarnContext(r.Context(), "대시보드 회수를 거절했다(다른 계정의 세션)",
			"route", "POST /actions/"+string(in.Kind), "project", in.Project, "item", Clip(in.Item, 64))
		http.Error(w, "회수할 수 없다: "+Clip(forbidden.Reason, 300), http.StatusForbidden)
		return
	}
	h.log.ErrorContext(r.Context(), "대시보드 쓰기 실패",
		"route", "POST /actions/"+string(in.Kind),
		"project", in.Project, "item", Clip(in.Item, 64), "error", err.Error())
	h.svc.Store().LogEvent(r.Context(), kind+".fail", in.Project, "", map[string]any{
		"item": in.Item, "error": Clip(err.Error(), 400),
	})
	// "없는 대상"과 "서버 결함"은 처방이 다르다. 뭉개면 사용자가 서버를 의심한다.
	status := http.StatusInternalServerError
	msg := "쓰기에 실패했다. 서버 로그의 원인 전문을 보라."
	if errors.Is(err, store.ErrNotFound) {
		status = http.StatusNotFound
		msg = "대상이 없다: " + Clip(err.Error(), 300)
	}
	http.Error(w, msg, status)
}

// seeOther 는 303 과 함께 **상대 참조**를 Location 에 싣는다.
//
// ★ **http.Redirect 를 안 쓴다.** 그 함수는 상대 URL 을 받아도 요청 경로 기준으로
// 절대화해서 내보낸다(net/http server.go 의 olddir+url → path.Clean). 이 자리에는
// `"../?"` 라고 쓰여 있었는데 실제로 나간 값은 `"/?"` 였고, 아래 back() 의 옛 주석이
// "하위 경로에 마운트돼도 성립한다"고 적어 그 사실을 가렸다. 소스의 상대경로는
// 그 함수를 지나며 사라진다.
func (h *handler) seeOther(w http.ResponseWriter, r *http.Request, to string) {
	w.Header().Set("Location", judge.RelativeTo(r.URL.Path, to))
	w.WriteHeader(http.StatusSeeOther)
}

// back 은 화면으로 되돌린다(POST-리다이렉트-GET).
//
// ★ **뿌리를 절대경로로 말한다.** 깊이를 세는 것은 seeOther 안의 judge.RelativeTo 이고
// 이 자리는 목적지만 말한다. 앞선 판은 여기에 `"../"` 를 손으로 박았는데, 그러면
// /actions/x/y 처럼 깊이가 다른 라우트가 생길 때 조용히 틀린다.
//
// 알림은 **코드**로 넘기고 문장은 서버가 만든다(NoticeText).
func (h *handler) back(w http.ResponseWriter, r *http.Request, in ActionInput, code ActionKind) {
	q := url.Values{}
	q.Set("project", in.Project)
	q.Set("notice", string(code))
	q.Set("item", in.Item)
	h.seeOther(w, r, screen.DashboardPath+"?"+q.Encode())
}

// ─────────────────────────────────────────────────────────────────────────────
// 표시 축 — 핀·보관
//
// ★ 위의 ActionKind 셋과 **한 자리에 안 섞는다.** 그 셋은 사유를 요구하는 판정이고
// (JudgeAction 이 reasonMin 을 든다), 이 축은 사유가 없다. 섞으면 "사유가 없으면 거절"이
// 이 축 때문에 헐거워지고, 그 헐거움은 회수·폐기·줄 회수 쪽에서 터진다.
//
// ★ 이 축이 사유를 안 받는 근거: 사유가 필수인 셋은 전부 **남의 일을 뺏거나 되돌릴 수
// 없는** 것이다. 핀과 보관은 둘 다 아니다 — 내 판이고 클릭 하나로 돌아온다. 요구하면
// 원장에 의미 없는 문자열만 쌓이고 화면에는 프로젝트마다 입력칸이 붙는다.
// ─────────────────────────────────────────────────────────────────────────────

// ProjectViewInput 은 표시 축 폼에서 온 것 전부다.
type ProjectViewInput struct {
	Project string // 눌렀을 때 보고 있던 프로젝트. 돌아갈 자리다
	Target  string // 축을 바꿀 프로젝트
	Axis    string // pin · unpin · archive · unarchive
}

// projectAxes 는 허용하는 축 전부다. 목록 밖은 거절이다 —
// 화이트리스트가 아니면 오타가 조용히 아무 일도 안 하는 성공이 된다.
var projectAxes = map[string]bool{"pin": true, "unpin": true, "archive": true, "unarchive": true}

// ParseProjectAxis 는 버튼 값 "pin:<id>" 를 축과 대상으로 가른다. 순수 함수다.
//
// ★ 토글("이 프로젝트를 뒤집어라")이 아니라 **명시적 값**인 이유는 멱등이다. 화면 쓰기는
// 렌더 시각 키로 멱등을 걸고 있는데(Page.WriteKey), 토글이면 같은 키의 재전송이 상태를
// 뒤집어 그 멱등이 거짓말이 된다. pin 을 두 번 보내면 두 번 다 핀이다.
//
// ★ 첫 콜론에서만 가른다 — 프로젝트 id 는 [A-Za-z0-9._/-] 이라 콜론이 없어야 정상이지만,
// 여기서 뒤를 통째로 대상으로 두면 이상한 id 가 "없는 프로젝트"로 정확히 거절된다.
// 뒤에서 또 자르면 엉뚱한 프로젝트에 맞을 수 있다.
func ParseProjectAxis(raw string) (axis, target string) {
	a, t, ok := strings.Cut(strings.TrimSpace(raw), ":")
	if !ok || a == "" || t == "" {
		return "", ""
	}
	return a, t
}

// JudgeProjectView 는 표시 축 요청이 성립하는지 판정한다. 순수 함수다.
// known 은 등록된 프로젝트 id 전부다.
func JudgeProjectView(in ProjectViewInput, known []string) ActionVerdict {
	if strings.TrimSpace(in.Project) == "" {
		return ActionVerdict{Reason: "돌아갈 프로젝트가 비었다 — 폼의 project 필드가 안 왔다"}
	}
	if strings.TrimSpace(in.Axis) == "" {
		return ActionVerdict{Reason: "축이 비었다 — 버튼 값이 pin:<id> 꼴이어야 한다"}
	}
	if !projectAxes[in.Axis] {
		return ActionVerdict{Reason: fmt.Sprintf("모르는 축 %q — pin·unpin·archive·unarchive 넷뿐이다",
			Clip(in.Axis, 32))}
	}
	if strings.TrimSpace(in.Target) == "" {
		return ActionVerdict{Reason: "대상 프로젝트가 비었다"}
	}
	for _, k := range known {
		if k == in.Target {
			return ActionVerdict{OK: true, Reason: "등록된 프로젝트다"}
		}
	}
	return ActionVerdict{Reason: fmt.Sprintf("프로젝트 %q 가 등록돼 있지 않다", Clip(in.Target, 64))}
}

// projectView 는 표시 축을 바꾼다. 사유가 없으므로 formInput 을 안 탄다.
//
// ★ 관리자만 한다. 핀 · 보관은 프로젝트 행 하나에 걸리고 그 행은 모든 계정의 프로젝트 줄이 함께 읽는다 - 한 회원의 클릭이 남의
// 화면에서 프로젝트를 빼거나 되살린다. 핀이 보관을 풀므로 네 축을 한꺼번에 막는다(보관만 막으면 핀이 풀기의 뒷문이 된다).
// 판정은 API 의 프로젝트 지우기와 같은 주체 축(auth.Principal.Admin)이다.
func (h *handler) projectView(w http.ResponseWriter, r *http.Request) {
	principal, _ := auth.FromContext(r.Context())
	if !principal.Admin() {
		http.Error(w, "핀 · 보관은 관리자만 바꾼다 - 프로젝트 줄은 모든 계정이 함께 본다.", http.StatusForbidden)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "폼을 읽지 못했다: "+Clip(err.Error(), 200), http.StatusBadRequest)
		return
	}
	axis, target := ParseProjectAxis(r.PostFormValue("axis"))
	in := ProjectViewInput{
		Project: strings.TrimSpace(r.PostFormValue("project")),
		Target:  target,
		Axis:    axis,
	}
	if !h.checkInput(w, r, "POST /actions/project-view", &in) {
		return
	}

	ctx := r.Context()
	st := h.svc.Store()
	projects, err := st.ListProjects(ctx)
	if err != nil {
		h.log.ErrorContext(ctx, "프로젝트 목록 조회 실패",
			"route", "POST /actions/project-view", "error", err.Error())
		http.Error(w, "프로젝트 목록을 읽지 못했다. 잠시 뒤 다시 하라.", http.StatusInternalServerError)
		return
	}
	known := make([]string, 0, len(projects))
	for _, p := range projects {
		known = append(known, p.ID)
	}
	if v := JudgeProjectView(in, known); !v.OK {
		http.Error(w, fmt.Sprintf("표시 축 거절: %s\n대상: %s\n뒤로 가서 다시 하라.",
			v.Reason, Clip(in.Target, 64)), http.StatusBadRequest)
		return
	}

	// 지금 값을 읽어 바꿀 축 하나만 갈아 끼운다 — 다른 축을 덮지 않는다.
	//
	// ★ 읽기(GetProject)와 쓰기(SetProjectView)를 **같은 Tx 안**에서 한다. store/project.go:167-172
	// 의 SetProjectView 계약이 그것을 명시로 요구한다 — "한 축만 바꾸고 싶으면 이 함수를
	// 부르기 전에 같은 Tx 안에서 GetProject 로 다른 축의 현재 값을 읽어 그대로 함께 실어야
	// 한다." 예전엔 이 둘을 별도 트랜잭션(st.GetProject · st.SetProjectView)으로 불렀다 —
	// 읽기와 쓰기 사이에 다른 클릭(이 저장소는 20~30 동시 세션이 돈다)이 끼면 그 클릭이
	// 정한 축이 이 쓰기의 SetProjectView 에 조용히 덮여 사라졌다. 손실은 작지만(표시 축,
	// 클릭 하나로 복구) 주석이 참이 아닌 불변을 서술한 채로 남는 것이 더 큰 문제였다
	// (최종 리뷰 Important-1). 원자성 자체를 재는 경합 시험은 안 만든다 — 비싸고, 여기서
	// 잠그려는 것은 "같은 Tx 를 쓰는가"라는 구조이지 SQLite 잠금 타이밍이 아니다.
	now := h.now()
	err = st.Tx(ctx, func(t *store.Tx) error {
		// ★ 관리자 판정을 쓰기 Tx 안에서 지금 주체로 다시 잰다(store.Tx.RequireActor) - 위의 판정은 요청 때의 것이라, 그사이 강등 ·
		//   로그아웃 · 끄기가 커밋됐으면 이 쓰기는 아무것도 안 바꾼다.
		if _, err := t.RequireActor(store.Actor{Principal: principal, Permit: auth.RequireAdmin}, h.now()); err != nil {
			return err
		}
		cur, err := t.GetProject(in.Target)
		if err != nil {
			return err
		}
		pinned, archived := cur.PinnedAt, cur.ArchivedAt
		switch in.Axis {
		case "pin":
			pinned = now
			// ★ 핀과 보관은 함께 설 수 없다. 핀은 "줄에 남긴다"이고 보관은 "줄에서 뺀다"라
			//   둘 다 켜지면 화면이 둘 중 하나를 말없이 이긴다. 핀을 찍으면 보관이 풀린다.
			archived = time.Time{}
		case "unpin":
			pinned = time.Time{}
		case "archive":
			archived = now
			pinned = time.Time{}
		case "unarchive":
			archived = time.Time{}
		}
		return t.SetProjectView(in.Target, pinned, archived)
	})
	if err != nil {
		// ★ "없는 대상"과 "서버 결함"은 처방이 다르다(h.fail 의 같은 규율). GetProject·
		// SetProjectView 둘 다 실패하면 store.NotFoundError 를 낸다(둘 다 notFound(NFProject,…)
		// 로 보낸다) — JudgeProjectView 가 이미 known 목록으로 존재를 확인했으므로 여기서
		// 나는 NotFound 는 그 확인과 이 Tx 사이에 프로젝트가 지워진 경합뿐이다. 클라이언트가
		// 들고 있던 목록이 낡았다는 뜻이라 400 이 맞다 — 서버 결함이 아니다.
		var refused *auth.ScreenRefusedError
		if errors.As(err, &refused) || errors.Is(err, auth.ErrActorGone) {
			http.Error(w, "핀 · 보관은 관리자만 바꾼다 - 요청을 받은 뒤 관리자가 아니게 됐거나 로그인이 끝났다.", http.StatusForbidden)
			return
		}
		var nf *store.NotFoundError
		if errors.As(err, &nf) {
			h.log.ErrorContext(ctx, "프로젝트 조회 실패",
				"route", "POST /actions/project-view", "project", Clip(in.Target, 64), "error", err.Error())
			http.Error(w, "프로젝트를 읽지 못했다: "+Clip(err.Error(), 200), http.StatusBadRequest)
			return
		}
		h.log.ErrorContext(ctx, "표시 축 갱신 실패",
			"route", "POST /actions/project-view", "project", Clip(in.Target, 64), "error", err.Error())
		http.Error(w, "표시 축을 바꾸지 못했다.", http.StatusInternalServerError)
		return
	}
	// ★ 누가 바꿨는지를 싣는다(store.ActorPayload - 다른 쓰기 이벤트와 같은 칸). 관리자가 여럿이면 축만으로는 누가 보관했는지
	//   원장이 말하지 못한다.
	st.LogEvent(ctx, "web.project.view", in.Target, "", store.ActorPayload(principal, "", map[string]any{"axis": in.Axis}))
	h.log.InfoContext(ctx, "프로젝트 표시 축", "route", "POST /actions/project-view",
		"project", Clip(in.Target, 64), "axis", in.Axis)

	h.seeOther(w, r, ProjectViewReturn(r.PostFormValue("back"), in))
}

// ProjectViewReturn 은 표시 축 쓰기가 성공한 뒤 돌아갈 자리다(뿌리 기준 절대경로 - 깊이는 seeOther 가 센다). 순수 함수다.
//
// ★ back 이 정확히 "admin" 일 때만 관리 화면(/admin)이고, 그 밖의 값은 전부 대시보드다. 폼 값을 목적지로 쓰지 않는다 - 쓰면
// 링크 하나로 남의 사이트로 보내는 열린 리다이렉트가 된다. 갈래를 늘릴 때는 이 한 자리에 이름을 더한다.
//
// ★ notice 코드로 축 이름 자체(pin/unpin/archive/unarchive)를 싣는다 — "project-view"
// 라는 코드를 실었었는데 NoticeText 의 고정 목록에 그 이름이 없어 default 로 빠져
// 빈 문장이 됐다(리뷰 Minor-5, 실측). item 도 함께 실어 대상을 문장에 담는다
// (drop/reclaim 등 다른 쓰기의 back() 과 같은 모양). 관리 화면에는 보던 프로젝트가 없어 project 를 안 싣는다.
func ProjectViewReturn(back string, in ProjectViewInput) string {
	q := url.Values{}
	q.Set("notice", in.Axis)
	q.Set("item", in.Target)
	if back == "admin" {
		return "/admin?" + q.Encode()
	}
	q.Set("project", in.Project)
	return screen.DashboardPath + "?" + q.Encode()
}
