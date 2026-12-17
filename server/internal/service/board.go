package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 보드 — "지금 누가 무엇을 만지고 있나".
//
// ★ 이 파일은 "죽었다"를 만들지 않는다. 신호 넷의 시각을 그대로 담고 나이 계산은 표시 계층 몫이다.
// 불리언을 만드는 순간 그것이 회수·회피·탈락 셋의 상류가 되고, 그 판정은 실측에서 두 번 틀렸다 —
// 죽었다고 판정한 세션이 그 뒤 6커밋을 랜딩했고, 419분 무갱신으로 표시된 세션이 실제로는 17초 전이었다.

// BoardOptions 는 보드 조회의 선택 인자다.
type BoardOptions struct {
	// Window 는 "이 구간 안에 신호가 있었나"로 자르는 지점이다. 0 이면 DefaultLiveWindow.
	// **생존 판정이 아니다** — 결과에는 각 신호의 시각이 그대로 실린다.
	Window time.Duration
	// Self 는 요청한 세션 id 다. 표시 전용이고 **어떤 배제 판정에도 안 쓴다**.
	//
	// ★ 예외가 하나 있고 **보호하는 방향뿐이다**: 워크트리가 사라진 카드를 서버가 닫을 때
	//   요청한 카드 자신은 안 닫는다(judge.MayCloseGoneCard — 지금 부르고 있다는 것이 그 카드가
	//   살아 있다는 관측이다). 이 값이 무엇을 **빼거나 닫는** 쪽으로 쓰이는 자리는 여전히 없다.
	Self string
	// IncludeQueue 는 열린 항목을 함께 낸다.
	IncludeQueue bool
	// IncludeNotes 는 막힘·요청 판단을 함께 낸다.
	IncludeNotes bool
	// NoteLimit 는 IncludeNotes 일 때 종류별로 가져올 판단 수다. 0 이면 20.
	NoteLimit int
	// Workspace 는 **멤버 프로젝트의 요약을 함께** 낸다(기본 false).
	//
	// ★ 기본값을 안 바꾼다. 루트 세션의 첫 board 가 멤버 수만큼 길어지면 아무도 안 읽고,
	//   무엇보다 fd-pickup 스킬의 첫 호출이 board 라 기본값이 바뀌면 **단일 레포 프로젝트
	//   전건의 화면이 바뀐다**. 배너의 「워크스페이스 N 멤버」 한 줄은 이 옵션과 무관하게
	//   언제나 나간다 — 그 한 줄이 "여기 더 있다"를 말하는 자리다.
	Workspace bool
}

// SessionCard 는 세션 하나의 보드 표시분이다.
//
// BranchKnown·AheadKnown 이 있는 이유: 둘 다 0값이 유효한 값이라
// **"못 읽었다"와 "0이다"가 구분되지 않기 때문이다.** 그 구분이 없으면
// git 이 죽은 화면과 브랜치가 main 과 같은 화면이 똑같이 보인다.
type SessionCard struct {
	View        model.SessionView `json:"view"`
	BranchKnown bool              `json:"branch_known"`
	AheadKnown  bool              `json:"ahead_known"`
	DeriveError string            `json:"derive_error,omitempty"`
	IsSelf      bool              `json:"is_self"`
	// SameOwner 는 부른 카드(Self)와 같은 대화의 다른 카드이고 그 선점의 주인이 부른 주체라는 표지다(store.ConversationClaims - 지목
	// 연산의 주인 판정과 같은 함수). 그 카드의 선점은 부른 카드에서 finish · leave 할 수 있다. 표시 전용이다(IsSelf 와 같다).
	SameOwner bool `json:"same_owner,omitempty"`
	// Observing 는 이 카드의 git 축 중 하나 이상이 아직 첫 읽기 중이라는 뜻이다(화면의 기다림
	// 상한을 넘어 뒤에서 이어진다). 그동안 경로가 비어 있어도 「안 막는다」가 아니라 「모른다」다.
	Observing bool `json:"observing,omitempty"`
	// WorktreeGoneOnServer 는 이 카드의 워크트리가 **서버에서** 사라졌다는 근거 문장이다(git 목록에도 없고 디스크에도 없다 -
	// gone_worktree.go). 서버는 이것으로 카드를 닫지 않는다 - 서버의 관측이지 그 기기의 관측이 아니다. 끝났으면 그 세션이 fd close
	// 로 닫는다. 이 표시가 있으면 미커밋 두 축을 안 읽는다(반드시 실패하고 원인이 이 문장이다).
	WorktreeGoneOnServer string `json:"worktree_gone_on_server,omitempty"`
	// ClaimRefs 는 이 카드가 지금 쥔 선점의 항목 · 부모 좌표다 - 같은 일의 갈래 **표지**(judge.SameWorkNote)의 재료이고 겹침에는 안
	// 쓴다. 겹침을 재는 쪽(pick · amend 는 서버, board 꼬리는 MCP)이 judge.LiveSession.Claims 로 넘긴다. ★ 좌표는 **직렬화 전에** 요청
	// 세션의 열람 범위(readScope)를 건다 - 범위 밖이거나 범위를 못 잰 선점은 싣지 않고, 세션 없는 요청에는 칸이 없다. 옛 서버 응답에도
	// 없다 - 그때 표지만 빠지고 겹침은 같다.
	ClaimRefs []model.ClaimRef `json:"claim_refs,omitempty"`
	// Obs 는 이 카드의 git 몫을 관측 리더가 답했을 때 그 기기 몫 상태다(신선 · 조용함 · 미확인 - obs_reader.go). 마운트가 답한 카드 ·
	// 옛 서버 응답에는 없다.
	Obs *model.ObsFreshness `json:"obs,omitempty"`
}

// markSameOwner 는 부른 카드 self 와 같은 대화의 다른 카드 가운데 그 선점의 주인이 부른 주체인 카드에 SameOwner 를 단다(배너의 같은 대화
// 선점과 같은 읽기 - store.ConversationClaims). 부른 카드가 없으면 안 읽는다. 못 읽었으면 표지를 안 달고 그 사실을 파생 실패로 남긴다.
func (s *Service) markSameOwner(ctx context.Context, self string, cards []SessionCard, d *derive) {
	if self == "" {
		return
	}
	conv, err := s.st.ConversationClaims(ctx, self, store.OwnerAuthOf(principalOf(ctx)))
	if err != nil {
		s.failQuery(ctx, d, "conversation-claims", err)
		return
	}
	mine := map[string]bool{}
	for _, c := range conv {
		mine[c.Card] = true
	}
	for i := range cards {
		cards[i].SameOwner = mine[cards[i].View.Session.ID]
	}
}

// splitCardsOf 는 카드에서 갈림 탐지 입력을 뽑는다.
//
// judge 가 SessionCard 를 직접 받지 않는 이유: 그러면 판정 계층이 표시 계층의
// 구조체에 묶이고, SessionCard 에 필드를 더할 때마다 judge 가 다시 컴파일된다.
func splitCardsOf(cards []SessionCard) []judge.SplitCard {
	out := make([]judge.SplitCard, 0, len(cards))
	for _, c := range cards {
		out = append(out, judge.SplitCard{
			SessionID:   c.View.Session.ID,
			MachineID:   c.View.Session.MachineID,
			Worktree:    c.View.Session.Worktree,
			CCSessionID: c.View.Session.CCSessionID,
		})
	}
	return out
}

// AckReach 는 처방 확인율이 지금 무엇을 재고 있는지다.
// Emitted 와 Reachable 이 크게 다르면 그 격차의 사유는 둘이다 — **판단을 아예 안 남긴
// 대화**, 그리고 **판단을 쓸 이유가 없던 대화**(land 만 하고 떠난 경우. 아래 ★).
// 카드 갈림은 더는 사유가 아니다 — 2026-08-08 부터 대화 단위로 세어 접힌다.
//
// ★ **세 값 다 대화 단위다 — 카드도 키도 안 본다.** 한 대화(machine + cc_session_id)가
// 카드 여럿으로 갈려도 한 번 센다. 카드로 세던 판이 **갈림**을 규율로 착각하게 만들었고,
// 그 갈림은 워크트리 이동이 만드는 것이라 이 레포의 규율을 지킬수록 심해졌다
// (store/prescribe_reach.go 의 ★ 참조. 카드 3중키는 설계이고 안 바뀐다).
// **키별 확인율은 여전히 여기서 안 나온다** — 설계 §10 이 인용하는 "overlap 0/31" 같은
// 수치는 사람이 따로 잰 값이고 이 구조체가 낸 것이 아니다. 그 구분을 놓치면 §10 의 수치를
// 이 필드로 재현하려다 다른 값을 얻는다.
// 그리고 `Reachable` 에는 조건이 하나 더 붙는다 — 그 대화의 **어느 카드든 `judgment` 행이
// 있어야 한다**(store/prescribe_reach.go 의 `judged`). 셋을 같은 모양으로 읽으면 안 된다.
//
// ★ **여기 있던 축의 뒤집힘은 2026-08-09 에 고쳐졌다.** 원래 이 자리는 "ack 을 남기는
// 경로는 판단을 쓰는 쪽(note·finish)뿐이고 `land` 는 그 통로를 안 지난다"였고, 그래서
// 행동이 `land()` 인 처방을 **정확히 따르고** 판단을 안 남긴 대화가 `Emitted` 에만 들어가
// **`Reachable` 에서 통째로 빠졌다**(관측에서 사라졌다). 지금은 land 가 자기가 응답한
// `lane-turn:<행>` 을 닫는다(service/prescribe.go 의 ackLaneTurn).
//
// ★ **그래도 `Reachable` 의 조건은 안 바뀌었다.** 저쪽은 여전히 그 대화의 어느 카드든
// `judgment` 행이 있어야 분모에 든다(store/prescribe_reach.go 의 `judged`) — land 만 하고
// 판단을 하나도 안 남긴 대화는 **ack 은 남기면서 분모에는 안 든다.** 위 격차의 둘째 사유는
// 이제 "통로가 없다"가 아니라 "분모의 조건이 판단이다"이고, 둘은 다른 것이다.
//
// ★ 그리고 **구간이 둘이다.** 전 역사만 내면 Emitted 가 단조 증가해, 갈림의 원인을
// 고쳐도 이미 갈린 옛 카드가 분모에 영영 남는다 — 두 수의 차이가 회복되지 않으니
// "지금 규율이 나아졌나"를 물을 수 없다(§10 이 요구한 재측정이 그 물음이다).
// 최근 벌만 내면 반대로 표본이 얇아 노이즈가 된다. 그래서 둘을 나란히 낸다.
type AckReach struct {
	// AllTime 은 프로젝트 전 역사다. 추세로만 읽어라 — 분모가 단조 증가한다.
	AllTime AckCounts `json:"all_time"`
	// Recent 는 Window 안의 벌이다. "지금 규율"을 묻는 쪽은 이것이다.
	Recent AckCounts `json:"recent"`
	// Window 는 Recent 가 자른 폭이다. **값으로 낸다** — 표면이 어느 구간의 수인지
	// 문장에 적어야 하고, 여기 없으면 렌더러가 24시간을 문자열로 박게 된다.
	Window time.Duration `json:"recent_window"`
}

// AckCounts 는 **한 구간**의 세 수다.
//
// ★ JSON 모양이 바뀐 자리다. 옛 `ack_reach` 는 세 수를 최상위에 평탄하게 냈고
// (`ack_reach.emitted`), 지금은 구간 아래로 들어간다(`ack_reach.all_time.emitted`).
// 평탄한 채로 최근 벌만 덧붙이는 길도 있었지만 그러면 **구간 라벨이 없는 수**가 그대로
// 남는다 — 그 이름 없음이 이 항목이 고치려던 결함 자체다.
//
// ★★ **이 모양 변경은 확인율을 통째로 침묵시키는 조건을 하나 만들었다 — 실물로 났다.**
// 앞선 판은 이 자리에 "이 저장소 안에 그 키를 읽는 비-Go 소비자는 없다(표면은
// dashboard.json 하나이고 렌더러를 같이 고쳤다)"고 적어 그 위험을 기각했다. **그 반증이
// 틀렸다.** 위험은 비-Go 소비자가 아니라 **Go 클라이언트의 버전 스큐**다 — 옛 CLI 가 새
// 서버의 JSON 을 읽으면 최상위 `emitted` 가 없어 값 타입이 영값으로 채워지고, 렌더러
// 게이트(mcpsrv/render.go 의 `r.AllTime.Emitted > 0`)가 확인율 두 줄을 통째로 접는다.
// 값 타입에서는 **부재와 영값이 같기 때문**이다.
//
//	즉 **`fd status` 에 확인율 두 줄이 안 보이는 것은 "발화 0" 이 아닐 수 있다.**
//	클라이언트가 서버보다 옛 판이라는 뜻일 수 있고, 그 둘은 화면에서 구별되지 않는다.
//	해소는 Claude Code 재시작이다 — 런처가 CLI 를 새 판으로 다시 만든다.
//	실측(2026-08-08): 13:05 컨테이너 0.12.0 기동 직후 침묵 시작 → 13:13 재시작 →
//	두 줄이 곧바로 복구. **스큐 창 8분.**
//
// 그 창을 더 좁히는 길 둘 — 필드를 `*AckCounts` 로 바꿔 부재를 nil 로 받기, 렌더러가 세 수
// 전부 0이면 "발화 0"이 아니라 "못 읽었다"를 말하기 — 은 **일부러 안 갔다.** 창이 짧고
// 해소가 확정적이며, 버전 스큐 자체는 이미 표면에 있다(cmd/fd/offline.go 의 `SkewBanner`).
// 같은 모양의 필드가 늘 때마다 nil 갈래를 하나씩 더하는 대신 그 배너 한 자리에서 다루는
// 쪽을 골랐다. **되돌리는 조건**: 이 침묵이 배너로 안 잡히는 실물 사례가 나오면 그때
// 포인터 갈래가 값을 얻는다.
type AckCounts struct {
	Emitted   int `json:"emitted"`
	Reachable int `json:"reachable"`
	Acked     int `json:"acked"`
}

// BoardSubprojects 는 보드의 갈래 축이다: 열린 · 진행 중 카드마다의 갈래(Cards - 진행 중 카드는 open_items 에 없어도 여기 있다)와
// 갈래 집계(서브 프로젝트 한 장과 같은 함수 tallyBranches).
type BoardSubprojects struct {
	Cards map[string]judge.SubprojectAttach `json:"cards"`
	SubprojectBranches
}

// BoardView 는 보드 한 장이다.
type BoardView struct {
	Project  model.Project `json:"project"`
	At       time.Time     `json:"at"`
	Window   time.Duration `json:"window"`
	Sessions []SessionCard `json:"sessions"`
	// Splits 는 워크트리 정규화가 안 돈 흔적이다. **비어 있는 것이 정상**이고,
	// 하나라도 있으면 그 카드를 연 클라이언트가 4de4b21 이전 판이라는 뜻이다.
	//
	// ★ git 을 못 읽어도 이 축이 **완전히 죽지는 않는다** — judge 가 카드 경로에서
	//   관례 루트(.flightdeck/worktrees/<이름>)를 되읽기 때문이다. 다만 근거가 그것뿐이라
	//   판정 범위가 좁아지고, 그 사실은 Failures 의 `split-detect` 축에 남는다.
	//   침묵과 "갈림 없음"을 구분해야 한다.
	Splits []judge.SplitReport `json:"splits,omitempty"`
	// AckReach 는 detail 꼬리 전용이다. nil 이면 이 조회가 안 돌았다는 뜻이다.
	AckReach  *AckReach    `json:"ack_reach,omitempty"`
	OpenItems []model.Item `json:"open_items,omitempty"`
	// OpenMarks 는 OpenItems 의 표지다(항목 id → 개정 번호 · 열, 같은 스냅숏). 칸반 목록의 끌어 옮기기가 사람 동작(/act)의 기대값으로
	// 그대로 보낸다 - 클릭 뒤 새로 읽은 표지로 대신 채우지 않는다(그러면 사람이 본 것과 다른 카드를 옮긴다).
	OpenMarks map[string]board.Mark `json:"open_marks,omitempty"`
	// OpenReceivers 는 OpenItems 가운데 열린 물은 차례 카드의 받을 세션 칸이다(항목 id → board.Receiver, 그 밖의 카드는 키가 없다). 표지
	// (OpenMarks)와 다른 읽기(표시 전용)라 따로 둔다 - 표지는 끌어 옮기기의 기대값이다. 칸째 없으면 안 물었거나 못 읽었다(Failures 의
	// receiver).
	OpenReceivers map[string]*board.Receiver `json:"open_receivers,omitempty"`
	// ReceiverWaits 는 OpenItems 가운데 받을 세션 없는 카드의 답 대기 집계다(IncludeQueue 일 때만 - 칸반 머리와 같은 칸 · 같은 함수). 칸이
	// 없으면 안 물었거나 못 읽었다(Failures 의 receiver) - 「답 대기 0」이라는 뜻이 아니다.
	ReceiverWaits *ReceiverWaits `json:"receiver_waits,omitempty"`
	// OpenFamilies 는 OpenItems 중 자식이 있는 카드의 자식 셈이다(항목 id → 열린 수 · 전체, 같은 스냅숏). 보드가 「닫을 차례」 칩(열린
	// 부모 && 전체 > 0 && 열린 0)을 그린다. 자식 없는 카드는 없다 - 칸째 없으면 옛 서버거나 셈을 못 읽었다(Failures 의 family).
	OpenFamilies map[string]model.ChildCount `json:"open_families,omitempty"`
	// Subprojects 는 갈래 축이다(IncludeQueue 일 때만, OpenItems 와 같은 스냅숏). nil 이면 안 물었거나 그 축을 못 읽었다(Failures 의
	// subproject) - 「모른다」지 「갈래 없음」이 아니다. 있으면 cards 가 비어도 `{}` 다.
	Subprojects *BoardSubprojects `json:"subprojects,omitempty"`
	// SubprojectHealth 는 서브 프로젝트 낡음의 기본 브랜치 몫이다(IncludeQueue 이고 정의가 있을 때만, 같은 스냅숏의 정의 · 기준 ·
	// 선점과 화면 자리 git - 옮김 제안은 안 짓는다). 칸이 없으면 정의가 없거나 옛 서버다 - 「낡음 0」이라는 뜻이 아니다.
	SubprojectHealth *SubprojectHealth    `json:"subproject_health,omitempty"`
	Blocked          []model.Judgment     `json:"blocked,omitempty"`
	Asks             []model.Judgment     `json:"asks,omitempty"`
	Held             []model.ResourceHold `json:"held,omitempty"`
	// Lane 은 랜딩 줄이다. **nil 과 빈 값을 구분한다** — nil 은 이 조회가 레인을 안 읽었다는
	// 뜻이고, Entries 가 빈 슬라이스인 것은 질의는 돌았는데 아무도 안 섰다는 뜻이다(LaneView 주석).
	Lane *LaneView `json:"lane,omitempty"`
	// OutOfWindow 는 창 밖이라 카드가 안 나간 세션 수다. **화면이 반드시 말한다** —
	// 침묵하면 "그런 세션이 없다"와 "안 보여 준다"가 구분되지 않는다.
	OutOfWindow int `json:"out_of_window,omitempty"`
	// OldestOutside 는 창 밖 세션 중 가장 오래된 마지막 신호 시각이다.
	OldestOutside time.Time `json:"oldest_outside,omitempty"`
	// OutsideClaims 는 **창 밖인데 선점을 든 세션**이다. 화면 ①이 선점을 필터로 쓰면서
	// 창은 안 걸기 때문에 필요하다 — 창을 함께 걸면 회수가 가장 필요한 카드(오래 조용한데
	// 항목을 쥔 세션)가 먼저 사라진다. 실측: 마지막 활동 709분 전인 세션이 항목 하나를
	// 12시간째 쥐고 있었다.
	//
	// ★ **아무것도 안 거른다.** Sessions·OutOfWindow 는 그대로다. OutOfWindow · OldestOutside 와
	// 같은 질의 묶음(store.SummarizeOutside, 읽기 트랜잭션 하나)이 내고 git 호출은 없다.
	//
	// ★ 카드가 아니라 **원시 뷰**다. git 파생(브랜치·ahead·미커밋)이 안 붙어 있다 —
	// 파생은 카드당 git 호출 2~5회고(미커밋 규모가 조건 없이 붙어 하한도 올랐다) 캐시가
	// 없어서, 창 밖까지 파생하면 세션 수만큼 터진다.
	// 표시 계층이 이 사실을 말해야 한다: 이 줄은 "무엇이 잠겼나"만 답하고 파생 축은 모른다.
	OutsideClaims []model.SessionView `json:"outside_claims,omitempty"`
	// HolderEnds 는 선점을 든 카드(Sessions · OutsideClaims)의 세션 id → 그 카드를 쥔 대화의 끝 관측이다(표시 전용 - judge.EndView). 요청
	// 주체의 범위(endSeesOf - 기기 토큰은 같은 계정 · 기기, 화면은 회수할 수 있는 카드) 안 카드만 키가 있다 - 범위 밖 카드와 볼 수 없는 주체(공용 토큰 · 무인증)에는 칸이 없다.
	// 못 읽었으면 칸이 없고 파생 실패(holder-end)가 남는다. 옛 서버 응답에도 없다(그때 줄이 안 나갈 뿐 판정은 같다).
	HolderEnds map[string]judge.EndView `json:"holder_ends,omitempty"`
	// Workspace 는 이 프로젝트가 속한 워크스페이스의 명부다. 제로값이면 단일 레포다.
	// **배너 한 줄(「워크스페이스 N 멤버」)이 이 값에서 나오고, 그 줄은 옵션과 무관하게
	// 언제나 나간다** — 없는 것을 없다고 말하는 것과, 있는 것을 안 보여 주면서 말도 안
	// 하는 것은 다르다.
	Workspace judge.Roster `json:"workspace,omitzero"`
	// Roster 는 **이 프로젝트가 커밋한 명부가 캐시와 갈린 사실**이다(뺀 줄 · 꼴을 통째로 못
	// 읽어 낡은 캐시). 깨끗하면 nil 이고, git 이 그 파일을 못 내준 순간에도 nil 이다(모르는 것). 배너가 Workspace 와 **함께** 이 줄을 낸다 — 명부를 통째로
	// 못 읽으면 배너는 옛 캐시로 떠서 정상처럼 보이고, 첫 명부부터 못 읽었으면 배너 자체가
	// 없다. 두 경우 다 이 값이 유일한 표시다(service.RosterHealth).
	Roster *RosterHealth `json:"roster,omitempty"`
	// Members 는 BoardOptions.Workspace 일 때만 채워지는 멤버별 한 줄 요약이다.
	// nil 과 빈 슬라이스를 가른다 — nil 은 "안 물었다", 빈 것은 "물었는데 멤버가 없다".
	Members []MemberSummary `json:"members,omitempty"`
	// MembersOmitted 는 상한을 넘어 안 낸 멤버 수다. **조용히 자르지 않는다.**
	MembersOmitted int `json:"members_omitted,omitempty"`
	// SiblingLive 는 **형제 프로젝트의 살아 있는 세션**이다 — 겹침 판정 전용이고
	// 카드로는 안 나간다.
	//
	// ★★ **왜 카드가 아닌가.** 이 목록의 유일한 소비자는 겹침(judge.OverlapsWithLive)이고,
	// 카드로 내면 루트 보드가 멤버 수만큼 길어진다(그 화면은 Members 의 한 줄 요약이 낸다).
	// 그런데 겹침은 **길이와 무관하게** 필요하다: 같은 파일을 두 레포 좌표에서 만지는 것이
	// 이 배치의 가장 흔한 사고이고, 그것을 못 보면 이 도구의 존재 이유가 사라진다.
	//
	// ★ 경로는 **이 프로젝트의 좌표로 옮겨져 있다**(judge.Roster.PathAsSeenFrom).
	// 옮길 수 없는 경로(다른 멤버의 파일)는 아예 안 실린다 — 억지로 문자열을 맞추면
	// 서로 무관한 두 레포의 같은 상대경로가 겹침으로 뜨고, 그 오탐이 축 전체를 죽인다.
	//
	// ★ Delta 는 비어 있다. 규모는 저장소 파생이라 카드당 호출 2~5회인데, 형제까지
	// 파생하면 보드 한 번이 저장소를 수십 번 친다 — 겹침의 본체는 «누가 무엇을 만지나»이고
	// 규모는 정렬용 부가 정보다(SortOverlapsBySize 가 못 읽은 것을 맨 위로 올린다).
	SiblingLive []judge.LiveSession `json:"sibling_live,omitempty"`
	Derived
	// Notify 는 IncludeNotes 일 때 주체 계정의 미확인 알림 셈이다(꼬리 한 줄 - 알림 표면을 못 쓰는 주체면 칸이 없다).
	Notify *NotifyTail `json:"notify,omitempty"`
}

// MemberSummary 는 멤버 프로젝트 하나의 한 줄 요약이다.
//
// ★ **git 파생이 없다.** 세션 카드 하나에 붙는 파생은 저장소 호출 2~5회고 캐시가 없어서,
// 멤버 19개에 그것을 돌리면 보드 한 번이 저장소를 백 번 친다. 이 줄이 답하는 질문은
// 「지금 어느 레포가 붐비나」이고 그 답에는 브랜치가 필요 없다 — 필요해지면 그 멤버를
// `board(project:)` 로 따로 열면 된다(그쪽은 지금까지의 보드 전부를 낸다).
//
// ★ 못 읽은 축은 Detail 에 남긴다. 수를 0으로 접으면 「조용한 레포」와 「못 센 레포」가
// 화면에서 같아진다 — 이 파일이 OutOfWindow·Splits 에서 이미 두 번 지킨 규율이다.
type MemberSummary struct {
	Project string `json:"project"`
	// Sessions 는 **창 안에** 신호가 있던 세션 수다(생존 판정이 아니다 — 표시 구간이다).
	Sessions int `json:"sessions"`
	// Claims 는 그 세션들이 쥔 선점 수다. 창 밖 세션의 선점은 여기 안 센다 —
	// 그 축은 자기 프로젝트 보드의 OutsideClaims 가 이름으로 낸다.
	Claims    int      `json:"claims"`
	OpenItems int      `json:"open_items"`
	Held      []string `json:"held,omitempty"` // 잡고 있는 자원 이름
	Detail    string   `json:"detail,omitempty"`
}

// boardFamiliesUnreadDetail 은 보드의 자식 셈(칩 재료)을 못 읽었을 때의 파생 실패 상세다 - 고정 문구다(같은 일의 갈래 표지의 상세와 같은
// 규율: 질의 오류의 원문은 응답에 싣지 않고 서버 기록에만 남긴다).
const boardFamiliesUnreadDetail = "자식 셈을 못 읽어 닫을 차례 칩 칸을 뺐다 - 목록 · 표지는 그대로다"

// Board 는 살아 있는 세션과 그들이 만지는 경로를 낸다.
//
// git 파생이 통째로 실패해도 **응답은 낸다**. 조정(누가 살아 있나·누가 무엇을 선점했나)은
// DB 만으로 완결되고, 그것이 이 도구의 존재 이유이기 때문이다.
// 다만 침묵하지 않는다 — Freshness.Stale 과 Failures 가 "이 값은 못 읽었다"를 표면에 낸다.
func (s *Service) Board(ctx context.Context, project string, opt BoardOptions) (BoardView, error) {
	now := s.now()
	d := &derive{}

	// ★ 워크스페이스 관문 — 남의 프로젝트 보드를 읽는 것도 경계를 넘는 일이다.
	//   읽기만 열어 두면 「board 는 되는데 pick 은 안 된다」가 되어 규칙이 도구마다
	//   다른 것으로 읽힌다(service/workspace.go 의 GateTargetProject).
	project, err := s.GateTargetProject(ctx, opt.Self, project) // 그 뒤의 조회는 관문이 판정한 값으로만 한다
	if err != nil {
		return BoardView{}, err
	}

	proj, err := s.st.GetProject(ctx, project)
	if err != nil {
		// 프로젝트 미등록은 파생 실패가 아니라 설정 오류다. 접지 않고 그대로 올린다.
		return BoardView{}, err
	}

	window := opt.Window
	if window <= 0 {
		window = s.window
	}
	// cut 은 한 번 짓는다. 카드 · 창 밖 건수 · 멤버 요약 · 형제 레포가 같은 경계를 봐야 하고,
	// 자리마다 다시 지으면 하나만 바뀌어도 조용히 갈린다.
	cut := s.cut(now, window)
	cards, roots, err := s.sessionCardsAndRoots(ctx, proj, cut, opt.Self, readScreen, d)
	if err != nil {
		return BoardView{}, err
	}
	// 같은 일의 갈래 표지 재료 - board 꼬리(MCP)가 겹침 옆에 표지를 단다. 겹침을 재는 두 자리(여기 · liveOverlapSessions)만 싣는다.
	s.attachClaimRefs(ctx, opt.Self, cards, d)
	s.markSameOwner(ctx, opt.Self, cards, d)

	view := BoardView{Project: proj, At: now, Window: window, Sessions: cards}
	// ★ 침묵하지 않는다. 루트를 못 읽었거나 어느 트리에도 못 붙인 카드가 있으면
	//   그 사실을 파생 기록에 남긴다 — 안 남기면 "갈림 없음"과 "판정을 못 했다"가
	//   화면에서 같아진다.
	if len(roots) == 0 {
		d.note("split-detect", "워크트리 루트를 못 읽었다 — 갈림 탐지의 근거가 관례 복원뿐이다")
	}
	var unattributed int
	view.Splits, unattributed = judge.DetectUnnormalizedSplit(splitCardsOf(cards), roots)
	if unattributed > 0 {
		d.note("split-detect", fmt.Sprintf(
			"카드 %d장은 어느 워크트리에도 못 붙여 갈림 판정에서 빠졌다", unattributed))
	}

	// ★ 실패해도 보드를 죽이지 않는다 — 파생이 통째로 실패해도 응답을 내는 것이
	//   이 도구의 존재 이유다. 다만 침묵하지 않고 파생 실패로 남긴다.
	//
	// ★ 절단은 주입 시계를 탄다(now = s.now()). time.Now() 를 직접 부르면 시험이 창을
	//   못 움직여 이 축이 통째로 안 잠긴다.
	if all, recent, aerr := s.st.AckReach(ctx, project, now.Add(-AckWindow)); aerr != nil {
		s.failQuery(ctx, d, "ack-reach", aerr)
	} else {
		view.AckReach = &AckReach{
			AllTime: AckCounts(all), Recent: AckCounts(recent), Window: AckWindow,
		}
	}

	// 창 밖 건수 — 카드를 안 만든다. 세는 것만 한다(파생 비용을 안 늘린다).
	//
	// ★ 창 밖은 카드와 **같은 판정**이다, 같은 cut 으로 store 의 같은 거름(창 안)을 뒤집어 센다.
	// 여기서 opened_at · 신호 조건을 새로 판단하면 그 판정이 SQL 쪽과 갈라질 수 있다(같은
	// 판정을 두 자리에 두면 한쪽만 고치는 순간 조용히 어긋난다는 것을 이 파일이 이미 한 번 겪었다).
	// 앞 판은 ListLive(since=0) 로 끝나지 않은 세션 전부를 발자국까지 실어 와 카드를 뺐다.
	//
	// ★ OldestOutside 는 **숨은 세션**만의 값이다. 보이는 세션의 옛 신호(예: 6시간 전 commit)는
	// 그 세션이 최근 신호로 창 안에 있으면 안 섞인다, store 가 숨은 세션의 신호만 본다.
	//
	// ★ OutsideClaims 는 창 밖인데 항목을 쥔 세션이다. 화면 ①이 선점을 필터로 쓰면서 창은 안
	// 걸기 때문에 이 줄이 필요하다, 이 조건이 없으면 **회수가 가장 필요한 카드**가 정확히 창
	// 때문에 화면에서 사라진다. 그 세션만 행을 싣고(카드와 같은 적재) git 파생은 안 한다.
	summarize := s.outsideSummarizer
	if summarize == nil {
		summarize = s.st.SummarizeOutside
	}
	if out, aerr := summarize(ctx, proj.ID, cut); aerr != nil {
		s.failQuery(ctx, d, "out-of-window", aerr) // 못 세면 침묵하지 않고 파생 실패로 남긴다
	} else {
		view.OutOfWindow = out.Count
		view.OldestOutside = out.Oldest
		view.OutsideClaims = out.Claimed
	}
	view.HolderEnds = s.holderEnds(ctx, claimHolders(view), d)

	if opt.IncludeQueue {
		// ★ 열린 항목과 그 표지(개정 번호 · 열)를 한 스냅숏으로 읽는다(store.OpenSnapshot) - 칸반 목록의 끌어 옮기기가 표지를 그대로
		//   기대값으로 보내므로, 목록과 표지 사이에 개정 · 꼬리표가 끼면 본 적 없는 조합이 된다.
		healthBy := time.Now().Add(healthScreenBudget) // 예산은 스냅숏 앞에서 센다 - 건강 SQL 의 잠금 대기도 그 안이다(실시계)
		snap, err := s.st.OpenSnapshot(ctx, project, healthBy)
		if err != nil {
			return BoardView{}, err
		}
		view.OpenItems = snap.Items
		// ★ 자식 셈을 못 읽은 것은 칩 축만의 실패다 - 칸을 비우고(「자식 없음」이 아니라 칸째 없음 - 칩 없음) 파생 실패로 남긴다.
		//   파생 실패에는 고정 문구만 싣는다 - 원문(드라이버 글)은 대시보드 JSON 으로 나가지 않고 서버 로그에만 남는다.
		view.OpenFamilies = snap.Families
		if snap.FamiliesErr != nil {
			s.log.WarnContext(ctx, "보드: 자식 셈을 못 읽었다 - 칩 칸만 빠진다", "project", clip(project, 64),
				"error", snap.FamiliesErr.Error())
			d.note(store.AxisFamily, boardFamiliesUnreadDetail)
		}
		view.OpenMarks = make(map[string]board.Mark, len(snap.Items))
		for _, it := range snap.Items {
			view.OpenMarks[it.ID] = board.MarkOf(it, snap.Claimed[it.ID], snap.Revs[it.ID])
		}
		view.OpenReceivers, view.ReceiverWaits = s.openReceivers(ctx, project, snap.Items, now, d)
		// ★ 정의 · 명부를 못 읽은 것은 이 축만의 실패다 - 보드 전체를 500 으로 만들지 않는다.
		if snap.Branch.Err != nil {
			s.failQuery(ctx, d, "subproject", snap.Branch.Err)
		} else {
			counts, cards := tallyBranches(branchScope(project, snap.Branch.Source), snap.Branch.Cards)
			view.Subprojects = &BoardSubprojects{Cards: cards, SubprojectBranches: counts}
		}
		// ★ 프로젝트 경로 · 기본 브랜치도 그 스냅숏(T0)의 값이다 - 위에서 따로 읽은 proj 를 쓰지 않는다.
		if snap.Health != nil {
			view.SubprojectHealth = s.subprojectHealth(ctx, readScreen, healthBy, healthSource{
				Project: project, Branch: snap.Branch.Source, Read: *snap.Health}, false)
		}
	}
	if opt.IncludeNotes {
		limit := opt.NoteLimit
		if limit <= 0 {
			limit = 20
		}
		// ★ 여기서도 **같은 함수**를 부른다. 앞선 판은 이 자리가 직접 질의해서
		//   RecentNotes 만 고쳤을 때 훅으로 나가는 경로가 그대로 넘쳤다 —
		//   판정을 두 자리에 두면 한쪽만 고치는 순간 조용히 어긋난다는 것을
		//   이 파일이 스스로 실증한 셈이다.
		if view.Blocked, err = s.liveNotesOfKind(ctx, project, model.JudgmentBlocked, limit); err != nil {
			return BoardView{}, err
		}
		if view.Asks, err = s.liveNotesOfKind(ctx, project, model.JudgmentAsk, limit); err != nil {
			return BoardView{}, err
		}
		view.Notify = s.NotifyTailOf(ctx, project, opt.Self) // 꼬리의 미확인 알림 셈(같은 응답 - 새 왕복 없음, 부른 세션이 조정 세션일 때만)
	}
	if view.Held, err = s.st.ListHeld(ctx, project); err != nil {
		return BoardView{}, err
	}
	// ★ **워크스페이스 스코프의 점유를 함께 낸다.** 멤버 세션이 잡은 배타 자원은 행의
	//   project 가 **루트**라(judge.ScopeResource) 이 프로젝트 이름으로는 안 걸린다 —
	//   안 더하면 「내가 방금 잡은 env:db 이 내 보드에 없다」가 된다. 그 침묵은
	//   자원 축을 통째로 못 믿게 만든다.
	//
	// ★ 중복은 안 난다: 같은 (project, resource) 는 부분 유니크 인덱스가 하나로 막고,
	//   여기서 더하는 것은 **다른 project 값**의 행이다. 루트 세션이 이 함수를 부르면
	//   scopes 가 한 자리뿐이라 이 갈래 자체가 안 돈다.
	for _, sc := range s.laneScopes(ctx, project) {
		if sc == project {
			continue
		}
		extra, herr := s.st.ListHeld(ctx, sc)
		if herr != nil {
			s.failQuery(ctx, d, "held:"+sc, herr)
			continue
		}
		view.Held = append(view.Held, extra...)
	}
	// 레인 — 항상 채운다. LandingLane 은 지금까지 비시험 호출자가 0건이었고(TestLandingQueueHasAProductionReader
	// 가 그 축을 잠근다), 이 한 줄이 그 표를 "저장만 하고 아무도 안 읽는 표"에서 꺼낸다.
	if lane, err := s.LandingLane(ctx, project); err != nil {
		return BoardView{}, err
	} else {
		fail := func(axis string, err error) { s.failQuery(ctx, d, axis, err) }
		if lane.Unseen, err = s.remoteLandingsUnseen(ctx, proj, fail); err != nil {
			fail("land-unseen", err)
		}
		view.Lane = &lane
	}

	// ★ 명부는 **언제나** 읽는다(옵션과 무관하다). 배너 한 줄이 여기서 나오고, 그 줄이
	//   없으면 루트 세션은 자기가 19개 레포를 관장한다는 사실을 화면에서 못 본다.
	//   조회 두 번이고 저장소를 안 친다 — 이 함수가 이미 하는 일에 비하면 무시할 값이다.
	if roster, rerr := s.Roster(ctx, project); rerr != nil {
		s.failQuery(ctx, d, "workspace", rerr)
	} else {
		view.Workspace = roster
		if opt.Workspace {
			view.Members, view.MembersOmitted = s.memberSummaries(ctx, roster, project, cut, d)
		}
		// ★ **옵션과 무관하게 채운다.** 겹침은 사람이 물어서 보는 축이 아니라
		//   **묻지 않아도 떠야 하는** 축이다 — 그 경고가 뜨는 순간이 곧 조율이 필요한
		//   순간이고, 그때 세션은 board(workspace:true) 를 부를 이유를 아직 모른다.
		view.SiblingLive = s.siblingLive(ctx, roster, project, cut, d)
	}
	// ★ 명부의 건강은 **이 프로젝트가 주인인 명부**만 잰다(루트 자신의 파일). 기본 브랜치 sha 는
	//   위 카드 파생이 이미 읽은 보관본을 다시 꺼낸다 — 캐시 sha 와 같으면 git 을 더 안 친다
	//   (rosterHealth 의 머리말). 기본 브랜치를 못 읽었거나 파일 읽기가 자리를 못 잡고 끝나면
	//   (ctx 종료) **아무 말도 안 한다** — 모르는 것을 «낡았다»로 내지 않는다.
	// 명부 파일은 커밋된 파일 읽기(FileAt)라 관측이 아직 안 나른다 - 서버 마운트로 읽을 때만 잰다(observed-only 면 말하지 않는다).
	if s.mountOn(proj.Path) {
		rs := s.dc.refState(ctx, s.git(proj.Path), proj.Path, rosterRef(proj), readScreen, s.now,
			func(ctx context.Context, r model.RefState) { s.rememberRef(ctx, proj.ID, r) })
		if rs.err == nil {
			view.Roster = s.rosterHealth(ctx, proj, s.gitIn(proj.Path, readScreen), rs.ref.SHA)
		}
	}

	view.Derived = d.result(now)
	s.log.InfoContext(ctx, "보드 조회",
		"project", project, "count", len(cards), "stale", view.Freshness.Stale,
		"skipped", len(view.Failures))
	return view, nil
}

// RecentNotes 는 프로젝트의 최근 ask·blocked 판단이다(종류별 limit 건).
//
// Board 를 통째로 부르지 않고 이 축만 여는 이유: 이것을 부르는 자리(MCP 응답 꼬리)는
// 세션 카드도 큐도 안 쓰는데, Board 는 그것을 내려고 git 을 여러 번 읽는다.
// 꼬리 하나 때문에 매 도구 호출이 저장소 전체를 훑게 두면 첫 명령이 그만큼 느려진다.
//
// **누가 남겼는지로 거르지 않는다.** "내가 쓴 것은 알림이 아니다"는 표시 계층의 판정이고,
// 그 축을 여기서 접으면 같은 목록을 다른 '나'로 다시 볼 수 없다.
// liveNotesOfKind 는 **지금 살아 있는 세션이 남긴** 그 종류의 판단이다.
//
// ★ 알림이 답하는 질문은 "지금 누가 나에게 무엇을 요청했나"이지 "무슨 일이 있었나"가 아니다.
// 생존 범위가 없으면 이관 직후 옛 판단 수십 건이 전부 "미확인"으로 잡혀 매 프롬프트에 실린다 —
// 실제로 그렇게 났다(ask 36 + blocked 36, 제목이 옛 절 이름이라 **전부 같은 문구**였다).
// 그러면 이 채널은 첫날부터 노이즈가 되고, 노이즈가 된 채널은 아무도 안 읽는다.
// 지난 일은 사라지지 않는다 — 판단 검색(설계 §6 ⑥)이 그 자리다.
//
// ★ 같은 이유로 **정정당한 행도 뺀다.** 원장이 추가 전용이라 정정은 새 행 + supersedes 로
// 남는데, 읽는 쪽이 그 역참조를 안 보면 이미 철회된 요청이 영원히 미확인으로 선다.
// 실측으로 그렇게 났다(2026-08-12 원장: ask 30 + blocked 3). 그중 하나는 해소된 막힘이라,
// 정정을 낸 세션이 "걷었다"고 보고했다가 보드가 그대로여서 반증당했다.
// 빼는 것은 **옛 행 하나뿐**이다 — 정정한 새 행은 제 종류대로 그 자리를 잇는다.
func (s *Service) liveNotesOfKind(ctx context.Context, project string,
	kind model.JudgmentKind, limit int) ([]model.Judgment, error) {
	if limit <= 0 {
		limit = 20
	}
	live, err := s.st.ListLive(ctx, project, s.now().Add(-s.window))
	if err != nil {
		return nil, err
	}
	alive := make(map[string]bool, len(live))
	for _, sess := range live {
		alive[sess.Session.ID] = true
	}
	// 값(무엇이 대체했나)은 화면(web ⑥)이 쓴다. 여기는 존재 검사만 한다.
	superseded, err := s.st.SupersededBy(ctx, project)
	if err != nil {
		return nil, err
	}
	// 살아 있는 것만 남기므로 넉넉히 읽고 거른다.
	js, err := s.st.ListJudgmentsByKind(ctx, project, kind, limit*4)
	if err != nil {
		return nil, err
	}
	out := make([]model.Judgment, 0, limit)
	for _, j := range js {
		if _, corrected := superseded[j.ID]; !alive[j.SessionID] || corrected {
			continue
		}
		if out = append(out, j); len(out) >= limit {
			break
		}
	}
	return out, nil
}

// recentNotes 는 프로젝트의 최근 ask·blocked 판단이다(종류별 limit 건).
func (s *Service) recentNotes(ctx context.Context, project string, limit int) ([]model.Judgment, error) {
	if strings.TrimSpace(project) == "" {
		return nil, nil
	}
	var out []model.Judgment
	for _, k := range []model.JudgmentKind{model.JudgmentAsk, model.JudgmentBlocked} {
		js, err := s.liveNotesOfKind(ctx, project, k, limit)
		if err != nil {
			return nil, err
		}
		out = append(out, js...)
	}
	return out, nil
}

// Notices 는 응답 꼬리의 재료다(GET /api/v1/notices 의 응답 꼴): 최근 ask · blocked 노트와 주체 계정의 미확인 알림 셈(알림 표면을
// 못 쓰는 주체면 칸이 없다 - 꼬리 줄도 없다), 대화를 밝힌 부름(session_cc)이면 그 대화 몫 물음(NoticeAsks - 안 밝히면 칸이 없다).
type Notices struct {
	Notes  []model.Judgment `json:"notes"`
	Notify *NotifyTail      `json:"notify,omitempty"`
	Asks   *NoticeAsks      `json:"asks,omitempty"`
}

// RecentNotes 는 꼬리의 재료를 한 번에 읽는다: 최근 ask · blocked(종류별 limit 건)와, 새 왕복 없이 같은 응답에 싣는 미확인 알림 셈
// (부른 세션 session 이 조정 세션일 때만 - NotifyTailOf).
func (s *Service) RecentNotes(ctx context.Context, project, session string, limit int) (Notices, error) {
	notes, err := s.recentNotes(ctx, project, limit)
	if err != nil {
		return Notices{}, err
	}
	out := Notices{Notes: notes}
	if strings.TrimSpace(project) != "" {
		out.Notify = s.NotifyTailOf(ctx, project, session)
	}
	return out, nil
}

// sessionCardsAndRoots 는 sessionCards 에 **git 이 아는 워크트리 루트 목록**을 더해 낸다.
//
// 갈림 탐지가 그것 없이는 못 돌고(judge.DetectUnnormalizedSplit), 여기서 이미
// `git worktree list` 를 한 번 돌렸으므로 호출부가 다시 부르면 이 서버에서 가장 비싼
// 일이 두 배가 된다. git 을 못 읽었으면 nil 이다 — 빈 것과 못 읽은 것을 호출부가
// 가를 수 있어야 한다.
//
// 붙이는 것은 셋이다 — 브랜치·HEAD(워크트리 목록) · ahead(기본 브랜치 대비) ·
// 경로(footprint ∪ change_set ∪ 미커밋). 셋 다 실패해도 세션 행은 남는다.
//
// 워크트리가 서버에서 사라진 카드는 닫지 않고 표시한다(SessionCard.WorktreeGoneOnServer - gone_worktree.go 머리말이 근거를
// 적는다). **이 함수는 세션 · 항목 · 이벤트를 쓰지 않는다**(파생 캐시 ref_state · change_set 만 채운다) - 보드 GET 이 이 길을 지난다.
// 표시한 카드의 미커밋 축은 못 읽은 파생 축으로 센다(아래 조립의 그 갈래).
func (s *Service) sessionCardsAndRoots(ctx context.Context, proj model.Project, cut time.Time, self string, mode readMode, d *derive) ([]SessionCard, []string, error) {
	// ★ 이 함수가 이 서버에서 가장 비싼 일이다, `git worktree list` 한 번 + 서로 다른 브랜치마다
	//   MergeBase·ChangedPaths·AheadBehind, 서로 다른 워크트리마다 UncommittedPaths·UncommittedDelta
	//   (보관본에 있으면 0, derive_cache.go). 그 비용을 세는 자리를 여기 둔다.
	//   호출부에 두면 호출부가 늘 때마다 계측이 조용히 빠진다(실제로 그 모양으로
	//   MCP 꼬리가 도구 호출마다 이 파생을 한 번씩 더 돌리고 있었고, 아무 화면에도 안 떴다).
	start := time.Now()
	defer func() {
		s.derives.Add(1)
		s.deriveMicros.Add(uint64(time.Since(start).Microseconds()))
	}()

	// 관측 그림자(shadow.go): 자리를 잡은 pick 의 판정 자리만 카드 git 몫의 참조를 남긴다. T_cap 은 카드를 붙잡는 이 순간이고, 그때의
	// 커밋 순번이 pick 이 본 관측을 가른다(이 번호 이하에 커밋이 확인된 관측만 본 것이다 - judge.ShadowPickSeen).
	var sc *pickCapture
	if d.shadow != nil && mode == readNow && d.shadow.project == proj.ID {
		sc = d.shadow
		sc.capNum = s.shadow.commits.Load()
		sc.tcap = s.now()
		sc.hub = s.shadow.hubSnap() // 기기 몫 조용함의 허브 재료도 이 순간의 것이다(배경 계산은 허브를 다시 안 읽는다)
	}
	live, err := s.st.ListLive(ctx, proj.ID, cut)
	if err != nil {
		return nil, nil, err
	}
	s.deriveCards.Add(uint64(len(live)))

	// 판정 자리의 git 은 기한(d.gitBy) 안에서만 읽는다 - DB 읽기(ListLive · 판단 조회)는 요청 ctx 그대로다. 넘긴 축은 cutBy 가 그 사유로
	// 고쳐 써 못 읽은 축으로 고백한다(겹침 판정에 안 들어간 축이 화면에 남는다).
	gctx := ctx
	if mode == readNow && !d.gitBy.IsZero() {
		var cancel context.CancelFunc
		gctx, cancel = context.WithDeadlineCause(ctx, d.gitBy, errJudgeBudget)
		defer cancel()
	}
	cutBy := judgeCut(ctx, gctx)
	// 기기마다 읽는 길(obs_reader.go 의 JudgeGitRoute): 마운트 · 그 기기의 관측 · 없음. 소유자 밖 기기는 마운트로 안 간다.
	machines := make([]string, 0, len(live))
	for _, v := range live {
		machines = append(machines, v.Session.MachineID)
	}
	routes := s.routeMachines(ctx, proj, machines, d)
	var hub *judge.HubStreams
	if len(routes.obs) > 0 {
		hub = s.hubNow()
	}

	var g GitReader
	var wts map[string]string // 워크트리 경로 → 브랜치
	var heads map[string]string
	var roots []string
	var wl worktreeList // ok=false 가 0값이다 — git 을 안 불렀으면 부재를 말할 근거도 없다
	var mainSHA string  // 기본 브랜치 tip. 커밋 쌍 기억의 키 한쪽이다(못 읽으면 비고, 기억도 안 한다)
	switch {
	case !s.mountOn(proj.Path):
		// 서버 마운트로 안 읽는다(경로 없음 · observed-only). 갈림 탐지의 워크트리 루트는 프로젝트 관측(모든 기기 관측의 합)에서 온다 -
		// 카드의 git 몫은 기기마다 그 기기의 관측이 진다(위 routes).
		if obs := s.projectObs(ctx, proj); obs != nil {
			if list, err := obs.Worktrees(ctx); err == nil {
				roots = make([]string, 0, len(list))
				for _, w := range list {
					roots = append(roots, filepath.Clean(w.Path))
				}
				sort.Strings(roots)
			}
		} else if strings.TrimSpace(proj.Path) == "" {
			d.note("project-path", "프로젝트 경로가 비어 있다 — git 파생을 아예 시도하지 않았다")
		} else {
			d.note("project-path", "서버 마운트를 안 읽고(FD_GIT_READER=observed-only) 이 프로젝트의 기기 관측도 아직 없다 — git 파생을 아예 시도하지 않았다")
		}
	default:
		g = s.git(proj.Path)
		ls := s.dc.worktreeList(gctx, g, proj.Path, mode, s.now)
		ls.err = cutBy(ls.err)
		wts, heads, wl = worktreeIndex(ls, d)
		roots = make([]string, 0, len(wts))
		for wt := range wts {
			roots = append(roots, wt)
		}
		sort.Strings(roots) // 파생 결과가 맵 순회 순서에 안 새게
		// 기본 브랜치의 tip 은 신선도·ref_state 용으로만 읽는다. 변경집합의 base 로는 안 쓴다 —
		// 그 자리는 갈래 지점이다(아래 MergeBase 참조).
		// 화면이면 보관본일 수 있다. ref_state 보관은 git 에서 새로 읽었을 때만 한다.
		rs := s.dc.refState(gctx, g, proj.Path, proj.DefaultBranch, mode, s.now,
			func(ctx context.Context, r model.RefState) { s.rememberRef(ctx, proj.ID, r) })
		if rs.err = cutBy(rs.err); rs.err != nil {
			d.fail("ref:"+proj.DefaultBranch, rs.err)
		} else {
			d.ok()
			d.observed(rs.at)
			mainSHA = rs.ref.SHA
		}
	}

	s.dc.evict(s.now())

	// ── 1. 카드 뼈대, 서버에서 사라진 워크트리를 표시하고, 브랜치를 붙인다(git 호출 0 - 관측 카드는 메모리 안 스냅숏에서 몫을 다 읽는다) ──
	cards := make([]SessionCard, 0, len(live))
	obsCards := map[string]obsCard{}
	for _, v := range live {
		card := SessionCard{View: v, IsSelf: v.Session.ID == self}
		if sc != nil {
			pc := sc.card(v.Session.ID)
			pc.machine, pc.worktree, pc.footprint = v.Session.MachineID, filepath.Clean(v.Session.Worktree), v.Paths
			for _, at := range v.Signals {
				if at.After(pc.lastSignal) {
					pc.lastSignal = at
				}
			}
		}
		switch routes.of(v.Session.MachineID) {
		case RouteMount:
			if g == nil {
				break
			}
			if why, gone := worktreeGoneOnServer(v, wl); gone {
				card.WorktreeGoneOnServer = why
			}
			wt := filepath.Clean(v.Session.Worktree)
			if br, ok := wts[wt]; ok {
				card.View.Branch, card.BranchKnown = br, true
				card.View.BranchSHA = heads[wt]
			}
		case RouteObserved:
			oc := readObsCard(ctx, routes.obs[v.Session.MachineID], v.Session.Worktree, signalActive(v.Signals, s.now()), hub)
			obsCards[v.Session.ID] = oc
			if oc.known {
				card.View.Branch, card.BranchKnown, card.View.BranchSHA = oc.branch, true, oc.head
			}
			fresh := oc.fresh
			card.Obs = &fresh
			d.obsDevice(fresh)
		}
		cards = append(cards, card)
	}

	// ── 2. git 읽기, 같은 워크트리 · 같은 커밋 쌍은 한 번, 서로 다른 것은 함께(derive_cache.go) ──
	branchOf := func(c SessionCard) bool {
		return c.BranchKnown && c.View.Branch != "" && c.View.Branch != proj.DefaultBranch
	}
	facts := map[branchKey]branchFacts{}
	states := map[string]wtSnap{}
	if g != nil {
		var bks []branchKey
		var wtsToRead []string
		for _, c := range cards {
			if routes.of(c.View.Session.MachineID) != RouteMount {
				continue
			}
			if bk := (branchKey{c.View.Branch, c.View.BranchSHA}); branchOf(c) && !hasKey(facts, bk) {
				facts[bk] = branchFacts{}
				bks = append(bks, bk)
			}
			if wt := filepath.Clean(c.View.Session.Worktree); c.WorktreeGoneOnServer == "" && !hasKey(states, wt) {
				states[wt] = wtSnap{}
				wtsToRead = append(wtsToRead, wt)
			}
		}
		facts, states = s.readCardFacts(gctx, g, proj, mainSHA, bks, wtsToRead, mode)
		for k, f := range facts {
			f.forkErr, f.pathsErr, f.aheadErr = cutBy(f.forkErr), cutBy(f.pathsErr), cutBy(f.aheadErr)
			facts[k] = f
		}
		for k, sn := range states {
			sn.pathsErr, sn.deltaErr = cutBy(sn.pathsErr), cutBy(sn.deltaErr)
			states[k] = sn
		}
	}

	// ── 3. 조립, 카드 순서대로, 축마다 성공·실패를 센다(읽기가 함께 돌아도 기록 순서는 그대로다) ──
	for i := range cards {
		card := &cards[i]
		var fails []string
		// failed 는 축 하나의 실패를 센다. 아직 첫 읽기 중인 축은 축마다 말하지 않고 카드에
		// 「관측 중」 한 번으로 모은다(못 읽은 것이 아니라 아직 안 끝난 것이다).
		failed := func(axis string, err error, say string) {
			d.fail(axis, err)
			if errors.Is(err, errStillReading) {
				card.Observing = true
			} else {
				fails = append(fails, say)
			}
		}

		// 카드의 git 몫은 그 기기의 읽는 길에서 온다 - 마운트면 위 묶음 읽기, 관측이면 뼈대에서 읽은 관측 몫. 조립은 하나다.
		rt := routes.of(card.View.Session.MachineID)
		var f branchFacts
		var sn wtSnap
		read := false
		switch {
		case rt == RouteMount && g != nil:
			f, sn, read = facts[branchKey{card.View.Branch, card.View.BranchSHA}], states[filepath.Clean(card.View.Session.Worktree)], true
		case rt == RouteObserved:
			oc := obsCards[card.View.Session.ID]
			f, sn, read = oc.f, oc.sn, true
		}
		mountShadow := sc != nil && rt == RouteMount
		if read {
			// 변경집합 — 착수 직후 구간은 브랜치 diff 가 정의상 비어 있어 footprint 가 덮는다.
			if branchOf(*card) {
				// ★ base 는 기본 브랜치의 tip 이 아니라 **갈래 지점**이다.
				//
				//   tip 을 넘기면 두 점 diff 가 되어 두 끝점을 비교한다 — main 만 바꾼 파일이
				//   브랜치의 변경으로 들어온다. 그러면 main 에 커밋이 하나 랜딩할 때마다 그 커밋이
				//   건드린 파일이 **살아 있는 모든 브랜치**의 발자국에 더해져, 브랜치가 오래 살수록
				//   오탐이 단조로 는다(실측: 겹침 6건 중 3건이 이 원인). §5 가 겹침을 거르지 않고
				//   알리므로 그 오탐은 곧바로 화면에 나가고, 거짓 겹침이 늘면 진짜 겹침도 같이 죽는다.
				//
				//   갈래 지점을 못 구하면 이 축을 **비운 채** 못 읽었다고 말한다. 두 점으로
				//   되돌아가지 않는다 — 그것이 없애려는 바로 그 오탐이다. 발자국·미커밋이 덮는다.
				if mountShadow {
					pc := sc.card(card.View.Session.ID)
					pc.branchAdded = f.forkErr == nil && f.pathsErr == nil
					pc.mountPartial = pc.mountPartial || !pc.branchAdded
				}
				if f.forkErr != nil {
					failed("merge-base:"+clip(card.View.Branch, 120), f.forkErr, "갈래 지점을 못 읽었다")
				} else if f.pathsErr != nil {
					// 잘린 관측 축: 잘린 목록 안의 겹침은 사실이라 싣고, 축은 미확인으로 센다(설계 「겹침 미확인」).
					if obsTruncated(f.pathsErr) {
						card.View.Paths = UnionPaths(card.View.Paths, f.paths)
					}
					failed("changed-paths:"+clip(card.View.Branch, 120), f.pathsErr, "변경 경로를 못 읽었다")
				} else {
					d.ok()
					card.View.Paths = UnionPaths(card.View.Paths, f.paths)
					card.View.PathDelta = MergeDelta(card.View.PathDelta, f.delta)
					// 변경집합(change_set)은 이 쌍을 처음 읽은 자리가 보관했다(readCardFacts), 갈래
					// 기준 diff 는 forkSHA 로부터의 두 점 diff 와 같아 보관되는 뜻이 정확하다.
				}
				if f.aheadErr != nil {
					failed("ahead-behind:"+clip(card.View.Branch, 120), f.aheadErr, "ahead 를 못 읽었다")
				} else {
					d.ok()
					card.View.AheadMain, card.AheadKnown = f.ahead, true
				}
			}
			if mountShadow {
				pc := sc.card(card.View.Session.ID)
				pc.gone = card.WorktreeGoneOnServer != ""
				pc.mountPartial = pc.mountPartial || (!pc.gone && sn.pathsErr != nil)
			}
			if card.WorktreeGoneOnServer != "" {
				// 서버에서 사라진 워크트리의 미커밋 축은 안 읽었다(위 목록에서 뺐다 - status 는 반드시 실패한다). 그래도 **못 읽은 파생
				// 축으로 센다.** 서버에서 안 보인다는 것은 그 기기에 없다는 뜻이 아니다(다른 기기의 체크아웃 · 컨테이너 마운트 밖) - 그
				// 기기에서 미커밋 편집이 진행 중이면 그 경로는 겹침 판정에 안 들어간다. 안 세면 pick · 보드가 「겹침: 없음」을 신선한
				// 사실로 낸다. 축 이름은 미커밋 경로 축 그대로다(uncommitted:<세션>) - 같은 결손을 다른 이름으로 부르지 않는다.
				d.note("uncommitted:"+clip(card.View.Session.ID, 64),
					"워크트리가 서버에서 안 보여 미커밋 경로를 못 읽었다 - 그 기기의 미커밋 편집은 겹침 판정에 안 들어간다: "+card.WorktreeGoneOnServer)
				fails = append(fails, "워크트리가 서버에서 안 보여 미커밋 경로를 못 읽었다(서버는 닫지 않는다 - 끝났으면 fd close)")
			} else {
				if rt == RouteMount {
					d.observed(sn.at) // 관측 카드의 나이는 기기 몫 상태(ObsDevices)가 말한다 - 화면 보관본의 30초 낡음 문턱과 재는 것이 다르다
				}
				// 미커밋 — 커밋 전 의도를 나르는 유일한 축이라 조용히 짧아지면 안 된다.
				if sn.pathsErr != nil {
					if obsTruncated(sn.pathsErr) {
						card.View.Paths = UnionPaths(card.View.Paths, sn.paths)
					}
					failed("uncommitted:"+clip(card.View.Session.ID, 64), sn.pathsErr, "미커밋 경로를 못 읽었다")
				} else {
					d.ok()
					card.View.Paths = UnionPaths(card.View.Paths, sn.paths)
				}
				// 미커밋 규모 — **위 경로 축과 갈라 둔다.** 이것이 실패해도 위가 살아야 하고
				// (커밋 전 의도를 나르는 유일한 축이다), 그것이 두 git 호출을 안 합친 이유다.
				//
				// ★ **두 축 이름의 접미가 같은 세션 id 인 것에 화면이 기댄다.** 워크트리가 지워지면
				// 둘이 **함께** 실패하고(같은 `Session.Worktree` 를 본다) 원인도 하나인데, 화면이
				// 같은 말을 두 번 하면 꼬리 예산이 배로 든다. `mcpsrv.foldTwinFailures` 가
				// `uncommitted:<세션>` 과 `uncommitted-delta:<세션>` 을 그 이름 꼴로 짝지어 한 줄로
				// 접는다 — **접기는 화면에서만 하고 여기서 내는 축은 그대로다**(둘을 그대로 받는
				// 소비자는 웹 패널과 MCP 렌더러다. 원장과 `/metrics` 는 이 축을 애초에 안 본다 —
				// 2026-08-12 실측: event.kind 전수(33종)에 파생 축이 없고 /metrics 는 runs·cards·seconds
				// 뿐이다. 원장 밖에 남는 것은 아래 "보드 조회" 로그 줄의 skipped 수가 전부다).
				// 이름 꼴을 바꾸면 접기가 조용히 안 걸린다(줄이 둘로 돌아갈 뿐이라
				// 시험 없이는 안 보인다) — `TestDeadWorktreeFoldsIntoOneLineButKeepsTheAxisCount` 가 문다.
				if sn.deltaErr != nil {
					failed("uncommitted-delta:"+clip(card.View.Session.ID, 64), sn.deltaErr, "미커밋 규모를 못 읽었다")
				} else {
					d.ok()
					card.View.PathDelta = MergeDelta(card.View.PathDelta, sn.delta)
				}
			}
		} else if why := routes.noneWhy[card.View.Session.MachineID]; rt == RouteNone && why != "" {
			// 읽을 곳이 없는 기기의 카드 - 미커밋 · 변경 축을 못 읽었다(경로 축 미확인으로 센다, cardPathsUnread).
			d.note("uncommitted:"+clip(card.View.Session.ID, 64), why)
			fails = append(fails, why)
		} else {
			fails = append(fails, "git 파생을 시도하지 않았다(프로젝트 경로 없음)")
		}

		// ★ 발자국이 없다는 사실을 침묵하지 않는다. false 면 그 세션은 경로 축에서
		//   아무도 안 막고, **안 막는다는 사실이 화면에 있어야** 한다(설계 §5).
		card.View.HasFootprint = len(card.View.Paths) > 0

		if note, err := s.st.LastJudgmentBySession(ctx, proj.ID, card.View.Session.ID); err != nil {
			return nil, nil, err
		} else if note != nil {
			card.View.LastNote = note
		}

		if card.Observing {
			fails = append(fails, errStillReading.Error())
		}
		card.DeriveError = strings.Join(fails, " · ")
	}
	return cards, roots, nil
}

// errJudgeBudget 은 판정 자리 git 이 기한(derive.gitBy)을 넘겨 끊긴 사유다. 그 축은 겹침 판정에 안 들어갔다.
var errJudgeBudget = errors.New("판정 git 기한을 넘겨 끊었다(클라이언트 기한 안에 응답하려고 남은 몫의 절반까지만 읽는다) - 이 축은 겹침 판정에 안 들어갔다")

// judgeGitBy 는 판정 자리 카드 파생 git 의 기한(derive.gitBy)이다. 순수 함수다: 기한마다(제로값은 모름이라 건너뛴다) now 에서 남은 몫의
// 절반 중 가장 이른 시각(subReadBudget), 기한을 하나도 모르면 0값(기한 없음 - 옛 동작)이다.
//
// ★ 왜 절반인가. 큰 저장소(워크트리가 많다)의 git 파생이 클라이언트 기한(fd 기본 5초)을 넘기면 클라이언트가 먼저 끊고, 서버는 그다음 DB
// 호출에서 취소를 보고 500 을 낸다 - 선점은 안 됐는데 세션은 이유를 모른다. 남은 반은 선점 트랜잭션 · 판단 조회 · 응답 몫이다.
func judgeGitBy(now time.Time, deadlines ...time.Time) time.Time {
	for _, dl := range deadlines {
		if !dl.IsZero() {
			return now.Add(subReadBudget(time.Duration(math.MaxInt64), now, deadlines...))
		}
	}
	return time.Time{}
}

// judgeCut 은 판정 git 기한(errJudgeBudget)에 끊긴 읽기의 실패를 그 사유로 감싼다(원 오류는 뒤에 남긴다). 요청 자체가 끊겼거나
// 기한이 안 걸렸으면 그대로 둔다.
func judgeCut(req, gctx context.Context) func(error) error {
	return func(err error) error {
		if err == nil || req.Err() != nil || errors.Is(err, errJudgeBudget) || !errors.Is(context.Cause(gctx), errJudgeBudget) {
			return err
		}
		return fmt.Errorf("%w: %v", errJudgeBudget, err)
	}
}

// sessionCards 는 루트가 필요 없는 호출부를 위한 껍데기다(finish.go · pick.go).
//
// ★ 그 둘의 시그니처를 안 바꾸려고 이 껍데기를 둔다 — 이 브랜치는 그 파일들을 안 연다
//
//	(다른 세션이 미랜딩으로 잡고 있다). 로직은 sessionCardsAndRoots 하나뿐이다.
func (s *Service) sessionCards(ctx context.Context, proj model.Project, cut time.Time, self string, d *derive) ([]SessionCard, error) {
	cards, _, err := s.sessionCardsAndRoots(ctx, proj, cut, self, readNow, d)
	return cards, err
}

// worktreeIndex 는 워크트리 경로 → 브랜치·HEAD 두 색인과 **목록 그 자체**를 만든다.
//
// ★ 셋째 반환값이 왜 따로 있나. 색인 맵은 실패 시 빈 맵이라 "못 읽었다"와 "비었다"가 같다 —
// 브랜치 표시에는 그래도 되지만(BranchKnown 이 가른다) 워크트리가 사라진 카드를 닫는 판정에는
// 안 된다. 목록을 못 읽었으면 ok=false 로 나가고, 그 판정은 거기서 멈춘다(judge.WorktreeGone ①).
//
// 목록 한 번(ls)은 화면이면 보관본일 수 있다(derive_cache.go 의 worktreeList). 그 관측 시각을 센다.
func worktreeIndex(ls listSnap, d *derive) (branches, heads map[string]string, list worktreeList) {
	branches, heads = map[string]string{}, map[string]string{}
	if ls.err != nil {
		d.fail("worktrees", ls.err)
		return branches, heads, worktreeList{}
	}
	d.ok()
	d.observed(ls.at)
	list.ok = true
	for _, w := range ls.wts {
		p := filepath.Clean(w.Path)
		branches[p] = w.ShortBranch()
		heads[p] = w.HEAD
		list.paths = append(list.paths, p)
	}
	return branches, heads, list
}

// rememberRef 는 관측한 ref 를 보관한다. **실패해도 조회를 죽이지 않는다** —
// 이 값은 서버가 죽었을 때의 마지막 스냅숏(설계 §7 의 L1)이지 조회 결과가 아니다.
func (s *Service) rememberRef(ctx context.Context, project string, r model.RefState) {
	r.Project = project
	if err := s.st.UpsertRefState(ctx, r); err != nil {
		s.log.WarnContext(ctx, "ref 관측 보관 실패",
			"project", project, "ref", clip(r.Ref, 120), "error", err.Error())
	}
}

// rememberChangeSet 은 변경집합을 불변으로 보관한다(브랜치가 지워져도 남는다).
// sha 를 모르면 보관하지 않는다 — 키가 빈 행은 나중에 무엇의 변경인지 말하지 못한다.
// 실패를 돌려준다: 커밋 쌍의 기억(branchFactsOf)은 저장이 성공했을 때만 남는다.
func (s *Service) rememberChangeSet(ctx context.Context, project, baseSHA, headSHA string, paths []string) error {
	if baseSHA == "" || headSHA == "" {
		return nil
	}
	err := s.st.UpsertChangeSet(ctx, model.ChangeSet{
		Project: project, BaseSHA: baseSHA, HeadSHA: headSHA, Paths: paths,
	})
	if err != nil {
		s.log.WarnContext(ctx, "변경집합 보관 실패",
			"project", project, "error", err.Error())
	}
	return err
}

// LiveSessionsOf 는 겹침 판정에 쓸 살아 있는 세션 목록이다: 카드를 judge 의 좌표계(LiveSession)로 옮기고 형제 프로젝트 세션(sibling -
// 이미 이 프로젝트 좌표)을 뒤에 붙인다. pick · amend(liveOverlapSessions) · board 꼬리(mcpsrv) · 턴 끝 처방이 모두 이 하나를 쓴다 - 옮기는
// 칸(규모 · 대화 id · 표지 재료)이 표면마다 갈리지 않게.
//
// ★ 형제를 **뒤에** 붙인다 - 같은 규모의 겹침에서 자기 레포의 겹침이 먼저 보여야 한다(정렬은 SortOverlapsBySize 가 규모로 다시
// 세우므로 이 순서는 동점일 때만 산다).
func LiveSessionsOf(cards []SessionCard, sibling []judge.LiveSession) []judge.LiveSession {
	out := make([]judge.LiveSession, 0, len(cards)+len(sibling))
	for _, c := range cards {
		out = append(out, judge.LiveSession{
			ID: c.View.Session.ID, Label: c.View.Session.Label, Paths: c.View.Paths,
			// 규모도 함께 넘긴다. 안 넘기면 꼬리 겹침이 규모를 원리적으로 못 낸다.
			Delta: c.View.PathDelta,
			// ★ 대화 id 를 함께 넘긴다. 카드 id 만으로는 형제 카드(같은 대화, 다른 카드)를
			// 남으로 보고 **자기 자신과 겹친다**고 알린다.
			CCSessionID: c.View.Session.CCSessionID,
			Claims:      c.ClaimRefs,
		})
	}
	return append(out, sibling...)
}

// selfCCOf 는 카드 목록에서 **내 카드의 대화 id** 를 찾는다.
//
// 못 찾으면 빈 문자열이고, 그러면 형제 판정이 안 돈다 — 겹침이 더 나오는 쪽이다.
// 반대로 접었다가는 관측이 깨진 순간 진짜 겹침이 조용히 사라진다.
func selfCCOf(cards []SessionCard, self string) string {
	for _, c := range cards {
		if c.View.Session.ID == self {
			return c.View.Session.CCSessionID
		}
	}
	return ""
}

// liveOverlapSessions 는 겹침 판정에 넣을 살아 있는 세션 목록과, 그 중 self 가
// 속한 대화(cc) id 를 낸다. **`Pick`(pick.go) 과 `AmendItem`(amend.go) 이 공유하는
// 단일 지점**이다 — 세션 카드를 뽑아(sessionCards) judge 좌표계로 옮기고(LiveSessionsOf),
// 명부(Roster) 위에서 형제 프로젝트의 세션을 합류시킨다(siblingLive). 이 조합을
// 호출부마다 다시 지으면 두 자리가 조용히 어긋난다(siblingLive 의 머리말이 같은
// 것을 경고한다) — 그래서 여기 하나로 묶는다.
//
// proj 는 호출부가 이미 들고 있는 값을 그대로 받는다 — 이 함수 안에서 다시 읽지
// 않는다. `Pick` 은 진입부에서 이미 `GetProject` 를 한 번 했고, 여기서 또 읽으면
// 같은 프로젝트를 두 번 읽는 것뿐이다.
//
// 명부 조회 실패는 이 함수를 실패시키지 않는다 — "형제 없이 진행한다"
// (`d.fail("workspace", …)`로만 고백한다, `Pick` 이 이미 그렇게 하던 것과 같은
// 이유). `sessionCards` 실패는 이 축 전체를 못 낸다는 뜻이라 호출자에게 그대로
// 되돌린다 — 되돌린 뒤 무엇을 하는지(하드 에러로 갚을지, `d.fail` 로 접을지)는
// 호출부마다 다르다: `Pick` 은 쓰기 **전**이라 갚고, `AmendItem` 은 쓰기 **후**라 접는다.
func (s *Service) liveOverlapSessions(ctx context.Context, proj model.Project, self string,
	now time.Time, d *derive) ([]judge.LiveSession, string, error) {

	cards, err := s.sessionCards(ctx, proj, s.cut(now, 0), self, d)
	if err != nil {
		return nil, "", err
	}
	s.attachClaimRefs(ctx, self, cards, d)
	var sib []judge.LiveSession
	if r, rerr := s.Roster(ctx, proj.ID); rerr != nil {
		s.failQuery(ctx, d, "workspace", rerr)
	} else {
		sib = s.siblingLive(ctx, r, proj.ID, s.cut(now, 0), d)
	}
	return LiveSessionsOf(cards, sib), selfCCOf(cards, self), nil
}

// claimHolders 는 보드가 선점 줄로 내는 카드(창 안 카드 · 창 밖 선점)의 세션 id 다 - 끝 관측(holderEnds)을 읽을 카드다.
func claimHolders(v BoardView) []string {
	var out []string
	for _, c := range v.Sessions {
		if len(c.View.Claims) > 0 {
			out = append(out, c.View.Session.ID)
		}
	}
	for _, o := range v.OutsideClaims {
		out = append(out, o.Session.ID)
	}
	return out
}
