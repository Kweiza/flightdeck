package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/buildinfo"
	"github.com/kweiza/flightdeck/internal/lang"
	"github.com/kweiza/flightdeck/internal/mcpsrv"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/observe"
	"github.com/kweiza/flightdeck/internal/service"
)

// App 은 클라이언트 한 실행분의 좌표다. 서브명령·훅·MCP 가 전부 이것을 공유한다.
type App struct {
	env func(string) (string, bool)
	log *slog.Logger
	sd  StateDir
	cli *Client
	// cliRepo 는 cli 를 고른 저장소(git 공통 디렉토리)다. proj 와 짝이다 - 둘을 따로 바꾸면 B 저장소의 세션 경로가 A 저장소의 서버로
	// 간다. proj 는 bindProject 로만 바꾼다.
	cliRepo string
	proj    ProjectCoord
	machine string
	// harness 는 **선언된** 하네스다(DESIGN 「14. 하네스 축」). 빈 값은 「미상」이고
	// claude 로 접지 않는다 — 환경으로는 못 가르기 때문이다.
	harness string
	notice  string // 도구가 스스로 못 한 것. 침묵하지 않는다
	// launch 는 이 프로세스의 띄운 자리 · 사람이 연 세션인가 관측이다(launchObservation 이 한 번 재어 둔다 - 훅 하나가 세션 열기와
	// 로컬 받는 곳 적기에 같은 관측을 싣는다). nil 이면 아직 안 쟀다.
	launch *launchObs
	// humanRes 는 이 프로세스의 사람 손 판정이다(human 이 한 번 재어 둔다 - 받는 곳 · 배너 · 띄움 관측이 같은 값을 쓴다). nil 이면 아직 안 쟀다.
	humanRes *humanResult
	// hostIDVal 은 이 프로세스가 읽은 부팅을 넘는 호스트 ID 다(hostIDWithin). hostIDTried 는 못 읽은 시도 가운데 가장 긴 기한이다(0 이면 아직
	// 안 읽었다) - darwin 은 외부 명령이라 같은 기한 이하로는 다시 읽지 않는다.
	hostIDVal   string
	hostIDTried time.Duration
	// lang 은 훅이 세션에 넣는 글의 언어다(FD_LANG). 훅 stdout 은 JSON 계약이라
	// 줄 단위 writer 로 못 감싸고, JSON 을 만들기 전의 글에 입힌다(hook.go).
	lang       lang.Lang
	machineSrc string // machine-id 를 읽은 자리. doctor 가 찍는다 — 값이 갈리면 여기가 원인이다
	beaconDir  string // 창 비콘 디렉토리(BeaconDir). 남은 옛 비콘을 치우는 자리(pruneWindows)와 doctor 가 읽는다
	// beaconSrc 는 그 자리를 **고른 사유**다. machineSrc 가 선례다 — 값이 예상과 다를 때
	// "왜 저 값인가"에 답할 자리가 없으면 /proc 을 뒤지게 된다. 새 정체 경로를 더해 놓고
	// 같은 줄을 빼먹었던 것이 fd-doctor-beacon-axis 다.
	beaconSrc string
	// binDir 는 **바이너리 캐시 디렉토리**(BinCacheDir)다 — 셸 런처가 빌드 산출물을 두는
	// 그 자리와 같은 값이어야 한다. 소비자가 둘이다: hook.go 의 pruneBinCache 가 이
	// 디렉토리를 훑어 상한을 잡고, doctor 의 ExeLines 가 "지금 도는 실행 파일이 그 자리
	// 안인가"를 이것과 견준다.
	//
	// ★ **자리 계산의 주인은 BinCacheDir 하나다.** 여기서 filepath.Join(home, ".cache", …) 을
	//   다시 조립하면 같은 판단이 두 자리에 살게 되고, 그때 어긋남은 화면에 안 뜬다 —
	//   doctor 가 멀쩡한 프로세스에 "자리 밖이다"라고 조용히 거짓 경보를 낸다
	//   (client.go 의 newClient 주석이 적어 둔 규율. 이 레포는 그 사고를 세 번 겪었다).
	// ★ **디렉토리까지만이다.** 파일 이름(fd-<접은 소스 트리>)의 키 규칙은 런처가 유일한
	//   주인이고, 그 역함수를 Go 에 두지 않는다. 그래서 이 필드에 파일 이름을 붙이지 마라.
	// ★ **빈 문자열일 수 있다** — 형제들(MachineIDPath·ConfigPath·OutboxPath·BeaconDir)과
	//   다른 유일한 갈래다. HOME 도 FD_STATE_DIR 도 없으면 런처 자신이 짓기를 거절하기
	//   때문이고(공용 /tmp 에는 실행 파일을 안 놓는다 — 남이 심은 것을 exec 하게 된다),
	//   그때는 소비부도 침묵해야 한다: 훑을 자리가 없고, 견줄 자리도 없다. 안 잰 축을 잰
	//   척하지 않는다(설계 §13). 그래서 두 소비부가 각자 먼저 빈 값을 가른다.
	binDir string
	// binSrc 는 그 자리를 **고른 사유**다. beaconSrc·machineSrc 가 선례이고,
	// **binDir 이 비어도 항상 채워진다** — '자리가 없다'는 것 자체가 사유를 갖는 판정이다.
	binSrc string
	host   string
	stdin  io.Reader // note·finish 의 본문이 여기서 온다. os.Stdin 을 본문에 박으면 시험이 못 준다
	now    func() time.Time
	// hookCC · flagCC 는 이 실행이 받은 세션 cc 다(훅 페이로드 · --cc-session). 첨부 허용 뿌리(세션 스크래치)를 정하는 attachCC 가 읽는다.
	hookCC, flagCC string

	// 관측(observe_seam.go): obsHuman 은 사람 CLI 의 stderr(mcp · hook 이면 nil - 침묵), obsSpawn 은 훅 자식 띄우기(nil 이면
	// spawnObserveChild), obsLoadPlan 은 요청 전 관측의 재료 읽기(nil 이면 loadObsPlan) - 둘 다 시험이 바꾼다. 「최근에 관측했나」는
	// 프로세스 메모가 아니라 관측 상태 파일 하나(observe.Gate)가 잰다.
	obsHuman io.Writer
	// errOut 은 사람 CLI 의 stderr 다(mcp · hook 이면 nil). stdout 이 계약(--json)인 명령의 부가 한 줄(옛 서버 안내 등)이 여기로 간다 -
	// nil 이면 그 줄을 안 낸다.
	errOut      io.Writer
	obsSpawn    func(args []string) error
	obsLoadPlan func(get func(string) (string, bool), home, commonDir string, now time.Time, kind observe.Kind) obsPlan
}

func newApp(env func(string) (string, bool), log *slog.Logger, cwd string, stdin io.Reader) *App {
	home := homeDir(env)
	sd := ResolveStateDir(env, home)
	mid, midSrc, warn := MachineID(env, home)
	beaconDir, beaconSrc := BeaconDir(env, home)
	// ★ 바이너리 캐시 자리는 **여기서 한 번만** 계산한다. 소비자가 둘이라(GC · doctor 의
	// 자리 축) 각자 부르게 두면 두 답이 갈릴 수 있고, 그러면 GC 가 훑는 디렉토리와
	// doctor 가 견주는 디렉토리가 서로 다른 채로 둘 다 초록이 된다.
	binDir, binSrc := BinCacheDir(env, home)
	host, herr := os.Hostname()
	if herr != nil {
		host = "unknown"
		warn = strings.TrimSpace(warn + " · hostname 을 못 읽었다: " + herr.Error())
	}
	// ★ 프로젝트 좌표를 클라이언트보다 먼저 푼다 - 요청이 갈 서버를 이 저장소의 묶기(설정 repos[])가 고른다. 훅이 입력의 cwd 로
	// 저장소를 다시 정하면 클라이언트도 그 저장소로 다시 고른다(bindProject).
	proj := resolveProject(env, cwd)
	cli := newClientFor(sd, env, home, proj.CommonDir, proj.ID, log)
	proj = applyBoundProject(env, proj, cli.Endpoint.BoundProject)
	// 설정 파일의 경고(깨졌다·권한이 넓다)를 같은 자리로 합류시킨다 —
	// notice 는 "도구가 스스로 못 한 것"의 자리이고, 조용히 사라지면 안 된다.
	if w := strings.TrimSpace(cli.Endpoint.Warn); w != "" {
		warn = strings.TrimSpace(warn + " · " + w)
	}
	// ★ **프로젝트 좌표를 못 푼 사실도 같은 자리로 합류시킨다.** 그것이 없으면 이 고침이
	// 「조용한 오등록」을 「조용한 무등록」으로 바꾸는 데 그친다 — 셋 중 둘이 침묵하기 때문이다:
	// 훅은 서버 거절을 log.Warn 으로 삼키고(훅이 세션을 막으면 안 된다), MCP 는 도구를
	// 부르기 전까지 아무 말이 없다. 사람이 찾아가지 않고도 보는 표면은 SessionStart 배너뿐이다.
	//
	// notice 를 고른 이유는 그 셋을 이미 한 자리로 모으고 있어서다 — 배너(hook.go) ·
	// `fd doctor`(cmds.go) · 기동 로그(main.go). 새 통로를 안 판다.
	//
	// 사유(proj.Detail)를 **그대로 나른다.** 「git 을 못 읽었다」의 실물이 거기 있고, 여기서
	// 요약하면 두 자리가 같은 사실을 다르게 말하게 된다.
	if strings.TrimSpace(proj.ID) == "" {
		warn = strings.TrimSpace(warn + " 프로젝트 좌표를 못 풀어 이 실행은 프로젝트에 귀속되지 않는다(" +
			clip(proj.Detail, 300) + "). git 저장소 안에서 부르거나 FD_PROJECT 로 명시해라 — 지어내지 않는다.")
	}
	a := &App{
		env: env, log: log, sd: sd,
		cli:        cli,
		cliRepo:    proj.CommonDir,
		proj:       proj,
		machine:    mid,
		machineSrc: midSrc,
		beaconDir:  beaconDir,
		beaconSrc:  beaconSrc,
		binDir:     binDir,
		binSrc:     binSrc,
		notice:     warn,
		lang:       lang.FromEnv(env),
		host:       host,
		stdin:      stdin,
		now:        func() time.Time { return time.Now().UTC() },
	}
	a.wireClient(cli)
	return a
}

// bindProject 는 이 실행의 프로젝트 좌표를 p 로 바꾸고, 요청이 갈 서버(클라이언트)를 그 저장소의 묶기로 다시 고른다. 훅이 입력의
// cwd 로 저장소를 정하는 자리가 모두 이것을 부른다 - 훅을 띄운 디렉토리(A)와 입력의 cwd(B)가 다르면 프로젝트만 B 로 바꾸고
// 클라이언트를 A 의 서버에 두던 것이 앞선 판의 결함이었다(B 의 세션 경로가 A 서버로 갔다).
//
// ★ 저장소가 같으면 클라이언트를 그대로 둔다(세션 · 큐 상태를 잃지 않는다). 바꿀 때는 멱등 키의 앞 절반(Session)을 옮겨 싣는다.
func (a *App) bindProject(p ProjectCoord) {
	defer func() { a.proj = applyBoundProject(a.env, p, a.cli.Endpoint.BoundProject) }()
	a.proj = p
	if filepath.Clean(strings.TrimSpace(p.CommonDir)) == filepath.Clean(strings.TrimSpace(a.cliRepo)) {
		return
	}
	cli := newClientFor(a.sd, a.env, homeDir(a.env), p.CommonDir, p.ID, a.log)
	cli.Session = a.cli.Session
	a.wireClient(cli)
	a.cli, a.cliRepo = cli, p.CommonDir
	if w := strings.TrimSpace(cli.Endpoint.Warn); w != "" && !strings.Contains(a.notice, w) {
		a.notice = strings.TrimSpace(a.notice + " · " + w)
	}
}

// homeDir 는 홈 디렉토리다. **주입된 환경이 먼저다.**
//
// os.UserHomeDir 는 프로세스 환경을 직접 읽으므로 시험이 그것을 못 바꾼다. 그 상태로
// machine-id 자리를 홈에 두면 시험이 **사용자의 진짜 machine-id 를 읽고 쓴다** —
// 시험이 운영 상태를 오염시키고, 그 오염은 다음 세션에서야 드러난다.
func homeDir(get func(string) (string, bool)) string {
	if v, ok := get("HOME"); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	h, _ := os.UserHomeDir()
	return h
}

// ccSessionID 는 이 세션의 Claude Code UUID 다.
//
// ★ **인자로 만들지 않는다**(설계 §13). MCP stdio 서버 환경의 CLAUDE_CODE_SESSION_ID 이고
// 훅은 stdin 페이로드의 session_id 다. 파생 가능한 값에 파라미터를 두면 틀린 값이 들어온다.
func (a *App) ccSessionID(fromHook string) string {
	if s := strings.TrimSpace(fromHook); s != "" {
		a.hookCC = s
	}
	cc, _ := a.sessionAxis(fromHook, "이 명령")
	return cc
}

// sessionAxis 는 이 실행의 세션 id 와, **못 쓰는 경우의 사유**다.
//
// ★ 사유를 함께 내는 이유: 세션 축이 안 서는 경우가 둘인데 **문장이 서로 다르다.**
// 못 읽은 것(탐지가 깨졌다)과 둘이 동시에 읽힌 것(어느 창인지 모른다)은 다른 일이고,
// 후자에 "못 읽었다"를 찍으면 사람을 **없는 결함으로** 보낸다 — 축은 읽혔고, 둘인 것이 문제다.
//
// ★ **훑기를 여기서 다시 짜지 마라.** 옛 코드가 [EnvSessionID, EnvCodexSessionID] 를
// 하드코딩으로 순회하는 사본을 들고 있었고, 그래서 mcpsrv 에 관문을 세워도 맨손 CLI 는
// 그대로 뚫렸다. identity.go 가 "이 파일이 유일한 정체의 원천"이라 선언했으므로
// 판정은 mcpsrv.ProbeSession 하나에서만 나온다.
func (a *App) sessionAxis(fromHook, what string) (cc, why string) {
	if s := strings.TrimSpace(fromHook); s != "" {
		// 훅 페이로드의 session_id 는 **관측이 아니라 배달**이다 — 환경이 둘이든 셋이든
		// 이 값이 정본이므로 부딪힘 판정에 걸리지 않는다. 같은 자리로 오는 --cc-session 은 배달이 아니라 사람 · 모델이 친 값이라
		// 하네스 세션 환경과 다르면 거절한다(ccFlagRefusal).
		if r := a.ccFlagRefusal(s); r != "" {
			return "", r
		}
		return s, ""
	}
	return a.envSessionAxis(what)
}

// ccFlagRefusal 은 --cc-session 으로 준 cc given 이 이 창의 하네스 세션 환경과 다를 때의 거절 사유다(같거나 잴 수 없으면 빈 글).
//
// ★ 선점의 주인은 대화(한 계정의 한 기기 안의 같은 cc)라 워크트리를 건너 넓다(DESIGN 「선점의 주인은 대화다」). 오타 · 옮겨 적은 cc 가 같은
// 기기의 남의 대화 이름으로 그 대화의 선점을 끝내거나 놓지 않게 클라이언트가 먼저 막는다. 서버의 증명이 아니다 - 오입력 막이다.
// ★ 훅이 배달한 cc(a.hookCC - 훅 작업자 · 다시 태우기가 같은 값을 --cc-session 으로 다시 싣는다)는 정본이라 안 잰다. 환경이 비었거나
// 환경이 부딪혀(둘 이상) 하나로 못 정하면 잴 것이 없어 지금처럼 받는다.
func (a *App) ccFlagRefusal(given string) string {
	if given == a.hookCC {
		return ""
	}
	env, why := a.envSessionAxis("--cc-session")
	if why != "" || env == "" || env == given {
		return ""
	}
	return fmt.Sprintf("--cc-session(%s)이 이 창의 세션 환경 %s(%s)과 다르다 - 다른 대화의 이름으로 쓰지 않는다(선점의 주인은 대화다). "+
		"플래그를 빼거나 환경과 같은 값을 줘라", clip(given, 40), a.sessionEnvName(), clip(env, 40))
}

// envSessionAxis 는 sessionAxis 의 환경 갈래다: 이 실행의 하네스 세션 환경에서 읽은 cc 와, 못 쓰는 경우의 사유.
func (a *App) envSessionAxis(what string) (cc, why string) {
	// ★ 환경 갈래는 **하네스별로 이름이 다르다**(DESIGN 「14. 하네스 축」).
	// 선언이 있으면 그 이름만 본다 — 선언이 관측을 이긴다.
	if name := mcpsrv.SessionEnvFor(a.harness); name != "" {
		if v, ok := a.env(name); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v), ""
		}
		return "", ""
	}
	// 선언이 없다 — 훑되, 몇 개가 찼는지를 함께 본다.
	sid, picked, found := mcpsrv.ProbeSession(a.env)
	if r := mcpsrv.HarnessConflictReason(found, what, picked); r != "" {
		return "", r
	}
	return sid, ""
}

// claudeSessionEnv 는 Claude 하네스의 세션 환경 이름이다.
const claudeSessionEnv = mcpsrv.EnvSessionID

// sessionEnvFor 는 선언된 하네스의 세션 환경 이름이다(선언이 없으면 빈 글).
func sessionEnvFor(harness string) string { return mcpsrv.SessionEnvFor(harness) }

// probeSessionEnv 는 선언 없이 세션 환경을 훑는다: (값, 이름, 부딪힘 까닭). sessionAxis 와 같은 판정(mcpsrv.ProbeSession) 하나다.
func probeSessionEnv(get func(string) (string, bool)) (string, string, string) {
	sid, picked, found := mcpsrv.ProbeSession(get)
	return sid, picked, mcpsrv.HarnessConflictReason(found, "첨부", picked)
}

// sessionEnvName 은 이 실행이 세션 id 를 찾는 환경변수 이름이다.
//
// ★ 안내 문구가 이 값을 불러야 한다. "CLAUDE_CODE_SESSION_ID 를 못 읽었다" 를 박아 두면
// codex 세션에서 **없는 변수를 가리키는 안내**가 나오고, 그것은 이 도구가 안 하기로 한 일이다.
func (a *App) sessionEnvName() string {
	if name := mcpsrv.SessionEnvFor(a.harness); name != "" {
		return name
	}
	return mcpsrv.EnvSessionID
}

// tail 은 CLI 응답 꼬리다 — **미확인 알림과 정체 사유.**
//
// ★ 왜 CLI 에도 있어야 하나. Tail 을 채우는 자리가 mcpsrv 하나뿐이라, MCP 표면이 없는
// 창(codex 는 오늘 훅 전용이다)에서는 **남이 남긴 ask·blocked 가 영영 안 보인다.**
// 조율은 그 알림을 읽는 데서 시작하므로, 꼬리가 없다는 것은 그 창이 조율 밖에 있다는
// 뜻이다 — 보드에는 멀쩡히 떠 있으면서.
//
// 렌더는 mcpsrv.RenderTail 을 **그대로** 쓴다. 사본을 만들면 두 화면이 같은 사실을
// 다르게 말하게 되고, 그 어긋남은 아무 시험도 안 깬다.
//
// ov 는 겹침 몫이다 - 경로 축을 실제로 읽은 명령(pick · next · amend)은 MCP 도구와 같은 함수(mcpsrv.PickOverlapTail ·
// AmendOverlapTail)로 지어 넘기고, 나머지는 0값(「이 도구는 경로 축을 안 읽었다」)이다.
func (a *App) tail(ctx context.Context, ov mcpsrv.OverlapTail) string {
	in := mcpsrv.TailInput{Banner: a.notice, Now: a.now()}
	ov.Apply(&in)
	n, err := a.recentNotes(ctx, "")
	if err != nil {
		// 못 읽었으면 **못 읽었다고 한다.** 조용히 비우면 "알림 없음"과 구별되지 않는다.
		in.NotesError = clip(err.Error(), 300)
	} else {
		in.Notes, in.NotesObserved, in.Notify = n.Notes, true, n.Notify
	}
	return mcpsrv.RenderTail(in)
}

// printTail 은 본문 뒤에 꼬리를 잇는다. 꼬리가 비면 아무것도 안 찍는다.
func (a *App) printTail(ctx context.Context, out io.Writer) {
	a.printTailWith(ctx, out, mcpsrv.OverlapTail{})
}

// printTailWith 는 겹침 몫(ov)을 실은 꼬리를 본문 뒤에 잇는다.
func (a *App) printTailWith(ctx context.Context, out io.Writer, ov mcpsrv.OverlapTail) {
	// 머리줄(「── 꼬리 ──」)은 RenderTail 이 이미 낸다 - 여기서 또 찍으면 두 줄이 된다.
	if t := strings.TrimSpace(a.tail(ctx, ov)); t != "" {
		fmt.Fprintln(out)
		fmt.Fprintln(out, t)
	}
}

// recentNotes 는 **다른** 세션이 남긴 최근 ask·blocked 다.
//
// 저장 계층을 직접 안 읽는다 — 클라이언트는 서버 머신이 아닐 수 있다(설계 원칙 ③).
// 자기 세션 것을 빼는 것과 상한은 mcpsrv.FilterNotes 가 쥔다: 같은 판정을 여기 다시
// 쓰면 두 벌이 표류한다.
//
// askCC 가 있으면 이 대화(세션 행 a.cli.Session 을 그 cc 로 방금 연 대화) 몫 물음(asks)도 함께 읽는다 - 채팅 답 정산 · 보드 답 전달의 재료.
func (a *App) recentNotes(ctx context.Context, askCC string) (service.Notices, error) {
	if strings.TrimSpace(a.proj.ID) == "" {
		return service.Notices{}, nil
	}
	path := fmt.Sprintf("/api/v1/notices?project=%s&limit=20", urlValue(a.proj.ID))
	if s := strings.TrimSpace(a.cli.Session); s != "" { // 꼬리 셈은 부른 세션이 조정 세션일 때만 실린다(service.NotifyTailOf)
		path += "&session=" + urlValue(s)
		if askCC != "" {
			path += "&session_cc=" + urlValue(askCC)
		}
	}
	rr, err := a.cli.Read(ctx, path)
	if err != nil {
		return service.Notices{}, err
	}
	v, err := decodeNotices(rr.Body, rr.Fresh)
	if err != nil {
		return service.Notices{}, err
	}
	v.Notes = mcpsrv.FilterNotes(v.Notes, a.cli.Session, mcpsrv.TailNoteLimit)
	return v, nil
}

// decodeNotices 는 notices 응답 바이트를 읽는다(CLI 꼬리 · MCP 백엔드가 같은 함수). fresh 가 거짓(캐시에서 꺼낸 응답)이면 지금 원장의 사실인
// 칸을 걷는다: 미확인 셈(notify - 낡은 「미확인 n」)과 이 대화 몫 물음(asks - 낡은 물음으로 채팅 답을 확정하면 넘겨진 · 끝난 차례에 쓴다).
// 노트만 남는다. 옛 서버는 두 칸이 없다 - 칸이 없으면 꼬리 줄도 물음도 없다.
func decodeNotices(raw []byte, fresh bool) (service.Notices, error) {
	var v service.Notices
	if err := json.Unmarshal(raw, &v); err != nil {
		return service.Notices{}, fmt.Errorf("알림 응답 해석 실패: %w", err)
	}
	if !fresh {
		v.Notify, v.Asks = nil, nil
	}
	return v, nil
}

const sessionCachePath = "/local/session"

// OpenSession 은 세션을 열고 결과를 낸다. 미도달이면 **캐시된 마지막 세션**을 낸다.
//
// stale=true 로 온 결과의 세션 id 는 지금 서버에 없을 수도 있다 — 그래서 그 사실을
// 호출부가 배너로 나른다. 조용히 쓰면 "등록됐다"는 거짓이 화면에 남는다.
func (a *App) OpenSession(ctx context.Context, ccSession, label string) (res service.SessionResult, stale bool, err error) {
	return a.openSession(ctx, a.sessionReq(ccSession, label), nil)
}

// sessionReq 는 이 App 의 좌표로 지은 세션 열기 요청이다. 띄운 자리 · attended 는 싣지 않는다: 세션 열기에 그 관측을 싣는 자리는
// SessionStart 훅 하나다(hookSessionStart - 배너 갈래 · 띄움 기록).
func (a *App) sessionReq(ccSession, label string) openReq {
	return openReq{
		Project: a.proj.ID, ProjectPath: a.proj.Path, MachineID: a.machine,
		Hostname: a.host, Worktree: a.proj.Worktree, CCSessionID: ccSession, Label: label,
		Harness: a.harness,
	}
}

// openSession 은 **주어진 정체 그대로** 세션을 연다.
//
// 좌표를 인자로 받는 갈래가 따로 있는 이유: MCP 서버는 자기 정체를 스스로 관측하고
// (mcpsrv.ResolveIdentity — 설계 §13), 그 값이 이 App 의 좌표와 다를 수 있다.
// 여기서 조용히 App 의 좌표로 갈아 끼우면 도구가 관측한 정체와 원장에 남는 정체가
// 갈라지고, 그 어긋남은 어느 화면에도 안 뜬다.
//
// retry 는 결과 모름의 재문의 기한이다(SessionStart 만 준다): 보낸 뒤 응답을 잃었으면(ErrOutcomeUnknown) **같은 키로**
// 한 번 더 묻는다. 기한은 첫 요청이 실패한 그때 retry 가 낸다(훅의 남은 몫 - 0 이하면 묻지 않는다). 서버는 같은 주체 · 같은 키의 세션
// 열기를 메모리에서 재생하므로 첫 열기가 발급한 창 증표를 다시 받는다 - 새 열기로 서면 창 행이 이미 있어 증표 없는 띄움이 되고 그 창이
// 폐기된다. nil 이면 다시 묻지 않는다.
func (a *App) openSession(ctx context.Context, in openReq, retry func() time.Duration) (res service.SessionResult, stale bool, err error) {
	ccSession := in.CCSessionID
	if in.Roots == nil {
		in.Roots = a.sessionRoots(in.ProjectPath)
	}
	// 세션 열기는 **고정 키를 쓰지 않는다** — 응답에 지금 상태(신규 여부·선점 목록)가
	// 실려 있어 고정하면 낡은 답이 재생된다. 중복 등록은 3중키가 이미 막는다. 결과 모름의 재문의만 같은 키를 다시 쓴다(아래).
	key := FreshKey(a.cli.Session)
	var raw []byte
	var werr error
	for wait := time.Duration(0); ; {
		rctx, cancel := ctx, context.CancelFunc(func() {})
		if wait > 0 {
			rctx, cancel = context.WithTimeout(ctx, wait)
		}
		raw, _, werr = a.cli.do(rctx, "POST", "/api/v1/sessions", in, key)
		cancel()
		if wait > 0 || werr == nil || retry == nil || !errors.Is(werr, ErrOutcomeUnknown) {
			break
		}
		if wait = retry(); wait <= 0 {
			break
		}
	}
	if werr == nil {
		if uerr := json.Unmarshal(raw, &res); uerr != nil {
			return res, false, fmt.Errorf("세션 응답 해석 실패: %w", uerr)
		}
		a.cli.Session = res.Session.ID
		a.adoptResolvedProject(res.Project.ID)
		a.rememberSessionHint(in, res) // 서버에서 새로 받은 응답만 - 캐시 갈래는 단서를 안 쓴다
		// 캐시에는 창 증표를 뺀 본문만 둔다(sessionCacheBody) - 비밀 원값이 캐시 파일에 남지 않고, 캐시 재생으로 옛 증표를 다시 채택하는
		// 길이 없다. 뺄 수 없으면 캐시하지 않는다.
		if body := sessionCacheBody(raw); body != nil {
			if cerr := a.cli.cache().Put(sessionCachePath+"/"+ccSession, body, a.now()); cerr != nil {
				a.log.Warn("세션 캐시 보관 실패", "error", cerr.Error())
			}
		}
		return res, false, nil
	}
	if !Unreachable(werr, 0) {
		a.noteUnregistered(werr, in.Project)
		return res, false, werr
	}
	ent, cerr := a.cli.cache().Get(sessionCachePath + "/" + ccSession)
	if cerr != nil {
		return res, true, fmt.Errorf("%w · 이 세션의 캐시도 없다: %v", werr, cerr)
	}
	if uerr := json.Unmarshal(ent.Body, &res); uerr != nil {
		return res, true, fmt.Errorf("세션 캐시 해석 실패: %w", uerr)
	}
	a.cli.Session = res.Session.ID
	// ★ 캐시 갈래도 채택한다 — 캐시된 raw 는 **그때 서버가 실제로 낸** res.Project 를
	// 그대로 담고 있다(Put 이 서버 응답 그대로를 저장한다, 위 참고). 여기서 안 채택하면
	// 오프라인 동안 나가는 큐잉 쓰기가 여전히 미등록 이름을 싣고, 서버가 살아난 뒤
	// 재생될 때 똑같은 FK 위반으로 죽는다.
	a.adoptResolvedProject(res.Project.ID)
	return res, true, nil
}

// sessionRootsTTL 은 세션 열기에 싣는 뿌리 커밋을 다시 재지 않고 쓰는 동안이다. 세션 열기는 훅마다 돌고 `rev-list --max-parents=0` 은
// 이력 전체를 훑는다 - 뿌리는 거의 안 바뀌므로(무관한 이력을 합치거나 고아 브랜치로 옮길 때만) 훅마다 재지 않는다.
const sessionRootsTTL = 10 * time.Minute

// sessionRoots 는 세션 열기에 싣는 저장소 root 의 뿌리 커밋이다. 재기는 등록과 같은 함수(readRepoRoots)이고, 잰 값은 상태 디렉토리의
// roots/ 에 sessionRootsTTL 동안 둔다 - 응답 캐시(cache/)에 두지 않는다: 거기 칸의 시각은 「마지막 접속」의 근거다(LastContact).
// 못 읽었으면 nil 이다(칸을 싣지 않는다 - 모름을 빈 지문으로 접지 않는다).
func (a *App) sessionRoots(root string) []string {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil
	}
	root = filepath.Clean(root)
	file := filepath.Join(a.sd.sub("roots"), CacheKey(root))
	now := a.now()
	var kept sessionRootsEntry
	if b, err := os.ReadFile(file); err == nil && json.Unmarshal(b, &kept) == nil && kept.Path == root && len(kept.Roots) > 0 &&
		!now.Before(kept.At) && now.Sub(kept.At) < sessionRootsTTL {
		return kept.Roots
	}
	roots, why := readRepoRoots(root)
	if why != "" || len(roots) == 0 {
		return nil
	}
	if b, err := json.Marshal(sessionRootsEntry{At: now, Path: root, Roots: roots}); err == nil {
		if werr := writeFileAtomic(file, b); werr != nil {
			a.log.Warn("뿌리 커밋 기록 실패", "error", werr.Error())
		}
	}
	return roots
}

// sessionRootsEntry 는 roots/ 의 칸 하나다.
type sessionRootsEntry struct {
	At    time.Time `json:"at"`
	Path  string    `json:"path"`
	Roots []string  `json:"roots"`
}

// IsUnregistered 는 err 가 서버의 「미등록 프로젝트」 거절(409 project_unregistered)인가다.
func IsUnregistered(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Code == service.CodeProjectUnregistered
}

// noteUnregistered 는 세션 열기가 미등록 거절을 받았으면 이 저장소의 미등록 표지를 적는다(config_unregistered.go) - 그 뒤 이 저장소의
// 훅 · MCP · CLI 는 그 서버로 아무것도 안 보낸다. 표지는 묶기 없이 기본 서버로 간 요청에만 적는다: 묶인 저장소(사람이 등록했다)와 FD_URL 로
// 이 실행만 덮은 요청(어느 항목인지 모른다)은 안내만 하고 적지 않는다. 적기 실패는 로그만 남긴다(다음 열기가 다시 409 를 받는다).
func (a *App) noteUnregistered(err error, project string) {
	ep := a.cli.Endpoint
	if !IsUnregistered(err) || ep.Server == "" || ep.BoundProject != "" || strings.TrimSpace(a.cliRepo) == "" {
		return
	}
	if v, ok := a.env("FD_URL"); ok && strings.TrimSpace(v) != "" {
		return
	}
	path, _ := ConfigPath(a.env, homeDir(a.env))
	_, uerr := UpdateConfig(path, func(cfg *Config) error {
		if cfg.Server(ep.Server) < 0 || cfg.Repo(a.cliRepo) >= 0 {
			return nil // 그사이 항목이 사라졌거나 묶였다 - 적을 것이 없다
		}
		*cfg = WithUnregistered(*cfg, UnregisteredMark{Server: ep.Server, CommonDir: a.cliRepo, Project: project, At: a.now()})
		return nil
	})
	if uerr != nil {
		a.log.Warn("미등록 표지를 못 적었다", "error", uerr.Error(), "server", clip(ep.Server, 64))
	}
}

// adoptResolvedProject 는 서버가 **실제로 연 프로젝트**를 이 프로세스의 좌표로 채택한다.
//
// ★ I-1(최종 리뷰). e81831b 뒤로 세션 정체(machine·worktree·cc 3중키)가 이미 프로젝트
// P 로 열려 있는 상태에서 다른(미등록) 프로젝트 이름 Q 로 다시 열면, 서버는 세션을
// P 로 **정상 재개**시키고 Q 를 등록하지 않는다(internal/service/session.go 의
// "자동 등록 전에 3중키 세션을 본다") — 그것이 고아 프로젝트를 막은 방법이다. 문제는
// 응답의 res.Project 가 P 인데 이 프로세스의 a.proj.ID 는 여전히 Q 로 남는다는
// 것이었다. 그 뒤 이 프로세스 안에서 나가는 모든 쓰기(note·add·pick·finish·alloc·
// after cut·move·lane/claim release — 전부 a.sessionID 를 거쳐 결국 이 함수를
// 부른 뒤 a.proj.ID 를 그대로 싣는다, cmds.go)가 미등록 이름 Q 로 나가 FK 위반으로
// 죽었다. 실측: 서버는 res.Project.ID="real" 을 냈는데 뒤이은 note 쓰기가
// project="지어낸이름" 으로 나가 "FOREIGN KEY constraint failed"를 받았다 —
// 판단을 못 남기는 세션이 된 것이다.
//
// ★ **여기 한 곳에서 고치는 이유.** a.proj.ID 를 읽는 쓰기 호출부가 cmds.go 에
// 여덟 곳 이상(note·add·pick·finish·alloc·next·lane·claim·after cut·move…) +
// hook.go 의 hookPreCompact 하나다. 그 자리마다 "응답을 보고 좌표를 고쳐라"를
// 각자 심으면 새 쓰기 명령이 늘 때마다 또 잊을 수 있다 — 이 결함 자체가 그 모양이다
// (hookSessionStart 가 res.Project 를 한 번도 안 본 것). 반면 **모든 경로가
// a.OpenSession → a.openSession 을 거친다**(a.sessionID 도 내부에서 a.OpenSession 을
// 부른다, cmds.go) — 그래서 그 응답을 해석하는 이 자리 하나만 고치면 전부 닫힌다.
//
// ★ **MCP 경로에도 안전하다.** mcpBackend.OpenSession 은 이 함수를 자기 좌표
// (mcpsrv.ResolveIdentity 가 관측한 것)로 부르는데, 그 뒤 MCP 의 note·add 등은
// a.proj.ID 를 안 읽는다 — mcpbackend.go 의 각 메서드가 service.XxxInput.Project 를
// 호출자(mcpsrv)로부터 직접 받는다. 유일하게 a.proj.ID 를 읽는 MCP 쪽 자리는
// mcp.go 의 WithProject(app.proj.ID, …) 인데 그것은 **서버 기동 시 한 번**만 읽고,
// OpenSession 은 그보다 항상 뒤에 불린다 — 그래서 여기서 값을 바꿔도 이미 넘긴
// 옵션은 안 흔들린다. 무조건 채택해도 되는 이유다.
func (a *App) adoptResolvedProject(serverProject string) {
	serverProject = strings.TrimSpace(serverProject)
	if serverProject == "" || serverProject == a.proj.ID {
		return
	}
	a.log.Warn("요청한 프로젝트가 등록돼 있지 않아 서버가 다른 프로젝트로 세션을 열었다 — "+
		"이 프로세스의 후속 쓰기는 그 프로젝트를 쓴다",
		"requested", a.proj.ID, "using", serverProject)
	a.proj.ID = serverProject
}

// CloseSession 은 카드를 done 으로 내린다. **관측이지 판정이 아니다** —
// 사람이(또는 /clear 가) "이 세션은 끝났다"고 말해 준 것을 적는 것뿐이다.
// 무응답·나이·pid 에서 죽음을 추론하는 자리는 이 도구 어디에도 없다.
//
// ★ a.cli.do 를 쓴다 — a.cli.Write 는 JudgeOffline·IdempotencyStable 을 거치는데 둘 다 이 명령을 몰라
// 「정책이 정의되어 있지 않다」로 거절한다(offline.go 의 default 갈래). 이유가 하나 더 있다. **닫기는 지금의 사실이지 나중에 재생할 사실이 아니다.** 오프라인 큐에
// 쌓아 두면 그 사이 되살아나 일하고 있는 세션을 나중에 다시 죽인다.
// 서버가 안 닿으면 그 사실을 그대로 올린다 — 조용히 성공한 척하지 않는다.
func (a *App) CloseSession(ctx context.Context, sessionID, why string) (model.Session, error) {
	raw, _, err := a.cli.do(ctx, "PATCH", "/api/v1/sessions/"+urlPath(sessionID),
		patchStateReq{State: string(model.SessionDone), Why: why}, FreshKey(a.cli.Session))
	if err != nil {
		return model.Session{}, err
	}
	var out struct {
		Session model.Session `json:"session"`
	}
	if uerr := json.Unmarshal(raw, &out); uerr != nil {
		return model.Session{}, fmt.Errorf("세션 닫기 응답 해석 실패: %w", uerr)
	}
	return out.Session, nil
}

// CloseIdleSession 은 카드를 아무것도 안 들었을 때만 닫는다(POST /sessions/{id}/close-idle - 보유물 셈 · 대화 대조와 닫기가 서버의 한 쓰기
// 잠금 안). cc 는 부르는 종료 훅이 본 끝난 대화다(카드가 그 사이 다른 대화로 옮겨졌으면 409 session_conversation_moved). 옛 서버(그 경로가
// 없다 - 404 · 405)면 old 가 참이고 아무것도 안 했다. 보유물이 있으면 409(session_holds_work · session_holds_claims) 오류다.
func (a *App) CloseIdleSession(ctx context.Context, sessionID, cc, why string) (closed model.Session, old bool, err error) {
	raw, _, err := a.cli.do(ctx, "POST", "/api/v1/sessions/"+urlPath(sessionID)+"/close-idle",
		closeIdleReq{Why: why, SessionCC: cc}, FreshKey(a.cli.Session))
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) && OldServerStatus(ae) {
			return model.Session{}, true, nil
		}
		return model.Session{}, false, err
	}
	var out struct {
		Session model.Session `json:"session"`
	}
	if uerr := json.Unmarshal(raw, &out); uerr != nil {
		return model.Session{}, false, fmt.Errorf("세션 닫기 응답 해석 실패: %w", uerr)
	}
	return out.Session, false, nil
}

// FindSession 은 이 좌표의 세션을 **찾기만** 한다. 없으면 오류다(만들지 않는다).
//
// ★ Client 에 새 메서드를 안 만든다 — 범용 Read 가 캐시·열화까지 이미 갖고 있고,
// 같은 갈래를 둘로 만들면 한쪽만 고칠 때 조용히 어긋난다.
func (a *App) FindSession(ctx context.Context, ccSession string) (model.Session, error) {
	sess, _, err := a.readSession(ctx, a.sessionCoord(ccSession))
	return sess, err
}

// sessionCoord 는 이 실행의 세션 좌표(machine · worktree · cc)다 - `GET /sessions?` 의 찾기 인자.
func (a *App) sessionCoord(ccSession string) url.Values {
	return url.Values{"machine": {a.machine}, "worktree": {a.proj.Worktree}, "cc": {ccSession}}
}

// readSession 은 `GET /sessions?<q>` 한 번이다(찾기만 한다 - 만들지 않는다). fresh 는 서버에서 방금 읽은 값인가다(미도달이면 캐시라
// 거짓). FindSession 과 쓰기의 세션 탐지(writeSession - 신선한 값만 쓴다)가 이 하나를 지난다.
func (a *App) readSession(ctx context.Context, q url.Values) (model.Session, bool, error) {
	res, err := a.cli.Read(ctx, "/api/v1/sessions?"+q.Encode())
	if err != nil {
		return model.Session{}, false, err
	}
	var body struct {
		Session model.Session `json:"session"`
	}
	if uerr := json.Unmarshal(res.Body, &body); uerr != nil {
		return model.Session{}, false, fmt.Errorf("세션 조회 응답 해석 실패: %w", uerr)
	}
	return body.Session, res.Fresh, nil
}

// writeSession 은 쓰기 요청이 실을 세션 몫이다 - 카드 꼬리표(fd label) · 손 확인(fd inbox ack) · 사람이 치는 계정 쓰기(서브 프로젝트 정의
// · 고정 · 카드 부모)가 이 하나를 지나고, 세션 필수 쓰기(fd pick · fd finish)는 requiredSession 으로 지난다. flag 는 --cc-session 값(없으면
// 빈 글), cmd 는 그 명령(세션 환경이 부딪힐 때의 말), open 은 단서의 cc 로 세션을 열어도 되는가(에이전트의 카드 쓰기 - 세션 열기가 곧
// 등록이다), fail 은 세션을 서버에서 못 찾은 실패 한 줄이다(nil 이면 오류 글 그대로). 순서:
//
//   - 세션 단서(FD_SESSION · --cc-session · 하네스의 세션 변수)가 하나도 없으면 빈 글이다 - 세션 밖의 사람 쓰기다.
//   - 있으면 그 세션을 서버에서 **방금** 찾는다(캐시 값은 안 쓴다). FD_SESSION 은 id 로 찾고, cc 는 open 이면서 FD_SESSION 이 없을
//     때만 열고(지금 sessionID 와 같은 등록) 아니면 이 워크트리 좌표로 찾기만 한다. 못 찾거나 미도달 · 캐시뿐이거나, 둘 다 있는데 서로
//     다른 세션이면 오류다 - 부르는 쪽은 아무것도 안 보내고 멈춘다.
//
// ★ 단서가 있는데 빈 세션으로 떨어지면 그 세션의 쓰기가 사람의 쓰기로 남는다 - 서버의 물은 차례 관문은 세션 없는 쓰기를 사람의 쓰기로
// 보고 연다(DESIGN 「처리 자격 관문」). 그래서 탐지 실패는 빈 세션이 아니라 쓰지 않음이다.
//
// 돌려주는 CC 는 그 세션 행을 방금 읽은 순간의 cc 다 - 요청이 대화 증명(session_cc)으로 싣는다(writerRef).
func (a *App) writeSession(ctx context.Context, flag, cmd string, open bool, fail func(error) string) (writerRef, error) {
	if fail == nil {
		fail = func(err error) string { return err.Error() }
	}
	if s := strings.TrimSpace(flag); s != "" {
		a.flagCC = s // 이 쓰기의 세션 cc(첨부 허용 뿌리 - attachCC)
	}
	fdSess := ""
	if v, ok := a.env("FD_SESSION"); ok {
		fdSess = strings.TrimSpace(v)
	}
	cc, why := a.sessionAxis(flag, cmd)
	if why != "" {
		return writerRef{}, errors.New(why)
	}
	if fdSess == "" && cc == "" {
		return writerRef{}, nil
	}
	var byID, byCC model.Session
	var err error
	if fdSess != "" {
		if byID, err = a.freshSession(ctx, url.Values{"id": {fdSess}}, "FD_SESSION", fail); err != nil {
			return writerRef{}, err
		}
	}
	switch {
	case cc == "":
	case open && fdSess == "":
		res, stale, oerr := a.OpenSession(ctx, cc, "")
		switch {
		case oerr != nil && !Unreachable(oerr, 0):
			return writerRef{}, fmt.Errorf("세션 환경(%s)의 세션을 열지 못했다: %s", a.sessionEnvName(), fail(oerr))
		case oerr != nil || stale:
			return writerRef{}, sessionUnreached(a.sessionEnvName())
		}
		byCC = res.Session
	default:
		if byCC, err = a.freshSession(ctx, a.sessionCoord(cc), a.sessionEnvName(), fail); err != nil {
			return writerRef{}, err
		}
	}
	if byID.ID != "" && byCC.ID != "" && byID.ID != byCC.ID {
		return writerRef{}, fmt.Errorf("세션 환경 둘이 다른 세션을 가리킨다(FD_SESSION %s · %s %s) - 어느 세션의 쓰기인지 모른다",
			clip(byID.ID, 40), a.sessionEnvName(), clip(byCC.ID, 40))
	}
	if byID.ID != "" {
		return writerOf(byID), nil
	}
	return writerOf(byCC), nil
}

// writerRef 는 쓰기 요청이 실을 세션 몫이다: 세션 행 id 와, 그 행을 방금 읽은 순간의 cc(요청의 대화 증명 session_cc - 비면 싣지 않는다).
// 옛 판 훅이 /clear 때 빈 카드를 새 cc 로 옮긴 행은 같은 id 로 이어지므로 id 만으로는 요청을 만든 대화를 모른다 - 서버의 물은 차례
// 관문이 이 cc 로 /clear 전 대화의 늦은 요청을 가른다(judge.WriterOf).
type writerRef struct{ ID, CC string }

// writerOf 는 방금 읽은 세션 행의 쓰기 몫이다.
func writerOf(s model.Session) writerRef {
	return writerRef{ID: s.ID, CC: strings.TrimSpace(s.CCSessionID)}
}

// requiredSession 은 세션이 꼭 있어야 하는 쓰기(fd pick · fd finish - verb)의 세션이다. writeSession 과 같은 단서 대조를 지난다(에이전트
// 쓰기라 cc 단서로 세션을 열어도 된다) - 같은 기기의 다른 대화가 물려받은 FD_SESSION 과 그 대화의 cc 가 서로 다른 세션이면 보내지 않는다.
// 그 단서를 FD_SESSION 하나로 접으면 다른 대화의 쓰기가 서버에는 그 세션의 쓰기로 보여 물은 차례 관문을 지난다. 단서가 하나도 없으면
// 오류다(세션 없는 pick · finish 는 없다). 서버에 못 닿아 세션을 못 정했으면 그 동사의 열화 처방(JudgeOffline)으로 말한다 - 어차피 그
// 쓰기도 미도달이면 거절이다.
func (a *App) requiredSession(ctx context.Context, flag, verb string) (writerRef, error) {
	sess, err := a.writeSession(ctx, flag, "fd "+verb, true, nil)
	switch {
	case err != nil && Unreachable(err, 0):
		return writerRef{}, fmt.Errorf("%w · %s: %s", ErrUnreachable, verb, JudgeOffline(verb).Reason)
	case err == nil && sess.ID == "":
		err = fmt.Errorf("%s 를 못 읽었다 — 그 탐지가 깨진 것이다(fd doctor 가 그 축을 잰다)", a.sessionEnvName())
	}
	return sess, err
}

// sessionUnreached 는 세션 단서(what)의 세션을 서버에서 방금 확인하지 못한 오류다 - ErrUnreachable 로 풀린다(Unreachable).
func sessionUnreached(what string) error {
	return fmt.Errorf("세션 환경(%s)의 세션을 서버에서 확인하지 못했다(미도달 - 캐시 값은 안 쓴다): %w", what, ErrUnreachable)
}

// freshSession 은 세션 단서 하나(what)가 가리키는 원장 세션 행을 서버에서 **방금** 읽는다 - 못 찾거나 미도달 · 캐시뿐이면 오류다(캐시
// 값은 안 쓴다). 쓰기의 세션 정하기(writeSession)와 수신함의 부른 대화 정하기(inboxConversation)가 이 하나를 지난다.
func (a *App) freshSession(ctx context.Context, q url.Values, what string, fail func(error) string) (model.Session, error) {
	if fail == nil {
		fail = func(err error) string { return err.Error() }
	}
	sess, fresh, err := a.readSession(ctx, q)
	switch {
	case err != nil && !Unreachable(err, 0):
		return model.Session{}, fmt.Errorf("세션 환경(%s)의 세션을 서버에서 못 찾았다: %s", what, fail(err))
	case err != nil || !fresh:
		return model.Session{}, sessionUnreached(what)
	case sess.ID == "":
		return model.Session{}, fmt.Errorf("세션 환경(%s)의 세션이 서버에 없다", what)
	}
	return sess, nil
}

// SessionByID 는 카드 한 장을 **id 로** 읽는다. 3중키 좌표를 안 보낸다.
//
// ★ 그것이 이 메서드의 존재 이유다. FindSession 은 (machine, worktree, cc) 셋을 보내므로
// 그 셋 중 하나라도 이 프로세스에서 다르게 풀리면 다른 카드를 가리킨다 — 그리고 cc 는
// 입구마다 실제로 갈린다(환경 cc 는 /clear 를 넘어 남고, 옛 판에서는 rekey 가 카드의 cc 를 바꿨다).
// id 를 보내면 해석할 좌표가 없어 세 입구가 갈려도 같은 카드다.
//
// FindSession 과 같은 자리를 쓴다(`GET /sessions?id=`) — 범용 Read 가 캐시·열화를
// 이미 갖고 있고, 같은 갈래를 둘로 만들면 한쪽만 고칠 때 조용히 어긋난다.
// 선점 목록을 **함께** 받는다 — 카드를 닫을지는 그것으로 판정하고, 따로 물으면
// 두 호출 사이가 창이 된다(OpenSession 갈래가 res.Claims 를 쓰는 것과 같은 어법).
//
// ★ claims 를 **포인터로** 받는다. 값으로 받으면 「선점 0건」과 「이 서버는 선점을
// 안 센다」가 둘 다 빈 슬라이스라 구분되지 않고, 그 구분이 없으면 이 입구를 모르는
// 낡은 서버에 붙은 날 **선점을 든 카드가 조용히 닫힌다.** 안 센 응답은 거절이다.
func (a *App) SessionByID(ctx context.Context, id string) (model.Session, []string, error) {
	res, err := a.cli.Read(ctx, "/api/v1/sessions?"+url.Values{"id": {id}}.Encode())
	if err != nil {
		return model.Session{}, nil, err
	}
	var body struct {
		Session model.Session `json:"session"`
		Claims  *[]string     `json:"claims"`
	}
	if uerr := json.Unmarshal(res.Body, &body); uerr != nil {
		return model.Session{}, nil, fmt.Errorf("세션 조회 응답 해석 실패: %w", uerr)
	}
	if body.Claims == nil {
		return model.Session{}, nil, fmt.Errorf(
			"서버가 이 카드의 선점을 안 셌다(claims 가 응답에 없다) — 이 응답으로는 닫아도 되는지 판정할 수 없다. " +
				"서버가 이 입구를 모르는 낡은 버전이다: fd update")
	}
	return body.Session, *body.Claims, nil
}

// clientAPIVersion 은 이 바이너리가 아는 계약 버전이다.
// 서버와 같은 상수를 쓴다 — 두 벌로 두면 스큐 배너가 자기 자신을 못 본다.
const clientAPIVersion = service.APIVersion

// BoardQuery 는 `fd status` 가 보드에 거는 선택 축이다.
//
// ★ 구조체로 받는 이유: 인자가 둘 다 «있으면 바꾸고 없으면 그대로»라 위치 인자로 두면
// 호출부가 `a.Board(ctx, self, "", false)` 처럼 뜻 없는 제로값을 두 개 적게 된다.
type BoardQuery struct {
	// Project 는 볼 프로젝트다. 비면 이 세션의 것이다 — 값이 있으면 서버가 워크스페이스
	// 명부로 검증한다(명부 밖 이름은 거절이다: service.GateTargetProject).
	Project string
	// Workspace 는 형제 프로젝트의 한 줄 요약을 함께 받는다.
	Workspace bool
}

// TargetProject 는 이 호출이 쓸 프로젝트다 — 인자가 이기고, 비면 이 세션의 것이다.
//
// ★ **검증하지 않는다.** 명부는 서버에 있고 이 프로세스는 그것을 안 본다. 여기서
// 아는 이름 목록의 사본을 들면 그것이 곧 표류한다 — mcpsrv.Server.target 과 같은 판정이고
// 같은 이유다. 거절 문면은 서버의 관문 하나가 낸다.
func (a *App) TargetProject(explicit string) string {
	if p := strings.TrimSpace(explicit); p != "" {
		return p
	}
	return a.proj.ID
}

// Board 는 보드 한 장이다. 미도달이면 캐시 + 배너다. fresh 는 이 응답을 지금 서버에서 받았는지다(캐시면 거짓 - 그 안의 판정을 지금
// 경고로 내지 않는다).
//
// 경로가 `/api/v1/dashboard.json` 인 이유: 설계 §6 의 REST 표에 board 라는 표면이 없다.
// 화면 한 장분의 값을 내는 그 엔드포인트가 보드의 정본이다.
func (a *App) Board(ctx context.Context, self string, opt BoardQuery) (v service.BoardView, banner string, fresh bool, err error) {
	path := fmt.Sprintf("/api/v1/dashboard.json?project=%s&self=%s&workspace=%t",
		urlValue(a.TargetProject(opt.Project)), urlValue(self), opt.Workspace)
	rr, rerr := a.cli.Read(ctx, path)
	if rerr != nil {
		return v, rr.Banner, false, rerr
	}
	if uerr := json.Unmarshal(rr.Body, &v); uerr != nil {
		return v, rr.Banner, false, fmt.Errorf("보드 응답 해석 실패: %w", uerr)
	}
	return v, rr.Banner, rr.Fresh, nil
}

// ServerBanner 는 서버 상태 배너다. 도달하면 스큐만 보고, 미도달이면 L1 문안이다.
func (a *App) ServerBanner(ctx context.Context) (banner string, reachable bool) {
	h, err := a.cli.Healthz(ctx)
	if err != nil {
		if Unreachable(err, 0) {
			return StaleBanner(a.now(), a.cli.cache().LastContact(), a.cli.URL), false
		}
		return fmt.Sprintf("⚠ 조정 서버가 응답했으나 거절했다(%s): %s",
			clip(a.cli.URL, 120), clip(err.Error(), 200)), false
	}
	b := SkewBanner(clientAPIVersion, h.APIVersion)
	// ★ 스큐 배너와 **따로** 붙인다. 계약 버전이 같아도 판 나이는 갈릴 수 있고,
	// 실제로 그 구간에서 pick 응답의 축 하나가 통째로 사라진 채 아무 신호도 안 났다.
	// 둘을 한 문장으로 접으면 api_version 이 같은 그 구간이 다시 침묵한다.
	if v := buildinfo.VintageBanner(buildinfo.Self(), h.Build); v != "" {
		b = strings.TrimSpace(b + "\n" + v)
	}
	if !h.DBOK {
		b = strings.TrimSpace(b + "\n⚠ 서버는 살아 있으나 DB 가 열려 있지 않다 — 쓰기가 전부 실패한다.")
	}
	if h.DiskKnown && h.DiskFreePct >= 0 && h.DiskFreePct < 5 {
		b = strings.TrimSpace(b + fmt.Sprintf("\n⚠ 서버 디스크 여유 %.1f%% — 임계다.", h.DiskFreePct))
	}
	return b, true
}

// urlValue 는 질의 문자열 값 하나를 이스케이프한다.
// 손으로 %02X 를 찍지 않는다 — 멀티바이트 문자에서 조용히 깨지고, 프로젝트 id 는 한글일 수 있다.
func urlValue(s string) string { return url.QueryEscape(s) }
