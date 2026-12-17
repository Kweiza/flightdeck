package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 랜딩 레인 — 순서(landing_queue)와 배타(resource_hold)를 잇는 전이 한 곳.
//
// 두 표가 무엇을 나눠 갖는지가 이 파일의 전제다:
//
//	landing_queue  : 누가 언제 줄에 섰나. id 가 곧 순번이다. 점유 여부는 안 담는다
//	resource_hold  : 지금 누가 레인을 쥐었나. 부분 유니크 인덱스가 배타의 정본이다
//
// ★ **살아 있는 랜딩 점유에는 반드시 대응하는 살아 있는 줄 행이 있다.** 이 불변식이
// 깨지면 ListLandingQueue 는 아무도 안 보여 주는데 레인은 영영 잡혀 있고, 그 프로젝트의
// 랜딩이 전원 정지한다(복구 수단이 sqlite3 직접 UPDATE 뿐이 된다).
// 그래서 줄 행을 닫는 모든 경로가 같은 트랜잭션에서 점유도 함께 본다 —
// LandReport 는 반납하고, LandLeave 는 자기 점유면 반납하고, ReleaseLaneRow 는 강제 반납한다.
// TestLiveLandingHoldAlwaysHasALiveQueueRow 가 이 축을 동작으로 잠근다.
//
// ★ **ok 는 "랜딩됐다"가 아니다.** 세션이 ok 로 보고하고 레인을 놓았다는 뜻뿐이다.
// item.LandedRef 도 랜딩 이력도 이 값으로 채우지 않는다(model.LandingLeftOK 주석 참조).

// LaneResource 는 랜딩 레인의 자원 이름이다. **이 상수는 이 패키지 하나에 있다** —
// 사본을 다른 패키지에 두면 한쪽만 고쳐진 날 배타가 조용히 두 벌이 되고, 그때 두 세션이
// 서로 다른 이름의 레인을 각자 쥔 채 같은 브랜치에 랜딩한다.
const LaneResource = "landing"

// LandInput 은 줄에 서거나 내 자리를 다시 묻는 인자다.
//
// Resources 가 비면 기존 단일 랜딩 레인({LaneResource})으로 정규화된다 — 자원 집합을
// 아직 안 보내는 호출자(API·MCP 표면, 옛 CLI)가 이 개편 이전과 같은 동작을 그대로 받는다.
type LandInput struct {
	Project, SessionID string
	Resources          []string // 빈 값 = ["landing"]
}

// LandReportInput 은 레인을 쓰고 난 뒤의 보고다.
type LandReportInput struct {
	Project, SessionID string
	Kind               model.LandingLeftKind // ok | fail
	Detail             string
}

// LandLeaveInput 은 줄에서 스스로 빠지는 인자다.
type LandLeaveInput struct{ Project, SessionID, Detail string }

// LandResult 는 land 세 갈래가 공유하는 응답이다.
//
// ★ respond.go 가 이 타입을 그대로 직렬화하므로 json 태그가 REST 계약이자
// CLI 파싱 대상이다. 태그가 어긋나면 CLI 가 오류 없이 0값을 찍는다.
//
// Resources·Blockers 는 자원 집합의 all-or-nothing 취득(Task 3)이 더한 필드다.
// 기존 Position·Holder 는 하위 호환을 위해 유지한다 — Position 은 **가장 뒤인 자원
// 기준**(최악 순번), Holder 는 **첫 blocker 의 점유자**다(렌더·CLI 가 아직 이 둘만 본다).
type LandResult struct {
	State     string        `json:"state"` // turn | waiting | released | left | reclaimed
	RowID     int64         `json:"row_id"`
	Position  int           `json:"position"`            // 1이면 맨 앞. waiting 일 때만 의미 있다(최악 순번)
	Reason    string        `json:"reason,omitempty"`    // reclaimed 일 때 회수 사유
	Holder    *LaneHolder   `json:"holder,omitempty"`    // waiting 일 때 앞사람(blockers[0] 의 점유자와 같은 포인터)
	Resources []string      `json:"resources,omitempty"` // 이 land 가 선 자원 집합(정렬)
	Blockers  []LaneBlocker `json:"blockers,omitempty"`  // waiting 일 때 나를 막는 자원들
	// Scope 는 이 줄 행이 실제로 선 **프로젝트**다. 워크스페이스가 아니면 요청의
	// project 와 같고, 배타 자원이면 루트가 된다(judge.ScopeResource).
	//
	// ★ 채우는 이유: 이 값이 없으면 «내 줄이 어디 있나»를 응답만 보고 못 판정한다.
	// 멤버 세션의 랜딩 레인은 자기 프로젝트에, env:db 은 루트에 있어서 같은 세션의
	// 두 land 호출이 서로 다른 큐를 만지는데, 화면이 그것을 안 말하면 «왜 순번이
	// 이상한가»를 사람이 원장을 열어야 안다.
	Scope string `json:"scope,omitempty"`
	// OtherScopes 는 **다른 스코프에도 내 살아 있는 줄 행이 남아 있다**는 사실이다.
	//
	// ★ 보고·이탈은 한 번에 한 줄만 닫는다(행마다 자원 집합이 다르고, 두 줄을 한 호출로
	// 닫으면 어느 것을 닫았는지가 응답에서 사라진다). 남은 것을 침묵하면 그 줄은
	// 세션이 끝날 때까지 살아 있고, 그 상태는 어느 화면에도 안 뜬다.
	OtherScopes []string `json:"other_scopes,omitempty"`
	// SubprojectDrift 는 차례(turn)에만 싣는 서브 프로젝트 낡음 꼬리다(subproject_tail.go). 정의가 없거나 세션이 다른 프로젝트 것이면
	// 칸이 없다 - 옛 서버도 칸이 없고, 그때 렌더는 아무 말도 안 한다.
	SubprojectDrift *BranchDrift `json:"subproject_drift,omitempty"`
	// Procedure 는 차례(turn)에만 싣는 원격 랜딩 절차다(land_procedure.go). nil 이면 지금처럼(서버가 이 세션의 워크트리를 본다) - 옛
	// 서버도 칸이 없고, 그때 렌더는 아무 말도 안 한다.
	Procedure *LandProcedure `json:"procedure,omitempty"`
}

// LaneBlocker 는 waiting 일 때 나를 막는 자원 하나다.
type LaneBlocker struct {
	Resource       string      `json:"resource"`
	Position       int         `json:"position"`               // 그 자원 줄에서 내 순번(1-based). 0 = 내 행이 그 줄에 안 보인다(어긋남)
	Holder         *LaneHolder `json:"holder,omitempty"`       // 그 자원을 쥔 세션
	FrontRowID     int64       `json:"front_row_id,omitempty"` // 점유는 없지만 내 앞인 줄 행
	FrontSessionID string      `json:"front_session_id,omitempty"`
}

// LaneHolder 는 지금 레인을 쥔 세션이다.
type LaneHolder struct {
	SessionID    string     `json:"session_id"`
	AcquiredAt   time.Time  `json:"acquired_at"`
	LastSignalAt *time.Time `json:"last_signal_at,omitempty"` // nil = 신호가 하나도 없다
}

// LaneView 는 보드·화면이 읽는 레인 전체다 — 프로젝트가 지금 쓰는 자원마다 하나씩,
// 자원별로 갈려 있다(Task 6, 설계 §자원 일반화).
//
// ★ BoardView.Lane 은 *LaneView 다 — nil = 안 읽었다. **그 규율은 이 포인터에만 남는다.**
// LaneView.Resources 자체는 절대 nil 이 아니다(0건 = 빈 슬라이스, LandingLane 의 계약).
// "안 읽었다"와 "질의는 돌았는데 아무도 안 섰다"를 가르는 것은 이제 포인터 쪽 하나뿐이고,
// Resources 안에서는 "이 자원에 아무도 없다"는 애초에 표현되지 않는다 — 자원 우주가
// 줄 행·점유의 합집합이라, 아무도 안 쓴 자원은 이름조차 이 슬라이스에 없다(전 세계 0건은
// len(Resources)==0 하나로 표현된다).
type LaneView struct {
	Resources []ResourceLane `json:"resources"`
	// Unseen 은 ok 로 보고했으나 관측으로 원격에서 아직 못 본 원격 랜딩이다(설계 4.11 4단계 - remoteLandingsUnseen). 보드가 채운다. 칸이
	// 없으면 못 본 것이 없거나 안 쟀다(못 읽었으면 보드의 파생 실패 land-unseen 이 말한다).
	Unseen []LandUnseen `json:"unseen,omitempty"`
}

// ResourceLane 은 자원 하나의 레인이다 — 옛 LaneView 의 Holder·Entries 가 그대로 여기로
// 옮겨왔다. **Entries 가 비었는데 Holder 가 있는 것**은 정상이 아니라 어긋남이다(살아 있는
// 점유에는 반드시 대응하는 살아 있는 줄 행이 있어야 한다는 이 파일 머리의 불변식이 자원
// 하나 기준으로 깨진 것). renderLane·fillLane 이 그 경고를 낸다.
type ResourceLane struct {
	Resource string      `json:"resource"`
	Holder   *LaneHolder `json:"holder,omitempty"`
	Entries  []LaneEntry `json:"entries"`
}

// LaneEntry 는 줄의 한 자리다.
type LaneEntry struct {
	RowID        int64      `json:"row_id"`
	SessionID    string     `json:"session_id"`
	EnqueuedAt   time.Time  `json:"enqueued_at"`
	LastSignalAt *time.Time `json:"last_signal_at,omitempty"`
}

// LaneReleaseResult 는 사람이 한 회수의 결과다.
type LaneReleaseResult struct {
	RowID       int64  `json:"row_id"`
	SessionID   string `json:"session_id"`
	HeldRelease bool   `json:"held_release"` // 점유까지 회수했나(대기 중이면 false)
	JudgmentID  string `json:"judgment_id"`
}

// ─────────────────────────────────────────────────────────────────────────────
// land — 서기 · 보고 · 이탈
// ─────────────────────────────────────────────────────────────────────────────

// Land 는 랜딩 줄에 서거나, 이미 서 있으면 내 자리를 다시 낸다.
//
// ★ 전부 한 트랜잭션 안에서 한다. DSN 이 _txlock=immediate 라 land 끼리 직렬화된다
// (store.go 의 Tx 주석). 그래서 "맨 앞인가" 판정과 취득 사이에 남이 끼어들 수 없다.
//
// ★ **ResourceHeldError 는 오류가 아니라 정상 결과다.** 삼켜서 "너는 N번째"로 바꾸고
// 트랜잭션은 커밋한다. 여기서 롤백하면 줄 행과 순번이 함께 사라져 큐에 영원히
// 한 명만 남고 "순서 큐"라는 이름이 거짓이 된다.
//
// ★ 개정 2026-08-12(Task 3 리뷰) — 이 규율이 **삼키는 지점**은 옮겨졌다. 지금은 판정
// (grantable 루프)의 HeldBy 가 "남이 쥐고 있다"를 먼저 읽어 waiting 으로 접고, 그 뒤의
// 취득 루프(아래 AcquireResource 호출)는 판정이 grantable 이라고 낸 자원만 잡는다.
// 그 취득이 그래도 ResourceHeldError 를 내면 그것은 정상 대기가 아니라 **판정과 취득
// 사이에 불변식이 깨진 것**이다 — tx 가 _txlock=immediate 로 직렬화되고 배타 인덱스
// (resource_one_holder)가 (project,resource) 스코프라, 같은 트랜잭션 안에서 판정이 본
// 자원 상태가 취득 전에 바뀔 경로가 구조적으로 없다. 그래서 이 갈래는 **지금은 도달
// 불가능한 죽은 분기**이고, 도달하면 그 자체가 이 불변식이 깨졌다는 코드 결함의 신호다
// (`return aerr` 로 그대로 올려 롤백하는 이유 — 위 문단의 "삼켜서 waiting 으로" 규율을
// 어기는 것이 아니라, 그 규율이 이미 지킨 뒤에만 도달 가능한 자리라 실제로는 안 밟힌다).
//
// ★ (Task 3 정정) 순서 집행 지점은 이제 자원마다 하나씩이다 — 자원이 안 쥐어져 있으면
// front.ID == mine.ID 비교가 순서를 집행하고(아니면 대기), 자원이 남에게 쥐어져 있으면
// 그 사실 자체가 대기를 정한다(그때는 front 비교를 안 한다 — 맨 앞이든 아니든 남이 쥐고
// 있으면 못 잡는 것은 같다). 옛 문장 "front.ID == mine.ID 비교 하나"는 단일 레인 시절의
// 사실이었고, all-or-nothing 이 되며 자원마다 갈렸다.
//
// 차례를 미는 주체는 **다음 호출**이다(지연 부여). 서버가 남의 이름으로 자원을 잡지 않는다.
// 자원 전체를 한 트랜잭션에서 all-or-nothing 으로 판정·취득한다(부분 취득은 안 한다 —
// 부분 취득은 그 자체가 데드락의 재료다: 서로 다른 자원 하나씩을 쥔 두 세션이 서로의
// 나머지를 기다리면 어느 쪽도 안 풀린다).
func (s *Service) Land(ctx context.Context, in LandInput) (LandResult, error) {
	if err := s.actOnSession(ctx, in.SessionID, "land"); err != nil {
		return LandResult{}, err
	}
	begin := time.Now() // 응답 기한의 시작(driftTail) - 주입 시계가 아니라 실시계다(ctx 마감이 실시계다)
	if strings.TrimSpace(in.Project) == "" || strings.TrimSpace(in.SessionID) == "" {
		return LandResult{}, &RefusedError{What: "land", Reason: "프로젝트나 세션 좌표가 비었다"}
	}
	// ★ 워크스페이스 관문 — 대상 프로젝트가 이 세션이 쓸 수 있는 곳인가(service/workspace.go).
	//   명부 밖 이름은 여기서 끊긴다: 통과시키면 오타 하나가 프로젝트를 하나 만든다.
	project, err := s.GateTargetProject(ctx, in.SessionID, in.Project)
	if err != nil {
		return LandResult{}, err
	}
	in.Project = project // 그 뒤의 조회 · 쓰기는 관문이 판정한 값으로만 한다
	// ★ 정정(2026-08-12, 리뷰 Important #2) — 빈 값 판정은 **정규화 전** 원본으로 한다.
	// normalizeResources 뒤엔 빈 입력도 항상 {LaneResource} 가 되어 판정 자체가 불가능해진다.
	// 이 값은 아래 재진입 대조에서 쓴다: 호출자가 자원을 아예 안 준 재진입(맨몸 `fd lane
	// wait`가 정확히 이 모양이다)은 "다른 집합"이 아니라 "네가 아는 그 집합"이라 거절 대상이
	// 아니다.
	callerGaveResources := len(in.Resources) > 0
	resources := normalizeResources(in.Resources)
	// ★ 정정(2026-08-12, 리뷰 Important #1) — 자원 이름은 여기서도 검증한다.
	// store.EnqueueLanding 이 같은 검증(store.ValidateResourceName)을 이미 돌리지만, 그
	// 오류는 평범한 error 라 internal/api.ClassifyError 의 화이트리스트(RefusedError·
	// ClaimHeldError…)를 못 타고 500 으로 나간다. 공백·한글이 든 경로를 그대로 자원 이름에
	// 준 흔한 실수가 "서버가 고장났다"로 보이면 안 된다 — 여기서 감싸 400(refused)으로 낸다.
	for _, r := range resources {
		if err := store.ValidateResourceName(r); err != nil {
			return LandResult{}, &RefusedError{What: "land", Reason: err.Error(),
				Guidance: "자원 이름은 [A-Za-z0-9._/:-] 1~200자다 — 경로 자원은 path:<경로> 모양이고, " +
					"공백·한글이 든 경로는 이 축의 자원이 될 수 없다."}
		}
	}
	// ★ **자원 스코프를 여기서 정한다.** 워크스페이스가 있으면 배타 자원(`landing`·`path:`
	//   외)은 루트 프로젝트 스코프로 접힌다 — 멤버 둘이 같은 스테이징을 동시에 잡는 것을
	//   막는 유일한 축이다(judge.ScopeResource 의 머리말).
	//
	// ★ **한 줄에 두 스코프를 못 담는다.** 줄 행은 자원 집합 하나에 행 하나이고 그 행의
	//   project 는 하나다. 섞인 요청을 어느 쪽으로 접어도 틀리므로(judge.ScopeSet) 거절한다.
	scope, serr := s.resourceScope(ctx, in.Project, resources)
	if serr != nil {
		return LandResult{}, serr
	}
	// ★ 시각을 **한 번만** 잡아 줄 서기와 취득 둘에 같은 값을 넘긴다.
	//   ① 저장층이 각자 실시계를 찍으면 화면(주입된 시계로 now 를 잡는다)과 갈려
	//      대기·획득 두 경과가 통째로 거짓이 된다 — 이 함수가 그 시계의 유일한 출처다.
	//   ② 둘을 따로 찍으면 같은 트랜잭션에서 취득한 행의 획득 경과가 대기 경과보다
	//      미세하게 짧아진다. 같은 순간에 일어난 일이므로 같은 값이어야 한다.
	now := s.now()
	var out LandResult
	err = s.st.Tx(ctx, func(t *store.Tx) error {
		// 시도를 **먼저** 예약한다 — 롤백돼도 남는다. 끝에 두면 성공한 것만 세게 되고,
		// 그러면 §10 의 "세션당 쓰기 호출 수"가 대기 폴링의 비용을 못 본다.
		t.LogEvent("lane.land", in.Project, in.SessionID,
			map[string]any{"mode": "acquire", "resources": len(resources)})

		mine, err := t.EnqueueLanding(scope, in.SessionID, resources, now)
		if err != nil {
			return err
		}
		if !equalStringSlices(mine.Resources, resources) {
			// ★ 정정(2026-08-12, 리뷰 Important #2) — 호출자가 자원을 **명시하지 않은**
			// 재진입은 거절하지 않는다. 빈 요청은 "다른 집합"이 아니라 "네가 아는 그 집합"이다.
			// 맨몸 `fd lane wait`(--resource 없음)가 정확히 이 모양으로 재진입한다 — 정규화가
			// 그 빈 요청을 {LaneResource} 로 접고, 그것이 실제로 선 {r1,r2} 와 어긋나 보여
			// 여기서 거절되면 "leave 로 빠져라"는 안내가 뒤따르는데, 그 안내를 따르면 순번을
			// 잃는다(맨 뒤로 다시 선다). 실제로는 아무것도 안 바꾸겠다는 뜻이므로 mine.Resources
			// 를 그대로 채택하고 진행한다 — 아래는 이미 mine.Resources 를 쓰므로 별도 대입은
			// 필요 없다. **명시적으로 다른 집합을 준 경우만** 거절한다.
			if callerGaveResources {
				// 재진입인데 집합이 다르다 — store 는 기존 행을 그대로 냈고(재진입 안전),
				// 거절은 여기서 한다. 조용히 기존 집합으로 진행하면 세션은 요청한 자원을
				// 기다린다고 믿는데 실제로는 다른 줄에 서 있다(재진입 결함 그 자체다).
				return &RefusedError{What: "land",
					Reason: fmt.Sprintf("이미 자원 %s 로 줄에 서 있다(행 %d) — 요청한 %s 와 다르다",
						strings.Join(mine.Resources, " "), mine.ID, strings.Join(resources, " ")),
					Guidance: "집합을 바꾸려면 land(leave:\"사유\") 로 빠진 뒤 다시 서라 — 순번은 잃는다(맨 뒤)."}
			}
		}
		out = LandResult{State: "waiting", RowID: mine.ID, Resources: mine.Resources, Scope: scope}

		// all-or-nothing 판정: 모든 자원에서 (내 행이 최선두) 그리고 (빈 레인이거나 내가 점유자).
		// tx 가 _txlock=immediate 로 직렬화되므로 판정과 취득 사이에 남이 못 끼어든다.
		grantable := true
		var blockers []LaneBlocker
		heldByMe := map[string]bool{}
		for _, r := range mine.Resources {
			front, ferr := t.FrontLandingRowFor(scope, r)
			if ferr != nil {
				return ferr // 방금 넣었으므로 ErrNotFound 는 불가능하다
			}
			held, herr := t.HeldBy(scope, r)
			switch {
			case herr == nil && held.SessionID == in.SessionID:
				heldByMe[r] = true // 재진입 — 이미 내 것이다. front 와 무관하게 통과다
			case herr == nil:
				// 남이 쥐었다(정상 대기 또는 "맨 앞인데 남이 쥔" 어긋남 — 어느 쪽이든
				// 취득 불가라는 사실은 같고, 어긋남을 푸는 것은 사람의 회수다).
				grantable = false
				blockers = append(blockers, LaneBlocker{Resource: r,
					Holder: &LaneHolder{SessionID: held.SessionID, AcquiredAt: held.AcquiredAt}})
			case errors.Is(herr, store.ErrNotFound):
				if front.ID != mine.ID {
					grantable = false
					blockers = append(blockers, LaneBlocker{Resource: r,
						FrontRowID: front.ID, FrontSessionID: front.SessionID})
				}
			default:
				return herr
			}
		}

		if grantable {
			for _, r := range mine.Resources {
				if heldByMe[r] {
					continue // 재확인이지 부여가 아니다 — grant 를 다시 세지 않는 기존 규율
				}
				if _, aerr := t.AcquireResource(scope, r, store.Holder{SessionID: in.SessionID}, now); aerr != nil {
					return aerr // 판정 직후라 ResourceHeldError 는 어긋남뿐이다 — 그대로 올려 롤백한다
				}
			}
			out.State = "turn"
			out.Position = 1
			if len(heldByMe) < len(mine.Resources) {
				t.LogEvent("lane.grant", in.Project, in.SessionID,
					map[string]any{"row": mine.ID, "resources": len(mine.Resources)})
			}
			return nil
		}

		// 자원별 순번을 채운다. Position(대표값)은 최악 순번이다.
		for i := range blockers {
			pos, perr := s.resourcePosition(t, scope, blockers[i].Resource, mine.ID)
			if perr != nil {
				return perr
			}
			blockers[i].Position = pos
			if pos > out.Position {
				out.Position = pos
			}
		}
		out.Blockers = blockers
		if len(blockers) > 0 && blockers[0].Holder != nil {
			// ★ 포인터를 공유한다(사본이 아니다) — 아래 커밋 후 신호 채움이 Blockers 를
			// 훑으며 이 값을 채우면 out.Holder 도 **같은 메모리**를 가리키므로 자동으로
			// 채워진다. 대표 필드를 사본으로 두면 여기서 채운 값과 별도로 한 번 더
			// 신호를 물어야 하고(중복 질의), 두 값이 갈릴 자리가 생긴다.
			out.Holder = blockers[0].Holder
		}
		return nil
	})
	// ★ 앞사람의 마지막 신호는 **커밋 뒤에** 읽는다. 트랜잭션 안에서 다른 커넥션으로 읽으면
	//   쓰기 잠금을 쥔 채 커넥션 풀(상한 8)을 기다리는 자리가 생기고, 그 대기 동안 다른 land
	//   전부가 busy_timeout 만큼 선다. 이 값은 사람이 나이를 재는 표시용이라 커밋 직후 시점으로 충분하다.
	//
	// ★ Blockers 전체를 훑어 채운다(Holder 하나가 아니다) — waiting 은 자원마다 다른
	//   점유자를 가질 수 있다. out.Holder 는 blockers[0].Holder 와 **같은 포인터**이므로
	//   이 루프의 첫 반복이 이미 out.Holder 도 채운다. 그래서 out.Holder 를 따로 또
	//   채우는 코드는 없다 — 있었다면 그 자체가 중복 질의였을 것이다.
	if err == nil {
		for i := range out.Blockers {
			if h := out.Blockers[i].Holder; h != nil {
				h.LastSignalAt, _ = s.lastSignal(ctx, h.SessionID)
			}
		}
	}
	if err != nil {
		s.logFail(ctx, "lane.land", in.Project, in.SessionID, err, failAbout{})
		s.log.ErrorContext(ctx, "랜딩 줄 서기 실패",
			"project", clip(in.Project, 64), "session_id", clip(in.SessionID, 64),
			"error", err.Error())
		return LandResult{}, err
	}
	// ★ **처방이 지정한 행동을 여기서 닫는다(2026-08-09).** `lane-turn` 이 시키는 것은
	//   `land()` 이고 그 확인이 지나는 통로는 이 한 줄뿐이다 — note·finish 는 이 키를
	//   일부러 안 닫는다(judge.AckedByLand). 그 전까지 이 축은 정확히 반대 신호를 쟀다.
	//
	//   **커밋 뒤에 부른다.** ack 은 계측이고 줄 서기는 정합이라, 계측 하나가 실패했다고
	//   줄 행과 순번을 되돌리면 이 파일이 가장 조심하는 사고가 된다(finish.go 의 같은 규율).
	//   판정은 service/prescribe.go 에 있다 — 이 파일은 자기가 응답한 행 번호만 넘긴다.
	//
	//   재진입(이미 내가 쥔 채 다시 부른 경우)도 turn 이라 여기 온다. 그때는 그 키가 이미
	//   닫혀 있어 빈 ack 이 안 남는다(ackPrescriptionsMatching 의 "열린 것만" 규율).
	if out.State == "turn" && out.RowID > 0 {
		s.ackLaneTurn(ctx, in.Project, in.SessionID, out.RowID)
	}
	// ★ 낡음 꼬리는 차례를 쥔 **뒤**, 응답 기한의 남은 몫 안에서 짓는다 - 넘기면 꼬리만 미확인이고 차례는 그대로 성공이다.
	if out.State == "turn" {
		out.Procedure = s.landProcedure(ctx, begin, in.Project, in.SessionID)
		out.SubprojectDrift = s.driftTail(ctx, begin, landSite, in.Project, in.SessionID)
	}
	s.log.InfoContext(ctx, "랜딩 줄",
		"project", in.Project, "session_id", in.SessionID,
		"mode", out.State, "count", out.Position)
	return out, nil
}

// LandReport 는 레인을 쓰고 난 결과를 보고하고 레인을 놓는다.
//
// ★ **먼저 내 살아 있는 줄 행을 본다.** 이 행의 자원 집합이 반납 대상이다 — Task 3 이
// 자원 집합을 행 하나에 묶었으므로(landing_queue_resource), "무엇을 반납할지"는 이제
// HeldBy(LaneResource) 하나가 아니라 행이 정한다. 행이 없으면 "회수됐다"로 답한다 —
// 여기서 줄 행을 ok 로 닫으면 "성공적으로 랜딩했다"는 거짓 기록이 원장에 남고, 회수
// 사유는 덮여 사라진다.
//
// ★ **"hold-without-row" 어긋남 치유는 자원 집합판으로 남아 있다(★ 정정 2026-08-12).**
// 행을 먼저 읽으므로 행의 자원 집합으로 "무엇을 반납할지"를 정하는 것이 기본이지만,
// 행이 아예 없을 때는 `ListHeld`로 내가 쥔 자원을 **전부** 걷어 반납한다 — 여기서
// laneNotMine 으로만 빠지면 그 자원의 프로그램적 탈출구가 0 이 된다: ReleaseLaneRow 도
// 행 번호를 전제하므로(살아 있는 줄에서만 대상을 찾는다) 남는 복구 수단이 sqlite3
// 직접 UPDATE 뿐이 된다 — 최초 계획은 이 갈래를 빠뜨렸고 구현 중 실측(전건 시험에서
// 드러난 회귀 둘)이 그 결함을 잡아 계획을 정정했다.
func (s *Service) LandReport(ctx context.Context, in LandReportInput) (LandResult, error) {
	if err := s.actOnSession(ctx, in.SessionID, "land report"); err != nil {
		return LandResult{}, err
	}
	if strings.TrimSpace(in.Project) == "" || strings.TrimSpace(in.SessionID) == "" {
		return LandResult{}, &RefusedError{What: "land report", Reason: "프로젝트나 세션 좌표가 비었다"}
	}
	// ★ 워크스페이스 관문 — 대상 프로젝트가 이 세션이 쓸 수 있는 곳인가(service/workspace.go).
	//   명부 밖 이름은 여기서 끊긴다: 통과시키면 오타 하나가 프로젝트를 하나 만든다.
	project, err := s.GateTargetProject(ctx, in.SessionID, in.Project)
	if err != nil {
		return LandResult{}, err
	}
	in.Project = project // 그 뒤의 조회 · 쓰기는 관문이 판정한 값으로만 한다
	if in.Kind != model.LandingLeftOK && in.Kind != model.LandingLeftFail {
		return LandResult{}, &RefusedError{What: "land report",
			Reason: fmt.Sprintf("보고 종류는 ok 또는 fail 이어야 한다(받은 값 %q)", clip(string(in.Kind), 32)),
			Guidance: "줄 서 놓고 그만두는 것은 leave 다. finish 는 마무리가 함께 닫고, " +
				"force 는 사람이 회수할 때만 붙는다."}
	}
	// 사유 필수 판정을 여기서 먼저 한다 — 스키마 CHECK 는 최종 방어이지 1차 방어가 아니다.
	if err := store.ValidateLandingLeave(in.Kind, in.Detail); err != nil {
		return LandResult{}, &RefusedError{What: "land report", Reason: err.Error(),
			Guidance: "다음 사람이 \"다시 서면 통과할 종류인가\"에 답할 수 있어야 한다 — 한 줄이면 된다."}
	}

	// ★ **어느 스코프의 줄인가를 먼저 정한다.** 워크스페이스에서는 내 줄 행이 자기
	//   프로젝트(랜딩)에 있을 수도 루트(배타 자원)에 있을 수도 있다 — 한 자리만 보면
	//   나머지 한 자리의 줄이 영영 안 닫히고, 그 상태가 「내 레인이 아니다」라는
	//   정상적으로 보이는 문장으로 나온다(laneScopes 의 머리말).
	scope, others := s.pickLaneScope(ctx, in.Project, in.SessionID)
	var out LandResult
	err = s.st.Tx(ctx, func(t *store.Tx) error {
		t.LogEvent("lane.report", scope, in.SessionID, map[string]any{
			"mode": string(in.Kind), "bytes": len(in.Detail),
		})

		// 내 살아 있는 줄 행을 먼저 읽는다 — 이 행의 자원 집합이 반납 대상이다.
		row, rerr := t.LiveLandingRow(scope, in.SessionID)
		switch {
		case rerr == nil:
			out.RowID, out.Resources = row.ID, row.Resources
		case errors.Is(rerr, store.ErrNotFound):
			// 줄 행이 없다. **그래도 내가 쥔 자원이 있으면 반납한다** — 점유는 있는데
			// 행이 없는 것은 두 표가 어긋난 상태이고(lane.divergent), 여기서 laneNotMine
			// 으로 빠지면 그 자원의 프로그램적 탈출구가 0 이 된다: ReleaseLaneRow 도
			// 행 번호를 전제하므로 복구 수단이 sqlite3 직접 UPDATE 뿐이 된다.
			// 기존 hold-without-row 갈래의 자가치유 규율을 자원 집합판으로 복원한 것이
			// 이 갈래다.
			held, herr := t.ListHeld(scope)
			if herr != nil {
				return herr
			}
			mineCount := 0
			for _, h := range held {
				if h.SessionID != in.SessionID {
					continue
				}
				if err := t.ReleaseResource(scope, h.Resource, store.Holder{SessionID: in.SessionID}); err != nil {
					return err
				}
				mineCount++
			}
			if mineCount == 0 {
				// 행도 없고 쥔 것도 없다 — 회수됐거나 선 적이 없다. 사실만 답한다.
				return s.laneNotMine(t, scope, in.SessionID, &out)
			}
			t.LogEvent("lane.divergent", scope, in.SessionID,
				map[string]any{"mode": "report", "state": "hold-without-row", "count": mineCount})
			out.State = "released"
			return nil
		default:
			return rerr
		}
		// 행 자원 중 내가 쥔 것을 전부 반납한다. 하나도 안 쥐었으면 "내 레인이 아니다"다.
		mineCount := 0
		for _, r := range row.Resources {
			held, herr := t.HeldBy(scope, r)
			if herr != nil && !errors.Is(herr, store.ErrNotFound) {
				return herr
			}
			if herr == nil && held.SessionID == in.SessionID {
				if err := t.ReleaseResource(scope, r, store.Holder{SessionID: in.SessionID}); err != nil {
					return err
				}
				mineCount++
			}
		}
		if mineCount == 0 {
			// 줄엔 있는데 아무것도 안 쥐었다 = 아직 차례가 아니거나 회수됐다.
			return s.laneNotMine(t, scope, in.SessionID, &out)
		}
		if mineCount < len(row.Resources) {
			// all-or-nothing 이 지켜졌다면 없는 모양이다 — 어긋남을 원장에 남기고 계속한다
			// (기존 lane.divergent 규율: 여기서 멈추면 아무도 못 잡는 레인이 남는다).
			t.LogEvent("lane.divergent", scope, in.SessionID,
				map[string]any{"mode": "report", "state": "partial-hold", "count": mineCount})
		}
		if err := t.CloseLandingRowBySession(scope, in.SessionID, in.Kind, in.Detail); err != nil {
			return err
		}
		out.State = "released"
		return nil
	})
	out.Scope, out.OtherScopes = scope, others
	if err != nil {
		s.logFail(ctx, "lane.report", scope, in.SessionID, err, failAbout{Mode: string(in.Kind)})
		s.log.ErrorContext(ctx, "랜딩 보고 실패",
			"project", clip(scope, 64), "session_id", clip(in.SessionID, 64),
			"mode", string(in.Kind), "error", err.Error())
		return LandResult{}, err
	}
	s.log.InfoContext(ctx, "랜딩 보고",
		"project", scope, "session_id", in.SessionID,
		"mode", string(in.Kind), "state", out.State)
	return out, nil
}

// LandLeave 는 줄에서 스스로 빠진다. **레인 미보유여도 성립한다** —
// 줄 서 놓고 포기한 세션이 스스로 빠지는 유일한 길이다.
//
// ★ 쥐고 있으면 점유도 함께 놓는다 — 이제 **행의 자원 집합 전부**를 훑는다(Task 4).
// 줄 행만 닫으면 "대응하는 줄 행이 없는 살아 있는 점유"가 남아 그 프로젝트의 랜딩이
// 전원 정지한다(파일 위쪽의 불변식). 행이 아예 없으면(줄에 안 서 있다) 반납할 자원
// 집합 자체가 없으니 아래 루프는 그냥 안 돈다 — 이탈은 그래도 멱등하게 성립한다.
//
// ★ **hold-without-row 자가치유도 여기 있다(★ 정정 2026-08-12, LandReport 와 같은 결함).**
// 행이 없다고 반납 루프를 건너뛰기만 하면, 점유는 있는데 행이 없는 어긋난 상태에서
// leave 가 거짓 "left" 를 반환하며 점유를 영영 안 놓는다 — LandReport 를 고칠 때 놓쳤던
// 자리다(리뷰 실측 재현). `ListHeld` 로 걷어 반납하는 것은 아래 `ErrNotFound` 갈래에서
// 한다.
func (s *Service) LandLeave(ctx context.Context, in LandLeaveInput) (LandResult, error) {
	if err := s.actOnSession(ctx, in.SessionID, "land leave"); err != nil {
		return LandResult{}, err
	}
	if strings.TrimSpace(in.Project) == "" || strings.TrimSpace(in.SessionID) == "" {
		return LandResult{}, &RefusedError{What: "land leave", Reason: "프로젝트나 세션 좌표가 비었다"}
	}
	// ★ 워크스페이스 관문 — 대상 프로젝트가 이 세션이 쓸 수 있는 곳인가(service/workspace.go).
	//   명부 밖 이름은 여기서 끊긴다: 통과시키면 오타 하나가 프로젝트를 하나 만든다.
	project, err := s.GateTargetProject(ctx, in.SessionID, in.Project)
	if err != nil {
		return LandResult{}, err
	}
	in.Project = project // 그 뒤의 조회 · 쓰기는 관문이 판정한 값으로만 한다
	if err := store.ValidateLandingLeave(model.LandingLeftLeave, in.Detail); err != nil {
		return LandResult{}, &RefusedError{What: "land leave", Reason: err.Error(),
			Guidance: "왜 줄에서 빠지는지 한 줄이면 된다 — 사유 없는 이탈은 나중에 되짚을 수 없다."}
	}

	// LandReport 와 같은 판정이다 — 내 줄이 자기 프로젝트에 있을 수도 루트에 있을 수도 있다.
	scope, others := s.pickLaneScope(ctx, in.Project, in.SessionID)
	var out LandResult
	err = s.st.Tx(ctx, func(t *store.Tx) error {
		t.LogEvent("lane.leave", scope, in.SessionID, map[string]any{"bytes": len(in.Detail)})

		row, rerr := t.LiveLandingRow(scope, in.SessionID)
		switch {
		case rerr == nil:
			out.RowID, out.Resources = row.ID, row.Resources
		case errors.Is(rerr, store.ErrNotFound):
			// 줄에 안 서 있다. 오류로 올리지 않는다 — 이탈은 멱등해야 한다
			// (item.go 의 ReleaseClaim 과 같은 규율). **그래도 내가 쥔 자원이 있으면
			// 반납한다** — 점유는 있는데 행이 없는 것은 두 표가 어긋난 상태이고
			// (LandReport 의 같은 갈래 참고), 여기서 안 놓으면 그 자원의 프로그램적
			// 탈출구가 leave 쪽에서도 사라진다.
			held, herr := t.ListHeld(scope)
			if herr != nil {
				return herr
			}
			mineCount := 0
			for _, h := range held {
				if h.SessionID != in.SessionID {
					continue
				}
				if err := t.ReleaseResource(scope, h.Resource, store.Holder{SessionID: in.SessionID}); err != nil {
					return err
				}
				mineCount++
			}
			if mineCount > 0 {
				t.LogEvent("lane.divergent", scope, in.SessionID,
					map[string]any{"mode": "leave", "state": "hold-without-row", "count": mineCount})
			}
			// mineCount==0 이면 행도 없고 쥔 것도 없다 — 기존 멱등 통과 그대로
			// (row.Resources 가 비어 있으니 아래 루프는 range 가 그냥 안 돈다).
		default:
			return rerr
		}

		// 행의 자원 중 내가 쥔 것을 전부 반납한다(행이 없으면 range 가 안 돈다 —
		// 위 ErrNotFound 갈래가 그 경우를 이미 처리했다).
		for _, r := range row.Resources {
			held, herr := t.HeldBy(scope, r)
			switch {
			case herr == nil && held.SessionID == in.SessionID:
				if err := t.ReleaseResource(scope, r, store.Holder{SessionID: in.SessionID}); err != nil {
					return err
				}
			case herr == nil, errors.Is(herr, store.ErrNotFound):
				// 남이 쥐었거나 아무도 안 쥐었다. 남의 점유는 건드리지 않는다.
			default:
				return herr
			}
		}

		if err := t.CloseLandingRowBySession(scope, in.SessionID, model.LandingLeftLeave, in.Detail); err != nil {
			return err
		}
		out.State = "left"
		return nil
	})
	out.Scope, out.OtherScopes = scope, others
	if err != nil {
		s.logFail(ctx, "lane.leave", scope, in.SessionID, err, failAbout{})
		s.log.ErrorContext(ctx, "랜딩 줄 이탈 실패",
			"project", clip(scope, 64), "session_id", clip(in.SessionID, 64),
			"error", err.Error())
		return LandResult{}, err
	}
	s.log.InfoContext(ctx, "랜딩 줄 이탈",
		"project", in.Project, "session_id", in.SessionID, "count", out.RowID)
	return out, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// 레인 읽기 · 회수
// ─────────────────────────────────────────────────────────────────────────────

// LandingLane 은 지금 줄과 점유자를 **자원별로** 낸다(Task 6). 읽기 전용이라 트랜잭션을
// 안 거친다(WAL).
//
// ★ Resources 는 **절대 nil 이 아니다.** 0건은 빈 슬라이스여야 하고, "안 읽었다"는
// 호출부가 *LaneView 를 nil 로 두어 표현한다(LaneView 타입 주석 참고). 여기서 접으면
// 화면이 둘을 구분 못 한다. ResourceLane.Entries 도 마찬가지로 절대 nil 이 아니다.
//
// ★ 두 질의(줄·점유)는 트랜잭션 밖의 별개 스냅숏이라 그 사이의 land 커밋이 자원 하나
// 기준으로 **거짓 정합 어긋남**을 만들 수 있다 — 옛 단일 레인 시절과 같은 자리다(WAL +
// database/sql 커넥션 풀이라 각자 자기 읽기 스냅숏을 가진다). holdWithoutRow 가 어긋나
// 보이는지(점유는 있는데 그 세션의 행이 그 자원을 담은 채 안 보이는지)를 재는 순수 함수이고,
// 참이면 줄을 **한 번만, 전체를** 다시 읽는다 — 자원별로 따로 재확인하지 않는다.
//
//   - **트랜잭션으로 묶지 않는다** — DSN 이 _txlock=immediate 라 읽기 하나에 쓰기 잠금을
//     잡고, 그러면 보드를 볼 때마다 그 프로젝트의 land 전부가 선다. 이 함수 머리의
//     "읽기 전용이라 트랜잭션을 안 거친다"는 판정과 정합하는 쪽이 재확인이다.
//   - 재확인에도 남는 창이 있다: 재확인 자체와 점유 조회 사이에 새 커밋이 끼면 같은 거짓
//     ⚠ 가 다시 날 수 있다. 그 창을 점유자 재조회로 더 좁히는 안은 옛 단일 레인 코드가 이미
//     기각했다 — 비용(+질의)만 늘고 얻는 것은 확률뿐이라서다(그 갈래를 조회 실패까지
//     넓히면 진짜 어긋남을 삼키는 사고가 된다). 자원이 여럿으로 갈린 지금도 같은 트레이드
//     오프라 재확인을 그 이상 늘리지 않는다.
//   - 반대로 **진짜 어긋남**(재확인해도 그대로인 것)은 절대 안 삼킨다 —
//     TestLandingLaneStillReportsRealDivergenceAfterTheRecheck 가 그 축을(단일 자원 "landing"
//     기준으로) 잠그고, TestLandingLaneShowsHoldWithoutRowPerResource 가 그 축이 자원이
//     여럿일 때도 유지되는지를 잠근다.
//
// ★ 신호는 **세션당 한 번만** 묻는다(아래 signals 맵) — 자원 여럿에 겹치는 세션이 정상이라
// (한 세션이 {r1,r2} 로 서면 두 ResourceLane 모두에 그 세션의 항목이 생긴다) 자원 절마다
// 다시 물으면 같은 세션을 자원 수만큼 중복해서 묻는다.
func (s *Service) LandingLane(ctx context.Context, project string) (LaneView, error) {
	if strings.TrimSpace(project) == "" {
		return LaneView{}, &RefusedError{What: "lane", Reason: "project 가 비었다"}
	}
	rows, err := s.st.ListLandingQueue(ctx, project) // model.LandingRow.Resources 를 담아 온다
	if err != nil {
		return LaneView{}, err
	}
	holds, err := s.st.ListHeld(ctx, project) // 살아 있는 점유 전부(자원 무관) — store/resource.go:295
	if err != nil {
		return LaneView{}, err
	}
	// 재확인(위 함수 주석의 자원판): 점유가 있는데 그 세션의 행이 그 자원을 담은 채 어느
	// 줄에도 없으면 한 번만 다시 읽는다.
	if holdWithoutRow(holds, rows) {
		fresh, ferr := s.st.ListLandingQueue(ctx, project)
		if ferr != nil {
			return LaneView{}, ferr
		}
		rows = fresh
	}

	// 자원 우주 = 줄 행들의 자원 ∪ 점유의 자원. 이름순 — 화면이 매번 같은 순서로 읽혀야
	// 사람이 회수를 판정할 때 "아까 본 자리"가 유지된다.
	names := map[string]bool{}
	for _, r := range rows {
		for _, res := range r.Resources {
			names[res] = true
		}
	}
	holdBy := map[string]model.ResourceHold{} // ListHeld 원소는 model.ResourceHold 다(store/resource.go:273)
	for _, h := range holds {
		names[h.Resource] = true
		holdBy[h.Resource] = h
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)

	// 신호는 세션당 한 번만 묻는다 — 위 함수 주석의 근거.
	signals := map[string]*time.Time{}
	sig := func(sid string) *time.Time {
		if v, ok := signals[sid]; ok {
			return v
		}
		at, _ := s.lastSignal(ctx, sid)
		signals[sid] = at
		return at
	}

	out := LaneView{Resources: make([]ResourceLane, 0, len(sorted))}
	for _, name := range sorted {
		lane := ResourceLane{Resource: name, Entries: []LaneEntry{}}
		if h, ok := holdBy[name]; ok {
			lane.Holder = &LaneHolder{SessionID: h.SessionID, AcquiredAt: h.AcquiredAt,
				LastSignalAt: sig(h.SessionID)}
		}
		for _, r := range rows {
			// 관측 실패와 "신호 없음"은 화면에서 둘 다 빈칸이다 — 사람이 다시 물으면 되고,
			// 실패 사유는 WARN 에 남는다(sig 안의 lastSignal 이 그 규율을 그대로 쓴다).
			if !containsString(r.Resources, name) {
				continue
			}
			lane.Entries = append(lane.Entries, LaneEntry{RowID: r.ID, SessionID: r.SessionID,
				EnqueuedAt: r.EnqueuedAt, LastSignalAt: sig(r.SessionID)})
		}
		out.Resources = append(out.Resources, lane)
	}
	return out, nil
}

// holdWithoutRow 는 살아 있는 점유 중 대응하는 살아 있는 줄 행이 없는 것이 있는지 본다.
// 순수 함수다. 세션이 같아도 그 행이 이 자원을 안 담았으면 어긋남이다(containsString 으로
// 자원까지 맞춰 본다) — 옛 rowsHaveSession 은 세션만 봤는데, 자원 개편이 그 축을 흡수했다.
func holdWithoutRow(holds []model.ResourceHold, rows []model.LandingRow) bool {
	for _, h := range holds {
		found := false
		for _, r := range rows {
			if r.SessionID == h.SessionID && containsString(r.Resources, h.Resource) {
				found = true
				break
			}
		}
		if !found {
			return true
		}
	}
	return false
}

// ReleaseLaneRow 는 사람이 줄 행 하나를 회수한다. **대상은 레인이 아니라 줄 행이다** —
// 점유 중이든 대기 중이든 같은 문법으로 빠져야 죽은 대기자도 큐에서 나온다.
//
// 한 트랜잭션에서 셋을 한다: (점유가 그 세션의 것이면) 강제 반납 → 줄 행을 force 로 닫기 →
// 판단(decision) 남기기. 행위자는 ctx 의 주체다(principalOf). claimed 는 요청 본문이 적은 이름(CLI 의 --actor)이고 자기
// 신고로만 남는다.
//
// ★ 판단은 left_detail 의 **사본이 아니다.** left_detail 은 사람이 친 한 줄이고, 판단은
// 거기에 서버가 관측한 것(점유 경과·마지막 신호 나이·그때 줄에 있던 사람)을 더한 넓은
// 기록이다. 담는 것이 다르므로 "어느 쪽이 정본인가"가 생기지 않는다.
func (s *Service) ReleaseLaneRow(ctx context.Context, project string, rowID int64, claimed, reason string) (LaneReleaseResult, error) {
	out, err := s.ReleaseLane(ctx, LaneReleaseInput{Project: project, RowID: rowID, Claimed: claimed, Reason: reason})
	return out.Result, err
}

// LaneReleaseInput 은 줄 행 회수 하나다. ExpectedSession · ExpectedHeld 는 화면이 본 그 행의 세션과 그 세션이 자원을 쥐고 있었나다 -
// nil 은 「안 보냈다」(REST · CLI). 대기 중이던 행이 그 사이 점유로 바뀌었으면 사람은 「죽은 대기자」를 판정했지 「돌던 랜딩」을 끊기로
// 한 것이 아니다 - 그래서 점유 여부까지 맞댄다. Idem 은 업무 트랜잭션 멱등 몫이다.
type LaneReleaseInput struct {
	Project         string
	RowID           int64
	Claimed, Reason string
	ExpectedSession *string
	ExpectedHeld    *bool
	Idem            TxIdem
}

// LaneRowNow 는 줄 행 회수 409 의 지금 그 행이다. 409 는 행이 줄에 있을 때만이라 Live 는 늘 참이다(빠진 행은 404) - 칸은 응답 꼴을 지킨다.
type LaneRowNow struct {
	Live    bool   `json:"live"`
	Session string `json:"session"`
	Held    bool   `json:"held"`
}

// ReleaseLane 은 ReleaseLaneRow 의 본체다(본 상태 · 판정 순서 · 멱등 규칙은 recover.go 머리말의 한 규칙).
func (s *Service) ReleaseLane(ctx context.Context, in LaneReleaseInput) (TxOutcome[LaneReleaseResult], error) {
	project, rowID, claimed := in.Project, in.RowID, in.Claimed
	if strings.TrimSpace(project) == "" {
		return TxOutcome[LaneReleaseResult]{}, &RefusedError{What: "lane release", Reason: "project 가 비었다"}
	}
	if rowID <= 0 {
		return TxOutcome[LaneReleaseResult]{}, &RefusedError{What: "lane release",
			Reason:   fmt.Sprintf("줄 행 번호가 %d 다 — 회수 대상은 줄 행 하나다", rowID),
			Guidance: "번호는 보드의 레인 절과 fd lane 목록이 낸다."}
	}
	if (in.ExpectedSession == nil) != (in.ExpectedHeld == nil) {
		return TxOutcome[LaneReleaseResult]{}, &RecoverBadRequestError{Code: CodeExpectedMissing,
			Reason: "본 줄 행은 세션(expected_session)과 점유 여부(expected_held)를 함께 싣는다"}
	}
	reason, err := normalizeRecoverReason(in.Reason)
	if err != nil {
		return TxOutcome[LaneReleaseResult]{}, err
	}
	// 본 줄 행을 실은 요청이 화면이다 - 화면의 사유 규칙(4~2000 룬)을 잰다. REST · CLI 는 비지 않음만 잰다(옛 문면 그대로).
	screen := in.ExpectedSession != nil
	switch {
	case screen:
		if err := CheckRecoverReason(reason); err != nil {
			return TxOutcome[LaneReleaseResult]{}, err
		}
	case reason == "":
		return TxOutcome[LaneReleaseResult]{}, &RefusedError{What: "lane release",
			Reason:   "회수 사유가 비었다",
			Guidance: "사유가 원장에 안 남는 회수는 나중에 \"왜 남의 실행이 깨졌나\"에 답할 수 없다."}
	}
	now := s.now()

	// ★ 마지막 신호는 트랜잭션 **밖에서** 먼저 읽는다. 신호 표를 트랜잭션 안에서 읽으려면
	//   다른 커넥션이 필요한데, 쓰기 잠금을 쥔 채 커넥션 풀(상한 8)을 기다리면 그 대기가
	//   다른 쓰기 전부를 busy_timeout 만큼 세운다. 이 값은 판단 본문에 적을 **관측**이고,
	//   "이 행이 지금도 살아 있나"라는 권위 있는 판정은 아래 트랜잭션이 다시 한다.
	pre, err := s.st.ListLandingQueue(ctx, project)
	if err != nil {
		return TxOutcome[LaneReleaseResult]{}, err
	}
	// ★ 셋을 **다른 문장으로** 적는다. 판단은 불변으로 남는 기록이라, 못 읽은 것을
	//   "없다"로 적으면 그 자리에 거짓 사실이 영구히 박힌다(이 기능이 금지하는 부류다).
	signalLine := "마지막 신호: 관측하지 못했다(회수 직전 줄 목록에 이 행이 없었다)"
	preSession := ""
	for _, r := range pre {
		if r.ID != rowID {
			continue
		}
		preSession = r.SessionID
		at, observed := s.lastSignal(ctx, r.SessionID)
		switch {
		case !observed:
			signalLine = "마지막 신호: 읽지 못했다(신호 조회가 실패했다 — 원인은 서버 로그의 WARN 에 있다). " +
				"**이 회수는 신호 나이를 보지 않고 한 것이다.**"
		case at == nil:
			signalLine = "마지막 신호: 없음(이 세션은 신호를 한 번도 안 남겼다)"
		default:
			signalLine = fmt.Sprintf("마지막 신호: %s (나이 %s)",
				at.Format(time.RFC3339), now.Sub(*at).Round(time.Second))
		}
		break
	}

	// ★ 잠금 밖 빠른 판정은 요청이 댄 대상으로 한다(화면은 본 행의 세션, REST · CLI 는 관측한 행의 세션). 권위는 아래 Tx 안의 판정이다.
	fast := preSession
	if screen {
		fast = *in.ExpectedSession
	}
	if err := s.AuthorizeReclaim(ctx, fast, "lane release"); err != nil {
		return TxOutcome[LaneReleaseResult]{}, err
	}
	if s.afterGate != nil {
		s.afterGate()
	}

	out, err := retakeTxIdem(func(attempt int) (TxOutcome[LaneReleaseResult], error) {
		var rel LaneReleaseResult
		var out TxOutcome[LaneReleaseResult]
		err := s.st.Tx(ctx, func(t *store.Tx) error {
			// 지금 주체 - 잠금을 기다리는 사이 꺼짐 · 철회 · 로그아웃 · 강등이 커밋됐으면 그것이 반영된 값이다.
			who, err := t.RequireActor(store.Actor{Principal: principalOf(ctx)}, s.now())
			if err != nil {
				return err
			}
			// 같은 키의 첫 응답이 있으면 그것이다 - 시도 예약보다 앞이라 재생은 원장 변화 0 이다. 판정 대상은 첫 처리가 회수한 행의 세션이다.
			done, err := replayTxIdem(t, in.Idem, txIdemConflict(), &out)
			if err != nil {
				return err
			}
			if done {
				return s.authorizeReclaimTx(ctx, t, who, out.Result.SessionID, "lane release")
			}
			// 줄 전체를 **닫기 전에** 읽는다. 판단에 "그때 줄에 있던 사람"을 적어야 하고,
			// 대상 행의 세션도 여기서 나온다.
			queue, err := t.ListLandingQueue(project)
			if err != nil {
				return err
			}
			var target model.LandingRow
			for _, r := range queue {
				if r.ID == rowID {
					target = r
					break
				}
			}
			// 명시한 줄 행이 줄에 없다(이미 빠졌거나 다른 프로젝트의 번호) - 404, 예약 앞이라 원장 변화 0 이다(화면 · REST 같은 본체).
			if target.ID == 0 {
				return &store.NotFoundError{Kind: store.NFLiveLandingRow, Project: project, ID: strconv.FormatInt(rowID, 10)}
			}
			// 화면이 본 행과 지금이 다르면(세션 바뀜 · 대기→점유) 예약 앞에서 409 - 본 것으로 판정한 회수를 지금 것에 걸지 않는다.
			if screen {
				cur := LaneRowNow{Live: true, Session: target.SessionID}
				for _, res := range target.Resources {
					held, herr := t.HeldBy(project, res)
					switch {
					case herr == nil && held.SessionID == target.SessionID:
						cur.Held = true
					case herr != nil && !errors.Is(herr, store.ErrNotFound):
						return herr
					}
				}
				if cur.Session != *in.ExpectedSession || cur.Held != *in.ExpectedHeld {
					return &RecoverConflictError{Code: CodeLaneRowChanged,
						Reason:   fmt.Sprintf("줄 행 %d 가 회수 직전에 바뀌었다(본 세션 %q · 점유 %t)", rowID, clip(*in.ExpectedSession, 64), *in.ExpectedHeld),
						Guidance: "보드의 레인 절을 다시 보고 판정해라 - 같은 판정이면 다시 누르면 된다.", Current: cur}
				}
			}
			// 판정은 잠금 안의 실제 행의 세션으로 - 거절은 예약 앞이라 원장 변화 0 이다.
			if err := s.authorizeReclaimTx(ctx, t, who, target.SessionID, "lane release"); err != nil {
				return err
			}
			// ★ 사람은 **"actor"** 에 싣는다. "mode" 는 형제 이벤트(lane.land)에서
			// acquire|report|leave 를 뜻하는 자리라, 거기에 사람 이름을 넣으면 같은 키가
			// 이벤트마다 다른 것을 뜻하게 되고 소비자가 조용히 엉뚱한 값을 읽는다.
			// event 는 추가 전용이라 잘못 쌓인 행은 영구히 남는다 — 미루는 것 자체가 비용이다.
			t.LogEvent("lane.release", project, "", store.ActorPayload(who, claimed, map[string]any{
				"row": rowID, "bytes": len(reason),
			}))

			if target.SessionID != preSession {
				// 판단 본문의 신호 관측은 관측한 행의 세션 것이다 - 관측에 없던 행을 그 관측으로 풀지 않는다.
				return &RefusedError{What: "lane release",
					Reason:   fmt.Sprintf("줄 행 %d 가 회수 직전 관측과 다르다(관측 %q, 지금 %q)", rowID, clip(preSession, 64), clip(target.SessionID, 64)),
					Guidance: "보드의 레인 절을 다시 보고 판정해라 - 같은 판정이면 재실행이 통과한다."}
			}
			rel.RowID, rel.SessionID = target.ID, target.SessionID

			// 대상 행의 자원 집합 전부를 훑는다 — "landing" 하나만 보면 회수 대상이 다른
			// 자원(r1·r2 …)일 때 그 점유를 아예 안 건드리고 행만 force 로 닫아,
			// "대응하는 줄 행이 없는 살아 있는 점유"를 새로 만든다(파일 위쪽 불변식 위반).
			var holdLines []string
			for _, res := range target.Resources {
				held, herr := t.HeldBy(project, res)
				if herr != nil && !errors.Is(herr, store.ErrNotFound) {
					return herr
				}
				switch {
				case herr == nil && held.SessionID == target.SessionID:
					if err := t.ForceReleaseResource(project, res, reason); err != nil {
						return err
					}
					rel.HeldRelease = true
					holdLines = append(holdLines, fmt.Sprintf("점유(%s): 회수함(획득 %s · 경과 %s)",
						res, held.AcquiredAt.Format(time.RFC3339), now.Sub(held.AcquiredAt).Round(time.Second)))
				case herr == nil:
					holdLines = append(holdLines, fmt.Sprintf("점유(%s): 다른 세션 %s 가 쥐고 있어 건드리지 않았다",
						res, held.SessionID))
				default:
					holdLines = append(holdLines, fmt.Sprintf("점유(%s): 없음(대기 중이라 반납할 것이 없다)", res))
				}
			}
			holdLine := strings.Join(holdLines, "\n")

			if err := t.CloseLandingRow(project, rowID, model.LandingLeftForce, reason); err != nil {
				return err
			}

			j, err := t.AddJudgment(model.Judgment{
				Project: project, At: now, Kind: model.JudgmentDecision,
				Title: fmt.Sprintf("랜딩 줄 행 회수: %s", clip(target.SessionID, 64)),
				Body:  laneReleaseBody(now, target, queue, holdLine, signalLine, ActorLine(who, claimed), OneLine(reason)),
				// 세션에 건다 — 항목이 아니라 세션이 이 회수의 좌표다.
				Links: []model.JudgmentLink{{TargetKind: "session", TargetID: target.SessionID}},
			})
			if err != nil {
				return err
			}
			rel.JudgmentID = j.ID
			return sealTxIdem(s, t, in.Idem, attempt, http.StatusOK, rel, &out)
		})
		return out, err
	})
	if err != nil {
		if !quietRecoverRefusal(err) { // 아무것도 쓰기 전의 거절(낡은 화면 · 키 충돌 · 판정 · 지금 주체 없음 · 없는 행)은 남기지 않는다
			s.logFail(ctx, "lane.release", project, "", err, failAbout{})
			s.log.ErrorContext(ctx, "랜딩 줄 행 회수 실패",
				"project", clip(project, 64), "count", rowID, "error", err.Error())
		}
		return TxOutcome[LaneReleaseResult]{}, err
	}
	s.log.InfoContext(ctx, "랜딩 줄 행 회수",
		"project", project, "session_id", out.Result.SessionID, "count", out.Result.RowID,
		"actor", clip(principalOf(ctx).Label(), 120), "state", out.Result.HeldRelease, "replayed", out.Replayed)
	return out, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// 헬퍼
// ─────────────────────────────────────────────────────────────────────────────

// resourcePosition 은 자원 하나의 줄에서 내 행의 순번(1-based)이다. 트랜잭션 안에서 센다
// (밖에서 읽으면 방금 넣은 내 행이 안 보인다 — 옛 lanePosition 의 규율 그대로다).
//
// 내 행을 못 찾으면 0을 낸다 — 없는 자리를 1로 채우면 "맨 앞"이라는 거짓이 된다.
func (s *Service) resourcePosition(t *store.Tx, project, resource string, rowID int64) (int, error) {
	rows, err := t.ListLandingQueue(project)
	if err != nil {
		return 0, err
	}
	pos := 0
	for _, r := range rows {
		if !containsString(r.Resources, resource) {
			continue
		}
		pos++
		if r.ID == rowID {
			return pos, nil
		}
	}
	return 0, nil // 내 행이 그 줄에 안 보인다 — 없는 자리를 1로 채우면 "맨 앞"이라는 거짓이 된다
}

// normalizeResources 는 빈 집합을 {landing} 으로 접고 정렬·중복 제거한다. 순수 함수다.
// resourceScope 는 자원 집합 하나가 설 프로젝트 스코프다.
//
// 워크스페이스가 없으면 항등이다(이 프로젝트 그대로) — 단일 레포 전건이 그 갈래로 온다.
//
// ★ **섞인 집합은 거절한다.** 접는 방법이 둘 다 틀리기 때문이다(judge.ScopeSet 의 머리말).
// 거절 문면이 두 부류를 이름으로 대고, 처방은 "따로 서라"다 — 순번을 잃지 않는 유일한
// 길이 애초에 안 섞는 것이다.
func (s *Service) resourceScope(ctx context.Context, project string, resources []string) (string, error) {
	r, err := s.Roster(ctx, project)
	if err != nil {
		return "", err
	}
	if !r.Active() {
		return project, nil
	}
	scope, mixed := judge.ScopeSet(resources, project, r.Root)
	if len(mixed) > 0 {
		return "", &RefusedError{What: "land",
			Reason: fmt.Sprintf("한 줄에 스코프가 다른 자원을 섞었다: %s", strings.Join(mixed, " ")),
			Guidance: "랜딩 레인(landing)과 path: 는 **레포별**이고, 그 밖의 자원은 워크스페이스 " +
				r.Root + " 하나다. 두 부류는 서로 다른 줄이라 한 행에 못 담는다 — 따로 서라."}
	}
	return scope, nil
}

// laneScopes 는 이 세션의 줄 행이 있을 수 있는 프로젝트들이다 — 가까운 것부터.
//
// ★ **이 함수가 필요한 이유**: 보고·이탈은 자원을 안 받고 「내 살아 있는 행」을 찾는데,
// 워크스페이스에서는 그 행이 자기 프로젝트에 있을 수도(landing) 루트에 있을 수도(env:db)
// 있다. 한 자리만 보면 나머지 한 자리의 줄이 **영영 안 닫힌다** — 그리고 그 상태는
// 「내 레인이 아니다」라는 정상적으로 보이는 문장으로 나온다.
//
// ★ 순서가 있다: 자기 프로젝트가 먼저다. 랜딩 레인이 훨씬 잦고, 두 자리에 동시에 행이
// 있는 것은 정상이라(랜딩 하나 + 자원 하나) 먼저 찾은 것을 쓰는 것이 아니라 **둘 다**
// 훑어야 하는 자리도 있다 — 호출부가 그 차이를 정한다.
func (s *Service) laneScopes(ctx context.Context, project string) []string {
	r, err := s.Roster(ctx, project)
	if err != nil || !r.Active() || r.Root == project {
		return []string{project}
	}
	return []string{project, r.Root}
}

// pickLaneScope 는 보고·이탈이 **어느 스코프의 줄을 닫을지** 정한다.
//
// 반환은 (고른 스코프, 다른 스코프에도 남아 있는 줄들)이다.
//
// ★ **한 번에 한 줄만 닫는다.** 행마다 자원 집합이 다르고, 두 줄을 한 호출로 닫으면
// 어느 것을 닫았는지가 응답에서 사라진다 — 「반납했다」가 무엇을 반납한 것인지 모르는
// 문장이 된다. 대신 남은 줄을 **이름으로** 낸다(LandResult.OtherScopes).
//
// ★ **자기 프로젝트가 먼저다.** 랜딩 레인이 훨씬 잦고, 그 줄은 이 세션의 브랜치와
// 직접 묶여 있다. 루트 스코프의 자원(스테이징 등)은 대개 명시적으로 잡고 명시적으로
// 놓는 축이라 뒤에 와도 잃는 것이 없다.
//
// ★ 조회가 실패하면 **요청한 프로젝트를 그대로 쓴다.** 여기서 오류를 올리면 명부를
// 못 읽는 순간 반납 자체가 막히고, 그러면 자원이 영영 안 풀린다 — 이 함수의 목적과
// 정반대다.
func (s *Service) pickLaneScope(ctx context.Context, project, sessionID string) (string, []string) {
	scopes := s.laneScopes(ctx, project)
	if len(scopes) == 1 {
		return scopes[0], nil
	}
	var live []string
	for _, sc := range scopes {
		if _, err := s.st.LiveLandingRow(ctx, sc, sessionID); err == nil {
			live = append(live, sc)
		}
	}
	switch len(live) {
	case 0:
		// 어디에도 줄이 없다. 요청한 프로젝트로 진행한다 — 그 갈래의 hold-without-row
		// 자가치유가 거기서 돈다(이 세션이 자원을 쥐었는데 행이 없는 경우).
		return project, nil
	case 1:
		return live[0], nil
	default:
		return live[0], live[1:]
	}
}

func normalizeResources(in []string) []string {
	if len(in) == 0 {
		return []string{LaneResource}
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, r := range in {
		r = strings.TrimSpace(r)
		if r == "" || seen[r] {
			continue
		}
		seen[r] = true
		out = append(out, r)
	}
	if len(out) == 0 {
		return []string{LaneResource}
	}
	sort.Strings(out)
	return out
}

// equalStringSlices 는 두 문자열 슬라이스가 같은 순서로 같은 값을 담았는지 본다. 순수 함수다.
// 양쪽 다 store 가 정렬해 낸 것이라(normalizeResources·EnqueueLanding) 순서 비교로 충분하다.
func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// containsString 은 슬라이스에 값이 있는지 본다. 순수 함수다.
func containsString(ss []string, v string) bool {
	for _, s := range ss {
		if s == v {
			return true
		}
	}
	return false
}

// resourcesOverlap 은 두 자원 집합에 공통 원소가 있는지 본다. 순수 함수다.
//
// laneReleaseBody 가 "그때 줄에 있던 사람"을 자원이 겹치는 줄로만 좁힐 때 쓴다 —
// 집합이 보통 한둘이라 정렬 이점을 볼 만큼 크지 않으므로 이중 루프로 충분하다.
func resourcesOverlap(a, b []string) bool {
	for _, x := range a {
		if containsString(b, x) {
			return true
		}
	}
	return false
}

// laneNotMine 은 "레인이 내 것이 아니다"를 응답으로 옮긴다. 줄 행은 건드리지 않는다.
//
// 회수된 세션에게 **왜** 레인을 잃었는지 그대로 답하는 것이 이 함수의 목적이다.
// 사유는 닫힌 줄 행의 left_detail 에 있다.
func (s *Service) laneNotMine(t *store.Tx, project, sessionID string, out *LandResult) error {
	*out = LandResult{State: "reclaimed"}
	row, err := t.LastLandingRow(project, sessionID)
	switch {
	case err == nil:
		out.RowID = row.ID
		out.Reason = laneLeftReason(row)
	case errors.Is(err, store.ErrNotFound):
		out.Reason = "이 프로젝트 줄에 선 기록이 없다 — 먼저 land 로 줄을 서라"
	default:
		return err
	}
	return nil
}

// laneLeftReason 은 줄 행 하나가 "왜 내 것이 아닌가"를 한 줄로 만든다. 순수 함수다.
//
// ★ 절대 빈 문자열을 내지 않는다. 비면 CLI 가 "회수됐다"만 찍고 이유를 못 말하는데,
// 그러면 세션은 같은 호출을 반복하는 것 말고 할 수 있는 것이 없다.
func laneLeftReason(row model.LandingRow) string {
	if row.LeftAt == nil {
		return "레인을 쥔 적이 없다 — 줄 행은 아직 살아 있으니 land 로 차례를 확인해라"
	}
	if strings.TrimSpace(row.LeftDetail) != "" {
		return row.LeftDetail
	}
	// ok·finish 는 사유가 면제라 여기로 온다. 종류 자체가 "왜"다.
	return fmt.Sprintf("줄 행이 %s 로 이미 닫혀 있다", row.LeftKind)
}

// laneReleaseBody 는 회수 판단의 본문을 만든다. 순수 함수다. actorSentence 는 행위자 문장(ActorLine 이 지은 한 줄)이다 - 선점
// 회수와 같은 한 함수다. 이름이 아니라 문장이라 본문에 그대로 한 줄로 들어간다.
//
// 서버가 관측한 것을 전부 적는다 — 이 판단이 left_detail 한 줄보다 넓어야 하는 이유가
// 여기 있다. 나중에 "왜 남의 레인이 끊겼나"에 답할 유일한 기록이다.
func laneReleaseBody(now time.Time, target model.LandingRow, queue []model.LandingRow,
	holdLine, signalLine, actorSentence, reason string) string {
	var b strings.Builder
	b.WriteString("랜딩 줄 행을 회수했다.\n")
	fmt.Fprintf(&b, "프로젝트: %s\n", target.Project)
	fmt.Fprintf(&b, "줄 행: %d · 세션 %s (대기 시작 %s · 경과 %s)\n",
		target.ID, target.SessionID, target.EnqueuedAt.Format(time.RFC3339),
		now.Sub(target.EnqueuedAt).Round(time.Second))
	fmt.Fprintf(&b, "자원: %s\n", strings.Join(target.Resources, " "))
	fmt.Fprintf(&b, "사유: %s\n", reason)
	b.WriteString(holdLine + "\n")
	b.WriteString(signalLine + "\n")

	// ★ 자원이 겹치는 줄만 적는다. 안 겹치면 이 회수와 무관한 다른 자원의 대기자를
	// 불변 기록에 박아 넣는 것이다 — 판단은 :635(신호 관측 실패를 "없다"로 적지 않는
	// 자리)와 같은 "못 읽은/무관한 사실을 값으로 채우지 않는다" 규율을 여기서도 지킨다.
	// (브리프 초안은 이 줄이 :525-527 이라 적었는데, Task 3 리뷰가 Land 독스트링에
	// ★ 개정 문단을 더하며 이 파일 아래쪽 줄번호가 전부 밀렸다 — 지금 실제 자리로 정정.)
	b.WriteString("그때 줄에 있던 사람(자원이 겹치는 줄만):")
	n := 0
	for _, r := range queue {
		if !resourcesOverlap(r.Resources, target.Resources) {
			continue
		}
		n++
		fmt.Fprintf(&b, " %d.%s(행 %d)", n, r.SessionID, r.ID)
	}
	b.WriteString("\n")

	b.WriteString(actorSentence + "\n")
	b.WriteString("★ 회수는 자동 만료가 아니다 — 사람이 위 관측을 보고 판정한 것이다.")
	return b.String()
}

// lastSignal 은 세션의 마지막 신호 시각이다. 두 번째 값은 **관측에 성공했나**다.
//
// ★ 읽기 실패를 오류로 올리지 않는다. 이 값은 사람이 나이를 재는 표시용인데,
// 그것 하나 못 읽었다고 Land 의 트랜잭션을 되돌리면 줄 행과 순번이 함께 사라진다 —
// 이 기능이 가장 조심하는 바로 그 사고다. 대신 삼키지도 않는다: WARN 으로 원인을 남기고,
// **"못 읽었다"와 "신호가 하나도 없다"를 두 번째 값으로 가른다**(pick.go 의 규율 —
// 못 읽은 축은 값으로 채우지 않고 그 사실을 따로 남긴다).
//
// 표시용 응답(LaneHolder.LastSignalAt)은 둘 다 nil 로 접어도 사람이 화면에서 다시 물으면
// 되지만, **판단 본문처럼 불변으로 남는 기록은 반드시 이 축을 봐야 한다** —
// 거기에 "신호가 없었다"고 적히면 그 거짓은 영구히 남고 되짚을 방법이 없다.
func (s *Service) lastSignal(ctx context.Context, sessionID string) (*time.Time, bool) {
	at, ok, err := s.st.LastSignal(ctx, sessionID)
	if err != nil {
		s.log.WarnContext(ctx, "마지막 신호 조회 실패(레인 응답은 계속한다)",
			"session_id", clip(sessionID, 64), "error", err.Error())
		return nil, false
	}
	if !ok {
		return nil, true // 관측은 됐다. 신호가 없는 것이다
	}
	return &at, true
}
