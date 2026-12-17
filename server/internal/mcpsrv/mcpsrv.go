// Package mcpsrv 는 flightdeck 의 stdio MCP 서버다.
//
// JSON-RPC 2.0 을 표준 라이브러리로 직접 구현한다(SDK 없음). 프레이밍은 "줄 하나 = JSON 하나"다.
//
// 이 계층이 지키는 것 넷:
//
//  1. **세션 인자를 만들지 않는다.** 정체는 기동 시 환경(CLAUDE_CODE_SESSION_ID·
//     CLAUDE_PROJECT_DIR)과 cwd 에서 온다(설계 §13 실측). 파생 가능한 값에 파라미터를
//     두면 틀린 값이 들어오고, 그 틀린 값은 검사로 막히지 않는다 — 우회할 필드가 있으면 우회된다.
//  2. **못 읽으면 조용히 익명으로 진행하지 않는다.** 결손 축을 이름으로 배너에 싣고
//     세션 귀속이 필요한 도구(pick·note·add·finish·land·label·amend)를 거절한다.
//  3. **규율은 도구 설명이 아니라 응답에 싣는다.** 세션 시작에 실리는 것은 도구 이름과
//     385자 instructions 뿐이고, 무엇을 적어야 하는지는 finish 를 body 없이 부른
//     **그 자리에서** 온다(설계 §6).
//  4. **도구 실패는 프로토콜 오류가 아니다.** isError 내용으로 낸다 — 에이전트가 읽고 고칠 수
//     있어야 하기 때문이다. JSON-RPC error 는 프레임 자체가 깨진 경우뿐이다.
//
// 로그는 **반드시 stderr 로** 보낸다. stdout 은 프레임 채널이라 로그 한 줄이 섞이면
// 클라이언트가 그 자리에서 파스 오류를 낸다.
package mcpsrv

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/lang"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/nulesc"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// ★ 이 서버는 DB 를 열지 않는다. 조정 서버에 붙는 통로는 Backend 하나뿐이고,
// 운영 배선은 그 REST 구현이다(backend.go 의 주석에 왜인지 있다).

// maxFrameBytes 는 한 프레임의 상한이다. 판단 본문이 크므로 넉넉하게 두되,
// 상한 자체는 있어야 한다 — 없으면 깨진 스트림 하나가 메모리를 통째로 먹는다.
const maxFrameBytes = 4 << 20 // 4MiB

// TailNoteLimit 은 꼬리에 싣는 알림 수다. 넘치면 board 로 간다.
const TailNoteLimit = 3

// Server 는 stdio MCP 서버 하나다.
type Server struct {
	be  Backend
	log *slog.Logger
	now func() time.Time

	id Identity

	// conversation 은 이 창의 지금 대화(cc)를 읽는다(WithConversation - 진입점이 대화 비콘을 읽어 준다). nil 이면 따라가지 않는다.
	conversation func() (string, bool)
	// followOff 는 기동 때부터 대화를 못 따라가는 까닭이다(WithConversationOff). convMiss 는 비콘을 못 읽은 호출의 까닭을 짓는다
	// (WithConversationMiss - 연속 convMissQuorum 번 못 읽었을 때만 묻는다). 둘 다 사람에게 **한 번만** 말한다(followNoted - 응답에 실제로
	// 실은 때에만 선다) - 조용히 옛 거동으로 떨어지면 /clear 뒤 옛 대화로 쓰는 것을 아무도 모른다.
	followOff string
	convMiss  func() string

	// lang 은 도구 결과 글의 언어다(FD_LANG, 기동 시 1회). 결과를 JSON 으로 싸기 직전에
	// 입힌다 — 렌더 함수들은 한국어만 알고, 번역은 출력 경계의 일이다(internal/lang).
	lang lang.Lang

	mu        sync.Mutex
	sessionID string // 게으르게 연다. 도구를 한 번도 안 부르면 세션 행도 안 생긴다
	openedCC  string // 그 카드를 **실제로 연** cc. 대화 비콘을 따라갔으면 s.id.CCSessionID 와 다르다
	// openedMachine 은 그 카드의 machine_id 다 - **서버가 확정한 값**(OpenSession 응답의 Session.MachineID, 캐시면 그 응답을 담은 값)이다.
	// 기기 토큰으로 연 카드면 서버가 요청의 machine_id(s.id.MachineID - 로컬 machine-id 파일)를 토큰의 기기 id 로 바꿔 적는다(service
	// OpenSession · machineOf) - 로그인 때 그 둘이 갈린 기기에서 s.id.MachineID 로 재면 캐시 대조는 늘 「다른 기계」, 쌍둥이 · 앞 대화
	// 카드 판정(openedIdentity)은 늘 0건이다. 그래서 기계 축은 이 값 하나로 잰다. 카드를 열기 전의 값은 서버가 적을 값이다(New - 토큰
	// 파일의 기기 id, 없으면 machine-id) - 비는 때가 없다.
	openedMachine string
	// switchingCC 는 비콘이 새 대화를 보여 줬는데 그 카드를 아직 못 연 대화다(convSwitchError 로 끝난 호출이 남긴다). 비어 있지 않은 동안은
	// 옛 카드(sessionID · openedCC)로 신호 · 쓰기를 하지 않는다 - 다음 호출이 비콘을 못 읽어도 이 대화를 다시 열려 한다. 그 카드를 열거나
	// 비콘이 다른 대화(옛 대화 포함)를 다시 보여 주면 비운다.
	switchingCC string
	// prior 는 이 프로세스가 앞서 열었다가 대화를 따라 떠난 카드들이다(오래된 것 먼저, priorCardsMax 까지). 보드는 이것을 표류 쌍둥이에서
	// 빼 「이 창의 앞 대화 카드」로 따로 말한다 - /clear 뒤 선점을 든 채 남은 앞 카드는 정상 상태다.
	prior       []PriorCard
	followNoted bool // 따라가기 없음을 이미 응답에 실었다(markFollowNoted)
	convMisses  int  // 비콘을 연달아 못 읽은 호출 수(읽으면 0)
}

// convMissQuorum 은 「비콘을 못 읽는다」를 말하기 전에 연달아 못 읽어야 하는 호출 수다. 한 번 못 읽은 것(훅이 아직 안 적은 첫 순간 등)으로
// 거짓 경보를 내고 그 뒤 실제로 계속 못 읽을 때 입을 닫는 것을 막는다. 기동 때부터 못 따라가는 것(followOff)은 첫 호출에 말한다.
const convMissQuorum = 2

// priorCardsMax 는 prior 가 기억하는 앞 카드 수의 상한이다. 넘으면 오래된 것부터 잊는다(잊힌 카드는 보드에서 쌍둥이로 다시 보인다).
const priorCardsMax = 8

// callIdent 는 도구 호출 하나의 정체 한 쌍이다: 그 호출이 시작 때 확정한 카드(Session)와 대화(CC). 신호와 모든 쓰기가 이 쌍을 그대로
// 싣는다 - 쓰는 도중에 원장이나 비콘을 다시 읽어 바꾸지 않는다. Moved 는 이 호출이 대화가 바뀐 것을 보고 카드를 옮겼을 때 옛 카드다.
type callIdent struct {
	Session string
	CC      string
	Moved   string
	// Machine 은 그 카드의 machine_id(서버가 확정한 값 - Server.openedMachine)다. 쌍둥이 · 앞 대화 카드 판정의 기계 축이다.
	Machine string
	// Prior 는 이 호출이 시작할 때 이 프로세스가 앞서 열었다가 떠난 카드들의 사본이다(Server.prior). Moved 도 들어 있다.
	Prior []PriorCard
	// Take 는 이 호출의 넘겨받기 증명이다(pick 호출만 - 대화를 정한 바로 뒤에 한 번 읽는다, readTakeProof). nil 이면 읽지 않았다(증명을
	// 읽는 백엔드가 아님 · 세션을 못 연 호출).
	Take *TakeProof
	// FollowNote 는 「대화를 못 따라간다」의 한 줄 후보다. 응답에 실을 때 markFollowNoted 가 프로세스에 한 번만 통과시킨다 - 세션 열기가
	// 실패한 호출 · 관문에서 끝난 호출도 싣는다(withCallLines).
	FollowNote string
}

// TakeProof 는 넘겨받기가 실을 이 창의 증명이다: 창 좌표 · 증표와 그 대화의 방문 순번. Why 가 비지 않으면 증명이 없다(그 까닭 - 넘겨받기를
// 보내지 않는다).
type TakeProof struct {
	Window store.LaunchWindow
	Visit  int64
	Why    string
}

// TakeProver 는 이 창의 넘겨받기 증명을 읽는 백엔드다(선택 - 운영 백엔드 cmd/fd 의 mcpBackend). 대화 cc 의 방문을 증표 파일에서 읽는다.
type TakeProver interface {
	TakeProof(cc string) TakeProof
}

// readTakeProof 는 이 호출의 넘겨받기 증명을 읽는다 - 호출이 대화를 정한 바로 뒤(ensureSession 다음, 신호 왕복 · 인자 관문 앞)에 부른다.
// 방문 번호는 그때의 것이어야 같은 대화가 창을 떠났다 돌아온 뒤에야 도착한 이 호출(R₁ → H → R₂)을 서버가 가른다(stale_visit). 백엔드가 증명을
// 읽지 않으면 nil 이다.
func (s *Server) readTakeProof(cc string) *TakeProof {
	p, ok := s.be.(TakeProver)
	if !ok {
		return nil
	}
	proof := p.TakeProof(cc)
	return &proof
}

// convSwitchError 는 이 창의 대화가 바뀐 것을 확인했는데 새 대화의 카드를 못 연 실패다. 그 호출은 옛 카드로 쓰지 않는다(쓰기 0).
// Unwrap 을 두지 않는다 - 원인이 열화(Degraded)여도 「캐시로 진행」 갈래로 접히면 안 된다.
type convSwitchError struct {
	from, to string
	cause    error
}

func (e *convSwitchError) Error() string {
	return "이 창의 대화가 바뀌었는데(/clear · 재개) 새 대화 " + clip(e.to, 64) + " 의 카드를 못 열었다 - 옛 대화 " + clip(e.from, 64) +
		" 의 카드로는 쓰지 않는다(이 호출은 아무것도 안 썼다)"
}

// Option 은 Server 의 선택 설정이다. 시험이 환경을 인자로 주기 위한 자리다 —
// os.Getenv 를 본문에 박으면 시험이 전역 환경을 흔들어야 하고, 그러면 병렬 시험이 서로를 깬다.
type Option func(*builder)

type builder struct {
	projectID   string
	projectPath string
	// projectSet 은 WithProject 가 **불렸는가**다. 값이 비었는가와 다른 질문이다 —
	// 진입점이 "좌표를 못 풀었다"고 말하는 유일한 방법이 빈 값을 주는 것이라,
	// 이 축이 없으면 그 말이 "아무 말도 안 했다"와 같게 접힌다(WithProject 주석).
	projectSet bool
	worktree   string
	machineID  string
	deviceID   string
	// deviceUnknown 은 기기 토큰인데 그 기기 id 를 모른다는 것이다(WithDeviceAxis) - 카드를 열기 전 기계 축을 재지 않는다.
	deviceUnknown bool
	getenv        func(string) (string, bool)
	cwd           string
	cwdErr        error
	hostname      string
	hostErr       error
	now           func() time.Time
	harness       string
	conv          func() (string, bool)
	convOff       string
	convMiss      func() string
}

// WithHarness 는 이 프로세스가 **어느 하네스의 것인지 선언한다**(DESIGN 「14. 하네스 축」).
//
// ★ 관측이 아니라 선언이다. 환경으로는 못 가르므로(중첩 실행이 양방향으로 거짓말한다)
// 진입점이 알려 줘야 하고, 안 알려 주면 「미상」으로 남는다 — claude 로 접지 않는다.
func WithHarness(name string) Option {
	return func(b *builder) { b.harness = name }
}

// WithEnv 는 환경 조회를 바꾼다. nil 은 무시한다.
func WithEnv(get func(string) (string, bool)) Option {
	return func(b *builder) {
		if get != nil {
			b.getenv = get
		}
	}
}

// WithCwd 는 cwd 관측을 바꾼다.
func WithCwd(cwd string, err error) Option {
	return func(b *builder) { b.cwd, b.cwdErr = cwd, err }
}

// WithHostname 은 hostname 관측을 바꾼다.
func WithHostname(h string, err error) Option {
	return func(b *builder) { b.hostname, b.hostErr = h, err }
}

// WithClock 은 시계를 바꾼다. nil 은 무시한다.
func WithClock(f func() time.Time) Option {
	return func(b *builder) {
		if f != nil {
			b.now = f
		}
	}
}

// New 는 서버를 만들고 **그 자리에서 정체를 관측한다**(기동 시 1회).
//
// 매 호출마다 다시 읽지 않는 이유: 한 프로세스는 한 세션의 것이고(claude 가 세션마다 띄운다),
// 중간에 바뀌었다면 그것은 정체가 흔들린 것이라 조용히 따라가면 안 되는 사건이다.
//
// ★ **그리고 다시 읽어 봐야 같은 값이다**(2026-08-04 실측 — drift.go·drift_test.go).
// claude 는 세션 id 를 스스로 만들어 MCP 서버에 **기동 시 주입**하고, 프로세스의 environ 은
// 그 뒤 바뀌지 않는다. /clear·compact·재개로 대화의 cc 가 갈려도 이 프로세스는 옛 값을
// 영원히 든다 — 훅은 매번 새 프로세스라 새 값을 본다. 그래서 카드가 두 장 뜬다.
//
// **"도구 호출마다 environ 의 cc 를 다시 읽어 따라간다"는 처방을 넣지 마라 — 아무것도 안 하는 코드다.**
// 따라가는 통로는 훅이 새 값을 적어 두는 이 창의 대화 비콘이고(WithConversation), 매 호출
// 그것을 읽는 자리는 ensureSession 하나다. 갈린 카드를 보드에서 이름으로 말하는 것은
// DriftedTwins·RenderDrift 다.
func New(be Backend, log *slog.Logger, opts ...Option) *Server {
	if log == nil {
		log = slog.Default()
	}
	// ★ 여기서 service.name 을 덧칠하지 않는다.
	//
	// 진입점이 이미 그 키를 걸어 두므로 여기서 또 걸면 JSON 한 줄에 같은 키가 **두 값으로** 실린다.
	// 중복 키 처리는 파서마다 달라(마지막이 이기기도, 첫째가 이기기도, 배열로 접기도)
	// 수집기 판올림 한 번에 "MCP 프로세스가 무엇을 했나"가 통째로 사라질 수 있다.
	// 이름은 프로세스 진입점(runMCP)이 정한다 — 로거를 **새로 만들어서**.

	cwd, cwdErr := os.Getwd()
	host, hostErr := os.Hostname()
	b := &builder{
		getenv:   os.LookupEnv,
		cwd:      cwd,
		cwdErr:   cwdErr,
		hostname: host,
		hostErr:  hostErr,
		now:      func() time.Time { return time.Now().UTC() },
	}
	for _, o := range opts {
		o(b)
	}
	id := ResolveIdentityAs(b.harness, b.getenv, b.cwd, b.cwdErr, b.hostname, b.hostErr)
	// ★ 프로젝트 좌표는 **주입이 이긴다.**
	//
	// 이 패키지가 스스로 푸는 규칙(경로의 마지막 성분)은 워크트리에서 틀린다:
	// `.claude/worktrees/track2` 에서 띄운 세션이 프로젝트를 `track2` 로 보고,
	// 그러면 **워크트리마다 유령 프로젝트가 생긴다**. 실물로 재현했다 —
	// 같은 워크트리에서 CLI 는 `kweiza-cc-plugins`, MCP 는 `wt-probe` 를 봤다.
	// 워크트리로 일하는 것이 이 제품의 핵심 흐름이라 그 자리에서 바로 깨지는 규칙이다.
	//
	// 옳은 규칙은 `git rev-parse --git-common-dir` 로 주 저장소를 찾는 것인데,
	// 그것은 이미 진입점(cmd/fd)이 푼다. **같은 판정을 두 자리에 두지 않는다** —
	// 이 레포는 알림 축에서 그것을 한 번 겪었고 한쪽만 고쳐 조용히 어긋났다.
	//
	// 주입이 없으면(이 패키지를 단독으로 쓰는 경우) 옛 규칙으로 떨어지되 **그 사실을 남긴다.**
	//
	// ★ **가르는 것은 값이 아니라 「불렸는가」다.** 앞선 판은 `if b.projectID != ""` 였고,
	// 그것이 진입점의 고침을 한 줄에서 통째로 무효화했다 — 진입점은 git 을 못 읽으면 프로젝트
	// id 를 **일부러 비워** 보내는데(cmd/fd 의 resolveProject: "지어내지 않는다"), 그 빈 값이
	// 여기서 "주입이 아예 없다"와 같게 접혀 옛 폴백이 **같은 이름을 다시 지어냈다.**
	// 실측: WithProject("", "…/wt") → ProjectID="wt". 그리고 조용했다 — 붙는 경고가
	// "워크트리에서는 주 저장소와 다를 수 있다"라 **git 을 못 읽었다는 말을 안 한다.**
	//
	// 두 상태는 요구가 정반대다. 「안 불렸다」는 이 패키지가 스스로 풀어야 하는 자리이고,
	// 「불렸는데 비었다」는 **호출자가 모른다고 답한 것**이라 우리가 대신 답하면 안 된다.
	if b.projectSet {
		id.ProjectID, id.ProjectPath = b.projectID, b.projectPath
	} else if id.ProjectID != "" {
		id.Warnings = append(id.Warnings,
			"프로젝트 좌표를 경로의 마지막 성분으로 정했다 — 워크트리에서는 주 저장소와 다를 수 있다")
	}
	// ★ 결손 판정은 **주입을 반영한 뒤** 다시 내린다. ResolveIdentity 가 매긴 것은 폴백 기준의
	// 답이라, 주입이 그 값을 비우거나(위) 반대로 채운 경우 둘 다 낡는다. 이 축이 낡으면
	// Banner 가 "관측되지 않은 축"을 틀리게 말하고, 그 배너는 모든 도구 응답 꼬리에 붙는다.
	id.Missing = withoutAxis(id.Missing, axisProject)
	if id.ProjectID == "" {
		id.Missing = append(id.Missing, axisProject)
	}

	// 워크트리도 **주입이 이긴다.** 프로젝트 축과 같은 규율이고, 안 넣었다가 같은 사고를 겪었다.
	//
	// ★ 이 패키지가 스스로 푸는 규칙(워크트리 = 자기 cwd)은 **저장소 하위 디렉토리에서 틀린다.**
	// 53c18ba 가 훅 쪽을 `git rev-parse --show-toplevel` 로 바꿨는데 이 계층은 안 바꿨고,
	// 그래서 두 계층이 같은 창에 다른 좌표를 매겼다. 세션 카드의 키가 (머신·워크트리·cc)
	// 3중키라 그 갈림은 가드 하나가 아니라 **카드 자체를 쪼갠다.**
	//
	// 실측(2026-08-04): 같은 cc·같은 머신인데 상하위 경로로 갈린 카드쌍 60건,
	// 남의 워크트리 하위 경로에 있는 카드 80건. session.worktree 에
	// `…/kweiza-cc-plugins` 와 `…/kweiza-cc-plugins/plugins/flightdeck/server` 가 나란히 있다.
	//
	// ★ 여기서 git 을 부르지 않는 이유는 프로젝트 축과 같다 — **같은 판정을 두 자리에 두지 않는다.**
	// `--show-toplevel` 은 이미 진입점(cmd/fd 의 resolveProject)이 푼다. 이 계층은 순수하게 남는다.
	if b.worktree != "" {
		id.Worktree = b.worktree
	} else if id.Worktree != "" {
		id.Warnings = append(id.Warnings,
			"워크트리를 cwd 로 정했다 — 저장소 하위 디렉토리에서 열면 훅의 --show-toplevel 과 갈려 카드가 쪼개진다")
	}

	// 머신 id 도 **주입이 이긴다.** 프로젝트 축과 같은 규율이고 같은 사고를 겪었다.
	//
	// 주입이 없으면 옛 규칙(hostname)으로 떨어지되 **그 사실을 남긴다** — 침묵하면
	// "주입이 끊겼다"와 "원래 그렇다"가 구분되지 않고, 그 침묵이 이번 결함을 오래 살렸다.
	if b.machineID != "" {
		id.MachineID = b.machineID
	} else if id.MachineID != "" {
		id.Warnings = append(id.Warnings,
			"머신 id 를 hostname 으로 정했다 — 진입점이 보관하는 안정 id 와 달라 세션이 갈린다")
	}

	s := &Server{be: be, log: log, now: b.now, id: id, lang: lang.FromEnv(b.getenv)}
	if len(id.Missing) > 0 {
		// 기동 로그에도 남긴다. 배너는 도구를 부른 세션만 보고,
		// 아무도 안 부르면 "왜 조정이 안 되나"에 답할 자리가 로그뿐이다.
		s.log.WarnContext(context.Background(), "세션 정체가 반쪽이다",
			"reason", strings.Join(id.MissingAxes(), ","),
			"project", id.ProjectID, "worktree", clip(id.Worktree, 200))
	} else {
		s.log.InfoContext(context.Background(), "MCP 서버 정체 관측",
			"project", id.ProjectID, "worktree", clip(id.Worktree, 200),
			"cc_session", clip(id.CCSessionID, 64))
	}

	// 기계 축의 처음 값은 서버가 이 기기의 카드에 적을 값이다: 기기 토큰이면 그 토큰의 기기 id(WithDeviceAxis), 아니면 요청의 machine_id
	// 그대로(공용 토큰 · 무인증 - 서버가 요청 값을 적는다). 카드를 한 번도 안 연 프로세스의 캐시 대조도 이 값으로 잰다. 기기 토큰인데 그
	// 기기 id 를 모르면(deviceUnknown) 빈 값 - 재지 않는다(cachedCardMismatch 는 빈 기계 축을 안 맞댄다). 카드를 열면 서버 응답의 값으로
	// 바뀐다(ensureSession).
	s.openedMachine = initialMachine(b.deviceID, b.deviceUnknown, id.MachineID)

	s.conversation, s.convMiss = b.conv, b.convMiss
	if b.conv == nil {
		s.followOff = strings.TrimSpace(b.convOff)
	}

	return s
}

// initialMachine 은 카드를 열기 전 기계 축의 처음 값이다(WithDeviceAxis 의 세 갈래). 순수 함수다.
func initialMachine(deviceID string, deviceUnknown bool, machineID string) string {
	switch {
	case deviceUnknown:
		return ""
	case deviceID != "":
		return deviceID
	}
	return machineID
}

// MachineAxis 는 지금 기계 축(카드를 열었으면 서버가 확정한 값, 아니면 처음 값 - 빈 글이면 재지 않는다)이다(진단 · 진입점 배선 시험용).
func (s *Server) MachineAxis() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.openedMachine
}

// Identity 는 이 서버가 관측한 정체다(진단·시험용).
func (s *Server) Identity() Identity { return s.id }

// Run 은 stdio 위에서 MCP 서버를 돌린다. EOF 면 nil 을 낸다(정상 종료).
func Run(ctx context.Context, be Backend, in io.Reader, out io.Writer, log *slog.Logger) error {
	return New(be, log).Serve(ctx, in, out)
}

// frame 은 읽어 들인 줄 하나다. 오류도 값으로 나른다 —
// 읽기 고루틴에서 던지면 ctx 취소와 경합한다.
type frame struct {
	line []byte
	err  error
}

// Serve 는 프레임을 읽어 처리한다.
//
// 읽기를 고루틴으로 뺀 이유는 ctx 취소다. io.Reader 는 중간에 깨울 수단이 없어
// 본문에서 그대로 읽으면 취소가 EOF 까지 안 먹는다.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false) // 한국어 응답에 < 가 섞이면 사람이 못 읽는다

	frames := make(chan frame)
	go func() {
		defer close(frames)
		r := bufio.NewReaderSize(in, 64<<10)
		for {
			line, err := readLine(r, maxFrameBytes)
			if len(line) > 0 || err == nil {
				select {
				case frames <- frame{line: line}:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					select {
					case frames <- frame{err: err}:
					case <-ctx.Done():
					}
				}
				return
			}
		}
	}()

	s.log.InfoContext(ctx, "MCP stdio 서버 기동", "mode", "stdio", "count", len(tools))
	for {
		select {
		case <-ctx.Done():
			s.log.InfoContext(ctx, "MCP stdio 서버 종료", "reason", ctx.Err().Error())
			return ctx.Err()
		case f, ok := <-frames:
			if !ok {
				s.log.InfoContext(ctx, "MCP stdio 서버 종료", "reason", "EOF")
				return nil
			}
			if f.err != nil {
				s.log.ErrorContext(ctx, "프레임 읽기 실패", "error", f.err.Error())
				return fmt.Errorf("stdin 읽기 실패: %w", f.err)
			}
			if len(strings.TrimSpace(string(f.line))) == 0 {
				continue // 빈 줄은 프레임이 아니다
			}
			resp, respond := s.handle(ctx, f.line)
			if !respond {
				continue
			}
			if err := enc.Encode(resp); err != nil {
				s.log.ErrorContext(ctx, "응답 쓰기 실패", "error", err.Error())
				return fmt.Errorf("stdout 쓰기 실패: %w", err)
			}
		}
	}
}

// readLine 은 줄 하나를 읽는다. bufio.Scanner 를 안 쓰는 이유는 기본 상한(64KiB)이
// 판단 본문에 너무 작고, 넘쳤을 때 **조용히 끊기기** 때문이다.
func readLine(r *bufio.Reader, limit int) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		buf = append(buf, chunk...)
		if len(buf) > limit {
			return nil, fmt.Errorf("프레임이 상한 %d바이트를 넘었다", limit)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return buf, err
	}
}

// handle 은 프레임 하나를 처리한다. respond=false 면 알림이라 응답을 내지 않는다.
func (s *Server) handle(ctx context.Context, line []byte) (rpcResponse, bool) {
	var req rpcRequest
	if err := json.Unmarshal(line, &req); err != nil {
		// ★ 죽지 않는다. 깨진 프레임 하나로 프로세스가 죽으면
		//   그 세션의 조정이 통째로 끊긴다.
		s.log.ErrorContext(ctx, "프레임 파스 실패",
			"error", err.Error(), "count", len(line))
		return errResponse(nullID, CodeParseError, "JSON 파스 실패", err.Error()), true
	}
	if req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
		s.log.ErrorContext(ctx, "규약 위반 프레임",
			"error", fmt.Sprintf("jsonrpc=%q method=%q", clip(req.JSONRPC, 32), clip(req.Method, 64)))
		if req.isNotification() {
			return rpcResponse{}, false
		}
		return errResponse(req.ID, CodeInvalidRequest,
			"jsonrpc 는 \"2.0\" 이어야 하고 method 가 있어야 한다",
			fmt.Sprintf("받은 값: jsonrpc=%q method=%q", clip(req.JSONRPC, 32), clip(req.Method, 64))), true
	}

	switch req.Method {
	case "initialize":
		return okResponse(req.ID, s.initialize(ctx, req.Params)), true

	case "ping":
		return okResponse(req.ID, map[string]any{}), true

	case "tools/list":
		return okResponse(req.ID, map[string]any{"tools": Tools()}), true

	case "tools/call":
		if req.isNotification() {
			// 도구 호출을 알림으로 보내면 결과를 받을 자리가 없다. 실행하지 않는다 —
			// 실행하면 응답 없는 쓰기가 되고, 그러면 원장에 주인 없는 행이 생긴다.
			s.log.WarnContext(ctx, "알림으로 온 도구 호출을 실행하지 않았다", "reason", "id 가 없다")
			return rpcResponse{}, false
		}
		return s.toolsCall(ctx, req.ID, req.Params), true

	default:
		if req.isNotification() {
			// notifications/initialized 등. 응답을 내면 규약 위반이다.
			s.log.InfoContext(ctx, "알림 수신", "mode", clip(req.Method, 64))
			return rpcResponse{}, false
		}
		return errResponse(req.ID, CodeMethodNotFound,
			fmt.Sprintf("메서드 %q 를 모른다", clip(req.Method, 64)),
			"이 서버가 아는 것: initialize · notifications/initialized · ping · tools/list · tools/call"), true
	}
}

func (s *Server) initialize(ctx context.Context, params json.RawMessage) initializeResult {
	var p initializeParams
	if len(params) > 0 {
		if err := json.Unmarshal(params, &p); err != nil {
			// 규약상 initialize 의 params 는 필수지만, 못 읽었다고 끊지 않는다 —
			// 협상 실패는 기본값으로 이어갈 수 있고, 사실은 로그에 남는다.
			s.log.WarnContext(ctx, "initialize params 를 못 읽었다", "error", err.Error())
		}
	}
	proto := NegotiateProtocol(p.ProtocolVersion)
	s.log.InfoContext(ctx, "initialize",
		"mode", proto, "value", clip(p.ClientInfo.Name+"/"+p.ClientInfo.Version, 80))
	return initializeResult{
		ProtocolVersion: proto,
		Capabilities:    capabilities{Tools: toolsCapability{ListChanged: false}},
		ServerInfo:      serverInfo{Name: ServerName, Version: ServerVersion},
		Instructions:    Instructions,
	}
}

func (s *Server) toolsCall(ctx context.Context, id json.RawMessage, params json.RawMessage) rpcResponse {
	var p callParams
	if err := json.Unmarshal(params, &p); err != nil {
		return errResponse(id, CodeInvalidParams, "tools/call params 를 못 읽었다", err.Error())
	}
	if !KnownTool(p.Name) {
		// 이름이 틀린 것은 프레임 수준의 오류다. 그리고 **무엇이 있는지 함께 낸다** —
		// 목록 없이 거절하면 호출자가 같은 실수를 반복한다.
		return errResponse(id, CodeInvalidParams,
			fmt.Sprintf("도구 %q 가 없다", clip(p.Name, 64)),
			"이 서버의 도구: "+strings.Join(ToolNames(), " · "))
	}
	res := s.callTool(ctx, p.Name, p.Arguments)
	for i := range res.Content {
		res.Content[i].Text = s.lang.Text(res.Content[i].Text)
	}
	return okResponse(id, res)
}

// callTool 은 도구 하나를 실행한다. **실패도 여기서 내용으로 낸다**(isError).
func (s *Server) callTool(ctx context.Context, name string, args json.RawMessage) (res toolResult) {
	start := s.now()

	ok, reason := GateTool(name, s.id)
	if !ok {
		s.log.WarnContext(ctx, "도구 거절",
			"mode", name, "reason", reason, "project", s.id.ProjectID)
		return textResult(s.withTail(ctx, RenderRefusal(name, reason,
			"환경 축은 `fd doctor` 가 실제로 잰다. 값을 지어내지 않는다."), tailOpts{}), true)
	}

	// 세션 신호. 도구 호출 자체가 "살아 있다"는 사실이다(설계 §4의 mcp 신호).
	// ★ 이 호출의 (카드, cc) 를 **여기서 한 번** 확정한다. 신호와 아래 모든 쓰기가 그 쌍을 그대로 싣는다(callIdent).
	var call callIdent
	// ★ 이 호출의 덧붙임 줄(카드 옮김 · 따라가기 없음)은 어느 갈래로 끝나든 싣는다 - 세션 열기 실패 · 인자 관문 거절로 끝난 호출이 그 줄을
	// 버리면 「한 번만」 말하는 줄이 영영 사라진다(withCallLines).
	defer func() { res = s.withCallLines(res, call) }()
	if s.canAttribute() {
		var err error
		if call, err = s.ensureSession(ctx); err != nil {
			s.log.ErrorContext(ctx, "세션 열기 실패", "mode", name, "error", err.Error())
			return textResult(s.withTail(ctx, s.errText(name, err), tailOpts{}), true)
		}
		if name == "pick" {
			call.Take = s.readTakeProof(call.CC) // 대화를 정한 바로 그 자리 - 넘겨받기의 방문 번호는 호출 시작의 것이다
		}
		if err := s.be.BeatAs(ctx, call.Session, call.CC, model.SignalMCP, nil); err != nil {
			// 신호 실패는 도구 실패가 아니다. 삼키지 않고 로그에 남기되 진행한다 —
			// 조정의 본체(누가 무엇을 집었나)는 이 신호 없이도 성립한다.
			s.log.WarnContext(ctx, "mcp 신호 기록 실패",
				"session_id", clip(call.Session, 64), "error", err.Error())
		}
	}
	sessionID := call.Session
	// 꼬리(알림 거르기 · 최근 알림)도 이 호출의 카드로 잰다 - 공유 상태(s.sessionID)를 다시 읽으면 쌍 규율 밖이다(callSessionOf).
	ctx = withCallSession(ctx, sessionID)

	// 인자 삼킴 관문 — 도구 호출 계층이 인자 하나를 옆 인자에 통째로 삼켜 보낸 것을 막는다.
	// 근거 전문(원장 39건의 실측과 계층 셋을 가른 재현)은 arg_swallow.go 에 있다.
	//
	// ★ **도구별 핸들러가 아니라 여기다.** 판정의 축이 인자 **이름**이라 도구를 안 가리고,
	//   실제로 두 도구(finish 의 close_reason · note 의 body)에서 같은 모양으로 관측됐다.
	//   핸들러마다 놓으면 아홉째 도구가 생길 때 조용히 빠진다 — 이 저장소가 이미 한 번
	//   당한 부류다(관문을 스킬 축에만 걸어 옆 축에서 재발, eb80be8).
	//
	// ★★ **신호보다는 뒤, 디스패치보다는 앞이다.** 뒤인 이유: 거절당한 호출도 **살아 있는
	//   세션이 낸 것**이라 mcp 신호는 참이다. 여기서 앞당기면 마크업을 못 고치는 세션이
	//   보드에서 침묵하고 사람이 죽었다고 읽는다. GateTool 이 신호보다 앞인 것은 규율이
	//   아니라 강제다 — 그쪽은 정체가 반쪽이라 귀속할 세션 자체가 없다(canAttribute).
	//   앞인 이유: 되돌릴 수 없는 쪽(finish 는 한 트랜잭션, note 는 판단 행)보다 뒤에 서면
	//   관문이 아니라 사후 보고가 된다.
	if ok, reason := judgeArgSwallowed(args); !ok {
		s.log.WarnContext(ctx, "인자 삼킴 거절",
			"mode", name, "session_id", clip(sessionID, 64), "project", s.id.ProjectID)
		return textResult(s.withTail(ctx, RenderRefusal(name, reason, ""), tailOpts{}), true)
	}

	// 인자 원문 관문 - 짝 없는 서로게이트 · 깨진 UTF-8 · 키의 U+0000 은 **풀기 전에** 거절한다(nulesc.CheckDoc, REST 의 요청
	// 풀기와 같은 규칙). 풀기(decodeArgs)가 U+FFFD 로 바꿔 흔적을 지운 뒤 REST 로 넘기면 REST 는 다른 글을 받아 그대로 원장에
	// 남긴다 - REST 의 같은 관문이 다시 볼 바이트가 없다. 자리는 인자 삼킴 관문과 같은 까닭으로 신호 뒤 · 디스패치 앞이다.
	if err := nulesc.CheckDoc(args); err != nil {
		s.log.WarnContext(ctx, "도구 인자 거절",
			"mode", name, "session_id", clip(sessionID, 64), "project", s.id.ProjectID, "error", err.Error())
		return textResult(s.withTail(ctx, RenderRefusal(name, "인자 "+err.Error(),
			"그 글을 올바른 UTF-8 로 고쳐(홀로 선 \\ud800-\\udfff · 깨진 바이트 · 키 안의 U+0000 을 빼고) 다시 불러라 - "+
				"그대로 받으면 U+FFFD 로 바뀌어 다른 글로 남는다."), tailOpts{}), true)
	}

	switch name {
	case "board":
		res = s.toolBoard(ctx, call, args)
	case "pick":
		res = s.toolPick(ctx, call, args)
	case "note":
		res = s.toolNote(ctx, sessionID, args)
	case "add":
		res = s.toolAdd(ctx, sessionID, args)
	case "finish":
		res = s.toolFinish(ctx, call, args)
	case "alloc":
		res = s.toolAlloc(ctx, sessionID, args)
	case "land":
		res = s.toolLand(ctx, sessionID, args)
	case "label":
		res = s.toolLabel(ctx, call, args)
	case "amend":
		res = s.toolAmend(ctx, sessionID, args)
	case "show":
		res = s.toolShow(ctx, sessionID, args)
	default:
		// KnownTool 을 통과했는데 여기 오면 도구 표와 디스패치가 어긋난 것이다.
		res = textResult(fmt.Sprintf("도구 %q 가 표에는 있는데 디스패치에 없다 — 서버 결함이다", clip(name, 64)), true)
	}

	// ★ 꼬리를 안 붙이고 끝난 갈래(쓰기 오류 등)의 첨부 결과는 이 응답에 싣는다 - 남겨 두면 다음 무관한 도구 응답에 붙는다(m7).
	if an, ok := s.be.(AttachNoter); ok {
		if n := an.AttachNote(); n != "" {
			res.Content = append(res.Content, contentBlock{Type: "text", Text: n})
		}
	}
	s.log.InfoContext(ctx, "도구 호출",
		"mode", name, "session_id", clip(sessionID, 64), "project", s.id.ProjectID,
		"status", map[bool]string{true: "error", false: "ok"}[res.IsError],
		"duration", s.now().Sub(start).Seconds())
	return res
}

// withCallLines 는 도구 응답 본문 끝에 이 호출의 덧붙임 줄을 싣는다(callTool 의 모든 갈래가 지난다).
//   - 카드를 옮긴 첫 호출은 그 사실 - 옛 대화의 선점이 옛 카드에 남았다는 것을 모르면 「내 선점이 사라졌다」로 읽는다.
//   - 대화를 못 따라가는 것 - 조용히 두지 않는다. 프로세스에 한 번이고, **실제로 실을 때** 그 한 번을 쓴다(markFollowNoted).
func (s *Server) withCallLines(res toolResult, call callIdent) toolResult {
	if len(res.Content) == 0 {
		return res
	}
	if call.Moved != "" {
		res.Content[0].Text += "\n\n" + convMovedLine(call.Moved, call.Session)
	}
	if call.FollowNote != "" && s.markFollowNoted(call.FollowNote) {
		res.Content[0].Text += "\n\n" + call.FollowNote
	}
	return res
}

// canAttribute 는 이 프로세스가 세션 행을 만들 수 있는지다.
func (s *Server) canAttribute() bool {
	return s.id.CCSessionID != "" && s.id.ProjectID != "" && filepath.IsAbs(s.id.Worktree)
}

// ensureSession 은 이 도구 호출의 (카드, cc) 한 쌍을 확정한다(callIdent).
//
// ★ 매 호출 이 창의 대화를 다시 읽는다(s.conversation - 진입점이 대화 비콘을 읽어 준다). 이 프로세스의 environ 은 /clear · 재개를 넘어
// 기동 때 cc 로 남으므로(drift.go 머리) 따라갈 통로는 훅이 적어 둔 비콘뿐이다. 읽은 cc 가 지금 연 카드의 cc(openedCC)와 같으면 열지 않는다 -
// 매번 열면 git 파생이 도구 호출마다 돌아 첫 명령이 느려진다(그 느림이 기존 도구의 병목 3위였다). 다르면 그 cc 로 카드를 다시 연다(3중키 =
// 기계 · 워크트리 · 새 cc). 비콘이 없거나 못 읽으면 지금 연 카드 그대로다(처음이면 환경 cc).
//
// ★ 대화가 바뀐 것을 확인했는데 새 카드 열기가 실패하면(서버 거절 · 미도달 · 다른 대화의 캐시) **옛 카드로 쓰지 않는다** - convSwitchError 로
// 그 호출을 끝낸다(신호 · 쓰기 0). 확인한 새 대화는 switchingCC 로 남는다: 다음 호출이 비콘까지 못 읽어도 옛 카드로 돌아가지 않고 그 대화를
// 다시 열려 한다(못 열면 또 convSwitchError). 그 카드를 열었거나 비콘이 다른 대화를 다시 보여 줄 때만 풀린다. 옛 카드로 쓰면 새 대화의
// 요청(finish · leave)이 옛 대화의 선점에 적용된다.
//
// s.id 자체는 안 고친다 - s.id 는 뮤텍스 없이 여러 곳에서 읽힌다(callTool · toolBoard · errText · tail 응답 등). 대신 s.sessionID 옆에(같은
// 뮤텍스 아래) openedCC 를 적는다 - 이 둘은 한 쌍이다: 「어느 카드를, 어느 cc 로 열었나」.
func (s *Server) ensureSession(ctx context.Context) (callIdent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cc := s.id.CCSessionID
	if s.sessionID != "" {
		cc = s.openedCC
	}
	if s.switchingCC != "" {
		cc = s.switchingCC
	}
	note := ""
	if s.conversation != nil {
		if now, ok := s.conversation(); ok && strings.TrimSpace(now) != "" {
			cc = strings.TrimSpace(now)
			s.convMisses = 0
			s.switchingCC = "" // 유효한 비콘이 지금 대화를 다시 정했다
		} else {
			s.convMisses++
			if s.convMiss != nil && s.convMisses >= convMissQuorum {
				note = s.followNote(s.convMiss)
			}
		}
	} else if s.followOff != "" {
		note = s.followNote(func() string { return s.followOff })
	}
	if s.sessionID != "" && cc == s.openedCC {
		return callIdent{Session: s.sessionID, CC: s.openedCC, Machine: s.openedMachine, Prior: slices.Clone(s.prior), FollowNote: note}, nil
	}
	prev, prevCC := s.sessionID, s.openedCC

	res, err := s.be.OpenSession(ctx, service.OpenSessionInput{
		Project:     s.id.ProjectID,
		ProjectPath: s.id.ProjectPath,
		MachineID:   s.id.MachineID,
		Hostname:    s.id.Hostname,
		Worktree:    s.id.Worktree,
		CCSessionID: cc,
		Harness:     s.id.Harness,
	})
	// 서버가 죽었어도 이 머신에 캐시된 마지막 세션이 있으면 그 좌표로 진행한다 —
	// 여기서 끊으면 아웃박스에 쌓아야 할 판단까지 함께 죽는다(설계 §7 L1 의 open 처방).
	// **조용히 쓰지 않는다**: 그 세션이 지금 서버에 없을 수도 있다는 사실을 로그에 남기고,
	// 이 호출의 실제 열화 결과는 도구 응답 본문이 배너로 나른다.
	// ★ 캐시는 **이 호출의 좌표(대화 · 워크트리 · 기계) 그대로의 카드**만 쓴다(cachedCardMismatch) - 캐시 자리는 cc 하나로 열쇠를 지어
	// 훅(페이로드의 워크트리)과 이 프로세스가 같은 자리를 쓰므로, cc 만 맞대면 같은 대화가 다른 워크트리에서 연 카드를 받는다. 기계 축은
	// 서버가 확정한 값(openedMachine)이다 - 아직 아무 카드도 안 열었으면 서버가 적을 값(토큰 파일의 기기 id · machine-id)이다. 홈을
	// 동기화한 다른 기기가 같은 대화를 재개해 남긴 캐시 카드를 첫 호출이 받아 그 기기 id 를 이 창의 축으로 삼지 않게.
	if deg, ok := AsDegraded(err); ok && DegradedUsable(deg.Mode) && res.Session.ID != "" {
		if why := cachedCardMismatch(res.Session, cc, s.id.Worktree, s.openedMachine); why != "" {
			err = fmt.Errorf("캐시된 카드 %s 를 쓰지 않는다 - %s", clip(res.Session.ID, 64), why)
		} else {
			s.log.WarnContext(ctx, "캐시된 세션 좌표로 진행한다",
				"session_id", clip(res.Session.ID, 64), "mode", string(deg.Mode), "reason", deg.Reason)
			err = nil
		}
	}
	if err != nil {
		// 실패한 호출도 「대화를 못 따라간다」 후보는 들고 간다 - 그 호출의 오류 응답에 실린다(withCallLines).
		if prev != "" {
			s.switchingCC = cc // 확인한 새 대화를 남긴다 - 다음 호출이 비콘을 못 읽어도 옛 카드로 돌아가지 않는다
			return callIdent{FollowNote: note, Machine: s.openedMachine}, &convSwitchError{from: prevCC, to: cc, cause: err}
		}
		return callIdent{FollowNote: note, Machine: s.openedMachine}, err
	}
	// 그 칸을 안 싣는 응답(옛 서버 · 시험 백엔드)이면 지금 축 그대로다 - 옛 서버는 요청의 machine_id 를 그대로 적는다. 지금 축도 비었으면
	// (기기 id 를 몰라 재지 않던 처음 값) 요청의 machine_id 다.
	machine := strings.TrimSpace(res.Session.MachineID)
	if machine == "" {
		machine = s.openedMachine
	}
	if machine == "" {
		machine = s.id.MachineID
	}
	s.sessionID, s.openedCC, s.openedMachine, s.switchingCC = res.Session.ID, cc, machine, ""
	if prev != "" && prev != res.Session.ID {
		s.prior = rememberPrior(s.prior, prev, res.Session.ID, leftAt(res, s.now()))
	}
	s.log.InfoContext(ctx, "세션 귀속",
		"session_id", res.Session.ID, "project", res.Project.ID,
		"created", res.Created, "branch", res.Branch, "moved_from", clip(prev, 64))
	call := callIdent{Session: res.Session.ID, CC: cc, Machine: machine, Prior: slices.Clone(s.prior), FollowNote: note}
	if prev != "" && prev != res.Session.ID {
		call.Moved = prev
	}
	return call, nil
}

// followNote 는 「대화를 못 따라간다」 한 줄의 후보를 짓는다(s.mu 아래에서 부른다). 이미 응답에 실었으면 · 까닭이 비면 빈 글이다. 표시는
// 여기서 세우지 않는다 - 실제로 응답에 실은 때(markFollowNoted)에만 선다.
func (s *Server) followNote(why func() string) string {
	if s.followNoted {
		return ""
	}
	w := strings.TrimSpace(why())
	if w == "" {
		return ""
	}
	return followOffLine(w)
}

// markFollowNoted 는 「대화를 못 따라간다」 한 줄을 이 응답에 실어도 되는가다 - 프로세스에 한 번, 처음 실은 호출만 참이다(동시 호출 둘이
// 같은 후보를 들고 와도 한쪽만 싣는다).
func (s *Server) markFollowNoted(line string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.followNoted {
		return false
	}
	s.followNoted = true
	s.log.Warn("MCP 가 이 창의 대화를 못 따라간다", "reason", clip(line, 300))
	return true
}

// followOffLine 은 따라가기 없음의 한 줄이다. 순수 함수다.
func followOffLine(why string) string {
	return "이 MCP 는 이 창의 대화를 따라가지 못한다(" + clip(why, 300) + ") - /clear · 재개 뒤에도 처음 대화의 카드로 신호 · 쓰기를 낸다. " +
		"`fd doctor` 로 축을 재라(이 줄은 한 번만 낸다)."
}

// cachedCardMismatch 는 캐시에서 꺼낸 카드를 이 호출이 쓰면 안 되는 까닭이다(쓸 수 있으면 빈 글). 순수 함수다. 대화 · 워크트리가 이 호출의
// 좌표와 같아야 하고, machine 이 있으면(서버가 확정한 이 프로세스의 기기 id - Server.openedMachine) 기계도 같아야 한다 - 빈 cc 의 캐시도
// 거절한다(어느 대화의 카드인지 모른다).
func cachedCardMismatch(sess model.Session, cc, worktree, machine string) string {
	got := strings.TrimSpace(sess.CCSessionID)
	switch {
	case got == "":
		return "캐시가 어느 대화의 카드인지 모른다(cc 없음)"
	case got != cc:
		return "다른 대화(" + clip(got, 64) + ")의 카드다"
	case sess.Worktree != worktree:
		return "다른 워크트리(" + clip(sess.Worktree, 200) + ")의 카드다"
	case machine != "" && sess.MachineID != machine:
		return "다른 기계(" + clip(sess.MachineID, 64) + ")의 카드다"
	}
	return ""
}

// leftAt 은 앞 카드를 떠난 시각이다 - **서버 시각**으로 잰다: 새 대화의 카드를 연 응답의 그 카드 연 시각(Session.OpenedAt). 앞 카드의 마지막
// 신호(보드 응답 - 서버 시각)와 같은 시계라, 서버와 클라이언트가 다른 기계여도 시계 차이가 SplitPrior 의 여유(priorResumeSlack)를 먹지
// 않는다 - 여유는 비동기 훅만 흡수한다. /clear 의 SessionStart 훅이 새 카드를 먼저 열었으면 그 시각이 곧 /clear 순간이다(MCP 의 첫 호출
// 시각보다 앞이다). 그 칸이 빈 응답(옛 서버 · 시험 백엔드)이면 이 프로세스의 시계 now 다. 순수 함수다.
//
// ★ 새 대화의 카드가 오래전에 열려 있던 것(닫히지 않은 옛 대화를 `--resume` 했다)이면 이 시각은 이르다 - 그러면 앞 카드가 그 뒤 받은 신호로
// 쌍둥이(⚠)로 간다. 쌍둥이 줄은 두 갈래를 다 말하니 안전한 쪽이다(회수를 권하지 않는다).
func leftAt(res service.SessionResult, now time.Time) time.Time {
	if !res.Session.OpenedAt.IsZero() {
		return res.Session.OpenedAt
	}
	return now
}

// rememberPrior 는 앞 카드 목록에 prev 를 떠난 시각 left 와 함께 더한다(cur · 이미 있는 것은 빼고, 상한을 넘으면 오래된 것부터 잊는다).
// 순수 함수다. 새 조각을 돌려준다 - 호출들이 들고 있는 사본(callIdent.Prior)을 건드리지 않는다.
func rememberPrior(prior []PriorCard, prev, cur string, left time.Time) []PriorCard {
	out := make([]PriorCard, 0, len(prior)+1)
	for _, p := range prior {
		if p.ID != prev && p.ID != cur {
			out = append(out, p)
		}
	}
	out = append(out, PriorCard{ID: prev, Left: left})
	if len(out) > priorCardsMax {
		out = out[len(out)-priorCardsMax:]
	}
	return out
}

// convMovedLine 은 대화를 따라 카드를 옮긴 첫 호출의 한 줄이다. 순수 함수다.
//
// ★ 옛 카드에 선점이 있는지 이 계층은 모른다(옮길 때 원장을 다시 읽지 않는다) - 「있으면 거기 남았다」로만 말한다.
//
// ★ 이 MCP 프로세스는 창 하나에 하나라 그 창의 서브에이전트도 함께 쓴다. 요청에는 어느 대화 · 작업자의 호출인지가 실려 오지 않으므로(설계
// 「남은 불확실」), /clear 앞에 띄워 아직 도는 작업자의 fd 호출도 이 뒤로는 새 카드로 간다 - 그 작업자가 앞 대화에서 집은 선점은 새 카드의
// 것이 아니라 finish · leave 가 거절된다(안전 쪽). 그 사실을 이 줄이 함께 말한다.
func convMovedLine(from, to string) string {
	return "이 창의 대화가 바뀌어(/clear · 재개) MCP 도 새 대화의 카드 " + clip(to, 64) + "(으)로 옮겼다 - 옛 대화가 든 선점이 있으면 그것은 " +
		"옛 카드 " + clip(from, 64) + " 에 남았다(보드의 「이 창의 앞 대화 카드」 줄). /clear 앞에 띄운 작업자가 아직 돌면 그 fd 호출도 이제 새 " +
		"카드로 가 앞 대화의 선점을 끝내지 못한다 - 작업자가 끝난 뒤 /clear 하라."
}

// ─────────────────────────────────────────────────────────────────────────────
// 도구
// ─────────────────────────────────────────────────────────────────────────────

// target 은 이 호출이 쓸 프로젝트다 — `project` 인자가 있으면 그것, 없으면 이 세션의 것.
//
// ★ **여기서 검증하지 않는다.** 명부는 원장에 있고 이 계층은 원장을 안 본다. 아는 이름
// 목록의 사본을 여기 두면 그것이 곧 표류하고, 표류한 관문은 오타를 통과시키거나 멀쩡한
// 이름을 막는다 — 둘 다 조용하다. 검증은 서비스 진입점 하나가 한다
// (service.GateTargetProject) — MCP·REST·CLI 세 표면이 같은 관문을 지나는 자리다.
//
// ★ 그래서 이 함수는 **고르기만** 한다. 거절 문면·명부 열거·「워크스페이스가 아니다」
// 갈래는 전부 그 관문이 낸다.
func (s *Server) target(explicit string) string {
	if p := strings.TrimSpace(explicit); p != "" {
		return p
	}
	return s.id.ProjectID
}

func (s *Server) toolBoard(ctx context.Context, call callIdent, raw json.RawMessage) toolResult {
	sessionID := call.Session
	var a boardArgs
	if err := decodeArgs(raw, &a); err != nil {
		return textResult(s.withTail(ctx, s.errText("board", err), tailOpts{}), true)
	}
	// ★ IncludeNotes 는 detail 과 무관하게 항상 참이다. 꼬리의 알림 축이 이 응답에서 오고,
	//   따로 부르면 같은 보드를 두 번 파생하게 된다(git 을 두 번 훑는다).
	//   기본(brief) 표시에는 이 필드가 안 실리므로 출력은 그대로다 — boardBriefFoot 이 그 증거다.
	view, err := s.be.Board(ctx, s.target(a.Project), service.BoardOptions{
		Self:         sessionID,
		IncludeQueue: true,
		IncludeNotes: true,
		Workspace:    a.Workspace,
	})
	notice := ""
	if deg, ok := AsDegraded(err); ok && DegradedUsable(deg.Mode) {
		notice, err = RenderDegraded(deg), nil
	}
	if err != nil {
		if r, ok := s.degradedResult(ctx, "board", err); ok {
			return r
		}
		return textResult(s.withTail(ctx, s.errText("board", err), tailOpts{}), true)
	}

	// 겹침은 여기서 **실제로** 읽었다. 내 경로 대 남의 경로다.
	var mine []string
	for _, c := range view.Sessions {
		if c.View.Session.ID == sessionID {
			mine = c.View.Paths
		}
	}
	// cc_session_id 표류를 여기서 본다 — 보드가 그 증상(카드 여러 장)이 실제로 보이는 자리다.
	// 새 파생도 새 왕복도 없다: 살아 있는 세션의 좌표는 이 응답에 이미 실려 있다.
	// 꼬리가 아니라 notice 에 싣는 이유는 꼬리가 **모든 도구 응답**에 붙기 때문이다 —
	// 그러려면 도구 호출마다 보드를 파생해야 하고, 그 비용은 이미 한 번 문제가 됐다
	// (RecentNotes 주석). 증상이 보이는 자리에서만 말한다.
	//
	// ★★ 기준점은 s.id 가 **아니다.** s.id.CCSessionID 는 exec 때 주입된 뒤 안 바뀌는 값이고,
	// 카드는 비콘의 cc 로 열린다(ensureSession) — /clear 뒤에는 그 둘이 **정상적으로** 다르다.
	// s.id 로 재면 방금 수리에 성공한 자기 카드를 자기가 표류로 고발한다.
	// ★ 이 프로세스가 대화를 따라 떠나 온 카드(call.Prior)는 쌍둥이에서 빼 따로 말한다(SplitPrior) - 이 창의 앞 대화 카드라는 것을 이 계층이
	// 확실히 안다. 남는 쌍둥이만 ⚠ 배너다.
	self := s.openedIdentity(call)
	prior, twins := SplitPrior(DriftedTwins(self, liveIdentitiesOf(view.Sessions)), call.Prior)
	for _, d := range []string{RenderPriorCards(prior, s.target(a.Project)), RenderDrift(twins, self.SessionID, self.CCSessionID)} {
		if d == "" {
			continue
		}
		if notice != "" {
			notice += "\n"
		}
		notice += d
	}

	notes := append(append([]model.Judgment(nil), view.Asks...), view.Blocked...)
	// 겹침은 pick · amend 와 같은 판정(judge.OverlapsWithLive)이고, 같은 일의 갈래 표지의 재료는 서버가 카드에 실어 보낸 ClaimRefs 다
	// (열람 범위를 건 뒤, 변환은 service.LiveSessionsOf 하나). 옛 서버 응답이면 재료가 없어 표지만 빠지고 겹침은 같다.
	tail := s.tail(ctx, tailOpts{
		// self 는 위에서 이미 구한 openedIdentity 다 — 이 프로세스가 **실제로 연 카드**의
		// 좌표라, 표류 배너가 쓰는 것과 같은 기준점이다. 둘이 갈리면 배너는 "갈렸다"고
		// 하는데 겹침은 형제를 못 빼는 상태가 된다.
		overlap: OverlapTail{
			Overlaps: judge.OverlapsWithLive(mine, service.LiveSessionsOf(view.Sessions, view.SiblingLive), sessionID, self.CCSessionID, nil),
			Observed: true,
			Unread:   cardPathsUnread(view.Failures),
			Basis:    CardsObsBasis(view.Sessions),
		},
		notes:    notes,
		haveNote: true,
		notify:   view.Notify,
	})
	if sessionID == "" {
		tail = s.tail(ctx, tailOpts{
			overlap:  OverlapTail{Note: "내 세션이 없어 '내 경로'가 없다 — 겹침을 계산할 좌표가 없다"},
			notes:    notes,
			haveNote: true,
			notify:   view.Notify,
		})
	}
	return textResult(RenderBoard(view, BoardRenderOptions{
		Self: sessionID, Detail: a.Detail, Now: s.now(), Tail: tail, Notice: notice,
	}), false)
}

// openedIdentity 는 표류 판정의 기준점이다 — 이 호출이 **시작 때 확정한 카드와 cc**(callIdent)의 좌표다.
//
// ★ s.sessionID · s.openedCC 를 다시 읽지 않는다. 그 사이 다른 호출이 대화를 따라 카드를 옮겼으면 "응답이 self 로 표시한 카드"와 "표류
// 판정이 자기라고 본 카드"가 갈린다.
//
// ★ 세션을 안 연 호출(canAttribute 가 거짓)은 기계 축이 비어 DriftedTwins 가 nil 이다 - 기준이 될 카드가 없으니 쌍둥이를 재지 않는다.
func (s *Server) openedIdentity(call callIdent) LiveIdentity {
	cc := call.CC
	if cc == "" {
		cc = s.id.CCSessionID
	}
	// 기계 축은 그 카드의 서버 확정 machine_id 다(call.Machine - Server.openedMachine 의 ★, ensureSession 이 모든 갈래에서 채운다). 보드의
	// 카드 좌표(liveIdentitiesOf)도 서버가 적은 값이라 같은 축끼리 맞댄다.
	return LiveIdentity{
		SessionID: call.Session, MachineID: call.Machine,
		Worktree: s.id.Worktree, CCSessionID: cc,
	}
}

// liveIdentitiesOf 는 표류 판정에 필요한 좌표만 뽑는다.
func liveIdentitiesOf(cards []service.SessionCard) []LiveIdentity {
	out := make([]LiveIdentity, 0, len(cards))
	for _, c := range cards {
		out = append(out, LiveIdentity{
			SessionID:   c.View.Session.ID,
			MachineID:   c.View.Session.MachineID,
			Worktree:    c.View.Session.Worktree,
			CCSessionID: c.View.Session.CCSessionID,
			Claims:      c.View.Claims,
			LastSignal:  lastSignal(c, time.Time{}),
		})
	}
	return out
}

func (s *Server) toolPick(ctx context.Context, call callIdent, raw json.RawMessage) toolResult {
	sessionID := call.Session
	var a pickArgs
	if err := decodeArgs(raw, &a); err != nil {
		return textResult(s.withTail(ctx, s.errText("pick", err), tailOpts{}), true)
	}
	// ★ 넘겨받기(take)는 **다른 갈래보다 먼저** 거른다. 뒤에 두면 item_id 없는 take 가 추천으로, leave 와 함께 온 take 가 반납으로 내려가
	//   요청하지 않은 일을 한다. 항목 하나를 지목한 take 만 전용 경로로 간다(toolTake).
	if a.Take {
		return s.toolTake(ctx, call, a)
	}
	// ★ 회수는 이 서버가 하지 않는다. 설계 §4: "회수는 사람만, 사유 필수,
	//   근거를 여섯 축으로 나란히 보여준 뒤에." 인자를 조용히 무시하면
	//   에이전트가 회수됐다고 믿고 남의 작업 위에서 일한다.
	//
	//   ★ 여섯째(종료 선언)는 세션이 아니라 **항목**을 묻는다 — 이 항목을 닫으려다
	//   롤백된 finish 가 원장에 있나. 다섯 축이 전부 "저 세션은 떠났다"로 옳았는데도
	//   회수가 사고가 된 실측이 그 축을 낳았다(2026-08-04~05, 같은 모양 넷).
	if strings.TrimSpace(a.StealReason) != "" {
		return textResult(s.withTail(ctx, RenderRefusal("pick",
			"steal_reason 이 왔지만 이 서버는 선점을 회수하지 않는다",
			"회수는 사람만 한다 — 마지막 신호 종류·나이, 발자국 경로 수, 원격 마지막 커밋 시각, "+
				"미푸시 커밋 수, 마지막 판단, 그리고 그 항목의 종료 선언 여섯 축을 나란히 본 뒤에야 한다(설계 §4). "+
				"하나의 신호로 판정해 두 번 틀렸다. 지금 할 수 있는 것: note(kind=ask) 로 점유자에게 묻거나, "+
				"서버 보드 「진행」 화면의 「회수」(사유 필수)를 쓴다.\n"+
				"이 창의 앞 대화(/clear · 재개 전)가 쥔 선점이면 steal_reason 대신 take: true 로 넘겨받는다."), tailOpts{}), true)
	}
	// ★ 반납은 **집기 앞**에서 갈린다. 뒤에 두면 leave 와 item_id 가 함께 온 호출이
	//   먼저 집고 나서 놓는 꼴이 되고, 그러면 "놓으려던 것"과 "방금 집은 것"이 같은
	//   id 로 겹쳐 원장에 선점 한 쌍이 헛으로 남는다.
	//
	//   land 의 leave 와 같은 이름인 것은 같은 판정이기 때문이다 — 자기가 빠지는 축.
	//   회수 축(steal_reason)은 위에서 이미 거절됐으므로 여기 오는 것은 전부 자기 것이다.
	if strings.TrimSpace(a.Leave) != "" {
		if len(a.ItemIDs) > 0 {
			return textResult(s.withTail(ctx, RenderRefusal("pick",
				"leave 와 item_ids 를 함께 줬다",
				"반납은 전부 아니면 하나다 — 내가 쥔 전부를 놓으려면 leave 만, "+
					"하나만 놓으려면 item_id 와 함께 줘라."), tailOpts{}), true)
		}
		res, err := s.be.LeaveClaim(ctx, service.LeaveInput{
			Project: s.target(a.Project), SessionID: sessionID, SessionCC: call.CC,
			ItemID: strings.TrimSpace(a.ItemID), Reason: strings.TrimSpace(a.Leave),
		})
		if err != nil {
			if r, ok := s.degradedResult(ctx, "pick", err); ok {
				return r
			}
			return textResult(s.withTail(ctx, s.errText("pick", err), tailOpts{}), true)
		}
		return textResult(s.withTail(ctx, RenderLeave(res), tailOpts{}), false)
	}
	// ★ 둘을 동시에 주면 합치거나 한쪽을 우선하지 않고 거절한다. 어느 쪽을
	//   골라도 "무엇을 집었는가"가 호출자의 의도가 아니라 서버의 임의 선택이
	//   되고, 그것이 이 도구가 지키려는 사실 그 자체를 흐린다.
	if strings.TrimSpace(a.ItemID) != "" && len(a.ItemIDs) > 0 {
		return textResult(s.withTail(ctx, RenderRefusal("pick",
			"item_id 와 item_ids 를 함께 줬다",
			"둘 중 하나만 써라 — 하나면 item_id, 묶음이면 item_ids 에 선두부터 순서대로."), tailOpts{}), true)
	}

	res, err := s.be.Pick(ctx, service.PickInput{
		Project: s.target(a.Project), SessionID: sessionID, SessionCC: call.CC,
		ItemID: strings.TrimSpace(a.ItemID), ItemIDs: a.ItemIDs,
		Workspace: a.Workspace,
	})
	// 추천(item_id 없음)은 읽기라 캐시 처방이 온다. 값을 버리지 않고 배너와 함께 낸다 —
	// 다만 **선점은 아무것도 안 됐다**는 사실을 그 배너가 말한다(선점의 처방은 거절이다).
	notice := ""
	if deg, ok := AsDegraded(err); ok && DegradedUsable(deg.Mode) {
		notice, err = RenderDegraded(deg)+"\n\n", nil
	}
	if err != nil {
		if r, ok := s.degradedResult(ctx, "pick", err); ok {
			return r
		}
		return textResult(s.withTail(ctx, s.errText("pick", err), tailOpts{}), true)
	}
	return s.pickResultText(ctx, a.ItemIDs, res, notice)
}

// pickResultText 는 선점 응답 하나(지정 · 묶음 pick, 넘겨받기)의 렌더 · 꼬리 · 대조다 - toolPick 과 toolTake 가 이 하나를 지난다(표지가 하나
// 늘 때 한쪽만 고치지 않게). sent 는 요청이 지목한 항목(묶음 · 넘겨받기)이고, 지정 pick 하나면 비었다.
func (s *Server) pickResultText(ctx context.Context, sent []string, res service.PickResult, notice string) toolResult {
	// 겹침 몫은 PickOverlapTail 이 짓는다(CLI fd pick 과 같은 함수).
	tail := s.tail(ctx, tailOpts{overlap: PickOverlapTail(res)})
	// ★ **보낸 것과 돌아온 것을 대조한다.** 이 자리가 요청(sent)과 응답(res)을
	// 둘 다 보는 유일한 지점이다 — 백엔드가 in-process 서비스든 원격 서버를 치는
	// cmd/fd 프록시든 똑같이 지난다.
	//
	// 안 하면: item_ids 를 모르는 구서버가 선두만 집고 200 을 내는데(양쪽 api_version
	// 이 "1" 이라 SkewBanner 는 안 뜬다) 이 도구는 그걸 성공으로 렌더한다. 세션은
	// 안 쥔 항목을 쥐었다고 믿고 남의 작업 위에서 일한다 — 선점이 막으려는 사고 그 자체다.
	//
	// isError=true 로 낸다. 본문은 그대로 실어 보낸다 — 선두는 실제로 집혔을 수 있고
	// 그 브랜치·워크트리 명령을 지우면 성공한 절반까지 함께 버리는 셈이 된다.
	if missing := judge.UnaccountedIDs(sent, res.AccountedIDs()); len(missing) > 0 {
		// 회계 경고는 **본문의 끝**이다 — 꼬리가 아니다. 그래서 본문 쪽에 이어 붙인 뒤
		// joinTail 에 넘긴다. 앞선 판은 여기서 꼬리를 손으로 이으면서 개행을 하나만
		// 적었고, 그것이 맞았던 것은 RenderBundleUnaccounted 가 개행으로 끝났기 때문이다.
		return textResult(joinTail(
			notice+RenderPick(res, s.now())+"\n\n"+RenderBundleUnaccounted(missing), tail), true)
	}
	return textResult(joinTail(notice+RenderPick(res, s.now()), tail), false)
}

// toolTake 는 pick(take: true)다: 이 창의 앞 대화가 쥔 선점 하나를 넘겨받는다. 항목 하나를 지목하지 않았거나 다른 갈래(묶음 · 반납 · 회수
// 사유)와 섞이면 백엔드를 부르지 않고 거절한다(judge.TakeOneItem). 렌더 · 꼬리는 지정 pick 과 같은 함수다.
func (s *Server) toolTake(ctx context.Context, call callIdent, a pickArgs) toolResult {
	item := strings.TrimSpace(a.ItemID)
	// 워크스페이스 추천(workspace: true)도 섞지 않는다 - 넘겨받기에는 다른 뜻이 없어 조용히 버리면 「섞지 않는다」 규칙과 어긋난다.
	if item == "" || len(a.ItemIDs) > 0 || strings.TrimSpace(a.Leave) != "" || strings.TrimSpace(a.StealReason) != "" || a.Workspace {
		return textResult(s.withTail(ctx, RenderRefusal("pick", judge.TakeOneItem,
			"item_id 하나와 take: true 만 줘라."), tailOpts{}), true)
	}
	in := service.TakeInput{Project: s.target(a.Project), SessionID: call.Session, SessionCC: call.CC, ItemID: item}
	if p := call.Take; p != nil {
		if p.Why != "" {
			reason, guidance := judge.TakeNoProof(p.Why, in.Project, item)
			return textResult(s.withTail(ctx, RenderRefusal("pick", reason, guidance), tailOpts{}), true)
		}
		in.Window, in.Visit = p.Window, p.Visit
	}
	res, err := s.be.Take(ctx, in)
	if err != nil {
		if r, ok := s.degradedResult(ctx, "pick", err); ok {
			return r
		}
		return textResult(s.withTail(ctx, s.errText("pick", err), tailOpts{}), true)
	}
	return s.pickResultText(ctx, []string{item}, res, "")
}

func (s *Server) toolNote(ctx context.Context, sessionID string, raw json.RawMessage) toolResult {
	var a noteArgs
	if err := decodeArgs(raw, &a); err != nil {
		return textResult(s.withTail(ctx, s.errText("note", err), tailOpts{}), true)
	}
	res, err := s.be.Note(ctx, service.NoteInput{
		Project: s.id.ProjectID, SessionID: sessionID,
		Kind:  model.JudgmentKind(strings.TrimSpace(a.Kind)),
		Title: a.Title, Body: a.Body, ItemID: strings.TrimSpace(a.ItemID),
		ItemProject: strings.TrimSpace(a.ItemProject),
		Supersedes:  strings.TrimSpace(a.Supersedes),
	})
	if err != nil {
		if r, ok := s.degradedResult(ctx, "note", err); ok {
			return r
		}
		return textResult(s.withTail(ctx, s.errText("note", err), tailOpts{}), true)
	}
	return textResult(s.withTail(ctx, RenderNote(res), tailOpts{}), false)
}

func (s *Server) toolAdd(ctx context.Context, sessionID string, raw json.RawMessage) toolResult {
	var a addArgs
	if err := decodeArgs(raw, &a); err != nil {
		return textResult(s.withTail(ctx, s.errText("add", err), tailOpts{}), true)
	}
	parent := toParent(a.Parent)
	it, err := s.be.AddItem(ctx, service.AddItemInput{
		Project: s.target(a.Project), SessionID: sessionID,
		ID: strings.TrimSpace(a.ID), Title: a.Title, Body: a.Body,
		Paths: a.Paths, Labels: a.Labels, After: toAfter(a.After), Parent: parent,
		Card: cardOf(a.Decision, a.Lines),
	})
	// 같은 키의 재생(값과 표식이 함께 온다)은 첫 응답 본문으로 부모 확인 · 폈다를 낸다 - 표식만 내면 첫 201 에 부모가 없었어도 확인 없이
	// 성공으로 접힌다. 표식(재생 사실)은 본문 앞에 싣는다.
	notice := ""
	if deg, ok := AsDegraded(err); ok && DegradedUsable(deg.Mode) && it.ID != "" {
		notice, err = RenderDegraded(deg)+"\n\n", nil
	}
	if err != nil {
		if r, ok := s.degradedResult(ctx, "add", err); ok {
			return r
		}
		return textResult(s.withTail(ctx, s.errText("add", err), tailOpts{}), true)
	}
	// ★ 부모 미확인은 isError 가 아니다 - 카드는 생겼다. 실패로 내면 세션이 같은 add 를 다시 불러 중복 거절을 받는다(줄이 재조회를 말한다).
	return textResult(s.withTail(ctx, notice+RenderAdd(it)+ParentUnconfirmedLine(s.id.ProjectID, parent, it.Item), tailOpts{}), false)
}

func (s *Server) toolFinish(ctx context.Context, call callIdent, raw json.RawMessage) toolResult {
	var a finishArgs
	if err := decodeArgs(raw, &a); err != nil {
		return textResult(s.withTail(ctx, s.errText("finish", err), tailOpts{}), true)
	}
	// ★ body 누락을 **여기서 막지 않는다.** 판정은 service.JudgeFinish 하나뿐이고,
	//   그것이 무엇을 적어야 하는지(넷)를 처방으로 함께 낸다. 여기서 미리 "필수 인자 누락"
	//   으로 끊으면 그 처방이 사라지고, 이 도구가 지키려는 것이 통째로 없어진다.
	//
	// ★★ **후속 도착만은 여기서 막는다 — 안쪽에서는 원리적으로 못 본다.** followups 키가
	//    왔는데 0건으로 해석됐으면 그것은 뜻이 없거나 전송 계층이 값을 흘린 자국이다.
	//    안쪽 홉(cmd/fd/wire.go)이 `omitempty` 로 빈 목록을 키째 지우므로 REST 핸들러는
	//    "안 보냈다"와 "비워 보냈다"를 이미 구분할 수 없다. 근거 전문은 followups_arrival.go 에 있다.
	//
	// ★ **처방을 안 붙인다(service.FollowupsGuidance 를 재사용하지 않는다).** 그 문구는
	//    judgeMissingFollowups 전용이고 마지막 문장이 "이 관문은 **한 번만** 막는다 —
	//    그대로 다시 불러라"다. 이 관문은 **매번** 막으므로 그 말을 따르면 무한히 거절당한다
	//    (문구 하나로 "관문이 벽이 된다"에 도달하는 경로다). 그 문구의 "위에 이름이 나온
	//    항목들"도 여기서는 가리킬 목록이 없다. 사유 자체가 이미 복구 경로 셋을 담는다.
	if ok, reason := judgeFollowupsArrived(raw, len(a.Followups)); !ok {
		return textResult(s.withTail(ctx, RenderRefusal("finish", reason, ""), tailOpts{}), true)
	}
	fs := make([]service.FollowupInput, 0, len(a.Followups))
	for _, f := range a.Followups {
		fs = append(fs, service.FollowupInput{
			ID: strings.TrimSpace(f.ID), Title: f.Title, Body: f.Body,
			Paths: f.Paths, Labels: f.Labels, After: toAfter(f.After),
			Project: strings.TrimSpace(f.Project),
			Card:    cardOf(f.Decision, f.Lines),
		})
	}
	res, err := s.be.Finish(ctx, service.FinishInput{
		Project: s.target(a.Project), SessionID: call.Session, SessionCC: call.CC,
		ItemID:  strings.TrimSpace(a.ItemID),
		Outcome: model.ItemState(strings.TrimSpace(a.Outcome)),
		Title:   a.Title, Body: a.Body, CloseReason: a.CloseReason,
		Followups: fs,
	})
	if err != nil {
		if r, ok := s.degradedResult(ctx, "finish", err); ok {
			return r
		}
		return textResult(s.withTail(ctx, s.errText("finish", err), tailOpts{}), true)
	}
	return textResult(s.withTail(ctx, RenderFinish(res), tailOpts{}), false)
}

func (s *Server) toolAlloc(ctx context.Context, sessionID string, raw json.RawMessage) toolResult {
	var a allocArgs
	if err := decodeArgs(raw, &a); err != nil {
		return textResult(s.withTail(ctx, s.errText("alloc", err), tailOpts{}), true)
	}
	name := strings.TrimSpace(a.CounterName)
	n, err := s.be.Alloc(ctx, s.id.ProjectID, name)
	if err != nil {
		if r, ok := s.degradedResult(ctx, "alloc", err); ok {
			return r
		}
		return textResult(s.withTail(ctx, s.errText("alloc", err), tailOpts{}), true)
	}
	_ = sessionID // 발번의 원장 행은 프로젝트 귀속이다(service 가 그렇게 남긴다)
	return textResult(s.withTail(ctx, RenderAlloc(name, n), tailOpts{}), false)
}

// toolLand 는 랜딩 줄 하나를 다룬다 — 인자가 무엇을 채웠는지로 동작을 고른다
// (줄 서기/내 자리 · result=보고+반납 · leave=이탈). release 는 동작이 아니라 거절 사유다.
func (s *Server) toolLand(ctx context.Context, sessionID string, raw json.RawMessage) toolResult {
	var a landArgs
	if err := decodeArgs(raw, &a); err != nil {
		return textResult(s.withTail(ctx, s.errText("land", err), tailOpts{}), true)
	}

	// ★ 회수는 이 서버가 하지 않는다 — pick 의 steal_reason 거절과 **같은 판정, 같은 문장 틀**이다.
	//   한 서버가 선점 회수는 거절하고 레인 회수는 허용하면 그 거절 문구가 화면에서 거짓이 된다.
	//
	//   ★ **축 목록만 갈린다.** pick 은 여섯이고 여기는 다섯이다 — 여섯째(종료 선언)는
	//   항목에 붙는 사실인데 이쪽의 회수 대상은 줄 행이라 그 축이 존재하지 않는다(설계 §4).
	//   수를 맞추면 이 응답이 없는 축을 보라고 말하게 된다. 그 갈림은 표류가 아니라
	//   대상이 다르다는 사실이고, reclaim_axes_test.go 가 양쪽을 각각 잠근다.
	if strings.TrimSpace(a.Release) != "" {
		return textResult(s.withTail(ctx, RenderRefusal("land",
			"release 가 왔지만 이 서버는 레인을 회수하지 않는다",
			"회수는 사람만 한다 — 마지막 신호 종류·나이, 발자국 경로 수, 원격 마지막 커밋 시각, "+
				"미푸시 커밋 수, 마지막 판단 다섯 축을 나란히 본 뒤에야 한다(설계 §4). "+
				"지금 할 수 있는 것: note(kind=ask) 로 점유자에게 묻거나, "+
				"`fd lane release --row <id> --reason \"...\"` 를 쓴다."), tailOpts{}), true)
	}

	result := strings.TrimSpace(a.Result)
	leave := strings.TrimSpace(a.Leave)

	// ★ resources 는 줄 서기(acquire)에만 성립한다 — 보고·이탈은 줄 행 전체(all-or-nothing 의
	// 짝)에 걸리는 동작이라 자원 인자를 받을 자리가 없다. 조용히 버리면 세션은 "resources 로
	// 준 자원만 반납/이탈했다"고 믿는데, 실제로는 행에 묶인 자원 집합 전부가 한 번에 움직인다
	// (service.LandReport·LandLeave 가 행의 Resources 를 그대로 훑는다) — 그 믿음의 어긋남이
	// 조용한 오반납이다. 그래서 다른 두 갈래(result·leave 동시 입력, release)와 같은 자리에서
	// 거절한다.
	if (result != "" || leave != "") && len(a.Resources) > 0 {
		return textResult(s.withTail(ctx, RenderRefusal("land",
			"resources 는 줄 서기(acquire)에만 성립한다 — 보고·이탈은 네 줄 행 전체에 걸린다",
			"반납·이탈은 행의 자원 집합 전부가 한 번에 움직인다(all-or-nothing 의 짝)."), tailOpts{}), true)
	}

	var res service.LandResult
	var err error
	switch {
	case result != "" && leave != "":
		// 둘 다 채운 것은 서버가 조용히 하나를 고를 일이 아니다 — 보고와 이탈은 다른 원장 결과다.
		return textResult(s.withTail(ctx, RenderRefusal("land",
			"result 와 leave 를 함께 줬다 — 보고와 이탈은 다른 동작이다",
			"한 번에 하나만 해라: 레인을 반납하려면 result, 줄에서 완전히 빠지려면 leave."), tailOpts{}), true)
	case result != "":
		res, err = s.be.LandReport(ctx, service.LandReportInput{
			Project: s.target(a.Project), SessionID: sessionID,
			Kind: model.LandingLeftKind(result), Detail: a.Detail,
		})
	case leave != "":
		res, err = s.be.LandLeave(ctx, service.LandLeaveInput{
			Project: s.target(a.Project), SessionID: sessionID, Detail: leave,
		})
	default:
		res, err = s.be.Land(ctx, service.LandInput{
			Project: s.target(a.Project), SessionID: sessionID, Resources: a.Resources,
		})
	}
	if err != nil {
		if r, ok := s.degradedResult(ctx, "land", err); ok {
			return r
		}
		return textResult(s.withTail(ctx, s.errText("land", err), tailOpts{}), true)
	}
	return textResult(s.withTail(ctx, RenderLand(res, s.now()), tailOpts{}), false)
}

// toolLabel 은 이미 있는 항목의 꼬리표를 고친다.
//
// ★ 고칠 수 있는 축은 **꼬리표 하나뿐**이다 — 일반 amend 가 아니다(설계 §11).
func (s *Server) toolLabel(ctx context.Context, call callIdent, raw json.RawMessage) toolResult {
	var a labelArgs
	if err := decodeArgs(raw, &a); err != nil {
		return textResult(s.withTail(ctx, s.errText("label", err), tailOpts{}), true)
	}
	res, err := s.be.SetLabels(ctx, service.LabelInput{
		Project: s.target(a.Project), SessionID: call.Session, SessionCC: call.CC,
		ItemID: strings.TrimSpace(a.ItemID), Add: a.Add, Rm: a.Rm,
	})
	if err != nil {
		if r, ok := s.degradedResult(ctx, "label", err); ok {
			return r
		}
		return textResult(s.withTail(ctx, s.errText("label", err), tailOpts{}), true)
	}
	return textResult(s.withTail(ctx, RenderLabel(res), tailOpts{}), false)
}

// toolAmend 는 항목의 제목·본문·경로를 고친다.
//
// 축 셋으로 못박혀 있다 — 꼬리표는 label 이고, 선행과 상태는 이 동사가 안 고친다.
func (s *Server) toolAmend(ctx context.Context, sessionID string, raw json.RawMessage) toolResult {
	var a amendArgs
	if err := decodeArgs(raw, &a); err != nil {
		return textResult(s.withTail(ctx, s.errText("amend", err), tailOpts{}), true)
	}
	res, err := s.be.AmendItem(ctx, service.AmendInput{
		Project: s.target(a.Project), SessionID: sessionID,
		ItemID: strings.TrimSpace(a.ItemID),
		Title:  a.Title, Body: a.Body, Paths: a.Paths,
		Reason: a.Reason, Card: cardOf(a.Decision, a.Lines),
	})
	if err != nil {
		if r, ok := s.degradedResult(ctx, "amend", err); ok {
			return r
		}
		return textResult(s.withTail(ctx, s.errText("amend", err), tailOpts{}), true)
	}
	// 겹침 몫(다섯 상태)은 AmendOverlapTail 이 가른다(CLI fd amend 와 같은 함수).
	tail := tailOpts{overlap: AmendOverlapTail(res)}
	return textResult(s.withTail(ctx, RenderAmend(res), tail), false)
}

// toAfter 는 인자의 선행 조건을 도메인 타입으로 옮긴다.
// 셋 중 정확히 하나인지의 판정은 store.ValidateAfter 가 한다 — 여기서 흉내 내지 않는다.
// toParent 는 add 의 parent 를 좌표로 옮긴다(nil 이면 부모 없음). 다듬지 않는다 - toAfter 와 달리 공백 품은 id 를 서버가 꼴로 거절하게
// 둔다(다듬으면 같은 원문이 표면마다 다른 카드를 가리킨다).
func toParent(p *parentArgs) *model.ItemRef {
	if p == nil {
		return nil
	}
	return &model.ItemRef{Project: p.Project, Item: p.Item}
}

func toAfter(in []afterArgs) []model.After {
	if len(in) == 0 {
		return nil
	}
	out := make([]model.After, 0, len(in))
	for _, a := range in {
		out = append(out, model.After{
			Item:    strings.TrimSpace(a.Item),
			Job:     strings.TrimSpace(a.Job),
			SHA:     strings.TrimSpace(a.SHA),
			Project: strings.TrimSpace(a.Project),
		})
	}
	return out
}

// toolShow 는 항목 하나의 이력을 읽는다.
//
// ★ **읽기다.** 선점하지 않고 상태를 안 건드린다 — 그래서 닫힌 항목도 준다.
// 그것이 이 도구의 존재 이유다(backend.go 의 ShowItem 주석에 실측이 있다).
//
// ★ 꼬리는 `tailOpts{}` 그대로다 — 이 도구는 **경로 축을 안 읽는다.** 항목의 paths 를
// 화면에 내기는 하지만 그것은 저장된 값을 옮긴 것이고, 겹침 판정(살아 있는 세션 조회)은
// 한 번도 안 돈다. observed:true 로 넘기면 꼬리가 "겹침: 없음"을 내는데 그것은 **재고
// 0건**이라는 뜻이라, 아예 안 잰 이 응답에서는 거짓이 된다(toolAmend 의 ③ 갈래와 같은 규율).
func (s *Server) toolShow(ctx context.Context, sessionID string, raw json.RawMessage) toolResult {
	var a showArgs
	if err := decodeArgs(raw, &a); err != nil {
		return textResult(s.withTail(ctx, s.errText("show", err), tailOpts{}), true)
	}
	res, err := s.be.ShowItem(ctx, service.ShowInput{
		Project: s.target(a.Project), SessionID: sessionID,
		ItemID: strings.TrimSpace(a.ItemID),
	})
	// ★ 읽기라 **값과 열화가 함께** 올 수 있다(캐시로 답한 경우). toolBoard 와 같은
	//   모양이다 — 값을 버리면 서버가 죽은 날 되짚을 길이 0이 되고, 열화를 버리면
	//   낡은 스냅숏이 지금 사실인 척한다.
	notice := ""
	if deg, ok := AsDegraded(err); ok && DegradedUsable(deg.Mode) {
		notice, err = RenderDegraded(deg), nil
	}
	if err != nil {
		if r, ok := s.degradedResult(ctx, "show", err); ok {
			return r
		}
		return textResult(s.withTail(ctx, s.errText("show", err), tailOpts{}), true)
	}
	body := RenderShow(res, ShowRenderOptions{Now: s.now()})
	if notice != "" {
		body = notice + "\n" + body
	}
	return textResult(s.withTail(ctx, body, tailOpts{}), false)
}

// decodeArgs 는 도구 인자를 읽는다. 모르는 필드는 **거절한다** —
// 조용히 무시하면 오타 난 인자가 "안 줬다"와 구분되지 않는다.
func decodeArgs(raw json.RawMessage, dst any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil // 인자 없는 호출은 유효하다(pick·board 가 그렇다)
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("인자를 못 읽었다: %w", err)
	}
	return nil
}

// errText 는 오류 하나를 응답 본문으로 만든다.
//
// RefusedError 는 **처방까지** 낸다 — 그것이 이 계층이 규율을 나르는 방식이다.
// 그 밖의 오류는 원인 전문을 싣는다. 상태 코드만 남기면 무엇이 틀렸는지 영영 모른다.
func (s *Server) errText(tool string, err error) string {
	// 대화를 따라 카드를 옮기다 실패한 것은 원인(열화 · 거절)보다 먼저 말한다 - 원인만 보이면 「캐시로 진행」 · 「다시 불러라」로 읽혀 옛 카드로
	// 쓴 줄 안다. 원인은 처방 자리에 그대로 싣는다.
	var sw *convSwitchError
	if errors.As(err, &sw) {
		return RenderRefusal(tool, sw.Error(), "원인: "+s.errText(tool, sw.cause)+"\n다음 호출이 새 대화의 카드를 다시 연다.")
	}
	// 열화는 실패가 아니라 **다른 사실**이다. 여기까지 오는 경로가 있다(세션 열기 실패 등) —
	// 그때 "note 실패: ..." 로 뭉개면 무엇이 됐고 무엇이 안 됐는지가 사라진다.
	if deg, ok := AsDegraded(err); ok {
		return RenderDegraded(deg)
	}
	var ref *service.RefusedError
	if errors.As(err, &ref) {
		return RenderRefusal(ref.What, ref.ResponseReason(), ref.Guidance)
	}
	// 선점 거절(같은 프로세스 백엔드 - REST 백엔드는 409 claim_held 의 message · guidance 로 온다). 같은 글 · 같은 처방이다 - 쥔 카드의
	// 워크트리(응답 전용 칸)도 이 응답에 싣는다.
	var held *store.ClaimHeldError
	if errors.As(err, &held) {
		return RenderRefusal(tool, held.Message(), held.Guidance())
	}
	// 카드 규약 거절(같은 프로세스 백엔드 - REST 백엔드는 400 card_convention 의 message · guidance 로 온다). 곳마다 하위 코드를 싣는다.
	var card *service.CardConventionError
	if errors.As(err, &card) {
		return RenderRefusal(tool, card.Message(), card.Guidance())
	}
	// 열린 자식이 있는 부모의 선점 거절(같은 프로세스 백엔드 - REST 백엔드는 409 open_children 의 message · guidance 로 온다).
	var children *service.OpenChildrenError
	if errors.As(err, &children) {
		return RenderRefusal(tool, children.Message(), children.Guidance())
	}
	// 물은 차례 관문의 거절(같은 프로세스 백엔드 - REST 백엔드는 409 asker_only 의 message · guidance 로 온다). 아무것도 안 썼다.
	var askerOnly *service.AskerOnlyError
	if errors.As(err, &askerOnly) {
		return RenderRefusal(tool, askerOnly.Message(), askerOnly.Guidance())
	}
	// pick 대기열의 받을 대화 없음(같은 프로세스 백엔드 - REST 백엔드는 409 asker_unfit 의 message · guidance 로 온다). 아무것도 안 썼다.
	var unfit *service.AskerUnfitError
	if errors.As(err, &unfit) {
		return RenderRefusal(tool, unfit.Message(), unfit.Guidance())
	}
	// 부모 판정의 업무 거절(같은 프로세스 백엔드 - REST 백엔드는 상태 코드로 위의 두 갈래에 온다). 코드를 사유 앞에 싣는다.
	var parent *judge.ParentRefusal
	if errors.As(err, &parent) {
		return RenderRefusal(tool, parent.Error(), parent.Guidance)
	}
	if errors.Is(err, store.ErrNotFound) {
		// err.Error() 에 **무엇이 없었는지**가 들어 있다(store.NotFoundError 가 좌표를 나른다).
		// 앞선 판은 REST 를 건너오면 그 좌표가 사라져 "요청한 대상이 없다"만 남았고,
		// 그래서 오타 난 항목 id 와 프로젝트 미등록이 글자 그대로 같은 화면이었다.
		return RenderRefusal(tool, "찾는 것이 없다: "+clip(err.Error(), 300),
			NotFoundGuidance(err, s.id.ProjectID))
	}
	s.log.ErrorContext(context.Background(), "도구 실패",
		"mode", tool, "project", s.id.ProjectID, "error", err.Error())
	return fmt.Sprintf("%s 실패: %s", tool, clip(err.Error(), 1200))
}

// ─────────────────────────────────────────────────────────────────────────────
// 꼬리
// ─────────────────────────────────────────────────────────────────────────────

type tailOpts struct {
	// overlap 은 꼬리의 겹침 몫이다(OverlapTail - 0값이면 이 도구가 경로 축을 안 읽었다).
	overlap OverlapTail

	// notes·haveNote — 이 도구가 알림 축을 **이미 읽어 왔다면** 그 값이다.
	// board 가 그렇다: 같은 보드 응답에 실려 오므로 다시 부르면 조정 서버가
	// 같은 파생을 두 번 한다. haveNote 를 불리언으로 따로 두는 이유는
	// "0건을 읽어 왔다"와 "안 읽어 왔다"가 nil 슬라이스로는 구분되지 않아서다.
	notes    []model.Judgment
	haveNote bool
	// notify 는 같은 응답에 실려 온 미확인 알림 셈이다(haveNote 일 때만 - 옛 서버 · 무계정이면 nil).
	notify *service.NotifyTail
}

// degradedResult 는 열화 오류를 도구 결과로 옮긴다. 열화가 아니면 ok=false 다.
//
// isError 판정을 여기서 하지 않고 DegradedIsError(순수 함수)에 두는 이유:
// "아웃박스에 쌓았다"를 실패로 내면 세션이 판단이 사라진 줄 알고 다시 쓰고,
// "선점 못 했다"를 성공으로 내면 남의 항목 위에서 일한다 — 둘 다 이 도구가 없애려는 사고다.
func (s *Server) degradedResult(ctx context.Context, tool string, err error) (toolResult, bool) {
	deg, ok := AsDegraded(err)
	if !ok {
		return toolResult{}, false
	}
	isErr := DegradedIsError(deg.Mode)
	s.log.WarnContext(ctx, "열화 결과를 냈다",
		"mode", tool, "reason", deg.Reason, "status", string(deg.Mode),
		"project", s.id.ProjectID)
	return textResult(s.withTail(ctx, RenderDegraded(deg), tailOpts{}), isErr), true
}

// withTail 은 본문에 이 호출의 꼬리를 붙인다. 조립 자체는 joinTail 한 자리가 한다 —
// 이 함수는 꼬리를 **만드는** 일(s.tail)과 붙이는 일을 잇기만 한다.
func (s *Server) withTail(ctx context.Context, body string, o tailOpts) string {
	return joinTail(body, s.tail(ctx, o))
}

// tail 은 모든 응답에 붙는 꼬리다 — 미확인 알림 · 겹침 · 정체 배너.
func (s *Server) tail(ctx context.Context, o tailOpts) string {
	in := TailInput{Banner: s.id.Banner(), Now: s.now()}
	if an, ok := s.be.(AttachNoter); ok {
		in.Attach = an.AttachNote()
	}
	o.overlap.Apply(&in)
	if o.haveNote {
		// 이 도구가 이미 읽어 온 것이다. 같은 값을 다시 부르지 않는다.
		in.Notes, in.NotesObserved, in.Notify = FilterNotes(o.notes, callSessionOf(ctx), TailNoteLimit), true, o.notify
		return RenderTail(in)
	}
	n, err := s.recentNotes(ctx)
	if err != nil {
		in.NotesError = clip(err.Error(), 300) // 알림 셈 칸도 못 받았다 - 서버가 셈을 아는지 모르니 줄을 지어내지 않는다
	} else {
		in.Notes, in.NotesObserved, in.Notify = n.Notes, true, n.Notify
	}
	return RenderTail(in)
}

// recentNotes 는 **다른** 세션이 남긴 최근 ask·blocked 다.
//
// ★ Tier A 에는 확인(ack) 원장이 없다. 그래서 "미확인"을 "최근"으로 근사하고,
// 근사했다는 사실을 꼬리 문구가 그대로 말한다 — 침묵하면 읽는 쪽이
// "확인한 것은 빠진다"고 믿게 되고, 그 믿음이 §10 의 알림 확인율을 거짓으로 만든다.
//
// 저장 계층을 직접 읽지 않는다. 앞선 판은 svc.Store() 로 SQLite 를 직접 열었는데,
// 그 통로가 있는 한 이 서버는 **서버 머신에서만** 돌 수 있었다(설계 원칙 ③ 위반).
// 지금은 Backend 하나가 유일한 통로다.
func (s *Server) recentNotes(ctx context.Context) (service.Notices, error) {
	if s.id.ProjectID == "" {
		return service.Notices{}, nil
	}
	all, err := s.be.RecentNotes(ctx, s.id.ProjectID, callSessionOf(ctx), 20)
	// 캐시된 알림은 **없는 것보다 낫다.** 낡았다는 사실은 이 응답의 본문(열화 배너)이
	// 이미 말하고 있고, 여기서 오류로 접으면 서버가 죽은 순간 꼬리가 통째로 침묵한다.
	if deg, ok := AsDegraded(err); ok && DegradedUsable(deg.Mode) {
		err = nil
	}
	if err != nil {
		return service.Notices{}, err
	}
	all.Notes = FilterNotes(all.Notes, callSessionOf(ctx), TailNoteLimit)
	return all, nil
}

// callSessionKey 는 도구 호출 하나가 시작 때 확정한 카드(callIdent.Session)를 그 호출의 ctx 에 싣는 열쇠다.
type callSessionKey struct{}

// withCallSession 은 ctx 에 이 호출의 카드를 싣는다(callTool 이 ensureSession 뒤 한 번).
func withCallSession(ctx context.Context, session string) context.Context {
	return context.WithValue(ctx, callSessionKey{}, session)
}

// callSessionOf 는 이 호출의 카드다(없으면 빈 글 - 카드를 귀속하지 못한 호출이다). 꼬리는 이것으로 「내 알림」을 거른다 - 공유 상태
// (s.sessionID)를 다시 읽지 않는다: 그 사이 다른 호출이 대화를 따라 카드를 옮겼으면 이 호출의 응답이 남의 카드 기준으로 걸러진다.
func callSessionOf(ctx context.Context) string {
	v, _ := ctx.Value(callSessionKey{}).(string)
	return v
}

// WithProject 는 프로젝트 좌표를 **주입**한다.
//
// 진입점이 git 으로 이미 푼 값을 그대로 쓴다 — 이 패키지가 다시 풀면 규칙이 두 벌이 되고,
// 두 벌은 반드시 표류한다. 워크트리에서 실제로 그렇게 갈렸다.
// ★ **빈 id 를 주는 것은 "안 주는 것"과 다르다.** 진입점이 git 을 못 읽었을 때 그 사실을
// 이 계층에 전하는 방법이 그것뿐이라, 이 옵션은 값과 별개로 **불렸다는 사실**을 기록한다.
// 시그니처를 안 바꾸는 이유도 그것이다 — 호출부(cmd/fd 의 mcp.go)는 이미 옳은 값을 넘기고
// 있었고, 갈리던 것은 이 계층의 해석 하나였다.
func WithProject(id, path string) Option {
	return func(b *builder) { b.projectID, b.projectPath, b.projectSet = id, path, true }
}

// WithMachine 은 머신 id 를 **주입**한다. WithProject 와 같은 자리, 같은 이유다.
//
// 이 패키지가 스스로 푸는 규칙(hostname)은 진입점의 규칙(상태에 보관하는 안정 id)과 다르다.
// 그래서 같은 머신이 채널마다 다른 id 를 갖고, 세션 정체 3중키의 첫 축이 갈려
// **한 Claude 세션이 보드에 카드 여러 장으로 뜬다**(실물로 재현했다 — 3장).
// 프로젝트 축이 먼저 같은 사고를 겪고 주입으로 고쳤는데 머신 축만 그 교정에서 빠져 있었다.
func WithMachine(id string) Option {
	return func(b *builder) { b.machineID = strings.TrimSpace(id) }
}

// WithDeviceAxis 는 서버가 이 기기의 카드에 적을 기계 축 값이다(진입점의 Endpoint.DeviceAxis). 서버는 기기 토큰으로 연 카드의 machine_id
// 를 요청 값이 아니라 그 토큰의 기기 id 로 적는다(service OpenSession · machineOf) - 그래서 카드를 아직 안 연 프로세스의 기계 축(캐시 대조)이
// 이 값에서 시작한다. known 이 참이고 id 가 비면 machine-id 로 떨어진다(공용 토큰 · 무인증). known 이 거짓이면(기기 토큰인데 기기 id 를
// 모른다 - FD_TOKEN · 옛 토큰 파일) 서버가 카드를 열어 값을 확정할 때까지 기계 축을 재지 않는다 - machine-id 로 재면 기기 id ≠ machine-id
// 인 기기에서 제 캐시 카드를 「다른 기계」로 거절한다.
func WithDeviceAxis(id string, known bool) Option {
	return func(b *builder) { b.deviceID, b.deviceUnknown = strings.TrimSpace(id), !known }
}

// WithWorktree 는 세션의 워크트리 절대경로를 **주입**한다. 위 둘과 같은 자리, 같은 이유다.
//
// 이 패키지가 스스로 푸는 규칙(워크트리 = 자기 cwd)은 진입점의 규칙
// (`git rev-parse --show-toplevel`, 53c18ba)과 다르다. 저장소 하위 디렉토리에서 Claude Code 를
// 열면 그 둘이 갈리고, 3중키의 둘째 축이 갈리므로 **한 창이 카드 두 장으로 열린다.**
// 프로젝트 축과 머신 축이 차례로 같은 사고를 겪고 주입으로 고쳤는데 워크트리 축만 남아 있었다.
//
// 빈 값은 주입이 아니다 — 안 넣은 것과 같이 다뤄 cwd 규칙으로 떨어지고 경고를 남긴다.
// 지어낸 좌표로 카드를 여는 것보다 "cwd 로 정했다"고 말하는 쪽이 낫다.
func WithWorktree(path string) Option {
	return func(b *builder) {
		if p := strings.TrimSpace(path); p != "" {
			b.worktree = filepath.Clean(p)
		}
	}
}

// WithConversation 은 이 창의 지금 대화(cc)를 읽는 함수를 준다(진입점이 이 기기 · 이 창의 대화 비콘을 읽는다 - 이 패키지는 파일을 모른다).
// 매 도구 호출 맨 앞에서 부른다(ensureSession). ok 가 거짓이면(비콘 없음 · 못 읽음 · 꼴 틀림) 지금 연 카드 그대로다. nil 이면 따라가지 않는다.
//
// ★ 이 값은 카드를 고르는 **기기 안 관측**이다. 권한은 그대로 서버가 인증한 토큰으로 잰다 - 이 cc 로 여는 카드도 그 토큰의 기계 · 계정
// 범위 안에서만 열린다.
func WithConversation(read func() (cc string, ok bool)) Option {
	return func(b *builder) { b.conv = read }
}

// WithConversationOff 는 진입점이 이 창의 대화를 **못 따라가는** 까닭이다(따라가기 함수를 못 지었을 때 - 플랫폼 미지원 · 끄는 손잡이 ·
// 창 좌표 못 지음). 첫 도구 호출의 본문 끝에 한 번 말한다 - 조용히 옛 거동(기동 때 cc)으로 떨어지면 /clear 뒤 옛 대화로 쓰는 것을
// 아무도 모른다. WithConversation 이 있으면 무시한다.
func WithConversationOff(why string) Option {
	return func(b *builder) { b.convOff = why }
}

// WithConversationMiss 는 따라가기 함수가 비콘을 못 읽은(ok=false) 호출에서 그 까닭을 짓는다(진입점이 이 기기의 비콘 폴더를 재어 - 좌표
// 불일치 · 훅이 비콘을 안 씀을 가른다). 처음 못 읽은 호출에서 한 번만 부르고, 그 한 줄을 그 호출의 본문 끝에 싣는다.
func WithConversationMiss(why func() string) Option {
	return func(b *builder) { b.convMiss = why }
}
