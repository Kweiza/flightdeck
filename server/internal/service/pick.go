package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/shellq"
	"github.com/kweiza/flightdeck/internal/store"
)

// 큐 — 추천·선점·등록.

// PickMode 는 pick 한 번이 실제로 무엇을 했는지다.
//
// 넷을 가른다. 뭉개면 "추천만 받았다"와 "선점했다"가 구분되지 않아
// 에이전트가 안 잡은 항목을 잡은 줄 알고 일을 시작한다.
type PickMode string

const (
	PickRecommended PickMode = "recommended" // 추천 1건. **선점하지 않았다**
	PickClaimed     PickMode = "claimed"     // 지정한 항목을 새로 선점했다
	PickResumed     PickMode = "resumed"     // 이미 자기 선점이라 맥락을 다시 냈다(재개 경로)
	PickNone        PickMode = "none"        // 적격 0건. 탈락 사유가 전부 실린다
)

// PickInput 은 pick 한 번의 인자다. **파생값이 하나도 없다** —
// 브랜치·HEAD·겹침·의존 충족은 전부 서버가 읽는다.
type PickInput struct {
	Project   string
	SessionID string
	// SessionCC 는 이 요청을 만든 대화다(요청을 만들 때 본 그 세션 행의 cc - 비면 밝히지 않음, judge.WriterOf). 물은 차례 관문이 쓴 대화로 잰다.
	SessionCC string
	ItemID    string   // 비면 추천, 있으면 단독 선점
	ItemIDs   []string // 묶음 선점. **첫째가 선두**이고 그 id 가 브랜치가 된다
	// Workspace 는 **형제 프로젝트의 큐를 함께** 본다(추천 경로에서만 뜻이 있다).
	//
	// ★ 선점에는 안 쓴다. 집을 때는 어느 멤버인지가 Project 로 못박혀야 하고, 그
	// 못박음이 브랜치·워크트리 경로를 정한다 — 「워크스페이스에서 아무거나 집는다」는
	// 그 좌표를 서버가 임의로 고른다는 뜻이 된다.
	Workspace bool
	// Idem 은 HTTP 선점의 멱등 몫이다(api 가 미들웨어에서 받은 키 · 지문). 거절 구성원이 있는 묶음의 200(부분 성공)만 이것으로 영속 공통
	// 표에 첫 응답 바이트를 남긴다(sealPartialClaim) - 전부 성공 · 단독은 미들웨어의 메모리 표 그대로다. 키가 비면(서버 안 호출) 안 남긴다.
	Idem TxIdem
	// Window 는 요청이 실은 창 좌표 · 증표다(선택 - 넘겨받기를 아는 클라이언트만 싣는다). 일반 pick 은 이것으로 아무것도 판정하지 않는다:
	// 남의 선점 거절(claim_held)이 이 창의 앞 대화가 쥔 선점이면 처방에 `--take` 한 줄을 덧붙일 뿐이다(markTakeable - 표시 전용).
	Window store.LaunchWindow
	// Visit 는 요청이 실은 이 창의 지금 방문 순번이다(창 증표 파일에서 읽은 그 대화의 방문 - judge.TakeFacts.RequestVisit). Window 와 같은 표시
	// 전용이고, 비면 넘겨받기 한 줄이 서지 않는다.
	Visit int64
	// ClientDeadline 은 클라이언트가 이 요청에 건 기한이다(api 가 FD-Client-Timeout-Ms 머리로 받는다 - 0값은 모름). 판정 자리 카드 파생
	// git 이 그 남은 몫의 절반 안에서 끊긴다(judgeGitBy) - 큰 저장소의 git 이 클라이언트 기한을 넘겨 선점이 500 으로 끝나지 않게.
	ClientDeadline time.Time
	// bundleMember 는 묶음 pick 의 구성원(선두 말고) 선점이다(pickBundle 만 세운다). 구성원 거절은 rejectionOf 가 오류 글(Error) 한 줄로 접으므로
	// 응답 전용 칸(쥔 대화의 끝 관측 · 넘겨받기 한 줄)을 읽지 않는다 - 읽고 버리지 않게.
	bundleMember bool
}

// PickResult 는 pick 한 번의 결과다.
// AfterVerdict 는 선행 충족 판정 하나다. 판정 자체는 judge.AfterSatisfied 가 한다 —
// 여기는 그 답과 **이 호출의 맥락**을 함께 담는 자리다.
type AfterVerdict struct {
	Satisfied bool `json:"satisfied"`
	// Reasons 는 judge.AfterSatisfied 의 미충족 사유 **전부**다(사유 코드 포함).
	// 첫 사유에서 끊지 않는 이유는 그 함수의 머리말과 같다 — 하나 풀면 또 하나가 나온다.
	Reasons []string `json:"reasons,omitempty"`
	// WithInCall 은 미충족 선행 중 **이 호출이 함께 집는** 항목 id 다.
	//
	// ★ 이 칸이 없으면 알림이 잡음이 된다. 실측 53건 중 27건(51%)이 바로 이 모양이고,
	// 정상 경로에서 절반 넘게 뜨는 경고는 결국 아무도 안 읽는다. 같은 함정을
	// migrate_guard_test.go 가 DROP INDEX 를 파괴 목록에서 뺀 이유로 적어 뒀다.
	WithInCall []string `json:"with_in_call,omitempty"`
}

type PickResult struct {
	// ServerCaveat 은 서버 응답이 아니라 **집은 fd 가** 붙이는 한 줄이다(직렬화하지 않는다): 응답에 서버의 판정 표지(OpenChildrenJudged)가
	// 없으면 「자식이 열린 부모가 집혔을 수 있다」와 반납 명령을 싣는다. 렌더가 맨 앞에 낸다.
	ServerCaveat string `json:"-"`
	// OpenChildrenJudged 는 이 응답을 낸 서버가 열린 자식이 있는 부모의 새 선점을 거절하는 판인가다(능력 표지 - 이 판의 선점 응답은 늘
	// 참). 옛 서버의 응답에는 칸이 없다 - 집은 fd 가 그때 경고 · 반납 명령을 붙인다(cmd/fd 의 pickcaveat.go). 따로 /healthz 를 읽지 않고
	// 선점 응답 자신에 싣는다: 두 요청 사이에 배포되면 다른 서버를 잰다.
	OpenChildrenJudged bool `json:"pick_open_children"`

	Mode PickMode `json:"mode"`
	// TakenFrom 은 넘겨받기(Take)가 이 선점을 넘겨받은 앞 카드다(그 밖의 pick 은 0값 - 칸 없음). 이 응답에만 싣는다(워크트리 이름 포함).
	// 읽은 축이 아니라 넘겨받기의 결과라 포인터 축(nil = 「안 읽었다」)이 아니다.
	TakenFrom TakenFrom       `json:"taken_from,omitzero"`
	Reason    string          `json:"reason"` // 왜 이것인가 · 왜 못 골랐나. **항상 채운다**
	Item      *model.Item     `json:"item,omitempty"`
	Claim     *model.Claim    `json:"claim,omitempty"`
	Overlaps  []judge.Overlap `json:"overlaps,omitempty"` // 탈락 사유가 아니다. 거르지 않고 알린다
	// Rejected 는 **추천**(pickRecommend) 경로가 낸 탈락 사유 전부다 — 후보 중
	// 적격에 못 든 것들이 여기 온다.
	//
	// ★ 묶음 선점(pickBundle) 경로의 구성원 실패는 여기 **안 온다** — 그 사유는
	// Bundle.Members[].Rejection 에 산다(리뷰 라운드 1 finding 4). 두 곳에 겹쳐 실으면
	// 같은 실패를 두 번 세게 된다 — 침묵보다 중복 계수가 낫다는 말은 여기엔 안 통한다,
	// 이건 침묵이 아니라 **같은 사실을 두 자리에 적는 것**이라 사유 분포 집계가 깨진다.
	// 그래서 일부러 한 곳에만 둔다.
	Rejected []model.Rejection `json:"rejected,omitempty"`
	Notes    []model.Judgment  `json:"notes,omitempty"`  // 이 항목에 연결된 판단 전문
	Branch   string            `json:"branch,omitempty"` // 항목 id 가 곧 브랜치 이름이다(전역 유일)
	Setup    []string          `json:"setup,omitempty"`  // 워크트리 준비 명령
	Scope    string            `json:"scope"`            // 무엇을 후보로 봤나 — 안 본 것을 침묵하지 않는다
	// QueueOpen 은 **남은** 열린 항목 수다(이 호출이 집은 것을 뺀 값).
	//
	// ★ 포인터인 이유가 둘이다.
	//  1. 서버는 독립 컨테이너인데 플러그인은 자동 갱신된다. 구서버 + 신 클라이언트면
	//     이 키가 응답에 없고, 값 타입이면 0 으로 접혀 **신선한 온라인 응답이
	//     "큐 열림 0건" 을 단정한다**. SkewBanner 는 api_version 문자열만 보므로 안 뜬다.
	//  2. 오프라인 캐시에는 스키마 버전축이 없다 — 이 필드가 생기기 전에 굳은 next 응답이
	//     그대로 재생된다. nil 이면 "이 응답은 그 축을 안 낸다"로 정확히 읽힌다.
	QueueOpen *int `json:"queue_open,omitempty"`

	// WorkspaceQueues 는 형제 프로젝트들의 큐 미리보기다(pick(workspace:true) 에서만).
	//
	// ★ **이것은 추천이 아니다.** 그 사실이 이 필드의 전부라, 이름도 «다음 후보»가 아니라
	// «큐»다. 적격 판정(선행 충족·경로 겹침·자원·기아 가중)은 그 프로젝트의 살아 있는
	// 세션과 저장소 파생을 읽어야 나오는데, 멤버 19개에 그것을 돌리면 추천 한 번이
	// 저장소를 수십 번 친다 — pick 은 픽업 절차의 두 번째 호출이라 그 비용이 곧 첫
	// 명령의 체감 속도다.
	//
	// ★ **그리고 섞지 않는다.** 프로젝트를 넘어 하나를 고르려면 큐들의 나이를 같은
	// 자로 재야 하는데, 큐마다 재생산 속도가 달라서 그 정규화 자체가 근거 없는 값이 된다.
	// 그래서 여기 실리는 것은 「어느 레포에 무엇이 얼마나 쌓였나」뿐이고, 고르는 것은
	// 그 화면을 읽는 쪽이다 — 골랐으면 pick(project: <그 멤버>) 가 진짜 추천을 낸다.
	WorkspaceQueues []WorkspaceQueue `json:"workspace_queues,omitempty"`

	// PathCheck 는 이 항목이 선언한 경로가 이 프로젝트에 실재하는가다.
	//
	// ★ **포인터다.** nil 은 "이 응답은 그 축을 안 읽었다"를 뜻하고, 그 상태가 실제로 난다:
	// 오프라인 `fd next` 는 디스크 캐시의 옛 바이트를 그대로 다시 내는데, 이 필드가
	// 생기기 전에 저장된 캐시에는 키가 없어 역직렬화 후 nil 이 온다.
	// 값 타입이면 그 상황이 Kind:"" 라는 여섯 갈래 어디에도 없는 유령 상태가 되고,
	// 낡은 캐시가 관측한 적 없는 사실을 단정하게 된다.
	//
	// 적격 0건(PickNone)에도 nil 이다 — 항목이 없으면 관측할 대상이 없다.
	PathCheck *judge.ItemPathVerdict `json:"path_check,omitempty"`

	// AfterCheck 는 **이 항목의 선행이 지금 충족됐는가**다.
	//
	// ★ 이것은 거절이 아니라 **알림**이다. 명시 경로(pick(item_id=…))에는 선행 판정이
	// 아예 없었고, 그래서 막힌 항목을 **조용히** 집을 수 있었다 — render 가 `선행:` 목록을
	// 찍긴 했지만 충족 여부는 안 찍었다. 그 침묵을 이 필드가 끝낸다.
	//
	// ★ **왜 막지 않나.** 원장 전수 실측(2026-08-22, item.claim 1053건을 호출 단위로 복원):
	// 해소 전 선점 53건 중 **27건이 그 선행을 같은 호출에서 함께 집은 정상 경로**였다
	// (judge/bundle.go 의 blockedOnlyBy 가 의도적으로 그렇게 한다 — 선행과 같은 워크트리에서
	// 순서대로 하는 경우다). 나머지 26건도 24건이 done 으로 끝났고 되돌린 흔적이 없다
	// (item.resume 1건 = 3.8%, 대조군 910항목의 2.5% 와 구분되지 않는다). 게다가 그중 셋은
	// **선행이 이미 폐기된** 항목이라 거절했으면 영영 못 집었을 것이고, 그 처방(RemoveAfter)은
	// 원장 전체에서 열 번밖에 안 쓰였다. 즉 막으면 정상 경로가 죽고, 안 막아서 생긴 손해는
	// 실측되지 않았다. 그래서 거절이 아니라 이 줄이다 — steal_reason·release 를 거절하는 것과
	// 같은 결로, 이 서버는 사람의 명시 선택을 안 덮는다.
	//
	// ★ **포인터다.** PathCheck·CloseDeclared 과 같은 이유다 — nil 은 "이 응답은 그 축을
	// 안 읽었다"이고, 구서버 응답과 이 필드 이전에 굳은 오프라인 캐시가 실제로 그 상태다.
	// 그래서 **선점 세 갈래와 추천 갈래 전부에서 채운다** — 한 갈래라도 비우면 화면이
	// 신선한 온라인 응답에 "이 축을 안 읽었다"는 거짓 원인을 붙인다(CloseDeclared 가
	// 정확히 그 사고를 한 번 냈고 그 주석이 바로 아래에 있다).
	AfterCheck *AfterVerdict `json:"after_check,omitempty"`

	// CloseDeclared 는 이 항목을 닫으려다 **롤백된** 선언이다(원장의 item.finish 인데
	// 항목은 done/dropped 이 아니다).
	//
	// ★ **포인터다.** PathCheck 과 같은 이유이고, 그 상태가 실제로 난다: 구서버 + 신
	// 클라이언트, 그리고 이 필드가 생기기 전에 굳은 오프라인 캐시가 그대로 재생된다.
	// 값 타입이면 그 상황이 "선언 0건"으로 접혀 **관측한 적 없는 사실을 단정한다** —
	// 하필 그 단정이 "이 항목은 깨끗하다"라서, 이 축이 막으려는 사고를 그대로 통과시킨다.
	//
	//	nil            = 이 응답은 그 축을 안 읽었다
	//	non-nil, 0건   = 읽었고 선언이 없다
	//	non-nil, n건   = 읽었고 n번 닫히려다 롤백됐다
	//
	// 왜 읽었는데 못 읽는 갈래가 있나 — 원장 조회가 실패했을 때다. 추천 경로
	// (pickRecommend)는 그 사실을 항목마다 반복하지 않고 Bundle.Scope 가 한 번
	// 말한다(bundleScope 의 closeRead). item_id 지정 선점·재개·묶음 구성원은
	// 후보 집합 자체가 없어 그런 Scope 절이 없으므로, 이 포인터 하나가 그 경로들의
	// 유일한 신호다.
	//
	// **다섯 갈래 전부에서 채운다**(추천 선두·구성원, item_id 선점·재개, 묶음
	// 선두·구성원 — PathCheck 과 같은 계약이다). 한때는 추천 경로에서만 채웠다 —
	// pickExplicit(:339 부근)의 주석이 그 실패를 이미 Bundle 축에 대해 적어 뒀는데
	// ("pick 다섯 갈래 중 셋이 이 자리를 지나므로 여기서 안 채우면 신선한 온라인
	// 응답에 거짓 원인이 붙는다") 이 브랜치가 같은 규율을 새 축(CloseDeclared)에는
	// 걸지 않았다. 세션이 회수된 항목을 `pick item_id=X` 로 **직접** 집으면
	// pickExplicit 을 타므로 그 세 갈래에서 경고를 한 번도 못 봤다 — 그 구멍을
	// 여기서 닫는다.
	//
	// ★ 이 수는 **하한이다.** 원장에 안 써진 마무리가 있을 수 있다 — BeginTx 가 실패한
	// 트랜잭션은 이벤트를 예약조차 안 하고, 쓰기 실패는 WARN 으로 삼킨다
	// (store.CloseDeclarationsByItem 의 doc 이 남는 사유 셋을 센다). 문구가 그렇게 말해야 한다.
	CloseDeclared *model.CloseDeclaration `json:"close_declared,omitempty"`

	// Bundle 은 이 응답이 낸 묶음이다.
	//
	// ★ **포인터다.** QueueOpen·PathCheck 과 같은 이유이고, 그 상태가 실제로 난다:
	// 서버는 독립 컨테이너인데 플러그인은 자동 갱신되고(구서버 + 신 클라이언트),
	// 오프라인 `fd next` 는 이 필드가 생기기 전에 굳은 디스크 캐시를 그대로 재생한다.
	// 슬라이스만 두면 그 상태가 **"묶을 게 하나도 없다"를 단정한다** — 관측한 적 없는 사실을.
	// SkewBanner 는 api_version 문자열만 보므로 필드 추가로는 안 뜬다.
	//
	// nil = 이 응답은 묶음 축을 안 읽었다 · 구성원 0건 = 묶을 게 없어 단독이다.
	//
	// 적격 0건(PickNone)에도 nil 이다 — PathCheck 와 같은 이유로, 선두가 없으면
	// 방사형으로 붙일 이웃도 애초에 없다(관측할 대상이 없다).
	Bundle *BundleInfo `json:"bundle,omitempty"`

	// QueuedAnswer 는 추천 선두가 받을 세션 없는 카드(대기열 - 받을 세션 none · quiet)이고 그 차례에 열린 답이 묶여 있다는 표지다(추천 갈래만).
	// 순위 · 기아 가중 · 탈락에는 안 쓴다(표시 전용). 집으면 이 세션이 그 답을 맡는다(pick 대기열). 표지라 포인터 축(nil = 안 읽음)이 아니라
	// 값이다: 0 값(칸 생략)은 「표지 없음」이고, 못 읽은 것은 실패 한 줄(receiver)이 따로 말한다 - 다른 갈래는 이 표지를 낼 일이 없다.
	QueuedAnswer board.Waiting `json:"queued_answer,omitzero"`

	Derived
}

// BundleInfo 는 pick 한 번이 낸 묶음이다. **저장되지 않는다.**
type BundleInfo struct {
	Members []BundleMember `json:"members"` // 선두 제외
	Reason  string         `json:"reason"`  // 정렬 네 키의 실제 값
	Scope   string         `json:"scope"`   // 무엇을 이웃 후보로 봤나 — 형제 축을 못 읽었으면 그 사실도 여기 남는다
}

// BundleMember 는 묶음 구성원 하나다.
type BundleMember struct {
	// Item 은 이 구성원의 항목 전문이다.
	//
	// ★ 못 집은 구성원도 채운다(리뷰 라운드 1 finding 1). pickExplicit 이 선점에
	// 실패하면 자기가 이미 읽은 항목도 버리고 빈 PickResult 를 낸다(그 함수의 본문은
	// 이 태스크가 안 고친다 — 전역 제약). 그래서 pickBundle 이 실패한 구성원마다
	// 표시용으로 한 번 더 읽는다: 추천 경로는 항상 실물 Item 을 내므로, 묶음 경로도
	// 같은 모양을 지켜야 이 필드를 그대로 읽는 화면(태스크 10)이 못 집은 구성원만
	// 빈 줄(id="", state="")로 찍는 일이 없다.
	//
	// 딱 한 갈래는 못 채운다 — 요청한 id 가 애초에 큐에 없을 때(재조회도 실패한다).
	// 그때는 State 등 나머지 필드를 정직하게 비운 채로 두되 **ID 만은 채운다**
	// (요청받은 id 를 보존한다) — 존재하지 않는 항목의 상태를 지어내지 않는다.
	// (같은 id 는 Link.Item·Rejection.Item 에도 있지만, 화면이 늘 보는 자리는
	// Item 이라서 거기에도 있어야 한다.)
	Item      model.Item             `json:"item"`
	Link      judge.Link             `json:"link"` // 왜 선두와 묶였나
	PathCheck *judge.ItemPathVerdict `json:"path_check,omitempty"`

	// AfterCheck 는 이 구성원의 선행 충족이다. PathCheck·CloseDeclared 과 **같은 계약**이다 —
	// 여기서 안 나르면 저 둘은 실리는데 이 축만 조용히 사라진다(pickBundle 의 그 주석이
	// 같은 사고를 이미 한 번 적어 뒀다).
	//
	// ★ 이 자리가 실측이 가리킨 바로 그 구멍이다: 해소 전 선점 53건 중 12건이
	// **묶음 구성원인데 그 선행은 같은 호출에 없던** 경우였다. 선두에만 찍으면 그 12건이
	// 계속 침묵한다.
	AfterCheck *AfterVerdict `json:"after_check,omitempty"`
	// CloseDeclared 는 이 구성원을 닫으려다 롤백된 선언이다. 계약은 PickResult 쪽과
	// 글자 그대로 같다(nil = 그 축을 안 읽었다 · non-nil 0건 = 읽었고 없다).
	//
	// ★ 선두와 **양쪽 다** 있어야 한다. renderBundle 은 BundleInfo 하나만 받고 Members
	// 는 정의상 선두 제외라 선두를 모르는데, 이 사고의 항목은 정확히 선두였다.
	CloseDeclared *model.CloseDeclaration `json:"close_declared,omitempty"`
	Notes         []model.Judgment        `json:"notes,omitempty"` // 집었을 때만 전문
	// Claimed 는 이 구성원이 실제로 선점됐는가다.
	//
	// ★ 태스크 8이 예고했던 세 번째 상태("채택 시도했지만 실패")가 실제로 생겼다
	// (pickBundle). 그런데도 **포인터로 승격하지 않기로 했다** — bool 을 유지하되
	// Claimed 와 Rejection 을 **항상 쌍으로 읽게** 계약을 건다:
	//
	//	Claimed=true              → 집었다. Rejection 은 nil 이다.
	//	Claimed=false, Rejection≠nil → 집으려 시도했고 실패했다. 사유가 여기 있다.
	//	Claimed=false, Rejection=nil → 이 응답을 만든 경로가 채택 축을 아예 안 봤다
	//	                                (추천 경로 — 아직 안 집은 것이라 시도 자체가 없다).
	//
	// 세 상태를 가르는 것은 Claimed 혼자가 아니라 **이 두 필드의 쌍**이다. 그래서
	// bool 로도 충분하다 — Bundle·PathCheck·QueueOpen 처럼 "한 필드가 곧 그 축을
	// 읽었는지 여부까지 말해야 하는" 자리가 아니라, 이웃 필드(Rejection)가 이미
	// 그 역할을 나눠 맡는 자리다. 지키는 쪽의 의무는 하나: **집기를 시도했는데
	// 실패한 모든 갈래는 반드시 Rejection 을 채운다**(pickBundle 의 rejectionOf 가
	// 그 의무를 진다) — 하나라도 빠뜨리면 그 실패가 "안 봤다"로 오독된다.
	Claimed   bool             `json:"claimed"`
	Rejection *model.Rejection `json:"rejection,omitempty"` // 못 집었으면 사유(코드+상세). Claimed=false 인데 이게 nil 이면 "이 축을 안 봤다"는 뜻이다
	// Mode 는 쥔 구성원(Claimed=true)이 이 호출로 새로 집혔는가(claimed) · 이미 이 세션의 선점이라 다시 냈는가(resumed)다. 못 집었거나
	// 추천이면 비었다. Claimed 는 둘 다 참이라 이 칸이 가른다 - 섞인 판의 반납 안내(fd 의 pickServerCaveat)는 새로 집은 것에만 명령을
	// 낸다. 이 칸이 없는 옛 서버 응답은 가를 수 없다(빈 글 - 반납 명령을 단정하지 않는다).
	Mode PickMode `json:"mode,omitempty"`
}

// ValidateItemID 는 항목 id 가 브랜치 이름·디렉토리 이름으로 쓰여도 안전한지 본다. 순수 함수다.
//
// ★ 이 값은 **셸 명령과 git ref 두 소비자**에게 그대로 간다(pick 이 워크트리 준비 명령을 낸다).
// 가드는 소비 계층에 둬야 한다 — 생성부에서만 막으면 이관·수입 경로로 들어온 id 가 그대로 샌다.
// 그래서 여기서 한 번, AddItem 에서 한 번, 명령을 만들 때 한 번 본다.
//
// 규칙 본문은 judge.ItemIDError 하나다 - 초인종 글의 카드 id 표시(judge.SafeItemID)도 같은 규칙을 쓴다.
func ValidateItemID(id string) error { return judge.ItemIDError(id) }

// WorktreeDir 는 항목 하나가 쓸 워크트리 상대 경로다. 순수 함수다.
func WorktreeDir(itemID string) string { return path.Join(".flightdeck", "worktrees", itemID) }

// SetupCommands 는 이 항목을 집은 세션이 그대로 붙여 넣을 준비 명령이다. 순수 함수다.
//
// id 가 안전하지 않으면 **명령을 만들지 않는다**(nil). 규율 산문이 아니라 부재로 막는다 —
// 틀린 명령을 내는 것보다 안 내는 쪽이 낫고, 사유는 호출부가 Reason 에 싣는다.
func SetupCommands(projectPath, defaultBranch, itemID string) []string {
	if ValidateItemID(itemID) != nil || strings.TrimSpace(projectPath) == "" {
		return nil
	}
	if strings.TrimSpace(defaultBranch) == "" {
		defaultBranch = "main"
	}
	dir := WorktreeDir(itemID)
	// ★ 경로를 인용한다. 이 문자열의 소비자는 사람이 아니라 **에이전트의 Bash 도구**다 —
	// pick 응답이 "이걸 실행해라"로 읽히도록 만들어져 있다.
	//
	// itemID 는 ValidateItemID 로 막는데 같은 줄의 projectPath 는 검증도 인용도 없었다.
	// 그 비대칭이 위험한 이유는 한쪽만 막은 가드가 **막는다고 믿게 만들기** 때문이다.
	// 악의가 없어도 경로에 공백 하나만 있으면 cd 가 조용히 다른 디렉토리로 가고,
	// 그 뒤 worktree 가 엉뚱한 저장소에 브랜치를 만든다.
	//
	// 검증만으로 끝내지 않는다 — 공백은 정당한 경로 문자라 거절할 수 없고, 인용만이 그 축을 덮는다.
	p := shellq.Quote(projectPath)
	return []string{
		"cd " + p,
		fmt.Sprintf("git worktree add %s -b %s %s", shellq.Quote(dir), itemID, shellq.Quote(defaultBranch)),
		"cd " + shellq.Quote(projectPath+"/"+dir),
	}
}

// Pick 은 항목 하나를 추천하거나 선점한다.
//
// 지키는 것 넷:
//
//  1. 인자가 없으면 judge.EligibleBundle 이 고르고, **탈락 사유 전부**를 함께 낸다.
//  2. 추천을 못 해도 pick_eval 을 남긴다 — 적격 0건도 기록이다.
//  3. 경로 겹침은 **거르지 않고 결과에 실어 낸다**(설계 §5).
//  4. 이미 자기 선점이면 거절이 아니라 **맥락 재출력**이다(재개 경로).
func (s *Service) Pick(ctx context.Context, in PickInput) (PickResult, error) {
	if err := s.actOnSession(ctx, in.SessionID, "pick"); err != nil {
		return PickResult{}, err
	}
	now := s.now()
	d := &derive{}

	if strings.TrimSpace(in.SessionID) == "" {
		return PickResult{}, &RefusedError{What: "pick", Reason: "session_id 가 비었다"}
	}
	// item_ids 가 왔는데(길이 > 0) 다듬고 나면 쓸 게 하나도 없으면(전부 공백·중복)
	// 그 요청은 "추천해 달라"가 아니라 잘못 채운 묶음 요청이다. 조용히 추천 경로로
	// 미끄러지면 세션은 묶음을 넣은 줄 알고 기다리는데 서버는 다른 질문에 답한다.
	if len(in.ItemIDs) > 0 && len(dedupeIDs(in.ItemIDs)) == 0 {
		return PickResult{}, &RefusedError{What: "pick",
			Reason: "item_ids 에 쓸 수 있는 항목 id 가 없다"}
	}
	// ★ 워크스페이스 관문 — 대상 프로젝트가 이 세션이 쓸 수 있는 곳인가(service/workspace.go).
	//   명부 밖 이름은 여기서 끊긴다: 통과시키면 오타 하나가 프로젝트를 하나 만든다. 그 뒤의 조회 · 선점은 관문이 판정한 값으로만 한다.
	project, err := s.GateTargetProject(ctx, in.SessionID, in.Project)
	if err != nil {
		return PickResult{}, err
	}
	in.Project = project
	proj, err := s.st.GetProject(ctx, in.Project)
	if err != nil {
		return PickResult{}, err
	}
	// 관측 그림자의 자리(켜져 있을 때만 - 못 잡으면 busy 만 세고 아무것도 안 붙잡는다). 붙잡는 것은 참조뿐이고 응답은 안 바뀐다. 성공한
	// pick 이 끝난 뒤 배경 작업으로 넘기고, 실패면 자리만 돌려준다.
	reqDeadline, _ := ctx.Deadline()
	d.gitBy = judgeGitBy(time.Now(), reqDeadline, in.ClientDeadline)
	d.shadow = s.shadow.tryPick(proj.ID)
	picked := false
	defer func() { s.shadow.endPick(d.shadow, picked) }()
	// 살아 있는 세션 목록과 내 대화 id — board.go 의 liveOverlapSessions 가 이 조합을
	// AmendItem 과 공유한다(형제 프로젝트 겹침 포함, board.go 의 그 머리말).
	live, selfCC, err := s.liveOverlapSessions(ctx, proj, in.SessionID, now, d)
	if err != nil {
		return PickResult{}, err
	}
	d.shadow.setLive(live, in.SessionID, selfCC)

	var res PickResult
	switch {
	case len(in.ItemIDs) > 0:
		res, err = s.pickBundle(ctx, proj, in, live, selfCC, d, now)
	case strings.TrimSpace(in.ItemID) != "":
		res, err = s.pickExplicit(ctx, proj, in, live, selfCC, d, now, nil)
	default:
		res, err = s.pickRecommend(ctx, proj, in, live, selfCC, d, now)
	}
	if err != nil {
		return PickResult{}, err
	}
	res.OpenChildrenJudged = true
	// ★ 큐 규모는 **선점 쓰기가 끝난 뒤에** 센다.
	//
	// 먼저 세면 claimed 응답의 수에 방금 집은 항목이 들어간다(ClaimItem 이 open→claimed
	// 로 옮긴다). 그러면 같은 응답이 항목을 [claimed] 로 찍어 놓고 두 줄 밑에서 열림으로
	// 세고, 쓰기가 없는 재개 경로는 같은 세계에 대해 1 작은 수를 낸다 — 재출력이 원본과
	// 다른 수를 내면 그건 재출력이 아니다.
	//
	// 각주로는 못 덮는다: JudgeClaim 의 "상태가 claimed 인데 점유자가 없다" 갈래로 들어온
	// 선점은 항목이 애초에 open 이 아니라 오프셋이 0 이다. 고정 각주는 그 절반에서 거짓말이 된다.
	s.fillQueueOpen(ctx, proj.ID, &res)
	// 응답 바이트가 다 정해진 뒤 · 응답이 나가기 전. 남기지 못한 부분 성공은 내보내지 않는다(sealPartialClaim).
	if err := s.sealPartialClaim(ctx, in.Idem, res); err != nil {
		return PickResult{}, err
	}
	picked = true
	return res, nil
}

// sealPartialClaim 은 거절 구성원이 있는 묶음 선점의 200(부분 성공 - 같은 키는 첫 부분 성공을 저장해 재생한다)을 영속 공통 멱등 표에
// 남긴다: 같은 키의 재시도는 재기동 뒤에도 그 첫 바이트를 받고(미들웨어의 영속 조회 - 재생 앞에 지금 자격 · 세션 쓰기 인가를 다시 잰다),
// 그 사이 자식이 닫힌 부모를 새로 집지 않는다. 전부 성공 · 단독은 남기지 않는다(옛 동작 - 응답이 지금 상태라 메모리 표로 족하다).
//
// ★ 묶음은 구성원마다 자기 트랜잭션이라(pickBundle) 응답은 마지막 선점 트랜잭션 **뒤에** 정해진다 - 기록은 그 바이트로 따로 한 번의 쓰기
// 트랜잭션에서 남기고(sealTxIdem - 고정 · 부모와 같은 몫, 덮지 않는다), 응답을 내기 **전**이다. 그 사이 재기동이 끼면 클라이언트는 이
// 200 을 못 받았으므로 같은 키의 재시도가 새로 판정되는 것은 받은 응답과 어긋나지 않는다.
//
// ★ 기록에 실패하면 그 200 을 **내보내지 않는다**(PartialClaimUnsealedError - 표면은 멱등 표에 안 남는 5xx 다). 재생할 수 없는 성공을
// 내보내면, 받은 클라이언트의 같은 키 재시도가 다른 결과(그 사이 자식이 닫힌 부모의 새 선점)를 받는다 - 전달된 응답이 바뀐다. 아직
// 아무 응답도 안 나갔으므로 같은 키의 재시도가 지금 상태로 다시 판정되는 것이 맞다(이미 쥔 구성원은 재개로 나온다).
func (s *Service) sealPartialClaim(ctx context.Context, idem TxIdem, res PickResult) error {
	if idem.Key == "" || !partialClaim(res) {
		return nil
	}
	var out TxOutcome[PickResult]
	if err := s.st.Tx(ctx, func(t *store.Tx) error { return sealTxIdem(s, t, idem, 0, http.StatusOK, res, &out) }); err != nil {
		return &PartialClaimUnsealedError{Err: err}
	}
	return nil
}

// CodePartialClaimUnsealed 는 부분 성공 묶음 선점의 응답을 멱등 기록에 남기지 못해 내보내지 않은 실패의 코드다(5xx - 멱등 표에 안 남아
// 같은 키의 재시도가 다시 판정된다).
const CodePartialClaimUnsealed = "claim_unrecorded"

// PartialClaimUnsealedError 는 거절 구성원이 있는 묶음 선점(부분 성공)의 응답을 영속 멱등 기록에 남기지 못한 것이다(sealPartialClaim).
// 구성원의 선점은 이미 커밋됐을 수 있다 - 표면은 그 사실과 「같은 키로 다시 부르면 지금 상태로 다시 판정한다」만 고정 문구로 낸다. Err
// (기록 쓰기의 원문)는 서버 로그에만 간다. 일부러 Unwrap 하지 않는다 - 원문 오류의 타입(없음 · 충돌 …)이 표면 분류를 가로채 이 실패를
// 「아무것도 안 쓴 거절」로 읽히게 하지 않는다.
type PartialClaimUnsealedError struct{ Err error }

func (e *PartialClaimUnsealedError) Error() string {
	return "부분 성공 선점의 멱등 기록을 못 남겨 응답을 내보내지 않았다: " + e.Err.Error()
}

// partialClaim 은 선점 응답이 거절 구성원이 있는 묶음(부분 성공)인가다. 순수 함수다.
func partialClaim(res PickResult) bool {
	if res.Bundle == nil {
		return false
	}
	for _, m := range res.Bundle.Members {
		if m.Rejection != nil {
			return true
		}
	}
	return false
}

// fillQueueOpen 은 응답에 남은 큐 열림 수를 싣는다.
//
// **실패해도 pick 을 실패시키지 않는다.** 표시용 숫자 하나 때문에 선점을 잃는 것이
// 더 나쁘고, nil 은 렌더가 "이 응답에 없다"로 정확히 말한다.
//
// derive(d.note/d.fail)에 넣지 않는다 — FreshnessOf 가 failures>0 을 **git 축** Stale 로
// 접기 때문에, DB 카운트 한 번이 실패했을 뿐인데 세션이 브랜치·HEAD·조상 판정이
// 낡았다고 읽게 된다.
func (s *Service) fillQueueOpen(ctx context.Context, project string, res *PickResult) {
	if res.QueueOpen != nil {
		return // 추천 경로가 candidates() 의 관측을 이미 실었다. 같은 사실을 두 번 세지 않는다
	}
	n, err := s.st.CountOpen(ctx, project)
	if err != nil {
		s.log.WarnContext(ctx, "큐 열림 수 조회 실패",
			"project", clip(project, 64), "error", err.Error())
		return
	}
	res.QueueOpen = &n
}

// pickExplicit 은 지정된 항목을 선점한다(또는 재개 맥락을 낸다).
// inCall 은 **이 호출이 함께 집는 항목 id 전부**다(자기 자신 포함). 단독 호출이면 nil 이다.
// 선행 알림이 정상적인 묶음 흡수에서 잡음이 되지 않게 하는 유일한 입력이라 인자로 받는다 —
// pickExplicit 은 자기 항목 하나만 알고, 그 맥락은 pickBundle 에만 있다.
func (s *Service) pickExplicit(ctx context.Context, proj model.Project, in PickInput,
	live []judge.LiveSession, selfCC string, d *derive, now time.Time, inCall []string) (PickResult, error) {

	// 잠금 밖 읽기는 항목이 있는지(없으면 쓰기 잠금 · 시도 기록 없이 404)와 그 좌표만 쓴다. 발자국 · 상태 · 응답은 전부 아래 쓰기 잠금
	// 안에서 다시 읽은 항목(locked)으로 짓는다 - 이 읽기와 잠금 사이에 경로 개정 · 같은 세션의 선점이 끼면 잠금 전 값은 낡았다.
	pre, err := s.st.GetItem(ctx, proj.ID, in.ItemID)
	if err != nil {
		return PickResult{}, err
	}

	// ★ 재개 · 새 선점 · 거절을 **쓰기 잠금 안에서** 가른다(store.JudgeClaim - ClaimItem 이 쓰기 직전에 부르는 바로 그 판정). 잠금 밖
	//   읽기로 재개를 답하면 그 사이 반납 · 회수된 선점을 「아직 쥐고 있다」로 내고, 반대로 점유자 없는 claimed(복구 선점)를 추천 축의
	//   closed 로 보면 열린 자식 판정을 건너뛴 새 선점이 선다. 재개면 아무것도 쓰지 않는다 - 선점 시각을 덮으면 "언제부터 쥐고 있나"가
	//   사라지고, 그 값이 회수 판단의 다섯 축 중 하나다.
	if s.pickGap != nil {
		s.pickGap(pickGapBeforeTx) // 시험의 끼움 자리 - 앞의 잠금 밖 읽기(항목 있음) 뒤, 쓰기 잠금 앞
	}

	var got claimLocked
	err = s.st.Tx(ctx, func(t *store.Tx) error {
		v, cur, fresh, err := claimVerdictUnderLock(t, proj.ID, pre.ID, store.ClaimWriter{Session: in.SessionID, CC: in.SessionCC, At: now})
		if err != nil {
			return err
		}
		return s.claimUnderLock(ctx, t, proj, in, live, selfCC, now, lockedVerdict{v: v, cur: cur, fresh: fresh}, &got)
	})
	s.warnOutside(ctx, proj.ID, in.SessionID, pre.ID, got.outside)
	if err != nil {
		s.logFail(ctx, "item.claim", proj.ID, in.SessionID, err, failAbout{Item: pre.ID})
		s.log.ErrorContext(ctx, "선점 실패",
			"project", proj.ID, "session_id", clip(in.SessionID, 64), "item", clip(pre.ID, 64),
			"error", err.Error())
		return PickResult{}, err
	}
	return s.pickExplicitTail(ctx, proj, in, got, inCall, d, now), nil
}

// claimLocked 는 쓰기 잠금 안의 선점 한 번(claimUnderLock)이 지은 것이다. locked 는 그 잠금 안에서 다시 읽은 항목(새 선점이면 선점 뒤
// 상태), overlaps 는 그 경로로 잰 겹침(살아 있는 세션 목록은 잠금 밖 관측 그대로 - 순수 함수라 잠금 안에서 I/O 가 없다), resumed 는 재개면
// 그 선점, claim 은 새 선점, outside 는 포함 축이 버린 경로다(Tx 안에서 세션의 워크트리를 읽어야 나오므로 여기 담아 Tx 뒤의 경고 로그가
// 읽는다 - 거절로 되감겨도 남는다).
type claimLocked struct {
	locked   model.Item
	overlaps []judge.Overlap
	resumed  *model.Claim
	claim    model.Claim
	outside  []string
}

// lockedVerdict 는 같은 쓰기 잠금 안에서 잰 선점 판정과 그 재료다(claimVerdictUnderLock 의 답).
type lockedVerdict struct {
	v     store.ClaimVerdict
	cur   model.Claim
	fresh model.Item
}

// warnOutside 는 항목이 선언한 경로 가운데 카드의 워크트리 밖이라 발자국으로 안 남긴 것을 경고 로그로 남긴다.
func (s *Service) warnOutside(ctx context.Context, project, sessionID, item string, outside []string) {
	if len(outside) > 0 {
		s.log.WarnContext(ctx, "항목이 선언한 경로 일부가 카드의 워크트리 밖이다 — 발자국으로 안 남긴다",
			"project", project, "session_id", clip(sessionID, 64), "item", clip(item, 64),
			"dropped", len(outside), "first_path", clip(outside[0], 200))
	}
}

// claimUnderLock 은 쓰기 잠금 안의 선점 한 번이다: lv(같은 잠금 안의 판정)가 재개면 재개 기록만, 아니면 새 선점 갈래 전부(닫힌 카드 ·
// 물은 차례 관문 · 대기열 · 열린 자식 · 시도 예약 · ClaimItemAs · 발자국 · 선점 뒤 다시 읽기)다. 지정 pick(pickExplicit)과 넘겨받기(Take -
// 반납 뒤 같은 Tx)가 이 하나를 부른다 - 넘겨받은 선점이 일반 선점의 관문을 건너뛰지 않게. 거절은 오류이고 부른 Tx 가 되감긴다.
//
// 판정은 store.JudgeClaim 이 하고 여기서 흉내 내지 않는다 — 흉내 내면 조회와 삽입 사이에 남이 잡는 창이 생긴다.
func (s *Service) claimUnderLock(ctx context.Context, t *store.Tx, proj model.Project, in PickInput, live []judge.LiveSession, selfCC string,
	now time.Time, lv lockedVerdict, got *claimLocked) error {
	v, cur, fresh := lv.v, lv.cur, lv.fresh
	// queue 는 pick 대기열의 넘기기 재료다(관문 판정이 대기열일 때만 - pickQueue). ClaimItem 뒤 같은 잠금 안에서 HandAsker 로 쓴다.
	var queue *store.HandoffWrite
	got.locked = fresh
	got.overlaps = judge.OverlapsWithLive(fresh.Paths, live, in.SessionID, selfCC, []model.Item{fresh})
	// 대화를 밝힌 쓰기는 그 대화의 떠난 뒤 신호로도 센다(넘겨받기의 holder_signaled 재료 - store.Tx.NoteWriteAfterLeave). 거절되면 Tx 째
	// 되감긴다.
	if err := t.NoteWriteAfterLeave(in.SessionID, in.SessionCC, now); err != nil {
		return err
	}
	if v.Resume {
		got.resumed = &cur
		return s.ackResumedTurn(ctx, t, proj.ID, fresh, in.SessionID, in.SessionCC)
	}
	// ★ 포함 축 — 항목의 Paths 는 상류(AddItem·AddFollowup)의 좌표계 관문만 지나왔다.
	// 그 관문이 쓰는 judge.JudgePathCoordinate 는 자기 주석에 "포함 축은 여기 없다"고
	// 적어 놨고, POSIX 절대경로는 흠이 없어 통과한다. 그래서 `fd add --path
	// /tmp/남의레포/x.go` 가 선점하는 순간 claimed 발자국이 됐다.
	//
	// 4530e3c 는 문이 셋이라고 적었지만(Beat · api.NormalizeFootprints ·
	// legacy.PlanImport) **넷이다.** 이 자리가 그 네 번째이고, 넷 중 Beat 와 함께
	// 유일하게 살아 있는 문이다 — 나머지 둘은 호출자가 없거나 일회성 CLI 다.
	//
	// 규율은 Beat 와 같다: 거절하지 않고 버리되 원장에 남긴다. 여기서 거절하면
	// 경로 하나가 선점 전체를 멈추고, 그러면 큐가 항목 하나에 막힌다.
	sess, err := t.GetSession(in.SessionID)
	if err != nil {
		return err
	}
	// ★ 닫힌 카드는 선점을 쥐지 않는다. 이 트랜잭션(쓰기 잠금) 안에서 다시 읽은 상태로 잰다 - 위의 파생(카드 · 겹침)은 잠금 밖이라
	//   그 사이 닫기(SetState done)가 먼저 커밋될 수 있다. 닫힌 카드는 ListLive 에서 빠지므로 그 위에 선점이 생기면 항목은 아무도 못
	//   집는데 누가 잡았는지도 안 보인다 - SetState 가 선점 든 카드 닫기를 같은 잠금 안에서 거절하는 것(SessionHoldsClaimsError)의
	//   반대 방향이다. 거절은 아무것도 안 쓴다(시도 이벤트보다 앞이다). 처방은 카드를 다시 여는 것이다(훅 · fd 명령이 열면 살아난다).
	if sess.State.Closed() {
		return &store.ClaimRefusedError{Project: proj.ID, ItemID: fresh.ID,
			Reason: fmt.Sprintf("세션 %s 는 닫힌 카드다 - 닫힌 카드는 선점을 쥐지 않는다(카드를 다시 연 뒤 집어라)", clip(in.SessionID, 64))}
	}
	// ★ 실제 새 선점(점유자 없는 claimed 의 복구 선점 포함)에만 열린 자식 판정을 건다 - 추천 축과 같은 함수(judge.OpenChildrenRejection)
	//   에 이 잠금 안에서 다시 읽은 항목 · 열린 자식을 넣는다. 거절은 시도 이벤트 예약 앞이라 쓰기 0 이다(item.claim.fail 만 남는다).
	//   종료 · 남의 선점(!v.OK)은 아래 ClaimItem 이 같은 판정으로 그 사유를 낸다.
	if v.OK {
		if s.pickGap != nil {
			s.pickGap(pickGapInTx) // 시험의 끼움 자리 - 쓰기 잠금을 쥔 채, 열린 자식을 다시 읽기 직전
		}
		// ★ 물은 차례 관문 - 열린 물은 차례 카드의 새 선점(재개 아님)만 잰다. 시도 이벤트 예약 · 선점 쓰기 앞이고, 이 잠금 안에서 주체 ·
		//   세션을 다시 잰 **뒤**다(requireWriterAs - 철회된 주체는 물은 대화의 current 대신 401 · 403 을 받는다, asker_gate.go).
		//   판정이 대기열(받을 세션 없음 · 물은 대화 조용)이면 이 pick 의 받을 대화를 여기서(ClaimItem 앞) 정한다 - 못 정하면 409
		//   asker_unfit 이고 선점 · 답 확인 · 시도 이벤트가 없다(handoff.go 의 pickQueue).
		if !fresh.State.Closed() && judge.AskedTurnOpen(fresh.Labels) {
			if _, err := s.requireWriterAs(ctx, t, writeProbe{sessionID: in.SessionID}, "pick"); err != nil {
				return err
			}
			gateIn, gateV, err := s.askerGate(ctx, t, judge.GatePick, proj.ID, fresh.ID, in.SessionID, in.SessionCC, judge.GateWant{})
			if err != nil {
				return err
			}
			if queue, err = s.pickQueue(ctx, t, proj.ID, fresh.ID, in.SessionID, gateIn, gateV); err != nil {
				return err
			}
		}
		if err := s.refuseOpenChildren(ctx, t, fresh, in.SessionID); err != nil {
			return err
		}
	} else if err := s.handedOffBeforeHeld(ctx, t, proj.ID, fresh, in); err != nil {
		return err
	}
	// 발자국은 잠금 안에서 다시 읽은 경로(fresh)로 남긴다 - 잠금 전 읽기 뒤에 개정된 경로를 옛 값으로 남기면 실제 겹침을 놓친다.
	inside, outside := claimFootprintPaths(sess.Worktree, fresh.Paths)
	got.outside = append(got.outside[:0], outside...)

	// 시도를 먼저 예약한다 — 롤백돼도 남는다(거절당한 선점도 원장의 자산이다).
	//
	// ★ "paths" 는 **선언된 전부**다. 이 칸의 의미를 "실제로 Touch 한 수"로 바꾸지
	// 않는다 — session.beat 의 count 가 두 번 의미를 바꿔 원장 질의가 세 정의를
	// 걸치게 된 전례가 바로 옆에 있다(session.go 의 그 주석). 대신 outside 를
	// 더해서 paths - outside 로 Touch 수를 복원하게 둔다.
	claimEv := map[string]any{
		"item": fresh.ID, "paths": len(fresh.Paths), "overlaps": len(got.overlaps),
		"outside": len(got.outside), "dropped_paths": clipDroppedPaths(got.outside),
	}
	t.LogEvent("item.claim", proj.ID, in.SessionID, claimEv)
	c, err := t.ClaimItemAs(proj.ID, fresh.ID, in.SessionID, in.SessionCC, now)
	if err != nil {
		// 남의 선점(도메인 오류 - 문장 실패가 아니다)일 때만 쥔 대화의 끝 관측과 넘겨받기 한 줄을 잰다(둘 다 표시 전용 - 거절 · 처방은
		// 그대로다). 같은 대화의 다른 카드 · 이 카드 자신이 쥔 거절은 쥔 대화가 이 대화라 끝 관측을 안 싣는다. 그 밖의 오류는 그대로 되감는다.
		var held *store.ClaimHeldError
		if errors.As(err, &held) {
			if in.bundleMember {
				return held // 구성원 거절은 오류 글 한 줄로 접힌다(rejectionOf) - 응답 전용 칸을 읽지 않는다
			}
			if !held.Sibling && !held.SameCard && !held.Undisclosed {
				end, eerr := s.heldEndOf(ctx, t, held.Holder)
				if eerr != nil {
					return eerr
				}
				held.End = end
			}
			return s.markTakeable(ctx, t, in, held)
		}
		return err
	}
	// 이 선점의 회차(취득 시각)를 시도 기록에 싣는다 - 선점 이력 접기가 늦게 들어온 앞 회차의 놓기 · 끝내기로 이 구간을 닫지 않게
	// (store.ClaimRoundAtKey). 예약한 payload 는 흘릴 때 직렬화한다 - 여기서 더한 값이 실린다.
	claimEv[store.ClaimRoundAtKey] = store.RoundOf(c).At
	got.claim = c
	// 대기열이면 이 pick 한 대화(무인 작업자면 띄운 조정 대화)가 그 차례의 새 물은 세션이다 - 선점과 같은 Tx 다(한쪽만 남지 않는다).
	if queue != nil {
		if _, err := t.HandAsker(*queue); err != nil {
			return err
		}
	}
	// 항목이 선언한 경로를 이 세션의 발자국으로 남긴다(origin=claimed).
	// 착수 직후 구간은 브랜치 diff 가 정의상 비어 있어 이 축이 그 구간을 덮는다.
	for _, p := range inside {
		if err := t.Touch(in.SessionID, p, model.OriginClaimed, c.At); err != nil {
			return err
		}
	}
	// 선점 뒤 상태(ClaimItem 이 claimed 로 바꾼다)를 같은 잠금 안에서 다시 읽어 응답에 싣는다 - 커밋 뒤 따로 읽으면 그 사이 남의
	// 쓰기가 섞이고, 못 읽으면 선점 **직전** 값을 내야 한다. 여기서 못 읽으면 선점째 되감긴다(쓰기 0).
	after, err := t.GetItem(proj.ID, fresh.ID)
	if err != nil {
		return err
	}
	got.locked = after
	return nil
}

// pickExplicitTail 은 지정 pick 의 커밋 뒤 응답이다(재개 · 새 선점 같다). 오류를 내지 않는다 - 아래 표식의 규율.
func (s *Service) pickExplicitTail(ctx context.Context, proj model.Project, in PickInput, got claimLocked, inCall []string, d *derive,
	now time.Time) PickResult {
	locked, overlaps, resumed, claim := got.locked, got.overlaps, got.resumed, got.claim
	// ─────────────────────────────────────────────────────────────────────────
	// ★★ 여기부터는 **커밋 뒤**다. 이 아래에서 `return PickResult{}, err` 를 하면 안 된다.
	//
	// 왜: 위 Tx 가 성공했다는 것은 선점이 원장에 **영구히** 남았다는 뜻이다. 그 뒤의
	// 읽기가 실패했다고 오류를 올리면 무슨 일이 벌어지나 —
	//   · 단독 경로: 요청이 500 으로 죽는데 선점은 그대로 남는다. 세션은 못 집은 줄 안다.
	//   · 묶음 경로: 구성원 루프가 그 오류를 rejectionOf 로 받아 Claimed=false ·
	//     "claim-failed" 로 적는다 — **커밋된 선점이 실패로 보고된다.**
	// 그리고 그 항목은 거기서 끝이 아니다: schema.sql 에 만료가 없고, 세션이 닫혀도
	// 선점을 푸는 코드가 없고, store.JudgeClaim 은 점유자가 있으면 생존 검사 없이
	// 거절한다. 즉 **사람이 강제로 풀 때까지 모든 세션에게 영구히 막힌 항목**이 된다.
	// 쥔 세션조차 자기가 쥔 줄 모르니 반납할 생각도 못 한다.
	//
	// 그래서 이 아래의 실패는 전부 "집었다 · 다만 응답이 반쪽이다"로 접는다.
	// 무엇이 반쪽인지는 d.note 로 이름을 남겨 응답 본문에 실린다(renderFailures) —
	// 침묵으로 접으면 "판단 0건"과 "판단을 못 읽었다"가 같은 화면이 된다.
	//
	// 이 규율은 산문만으로는 안 지켜진다. TestPickExplicitHasNoFatalReturnAfterCommit
	// 이 이 표식 아래의 소스를 실제로 훑어서 강제한다.
	// ─────────────────────────────────────────────────────────────────────────

	// 응답은 잠금 안에서 다시 읽은 항목(locked)으로 짓는다 - 재개도 새 선점도 같다. 아래 파생(준비 명령 · 경로 검사 · 선행 · 종료
	// 선언)은 잠금 밖이고(git · 원장 읽기), 실패는 d 에 이름을 남길 뿐 선점을 실패시키지 않는다.
	item := locked
	res := PickResult{Item: &item, Branch: item.ID, Scope: "지정된 항목 1건", Overlaps: overlaps}
	if inCall == nil {
		// 관측 그림자: 단독 선점의 겹침 판정이 실제로 받은 인자와 결과(참조)를 붙잡는다. 묶음 구성원은 아래 묶음 합집합 자리가 붙잡는다.
		d.shadow.setCall(locked.Paths, []model.Item{locked}, overlaps)
	}
	// ★ 묶음 축을 **이 경로에서도 낸다.** 이것이 이 브랜치가 세운 포인터 계약이다:
	//
	//	nil        = 이 응답은 그 축을 **안 읽었다** (구서버 · 이 필드 이전에 굳은 캐시)
	//	구성원 0건  = 읽었고, 이 응답이 함께 낸 항목이 없다(단독이다)
	//
	// 안 채우면 무엇이 깨지나: 렌더가 nil 을 "낡은 캐시이거나 서버가 이 축을 모르는
	// 판이다"로 찍는다. 그런데 pick 다섯 갈래 중 **셋**(item_id 지정 선점 · 재개 ·
	// 묶음 선두)이 이 자리를 지나므로, 현행 서버의 **신선한 온라인 응답**에 그 문장이
	// 붙는다 — 두 원인 다 거짓이고, 그걸 읽은 세션은 있지도 않은 서버 스큐를 고치러
	// 간다. 이건 이 저장소가 다른 모든 자리에서 금지하는 "관측 안 함을 값으로 접는"
	// 실패 그 자체다(QueueOpen·PathCheck 이 포인터인 이유와 같다).
	//
	// 구성원 0건이 "묶을 게 없다"로 읽히지 않도록 Scope 에 **왜 0건인지**를 적는다.
	// 두 갈래의 0건이 말하는 사실이 다르기 때문이다:
	//	추천 경로   — 이웃을 찾았고 직접 이어진 것이 없었다
	//	이 경로     — 이웃을 애초에 안 찾았다(방사형 판정을 안 돌린다)
	// 같은 값(빈 목록)으로 접히면 세션은 이 항목에 형제가 없다고 잘못 결론짓는다.
	//
	// pickBundle 은 선두로 이 함수를 태운 뒤 자기 BundleInfo 로 덮어쓴다 — 여기 값은
	// item_id 단독 호출(선점·재개)에서만 살아남는다.
	res.Bundle = &BundleInfo{
		Reason: "item_id 하나를 지정한 호출이라 이웃을 찾지 않았다",
		Scope: "이웃 후보를 아예 안 봤다 — 방사형 판정(judge.EligibleBundle)은 추천 경로에서만 돈다. " +
			"함께 집으려면 item_ids 에 선두부터 순서대로 줘라",
	}
	res.Setup = SetupCommands(proj.Path, proj.DefaultBranch, item.ID)
	res.PathCheck = s.checkItemPaths(ctx, proj, item.Paths)
	// ★ 선행 판정도 낸다. 이 경로에는 이 판정이 아예 없었다(after 는 추천 경로 전용
	// 관문이었다). 막지는 않는다 — 근거는 PickResult.AfterCheck 의 머리말이다.
	res.AfterCheck = s.afterVerdict(ctx, proj, item, inCall, d)
	// ★ 종료 선언 축 — 위 Bundle 주석이 이미 적어 둔 그 실패를 여기서도 반복하지
	// 않는다. closeDeclarations 는 후보 슬라이스를 받아 앵커(생성 시각 이후·동시각
	// 제외 — pick.go:805 부근의 그 함수 자신의 doc)를 건다. 그 규칙을 여기서
	// 다시 적으면 규칙이 두 벌이 되므로, 항목 하나짜리 후보 슬라이스를 만들어
	// **같은 함수를 재사용**한다(closeDeclarations 자체는 항목 수에 무관하게
	// 원장 전체를 한 번 읽고 여기서 거르므로, 후보가 하나뿐이어도 안전하다).
	closed, closeRead := s.closeDeclarations(ctx, proj.ID, []judge.Candidate{{Item: item}})
	res.CloseDeclared = closeDeclaredOf(closed, item.ID, closeRead)
	if res.Setup == nil {
		d.note("setup:"+clip(item.ID, 64),
			"항목 id 가 브랜치·디렉토리 이름으로 안전하지 않아 워크트리 준비 명령을 만들지 않았다")
	}

	if resumed != nil {
		res.Mode, res.Claim = PickResumed, resumed
		res.Reason = fmt.Sprintf("이미 이 세션(%s)의 선점이다 — 맥락을 다시 낸다", in.SessionID)
		// 판단을 못 읽어도 **재개 자체를 실패시키지 않는다.** 이 갈래에 도달했다는 것은
		// 원장이 이미 "이 세션이 쥐고 있다"고 말했다는 뜻이다. 여기서 오류를 올리면
		// 묶음 경로의 구성원 루프가 그것을 "못 집었다(claim-failed)"로 받아 적고
		// (rejectionOf), 세션은 **자기가 쥔 항목을 안 쥔 줄 알게 된다** — 만료도
		// 세션 종료 반납도 없는 판이라 그 항목은 그대로 아무도 못 집는 상태가 된다.
		s.notesOrNote(ctx, proj.ID, item.ID, &res, d)
		s.st.LogEvent(ctx, "item.resume", proj.ID, in.SessionID, map[string]any{"item": item.ID})
		res.Derived = d.result(now)
		s.log.InfoContext(ctx, "선점 재개", "project", proj.ID, "session_id", in.SessionID, "item", item.ID)
		return res
	}
	res.Mode, res.Claim = PickClaimed, &claim
	res.Reason = fmt.Sprintf("항목 %s 를 선점했다", item.ID)
	s.notesOrNote(ctx, proj.ID, item.ID, &res, d)
	res.Derived = d.result(now)
	s.log.InfoContext(ctx, "선점",
		"project", proj.ID, "session_id", in.SessionID, "item", item.ID, "overlaps", len(res.Overlaps))
	return res
}

// pickGap 의 자리 이름이다(시험의 끼움 자리 - Service.pickGap).
const (
	pickGapBeforeTx = "before-tx" // 잠금 밖 사전 읽기 뒤 · 쓰기 트랜잭션 앞
	pickGapInTx     = "in-tx"     // 쓰기 잠금 안 · 실제 새 선점으로 가른 뒤 · 열린 자식을 다시 읽기 앞
)

// claimVerdictUnderLock 은 쓰기 잠금 안에서 항목 · 살아 있는 점유자를 다시 읽어 선점 판정(store.JudgeClaim - ClaimItem 과 같은 함수)을
// 낸다: Resume 이면 cur 가 그 선점이고(같은 카드의 지금 대화 - store.Tx.ClaimOwned 의 ClaimSelf. 같은 대화의 다른 카드가 쥔 선점은 재개가
// 아니라 거절이다), OK 면 실제 새 선점(점유자 없는 claimed 의 복구 선점 포함), 아니면 거절이다(사유는 ClaimItem 이 같은 판정으로 타입을
// 붙여 낸다). 항목이 없으면 found=false 판정이다.
func claimVerdictUnderLock(t *store.Tx, project, itemID string, w store.ClaimWriter) (store.ClaimVerdict, model.Claim, model.Item, error) {
	found := true
	it, err := t.GetItem(project, itemID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		found = false
	case err != nil:
		return store.ClaimVerdict{}, model.Claim{}, model.Item{}, err
	}
	cur, err := t.LiveClaim(project, itemID)
	holder := ""
	switch {
	case err == nil:
		holder = cur.SessionID
	case !errors.Is(err, store.ErrNotFound):
		return store.ClaimVerdict{}, model.Claim{}, model.Item{}, err
	}
	own, err := t.ClaimOwned(holder, w)
	if err != nil {
		return store.ClaimVerdict{}, model.Claim{}, model.Item{}, err
	}
	return store.JudgeClaim(found, it.State, holder, w.Session, own), cur, it, nil
}

// refuseOpenChildren 은 실제 새 선점 앞의 열린 자식 판정이다: 쓰기 잠금 안에서 부모 it 의 열린 자식을 요청 세션의 열람 범위(readScope -
// 이 트랜잭션 하나의 판정기라 세션 · 명부는 한 번, 프로젝트마다 한 번 잰다)로 다시 읽어 judge.OpenChildrenRejection(추천 축과 같은 함수)에
// 넣는다. 거절이면 OpenChildrenError, 읽기 실패는 OpenChildrenUnreadError 다(선점 실패 - 안 보임은 없음이 아니다).
func (s *Service) refuseOpenChildren(ctx context.Context, t *store.Tx, it model.Item, sessionID string) error {
	oc, err := t.OpenChildren(model.ItemRef{Project: it.Project, Item: it.ID}, s.scoped(readScope(sessionID)), model.OpenChildListLimit)
	if err != nil {
		return s.openChildrenUnread(ctx, it.Project, it.ID, err)
	}
	if r, ok := judge.OpenChildrenRejection(judge.Candidate{Item: it, OpenChildren: oc}); ok {
		return &OpenChildrenError{Project: it.Project, Rejection: r, Total: oc.Total, Hidden: oc.Hidden}
	}
	return nil
}

// OpenChildrenUnreadError 는 열린 자식(셈 · 범위)을 못 읽어 부모 선점 판정을 못 한 것이다(선점 실패 - 안 보임은 없음이 아니다). 원문은
// 아직 열람을 확인하지 못한 자식 프로젝트의 이름을 품을 수 있어 서버 로그에만 남기고(openChildrenUnread), 이 오류의 글 - 거절 사유 ·
// 묶음 rejection.detail · 실패 계측 - 은 고정 문구다. 원문을 풀어 주지 않는다(Unwrap 없음): 표면의 분류가 원문 타입의 문구를 싣지 않게.
type OpenChildrenUnreadError struct{ Item string }

func (e *OpenChildrenUnreadError) Error() string {
	return "열린 자식 범위를 확인하지 못했다"
}

// openChildrenUnread 는 열린 자식 읽기의 실패 err 를 서버 로그에 원문으로 남기고 겉말(OpenChildrenUnreadError)을 낸다.
func (s *Service) openChildrenUnread(ctx context.Context, project, item string, err error) error {
	s.log.WarnContext(ctx, "열린 자식을 못 읽었다 - 응답 · 원장에는 고정 문구만 싣는다",
		"project", clip(project, 64), "item", clip(item, 64), "error", err.Error())
	return &OpenChildrenUnreadError{Item: item}
}

// member 는 묶음의 구성원 하나를 집는 입력이다: 묶음 요청을 **복사하고** 항목만 바꾼다(ItemIDs 는 비운다 - 구성원은 단독 선점이다).
// 칸을 골라 새로 지으면 대화 증명(SessionCC) 같은 칸이 빠져, /clear 전 대화의 늦은 묶음이 단건과 달리 지금 대화의 선점으로 판정된다.
func (in PickInput) member(id string) PickInput {
	in.ItemID, in.ItemIDs = id, nil
	return in
}

// pickBundle 은 세션이 지정한 묶음을 선점한다.
//
// 지키는 것 둘:
//
//  1. **선두는 원자다.** 못 집으면 아무것도 안 쓰고 거절한다 — 브랜치가 정의되지
//     않으므로 "묶음을 집었다"고 말할 수 없다(선두의 id 가 곧 브랜치 이름이다).
//  2. **구성원은 각각 별도 트랜잭션이다.** 하나를 남이 채 갔다는 이유로 이미 성립한
//     선두 선점을 되돌리면 세션이 아무것도 못 얻고, 동시 세션이 스물 넘는 환경에서
//     그 재시도는 잦다. 대신 **침묵하지 않는다** — 못 집은 사유를 그대로 싣는다
//     (BundleMember.Claimed 옆의 계약 참고).
//
// 선두·구성원 전부 pickExplicit 을 그대로 태운다 — 흉내 내면 조회와 삽입 사이에
// 남이 잡는 창이 생긴다(judge.JudgeClaim 이 그 창을 막는 유일한 자리다).
func (s *Service) pickBundle(ctx context.Context, proj model.Project, in PickInput,
	live []judge.LiveSession, selfCC string, d *derive, now time.Time) (PickResult, error) {

	ids := dedupeIDs(in.ItemIDs) // 순서 보존 중복 제거 — 둘째 사본이 재개 경로를 타 사유를 흐리지 않게
	lead, rest := ids[0], ids[1:]

	// ① 선두 — 기존 단독 경로를 그대로 탄다. 실패하면 여기서 즉시 반환한다:
	// 트랜잭션을 하나도 안 열었으니 되돌릴 것도 없다(원자성이 공짜로 나온다).
	res, err := s.pickExplicit(ctx, proj, in.member(lead), live, selfCC, d, now, ids)
	if err != nil {
		return PickResult{}, err
	}

	res.Scope = fmt.Sprintf("지정된 묶음 %d건(선두 %s)", len(ids), lead)
	res.Bundle = &BundleInfo{
		Reason: fmt.Sprintf("세션이 지정한 묶음이다 — 선두 %s 가 브랜치가 된다", lead),
		Scope:  "판정 없이 지정된 그대로 집었다",
	}

	// ② 구성원 — 되는 대로 집는다. pickExplicit 호출 하나하나가 자기 트랜잭션이라
	// 하나의 실패가 앞서 성립한 선두·다른 구성원의 선점에 영향을 못 준다.
	//
	// heldMembers 는 **이 세션이 쥐고 있는** 구성원 수, newMembers 는 그중 **이 호출이
	// 새로 쓴** 수다. 둘을 나누지 않으면 재개(이미 내 선점)가 "집었다"로 보고돼
	// 아무 쓰기도 없었던 호출이 원장에 없는 사건을 말하게 된다.
	heldMembers, newMembers := 0, 0
	allPaths := append([]string(nil), res.Item.Paths...)
	heldItems := []model.Item{*res.Item} // 이 호출이 쥔 항목(선두 · 집은 구성원) - 같은 일의 갈래 표지의 내 쪽 재료
	for _, id := range rest {
		m := BundleMember{Link: judge.Link{Item: id, Detail: "세션이 함께 지정했다"}}
		mi := in.member(id)
		mi.bundleMember = true
		sub, serr := s.pickExplicit(ctx, proj, mi, live, selfCC, d, now, ids)
		if serr != nil {
			m.Rejection = rejectionOf(id, serr)
			// pickExplicit 이 실패로 던진 PickResult 는 비어 있다(Item 도 포함해서) —
			// 자기가 이미 읽은 항목을 실패와 함께 버린다. 화면에 빈 줄(id="")로 뜨지
			// 않도록 한 번 더 읽는다. 이 조회조차 실패하면 id 가 애초에 없는 것이므로
			// State 는 정직하게 비우고 ID 만 남긴다(BundleMember.Item 의 계약 참고).
			var cands []judge.Candidate
			if it, ierr := s.st.GetItem(ctx, proj.ID, id); ierr == nil {
				m.Item = it
				cands = []judge.Candidate{{Item: it}}
			} else {
				m.Item.ID = id
			}
			// ★ 종료 선언 축은 **못 집은 구성원에게도** 낸다. 렌더가 이 줄을 사유 줄
			// **위**에 일부러 올려 뒀는데(renderBundle 의 그 주석 — 못 집은 구성원이야말로
			// 다음 세션이 다시 집으러 오는 자리라서), 이 자리가 안 채우고 있어서 그 줄이
			// 항상 "이 응답은 이 축을 안 읽었다"였다. 신선한 온라인 응답에 거짓 원인을
			// 붙이는 그 실패를 이 축이 이미 두 번 겪었다(Bundle · CloseDeclared).
			//
			// 재조회조차 실패한 갈래(큐에 없는 id)는 후보가 비어 "읽었고 0건"이 나간다.
			// 정확히는 **앵커를 걸 대상이 없다**는 뜻이다 — 항목이 없으면 CreatedAt 이
			// 없고, 이 축의 앵커 규칙(선언이 항목 생성 뒤여야 센다)을 매길 수가 없다.
			// 그래도 nil 보다 이쪽을 고른다: nil 은 화면에서 원인 셋(구서버 · 옛 캐시 ·
			// 이번 조회 실패)을 대는데 신선한 온라인 응답에서 셋 다 거짓이고, 0건의
			// 오차는 "왜 0인가"에 그친다. 없는 항목에 가짜 CreatedAt 을 주는 길은 더
			// 나쁘다 — zero 시각이면 앵커가 무조건 통과해 남의 선언을 이 id 에 붙인다.
			// 원장 자체를 못 읽으면 closeRead=false 라 nil 이 그대로 남는다.
			closed, closeRead := s.closeDeclarations(ctx, proj.ID, cands)
			m.CloseDeclared = closeDeclaredOf(closed, id, closeRead)
			// ★ 못 집었어도 선행 축은 말한다 — 다음 세션이 이 구성원을 다시 집으러 올 때
			// 읽을 유일한 줄이다. 위 재조회가 실패한 갈래(큐에 없는 id)에서는 판정 **대상**이
			// 없으므로 nil 이고, 그것이 이 축의 계약 그대로다("이 응답은 그 축을 안 읽었다").
			// CloseDeclared 와 달리 0값으로 접지 않는 이유: 이 축의 0값은 "충족됐다"라서,
			// 못 읽은 항목에 대해 **관측한 적 없는 통과**를 단정하게 된다.
			m.AfterCheck = s.afterVerdictOf(ctx, proj, cands, ids, d)
			s.log.WarnContext(ctx, "묶음 구성원 선점 실패 — 나머지를 진행한다",
				"project", proj.ID, "session_id", in.SessionID, "item", clip(id, 64),
				"error", serr.Error())
			res.Bundle.Members = append(res.Bundle.Members, m)
			continue
		}
		// 집었으면 판단 전문을 함께 낸다 — 추천(미집음)과 다른 점이 이것이다.
		// sub.Notes 는 pickExplicit 이 linkedJudgments 로 이미 채워 왔다.
		//
		// ★ Claimed=true 는 재개(PickResumed)에도 준다 — 원장이 "이 세션이 쥐고 있다"고
		// 말하는 상태가 맞기 때문이다. 대신 **새로 쓴 것**은 따로 센다: 아래 사유 문장이
		// "집었다"는 동사를 쓰려면 실제로 쓰기가 일어났어야 한다.
		m.Item, m.Claimed, m.Mode = *sub.Item, true, sub.Mode
		m.Notes, m.PathCheck = sub.Notes, sub.PathCheck
		// ★ 형제 축(PathCheck)과 같은 모양이다 — sub 는 pickExplicit 이 이미 이
		// 구성원 자기 것으로 채워 왔다. 여기서 안 나르면 PathCheck 은 실리는데
		// 이 축만 조용히 사라진다.
		m.CloseDeclared = sub.CloseDeclared
		m.AfterCheck = sub.AfterCheck
		heldMembers++
		if sub.Mode == PickClaimed {
			newMembers++
		}
		allPaths = append(allPaths, sub.Item.Paths...)
		heldItems = append(heldItems, *sub.Item)
		res.Bundle.Members = append(res.Bundle.Members, m)
	}

	// ③ 겹침은 묶음 전체 경로의 합집합으로 다시 본다 — "남과 부딪히는가"는 항목
	// 단위가 아니라 묶음 단위 질문이다(이 세션이 그 경로들을 한 브랜치에서 함께
	// 건드리기 때문이다). 선두만 보고 넘기면 뒤늦게 집은 구성원의 겹침이 안 보인다.
	res.Overlaps = judge.OverlapsWithLive(allPaths, live, in.SessionID, selfCC, heldItems)
	d.shadow.setCall(allPaths, heldItems, res.Overlaps) // 관측 그림자: 묶음 성공 구성원 합집합의 판정 인자 · 결과

	// ★ 파생 신선도도 묶음 전체를 반영해 다시 낸다. 선두 단독 호출 시점의 스냅샷을
	// 그대로 두면 구성원 처리 중에 d 에 쌓인 실패(예: 안전하지 않은 id 라 워크트리
	// 명령을 못 낸 구성원)가 응답에서 사라진다 — d 는 이 함수 전체가 공유하는
	// 누산기라 이 재계산은 부작용이 없다(d.result 는 순수 조회다). 리뷰 라운드 1
	// finding 2 가 이 한 줄이 진짜로 관측 가능한 사실을 바꾼다는 것을 실측으로
	// 반증했다 — TestPickBundleDerivedReflectsMemberSetupFailure 가 그 반증을 잠근다.
	res.Derived = d.result(now)

	// ④ 사유는 **원장이 실제로 담고 있는 것**만 말한다.
	//
	// ★ 예전에는 이 문장을 무조건 "선두 X 를 선점했다. 묶음 N건 중 M건을 집었다"로
	// 찍었다. 그런데 선두가 이미 이 세션의 선점이면 pickExplicit 은 재개 경로를 타
	// **아무것도 쓰지 않는다**(선점 시각을 덮으면 "언제부터 쥐고 있나"가 사라지고
	// 그 값이 회수 판단 다섯 축 중 하나라서 일부러 그렇게 돼 있다). 그 상태에서
	// "선점했다 · M건을 집었다"를 내면 응답이 **일어나지 않은 쓰기를 보고한다** —
	// 동시 세션이 서른인 판에서 그 한 문장이 "이번 호출이 남의 것을 빼앗아 왔다"로
	// 읽힐 수 있다. 원장은 옳았고 문장만 거짓말이었다.
	//
	// 그래서 셋을 가른다: 전부 새로 집었다 · 하나도 새로 안 집었다(순수 재출력) ·
	// 섞였다. 수(쥔 건수)는 참이면 그대로 살린다 — 동사만 바꾼다.
	held := 1 + heldMembers // 선두는 위에서 쥔 것이 확정됐다(집었거나 이미 내 것이었거나)
	newly := newMembers
	leadPart := fmt.Sprintf("선두 %s 를 선점했다", lead)
	if res.Mode == PickClaimed {
		newly++
	} else {
		leadPart = fmt.Sprintf("선두 %s 는 이미 이 세션의 선점이다 — 새로 쓴 것 없이 다시 낸다", lead)
	}
	switch {
	case newly == held:
		res.Reason = fmt.Sprintf("%s. 묶음 %d건 중 %d건을 집었다", leadPart, len(ids), held)
	case newly == 0:
		res.Reason = fmt.Sprintf("%s. 묶음 %d건 중 %d건을 이 세션이 이미 쥐고 있다 — "+
			"이 호출은 새로 집은 것이 없다(쥔 상태의 재출력이다)", leadPart, len(ids), held)
	default:
		res.Reason = fmt.Sprintf("%s. 묶음 %d건 중 %d건을 이 세션이 쥐고 있고, "+
			"그중 %d건을 이번에 새로 집었다", leadPart, len(ids), held, newly)
	}
	return res, nil
}

// AccountedIDs 는 이 응답이 **이름으로 설명한** 항목 id 전부다. 순수 함수다.
//
// "설명했다"는 집었다는 뜻이 아니다 — 집었든, 못 집고 사유를 실었든, 이 응답이 그
// id 를 한 번은 언급했다는 뜻이다. 호출자(cmd/fd·mcpsrv)는 이 집합을 자기가 보낸
// item_ids 와 대조해서 **응답이 통째로 빠뜨린 id** 를 찾는다(judge.UnaccountedIDs).
//
// ★ 이게 없으면 무엇이 깨지나: item_ids 를 모르는 구서버가 선두만 집고 200 을 내면
// 클라이언트는 그것을 정상 응답으로 읽고 종료코드 0 을 낸다. 나머지 id 는 아무도
// 안 쥔 채 이름조차 안 불린다 — 세션은 쥐지 않은 것을 쥐었다고 믿고 일을 시작한다.
//
// 세 자리를 다 읽는다(Item.ID · Rejection.Item · Link.Item). BundleMember 계약상
// 조회조차 실패한 구성원은 Item.ID 만 채워지고, 반대로 다른 갈래에서는 Rejection
// 쪽에만 id 가 사는 판이 있을 수 있다 — 한 자리만 보면 그 갈래가 "설명 안 됨"으로
// 오분류돼 있지도 않은 스큐를 신고하게 된다.
func (r PickResult) AccountedIDs() []string {
	seen := map[string]bool{}
	var out []string
	add := func(id string) {
		if id = strings.TrimSpace(id); id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	if r.Item != nil {
		add(r.Item.ID)
	}
	add(r.Branch)
	if r.Bundle != nil {
		for _, m := range r.Bundle.Members {
			add(m.Item.ID)
			add(m.Link.Item)
			if m.Rejection != nil {
				add(m.Rejection.Item)
			}
		}
	}
	return out
}

// dedupeIDs 는 순서를 지키며 공백과 중복을 걷어낸다. 순수 함수다.
//
// 같은 id 를 두 번 넣으면 둘째 사본이 pickExplicit 의 재개 경로("이미 내 선점")를
// 타 사유가 흐려진다 — 실제로 못 집은 게 아닌데 구성원 목록에 재개 사유가 섞인다.
func dedupeIDs(ids []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// 묶음 구성원 선점 실패의 탈락 사유 코드 — rejectionOf 가 낸다.
//
// ★ judge.Reject* 표(internal/judge/eligible.go)와 **다른 자리**에 둔다. 그 표는
// 추천 시점의 적격 판정(judge.EligibleBundle)이 pick_eval.rejected 에 남기는 사유고,
// 이건 선점 **시도 자체**가 store 축에서 실패한 결과다 — 질문이 다르다(적격이냐
// vs 지금 잡혔냐). 같은 이름 공간에 섞으면 두 생애주기가 뭉개진다.
//
// 리뷰 라운드 1 finding 3: 문자열 리터럴로 두면 rejection.reason_code 로 분기하는
// 소비자가 참조할 심볼이 없고, 오타를 컴파일러가 못 잡는다.
const (
	// RejectClaimNotFound 는 지정한 id 가 큐에 없다는 뜻이다(오타이거나 지워졌다).
	RejectClaimNotFound = "not-found"
	// RejectClaimFailed 는 store 오류가 알려진 두 타입(ClaimHeldError·ClaimRefusedError)
	// 어느 쪽도 아닐 때의 안전망이다. Detail 에 원문이 항상 남으므로 코드가
	// 뭉툭해도 왜인지는 여전히 읽을 수 있다.
	RejectClaimFailed = "claim-failed"
)

// CodeOpenChildren 은 열린 자식이 있는 부모의 새 선점 거절 코드다(409). 아무것도 안 쓴 거절이고 자식이 다 닫히면 같은 요청이 선다 -
// 멱등 표에 안 남긴다(api 의 notReadyCodes).
const CodeOpenChildren = "open_children"

// OpenChildrenError 는 열린 자식이 있는 부모를 새로 집으려 한 것이다. 판정(judge.OpenChildrenRejection)이 쓰기 잠금 안에서 다시 읽은
// 재료로 낸 줄을 그대로 나른다 - 쓰기 0(시도 이벤트 예약 앞)이다. ClaimRefusedError 로 접지 않는다: 그 타입은 묶음 구성원에서 closed
// 로 접히고(rejectionOf), 처방(자식을 먼저 닫는다)이 다르다.
type OpenChildrenError struct {
	Project   string
	Rejection model.Rejection
	// Total · Hidden 은 판정의 수다(열린 자식 전부 · 그중 요청 세션의 열람 범위 밖) - 처방(Guidance)이 범위 밖 몫을 따로 말한다.
	Total, Hidden int
}

func (e *OpenChildrenError) Error() string {
	return fmt.Sprintf("항목 %s/%s 선점 거절: %s", clip(e.Project, 64), clip(e.Rejection.Item, 200), e.Rejection.Detail)
}

// Message 는 거절 한 줄이다(표면의 409 message · MCP 거절 머리).
func (e *OpenChildrenError) Message() string {
	return fmt.Sprintf("항목 %s 를 새로 집을 수 없다: %s", e.Rejection.Item, e.Rejection.Detail)
}

// Guidance 는 처방이다: 자식을 먼저 닫으라는 말과 판정이 낸 자식 pick 명령을 줄마다 통째로(범위 밖 자식은 판정이 이미 수로만 남겼다).
//
// 범위 밖 자식(판정이 수 Hidden 으로만 남겼다)은 이 세션이 집지 못한다 - 그 수와 할 수 있는 일(담당에게 묻기 · 사람의 fd parent 떼기)을
// 따로 한 줄 낸다. 범위 밖만 남은 부모는 그 줄이 처방이다.
func (e *OpenChildrenError) Guidance() string {
	var lines []string
	if e.Hidden < e.Total {
		lines = append(lines, "자식을 먼저 집어 끝낸 뒤 부모를 집어라(이미 쥔 부모는 그대로 이어 쥔다).")
		lines = append(lines, e.Rejection.Commands...)
	}
	if e.Hidden > 0 {
		lines = append(lines, fmt.Sprintf("범위 밖 자식 %d건 - 이 세션은 못 집는다: 그 프로젝트의 담당에게 묻거나 사람이 fd parent 로 뗀다.",
			e.Hidden))
	}
	return strings.Join(lines, "\n")
}

// rejectionOf 는 구성원 선점 실패를 탈락 사유 한 줄로 바꾼다. 순수 함수다.
//
// ★ 실물 오류 타입은 store.ClaimHeldError(남이 쥐고 있다)·store.ClaimRefusedError
// (없음·끝남·폐기 — 점유자 축과 무관한 사유)다. store.ConflictError 는 다른
// 도메인(스키마 제약 위반)의 타입이라 여기 안 온다 — GetItem·ClaimItem 어느 쪽도
// 그 타입을 내지 않는다.
//
// 사유 코드를 사람 말로 풀지 않는다 — 기계가 세는 값은 그대로 보인다. Detail 에는
// 항상 원문을 남긴다 — 매칭되는 타입이 없어 code 가 fallback 이어도 Detail 만으로
// 왜인지는 알 수 있게 한다.
func rejectionOf(id string, err error) *model.Rejection {
	code := RejectClaimFailed
	var held *store.ClaimHeldError
	var refused *store.ClaimRefusedError
	var children *OpenChildrenError
	var unread *OpenChildrenUnreadError
	var askerOnly *AskerOnlyError
	var unfit *AskerUnfitError
	switch {
	case errors.As(err, &askerOnly):
		// 물은 차례 관문 거절은 추천 경로의 탈락 코드(asker-only)와 같은 코드다 - 상세는 서버 문구(살아 있는 끝)다. 유예 뒤 그 카드는 새
		// 요청으로 집는다(이 200 은 저장 · 재생된다).
		return &model.Rejection{Item: id, Reason: judge.RejectAskerOnly, Detail: clip(askerOnly.Message(), 200)}
	case errors.As(err, &unfit):
		// pick 대기열이 받을 대화를 못 정했다 - 이 대화가 맡을 수 없는 답이다(조정 대화에서 집거나 사람이 넘긴다).
		return &model.Rejection{Item: id, Reason: judge.RejectAskerUnfit, Detail: clip(unfit.Message(), 200)}
	case errors.As(err, &children):
		// 열린 자식 거절은 판정이 낸 줄 그대로다(코드 · 상세 · 명령) - 추천 경로의 탈락 줄과 같은 꼴이다.
		r := children.Rejection
		return &r
	case errors.As(err, &unread):
		// 못 읽음은 고정 문구다 - 원문(확인 못 한 자식 프로젝트의 이름)은 로그에만 있다. 이 200 은 저장 · 재생된다.
		return &model.Rejection{Item: id, Reason: RejectClaimFailed, Detail: unread.Error()}
	case errors.Is(err, store.ErrNotFound):
		code = RejectClaimNotFound
	case errors.As(err, &held) && held.Sibling:
		// 같은 대화의 다른 카드가 쥐었다 — 적격 판정 축과 같은 코드를 쓴다(재개는 카드마다다). 쥔 카드의 워크트리는 오류 글에 없다(응답 전용
		// 칸 - judge.WorktreeNote 의 ★) - 이 탈락 상세는 이 요청의 응답이라 덧붙인다.
		return &model.Rejection{Item: id, Reason: judge.RejectClaimedBySibling,
			Detail: clip(strings.TrimSpace(err.Error()+" "+judge.HeldWorktreeNote(held.HolderWorktree)), 200)}
	case errors.As(err, &held) && held.SameCard:
		// 이 카드 자신의 선점인데 이 요청이 그 주인이 아니다(/clear 전 대화 · 그 카드를 연 계정 · 기기의 토큰이 아님) - 적격 판정이 이 카드의
		// 선점에 내는 코드와 같다. 처방은 회수가 아니라 그 카드를 연 계정 · 기기의 지금 대화 · 그 토큰으로 다시 부르기다(단건 409 의 안내
		// judge.SameCardNotOwnerGuidance 와 같은 뜻 - 상세는 원문).
		code = judge.RejectClaimedBySelf
	case errors.As(err, &held):
		code = judge.RejectClaimed // 남이 이미 선점했다 — 적격 판정 축과 같은 코드를 쓴다
	case errors.As(err, &refused):
		code = judge.RejectClosed // 항목이 이미 끝났거나 폐기됐다
	}
	return &model.Rejection{Item: id, Reason: code, Detail: clip(err.Error(), 200)}
}

// ackResumedTurn 은 이미 쥔 선점의 재개(쓰기 0)가 물은 대화의 것일 때 그 대화 계정 몫의 열린 알림을 확인으로 친다(선점 흔적과 같은
// AckClaim, 처리됨은 안 친다). 받는 세션의 규약은 답을 받으면 pick 하라고 하는데, 물은 대화가 선점을 쥔 채 물었으면 그 pick 은 재개다 -
// 판단 · 개정은 열린 차례의 답을 확인하지 않으므로(generalTrace) 재개가 흔적을 안 남기면 처리한 답이 미확인으로 남아 초인종이 다시 운다.
//
// ★ 열린 물은 차례 카드에서만, 이 잠금 안에서 주체 · 세션을 다시 잰 **뒤** 관문 판정(judge.AskerGate - 쓰기 관문과 같은 재료 · 같은
// 판정)이 PassAsker 일 때만 확인한다. 선점 행 예외(다른 대화가 쥔 선점의 재개)는 답의 수신권이 아니라 확인하지 않는다 - 그 답은 물은
// 대화의 몫이다. 재개는 거절하지 않는다(관문 밖) - 판정은 확인 여부만 가른다.
func (s *Service) ackResumedTurn(ctx context.Context, t *store.Tx, project string, it model.Item, sessionID, sessionCC string) error {
	if it.State.Closed() || !judge.AskedTurnOpen(it.Labels) {
		return nil
	}
	if _, err := s.requireWriterAs(ctx, t, writeProbe{sessionID: sessionID}, "pick"); err != nil {
		return err
	}
	in, err := t.AskerGateInput(judge.GatePick, project, it.ID, sessionID, sessionCC, principalOf(ctx), s.now())
	if err != nil {
		return err
	}
	if judge.AskerGate(in).Kind != judge.PassAsker {
		return nil
	}
	return t.NotifyTrace(store.TraceBy{Principal: principalOf(ctx), At: s.now()}, project, it.ID, sessionID, store.AckClaim, "")
}

// askerPreview 는 열린 물은 차례 후보(judge.AskedTurnOpen)마다 「이 세션이 지금 집으면」의 물은 차례 관문 판정을 Candidate.Asker 에
// 싣고(거절이면 탈락 사유 asker-only - judge 의 ④c), 관문이 대기열(받을 세션 없음 · 조용함)로 열면 pick 대기열 판정(judgeQueue)을
// Candidate.QueueUnfit 에 싣는다(막히면 asker-unfit - ④d). 쓰기 관문 · 대기열과 같은 판정 · 재료 규칙이고 한 읽기 스냅숏이다 - 실제 선점은
// pickExplicit 이 잠금 안에서 다시 잰다. 순위 · 기아 가중에는 안 쓴다. 못 읽으면 pick 실패다(안 보임은 없음이 아니다).
func (s *Service) askerPreview(ctx context.Context, sessionID, sessionCC string, cands []judge.Candidate) error {
	var keys []model.ItemRef
	for _, c := range cands {
		if !c.Item.State.Closed() && judge.AskedTurnOpen(c.Item.Labels) {
			keys = append(keys, model.ItemRef{Project: c.Item.Project, Item: c.Item.ID})
		}
	}
	if len(keys) == 0 {
		return nil
	}
	now := s.now()
	return s.st.ReadSnapTx(ctx, func(t *store.Tx) error {
		r := t.Reader()
		var writer judge.GateWriter
		if sessionID != "" {
			row, ok, err := store.SessionConversationIn(ctx, r, sessionID)
			if err != nil {
				return err
			}
			writer = judge.WriterOf(row, ok, sessionCC)
		}
		gates, err := store.AskerGatesIn(ctx, r, judge.GatePick, keys, writer, store.AuthMachineOf(principalOf(ctx)), now)
		if err != nil {
			return err
		}
		queue := s.newQueueJudge(t, sessionID, now)
		for i := range cands {
			g, ok := gates[model.ItemRef{Project: cands[i].Item.Project, Item: cands[i].Item.ID}]
			if !ok {
				continue
			}
			cands[i].Asker = g.Verdict
			if !g.Verdict.Queued() || sessionID == "" {
				continue
			}
			qv, err := queue.of(ctx, cands[i].Item.Project, cands[i].Item.ID)
			if err != nil {
				return err
			}
			cands[i].QueueUnfit = qv.unfit()
		}
		return nil
	})
}

// siblingIndex 는 후보들에 걸린 판단 링크를 모아 judge 가 쓸 색인으로 만든다.
//
// 실패해도 pick 을 실패시키지 않는다 — 형제 축 하나 때문에 추천을 잃는 것이 더 나쁘고,
// 빈 색인이면 나머지 두 축이 그대로 돈다. 못 읽은 사실은 derive 에 안 넣는다
// (derive 에 넣으면 FreshnessOf 가 git 축을 낡음으로 접는다). 대신 로그에 남기고,
// **두 번째 반환값**으로 호출부에 그대로 넘긴다 — 호출부가 그걸 Bundle.Scope
// 문장에 적어야 "구성원 0건"(형제가 실제로 없다)과 "형제 축을 아예 못 읽었다"가
// 같은 값(빈 색인)으로 접히지 않는다. 이건 error 가 아니다: pick 을 실패시키지
// 않는다는 계약은 그대로다 — 이 값을 무시해도 판정 자체는 여전히 옳게 돈다.
func (s *Service) siblingIndex(ctx context.Context, project string, cands []judge.Candidate) (judge.SiblingIndex, bool) {
	ids := make([]string, 0, len(cands))
	for _, c := range cands {
		ids = append(ids, c.Item.ID)
	}
	links, err := s.st.JudgmentLinksForItems(ctx, project, ids)
	if err != nil {
		s.log.WarnContext(ctx, "형제 색인 조회 실패 — 형제 축 없이 판정한다",
			"project", clip(project, 64), "count", len(ids), "error", err.Error())
		return judge.SiblingIndex{}, false
	}
	return judge.SiblingIndex(links), true
}

// closeDeclarations 는 후보들에 걸린 **롤백된 종료 선언**을 항목별로 모은다.
//
// siblingIndex 와 같은 모양이다. 실패해도 pick 을 실패시키지 않는다 — 이 축 하나
// 때문에 추천을 통째로 잃는 것이 더 나쁘고, 축이 없어도 나머지 판정은 그대로 돈다.
// 못 읽은 사실은 **derive 에 안 넣는다**. 바로 위 siblingIndex 가 같은 함수에서 같은
// 판단을 이미 내렸다 — "못 읽은 사실은 derive 에 안 넣는다(derive 에 넣으면
// FreshnessOf 가 git 축을 낡음으로 접는다). 대신 로그에 남기고, **두 번째 반환값**으로
// 호출부에 그대로 넘긴다." pick 은 git 읽기가 실제로 도는 경로라 예외가 안 선다.
// 호출부는 그 bool 을 EligibleInput.CloseDeclarationsRead 와 Bundle.Scope 문장에
// 태워야 한다 — 안 그러면 "선언 0건"(진짜로 없다)과 "이 축을 아예 못 읽었다"가
// 같은 값(빈 맵)으로 접힌다.
//
// ★ 원장이 낸 수를 그대로 안 쓴다. 관문 둘을 **여기서** 건다(store 는 원장만 읽는다 —
// SQL 조인을 쓰면 json_extract 를 조인 조건에 넣어야 하는데 그 선례가 저장소에 0건이다):
//
//  1. **시간 앵커.** 항목의 CreatedAt **이후**의 선언만 남긴다. item 의 PK 가
//     (project, id) 라 지워졌다 다시 만들어진 id, 프로젝트를 옮겨 비워진 뒤 재사용된
//     id 가 옛 화신의 선언을 물려받는다. 두 값 다 이미 손에 있어 추가 조회가 없다.
//     ★ 앵커는 **접힌 값 단위**로 건다. store 가 항목별로 접어 주므로 여기 오는 시각은
//     마지막 선언(Last) 하나뿐이다 — 그것조차 생성 이전이면 그 접힘은 통째로 옛 화신의
//     것이라 버린다. 생성 시각을 걸치는 접힘은 남는데, 그 상태는 같은 id 가 지워졌다
//     다시 만들어진 **뒤에 또** 롤백된 finish 가 나야 성립한다(실측 0건). 그 갈래에서
//     수가 실제보다 커지는 것은 아는 한계다.
//     같은 시각은 **안 센다** — 항목이 있어야 닫을 수 있으니 동시각은 이 화신의 선언일
//     수 없고, 애매한 쪽은 하한으로 접는 것이 이 축의 규율이다.
//
//  2. **좌표 어긋남은 표류와 가른다.** 후보 목록에 없는 id 의 선언은 **버린다**.
//     실측 3건이 그 모양이다(platform 에서 친 finish 인데 항목은
//     kweiza-cc-plugins 에 있다 — fd-session-row-fanout·fd-ci-timing-baseline·
//     fd-prescribe-unclaimed-fires-after-finish). 그것은 좌표 오류지 표류가 아니다.
//
// ★ 이 수는 **하한이다.** LogEvent 가 쓰기 실패를 WARN 으로만 삼키고(store/event.go 의
// LogEvent), BeginTx 가 실패한 트랜잭션은 이벤트를 예약조차 안 하므로, 원장에 안 써진
// 마무리가 있을 수 있다. 문구가 그렇게 말해야 한다.
// (예전에는 "flushDeferred 가 트랜잭션의 ctx 를 그대로 쓴다"가 첫 사유였다. 그 갈래는
// 닫혔다 — store.flushCtx 가 취소를 떼고 예산을 다시 건다.)
func (s *Service) closeDeclarations(ctx context.Context, project string,
	cands []judge.Candidate) (map[string]model.CloseDeclaration, bool) {

	items := make([]model.Item, 0, len(cands))
	for _, c := range cands {
		items = append(items, c.Item)
	}
	out, err := s.closeDeclarationsOf(ctx, project, items)
	if err != nil {
		s.log.WarnContext(ctx, "종료 선언 조회 실패 — 이 축 없이 판정한다",
			"project", clip(project, 64), "count", len(cands), "error", err.Error())
		return nil, false
	}
	return out, true
}

// closeDeclarationsOf 는 closeDeclarations 의 본체다(같은 두 규칙 - 시간 앵커 · 좌표 어긋남 버림). 못 읽으면 오류 그대로다 - 화면(칸반 ·
// 카드 상세)은 그것을 못 읽은 축으로 고백한다(pick 은 위에서 경고 한 줄로 접는다).
func (s *Service) closeDeclarationsOf(ctx context.Context, project string, items []model.Item) (map[string]model.CloseDeclaration, error) {
	all, err := s.st.CloseDeclarationsByItem(ctx, project)
	if err != nil {
		return nil, err
	}
	out := make(map[string]model.CloseDeclaration, len(items))
	for _, it := range items {
		d, ok := all[it.ID]
		if !ok || d.Count() == 0 {
			continue
		}
		if !d.Last.After(it.CreatedAt) {
			continue
		}
		out[it.ID] = d
	}
	return out, nil
}

// closeDeclaredOf 는 항목 하나의 종료 선언을 응답에 실을 포인터로 바꾼다. 순수 함수다.
//
// ★ **포인터의 뜻은 PathCheck 의 규약 그대로다**(PickResult.PathCheck 의 주석):
// nil 은 "이 응답은 그 축을 안 읽었다"이고, 그 상태가 실제로 난다 — 구서버 + 신
// 클라이언트, 그리고 이 필드가 생기기 전에 굳은 오프라인 캐시가 그것을 만든다.
// 그래서 **읽었으면 선언이 0건이어도 non-nil 을 싣는다**(zero 값 = 읽었고 0건).
// 값 타입이나 "있을 때만 채움"으로 두면 그 두 상태가 한 값으로 접히고, 그러면
// 원장을 못 읽은 응답이 "이 항목은 깨끗하다"를 관측 없이 단정한다 —
// checkItemPaths 가 "절대 nil 을 돌려주지 않는다"로 선 것과 같은 자리다.
//
// read 가 false 면 맵을 아예 안 본다. 그때 못 읽었다는 사실은 Bundle.Scope 가 말한다
// (bundleScope 의 closeRead 인자) — 항목마다 같은 고백을 반복하지 않는다.
func closeDeclaredOf(m map[string]model.CloseDeclaration, id string, read bool) *model.CloseDeclaration {
	if !read {
		return nil
	}
	d := m[id] // 없으면 zero — "읽었고 0건"이다. 맵 원소의 주소는 못 잡으므로 복사본을 낸다
	return &d
}

// bundleScope 는 Bundle.Scope 문장을 만든다. 순수 함수다 — 시험이 DB 없이 문구를 고정한다.
//
// ★ total 은 **적격 여부와 무관하게 후보 전부를 센 수**(len(cands))다. EligibleBundle
// 내부에서 실제로 이웃 후보가 된 집합(fit·absorbable)의 크기는 Bundle 구조체가 안
// 돌려준다. 그 수를 "적격 항목" 이라고 잘못 부르면(실측: 후보 5·적격 3인데
// "이웃 후보는 적격 항목 5건이다") 관측한 적 없는 사실을 단정하는 것이 된다.
// 그래서 total 은 "관찰한 후보"라고만 부른다 — len(cands) 에 대해 참인 문장이다.
//
// sibRead 가 false 면 형제 축을 못 읽었다는 사실을 문장에 남긴다. 키 부재를 값으로
// 접지 않는다는 전역 규율이 이 한 줄에서도 지켜져야 한다 — 안 남기면 이 묶음이
// "형제가 진짜로 없다"인지 "형제 축을 아예 못 봤다"인지 응답만으로 못 가른다.
//
// closeRead 도 같은 규율이고 **따로 적는다.** 하나로 뭉치면 "형제는 읽었고 종료 선언만
// 못 읽었다"가 화면에서 "둘 다 못 읽었다"와 같아진다. 이쪽은 항목마다 낼 수도 있지만
// 그러면 같은 고백이 후보 수만큼 반복되므로, 축의 상태는 축의 자리(범위 문장)에서
// 한 번만 말한다 — 항목별 값은 PickResult.CloseDeclared 가 나른다.
func bundleScope(total int, sibRead, closeRead bool) string {
	sc := fmt.Sprintf("관찰한 후보는 전체 %d건이다(적격 여부와 무관하게 센 수다). "+
		"그 중 선두와 형제·선행 축으로 **직접** 이어진 것만 묶었다(전이 없음)", total)
	if !sibRead {
		sc += " · 형제 축(같은 판단에 함께 걸린 형제)은 이번에 못 읽었다 — " +
			"이 묶음은 선행·경로 축만 보고 나온 결과다"
	}
	if !closeRead {
		sc += " · 이 후보들이 이미 닫히려다 롤백된 적이 있는지(원장의 item.finish)는 " +
			"이번에 못 읽었다 — 이 순위는 그 축 없이 나온 결과다"
	}
	return sc
}

// siblingCards 는 카드 sessionID 와 같은 대화의 다른 카드 가운데 부른 주체에게 형제인 카드(세션 id → 워크트리 끝 이름)다 - 추천의 탈락
// 사유가 그 카드의 선점을 남의 것과 가른다(judge.RejectClaimedBySibling). 읽기는 배너와 같은 store.ConversationClaims 하나다(선점 주인
// 판정과 같은 함수). 못 읽으면 nil 이고 파생 실패로 남긴다 - 사유만 「남의 선점」으로 접히고 순위는 같다(선점된 항목은 어느 쪽이든 탈락).
func (s *Service) siblingCards(ctx context.Context, sessionID string, d *derive) map[string]string {
	if sessionID == "" {
		return nil
	}
	cs, err := s.st.ConversationClaims(ctx, sessionID, store.OwnerAuthOf(principalOf(ctx)))
	if err != nil {
		d.fail("conversation-claims", err)
		return nil
	}
	out := map[string]string{}
	for _, c := range cs {
		out[c.Card] = c.Worktree
	}
	return out
}

// pickRecommend 는 적격 항목 하나를 고르고 탈락 사유 전부를 남긴다.
func (s *Service) pickRecommend(ctx context.Context, proj model.Project, in PickInput,
	live []judge.LiveSession, selfCC string, d *derive, now time.Time) (PickResult, error) {

	cands, scope, openCount, err := s.candidates(ctx, proj, in.SessionID, in.SessionCC, live)
	if err != nil {
		return PickResult{}, err
	}
	facts := s.afterFacts(ctx, proj, cands, d)
	held, err := s.heldResources(ctx, proj.ID)
	if err != nil {
		return PickResult{}, err
	}

	sib, sibRead := s.siblingIndex(ctx, proj.ID, cands)
	closed, closeRead := s.closeDeclarations(ctx, proj.ID, cands)
	sibCards := s.siblingCards(ctx, in.SessionID, d)
	best, rejected := judge.EligibleBundle(judge.EligibleInput{
		Self: in.SessionID, SelfCC: selfCC, Candidates: cands, Live: live, Facts: facts, HeldResources: held,
		SiblingCards: sibCards,
		// ★ 맵과 bool 을 **함께** 싣는다. 빈 맵 하나로 접으면 "선언 0건"과 "이 축을 아예
		// 못 읽었다"가 judge 안에서 같은 값이 되고, Go 의 nil 맵 조회는 zero 를 내므로
		// 순수 함수 시험이 두 상태를 가를 관측점을 하나도 못 갖는다. 같은 구조체의
		// HeldResources 가 "비어 있으면 아무도 안 쥠"이라는 정반대 계약이라 nil 을
		// "안 읽음"으로 재활용할 수도 없다.
		CloseDeclarations:     closed,
		CloseDeclarationsRead: closeRead,
		// Now 는 기아 축(judge.StarvationAge)에만 쓴다. 주입된 시계를 그대로 넘긴다 —
		// 여기서 time.Now() 를 부르면 시험이 가짜 시계를 밀어도 이 축만 실시계로
		// 판정한다(fd-lane-timestamps-ignore-injected-clock 이 고발한 그 모양이다).
		Now: now,
	}, sib)

	res := PickResult{Scope: scope, QueueOpen: &openCount}
	// ★ 형제 큐는 **추천을 고른 뒤에** 붙인다. 이 값은 순위에 하나도 안 들어가고
	//   (WorkspaceQueues 의 머리말), 그 무관함이 코드 순서로도 보여야 한다.
	if in.Workspace {
		if r, rerr := s.Roster(ctx, proj.ID); rerr != nil {
			d.fail("workspace-queues", rerr)
		} else {
			res.WorkspaceQueues = s.workspaceQueues(ctx, r, proj.ID)
		}
	}
	eval := model.PickEval{Project: proj.ID, SessionID: in.SessionID, Rejected: rejected}
	if best != nil {
		eval.Picked = best.Lead.Item.ID
		for _, m := range best.Members {
			eval.PickedWith = append(eval.PickedWith, m.Item.ID)
		}
	}
	// ★ 적격 0건도 기록이다. 사유가 없으면 큐는 블랙박스가 되고,
	//   블랙박스는 두 번째 세션부터 무시된다.
	if err := s.st.RecordPickEval(ctx, eval); err != nil {
		return PickResult{}, err
	}
	// 응답의 탈락 사유는 저장한 뒤의 사본이다 - 형제 탈락에만 쥔 카드의 워크트리를 덧붙인다. 저장값(pick_eval - 진행 화면의 사유 예시로
	// 다른 계정도 읽는다)에는 이름이 없다(judge.WorktreeNote 의 ★).
	res.Rejected = judge.RejectionsInResponse(rejected, cands, sibCards)
	// picked_count 는 선두를 포함한 묶음 크기다. best 가 nil 이면 0 이다 —
	// 여기서 1을 더하면 "추천 없음"인데도 1건 집은 것처럼 로그가 거짓말한다.
	pickedCount := 0
	if best != nil {
		pickedCount = len(eval.PickedWith) + 1
	}
	s.st.LogEvent(ctx, "item.pick", proj.ID, in.SessionID, map[string]any{
		"picked": eval.Picked, "picked_count": pickedCount,
		"count": len(cands), "skipped": len(rejected),
	})

	if best == nil {
		res.Mode = PickNone
		res.Reason = fmt.Sprintf("적격 항목이 0건이다(후보 %d건, 탈락 사유 %d줄). %s",
			len(cands), len(rejected), scope)
		res.Derived = d.result(now)
		s.log.InfoContext(ctx, "추천 없음",
			"project", proj.ID, "session_id", in.SessionID, "count", len(cands), "skipped", len(rejected))
		return res, nil
	}

	item := best.Lead.Item
	res.Mode, res.Item, res.Branch = PickRecommended, &item, item.ID
	res.Overlaps = best.Lead.Overlaps
	res.Setup = SetupCommands(proj.Path, proj.DefaultBranch, item.ID)
	res.PathCheck = s.checkItemPaths(ctx, proj, item.Paths)
	// ★ 추천 갈래도 이 축을 낸다. 여기 선두는 정의상 선행이 충족된 항목이지만, 그렇다고
	// **비워 두면 안 된다** — RenderPick 은 갈래를 구분하지 않으므로 nil 이 그대로 화면의
	// "이 응답은 그 축을 안 읽었다"가 되고, 신선한 온라인 응답에 거짓 원인이 붙는다.
	// 이미 모은 facts 를 그대로 쓴다(순수 함수라 조회가 늘지 않는다).
	res.AfterCheck = afterVerdictFrom(item, facts, nil)
	// ★ 선두에도 싣는다. renderBundle 은 Members(선두 제외)만 받아 선두를 모르므로,
	// 구성원 자리에만 심으면 이 사고를 낳은 그 항목에 대해 응답이 통째로 침묵한다.
	res.CloseDeclared = closeDeclaredOf(closed, item.ID, closeRead)
	// 대기열 표지는 선두를 고른 **뒤에** 붙인다 - 순위 · 기아 가중 · 탈락에 안 든다(QueuedAnswer 의 머리말).
	receivers, _ := s.openReceivers(ctx, proj.ID, []model.Item{item}, now, d)
	if rc := receivers[item.ID]; rc != nil && rc.Waiting != nil {
		res.QueuedAnswer = *rc.Waiting
	}
	if res.Setup == nil {
		d.note("setup:"+clip(item.ID, 64),
			"항목 id 가 브랜치·디렉토리 이름으로 안전하지 않아 워크트리 준비 명령을 만들지 않았다")
	}
	// ★ 묶음은 여기서 조립한다. 구성원의 판단 전문(Notes)은 **안 싣는다** — 추천은
	// 아직 선점이 아니라서, 후보마다 전문을 실으면 컨텍스트만 태운다(설계 §6).
	// PathCheck 는 구성원별로 따로 본다 — 합치면 `fd move <id>` 처방이 엉뚱한
	// id 를 가리키게 된다(경로 겹침·부재는 항목 단위 사실이다).
	res.Bundle = &BundleInfo{
		Reason: best.Reason,
		Scope:  bundleScope(len(cands), sibRead, closeRead),
	}
	for i, m := range best.Members {
		res.Bundle.Members = append(res.Bundle.Members, BundleMember{
			Item: m.Item, Link: best.Links[i],
			PathCheck: s.checkItemPaths(ctx, proj, m.Item.Paths),
			// ★ 종료 선언도 구성원마다 **자기 것**을 싣는다. 합치거나 선두 것을 빌려주면
			// 화면이 엉뚱한 항목을 "이미 닫히려 했다"고 지목한다 — PathCheck 을 항목
			// 단위로 가른 것과 같은 이유다(둘 다 항목 단위 사실이다).
			CloseDeclared: closeDeclaredOf(closed, m.Item.ID, closeRead),
			// ★ 선행 축도 구성원마다 자기 것을 싣는다. 추천 구성원은 blockedOnlyBy 로
			// **선두가 풀어 주는 것을 전제로** 들어온 항목일 수 있어서, 이 자리가 그
			// 전제를 화면에 드러내는 유일한 줄이다. facts 는 이미 모아 뒀다(순수 계산).
			AfterCheck: afterVerdictFrom(m.Item, facts, nil),
			// Notes 는 안 싣는다 — 추천은 아직 안 집은 것이라
			// 후보마다 전문을 실으면 컨텍스트를 태운다(설계 §6).
		})
	}
	// ★ 실제로 통하는 인자만 처방한다(태스크 7 리뷰 라운드 1 finding 1 이 남긴 규율).
	// mcpsrv 의 pick 도구는 additionalProperties:false·DisallowUnknownFields 로
	// 모르는 필드를 거절하므로, 스키마에 없는 인자를 처방하면 이 응답의 유일한
	// 실행 가능 줄이 "json: unknown field" 로 죽는다.
	//
	// 태스크 9 가 item_ids 를 실제로 스키마에 더했다 — 그래서 구성원이 있는 묶음은
	// 이제 item_ids 에 [선두, 구성원...] 순서대로를 처방한다. 구성원이 없는
	// (묶음 크기 1인) 추천은 **여전히 item_id 를 처방한다** — 그 모양은 항상
	// item_id 로 통하는 단독 선점·재개 경로 그대로이고, 배열에 원소 하나만
	// 담아 item_ids 를 쓰라고 시키면 더 짧고 이미 검증된 경로를 두고 에둘러
	// 가라고 하는 것이라 정직하지 않다.
	if len(best.Members) > 0 {
		ids := make([]string, 0, len(best.Members)+1)
		ids = append(ids, item.ID)
		for _, m := range best.Members {
			ids = append(ids, m.Item.ID)
		}
		res.Reason = fmt.Sprintf("%s · 후보 %d건 중 1순위다. "+
			"아직 선점하지 않았다 — 집으려면 item_ids 에 [%s] 를 선두부터 순서대로 주고 다시 불러라",
			best.Reason, len(cands), strings.Join(ids, ", "))
	} else {
		res.Reason = fmt.Sprintf("%s · 후보 %d건 중 1순위다. "+
			"아직 선점하지 않았다 — 집으려면 item_id 에 %s 를 주고 다시 불러라",
			best.Reason, len(cands), item.ID)
	}
	// ★ 여기서 오류를 올리면 **이미 만들어 원장에 적기까지 한 결과를 통째로 버린다.**
	// 이 줄에 오기까지 후보 수집·판정·묶음 조립이 끝났고 RecordPickEval 이 이미
	// "이 세션에 X 를 추천했다"를 썼다. 거기서 500 을 내면 원장과 응답이 갈라진다 —
	// 다음 사람이 pick_eval 을 읽고 "추천이 나갔는데 왜 아무도 안 집었나"를 묻는데
	// 그 질문에 답할 근거가 어디에도 없다.
	//
	// 그리고 같은 함수가 **같은 테이블을 읽는 다른 조회**(siblingIndex)에 대해서는 이미
	// 부드럽게 실패하며 그 사실을 Bundle.Scope 에 적는다. 한 함수 안에 정반대의 실패
	// 정책 둘이 있었다. notesOrNote 는 그 비대칭을 없애는 자리이고, 못 읽은 사실은
	// 아래 d.result 가 파생 실패 축으로 그대로 나른다(침묵으로 접지 않는다).
	s.notesOrNote(ctx, proj.ID, item.ID, &res, d)
	res.Derived = d.result(now)
	s.log.InfoContext(ctx, "추천",
		"project", proj.ID, "session_id", in.SessionID, "item", item.ID,
		"count", len(cands), "skipped", len(rejected), "overlaps", len(res.Overlaps),
		"bundle", len(best.Members))
	return res, nil
}

// candidates 는 판정에 넣을 후보 집합과 **그 범위를 설명하는 문장**을 만든다.
//
// 범위는 열린 항목 ∪ 살아 있는 세션이 쥔 항목이다.
// ★ 살아 있지 않은 세션이 쥔 항목은 여기 안 들어온다(저장 계층에 전 항목 열거가 없다).
// 그 사실을 Scope 문장으로 낸다 — 안 본 것을 침묵하면 "겹침 없음"과 "이 축을 안 본다"가
// 구분되지 않는 것과 똑같은 실패가 후보 집합에서 재현된다.
//
// ★ 열린 자식(judge.Candidate.OpenChildren)도 여기서 읽는다 - 좌표는 요청 세션의 열람 범위(readScope) 안만, 범위 밖은 수로만. 못 읽으면
// pick 실패다(Dependents 와 같은 결말 - 안 보임은 없음이 아니다).
func (s *Service) candidates(ctx context.Context, proj model.Project, sessionID, sessionCC string, live []judge.LiveSession) ([]judge.Candidate, string, int, error) {
	open, err := s.st.ListOpen(ctx, proj.ID)
	if err != nil {
		return nil, "", 0, err
	}
	items := make([]model.Item, 0, len(open))
	seen := map[string]bool{}
	for _, it := range open {
		items = append(items, it)
		seen[it.ID] = true
	}

	claimedCount := 0
	for _, l := range live {
		ids, err := s.st.ClaimedItems(ctx, l.ID)
		if err != nil {
			return nil, "", 0, err
		}
		for _, id := range ids {
			if seen[id] {
				continue
			}
			it, err := s.st.GetItem(ctx, proj.ID, id)
			if errors.Is(err, store.ErrNotFound) {
				continue // 다른 프로젝트의 선점이다
			}
			if err != nil {
				return nil, "", 0, err
			}
			seen[id] = true
			items = append(items, it)
			claimedCount++
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })

	// ★ 열린 자식은 후보 묶음 전체를 읽기 스냅숏 하나 · 질의 둘로 읽는다(부모마다 따로 읽으면 후보 수만큼 트랜잭션이 는다). 거름은 후보
	//   id 뿐이다 - 후보가 아닌 부모(이미 닫힌 부모 등)의 자식까지 읽으면 그 범위 판정 하나의 실패가 무관한 후보의 추천을 깨고, 후보가
	//   0 이면 조회하지 않는다. 범위 판정은 한 판정기라 세션 · 명부를 한 번 읽는다(readScope). 못 읽으면 pick 실패다(안 보임은 없음이
	//   아니다) - 원문은 로그에만.
	parents := make([]string, 0, len(items))
	for _, it := range items {
		if it.Project == proj.ID {
			parents = append(parents, it.ID)
		}
	}
	kids, err := s.st.OpenChildrenOfParents(ctx, proj.ID, parents, s.scoped(readScope(sessionID)), model.OpenChildListLimit)
	if err != nil {
		return nil, "", 0, s.openChildrenUnread(ctx, proj.ID, "", err)
	}
	cands := make([]judge.Candidate, 0, len(items))
	for _, it := range items {
		c := judge.Candidate{Item: it}
		if cl, err := s.st.GetClaim(ctx, proj.ID, it.ID); err == nil && cl.ReleasedAt == nil {
			c.ClaimedBy = cl.SessionID
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, "", 0, err
		}
		if c.Dependents, err = s.st.Dependents(ctx, proj.ID, it.ID); err != nil {
			return nil, "", 0, err
		}
		if it.Project == proj.ID {
			c.OpenChildren = kids[it.ID] // 후보는 이 프로젝트의 카드다(다른 프로젝트의 선점은 위에서 걸렀다)
		}
		// Needs 는 .flightdeck.yaml 의 resources 에서 온다. Tier A 에는 그 파일을 읽는
		// 코드가 없으므로 **비어 있다** — 지어내지 않는다. 자원 축은 그때 살아난다.
		cands = append(cands, c)
	}
	if err := s.askerPreview(ctx, sessionID, sessionCC, cands); err != nil {
		return nil, "", 0, err
	}
	scope := fmt.Sprintf("후보 = 열린 항목 %d건 + 살아 있는 세션이 쥔 항목 %d건. "+
		"살아 있지 않은 세션이 쥔 항목은 후보에 없다", len(open), claimedCount)
	// ★ len(open) 을 scope 문자열과 **같은 자리에서** 낸다. 호출부가 따로 세면 그 사이에
	// sessionCards 가 끼어들어 인접한 두 줄이 다른 수를 찍을 수 있고, 나중에 이 함수의
	// 술어가 바뀌면 두 줄이 영구히 갈린다.
	return cands, scope, len(open), nil
}

// afterVerdict 는 항목 하나의 선행 충족을 판정한다 — 사실을 모아 afterVerdictFrom 에 넘긴다.
//
// ★ 선행이 없으면 충족이다 — judge.AfterSatisfied 와 같은 계약이라 여기서 다시 정의하지
// 않는다. 다만 조회를 건너뛴다: 없는 선행에 afterFacts 를 돌리면 git 을 공짜로 한 번 친다.
func (s *Service) afterVerdict(ctx context.Context, proj model.Project, item model.Item,
	inCall []string, d *derive) *AfterVerdict {
	if len(item.After) == 0 {
		return &AfterVerdict{Satisfied: true}
	}
	return afterVerdictFrom(item, s.afterFacts(ctx, proj, []judge.Candidate{{Item: item}}, d), inCall)
}

// afterVerdictOf 는 후보 0~1건에 대한 선행 판정이다. 후보가 없으면 **nil** 이다 —
// 판정할 대상이 없다는 뜻이고, 이 축의 0값(Satisfied:true)으로 접으면 못 읽은 항목에
// 대해 "선행이 충족됐다"를 단정하게 된다.
func (s *Service) afterVerdictOf(ctx context.Context, proj model.Project,
	cands []judge.Candidate, inCall []string, d *derive) *AfterVerdict {
	if len(cands) == 0 {
		return nil
	}
	return s.afterVerdict(ctx, proj, cands[0].Item, inCall, d)
}

// afterVerdictFrom 은 **순수 함수**다. 사실을 이미 들고 있는 호출부(추천 경로)가
// 조회를 되풀이하지 않고 같은 답을 얻는 자리다 — 판정을 두 벌로 베끼면 두 갈래가 표류한다.
func afterVerdictFrom(item model.Item, facts judge.AfterFacts, inCall []string) *AfterVerdict {
	ok, reasons := judge.AfterSatisfied(item.After, facts)
	v := &AfterVerdict{Satisfied: ok, Reasons: reasons}
	if ok {
		return v
	}
	// 미충족 선행 중 이 호출이 함께 집는 것을 가려낸다.
	//
	// ★ **자기 자신은 뺀다.** inCall 에는 이 항목도 들어 있고, 안 빼면 자기를 선행으로
	// 가리키는 항목(스키마가 막지 않는다)이 "함께 집는다"로 접힌다.
	// ★ 그리고 **미충족인 축만** 싣는다. 충족된 선행이 우연히 같은 호출에 있어도 그것은
	// 이 줄이 말하려는 사실이 아니다.
	sibling := make(map[string]bool, len(inCall))
	for _, id := range inCall {
		if id != item.ID {
			sibling[id] = true
		}
	}
	for _, a := range item.After {
		// ★ **같은 프로젝트의 선행만 «함께 집는다»가 될 수 있다.** inCall 은 이 호출이
		//   집는 항목 id 목록인데 그 호출은 프로젝트 하나에 걸리므로(pick 의 Project),
		//   다른 프로젝트의 같은 id 를 여기서 맞추면 **남의 항목을 내가 함께 집는다**고
		//   화면이 거짓말한다. 교차 프로젝트 선행은 그 프로젝트에서 따로 집어야 한다.
		if a.Item == "" || a.Project != "" || !sibling[a.Item] {
			continue
		}
		if st, known := facts.ItemStates[judge.AfterItemKey(a)]; !known || st != model.ItemDone {
			v.WithInCall = append(v.WithInCall, a.Item)
		}
	}
	return v
}

// afterFacts 는 선행 조건 판정에 필요한 **사실**을 모은다. 판정은 judge 가 한다.
//
// ★ 키 부재와 값을 가른다. 못 읽은 축은 **넣지 않는다** — 넣으면 "조회하지 않았다"가
// "충족되지 않았다"로 접히고, 조회를 빠뜨린 버그가 정상적인 대기로 보인다.
// 대신 못 읽었다는 사실을 Failures 에 남긴다.
func (s *Service) afterFacts(ctx context.Context, proj model.Project, cands []judge.Candidate, d *derive) judge.AfterFacts {
	f := judge.AfterFacts{
		ItemStates:  map[string]model.ItemState{},
		JobStates:   map[string]string{},
		SHAAncestry: map[string]judge.AncestryResult{},
	}
	var g GitReader
	if strings.TrimSpace(proj.Path) != "" {
		g = s.gitIn(proj.Path, readNow) // 판정이 기대는 조상 판정이다, 판정 자리에 선다
	}
	for _, c := range cands {
		for _, a := range c.Item.After {
			switch {
			case a.Item != "":
				// ★ 키는 **judge 와 같은 함수**로 만든다(AfterItemKey). 여기서 문자열을
				//   직접 조립하면 한쪽만 고쳐지고, 어긋난 키는 오류가 아니라 「조회하지
				//   않았다」로 나타난다 — 기다리면 풀린다고 믿게 만드는 그 모양이다.
				key := judge.AfterItemKey(a)
				if _, done := f.ItemStates[key]; done {
					continue
				}
				// ★ 선행이 **다른 프로젝트**의 것이면 거기서 읽는다(증분 015). 빈 값은
				//   자기 프로젝트라, 워크스페이스가 아닌 전건이 지금까지와 같은 질의를 탄다.
				depProject := proj.ID
				if a.Project != "" {
					depProject = a.Project
				}
				dep, err := s.st.GetItem(ctx, depProject, a.Item)
				if errors.Is(err, store.ErrNotFound) {
					// 키를 안 넣는다 → after-unknown. 그리고 그 사실을 표면에 낸다:
					// 존재하지 않는 선행은 "기다리면 풀린다"가 아니라 오타다.
					d.note("after-item:"+clip(key, 96),
						fmt.Sprintf("항목 %s 의 선행 %s 가 큐에 없다 — 오타이거나 지워졌다", c.Item.ID, key))
					continue
				}
				if err != nil {
					d.fail("after-item:"+clip(key, 96), err)
					continue
				}
				f.ItemStates[key] = dep.State

			case a.Job != "":
				// 잡은 Tier B 다. 조회하지 않았다는 사실을 그대로 둔다(키 부재 = after-unknown).
				d.note("after-job:"+clip(a.Job, 64),
					"잡 상태는 Tier B 다 — 이 서버는 잡을 조회하지 않는다(판정 자체를 안 했다)")

			case a.SHA != "":
				if _, done := f.SHAAncestry[a.SHA]; done {
					continue
				}
				if g == nil {
					d.note("after-sha:"+clip(a.SHA, 40), "프로젝트 경로가 없어 조상 판정을 못 했다")
					continue
				}
				res, err := g.Ancestry(ctx, a.SHA, proj.DefaultBranch)
				if err != nil {
					d.fail("after-sha:"+clip(a.SHA, 40), err)
					continue
				}
				d.ok()
				f.SHAAncestry[a.SHA] = res
			}
		}
	}
	return f
}

// heldResources 는 지금 쥐어져 있는 자원의 점유자 색인이다.
func (s *Service) heldResources(ctx context.Context, project string) (map[string]string, error) {
	holds, err := s.st.ListHeld(ctx, project)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, h := range holds {
		holder := h.SessionID
		if holder == "" {
			holder = "job:" + h.JobID // 잡이 쥔 것도 남이 쥔 것이다. 빈 문자열로 접으면 안 쥔 것이 된다
		}
		out[h.Resource] = holder
	}
	return out, nil
}

// notesOrNote 는 연결된 판단을 싣거나, **못 실은 사실을 이름으로 남긴다.**
//
// ★ 왜 오류를 안 올리나. 이 함수를 부르는 세 자리는 전부 **원장이 이미 무언가를 말한
// 뒤**다 — 선점 두 자리(재개 · 선점 커밋 직후)는 "이 세션이 이 항목을 쥐고 있다"를,
// 추천 한 자리(pickRecommend 끝)는 RecordPickEval 이 쓴 "이 세션에 X 를 추천했다"를.
// 어느 쪽이든 여기서 오류를 올리면 **원장과 응답이 갈라진다.**
//
// 선점 쪽은 값이 더 크다. 거기서 판단 조회 실패로
// 오류를 올리면 묶음 구성원 루프가 그것을 rejectionOf 로 받아 **커밋된 선점을
// Claimed=false·claim-failed 로 보고**하고, 단독 경로는 요청이 통째로 500 이 된다.
// 어느 쪽이든 세션은 자기가 쥔 항목을 안 쥔 줄 알게 되는데, 이 판에는 선점 만료도
// 세션 종료 반납도 없어서 그 항목은 사람이 손대기 전까지 아무도 못 집는다.
// 판단 전문 하나를 잃는 것과 큐 항목 하나를 영구히 잠그는 것은 값이 다르다.
//
// 침묵으로 접지도 않는다. 그냥 nil 을 두면 "이 항목에 걸린 판단이 없다"와
// "판단을 못 읽었다"가 같은 화면이 되고, 두 번째 경우 세션은 앞선 판단이 없다고 믿고
// 이미 기각된 길을 다시 간다 — 이 도구가 존재하는 이유가 정확히 그것을 막는 것이다.
func (s *Service) notesOrNote(ctx context.Context, project, itemID string, res *PickResult, d *derive) {
	notes, err := s.linkedJudgments(ctx, project, itemID)
	if err != nil {
		s.log.WarnContext(ctx, "연결된 판단 조회 실패 — 선점은 그대로 두고 사실만 남긴다",
			"project", clip(project, 64), "item", clip(itemID, 64), "error", err.Error())
		d.note("notes:"+clip(itemID, 64),
			"이 항목의 선점은 원장에 남았는데 연결된 판단을 못 읽었다 — "+
				"이 응답의 '연결된 판단 0건' 은 **없다는 뜻이 아니라 못 읽었다는 뜻이다**: "+
				clip(err.Error(), 300))
		return
	}
	res.Notes = notes
}

// linkedJudgments 는 항목 하나에 연결된 판단 전문이다.
//
// 앞 판은 저장 계층에 "링크 대상으로 찾기" 조회가 없어 **종류 9개를 훑어 링크로 걸렀다**.
// 항목 하나에 질의 9회였고, 묶음이 들어오면서 N×9 가 됐다.
// 접근자(store.JudgmentsForItem)를 만들어 항목당 1회로 줄인다.
func (s *Service) linkedJudgments(ctx context.Context, project, itemID string) ([]model.Judgment, error) {
	return s.st.JudgmentsForItem(ctx, project, itemID)
}

// ─────────────────────────────────────────────────────────────────────────────
// 항목 등록
// ─────────────────────────────────────────────────────────────────────────────

// AddItemInput 은 큐 항목 하나를 만드는 인자다.
//
// 사람이 주는 것은 title·body·paths·after 뿐이다. 상태·랜딩 sha·역인덱스는 서버가 채운다
// (Q 계층의 쓰기 권한 — 설계 §3).
type AddItemInput struct {
	Project   string
	SessionID string
	ID        string
	Title     string
	Body      string
	Paths     []string
	Labels    []string // 표시 전용. 어떤 배제 판정에도 안 쓴다
	After     []model.After
	// Parent 는 이 항목의 부모다(nil 이면 부모 없음). After 와 같은 낱말이다: Item 은 필수, Project 가 비면 이 항목의 프로젝트(다른
	// 프로젝트면 같은 워크스페이스 명부 안 이름). 원문 그대로 받는다(다듬지 않는다 - 공백 품은 id 는 꼴 거절). 판정 · 펴기는 쓰기
	// 트랜잭션 안 store.Tx.SetParent 하나다.
	Parent *model.ItemRef
	// Card 는 카드 칸이다(결정 · 규약 줄 - 전용 경로 /items/card). 있으면 Body 는 자유 본문이고 서버가 정본 본문을 짓는다(board.Compose).
	// nil 이면 칸 없는 등록이다(Body 를 손 꼴 판정 - card_convention.go).
	Card *board.CardFields
}

// AddItemResult 는 등록 결과다. 항목(쓴 뒤 다시 읽은 행 - Parent 가 실린다)에 더해, 요청한 부모가 다른 카드의 자식이라 그 뿌리 밑으로
// 폈으면 요청한 부모를 ParentFlattenedFrom 에 싣는다(응답 · 화면이 「폈다」를 말한다 - 안 말하면 고른 부모와 다른 카드에 붙은 것을
// 모른다).
type AddItemResult struct {
	model.Item
	ParentFlattenedFrom *model.ItemRef
	// Notification 은 세션 없는 새 카드가 같은 트랜잭션에 쓴 알림이다(세션이 만든 카드 · 받는 계정이 없으면 nil) - REST 응답(AddedItem)이 싣는다.
	Notification *store.NotifyRecord
	// Turn 은 AddedItem.Turn 과 같다(결정 칸 카드가 사람 차례로 들었으면 TurnEntered).
	Turn string
}

// judgeItemPathsCoordinate 는 경로 목록에 좌표계 관문(judge.JudgePathCoordinate)을
// 순서대로 태운다. 처음 위반한 경로의 순번과 사유를 "%d번째 경로: %s" 형태로 담아
// 낸다 — 위반이 없으면 nil.
//
// ★ 표기 규약: **사람이 읽는 "%d번째" 는 1-based 다.** range 인덱스를 그대로 실으면
// 목록의 세 번째 것이 "2번째"로 나오고, 사람은 그 말을 믿고 두 번째 것을 고치러 간다.
// 사유는 사람이 고칠 수 있어야 사유다(coordinateGuidance 와 같은 규율). 이 규약은
// service·store·cmd/fd 를 걸쳐 있어 한 패키지 시험으로 못 잡으므로 소스 전수 가드가
// 따로 있다 — indexnotation_test.go. 새로 %d번째 를 쓰면 그 가드가 걸린다.
//
// add(item.paths)·finish(followup.paths)·amend(고쳐 넣는 paths) **셋이** 이 헬퍼를
// 공유한다(amend 는 2026-09-16 에 합류했다). 셋 다 사람/에이전트가 대화형으로 등록하는
// 경로이고, 훅이 자동으로 보내는 발자국과 달리 스펙 §4.2 의
// "사람이 넣으면 거절" 기준에 정확히 해당한다. 오류를 RefusedError 로 감싸는 것과
// What·Guidance 는 호출부마다 다르므로 여기서는 안 한다 — 순수하게 판정만 나른다.
func judgeItemPathsCoordinate(paths []string) error {
	for i, p := range paths {
		if v := judge.JudgePathCoordinate(p); !v.OK {
			return fmt.Errorf("%d번째 경로: %s", i+1, v.Reason)
		}
	}
	return nil
}

// AddItem 은 큐 항목을 만든다.
func (s *Service) AddItem(ctx context.Context, in AddItemInput) (AddItemResult, error) {
	if err := s.actOnSession(ctx, in.SessionID, "add"); err != nil {
		return AddItemResult{}, err
	}
	a, err := s.addItem(ctx, in, nil)
	return AddItemResult{Item: a.Item, ParentFlattenedFrom: a.ParentFlattenedFrom, Notification: a.Notification, Turn: a.Turn}, err
}

// AddedItem 은 등록 응답(201)의 꼴이다 - REST 등록(POST /api/v1/items)과 서버 보드의 새 카드(/ui/add)가 이 정의 하나로 낸다. 항목은 쓴 뒤
// 다시 읽은 행(Parent 실림)이고, 요청한 부모를 그 뿌리 밑으로 폈으면 요청한 부모를 parent_flattened_from 에 싣는다(펴지 않았으면 칸째
// 빠진다 - 부모 없는 등록의 응답 바이트가 이 칸 전과 같다).
type AddedItem struct {
	Item                model.Item     `json:"item"`
	ParentFlattenedFrom *model.ItemRef `json:"parent_flattened_from,omitempty"`
	// Notification 은 세션 없는 새 카드(사람이 보드에서 맡긴 일 · 일반 새 카드)가 같은 트랜잭션에 쓴 알림이다(없으면 null).
	Notification *store.NotifyRecord `json:"notification"`
	// Turn 은 결정 칸이 있는 새 카드가 사람 차례(status:human)로 들었으면 "entered"(TurnEntered) 다 - 꼬리표를 함께 줬어도 같다. 아니면 칸째
	// 빠진다(결정 칸 없는 등록의 응답 바이트가 이 칸 전과 같다).
	Turn string `json:"turn,omitempty"`
}

// AddAsk 는 업무 트랜잭션 멱등 등록이다 - 서버 보드에서 맡기는 새 카드(/ui/add)와 REST 등록(POST /api/v1/items)이 이 길이다. 판정 ·
// 쓰기는 AddItem 과 같은 addItem 이고, 더하는 것은 업무 트랜잭션 멱등(카드 부모와 같은 TxIdem)이다: 첫 응답(201)을 등록 · 알림과
// **같은 트랜잭션**에 남기고, 같은 키의 재시도는 지금 주체 관문(requireWriterAs)을 지난 뒤 그 바이트를 받는다. 보드의 새 카드는 id 를
// 서버가 요청마다 지어 PK 가 두 번째 등록을 못 막고, REST 등록은 커밋 뒤의 미들웨어 기록으로는 재기동 틈의 재시도가 첫 201 대신 중복
// 거절을 받거나(그사이 옮겼으면) 옛 좌표에 카드 · 알림을 다시 세운다. 응답의 항목은 같은 트랜잭션에서 다시 읽은 행이다 - 커밋 뒤에 읽으면
// 그 바이트를 기록에 못 싣는다.
func (s *Service) AddAsk(ctx context.Context, in AddItemInput, idem TxIdem) (TxOutcome[AddedItem], error) {
	if err := s.actOnSession(ctx, in.SessionID, "add"); err != nil {
		return TxOutcome[AddedItem]{}, err
	}
	return retakeTxIdem(func(attempt int) (TxOutcome[AddedItem], error) {
		var out TxOutcome[AddedItem]
		if _, err := s.addItem(ctx, in, &addIdem{idem: idem, attempt: attempt, out: &out}); err != nil {
			return TxOutcome[AddedItem]{}, err
		}
		return out, nil
	})
}

// addIdem 은 addItem 의 업무 트랜잭션 멱등 몫이다(AddAsk). nil 이면 멱등 없는 한 번 쓰기다(MCP 백엔드 · 서버 안 호출 · 시험의 AddItem).
type addIdem struct {
	idem    TxIdem
	attempt int
	out     *TxOutcome[AddedItem]
}

// addNotifyKind 는 세션 없는 새 카드의 알림 종류다: 사람에게 맡긴 일(status:human-ask, 옛 철자 포함)이면 ask, 아니면 add.
func addNotifyKind(labels []string) string {
	for _, l := range labels {
		if judge.CanonStatus(l) == judge.StatusHumanAsk {
			return judge.NotifyAsk
		}
	}
	return judge.NotifyAdd
}

// parentOfAdd 는 add 의 부모 요청을 전체 좌표로 편다(꼴 거절은 쓰기 앞 - 400). nil 이면 부모 없음이다.
func parentOfAdd(in AddItemInput) (*model.ItemRef, error) {
	return parentRefOf("add", "부모(parent)", in.Project, in.Parent,
		"부모를 안 걸려면 parent 를 빼라 - 걸려면 부모 카드의 id 를 item 에, 다른 프로젝트면 그 이름을 project 에 줘라.")
}

// addItem 은 AddItem 의 본체다(세션 인가 actOnSession 은 공개 메서드의 첫 문장이 한다 - authz_test 의 감사).
func (s *Service) addItem(ctx context.Context, in AddItemInput, ai *addIdem) (AddedItem, error) {
	if err := ValidateItemID(in.ID); err != nil {
		return AddedItem{}, &RefusedError{What: "add", Reason: err.Error(),
			Guidance: "항목 id 는 브랜치 이름과 워크트리 디렉토리 이름으로 그대로 쓰인다."}
	}
	// ★ 세션의 있음은 처음 볼 때 한 번 재서 쓰기 Tx 까지 넘긴다(SetLabels 와 같은 자리 · 같은 이유 - 관문 뒤에 재면 그 사이에 지워진
	//   세션을 「처음부터 미등록」으로 오인한다).
	pr, err := s.probeWriter(ctx, in.SessionID)
	if err != nil {
		return AddedItem{}, err
	}
	// ★ 워크스페이스 관문 — 대상 프로젝트가 이 세션이 쓸 수 있는 곳인가(service/workspace.go).
	//   명부 밖 이름은 여기서 끊긴다: 통과시키면 오타 하나가 프로젝트를 하나 만든다. 그 뒤의 쓰기 · 부모의 기본 프로젝트는 관문이 판정한
	//   값으로만 한다.
	project, err := s.GateTargetProject(ctx, in.SessionID, in.Project)
	if err != nil {
		return AddedItem{}, err
	}
	in.Project = project
	parent, err := parentOfAdd(in)
	if err != nil {
		return AddedItem{}, err
	}
	if s.afterGate != nil {
		s.afterGate()
	}
	if strings.TrimSpace(in.Title) == "" {
		return AddedItem{}, &RefusedError{What: "add", Reason: "제목이 비었다"}
	}
	// 카드 규약 판정은 여기서 계산하고 반환은 Tx 안 재인가 · 멱등 재생 뒤다(card_convention.go). 빈 본문은 지은 본문으로 잰다(body 또는 decision).
	card := judgeCardWrite("add", []cardPart{{Body: in.Body, Fields: in.Card, AddLabels: in.Labels,
		ToolOrigin: slices.Contains(in.Labels, board.SrcAskTool)}})
	if card.Err == nil {
		in.Body = card.Bodies[0]
	}
	if card.Err == nil && strings.TrimSpace(in.Body) == "" {
		return AddedItem{}, &RefusedError{What: "add",
			Reason: "본문이 비었다",
			Guidance: "무엇을 해야 하는지가 없으면 다음 세션이 이 항목을 집을 수 없다 — " +
				"제목은 좌표이고 본문이 내용이다."}
	}
	for i, a := range in.After {
		if err := store.ValidateAfter(a); err != nil {
			return AddedItem{}, &RefusedError{What: "add",
				Reason: fmt.Sprintf("%d번째 선행 조건: %v", i+1, err),
				Guidance: "미랜딩 선행은 항목 id 로, 랜딩된 것은 sha 로 가리켜라 — " +
					"브랜치 이름을 담을 자리가 없다(랜딩이 끝나면 브랜치가 지워져 그 순간 해석 불가가 된다)."}
		}
	}

	// ★ item.paths 는 가장 큰 경로 컬럼인데 여기 오기 전까지 검증이 하나도 없었다.
	// 세션 worktree 와 달리 클라이언트 OS 라는 관문조차 없어서 사람이 무엇을 붙여넣든
	// 들어온다. 통과시키면 그 항목의 겹침 축이 **조용히** 죽는다 — 오류가 아니라
	// '겹침 없음'이라 정상 응답과 구분되지 않는다.
	//
	// ★ finish 의 followup 경로(finish.go)와 amend(service/amend.go)도
	// judgeItemPathsCoordinate 를 그대로 쓴다. 둘 다 이 함수를 안 거치고 store 를 직접
	// 무므로(finish 는 tx 안 t.AddItem, amend 는 t.AmendItem), 거기서 따로 부르지 않으면
	// 같은 사람이 같은 세션에서 add 는 거절당하고 그쪽은 조용히 통과하는 반쪽 관문이
	// 된다 — 반쪽 발화는 균일한 부재보다 나쁘다.
	//
	// ★ item.paths 로 가는 문은 **넷**이다. 이 주석은 오래 둘만 세다가 셋이 됐고,
	// 2026-09-16 에 amend 가 그 컬럼을 **만들어진 뒤에 덮는 첫 문**으로 합류했다(앞 셋은
	// 전부 만들 때 쓴다). 네 번째로 세는 레거시 이관(legacy/apply.go 의 tx.AddItem)은
	// 관문이 여기가 아니라 계획 쪽에 있다(legacy/plan.go, code="bad_path_coordinate").
	// 규율도 다르다 — add·finish·amend 는 **거절**하고 이관은 **그 경로만 버리고 남긴다.**
	// 갈린 이유는 고칠 사람이 그 자리에 있느냐다(legacy/plan.go 의 그 주석을 보라).
	if err := judgeItemPathsCoordinate(in.Paths); err != nil {
		return AddedItem{}, &RefusedError{What: "add",
			Reason: err.Error(),
			Guidance: "경로는 저장소 상대(internal/api/x.go) 또는 POSIX 절대경로여야 한다 — " +
				"좌표계가 다르면 이 항목의 겹침 축이 조용히 죽는다."}
	}

	it := model.Item{
		Project: in.Project, ID: in.ID, Title: in.Title, Body: in.Body,
		Paths: in.Paths, Labels: in.Labels, State: model.ItemOpen, After: in.After,
		CreatedSession: in.SessionID,
	}
	var flattened, written *model.ItemRef
	var notified *store.NotifyRecord
	var turn string
	err = s.st.Tx(ctx, func(t *store.Tx) error {
		// ★ 주체 · 세션 재판정과 꼬리표 · 담당자 · 띄운 세션은 SetLabels 와 같은 길이다(labelwrite.go). 예약 이벤트보다 먼저다 -
		//   거절이면 행 · 이벤트 변화가 0 이다.
		w, werr := s.requireWriterAs(ctx, t, pr, "add")
		if werr != nil {
			return werr
		}
		// 같은 키의 기록이면 재생(첫 응답 바이트) · 다른 요청이면 409 - 지금 주체 관문 뒤, 예약 이벤트 앞이다(재생은 원장 변화 0).
		if ai != nil {
			if done, err := replayTxIdem(t, ai.idem, txIdemConflict(), ai.out); done || err != nil {
				return err
			}
		}
		// 카드 규약 거절은 재인가 · 재생 뒤, 예약 이벤트 앞이다 - 쓰기 · 이벤트 0.
		if card.Err != nil {
			return card.Err
		}
		// 결정 칸 카드는 꼬리표 계획 앞에서 사람 차례로 들인다(admitDecisionTurn) - 담당자 기본값 · 진입 기록이 이 Tx 에서 함께 선다.
		admitDecisionTurn(&it)
		if err := labelItem(t, w, &it); err != nil {
			return err
		}
		turn = decisionTurnOf(it)
		// ★ 부모 판정도 예약 이벤트 **앞**이다 - item.add 예약(LogEvent)은 되감겨도 남으므로, 부모 거절 뒤에 예약하면 「거절한 add」가
		//   원장에 등록 기록을 남긴다. 받으면 INSERT 뒤 SetParent 가 같은 Tx 에서 같은 판정을 다시 지나 쓴다.
		//   부모 없는 등록은 이 길을 안 탄다(옛 동작 그대로).
		//   ★ 세션은 원장에서 찾은 것(w.session)이 아니라 **요청이 댄 것**(in.SessionID)이다. 전환 단계 주체는 원장에 없는 세션 id 로도
		//   쓰고(requireWriter 가 w.session 을 비운다) 그 빈 값을 넘기면 「명시했지만 없음」이 「생략」이 되어 쓰는 쪽 관문(세션 소유 · 범위)을
		//   건너뛴다. 댄 id 를 넘기면 관문이 원장에서 다시 찾아 없으면 404(NFSession)다 - 이동과 같은 규칙. 생략(빈 id)은 세션 없는 쓰기다.
		//   부모 없는 등록은 이 값을 안 쓴다(옛 동작 그대로).
		pw := store.ParentWrite{Child: model.ItemRef{Project: in.Project, Item: in.ID}, Parent: parent, Via: "add",
			Actor: store.Actor{Principal: principalOf(ctx)}, SessionID: in.SessionID, SessionPermit: sessionPermit("add"), At: s.now()}
		var plan judge.ParentPlan
		if parent != nil {
			var perr error
			if plan, perr = t.PlanNewChildParent(pw, it.After); perr != nil {
				return perr
			}
		}
		payload := map[string]any{"item": it.ID, "paths": len(it.Paths), "after": len(it.After)}
		if it.Assignee != "" {
			payload["assignee_default"] = it.Assignee
		}
		if it.DispatchedBy != "" {
			payload["dispatched_by"] = it.DispatchedBy
		}
		if plan.Target != nil {
			payload["parent"] = plan.Target
		}
		t.LogEvent("item.add", in.Project, in.SessionID, payload)
		if err := t.AddItem(it); err != nil {
			return err
		}
		if parent != nil {
			res, err := t.SetParent(pw)
			if err != nil {
				return err
			}
			flattened, written = res.FlattenedFrom, res.After
		}
		// 세션 없는 새 카드는 사람 동작이다(보드 · CLI) - 그 카드를 받을 계정에 같은 Tx 로 알린다. 세션이 만든 카드(MCP add)는 알리지 않는다.
		if in.SessionID == "" {
			var nerr error
			if notified, nerr = t.Notify(store.NotifyWrite{Project: in.Project, ItemID: in.ID, Kind: addNotifyKind(it.Labels),
				Actor: w.p.AccountID, At: s.now()}); nerr != nil {
				return nerr
			}
		}
		if ai == nil {
			return nil
		}
		saved, err := t.GetItem(in.Project, in.ID)
		if err != nil {
			return err
		}
		saved.Parent = written
		// 같은 키의 기록을 만나 되감는 시도면 sealTxIdem 이 이 시도의 등록 예약도 버린다 - 다시 판정한 쪽이 승자 기록을 재생한다.
		return sealTxIdem(s, t, ai.idem, ai.attempt, http.StatusCreated,
			AddedItem{Item: saved, ParentFlattenedFrom: flattened, Notification: notified, Turn: turn}, ai.out)
	})
	if err != nil {
		// 같은 키의 기록을 만나 되감긴 시도(store.ErrIdemKeyTaken)는 실패가 아니다 - AddAsk 가 다시 판정해 승자 기록을 재생한다.
		if refusedBeforeWrite(err) || errors.Is(err, store.ErrIdemKeyTaken) {
			return AddedItem{}, err
		}
		s.logFail(ctx, "item.add", in.Project, in.SessionID, err, failAbout{Item: in.ID})
		s.log.ErrorContext(ctx, "항목 등록 실패",
			"project", clip(in.Project, 64), "item", clip(in.ID, 64), "error", err.Error())
		return AddedItem{}, err
	}
	if ai != nil {
		// 응답은 같은 트랜잭션에서 다시 읽어 봉인한 바이트다(AddAsk). 재생이면 이 요청은 아무것도 안 썼다.
		if !ai.out.Replayed {
			s.log.InfoContext(ctx, "항목 등록", "project", in.Project, "session_id", in.SessionID, "item", it.ID, "count", len(it.After))
		}
		return ai.out.Result, nil
	}
	if s.afterAddCommit != nil {
		s.afterAddCommit()
	}
	// ★ **못 읽어도 등록 확인을 낸다**(DESIGN §5「쓰기 뒤 조회가 실패하면」). 항목은 위
	// 트랜잭션에서 이미 큐에 들어갔다 — 여기서 오류를 올리면 세션은 "못 만들었다"고 믿는데
	// 큐에는 있고, 재시도하면 store 가 중복으로 거절한다. 만들지도 다시 만들지도 못하는
	// 상태가 된다.
	//
	// ★ 채널이 A(로그만)인 이유: 이 함수의 반환은 등록 응답 꼴(AddedItem)이라 못 읽음을 나를 필드도
	// derive 도 없다 — 고른 것이 아니라 타입이 강제한다. 다행히 잃는 것이 거의 없다:
	// 화면(RenderAdd)이 쓰는 값은 전부 입력으로 아는 것이고(id·프로젝트·상태·제목·경로·선행),
	// 못 읽은 것은 서버가 채운 CreatedAt 뿐이다. 그 축이 화면에 필요해지는 날 이 반환을
	// 결과 타입으로 바꾸고 C 로 옮겨라.
	saved, err := s.st.GetItem(ctx, in.Project, in.ID)
	if err != nil {
		s.log.WarnContext(ctx, "항목 등록 뒤 되읽기 실패 — 등록은 커밋됐다",
			"project", clip(in.Project, 64), "item", clip(in.ID, 64), "error", err.Error())
		saved = it
	}
	// ★ 부모는 되읽기가 아니라 SetParent 가 같은 쓰기 Tx 에서 다시 읽은 행의 것(written)이다 - parent_flattened_from 과 같은 시점이다.
	//   커밋 뒤 되읽기의 Parent 로 덮으면 그 사이 남이 부모를 바꾼 값과 이 Tx 의 펴짐이 한 201 에 섞이고, 그 바이트가 멱등 응답으로
	//   남는다. 다른 칸은 되읽기 그대로다.
	saved.Parent = written
	s.log.InfoContext(ctx, "항목 등록",
		"project", in.Project, "session_id", in.SessionID, "item", it.ID, "count", len(it.After))
	return AddedItem{Item: saved, ParentFlattenedFrom: flattened, Notification: notified, Turn: turn}, nil
}

// handedOffBeforeHeld 는 남이 쥔(새 선점이 아닌) 열린 물은 차례 카드의 pick 에서, 그 차례가 넘겨졌고(judge.HandedBoard · HandedPick) 부른 대화가
// 받을 대화가 아니면 claim_held 대신 409 handed_off 를 낸다 - 넘겨받은 대화가 먼저 집은 뒤의 옛 대화도 넘긴 직후와 같은 코드 · 처방(「한 일은
// 판단으로 남겨라」)을 받는다. 관문과 같은 순서로 이 잠금 안에서 주체 · 세션을 다시 잰 뒤 관문(askerGate)을 잰다. 넘겨지지 않은 차례는 관문을
// 안 탄다 - 그 pick 은 지금처럼 ClaimItem 이 claim_held 로 거절한다(점유 거절이 asker_only 보다 앞이다).
func (s *Service) handedOffBeforeHeld(ctx context.Context, t *store.Tx, project string, fresh model.Item, in PickInput) error {
	if fresh.State.Closed() || !judge.AskedTurnOpen(fresh.Labels) {
		return nil
	}
	open, err := t.AskedTurn(project, fresh.ID)
	if err != nil {
		return err
	}
	if open.Handed == "" {
		return nil
	}
	if _, err := s.requireWriterAs(ctx, t, writeProbe{sessionID: in.SessionID}, "pick"); err != nil {
		return err
	}
	if _, _, err := s.askerGate(ctx, t, judge.GatePick, project, fresh.ID, in.SessionID, in.SessionCC, judge.GateWant{}); err != nil {
		return err
	}
	return nil
}

// claimFootprintPaths 는 항목이 선언한 경로 paths 를 카드 워크트리 worktree 기준으로 가른다: inside 는 그 카드의 선언 발자국(origin=claimed)으로
// 남길 경로, outside 는 워크트리 밖이라 남기지 않는 경로다. 선점(claimUnderLock)이 발자국을 남길 때와 회수 · 넘겨받기(reclaimTx)가 남은
// 선점의 발자국을 고를 때가 이 한 함수를 쓴다 - 둘이 다르게 가르면 남은 선점의 발자국을 지운다. 순수 함수다.
func claimFootprintPaths(worktree string, paths []string) (inside, outside []string) {
	inside = make([]string, 0, len(paths))
	for _, p := range paths {
		rel, within := RelPathWithin(worktree, p)
		if rel == "" {
			continue
		}
		if !within {
			outside = append(outside, p)
			continue
		}
		// ★ 절대경로만 rel 로 갈아 끼운다. 상대경로는 **원본 그대로** 둔다.
		//
		// 이것이 Beat 와 이 문의 진짜 차이다. RelPathWithin 은 filepath.Clean 을
		// 거치므로 "pipeline/" 의 후행 슬래시가 사라지는데, item.Paths 에서 그
		// 슬래시는 **디렉토리 표기**이고 겹침 축이 그것을 읽는다
		// (judge.PathsOverlap — TestPickReportsOverlapWithoutFilteringIt 이
		// pair[0]=="pipeline/" 를 못박고 있다). Beat 가 받는 것은 훅이 준 파일
		// 절대경로라 정규화가 무해하지만, 여기 오는 것은 **사람이 선언한 경로**다.
		//
		// 포함 판정은 그대로 쓴다 — 상대경로는 RelPathWithin 계약상 언제나 within
		// 이므로(상대화할 것이 없으면 "안"이다) 이 분기가 판정을 우회하지 않는다.
		if !filepath.IsAbs(p) {
			rel = p
		}
		inside = append(inside, rel)
	}
	return inside, outside
}
