// 명령 fd 는 flightdeck 의 **하나뿐인 바이너리**다.
//
// 얼굴이 셋이다:
//
//	fd serve                     조정 서버(REST 정본 · HTML · SSE · /healthz · /metrics)
//	fd mcp                       stdio MCP — REST 위의 얇은 껍데기
//	fd status|open|beat|…        클라이언트. **전부 REST 를 친다**
//	fd hook <event>              훅 8종. 전부 종료코드 0 이고 막는 것은 worker-card 하나(작업자 띄우기를 거절)
//
// 하나로 둔 이유: 배포 단위가 하나면 클라이언트·서버 버전 스큐를 /healthz 한 축으로 볼 수 있고,
// 플러그인이 캐시할 산출물도 하나다.
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/kweiza/flightdeck/internal/lang"

	"github.com/kweiza/flightdeck/internal/service"
)

const usage = `fd — flightdeck 클라이언트/서버

  fd serve [--addr :7420] [--db <경로>]   조정 서버를 띄운다
  fd mcp                                  stdio MCP 서버(플러그인이 부른다)
  fd hook <event>                         훅. stdin 으로 페이로드를 받는다
                                          (session-start|user-prompt|post-tool|pre-compact|stop)
  fd hook worker-replay <…/fd-worker-close.rejected/<이름>.replay.json>
                                          작업자 닫기 훅이 거절된 finish 를 남긴 요청으로 다시
                                          보낸다(사람이 부른다 - 종료 코드가 결과다)
  fd selfcheck [--db <경로>] [--migrate-first]
                                          이 바이너리로 재기동해도 되는가에만 답한다.
                                          fd serve 의 자동 갱신이 자식으로 부르고(원장은
                                          FD_DB 로 넘긴다), 거절을 손으로 재현할 때 같은
                                          명령을 쓴다. --migrate-first 는 up 의 migrate 가
                                          먼저 올릴 판(판올림 대기)을 migrate 와 같은 사전
                                          판정(증분 경로 · 키 상한)으로 재 통과로 낸다(갱신 스킬)
  fd deploy-diff [--proxy-peer]           표준 입력의 docker inspect 배열과 compose config
                                          JSON 을 맞대 게시 포트 · 마운트 · 원장 환경이 다른
                                          칸 이름과, 렌더 환경으로 돌린 서버 기동 판정의
                                          거절 코드, 다음 기동의 망 게이트웨이가 신뢰
                                          프록시 밖이면 고칠 줄을 낸다(갱신 스킬이 내리기
                                          전에 부른다). --proxy-peer 는 그 망 게이트웨이
                                          판정만 한다(README 의 SQLite 이행이 부른다)

  fd status [--workspace]                 서버 상태 배너 + 보드(--workspace 면 멤버 요약도)
  fd open [--label …]                     세션 등록(재호출은 재개다)
  fd beat --kind prompt|tool|mcp [--path] 생존 신호
  fd next [--workspace]                   추천 1건 + 탈락 사유 전부. **선점하지 않는다**
  fd show <item-id>                       항목 하나의 지금 본문 + 개정 이력 + 걸린 판단 전문.
                                          **닫힌 항목도 읽는다** — 선점이 아니라 읽기다
  fd pick <item-id> [<item-id>…]          선점(여럿이면 첫째가 선두 · 오프라인에서는 거절된다)
  fd pick <item-id> --take                /clear 전 같은 창의 앞 대화가 쥔 선점 하나를 넘겨받는다(항목 하나만 - 그 대화가 그 뒤
                                          다시 열리지도 신호 · 쓰기를 내지도 않았고 다른 창에 열려 있지도 않을 때만 서버가 받는다)
  fd add --id … --title … --body …        큐 항목 등록
  fd finish <item-id> --body … [--close]  판단+후속+종료+반납을 한 번에. --close 면 세션도 닫는다
  fd close [--session <카드 id>] [--why …] 세션을 닫는다. 선점이 남아 있으면 거절한다.
                                          **되돌릴 수 있다** — 다음 신호가 오면 카드가 살아난다.
                                          --session 은 보드 배너가 내는 카드 id 다 — /clear 로
                                          cc 가 갈려 손이 안 닿는 카드를 그 축으로 지목한다
  fd note --kind … --body … [--supersedes <판단 id>]
                                          판단 기록(오프라인이면 아웃박스). --supersedes 는 정정이다 —
                                          덮어쓰기가 아니라 새 행이 옛 행을 가리킨다
  fd move <item-id> --project <대상>      항목을 다른 프로젝트로 옮긴다(고칠 수 있는 것은 이 한 축뿐)
  fd label <item-id> --add/--rm <꼬리표>  이미 있는 항목의 꼬리표를 고친다(둘 다 반복 지정 가능)
  fd assign <item-id> <login>            항목의 담당자를 바꾼다(소유자 · 관리자 · 지금 담당자만)
  fd inbox [--project P] [--json]        내 계정의 미확인 보드 알림 · 돌아온 카드 · 최근 사람 노트(계정 기기 토큰만,
                                          캐시를 안 쓴다). 처리 흔적(note · pick · amend · finish)이 알림을 저절로 확인한다 -
                                          지금 열린 물은 차례의 답은 note · amend 로는 안 치워진다(pick · finish · 손 확인)
  fd inbox ack <id>                       알림 하나를 손으로 확인한다(세션 안이면 그 세션의 확인으로 싣는다)
  fd agent install [--label L] [--pin] [--dev] [--print]
                                          fd agent 를 사용자 서비스(macOS launchd · Linux systemd --user)로 건다 - 로그인 ·
                                          재부팅 뒤 저절로 뜨고, 플러그인 판이 오르면 새 판을 재고 넘어간다(--pin 고정 · --dev 체크아웃)
  fd agent uninstall                      서비스를 걷는다(정체 · 서버별 상태 · 받는 곳 · 로그는 남긴다)
  fd agent run                            원장 초인종을 이 기기의 받는 세션에 울린다(앞에서 돈다 - 계정 기기 토큰이 있는
                                          서버 항목마다. 실행 파일이 바뀌면 끝난다 - 서비스는 install 로 건다)
  fd agent status                         fd agent 가 도는지 · 서비스 · 서버마다 연결 · 세대 · 미보고 · 미확인 · 세션 수
  fd parent <item-id> <부모> | <item-id> --none
                                          카드의 부모를 바꾸거나 뗀다(계정 기기 토큰만 - 자식이 있는 부모면 그 뿌리 밑으로 편다)
  fd amend <item-id> --title/--body/--path … --reason <사유>
                                          이미 있는 항목의 제목·본문·경로를 제자리에서 고친다
                                          (고칠 수 있는 축은 이 셋뿐이다). --reason 은 필수이고
                                          개정 이력에 남는다. 오프라인에서는 거절된다
  fd attach <경로> [--item <id>] [--kind 그림|영상|파일]
                                          파일 하나를 첨부로 올리고 참조 줄을 낸다(--item 이면 그 항목의
                                          못 올림 줄을 바꿀 명령까지 - 자동으로 고쳐 쓰지 않는다)
  fd attach --allow <폴더> | --disallow <폴더> [--server <서버>]
                                          그 서버 항목의 첨부 허용 폴더(attach_roots)를 고친다. 자동 첨부는
                                          FD_ATTACH=1 일 때만 쓰기 본문의 그림 · 영상 · 파일 줄을 올린다
  fd attach --backfill --root <폴더>… [--project p] [--item <id> [--body-sha <앞자리>]] [--apply]
                                          열린 항목 본문의 이관 전 로컬 경로 줄을 --root 안 파일만 올려 att: 줄로
                                          고친다. 기본은 마른 실행(목록만), 자기가 쓴 본문만 - 남이 쓴 본문은
                                          --item 으로 하나씩, 본 본문 해시(--body-sha)를 줄 때만 고친다
  fd after cut <item-id> --item <dep>     걸린 선행 하나를 끊는다(--job·--sha 도 된다).
                                          선행이 폐기됐거나 sha 가 해석 불가일 때의 **유일한 탈출구**
  fd land [--ok|--fail <사유>|--leave <사유>]
                                          랜딩 줄에 선다. 인자가 없으면 서거나 내 자리를 다시 묻는다.
                                          **내 차례가 아니면 종료코드 1** — "fd land && <랜딩>" 이 성립하게
  fd lane wait [--resource <이름>]…            줄을 서고 차례까지 턴 안에서 기다린다(폴링은 조회, 취득은 land)
  fd lane release --row <id> --reason …   물린 줄 행을 사람이 회수한다(사유는 판단으로 남는다)
  fd claim release --item <id> [--project <p>] --reason …
                                          끝난 세션의 선점을 사람이 회수한다(항목은 open 으로 돌아간다).
                                          명부가 아니라 쥔 세션의 계정(소유자 · 관리자 · 같은 계정)으로 가른다
  fd project ls                           등록된 프로젝트와 그 실적을 표로 낸다(지울 수 있는지도 말한다)
  fd project rm --project <id> --reason … 잔해 프로젝트를 원장에서 지운다(--yes 없이는 세기만 한다)
  fd project register [--server <서버>] [--as <이름>]
                                          이 저장소를 서버에 등록(지문 대조)하고, 서버가 받으면 이 기기에 묶는다
                                          (요청이 그 서버 · 그 프로젝트 키로 간다)
  fd project register --suggest [--server <서버>]
                                          이 기기의 세션이 열렸던 워크트리 중 지금 있는 것을 보여 준다(등록 안 함)
  fd project unregister                   이 기기의 묶기만 푼다(서버의 프로젝트는 그대로)
  fd server ls | add <이름> <주소> | rm <이름>
                                          이 기기의 서버 항목을 보고 고친다(첫 항목이 묶기 없는 저장소의 기본 서버)
  fd alloc <counter>                      원자 발번
  fd observe [--all] [--dry-run] [--json] 이 저장소(--all 이면 묶은 저장소 전부)의 기기 관측을 한 번 올린다 - 그 저장소에서
                                          세션을 연 서버 주소로, 설정의 저장 기기 토큰으로만(FD_URL · FD_TOKEN 이 있으면 안 보낸다).
                                          자동 관측이 꺼져 있어도 돈다
  fd observe --status                     관측 로컬 상태(서버 · 저장소마다 마지막 시도 · 물러섬 · 예산 · 지난 1분 git 횟수)
  fd observe --on | --off                 자동 관측(훅 자식 · 요청 전 관측)을 켜고 끈다 - 기본은 꺼짐. FD_OBSERVE=1 은 켜고 0 은 끈다
  fd doctor                               이 머신과 서버의 축을 실제로 잰다
  fd login [<url>] [--name <서버>]        기기 코드로 기기 토큰을 받는다(브라우저에서 코드를 넣는다). 토큰은 그 주소에만 실린다.
                                          루프백 밖 평문 http 서버는 그 주소를 보이고 묻는다(비대화형은 --allow-http-to <주소>)
  fd login --invite - [--name <서버>]     초대 링크(표준 입력 한 줄)로 가입하며 이 기기를 로그인한다. 가입 화면에서
                                          터미널에 뜬 코드를 고른다. 서버 주소는 링크에서 읽는다
  fd logout [--server <서버>]             서버에서 이 기기를 철회하고 토큰 파일을 지운다(못 닿으면 안 지운다)
  fd whoami                               지금 요청이 가는 서버와 서버가 읽은 계정 · 기기를 낸다
  fd admin bootstrap --login <이름>        관리자 0명인 서버에 FD_TOKEN 으로 첫 관리자를 만든다(로그인 코드를 한 번 보인다)
  fd admin recover <login> [--db <원장>]  서버 컨테이너 안에서 원장을 직접 열어 그 관리자의 새 로그인 코드를 낸다

  --project <이름>                        워크스페이스 멤버 레포에 건다(status·next·pick·add·
                                          finish·land·label·lane wait). 루트 레포의
                                          .flightdeck.yaml 의 workspace 명부에 있는 이름만 받고
                                          그 밖은 거절한다 — 명부는 **커밋돼야** 읽힌다

  fd import --from-code <레포> [--from-docs <레포>] [--apply]
                                          옛 도구 산출물을 옮긴다. **기본값은 예행**이고
                                          --apply 가 있어야 쓴다. 원본은 읽기만 한다
  fd export --to-legacy --out <디렉토리>   옛 형식으로 되쓴다(완전 왕복은 아니다 — 출력이 목록을 낸다)
  fd export --judgments --out <디렉토리>   판단 원장을 JSONL 로 낸다. **DB 전량**이라 --project 를 안 받는다

환경: FD_URL(기본 http://127.0.0.1:7420) · FD_TOKEN · FD_PROJECT · FD_STATE_DIR · FD_LOG
      FD_INSECURE_HTTP=1 은 루프백 밖 평문 http 어디로든 토큰을 싣는 옛 탈출구다 - 새 길은 주소별 평문 동의(fd login 이 묻는다)
서버: FD_AUTH(transition 기본 · accounts) · FD_TLS(files · proxy · plaintext-private · 빈 값) · FD_TLS_CERT · FD_TLS_KEY ·
      FD_TRUSTED_PROXY · FD_ALLOWED_HOSTS - plaintext-private 는 인증서 없는 사설망 평문(accounts 전용, README 「자체 구축(인증서 없이)」)
`

func main() { os.Exit(run(os.Args[1:], os.LookupEnv, os.Stdin, os.Stdout, os.Stderr)) }

// isWorkerReplay 는 `fd hook worker-replay …` 인가다(SplitHarnessFlag 앞뒤 어디서 불러도 같다 - 그 플래그는 hook 뒤 이름을 안 바꾼다).
func isWorkerReplay(args []string) bool {
	return len(args) >= 2 && args[0] == "hook" && args[1] == "worker-replay"
}

// run 은 시험이 부르는 진입점이다. os.Exit 를 여기 두지 않는 이유가 그것이다.
func run(args []string, env func(string) (string, bool), stdin io.Reader, stdout, stderr io.Writer) int {
	log := newLogger(env, stderr)
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	// ★ 언어는 **출력 경계**에서 입힌다(internal/lang). 클라이언트 명령의 stdout 을 줄 단위로
	// 번역한다. mcp·hook 의 stdout 은 JSON 계약이라 여기서 감싸지 않는다 — 그 둘은 JSON 을
	// 만들기 전의 글에 따로 입힌다(mcpsrv.Server·App.lang). stderr 는 로그라 안 건드린다.
	// worker-replay 는 hook 아래 있지만 사람이 부르는 명령이다 - 언어 · 첨부 꼬리를 사람 명령과 같이 입힌다.
	human := args[0] != "mcp" && args[0] != "hook" || isWorkerReplay(args)
	if human && args[0] != "serve" {
		lw := lang.FromEnv(env).Writer(stdout)
		defer lw.Flush()
		stdout = lw
	}
	ctx := context.Background()

	switch args[0] {
	case "serve":
		return runServe(ctx, args[1:], env, log)
	case "selfcheck":
		// ★ App 을 만들지 않는다. 이 명령은 재기동 검증의 피험자라, 서버 도달·세션 열기
		// 같은 축이 끼면 그 축의 실패가 "새 판이 고장났다"로 오독된다.
		return runSelfcheck(args[1:], env, stdout)
	case "agent":
		// ★ App 을 만들지 않는다. agent 는 저장소 좌표 · 세션 축과 무관하게 설정의 서버 항목 전부를 돈다.
		return runAgent(ctx, args[1:], env, stdout, log)
	case "deploy-diff":
		// 갱신 사슬이 내리기 전에 새 판의 migrate 컨테이너로 부른다 - 원장 · 서버에 안 붙는다.
		return runDeployDiff(args[1:], stdin, stdout)
	case "-h", "--help", "help":
		fmt.Fprint(stdout, usage)
		return 0
	case "version":
		// migrate 의 하위 동사 목록을 함께 낸다 - 그 동사를 모르는 옛 바이너리는 남은 인자를 버리고 판 맞추기로 가므로(README 「부모 카드(서브태스크)」),
		// 원장에 치기 전에 이 줄로 판을 본다. 옛 판은 `fd api=` 뒤에 아무것도 없다.
		fmt.Fprintf(stdout, "fd api=%s migrate=%s\n", service.APIVersion, strings.Join(migrateSubcommandNames(), ","))
		return 0
	}

	// ★ 관측의 셋(--background 훅 자식 · --status · --off/--on)은 일반 초기화 **전에** 갈린다 - newApp 은 저장소 좌표를 기한 없는 git 으로
	// 풀고(resolveProject), 훅 자식은 프로세스 시작부터 한 기한이어야 하며, --status 는 git · 네트워크를 안 부른다(observe.go).
	if args[0] == "observe" {
		if code, ok := runObserveEarly(args[1:], env, stdout, log); ok {
			return code
		}
	}

	// ★ --harness 는 **전역**이다. hook 도 mcp 도 같은 선언을 받아야 하고, 서브명령마다
	// 따로 파싱하면 한 곳만 고칠 때 조용히 어긋난다(DESIGN 「14. 하네스 축」 ②).
	harness, args := SplitHarnessFlag(args)
	human = args[0] != "mcp" && args[0] != "hook" || isWorkerReplay(args)
	// ★ 주 트리 막기는 편집마다 동기로 도는 훅이라 newApp(저장소 git · 기기 id · 클라이언트 초기화) **전에** 갈린다 - 판정은 설정 파일과
	// 파일시스템만 읽는다(hook_main_tree.go).
	if len(args) >= 2 && args[0] == "hook" && args[1] == "main-tree-guard" {
		return runMainTreeGuard(env, stdin, stdout, log)
	}

	cwd, cwdErr := os.Getwd()
	if cwdErr != nil {
		// cwd 가 세션의 워크트리다(설계 §13). 못 읽으면 좌표가 없다 — 다만 훅은 그래도 살아야 한다.
		log.Error("cwd 를 읽지 못했다", "error", cwdErr.Error())
	}
	app := newApp(env, log, cwd, stdin)
	app.harness = harness
	if app.notice != "" {
		log.Warn("클라이언트 초기화 경고", "reason", app.notice)
	}

	// ★ 사람 셸 명령의 첨부 꼬리는 여기 한 자리에서 찍는다(쓰기 명령마다 찍으면 아웃박스 · 거절 갈래에서 빠진다). mcp · hook 은 stdout 이
	// JSON 계약이라 각자 자기 결과에 싣는다(mcpsrv 꼬리 · 닫기 훅 결과 줄).
	if human {
		defer app.printAttachTail(stdout)
		app.obsHuman = stderr // 요청 전 관측의 건너뜀 · 실패 한 줄은 사람 CLI 에만(observe_seam.go)
		app.errOut = stderr   // --json 의 stdout 바이트를 안 바꾸는 부가 한 줄(fd inbox 의 옛 서버 안내)
	}
	switch args[0] {
	case "mcp":
		// ★ MCP 는 자기 이름의 로거를 **새로 만든다.** 기존 로거에 덧칠하면
		// JSON 한 줄에 service.name 이 두 값으로 실린다(중복 키 처리는 파서마다 다르다).
		return runMCP(ctx, app, newLoggerNamed(env, stderr, "flightdeck-mcp"), stdin, stdout)

	case "hook":
		if len(args) < 2 {
			log.Error("훅 이름이 없다", "error", "fd hook <"+strings.Join(HookNames, "|")+">")
			return 0 // ★ fail-open. 인자가 틀려도 세션을 막지 않는다
		}
		// worker-replay 는 훅이 아니라 사람이 부르는 복구 명령이다(종료 코드가 결과 - 훅의 fail-open 이 아니다, hook_worker_replay.go).
		if isWorkerReplay(args) {
			return app.runWorkerReplay(ctx, args[2:], stdout)
		}
		// settle 은 훅이 아니라 UserPromptSubmit 이 띄우는 분리 자식이다(숨은 하위 명령 - 채팅 답 정산, settle.go). 늘 0 이다.
		if args[1] == "settle" {
			return app.runSettle(ctx, args[2:])
		}
		return app.runHook(ctx, args[1], stdin, stdout)
	case "attach":
		return app.runAttach(ctx, args[1:], stdout)
	case "status":
		return app.runStatus(ctx, args[1:], stdout)
	case "open":
		return app.runOpen(ctx, args[1:], stdout)
	case "beat":
		return app.runBeat(ctx, args[1:], stdout)
	case "note":
		return app.runNote(ctx, args[1:], stdout)
	case "next":
		return app.runNext(ctx, args[1:], stdout)
	case "pick":
		return app.runPick(ctx, args[1:], stdout)
	case "add":
		return app.runAdd(ctx, args[1:], stdout)
	case "finish":
		return app.runFinish(ctx, args[1:], stdout)
	case "close":
		return app.runClose(ctx, args[1:], stdout)
	case "move":
		return app.runMove(ctx, args[1:], stdout)
	case "label":
		return app.runLabel(ctx, args[1:], stdout)
	case "assign":
		return app.runAssign(ctx, args[1:], stdout)
	case "inbox":
		return app.runInbox(ctx, args[1:], stdout)
	case "parent":
		return app.runParent(ctx, args[1:], stdout)
	case "amend":
		return app.runAmend(ctx, args[1:], stdout)
	case "show":
		return app.runShow(ctx, args[1:], stdout)
	case "after":
		return app.runAfter(ctx, args[1:], stdout)
	case "land":
		return app.runLand(ctx, args[1:], stdout)
	case "lane":
		return app.runLane(ctx, args[1:], stdout)
	case "claim":
		return app.runClaim(ctx, args[1:], stdout)
	case "project":
		return app.runProject(ctx, args[1:], stdout)
	case "server":
		return app.runServer(ctx, args[1:], stdout)
	case "alloc":
		return app.runAlloc(ctx, args[1:], stdout)
	case "observe":
		return app.runObserve(ctx, args[1:], stdout)
	case "setup":
		return app.runSetup(ctx, args[1:], stdout)
	case "login":
		return app.runLogin(ctx, args[1:], stdout)
	case "logout":
		return app.runLogout(ctx, args[1:], stdout)
	case "whoami":
		return app.runWhoAmI(ctx, args[1:], stdout)
	case "doctor":
		return app.runDoctor(ctx, args[1:], stdout)
	case "admin":
		return app.runAdmin(ctx, args[1:], stdout)
	case "migrate":
		return app.runMigrate(ctx, args[1:], stdout)
	case "import":
		return app.runImport(ctx, args[1:], stdout)
	case "export":
		return app.runExport(ctx, args[1:], stdout)
	default:
		fmt.Fprintf(stderr, "모르는 명령: %s\n\n%s", clip(args[0], 40), usage)
		return 2
	}
}

// newLogger 는 이 프로세스의 구조화 로거다. **stderr 로만 낸다** —
// stdout 은 MCP 프로토콜과 훅 계약이 쓰는 자리라 한 줄이라도 섞이면 그 둘이 통째로 깨진다.
func newLogger(env func(string) (string, bool), stderr io.Writer) *slog.Logger {
	return newLoggerNamed(env, stderr, "flightdeck")
}

// newLoggerNamed 는 service.name 을 골라 로거를 **새로 만든다.**
//
// ★ 이 파일이 그 필드를 거는 **유일한 자리**다(설계 규율: 라이브러리 계층 api·service·web 은
// 받은 로거를 그대로 쓴다). 이름이 달라야 하는 프로세스는 기존 로거에 덧칠하지 않고
// 여기서 새로 만든다 — 덧칠하면 JSON 한 줄에 같은 키가 **다른 값으로** 두 번 들어가고,
// 중복 키의 처리는 파서마다 다르다. 그러면 수집기 판올림 한 번에
// "어느 프로세스가 무엇을 했나"라는 축이 조용히 사라진다.
func newLoggerNamed(env func(string) (string, bool), stderr io.Writer, service string) *slog.Logger {
	level := slog.LevelInfo
	if v, ok := env("FD_LOG"); ok {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "debug":
			level = slog.LevelDebug
		case "warn":
			level = slog.LevelWarn
		case "error":
			level = slog.LevelError
		}
	}
	return slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: level})).
		With("service.name", service)
}

// SplitHarnessFlag 는 인자에서 `--harness <이름>`(과 `--harness=<이름>`)을 떼어낸다. 순수 함수다.
//
// ★ 하네스는 **선언**이지 관측이 아니다(DESIGN 「14. 하네스 축」 ②) — 환경변수로 받으면
// 중첩 실행에서 상속되어 거짓말한다. 인자는 상속되지 않으므로 그 축이 원리적으로 안 샌다.
//
// 모르는 이름이어도 여기서 거절하지 않는다. 훅은 fail-open 이고(인자가 틀려도 세션을 막지
// 않는다), 모르는 이름의 처리는 ResolveIdentityAs 가 경고로 말한다 — 판정은 한 자리에 둔다.
func SplitHarnessFlag(args []string) (harness string, rest []string) {
	rest = make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--harness":
			if i+1 < len(args) {
				harness = strings.TrimSpace(args[i+1])
				i++
			}
		case strings.HasPrefix(a, "--harness="):
			harness = strings.TrimSpace(strings.TrimPrefix(a, "--harness="))
		default:
			rest = append(rest, a)
		}
	}
	return harness, rest
}
