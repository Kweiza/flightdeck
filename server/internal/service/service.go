// Package service 는 store·judge·gitreader 를 조합하는 **유일한** 계층이다.
//
// REST·MCP·웹·CLI 가 전부 이 계층만 부른다(설계 원칙 ③: "REST 가 정본, MCP 는 얇은 껍데기.
// 둘 다 같은 순수 함수를 부른다"). 표면마다 조합을 다시 쓰면 같은 판정이 두 벌이 되고,
// 두 벌은 반드시 표류한다 — 그때 어느 쪽이 참인지 말해 주는 자리가 없다.
//
// 이 패키지가 지키는 것 넷:
//
//  1. **파생값을 인자로 받지 않는다.** branch·head·sha·랜딩 이력·변경 경로는 gitreader 가 읽는다.
//     호출자가 줄 수 있는 인자로 두면 틀린 값이 들어온다 — 그것이 이 제품의 1번 원칙이다.
//  2. **판정은 순수 함수에 두고 사유를 돌려준다.** 본문에 흩어지면 시험이 사본을 단정하게 되고,
//     불리언만 돌려주면 "조건 A 때문"과 "이 축을 안 본다"가 구분되지 않는다.
//  3. **git 조회 실패가 조정 기능을 죽이지 않는다.** 파생 실패는 그 필드를 비우고 사유를 담되
//     전체 응답은 낸다. 다만 **침묵하지 않는다** — Freshness 와 Failures 로 표면에 낸다.
//  4. **"죽었다"를 만들지 않는다.** 신호 넷의 시각을 그대로 담고 나이 계산은 표시 계층 몫이다.
package service

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

const (
	// APIVersion 은 /healthz 가 알리는 서버 계약 버전이다.
	// 플러그인은 자동 갱신되므로 스큐는 운영자가 아무것도 안 해도 발생한다(설계 §7).
	APIVersion = "1"

	// DefaultLiveWindow 는 Board 가 "이 안에 신호가 있었나"로 자르는 기본 구간이다.
	//
	// ★ **실측된 값이다**(fd-live-window-baseline, 2026-08-04. 세션 72개·신호 1263건·관측 33시간.
	// 방법과 재현 절차는 설계 §10). 재는 대상은 "W 만큼 조용한 뒤 다시 신호가 오나"이고,
	// 후보 W 마다 **W 전에 시작된 침묵만** 분모에 넣어 검열을 보정했다 — 안 그러면
	// 방금 조용해졌을 뿐인 세션이 "안 돌아왔다"로 세어져 짧은 창이 과대평가된다.
	//
	//	W       1h     1.5h    2h     3h     4h     12h
	//	복귀율  24.7%  14.0%  11.3%  11.3%   6.4%   2.9%
	//
	// 2시간을 남긴 근거는 **2~3시간 구간의 복귀가 0건**이라는 것이다(두 열의 분자·분모가
	// 같다: 6/53). 2시간은 첫 평탄부의 앞턱이다. 1시간으로 줄이면 복귀율이 24.7% 로
	// 두 배가 되고 — 가려진 넷 중 하나가 돌아온다 — 화면은 p90 16→12 밖에 안 준다.
	//
	// ★ **이 값을 고른 원래 근거는 반증됐다.** "8시간일 때 19건이 떠서 못 썼으니 줄인다"가
	// 그 근거였는데, 2시간으로도 보드는 p90 16건 · 최대 23건이다(10분 간격 표본, 전 구간).
	// 창은 화면 크기의 지렛대가 아니다 — 이 머신이 실제로 20건 안팎을 동시에 돌린다.
	// 화면 크기는 예산 접기와 정렬로 다뤄야 하고, 창을 더 줄여 얻으려 하면 위 표의
	// 복귀율만 지불하게 된다.
	//
	// ★ **생존 판정이 아니다.** 창 밖으로 잘린 건수는 BoardView.OutOfWindow 로 나가고
	// 화면이 그것을 반드시 말한다(설계 §4: "죽었다"고 쓰지 않는다). 위 복귀율이 그 이유를
	// 수치로 준다 — 2시간 침묵 뒤에도 9건 중 1건은 돌아온다.
	//
	// ★ **넓히기 전에 파생 실패를 함께 재라.** 이 값은 화면 크기만 늘리는 게 아니다. 창 안의
	// 카드마다 UncommittedPaths·UncommittedDelta 가 돌고, 워크트리가 지워진 카드는 그 둘이
	// **함께** 죽어 축을 둘 낸다(board.go 의 두 d.fail). 그런 카드가 쌓이는 이유는 워크트리를
	// 지우고 세션 카드를 안 닫는 것이고, state 가 done 이 아니면 영영 파생 대상에 남는다.
	// 실측(2026-08-12 12:32 UTC · kweiza-cc-plugins · ListLive 질의 재현 + os.path.isdir):
	//
	//	창             2h(지금)  12h   24h   72h   168h   무한
	//	파생 대상            7    20    22    71    130    143
	//	worktree 없음        1     6     7    31     66     69
	//	실패 줄              2    12    14    62    132    138
	//	접은 뒤              1     6     7    31     66     69
	//
	// 2시간이 이것을 견디는 이유는 **자기제한**이다 — 지워진 워크트리도 2시간이면 창 밖으로
	// 늙어 나간다. 24시간부터는 접은 뒤에도 mcpsrv 의 줄 상한(3·6)을 넘어 대부분이 `… N줄 더`
	// 뒤로 숨는다. **접기(foldTwinFailures)가 산 이유가 그 규모에서 무너진다.**
	//
	// 2026-08-12 에 갈래 둘을 검토하고 **둘 다 기각**했다(둘째는 2026-09-17 에 뒤집혔다 —
	// 아래) — 근거를 다시 만들 필요는 없되, 창을 넓히면 그 계산이 바뀌므로 **넓히는 사람이
	// 둘을 다시 재야 한다**:
	//   · 죽은 경로를 파생에서 걸러내기 — 지금 창에서 얻는 것이 1줄과 5ms 뿐이다. 실패하는
	//     git 호출은 2.28ms 로 성공하는 호출 2.65ms 보다 **싸다**(status 가 파일을 stat 하지
	//     않는다). 197c8c9 가 같은 갈래를 "'못 읽었다'가 뜨는 것 자체는 옳다"로 이미 기각했다.
	//   · ~~워크트리가 사라진 카드를 자동으로 닫기~~ — **2026-09-17 에 뒤집었다**(사용자 판정).
	//     기각 근거는 "되살리는 경로가 Tx.OpenSession 하나뿐이고 Tx.Beat 는 state 를 안
	//     건드린다. 오판당한 세션은 신호를 계속 보내면서도 다음 SessionStart 까지 보드에서
	//     사라진다. claim 자동만료를 실측 2회로 기각한 것과 같은 부류다"였다. 그 둘을 다시 쟀다:
	//     ① **"다음 SessionStart 까지"는 훅 카드에 대해서는 사실이 아니었고, MCP 카드에 대해서는
	//     사실이다.** UserPromptSubmit·PostToolUse 훅은 그때(ea0e9c1)도 지금도 매번
	//     `POST /api/v1/sessions`(= Service.OpenSession)를 신호보다 먼저 지난다(cmd/fd 의
	//     beatFromHook) — 훅 카드는 다음 프롬프트나 편집에서 되살아난다. 그런데 MCP 카드는
	//     ensureSession 이 프로세스당 한 번만 열고 도구마다 찍는 mcp 신호(Tx.Beat)는 state 를 안
	//     건드려서 **신호를 보내면서도 안 되살아난다** — 옛 문장이 정확히 그 카드를 말한다. 그래서
	//     mcp 신호가 있는 카드는 닫기 대상에서 뺐다(judge.MayCloseGoneCard).
	//     ② **같은 부류가 아니다.** claim 자동만료와 두 오판은 세션의 **행동**(나이·무응답)에서
	//     죽음을 추론했고, 이 경로의 근거는 서버가 git 에서 직접 관측하는 **좌표의 부재**다 —
	//     나이·pid·무응답을 한 글자도 안 본다(그 관측에서 "닫는다"로 넘어가는 걸음은 판정이다).
	//     조건과 한도(목록을 못 읽으면 안 닫는다 · 관례 자리만 · active·선점 0·mcp 카드 아님·요청자
	//     아님 · 카드당 한 번)는 service/gone_worktree.go 와 judge/gone_worktree.go, 근거는 설계 §4
	//     「세션은 어떻게 닫히나」가 적는다.
	//     그래서 위 표의 "worktree 없음" 행은 이제 창 크기와 함께 자라지 않는다 — **관례 자리
	//     (.flightdeck/worktrees · .claude/worktrees)의 카드만** 그렇다. 저장소 밖 형제 자리
	//     (`../wt-x`)나 선점·blocked 를 든 유령·MCP 카드 유령은 여전히 이 계산에 남으므로 창을 넓히는 사람은
	//     여전히 재야 한다.
	//
	// ★ 위 표는 **한 시점 관측이고 원장으로 회고가 안 된다.** 파생 실패를 적는 event.kind 가
	// 없고 counter 표는 발번용이며(스키마 주석), 워크트리 실재는 지금만 잴 수 있다(지운 시각이
	// 어디에도 없다). 다만 **실패 축의 수는 서버 로그가 매 조회마다 나른다** — board.go 의
	// "보드 조회" 줄이 skipped=N 으로 찍고, 보존은 도커 json-file(10MB×5)이 자른다. 시계열이
	// 필요하면 그 로그를 긁어라(2026-08-12 실측: 09~13시 UTC 804 조회에서 0·2·4 를 오갔다).
	// 원장에는 적지 않기로 판정했다(fd-ledger-records-nothing-about-derive-failures) —
	// 빈도가 beat 급인 데다 event·counter 는 판단 백업의 FK 폐포 밖이라(ledger.Losses)
	// 원장에 적어도 재해 복원을 넘는 이력은 안 생긴다.
	DefaultLiveWindow = 2 * time.Hour

	// AckWindow 는 처방 확인율의 **최근 벌**을 자르는 폭이다.
	//
	// ★ DefaultLiveWindow 를 재사용하지 않는다. 배선은 이미 있어 그쪽이 싸 보이지만
	// 2시간은 처방 표본이 죽는다 — 실측(2026-08-07 UTC)에서 2시간 창의 kweiza-cc-plugins 는
	// 1 · 0 · 0 이었다(도달 가능이 0이라 확인율이 **아예 안 나온다**). 24시간으로 넓히면
	// kweiza-cc-plugins 가 7 · 2 · 2, platform 이 13 · 4 · 4 로 읽힌다.
	// (어떤 프로젝트는 어느 폭으로도 안 산다 — 전 역사 표본이 카드 1장뿐이라 2시간에서도
	// 24시간에서도 0 · 0 · 0 이다. 창 선택의 근거가 아니라 표본 없는 프로젝트의 모습이다.)
	//
	// ★ 두 창은 재는 것이 다르다. DefaultLiveWindow 는 **세션이 살아 있나**를 보는
	// 표시 구간이고, 이쪽은 **규율이 어느 구간에서 지켜졌나**를 보는 계측 구간이다.
	// 하나로 묶으면 화면 창을 줄이는 순간 지표가 조용히 노이즈가 된다.
	//
	// 배포 시각 기준이 뜻은 가장 맞고, **그 축은 이제 원장에 있다** —
	// `Store.LastDeployAt`(`server.deploy` 이벤트. `fd serve` 가 기동할 때 자기 실행 파일을
	// 관측해 남긴다). 그런데 아직 `since` 로 안 쓴다. 이유는 표본이다: 배포 직후에는 창이
	// 0에 가까워 세 수가 전부 0이 되고(2시간 창에서 이미 본 모양이다), 배포가 오래됐으면
	// 창이 전 역사에 수렴해 절단이 뜻을 잃는다. 24시간과 어떻게 합칠지(둘 중 짧은 쪽?
	// 배포 뒤 경과가 일정 시간을 넘을 때만?)는 그 값으로 며칠 재 본 뒤 정한다 — 지금
	// 정하면 또 근거 없는 상수가 하나 는다.
	AckWindow = 24 * time.Hour
)

// GitReader 는 이 계층이 git 에서 읽는 사실의 전부다.
//
// *gitreader.Reader 가 이것을 만족한다. 인터페이스로 둔 이유는 시험이
// **실패하는 리더**를 주입해 "파생이 죽어도 조정은 산다"를 단정할 수 있게 하기 위해서다
// (실물 저장소 시험이 정본이고, 이 주입은 실물로 만들기 어려운 실패만 덮는다).
//
// ★ 구현은 **동시에 불려도 안전해야 한다.** 카드 파생은 서로 다른 워크트리 · 커밋 쌍을 함께
// 읽는다(derive_cache.go). *gitreader.Reader 는 호출마다 git 프로세스를 따로 띄워 이것을 만족한다.
type GitReader interface {
	Refs(ctx context.Context) ([]model.RefState, error)
	Ref(ctx context.Context, ref string) (model.RefState, error)
	Worktrees(ctx context.Context) ([]gitreader.Worktree, error)
	ChangedPaths(ctx context.Context, base, head string) ([]string, map[string]model.LineDelta, error)
	MergeBase(ctx context.Context, a, b string) (string, error)
	UncommittedPaths(ctx context.Context, worktree string) ([]string, error)
	// UncommittedDelta 는 UncommittedPaths **옆에** 선다 — 위쪽이 미추적 파일과 이름 변경
	// 원본 경로를 나르고, 이쪽이 추적 파일의 증감을 나른다. 둘 다 필요하고, 갈라져 있어야
	// 이쪽이 실패해도 경로 축이 산다.
	UncommittedDelta(ctx context.Context, worktree string) (map[string]model.LineDelta, error)
	AheadBehind(ctx context.Context, ref, base string) (ahead, behind int, err error)
	Ancestry(ctx context.Context, sha, tip string) (judge.AncestryResult, error)
	// FileAt 은 **커밋된** 파일을 읽는다(작업 트리가 아니다 — gitreader/file.go 의 머리말).
	// 워크스페이스 명부가 이 문으로만 들어온다: 설계 §8 의 "대상 ref 의 파일에서 읽는다".
	// 경로가 그 ref 에 없으면 gitreader.ErrFileNotInRef 로 감싼 오류를 낸다 —
	// 그 부재는 정상 상태(단일 레포 프로젝트 전건)라 호출부가 조용히 지나간다.
	FileAt(ctx context.Context, ref, path string) ([]byte, error)
	// BranchTip 은 브랜치 refs/heads/<branch> 가 가리키는 커밋의 전체 OID 다 - 정확히 그 ref 만 읽는다(같은 이름의 태그 · 다른 ref 로
	// 안 풀린다). 출력이 짧게 묶인 읽기라 커밋 제목까지 읽는 Ref 와 따로 선다.
	BranchTip(ctx context.Context, branch string) (string, error)
	// TreeFacts 는 커밋 하나(전체 OID)의 최상위 항목과 물은 경로마다 그 자리에 항목이 있는가다(model.TreeFacts - 키 없음은 미확인).
	// 서브 프로젝트 정의의 ack 기준(최상위 이름)과 낡음 판정이 이 하나로 읽는다. 실패는 *model.TreeError(사유 코드)다.
	TreeFacts(ctx context.Context, commit string, paths []string) (model.TreeFacts, error)
	// RenamedPaths 는 두 커밋(전체 OID) 사이의 옮김 쌍과 지움이다(옮김 제안의 재료). 관측 리더는 model.ErrNotObserved 를 낸다.
	RenamedPaths(ctx context.Context, from, to string) (model.Renames, error)
	// Bounded* 는 서브 프로젝트 낡음(새 길)이 쓰는 워크트리 목록 · 조상 판정 · 갈래 지점이다. 옛 Worktrees · Ancestry · MergeBase 와
	// 같은 답을 내되 신뢰 경계(gitdir · 개체 저장소가 저장소 경로 안, 원격 가져오기 끔)를 먼저 지나고 출력을 바이트로 묶는다(넘치면
	// 자르지 않고 too_large). 실패는 *model.TreeError 다. BoundedAncestry 는 Yes · No · Orphan 만 내고(그런 커밋 없음은 not_commit
	// 오류), BoundedMergeBase 는 공통 조상이 없으면 no_merge_base 다.
	BoundedWorktrees(ctx context.Context) ([]gitreader.Worktree, error)
	BoundedAncestry(ctx context.Context, sha, tip string) (judge.AncestryResult, error)
	BoundedMergeBase(ctx context.Context, a, b string) (string, error)
}

// GitFactory 는 저장소 경로 하나를 읽는 리더를 만든다.
type GitFactory func(repoPath string) GitReader

// Service 는 조합 계층 하나다.
type Service struct {
	st     *store.Store
	log    *slog.Logger
	now    func() time.Time
	git    GitFactory
	window time.Duration
	getenv func(string) (string, bool)
	// noAutoRegister 는 세션 열기의 자동 등록을 끈 서버다(WithAutoRegister(false) - fd serve 의 FD_AUTO_REGISTER=off). 영값이 켬이다 - 등록
	// 클라이언트(`fd project register`)가 나가기 전의 옛 클라이언트가 새 저장소에서 세션을 열 수 있게. 켜져 있어도 자동 등록은 마운트
	// 주인 길(JudgeSessionOpener 의 OwnerPath)의 열기만 한다.
	noAutoRegister bool
	// gitMode 는 서버 git 읽기 방식이다(WithGitReadMode - fd serve 의 FD_GIT_READER, project_reader.go). 영값이 지금 운영(mount)이다.
	// 소유자 밖 기기는 이 값과 무관하게 관측만 읽는다(obs_reader.go 의 JudgeGitRoute).
	gitMode GitReadMode
	// streams 는 기기 스트림 허브의 스냅숏 함수다(AttachObsShadowStream - api 가 허브를 만든 뒤 건다). 관측 리더가 「조용함」을 확인하는
	// 재료다(없으면 모름 - 조용함을 확인 못 해 낡은 관측은 미확인이다).
	streams atomic.Pointer[ShadowStreamSnap]

	// seen 은 아직 원장에 안 쓴 자격증명 마지막 본 시각 모음이다(credential_hygiene.go).
	seen *seenLog

	// outsideSummarizer 는 창 밖 세션을 세는 질의다. nil 이면 s.st.SummarizeOutside 를 그대로 쓴다.
	//
	// ★ 카드용 질의(sessionCards 가 부르는 s.st.ListLive)와 **표가 같다**.
	// 그래서 실물 DB 로는 이 질의만 골라 실패시킬 수 없다, 표를 깨면 카드용 질의도
	// 같이 죽어 Board 자체가 하드 에러로 먼저 죽는다. GitReader 를 인터페이스로 둔 것과
	// 같은 이유로(주입은 실물로 만들기 어려운 실패만 덮는다) 시험 전용 후크를 둔다.
	outsideSummarizer func(ctx context.Context, project string, since time.Time) (store.OutsideSummary, error)

	// afterGate 는 시험 전용 후크다: add · label 이 세션을 처음 본 뒤(probeWriter) 워크스페이스 관문을 지나고, 카드 고정
	// (PinSubproject) · finish · 대화 표지(RecordSessionMark)가 잠금 밖 관문(꼴 · 인가 · 세션 · 닫힌 항목)을 지나고 쓰기 Tx 에 들기 전에 한 번 부른다. 그 창에서 세션이 지워지거나 정의 ·
	// 고정이 바뀌는 경합은 실물로 고를 수 없다(outsideSummarizer 와 같은 이유). nil 이면 아무것도 안 한다.
	afterGate func()
	// afterAddCommit 은 시험 전용 후크다: add 의 쓰기 Tx 가 커밋된 뒤 · 응답용 되읽기 앞(남이 그 틈에 부모를 바꾸는 경합을 재는 자리).
	afterAddCommit func()

	// beforeIdemPut 은 시험 전용 후크다: 카드 고정(PinSubproject)이 쓰기 Tx 안에서 같은 키의 기록이 없음을 본 뒤(replayTxIdem) 첫 응답을
	// 남기기(PutIdemRecordOnce) 직전에, 시도마다 한 번 부른다(인자는 몇 번째 시도인가 - 0 부터). 전역 잠금을 안 거친 기록이 그 틈에
	// 들어오는 경합은 실물로 고를 수 없다. nil 이면 아무것도 안 한다.
	beforeIdemPut func(attempt int)

	// humanActGap 은 시험 전용 후크다: 사람 동작(HumanAct)이 꼬리표를 쓴 뒤 노트를 쓰기 전, 쓰기 잠금을 쥔 채로 부른다. 오류를 내면
	// 그 Tx 가 통째로 되돌아간다(꼬리표 뒤 판단 실패의 롤백). 잠금을 쥔 채 기다리면 다른 요청의 순서를 고정한다(순서 고정 경합).
	// nil 이면 아무것도 안 한다.
	humanActGap func() error
	// notifyGap 은 시험 전용 후크다: 사람 동작이 노트를 쓴 뒤 알림을 쓰기 전(쓰기 잠금 안)에 부른다. 오류를 내면 노트 · 꼬리표 · 알림이
	// 함께 되감기는지 잰다(운영은 nil).
	notifyGap func() error
	// deliveryCloseGap 은 시험 전용 후크다: 보드 답 수령(DeliveryReceived)이 수령을 쓴 뒤 묻기 카드를 닫기 전(쓰기 잠금 안)에 부른다. 오류를
	// 내면 수령 · 닫기가 함께 되감기는지 잰다(운영은 nil).
	deliveryCloseGap func() error

	// pickGap 은 시험 전용 후크다: 명시 · 묶음 선점(pickExplicit)이 잠금 밖 사전 읽기 뒤 쓰기 Tx 앞(pickGapBeforeTx)과, 쓰기 잠금을 쥔 채
	// 실제 새 선점으로 가른 뒤 열린 자식을 다시 읽기 앞(pickGapInTx)에서 부른다. 그 두 틈에 다른 요청(부모를 단 add)이 끼는 경합은 실물로
	// 고를 수 없다. nil 이면 아무것도 안 한다.
	pickGap func(stage string)
	// openTailFault 는 시험 전용 후크다: 세션 열기가 커밋 뒤 선점 목록을 읽은 직후 부른다. 오류를 내면 그 읽기가 실패한 것으로 본다(커밋 뒤
	// 꼬리 실패 - 증표를 발급한 열기는 파생 실패로 접는다).
	openTailFault func() error
	// rekeyGap 은 시험 전용 후크다: Rekey 가 잠금 밖 인가 뒤 · 쓰기 잠금 앞에서 부른다. 그 틈에 선점 · 철회가 끼는 경합을 실물로 잰다.
	rekeyGap func()
	// stateGap 은 시험 전용 후크다: 세션 상태 바꾸기(SetState · CloseIdle)가 인가 뒤 · 쓰기 잠금 앞에서 부른다. 그 틈에 줄 서기 · 선점이
	// 끼는 경합을 실물로 잰다(비었을 때만 닫기의 셈이 잠금 안이라는 걸쇠).
	stateGap func()
	// scopeHook 은 시험 전용 후크다: 서비스가 거는 열람 범위(Service.scoped - pick 의 열린 자식 · 추천 · 마무리 꼬리 · show 가족)를 감싼다
	// (운영은 nil). 범위 판정이 특정 프로젝트에서 실패하는 갈래(흡수할 수 있는 꼬리 읽기 실패 뒤의 커밋 · 실패 원문이 응답에 안 새는가)를
	// 재는 길이다. 범위 밖 갈래는 끼움 없이 실제 판정(세션 · 원장 · 명부)으로 잰다.
	scopeHook func(store.FamilyScope) store.FamilyScope

	// derives 는 **세션 카드 파생을 실제로 돌린 횟수**의 누산기다. DeriveStats 참조.
	derives      atomic.Uint64
	deriveCards  atomic.Uint64
	deriveMicros atomic.Uint64

	// unfilled 는 프로젝트마다 마지막 칸반의 사람 축 못 채움 게이지다(BoardUnfilled - kanban.go).
	unfilled boardUnfilled

	// dc 는 카드 파생의 보관소다, 커밋 쌍의 순수 결과와 워크트리 미커밋 관측(derive_cache.go).
	dc *deriveCache

	// replyBudget 은 land 차례 · finish 의 응답 기한이다(서비스에 들어온 때부터, subproject_tail.go). 시험만 줄인다.
	replyBudget time.Duration

	// launchBudget 은 세션 열기 응답의 배너 갈래 읽기 상한이다(launchPlaceBudget, subproject_branch.go). 시험만 바꾼다(WithLaunchBudget).
	launchBudget time.Duration
	// asksBudget 은 notices 의 asks 한 번의 하위 기한이다(0 이면 asksBudget 상수, asks.go). 시험만 바꾼다.
	asksBudget time.Duration

	// shadow 는 관측 그림자다(shadow.go - WithObsShadow). nil 이면 꺼짐: 넣기 · 붙잡기 · 일꾼 · git 0.
	shadow *obsShadow

	// gateSeen 은 시험 전용 후크다: 물은 차례 관문(askerGate)이 판정할 때마다 그 입력과 판정을 받는다(쓰기 잠금 안). 통과 갈래(대변 ·
	// 선점 행 · 열린 쪽 넷)는 응답 · 원장에서 서로 가를 수 없어 시험이 이것으로 잰다. nil 이면 아무것도 안 한다.
	gateSeen func(judge.GateInput, judge.GateVerdict)
}

// DeriveStats 는 세션 카드 파생의 누적 비용이다.
//
// ★ 이 축이 왜 있나. 세션 카드 파생은 요청 1건당 `git worktree list` + 세션마다
// ChangedPaths·UncommittedPaths·UncommittedDelta 를 돌린다 — 저장소 전수 훑기다. 그런데 그 비용은
// 어느 화면에도 안 떴다. 무엇이 그것을 얼마나 자주 돌리는지 모르면
// "세션·워크트리가 늘면 느려진다"가 **느려진 뒤에야** 보인다(설계 §10:
// 계측이 어떤 처방이 나았는지 판정할 유일한 축이다).
//
// 요청 단위 지표(flightdeck_request_duration_seconds)와 **다른 축**이다. 그쪽은
// 라우트별 총 시간이고 이쪽은 그중 git 파생이 먹은 몫이라, 둘을 겹쳐 봐야
// "느린 것이 파생인가 다른 것인가"가 갈린다.
type DeriveStats struct {
	Runs    uint64  // 파생을 돌린 횟수
	Cards   uint64  // 그동안 만든 세션 카드 수(= 저장소를 훑은 세션 수)
	Seconds float64 // 파생에 든 시간 합
}

// DeriveStats 는 지금까지의 누적치다. 추가 전용이라 재설정 수단을 두지 않는다.
func (s *Service) DeriveStats() DeriveStats {
	return DeriveStats{
		Runs:    s.derives.Load(),
		Cards:   s.deriveCards.Load(),
		Seconds: float64(s.deriveMicros.Load()) / 1e6,
	}
}

// Option 은 Service 의 선택 설정이다.
type Option func(*Service)

// WithAutoRegister 는 세션 열기의 자동 등록(마운트 주인 길의 열기가 원장에 없는 프로젝트를 실어 온 경로로 만든다)을 켜고 끈다. 기본은
// 켬이다. 끄면 원장에 없는 키의 세션 열기는 주체와 무관하게 409 project_unregistered 다.
func WithAutoRegister(on bool) Option {
	return func(s *Service) { s.noAutoRegister = !on }
}

// WithClock 은 시계를 바꾼다. 시험이 시간을 고정할 때 쓴다. nil 은 무시한다.
func WithClock(f func() time.Time) Option {
	return func(s *Service) {
		if f != nil {
			s.now = f
		}
	}
}

// WithGitFactory 는 git 리더 팩토리를 바꾼다. nil 은 무시한다.
func WithGitFactory(f GitFactory) Option {
	return func(s *Service) {
		if f != nil {
			s.git = f
		}
	}
}

// WithLiveWindow 는 Board 가 자르는 구간을 바꾼다. 0 이하는 무시한다.
func WithLiveWindow(d time.Duration) Option {
	return func(s *Service) {
		if d > 0 {
			s.window = d
		}
	}
}

// WithGitTimeout 은 git 명령 1회의 상한을 바꾼다. 0 이하는 무시한다.
func WithGitTimeout(d time.Duration) Option {
	return func(s *Service) {
		if d <= 0 {
			return
		}
		log := s.log
		s.git = func(repo string) GitReader {
			return gitreader.New(repo, gitreader.WithLogger(log), gitreader.WithTimeout(d))
		}
	}
}

// WithReplyBudget 은 land 차례 · finish 의 응답 기한(actionReplyBudget)을 바꾼다 - 기한을 넘긴 꼬리를 바깥 패키지(api) 시험이 재게 한다.
// 0 이하는 무시한다.
func WithReplyBudget(d time.Duration) Option {
	return func(s *Service) {
		if d > 0 {
			s.replyBudget = d
		}
	}
}

// WithLaunchBudget 은 세션 열기 응답의 배너 갈래 읽기 상한(launchPlaceBudget)을 바꾼다 - 바깥 패키지(cmd/fd) 시험이 이 상한을 길게 두고
// 클라이언트 기한(FD-Client-Timeout-Ms)이 읽기를 끊는지 재게 한다. 0 이하는 무시한다.
func WithLaunchBudget(d time.Duration) Option {
	return func(s *Service) {
		if d > 0 {
			s.launchBudget = d
		}
	}
}

// WithEnv 는 플랫폼 축 관측의 환경 조회를 바꾼다(Doctor 시험용). nil 은 무시한다.
func WithEnv(get func(string) (string, bool)) Option {
	return func(s *Service) {
		if get != nil {
			s.getenv = get
		}
	}
}

// New 는 Service 를 만든다.
func New(st *store.Store, log *slog.Logger, opts ...Option) *Service {
	if log == nil {
		log = slog.Default()
	}
	// ★ service.name 을 여기서 덧칠하지 않는다 — 그 필드는 프로세스 진입점 하나가 건다.
	//   라이브러리 계층이 각자 덧칠하면 JSON 한 줄에 같은 키가 여러 번 들어가고,
	//   중복 키의 처리는 파서마다 다르다(마지막이 이기기도, 첫째가 이기기도 한다).
	//   그러면 수집기 판올림 한 번에 "어느 프로세스가 무엇을 했나"가 조용히 사라진다.
	s := &Service{
		st:     st,
		log:    log,
		now:    func() time.Time { return time.Now().UTC() },
		window: DefaultLiveWindow,
		getenv: lookupEnv,
		seen:   newSeenLog(),
		git: func(repo string) GitReader {
			return gitreader.New(repo, gitreader.WithLogger(log))
		},
		dc:           newDeriveCache(),
		replyBudget:  actionReplyBudget,
		launchBudget: launchPlaceBudget,
	}
	for _, o := range opts {
		o(s)
	}
	// observed-only 서버는 git 을 한 번도 안 부른다: 마운트 리더 팩토리를 관측 없음으로 답하는 자리로 바꾸고(옵션 차례와 무관하게 - 팩토리 ·
	// 시간 상한 옵션이 뒤에 와도), 마운트와 관측을 맞대는 그림자도 끈다.
	if s.gitMode == GitReadObservedOnly {
		s.git = func(string) GitReader { return mountOffReader{} }
		if s.shadow != nil {
			log.Warn("FD_GIT_READER=observed-only 라 관측 그림자를 끈다 - 그림자는 서버 마운트와 관측을 맞대는 장치다", "reason", "obs_shadow_needs_mount")
			s.shadow = nil
		}
	}
	if s.shadow != nil {
		s.shadow.start(s)
	}
	return s
}

// Close 는 서비스가 띄운 뒤 읽기(화면 파생 · 보관본 새로 읽기 · 낡음 꼬리)를 거둔다: 새 뒤 읽기를 받지 않고, 도는 것의 문맥을
// 끊은 뒤 끝나기를 기다린다. 뒤 읽기는 변경집합 · ref 관측을 원장에 쓴다 - 원장을 닫거나 서버 잠금을 놓기 **전에** 부른다.
// budget 을 넘기면 아직 도는 읽기의 이름을 한 번 경고하고 계속 기다린다. Close 뒤의 요청은 뒤 읽기 없이 곧바로 실패한 관측을 낸다.
//
// 관측 그림자(켰을 때)는 뒤 읽기와 **나란히** 닫는다: 그림자는 측정 장치라 기존 뒤 읽기(변경집합 · ref 관측)의 마무리를 앞에서 밀지 않고,
// 자기 몫은 budget 안에서 끝낸다(남은 계수 배치를 원장에 쓴다 - 못 쓰면 버리고 센다). 둘 다 원장을 닫기 전에 끝난다.
func (s *Service) Close(budget time.Duration) {
	shadowDone := make(chan struct{})
	go func() {
		defer close(shadowDone)
		if s.shadow != nil {
			s.shadow.close(budget)
		}
	}()
	s.dc.bg.Close(budget, func(running []string) {
		s.log.Warn("종료 예산을 넘겼다 - 남은 뒤 읽기가 끝나기를 기다린다", "budget", budget.String(), "running", running)
	})
	<-shadowDone
}

// Store 는 저장 계층 핸들이다. 표면(REST·MCP)이 이 계층을 거치지 않고 쓰라는 뜻이 아니라,
// 서버 기동·진단이 같은 핸들을 공유하기 위한 자리다.
func (s *Service) Store() *store.Store { return s.st }

// ─────────────────────────────────────────────────────────────────────────────
// 파생 신선도 — 모든 결과 타입이 이것을 싣는다
// ─────────────────────────────────────────────────────────────────────────────

// DerivedFailure 는 파생 축 하나를 못 읽었다는 사실이다.
//
// **축 이름과 사유를 함께 나른다.** "git 실패"만 남기면 무엇을 못 읽어서 어느 필드가
// 비었는지 알 수 없고, 그러면 빈 필드가 "값이 0이다"로 읽힌다.
type DerivedFailure struct {
	Axis   string `json:"axis"`   // 못 읽은 축의 이름(예: "worktrees", "changed-paths:feat-x")
	Detail string `json:"detail"` // 원인 전문(하류 stderr 발췌 포함)
}

// Derived 는 결과에 실리는 파생 신선도다.
//
// 설계 §6: 모든 패널에 "(파생: git@14:31, 12초 전)" 이 붙는다 —
// 서버가 죽었을 때 마지막 상태가 현재 사실인 척하는 것을 구조로 막는 축이다.
type Derived struct {
	Freshness model.Freshness  `json:"freshness"`
	Failures  []DerivedFailure `json:"failures,omitempty"`
	// ObsDevices 는 이 파생이 관측 리더로 읽은 기기마다의 상태다(신선 · 조용함 · 미확인 - obs_reader.go). 마운트만 읽었으면 없다.
	ObsDevices []model.ObsFreshness `json:"obs_devices,omitempty"`
}

// derive 는 파생 시도를 세는 누산기다. 결과 타입에 실리는 것은 Derived 뿐이다.
type derive struct {
	reads    int
	failures []DerivedFailure
	// oldest 는 이 파생이 쓴 **보관본** 중 가장 오래된 관측 시각이다(없으면 0값).
	// 화면이 보관본을 쓰면 신선도의 관측 시각이 지금이 아니라 그 시각이 된다, 지금 읽은 척하지 않는다.
	oldest time.Time
	// shadow 는 관측 그림자가 이 pick 의 판정 재료를 붙잡는 자리다(shadow.go - 자리를 잡은 pick 만, 그 밖은 nil). sessionCardsAndRoots(readNow)
	// 가 카드 git 몫의 참조를 남긴다.
	shadow *pickCapture
	// gitBy 는 판정 자리(readNow) 카드 파생 git 의 기한이다(judgeGitBy - 0값이면 기한 없음, 옛 동작). 넘긴 읽기는 끊고 그 축을
	// errJudgeBudget 으로 고백한다 - 본 응답이 클라이언트 기한 안에 돌아가게(sessionCardsAndRoots).
	gitBy time.Time
	// obs 는 관측 리더로 읽은 기기 몫 상태다(derive.obsDevice - 기기마다 나쁜 쪽 하나).
	obs []model.ObsFreshness
}

// observed 는 보관본 하나의 관측 시각을 센다.
func (d *derive) observed(at time.Time) {
	if !at.IsZero() && (d.oldest.IsZero() || at.Before(d.oldest)) {
		d.oldest = at
	}
}

// ok 는 성공한 git 읽기 1회를 센다.
func (d *derive) ok() { d.reads++ }

// fail 은 축 하나의 실패를 기록한다. 오류를 삼키지 않고 사유 전문을 담는다.
func (d *derive) fail(axis string, err error) {
	detail := "원인 없음"
	if err != nil {
		detail = err.Error()
	}
	d.failures = append(d.failures, DerivedFailure{Axis: axis, Detail: clip(detail, 600)})
}

// note 는 오류 객체가 없는 파생 결손을 기록한다(예: 선행 항목이 아예 없다).
func (d *derive) note(axis, detail string) {
	d.failures = append(d.failures, DerivedFailure{Axis: axis, Detail: clip(detail, 600)})
}

func (d *derive) result(now time.Time) Derived {
	f := FreshnessOf(now, d.reads, len(d.failures))
	if d.reads > 0 && !d.oldest.IsZero() && d.oldest.Before(f.ObservedAt) {
		f.ObservedAt = d.oldest
		// 뒤의 새로 읽기가 못 따라와 관측이 늙었으면 「최신」이라 하지 않는다.
		if now.Sub(d.oldest) > snapshotStaleAfter {
			f.Stale = true
		}
	}
	return Derived{Freshness: f, Failures: d.failures, ObsDevices: d.obs}
}

// FreshnessOf 는 파생 시도 결과를 신선도로 옮긴다. 순수 함수다.
//
// 세 상태를 가른다:
//
//	git 을 한 번도 못 읽었다        → Source="db"  Stale=true   (화면은 저장된 마지막 관측을 쓴다)
//	읽었지만 일부 축이 실패했다      → Source="git" Stale=true   (값이 반쪽이다)
//	전부 읽었다                    → Source="git" Stale=false
//
// **실패 0건과 "이 축을 안 봤다"를 뭉개지 않는 것이 이 함수의 목적이다.**
// 실패 목록(Derived.Failures)이 어느 축인지를 말하고, 이 값은 "지금 화면의 파생을
// 얼마나 믿어도 되나"를 말한다. 둘 중 하나만 있으면 사용자가 판단할 수 없다.
func FreshnessOf(now time.Time, gitReads, gitFailures int) model.Freshness {
	switch {
	case gitReads == 0:
		return model.Freshness{Source: "db", ObservedAt: now, Stale: true}
	case gitFailures > 0:
		return model.Freshness{Source: "git", ObservedAt: now, Stale: true}
	default:
		return model.Freshness{Source: "git", ObservedAt: now, Stale: false}
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// 거절 — 사유와 처방을 함께 나른다
// ─────────────────────────────────────────────────────────────────────────────

// RefusedError 는 이 계층이 거절한 요청이다.
//
// **Guidance 를 함께 나른다.** 규율 산문을 도구 설명에 싣지 않고 "필요할 때, 그 자리에서"
// 응답에 싣는 것이 설계 §6 이고, 그 자리가 여기다. 사유만 주고 처방을 안 주면
// 호출자(에이전트)는 무엇을 고쳐야 하는지 모른 채 같은 호출을 반복한다.
type RefusedError struct {
	What     string // 무엇이 거절됐나 (finish·pick·add …)
	Reason   string // 왜
	Guidance string // 무엇을 하면 되나. 없을 수 있다
	// Note 는 **그 요청의 응답에만** 싣는 덧말이다(없을 수 있다 - 표시 전용). Error() 에 넣지 않는다: 그 글은 실패 이벤트(logFail 의
	// *.fail)에 남아 프로젝트를 읽는 다른 계정도 본다. 같은 대화의 형제 카드 워크트리 이름처럼 그 요청자에게만 보일 값이 여기 온다
	// (judge.WorktreeNote 의 ★). 응답 표면(API refused · 같은 프로세스 MCP)은 ResponseReason 으로 사유에 붙여 낸다.
	Note string
}

// ResponseReason 은 응답에 낼 사유다: Reason 뒤에 Note(있으면)를 붙인다.
func (e *RefusedError) ResponseReason() string {
	if e.Note == "" {
		return e.Reason
	}
	return e.Reason + " " + e.Note
}

func (e *RefusedError) Error() string {
	if e.Guidance == "" {
		return fmt.Sprintf("%s 거절: %s", e.What, e.Reason)
	}
	return fmt.Sprintf("%s 거절: %s\n%s", e.What, e.Reason, e.Guidance)
}

// ─────────────────────────────────────────────────────────────────────────────
// 잡동사니
// ─────────────────────────────────────────────────────────────────────────────

// clip 은 오류·로그에 실을 외부 문자열을 자르고 제어문자를 걷어낸다.
// 로그 주입과 무한장 오류 메시지를 막는다(store.clip 과 같은 규율 — 그쪽은 비공개다).
func clip(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	rs := []rune(s)
	if len(rs) <= n {
		return s
	}
	return string(rs[:n]) + "…"
}

// UnionPaths 는 경로 집합들을 합쳐 중복 없이 정렬해 낸다. 순수 함수다.
//
// footprint ∪ change_set ∪ 미커밋 이 한 축으로 합쳐지는 자리다(설계 §5).
// 빈 문자열은 버린다 — 빈 경로는 PathsOverlap 에서 아무것과도 안 겹치는데,
// 그 사실이 "겹침 없음"으로 읽히면 이 축이 조용히 죽는다.
func UnionPaths(sets ...[]string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, set := range sets {
		for _, p := range set {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// MergeDelta 는 규모 맵 여럿을 **더해서** 하나로 만든다. 순수 함수다.
//
// ★ 덮어쓰기가 아니라 합이다. 부르는 자리에서 들어오는 두 구간(커밋된 `forkSHA..branch` 와
// 미커밋 `HEAD..worktree`)이 **서로소**라, 합이 곧 "갈래 지점 이후 전부"다. 덮어쓰면 나중에
// 온 구간만 남아 규모가 조용히 작아진다.
//
// ★ **없는 키를 만들지 않는다.** 어느 맵에도 없던 경로는 결과에도 없다 — 그것이
// "못 읽었다"를 나르는 유일한 방법이고, 0 으로 채우면 이 축 전체가 뜻을 잃는다.
func MergeDelta(sets ...map[string]model.LineDelta) map[string]model.LineDelta {
	var out map[string]model.LineDelta
	for _, set := range sets {
		for p, d := range set {
			if out == nil {
				out = map[string]model.LineDelta{}
			}
			cur := out[p]
			out[p] = model.LineDelta{Added: cur.Added + d.Added, Removed: cur.Removed + d.Removed}
		}
	}
	return out
}

// RelPath 는 절대 경로를 저장소 기준 상대 경로로 옮긴다. 순수 함수다.
//
// ★ 문자열 접두로 자르지 않는다. 접두로 하면 root="/a/b" 일 때 "/a/bc/d" 가 "c/d" 로
// 둔갑해 **다른 저장소의 파일이 이 저장소의 경로인 척**한다. 그 모양의 결함이
// judge.PathsOverlap 에 실재했다(모든 토큰에 "/" 를 붙여 파일형 토큰이 자기 자신과도 안 겹쳤다).
// 여기서는 filepath.Rel 로 성분 단위로 계산하고, 결과가 밖으로 나가면(".." 로 시작) 원본을 둔다.
//
// 훅이 주는 발자국 경로는 절대경로이고 git 이 주는 변경 경로는 저장소 상대다.
// 둘을 같은 좌표계로 옮기지 않으면 겹침 축이 조용히 죽는다.
func RelPath(root, p string) string {
	rel, _ := RelPathWithin(root, p)
	return rel
}

// RelPathWithin 은 RelPath 와 **같은 계산**을 하되 포함 축의 판정을 함께 나른다.
//
// within=false 는 "절대경로인데 root 트리 밖"이라는 뜻이다. 그때 rel 은 원본
// 절대경로다 — 옮길 좌표가 없으므로 지어내지 않는다(RelPath 의 계약 그대로).
//
// ★ 이 함수가 따로 있는 이유가 요점이다. RelPath 는 반환값이 하나뿐이라
// "안이라서 상대화했다" · "밖이라 원본을 뒀다" · "절대경로가 아니라 그대로 뒀다"
// 셋이 같은 모양으로 나온다. 판정은 **이미 하고 있었는데 결과가 뭉개졌다** —
// 그래서 호출부가 포함 축을 물어볼 방법이 없었고, 그 침묵이 카드의 워크트리 밖
// 경로(서브에이전트가 뜬 `/tmp/…/scratchpad` 사본 등)를 발자국으로 들여보냈다.
// 실측(2026-08-05): observed 발자국 406개 중 108개(27%)가 절대경로였다.
// (그 모집단은 증분 005 로 0이 됐다. 존치 사유는 judge.comparablePath 주석에 있다.)
//
// ★ 판정 불가를 "밖"으로 접지 않는다. root 가 비었거나(세션의 워크트리를 못 읽었다)
// 볼륨이 달라 filepath.Rel 이 실패하면 within=true 로 둔다. 못 읽음을 값으로 접으면
// 워크트리를 못 읽은 세션의 발자국이 통째로 사라지고, 그 침묵은 오염보다 나쁘다
// (훅이 전부 fail-open 인 것과 같은 규율 — cmd/fd/ignore.go 의 그 주석을 보라).
//
// ★ 문자열 접두로 자르지 않는 이유는 RelPath 주석에 있다. 성분 단위 계산이라
// root="/a/b" 일 때 "/a/bc/d" 는 밖으로 판정된다.
func RelPathWithin(root, p string) (rel string, within bool) {
	if strings.TrimSpace(p) == "" {
		return "", true
	}
	q := filepath.Clean(p)
	if root == "" || !filepath.IsAbs(q) {
		return q, true
	}
	r, err := filepath.Rel(filepath.Clean(root), q)
	if err != nil {
		return q, true // 볼륨이 다르면 상대화도 포함 판정도 불가능하다
	}
	if r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return q, false // 저장소 밖이다 — 포함 축이 판정하는 유일한 자리 — 포함 축이 판정하는 유일한 자리
	}
	// ★ 출력은 슬래시 좌표계다. Linux 에서 이 호출은 무연산이지만, 계약을 주석이 아니라
	// 코드에 둔다 — 겹침 축 전체가 "모든 경로는 슬래시"라는 이 계약 위에 서 있고,
	// 계약이 주석에만 있으면 다음 사람이 깬다.
	return filepath.ToSlash(r), true
}

// RejectedPath 는 좌표계 관문이 버린 경로다. judge 타입의 **별칭**이다(복제가 아니다).
//
// ★ 별칭인 이유는 계층이다. internal/api 는 internal/judge 를 임포트하지 않는다 —
// HTTP 계층은 자기 판정만 자기 패키지에 두고 도메인 판정은 이 패키지를 거쳐 부른다
// (RelPath·UnionPaths 가 같은 자리에 있는 이유이기도 하다).
// 새 타입을 만들면 같은 값이 두 이름을 갖게 되므로 별칭으로 둔다.
type RejectedPath = judge.RejectedPath

// FilterFootprintPaths 는 좌표계 관문을 발자국 목록에 적용한다. 순수 함수다.
//
// 판정 자체는 judge 에 있다 — 여기서 흉내 내지 않는다. 이 함수의 존재 이유는
// 계층뿐이다(위 RejectedPath 주석).
func FilterFootprintPaths(paths []string) (kept []string, rejected []RejectedPath) {
	return judge.FilterPathCoordinate(paths)
}

// droppedPathsLimit 는 원장 payload 에 실을 "버린 경로" 개수 상한이다.
//
// 원본 경로를 전부 실으면 payload 가 무한히 커진다. 잘렸다는 사실은 같은 payload 의
// 총 건수(rejected·outside)가 드러낸다 — 그래서 경로 목록만 자르고 건수는 안 자른다.
const droppedPathsLimit = 5

// clipDroppedPaths 는 버린 경로 목록들을 상한까지 이어 붙여 자른다. 순수 함수다.
//
// 목록을 여러 개 받는 이유는 축이 여럿이기 때문이다 — session.beat 은 좌표계(rejected)와
// 포함 축(outside)을 함께 싣고, item.claim 은 포함 축만 싣는다. 어느 축에서 왔는지는
// 이 목록이 아니라 **건수 칸**이 말한다(둘을 한 칸에 뭉개면 무엇이 왜 사라졌는지가
// 다시 뭉개지고, 그 뭉갬이 4530e3c 가 없앤 바로 그것이다).
func clipDroppedPaths(lists ...[]string) []string {
	out := make([]string, 0, droppedPathsLimit)
	for _, l := range lists {
		for _, p := range l {
			if len(out) >= droppedPathsLimit {
				return out
			}
			out = append(out, clip(p, 200))
		}
	}
	return out
}
