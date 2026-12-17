package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/api"
	"github.com/kweiza/flightdeck/internal/buildinfo"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/mcpsrv"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/observe"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/window"
)

// 클라이언트 서브명령 — **전부 REST 를 친다.** 서비스 계층을 직접 부르지 않는다.
//
// 이유는 하나다: 다른 머신에서도 같은 바이너리가 돌아야 한다. 직접 부르면
// 서버 머신에서만 도는 명령이 생기고, 그 비대칭은 반드시 사고가 된다.

type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	return fs
}

// bodyFlagHelp 는 `--body` 의 도움말 문구다. **셋이 같은 문구를 쓴다.**
//
// ★ 문구를 상수로 두는 이유는 이 항목이 준 교훈 그대로다. 앞서 add 는 이 문구를 걸어 놓고
// 읽는 코드가 없었고, note 는 코드를 고친 뒤에도 문구가 옛 동작("비면 읽는다")을 말하고 있었다.
// 문구와 동작이 각자 세 벌이면 어긋난 벌을 아무도 못 센다.
const bodyFlagHelp = "본문(`-` 이면 stdin 에서 읽는다)"

// resolveBody 는 `--body` 값을 푼다. **`-` 일 때만 stdin 을 읽는다.**
//
// ★ 본문이 없다고 stdin 을 읽지 않는다. 앞선 판은 본문이 비면 stdin 을 EOF 까지 읽었고,
// 그래서 **stdin 이 열려 있는 곳에서는 영원히 멈췄다** — 훅과 에이전트의 Bash 도구가
// 정확히 그 환경이다(스모크에서 3분 넘게 멈췄다). 더 나쁜 것은 훅 경로다: 거기 stdin 은
// 훅 JSON 페이로드라, 읽으면 그것을 판단 본문으로 삼는다.
// 단위 시험은 이 축을 원리적으로 못 본다 — 시험은 본문을 주거나 이미 닫힌 리더를 쓴다.
//
// ★ **이 판정을 사본으로 두지 않는다.** note·finish 가 같은 열 줄을 각자 들고 있었고
// add 는 아예 안 들고 있어서, `fd add --body -` 가 오류도 없이 `-` 한 글자를 본문으로
// 저장했다. 그렇게 등록된 항목 하나(fd-item-move)는 고칠 방법이 없어 폐기됐는데
// **id 는 전역 유일이라 회수되지 않아 그 이름이 영구히 죽었다.**
// 이 레포는 "같은 판정을 두 자리에 두면 한쪽만 고칠 때 조용히 어긋난다"를 세 번 겪었다.
func (a *App) resolveBody(flagValue string) string {
	if flagValue != "-" {
		return flagValue
	}
	// stdin 읽기는 **명시적으로 요청했을 때만** 한다.
	b, err := io.ReadAll(io.LimitReader(a.stdin, 4<<20))
	if err != nil {
		return ""
	}
	return string(b)
}

// TakeFirstPositional 은 맨 앞의 위치 인자를 떼어낸다. 순수 함수다.
//
// ★ 표준 flag 패키지는 **첫 비플래그 인자에서 파싱을 멈춘다.** 그래서
// `fd finish <id> --body …` 를 그대로 넘기면 --body 가 플래그가 아니라 위치 인자가 되고,
// 본문이 빈 채로 거절당한다 — 사용자에게는 "본문을 줬는데 안 받는다"로 보인다.
// 이 함수가 그 순서를 양쪽 다 받게 만든다: 앞에 와도 뒤에 와도 같은 뜻이다.
func TakeFirstPositional(args []string) (pos string, rest []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args[0], args[1:]
	}
	return "", args
}

// TakeLeadingPositionals 는 맨 앞에서부터 이어지는 위치 인자를 **전부** 떼어낸다.
// TakeFirstPositional 과 같은 순서 문제(위/뒤 어느 쪽에 플래그가 와도 같은 뜻)를
// 여러 개의 위치 인자로 확장한 판이다 — `fd pick <id> <id>… [--flags]` 를 받으려면
// 첫 번째 하나만 떼는 것으로는 부족하다: 둘째 id 가 그대로 "모르는 플래그"로 보여
// flag.Parse 가 죽거나, 최악의 경우 조용히 버려진다(바로 이 태스크가 닫는 결함이다).
//
// ★ **`args[:i:i]` 로 자른다** — 3-인덱스 슬라이스라 cap 이 len 과 같아진다.
// `args[:i]` 로 두면(리뷰 라운드 1 finding 3) cap 이 호출자의 원본 배열 끝까지
// 남고, 호출부가 이 반환값에 `append` 하면 그 배열의 뒤쪽(=rest 가 가리키는 바로 그
// 메모리)을 덮어쓴다. 지금은 `run()` 이 args 를 다시 안 읽어 우연히 안 터졌을 뿐이다 —
// 호출부가 하나라도 늘면 그 순간 조용히 값이 바뀐다. cap 을 끊으면 append 가 항상
// 새 배열을 할당해 이 위험이 원천적으로 없다.
func TakeLeadingPositionals(args []string) (pos []string, rest []string) {
	i := 0
	for i < len(args) && !strings.HasPrefix(args[i], "-") {
		i++
	}
	return args[:i:i], args[i:]
}

// nonBlankPositionals 는 다듬으면 빈 문자열이 되는 항목을 골라낸다. 순수 함수다.
//
// ★ 왜 필요한가(리뷰 라운드 1 finding 1 — CRITICAL). `len(itemIDs) == 0` 만으로는
// `fd pick "   "` 를 못 거른다: 슬라이스 길이는 1이라 통과하고, 그 공백이 그대로
// URL 경로에 실려 `/api/v1/items/   /claim` 이 되어 서버가 **추천 경로**로 떨어진다.
// 그러면 아무것도 안 집었는데 종료코드 0·"브랜치: wa"·워크트리 명령이 나온다 —
// 이 태스크가 닫으려던 바로 그 모양("성공했다고 말하지만 아무것도 안 집었다")이
// 공백 인자 한 자리로 되살아난다. 옛 코드는 `strings.TrimSpace(itemID) == ""` 로
// 이 축을 봤는데, 다중 인자로 옮기며 그 트림을 빠뜨렸다.
func nonBlankPositionals(ids []string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if strings.TrimSpace(id) != "" {
			out = append(out, id)
		}
	}
	return out
}

// runStatus 는 `fd status` 다. 서버 상태 배너 + 보드.
func (a *App) runStatus(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("status")
	// ★ `--project` 는 워크스페이스 멤버의 보드를 연다. 명부 밖 이름은 **서버가** 거절한다
	//   — 이 프로세스는 명부를 안 본다(App.TargetProject 의 주석).
	project := fs.String("project", "", "워크스페이스 멤버 프로젝트의 보드를 본다(비면 이 세션의 것)")
	workspace := fs.Bool("workspace", false, "형제 프로젝트의 한 줄 요약(세션·선점·큐·자원)을 함께 낸다")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	a.cli.Flush(ctx)
	banner, _ := a.ServerBanner(ctx)
	if banner != "" {
		fmt.Fprintln(out, banner)
	}
	// 복구 대기(서버가 자격증명을 영구로 거절한 아웃박스 묶음)는 보드를 여는 자리에도 낸다 - doctor 를 안 부르는 사람은 판단이
	// 서버에 안 갔다는 것을 볼 길이 없다. 줄은 doctor 와 같은 한 함수다(Outbox.RecoveryNotes).
	if pend, err := a.cli.Outbox.List(); err == nil {
		for _, line := range a.cli.Outbox.RecoveryNotes(pend) {
			fmt.Fprintln(out, line)
		}
	}
	// ★ 세션을 먼저 연다. 그것이 **프로젝트를 등록하는 유일한 경로**라서다 —
	//   안 열면 처음 쓰는 저장소에서 보드가 404 로 끊기고, 그 404 는
	//   "프로젝트가 없다"라고만 말해 무엇을 해야 하는지 알려주지 않는다.
	//   실패해도 진행한다: 조회는 세션 없이도 성립한다.
	self, serr := a.sessionID(ctx, "")
	if serr != nil {
		a.log.Warn("status: 세션 좌표를 못 얻었다", "reason", clip(serr.Error(), 200))
	}
	v, staleBanner, _, err := a.Board(ctx, self, BoardQuery{Project: *project, Workspace: *workspace})
	if err != nil {
		if staleBanner != "" && banner == "" {
			fmt.Fprintln(out, staleBanner)
		}
		fmt.Fprintf(out, "보드를 못 냈다: %v\n", err)
		return 1
	}
	fmt.Fprintln(out, mcpsrv.RenderBoard(v, mcpsrv.BoardRenderOptions{Self: self, Now: a.now(), Detail: true}))
	return 0
}

// runOpen 은 `fd open` 이다.
func (a *App) runOpen(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("open")
	label := fs.String("label", "", "표시용 라벨(어떤 필터의 축도 아니다)")
	session := fs.String("cc-session", "", "Claude Code 세션 id(비면 환경에서 읽는다)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	a.cli.Flush(ctx)
	cc, why := a.sessionAxis(*session, "open")
	if why != "" {
		fmt.Fprintln(out, why)
		return 1
	}
	if cc == "" {
		fmt.Fprintf(out, "%s 를 못 읽었다 — 그 탐지가 깨진 것이다(fd doctor 가 그 축을 잰다). 지어내지 않는다.\n", a.sessionEnvName())
		return 1
	}
	res, stale, err := a.OpenSession(ctx, cc, *label)
	if err != nil {
		fmt.Fprintf(out, "세션 열기 실패: %v\n", err)
		return 1
	}
	if stale {
		fmt.Fprintln(out, StaleBanner(a.now(), a.cli.cache().LastContact(), a.cli.URL))
	}
	verb := "재개"
	if res.Created {
		verb = "신규"
	}
	fmt.Fprintf(out, "세션 %s(%s) · 프로젝트 %s · 브랜치 %s\n",
		verb, res.Session.ID, res.Project.ID, orDash(res.Branch))
	if len(res.Claims) > 0 {
		fmt.Fprintf(out, "이미 쥐고 있는 항목: %s\n", strings.Join(res.Claims, " "))
	}
	if line := mcpsrv.ConversationClaimsLine(res.ConversationClaims); line != "" {
		fmt.Fprintln(out, line)
	}
	fmt.Fprintln(out, mcpsrv.FormatFreshness(res.Derived))
	// ★ FormatFreshness 는 수만 낸다 — 못 읽은 축의 이름은 따로 낸다(그 함수 독스트링을
	// 보라). `open` 은 세션이 처음 보는 화면이라, 이름이 없으면 유령 카드 같은 결함을
	// 세션이 이 시점에 못 알아채고 넘어간다.
	for _, line := range mcpsrv.RenderFailureAxes(res.Derived, mcpsrv.FailureAxisBriefLimit) {
		fmt.Fprintln(out, line)
	}
	a.printTail(ctx, out)
	return 0
}

// runBeat 는 `fd beat` 다. 훅이 부르는 것과 같은 경로다.
func (a *App) runBeat(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("beat")
	kind := fs.String("kind", "mcp", "prompt|tool|mcp|commit|push")
	session := fs.String("cc-session", "", "Claude Code 세션 id")
	var paths stringList
	fs.Var(&paths, "path", "이번에 만진 경로(여러 번 줄 수 있다)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	sess, err := a.sessionID(ctx, *session)
	if err != nil {
		fmt.Fprintln(out, FailureLine("신호를 못 보냈다", err, nil))
		return 1
	}
	res, err := a.cli.Write(ctx, "beat",
		"/api/v1/sessions/"+urlPath(sess)+"/signals", beatReq{Kind: *kind, Paths: paths})
	if err != nil {
		fmt.Fprintln(out, FailureLine("신호를 못 보냈다", err, nil))
		return 1
	}
	if !res.Sent {
		fmt.Fprintf(out, "%s: %s\n", res.Mode, res.Reason)
		return 0
	}
	fmt.Fprintf(out, "신호 %s 기록(경로 %d)\n", *kind, len(paths))
	return 0
}

// runNote 는 `fd note` 다. **오프라인에서도 성공한다**(아웃박스).
func (a *App) runNote(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("note")
	kind := fs.String("kind", "", "handoff|decision|blocked|ask|now|rejected|not-done|verified|draft")
	title := fs.String("title", "", "제목")
	body := fs.String("body", "", bodyFlagHelp)
	item := fs.String("item", "", "연결할 항목 id")
	// ★ 이 플래그가 없으면 거절이 **막힌 길을 가리킨다**. 서버는 동명 항목이 여러
	//   프로젝트에 있을 때 "item_project 로 못박아라"로 거절하는데, CLI 에 그 인자가
	//   없으면 사용자는 그 말을 듣고도 할 수 있는 게 없다. 이 저장소의 프로젝트 좌표는
	//   cwd 가 정하므로(a.proj.ID) 저쪽 저장소로 cd 하는 것이 유일한 우회로였고,
	//   그 우회로는 저쪽 프로젝트에 세션 카드를 하나 연다.
	itemProject := fs.String("item-project", "", "그 항목이 다른 프로젝트의 것일 때만 쓴다(평소엔 비운다)")
	// ★ REST·MCP 에는 있었고 여기만 없었다. 판단은 추가 전용이라 덮어쓰기가 아니라
	//   새 행이 옛 행을 가리키는 방식이다(DESIGN §3 J 계층).
	supersedes := fs.String("supersedes", "", "정정 대상 판단 id. 덮어쓰기는 없다 — 새 행이 옛 행을 가리킨다")
	session := fs.String("cc-session", "", "Claude Code 세션 id")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	text := a.resolveBody(*body)
	if strings.TrimSpace(text) == "" {
		fmt.Fprintln(out, "판단 본문이 비었다 — 무엇을 왜 그렇게 했는지가 이 표의 존재 이유다. 한 줄이라도 남겨라.")
		return 2
	}
	a.cli.Flush(ctx)
	sess, _ := a.sessionID(ctx, *session) // 세션을 못 얻어도 판단은 남긴다(세션 없는 판단이 없는 판단보다 낫다)
	a.cli.Session = sess
	res, err := a.cli.Write(ctx, "note", "/api/v1/judgments", noteReq{
		Project: a.proj.ID, SessionID: sess, Kind: *kind,
		Title: *title, Body: text, ItemID: *item, ItemProject: *itemProject,
		Supersedes: strings.TrimSpace(*supersedes),
	})
	if err != nil {
		fmt.Fprintln(out, FailureLine("판단을 못 남겼다", err, nil))
		return 1
	}
	if !res.Sent {
		fmt.Fprintf(out, "서버 미도달 — 아웃박스에 쌓았다(%s).\n%s\n", res.Mode, res.Reason)
		return 0
	}
	var nr service.NoteResult
	if err := json.Unmarshal(res.Body, &nr); err != nil {
		fmt.Fprintf(out, "저장은 됐으나 응답 해석 실패: %v\n", err)
		return 0
	}
	fmt.Fprintln(out, mcpsrv.RenderNote(nr))
	a.printTail(ctx, out)
	return 0
}

// runNext 는 `fd next` 다. **선점하지 않는다.**
func (a *App) runNext(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("next")
	session := fs.String("cc-session", "", "Claude Code 세션 id")
	project := fs.String("project", "", "워크스페이스 멤버 프로젝트에 건다(비면 이 세션의 것). 명부 밖 이름은 서버가 거절한다")
	workspace := fs.Bool("workspace", false, "형제 프로젝트의 큐 미리보기를 함께 낸다 — **추천이 아니다**(적격 판정을 안 돌린다)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	a.cli.Flush(ctx)
	sess, err := a.sessionID(ctx, *session)
	if err != nil {
		fmt.Fprintf(out, "추천을 못 받았다: %v\n", err)
		return 1
	}
	path := fmt.Sprintf("/api/v1/items/next?project=%s&session_id=%s&workspace=%t",
		urlValue(a.TargetProject(*project)), urlValue(sess), *workspace)
	rr, err := a.cli.Read(ctx, path)
	if err != nil {
		if rr.Banner != "" {
			fmt.Fprintln(out, rr.Banner)
		}
		fmt.Fprintf(out, "추천을 못 받았다: %v\n", err)
		return 1
	}
	if !rr.Fresh {
		fmt.Fprintln(out, rr.Banner)
		fmt.Fprintln(out, "아래는 캐시된 추천이다 — **선점은 아직 아무것도 안 됐다.**")
	}
	var res service.PickResult
	if err := json.Unmarshal(rr.Body, &res); err != nil {
		fmt.Fprintf(out, "추천 응답 해석 실패: %v\n", err)
		return 1
	}
	fmt.Fprintln(out, mcpsrv.RenderPick(res, a.now()))
	a.printTailWith(ctx, out, mcpsrv.PickOverlapTail(res))
	return 0
}

// runPick 은 `fd pick <id> [<id>…]` 다. **오프라인에서는 거절된다.**
//
// ★ 인자가 여럿이면 **묶음 선점**이다 — 첫째가 선두(브랜치가 되는 id)이고 나머지는
// item_ids 로 그대로 실어 보낸다(claimReq.ItemIDs). 예전에는 TakeFirstPositional +
// fs.Arg(0) 로 딱 하나만 읽어, `fd pick c1 c2` 를 주면 c2 가 **말도 없이 버려지고**
// 종료코드는 0 이었다 — 추천 응답이 item_ids 로 묶음을 프리스크라이브하는 지금,
// 그 침묵은 "선점됐다고 믿고 시작했는데 실은 c2 를 아무도 안 쥔" 사고로 직행한다.
//
// ★ 인자 하나는 **item_ids 를 아예 안 싣는다**(claimReq.ItemIDs 가 비어 nil).
// 오늘까지의 단독 선점·재개 경로와 문자 그대로 같은 요청을 보내야 하기 때문이다 —
// service.PickInput.ItemIDs 가 1개짜리로 차 있어도 pickBundle 이 pickExplicit 과
// 같은 결과를 내긴 하지만(태스크 8), 요청 자체를 다르게 만들 이유가 없다.
// pickArgs 는 `fd pick` 의 인자다(parsePickArgs).
type pickArgs struct {
	ids                     []string
	session, project, leave string
	leaving                 bool // --leave 를 줬다(빈 사유도 - 사유 판정은 서버 몫이다)
	take                    bool // --take: 이 창의 앞 대화가 쥔 선점 하나를 넘겨받는다(takeClaim)
}

// parsePickArgs 는 `fd pick` 의 인자를 읽는다: 읽었으면 (값, "", 0), 아니면 (_, 사유 한 줄, 종료 코드)다. runPick 과 칠 명령의 왕복 시험이
// 이 하나를 지난다(서버 · 렌더가 내는 `fd pick …` 명령이 사람이 붙여 넣었을 때 그 글자 그대로 읽히는가).
func parsePickArgs(args []string) (pickArgs, string, int) {
	fs := newFlagSet("pick")
	session := fs.String("cc-session", "", "Claude Code 세션 id")
	project := fs.String("project", "", "워크스페이스 멤버 프로젝트에 건다(비면 이 세션의 것). 명부 밖 이름은 서버가 거절한다")
	// ★ **반납은 닫기가 아니다.** 항목은 open 으로 살아 돌아가고 id·이력·after 가 남는다.
	// 이 손잡이가 없으면 사람이 finish(dropped) 로 때우는데, 그러면 id 가 바뀌어 이력이
	// 끊기고 일 없이 닫힌 항목 하나가 큐 수지에 완료로 쌓인다.
	leave := fs.String("leave", "", "내 선점을 놓는 사유(필수). 항목 id 를 함께 주면 그 하나만, 안 주면 쥔 전부를 놓는다")
	take := fs.Bool("take", false, "이 창의 앞 대화(/clear · 재개 전)가 쥔 선점 하나를 넘겨받는다. 항목 id 하나와만 쓴다")
	itemIDs, rest := TakeLeadingPositionals(args)
	if err := fs.Parse(rest); err != nil {
		return pickArgs{}, "", 2
	}
	// ★ **뒤에 남은 위치 인자도 합친다** — 비었을 때만 대신 쓰지 않는다. flag.Parse 는
	// 첫 비플래그 인자에서 멈추므로, `fd pick w1 --cc-session x w2` 처럼 id 사이에
	// 플래그가 끼면 앞에서 이미 w1 을 건졌어도 w2 는 fs.Args() 에 따로 남는다.
	// 여기서 안 합치면 이 갈래에서도 조용히 버려진다 — 이 태스크가 고치려는 사고 그대로다.
	//
	// ★ 합치는 것도 **같은 "-" 판정을 통과한 것만**이다(리뷰 라운드 1 finding 2).
	// flag.Parse 는 첫 비플래그 인자에서 멈추므로 그 뒤에 "-" 로 시작하는 오타가 있어도
	// (`fd pick ta --cc-session x tb --bogus`) fs.Args() 에 그대로 남는다. 이걸
	// 검증 없이 합치면 "--bogus" 가 항목 id 로 둔갑해 서버에 그대로 실려 가고,
	// 서버가 그것을 "못 찾음"으로 거절해도 **묶음의 나머지는 성공해 종료코드가 0** 이
	// 된다 — 같은 오타가 자리만 옮기면 통과하는 비대칭이라 여기서 막는다.
	tailIDs, leftover := TakeLeadingPositionals(fs.Args())
	itemIDs = append(itemIDs, tailIDs...)
	if len(leftover) > 0 {
		return pickArgs{}, fmt.Sprintf("플래그처럼 보이는 인자를 항목 id 자리로 못 읽었다: %s\n"+
			"플래그는 id 들 앞이나(맨 뒤 한 무더기로) 모아 써라 — id 사이에 있으면 그 뒤는 이 명령이 못 본다.",
			clip(leftover[0], 80)), 2
	}
	// ★ 길이만 보면 안 된다(리뷰 라운드 1 finding 1 — CRITICAL). `fd pick "   "` 는
	// len(itemIDs)==1 이라 통과했었고, 그 공백이 그대로 URL 에 실려 서버가
	// **추천 경로**로 떨어졌다 — 아무것도 안 집었는데 종료코드 0·"브랜치: …"·
	// 워크트리 명령이 나오는, 이 태스크가 닫으려던 바로 그 모양이다. 길이를 재기
	// 전에 반드시 다듬어 걸러낸다.
	pa := pickArgs{ids: nonBlankPositionals(itemIDs), session: *session, project: *project, leave: *leave,
		leaving: flagsSet(fs)["leave"], take: *take}
	// 안내의 틀 명령(judge.TakeCommand · PickCommand 의 자리표시)을 자리표시 그대로 셸 밖에서 나눠 넣어도 서버로 가지 않는다 - 카드 id 규칙에
	// 안 맞는 글이라 어떤 카드도 가리키지 않는다. 영어로 옮긴 틀(<item>)도 같은 꼴이다(judge.PlaceholderArg).
	if i := slices.IndexFunc(pa.ids, judge.PlaceholderArg); i >= 0 {
		return pickArgs{}, "항목 자리표시 " + pa.ids[i] + " 를 실제 항목 id 로 바꿔라", 2
	}
	// 넘겨받기는 항목 하나를 지목해서만이다 - 반납 · 묶음과 섞이면 어느 쪽도 하지 않는다(반납 갈래가 앞서 쥔 전부를 놓지 않게).
	if pa.take && (pa.leaving || len(pa.ids) != 1) {
		return pickArgs{}, judge.TakeOneItem + ": fd pick <항목> --take", 2
	}
	return pa, "", 0
}

func (a *App) runPick(ctx context.Context, args []string, out io.Writer) int {
	pa, msg, code := parsePickArgs(args)
	if code != 0 {
		if msg != "" {
			fmt.Fprintln(out, msg)
		}
		return code
	}
	itemIDs, session, project := pa.ids, &pa.session, &pa.project
	// 넘겨받기는 다른 갈래보다 먼저다(파서가 반납 · 묶음과 섞인 것을 이미 거절했다).
	if pa.take {
		return a.takeClaim(ctx, pa, out)
	}
	// ★ 반납 갈래는 항목 id 검사보다 **앞**이다 — id 없이 부르는 것이 정상 용법이기 때문이다
	// (쥔 전부를 놓는다). 뒤에 두면 `fd pick --leave "사유"` 가 "집을 항목을 줘라"로 거절된다.
	// 대상 프로젝트는 --project(비면 이 세션의 것)다 - 집기와 같은 좌표로 놓는다.
	if pa.leaving {
		return a.leaveClaim(ctx, *session, a.TargetProject(*project), itemIDs, pa.leave, out)
	}
	if len(itemIDs) == 0 {
		fmt.Fprintln(out, "집을 항목 id 를 줘라: fd pick <item-id> [<item-id>…] — 여럿이면 첫째가 선두(브랜치)다")
		return 2
	}
	a.cli.Flush(ctx)
	sess, err := a.requiredSession(ctx, *session, "pick")
	if err != nil {
		fmt.Fprintln(out, FailureLine("선점하지 못했다", err, nil))
		return 1
	}
	a.cli.Session = sess.ID
	req := claimReq{Project: a.TargetProject(*project), SessionID: sess.ID, SessionCC: sess.CC}
	req.Window, req.WindowCred, req.Visit = a.claimProof(a.harnessWindow(), sess.CC) // 남의 선점 거절에 넘겨받기 한 줄이 서게(표시 전용)
	if len(itemIDs) > 1 {
		req.ItemIDs = itemIDs // 선두 포함 전체 순서 — 경로는 선두(itemIDs[0])로 보낸다
	}
	res, err := a.cli.Write(ctx, "pick", "/api/v1/items/"+urlPath(itemIDs[0])+"/claim", req)
	if err != nil {
		fmt.Fprintln(out, FailureLine("선점하지 못했다", err, nil))
		return 1
	}
	// 섞인 판: 응답에 서버의 판정 표지가 없으면 경고 · 반납 명령(pickcaveat.go)
	return a.pickResultOut(ctx, out, res.Body, itemIDs, "선점", func(pr *service.PickResult) { pr.ServerCaveat = pickServerCaveat(*pr, req.Project) })
}

// pickResultOut 은 선점 응답 하나(지정 · 묶음 pick, 넘겨받기)의 해석 · 렌더 · 꼬리 · 대조다 - runPick 과 takeClaim 이 이 하나를 지난다(MCP 의
// pickResultText 와 같은 순서 - 표지가 하나 늘 때 한쪽만 고치지 않게). sent 는 요청이 지목한 항목, what 은 해석 실패 줄의 이름, fill 은
// 렌더 전에 응답에 덧붙일 클라이언트 몫(비면 없음)이다.
func (a *App) pickResultOut(ctx context.Context, out io.Writer, body []byte, sent []string, what string, fill func(*service.PickResult)) int {
	var pr service.PickResult
	if err := json.Unmarshal(body, &pr); err != nil {
		fmt.Fprintf(out, "%s 응답 해석 실패: %v\n", what, err)
		return 1
	}
	if fill != nil {
		fill(&pr)
	}
	fmt.Fprintln(out, mcpsrv.RenderPick(pr, a.now()))
	defer a.printTailWith(ctx, out, mcpsrv.PickOverlapTail(pr)) // 겹침 · 같은 일의 갈래 표지 줄은 MCP pick 과 같은 함수 · 렌더다
	// ★ **보낸 것과 돌아온 것을 대조한다.** 여기까지 오면 HTTP 는 200 이었지만
	// 그것은 "요청한 id 를 전부 다뤘다"를 뜻하지 않는다 — item_ids 를 모르는 구서버는
	// 그 필드를 조용히 버리고 경로의 선두 하나만 집는다(양쪽 api_version 이 "1" 이라
	// SkewBanner 도 안 뜬다). 그 응답을 그대로 렌더하고 0 을 내면 `fd pick a b c` 가
	// a 만 찍고 성공으로 끝난다 — b·c 는 아무도 안 쥔 채 이름조차 안 불린다.
	//
	// 종료코드를 1 로 낸다. 이 명령의 소비자는 사람만이 아니라 **스크립트와
	// 에이전트의 Bash 도구**이고, 그들이 읽는 유일한 기계 신호가 종료코드다.
	// 본문은 위에서 이미 냈다 — 선두는 실제로 집혔을 수 있으므로 지우지 않는다.
	if missing := judge.UnaccountedIDs(sent, pr.AccountedIDs()); len(missing) > 0 {
		fmt.Fprint(out, mcpsrv.RenderBundleUnaccounted(missing))
		return 1
	}
	return 0
}

// runAdd 는 `fd add` 다.
func (a *App) runAdd(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("add")
	id := fs.String("id", "", "항목 id(브랜치 이름·워크트리 디렉토리로 그대로 쓰인다)")
	project := fs.String("project", "", "워크스페이스 멤버 프로젝트에 건다(비면 이 세션의 것). 명부 밖 이름은 서버가 거절한다")
	title := fs.String("title", "", "제목")
	body := fs.String("body", "", bodyFlagHelp)
	session := fs.String("cc-session", "", "Claude Code 세션 id")
	parentID := fs.String("parent", "", "부모 카드 id(원장에 있어야 한다 - 그 카드에 부모가 있으면 그 뿌리 밑으로 편다)")
	parentProject := fs.String("parent-project", "", "부모가 다른 프로젝트(워크스페이스 멤버)의 것일 때만. 비면 이 항목과 같은 프로젝트")
	decision := fs.String("decision", "", decisionFlagHelp)
	lines := fs.String("lines", "", linesFlagHelp)
	var paths, labels, afterItems, afterSHAs stringList
	fs.Var(&paths, "path", "이 항목이 만질 경로")
	fs.Var(&labels, "label", "표시용 라벨")
	fs.Var(&afterItems, "after-item", "선행 항목 id")
	fs.Var(&afterSHAs, "after-sha", "랜딩된 선행 sha")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	// ★ 남은 인자는 어떤 쓰기 · 표지 조회보다 먼저 거절한다. 플래그 파서는 첫 비플래그 인자에서 멈추므로(`--path a b --parent root`)
	//   그 뒤 플래그가 통째로 버려진다 - 그대로 보내면 부모(뒤에 준 --parent)를 잃은 카드가 표지 확인 없이 생긴다.
	if fs.NArg() > 0 {
		fmt.Fprintf(out, "알 수 없는 인자 %q - 만들지 않았다(쓰기 0). 값이 여럿인 플래그는 플래그마다 다시 준다(--path a --path b)\n",
			clip(fs.Arg(0), 80))
		return 2
	}
	parent, why := parentFlags(fs, *parentID, *parentProject)
	if why != "" {
		fmt.Fprintln(out, why)
		return 2
	}
	dec, lin, cerr := parseCardFlags(flagsSet(fs), *decision, *lines)
	if cerr != nil {
		fmt.Fprintln(out, "만들지 않았다(쓰기 0): "+cerr.Error())
		return 2
	}
	var after []afterWire
	for _, v := range afterItems {
		after = append(after, afterWire{Item: v})
	}
	for _, v := range afterSHAs {
		after = append(after, afterWire{SHA: v})
	}
	// ★ add 도 셋 중 하나다. 앞서 여기만 안 읽어서 `-` 한 글자가 본문으로 저장됐다.
	text := a.resolveBody(*body)

	// ★ 부모를 실은 등록은 서버의 능력 표지부터 - CLI 에서는 세션 열기(POST)보다도 먼저다(거절이면 이 실행의 쓰기 0, addparent.go).
	if parent != nil {
		if err := a.requireItemParent(ctx); err != nil {
			fmt.Fprintln(out, "항목을 만들지 않았다: "+err.Error())
			return 1
		}
	}
	sess, serr := a.sessionID(ctx, *session)
	// ★ 세션 축(--cc-session · 하네스 세션 환경 · 환경 부딪힘)이 있는데 세션을 못 열었으면(거절 · 오류) 등록을 보내지 않는다. 빈 세션으로
	//   보내면 「세션의 등록」이 「세션 없는 쓰기」로 바뀌어 세션 몫 관문(세션 범위 · 기기)을 건너뛰고, 서버는 그것을 사람이 만든 새 카드로
	//   알린다(알림 원장의 add). 세션 축이 없는 등록(세션 밖의 사람 셸)만 세션 없이 보낸다. 까닭은 상태 · 알려진 코드만 싣는다(diagOf -
	//   앞단이 되비친 본문을 옮기지 않는다).
	if serr != nil && a.hasSessionAxis(*session) {
		fmt.Fprintln(out, "항목을 만들지 않았다(등록 POST 0): 이 세션(--cc-session · 세션 환경)을 열지 못했다("+diagOf(serr)+
			") - 세션 없는 사람 카드로 보내지 않는다. fd doctor 로 본 뒤 다시 불러라")
		return 1
	}
	a.cli.Session = sess
	target := a.TargetProject(*project)
	res, err := a.cli.Write(ctx, "add", "/api/v1/items", addReq{
		Project: target, SessionID: sess, ID: *id, Title: *title, Body: text,
		Paths: paths, Labels: labels, After: after, Parent: toParentWire(parent),
		Decision: dec, Lines: lin,
	})
	if err != nil {
		fmt.Fprintln(out, FailureLine("항목을 못 만들었다", err, nil))
		return 1
	}
	r, err := decodeAddResponse(res.Body)
	if err != nil {
		fmt.Fprintln(out, undecodedAddLine(err, parent, a.TargetProject(""), target, *id))
		if parent == nil && errors.Is(err, errAddUndecodable) {
			return 0 // 옛 동작 그대로 - 부모 없는 등록은 응답만 못 읽었을 뿐 만들어졌다
		}
		return 1
	}
	// ★ mcpsrv.RenderAdd 로 낸다 — MCP 도구 뒤에 있는 CLI 명령은 **같은 렌더러**를 쓴다.
	//
	// 앞선 판은 여기서 한 줄("항목 X 등록 — 제목 (선행 N · 경로 M)")을 손으로 짰고,
	// 그래서 `fd add` 를 친 사람은 RenderAdd 가 내는 것을 **하나도 못 봤다**:
	// 어느 프로젝트에 들어갔는지 · 되돌리는 명령(`fd move`) · 본문을 고치는 수단(`amend`).
	// 그 셋은 RenderAdd 의 주석이 실측 사고로 적어 둔 것이다 — 항목 10건이 남의
	// 프로젝트에 등록됐고 그중 하나는 id 가 전역 유일이라 이름이 영구히 죽었다.
	// MCP 세션은 그 경고를 받고 사람은 못 받는 비대칭이 정확히 그 사고의 조건이다.
	//
	// 같은 결함이 label 에도 있었다(2026-08-12 최종 전수 리뷰가 잡았다). 이 갈림을
	// 기계로 막는 것이 cmd/fd/renderer_pairing_test.go 다.
	fmt.Fprint(out, mcpsrv.RenderAdd(r))
	if line := mcpsrv.ParentUnconfirmedLine(a.TargetProject(""), parent, r.Item); line != "" {
		fmt.Fprint(out, line)
		return 1
	}
	return 0
}

// parentFlags 는 `--parent` · `--parent-project` 를 부모 좌표로 읽는다(아니면 사유 - 쓰기 0, 종료 2). 준 칸은 다듬지 않는다:
// 빈 `--parent ""` 를 「부모 없음」으로 접지 않고(명시했지만 비었다), `--parent-project` 만 준 것도 거절한다. 프로젝트가 비면 서버가
// 이 항목의 프로젝트로 읽는다.
func parentFlags(fs *flag.FlagSet, item, project string) (*model.ItemRef, string) {
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	switch {
	case !set["parent"] && !set["parent-project"]:
		return nil, ""
	case !set["parent"]:
		return nil, "--parent-project 는 --parent 와 함께만 쓴다 - 만들지 않았다(쓰기 0)"
	case strings.TrimSpace(item) == "":
		return nil, "--parent 가 비었다 - 만들지 않았다(쓰기 0). 부모 없이 만들려면 --parent 를 빼라"
	case set["parent-project"] && strings.TrimSpace(project) == "":
		return nil, "--parent-project 가 비었다 - 만들지 않았다(쓰기 0). 같은 프로젝트의 부모면 --parent-project 를 빼라"
	}
	return &model.ItemRef{Project: project, Item: item}, ""
}

// runFinish 는 `fd finish <id>` 다.
func (a *App) runFinish(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("finish")
	outcome := fs.String("outcome", "done", "done|dropped")
	project := fs.String("project", "", "워크스페이스 멤버 프로젝트에 건다(비면 이 세션의 것). 명부 밖 이름은 서버가 거절한다")
	title := fs.String("title", "", "판단 제목")
	body := fs.String("body", "", "핸드오프 "+bodyFlagHelp)
	closeReason := fs.String("close-reason", "", "dropped 면 필수")
	// ★ 왜 JSON 인가. 후속은 중첩 구조다(paths·labels·after 배열) — 평평한 반복 플래그로는
	// after 의 세 갈래(item·sha·job)를 표현할 수 없고, 표현 못 하는 축은 조용히 사라진다.
	// stdin 은 --body 가 이미 쓰므로(`--body -`) 여기서 또 요구할 수 없다.
	followups := fs.String("followups", "",
		`이번에 나온 후속(JSON 배열, 또는 @<파일경로>). 예: [{"id":"x","title":"t","body":"b","paths":["a.go"]}]`)
	closeSession := fs.Bool("close", false, "항목을 끝낸 뒤 이 세션도 닫는다")
	session := fs.String("cc-session", "", "Claude Code 세션 id")
	expectTurn := fs.Int64("expect-turn", 0, "(fd hook worker-replay 전용) 카드의 물은 차례가 이 id 일 때만 닫는다")
	expectMark := fs.Int64("expect-mark", 0, "(fd hook worker-replay 전용) 카드의 물은 세션 세대가 이 id 일 때만 닫는다(넘김 · 이동 뒤 옛 보고를 막는다)")
	itemID, rest := TakeFirstPositional(args)
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if itemID == "" {
		itemID = fs.Arg(0)
	}
	if strings.TrimSpace(itemID) == "" {
		fmt.Fprintln(out, "끝낼 항목 id 를 줘라: fd finish <item-id>")
		return 2
	}
	text := a.resolveBody(*body)
	if strings.TrimSpace(text) == "" {
		fmt.Fprintln(out, "판단 본문(body)이 비어 있어 끝낼 수 없다.")
		fmt.Fprintln(out, service.HandoffGuidance)
		return 2
	}
	// ★ **서버를 치기 전에** 판정한다. 깨진 JSON 을 조용히 버리고 진행하면 사람은 후속을
	// 등록했다고 믿은 채 항목이 닫히고, 그 후속은 어디에도 없다 — 이 도구에서 가장 비싼
	// 종류의 침묵이다. 그래서 여기서 멈추고 항목은 열린 채로 둔다.
	ups, ferr := parseFollowups(*followups)
	if ferr != nil {
		fmt.Fprintf(out, "followups 를 못 읽었다: %v\n", ferr)
		fmt.Fprintln(out, `JSON 배열이어야 한다. 예: --followups '[{"id":"x","title":"t","body":"b"}]'`)
		fmt.Fprintln(out, "본문이 길거나 줄바꿈·따옴표가 섞이면 파일에 쓰고 --followups @<경로> 로 줘라 — 셸 인자로 나르면 셸이 먼저 깨뜨린다.")
		fmt.Fprintln(out, "항목은 닫지 않았다 — 고쳐서 다시 불러라.")
		return 2
	}
	// ★ 차례 · 세대 조건은 그것을 아는 서버(관문 · 넘기기 표지)에만 싣는다 - 옛 서버는 모르는 칸을 버리고 조건 없이 닫는다. 세션 열기
	//   (쓰기)보다 먼저 잰다.
	switch {
	case *expectTurn < 0:
		fmt.Fprintln(out, "--expect-turn 은 물은 차례의 처음 진입 id(양수)다")
		return 2
	case *expectMark < 0:
		fmt.Fprintln(out, "--expect-mark 는 물은 세션을 정한 기록 id(양수)다")
		return 2
	case *expectTurn > 0 || *expectMark > 0:
		h, err := a.requireAskerGate(ctx)
		if err == nil && *expectMark > 0 && !h.AskerHandoff {
			err = errors.New("서버가 세대 조건(expect_mark)을 모른다(넘기기 표지 없음)")
		}
		if err != nil {
			fmt.Fprintf(out, "마무리하지 않았다(쓰기 0): %v\n", err)
			return 1
		}
	}
	sess, err := a.requiredSession(ctx, *session, "finish")
	if err != nil {
		fmt.Fprintln(out, FailureLine("마무리하지 못했다", err, nil))
		return 1
	}
	a.cli.Session = sess.ID
	res, err := a.cli.Write(ctx, "finish", "/api/v1/items/"+urlPath(itemID)+"/finish", finishReq{
		Project: a.TargetProject(*project), SessionID: sess.ID, SessionCC: sess.CC, Outcome: *outcome,
		Title: *title, Body: text, CloseReason: *closeReason, Followups: ups, ExpectTurn: *expectTurn, ExpectMark: *expectMark,
	})
	if err != nil {
		fmt.Fprintln(out, FailureLine("마무리하지 못했다", err, nil))
		return 1
	}
	var fr service.FinishResult
	if err := json.Unmarshal(res.Body, &fr); err != nil {
		fmt.Fprintf(out, "마무리는 됐으나 응답 해석 실패: %v\n", err)
		return 0
	}
	fmt.Fprintln(out, mcpsrv.RenderFinish(fr))
	defer a.printTail(ctx, out)

	// ★ 호출 둘이다(항목 finish → 세션 close). 한 트랜잭션이 아니므로 **끝났는데 못 닫은
	// 상태를 그대로 낸다** — 둘 다 성공한 척하면 다음 사람이 보드에서 이 카드를 보고
	// "아직 일하는 중"으로 읽는다.
	if *closeSession {
		if _, cerr := a.CloseSession(ctx, sess.ID, "finish --close"); cerr != nil {
			fmt.Fprintf(out, "\n항목은 끝났으나 세션을 못 닫았다: %v\n", cerr)
			fmt.Fprintln(out, "선점은 반납됐으니 보드 ①에서는 이미 안 보인다 — 다만 겹침 판정에는 아직 잡힌다. 다시 닫으려면: fd close")
			return 1
		}
		fmt.Fprintln(out, "\n그리고 이 세션을 닫았다. 다음 신호가 오면 다시 살아난다.")
	}
	return 0
}

// runClose 는 카드 하나를 닫는다. 입구가 둘이다 — 좌표(cc)로 찾거나 **카드 id 로 지목**하거나.
//
// ★ 선점이 남아 있으면 거절한다. 닫힌 카드는 ListLive 에서 빠지고, 그러면 그 선점이
// **아무에게도 안 보인다** — 항목을 아무도 못 집는데 누가 잡았는지도 안 보이는 상태가 된다.
// 우회 플래그는 두지 않는다: 우회할 필드가 있으면 우회된다. 그 가드는 입구가 아니라
// 공통 꼬리(closeCard)에 있다 — 입구가 셋이 되어도 지날 문은 그것 하나다.
//
// ★★ **`--session` 은 이 명령에만 있다. 다른 CLI 명령에는 안 낸다** — 항목 본문 3항의 판정이다.
// 기준은 "그 명령이 **누구의 일**을 하느냐"다. `open`·`beat`·`note`·`next`·`pick`·`add`·
// `finish`·`land` 는 전부 **이 세션이 자기 일**을 하는 명령이라, 거기서 남의 카드를 지목하는 것은
// 조정이 아니라 사칭이다(남의 이름으로 판단을 남기고 남의 이름으로 선점한다). 그 명령들의
// `--cc-session` 은 카드를 **고르는** 축이 아니라 환경에서 못 읽었을 때 자기 정체를 **주는**
// 자리다 — 축이 같아 보여도 하는 일이 반대다.
//
// `claim release`·`lane release` 는 남의 것을 다루지만 지목 축이 이미 있다(`--item`·`--row`).
// 세션을 지목할 자리가 없어서가 아니라 **필요가 없어서** 안 낸다 — 회수는 항목·줄에 걸린 일이지
// 카드에 걸린 일이 아니다. `status` 는 프로젝트 전체를 내므로 지목할 카드가 없다.
//
// 남는 것은 `close` 하나다: **자기 것이 아닌 카드를 다루는 유일한 명령**이고, 그래서 여기만
// 카드를 지목하는 축이 필요하다.
//
// ★★★ **좌표(프로젝트·워크트리)를 다시 검사하지 않는다.** 그 검사를 넣으면 이 입구의 존재
// 이유가 사라진다 — 좌표 해석이 갈리는 것이 애초의 결함이었다. 대신 셋이 피해를 막는다:
// 선점 가드(위), 닫기가 **관측이지 판정이 아니라는 것**(다음 신호에 되살아난다), 그리고
// 사람이 이 id 를 얻는 자리가 배너뿐이라는 것(배너는 같은 워크트리의 카드만 낸다).
func (a *App) runClose(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("close")
	why := fs.String("why", "", "닫는 사유(표시 전용)")
	session := fs.String("cc-session", "", "Claude Code 세션 id")
	card := fs.String("session", "", "카드 id(보드 배너가 내는 값) — 좌표 해석을 건너뛴다")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	set := flagsSet(fs)

	// ★ 둘을 함께 주면 **거절한다.** 우선순위를 정해 한쪽을 이기게 하면, 진 축을 준 사람은
	// 자기가 지목한 것과 다른 카드가 닫혀도 그 사실을 모른다 — 이 명령이 고치려는 결함이
	// 바로 "화면이 낸 값과 손이 닿는 카드가 다르다"이므로 같은 모양을 여기서 다시 만들 수 없다.
	//
	// **값이 아니라 준 사실로 판정한다**(flagsSet). 값으로 접으면 `--cc-session ""` 이
	// "안 줬다"와 구분되지 않아 조용히 id 갈래로 흐른다 — LandExitCode 위 주석의 그 함정이다.
	if set["session"] && set["cc-session"] {
		fmt.Fprintln(out, "안 닫았다 — --session 과 --cc-session 은 함께 못 준다. 카드를 지목하는 축이 둘이면 어느 쪽이 닫혔는지 알 수 없다.")
		fmt.Fprintln(out, "카드 id 를 안다면 --session 하나만 줘라 — 카드 id 는 바뀌지 않는다(cc 는 대화마다 다르다).")
		return 2
	}

	// ★ **카드 id 가 오면 좌표를 아예 안 푼다.** 아래 cc 갈래는 (machine, worktree, cc)
	// 셋을 이 프로세스에서 풀어 카드를 찾는데, 그 셋 중 cc 는 입구마다 다르게 풀릴 수 있다 —
	// 이 프로세스의 환경 cc 는 /clear 를 넘어 처음 대화의 값으로 남을 수 있고(옛 판에서는 rekey 로
	// 카드의 cc 가 바뀌기도 했다), 그 값으로 지목하면 엉뚱한 카드가 열리거나 없는 카드를 묻는다.
	// 카드 id 는 바뀌지 않으므로 그 축으로 지목하면 세 입구가 갈려도 같은 카드를 가리킨다.
	if id := strings.TrimSpace(*card); id != "" {
		sess, claims, err := a.SessionByID(ctx, id)
		if err != nil {
			fmt.Fprintf(out, "안 닫았다 — 카드 %s 를 못 찾았다: %v\n", clip(id, 64), err)
			fmt.Fprintln(out, "여기서 카드를 만들지는 않는다 — 보드 배너가 낸 id 를 그대로 넣었는지 확인해라.")
			// ★ 위 사유는 **서버가 준 것**이라 이 갈래를 모를 수 있다. 실물로 그랬다
			// (2026-08-11, 도는 서버 0.17.0): `id=` 를 모르는 서버는 그것을 무시하고 3중키로
			// 조회하므로, 카드 id 로 지목한 사람이 「좌표에 해당하는 세션이 없다」를 듣고
			// 「fd open 으로 열어라」를 처방으로 받는다 — 둘 다 그 사람이 한 일과 무관하고,
			// 카드를 정리하려던 사람에게 새로 열라는 말은 이 항목이 없애려는 그 결함이다.
			// 서버 사유는 지우지 않는다(진짜 원인이 거기 있다). 대신 갈래를 이름으로 말한다.
			fmt.Fprintln(out, "위 사유가 3중키(머신·워크트리·cc)를 말하거나 fd open 을 권하면 그것은 이 입구의 처방이 아니다 —")
			fmt.Fprintln(out, "서버가 카드 id 입구를 모르는 낡은 버전이라 좌표로 찾은 것이다: fd update")
			return 1
		}
		return a.closeCard(ctx, sess.ID, claims, *why, out)
	}

	cc, conflict := a.sessionAxis(*session, "close")
	if conflict != "" {
		fmt.Fprintln(out, conflict)
		return 1
	}
	if cc == "" {
		fmt.Fprintf(out, "%s 를 못 읽었다 — 그 탐지가 깨진 것이다(fd doctor 가 그 축을 잰다).\n", a.sessionEnvName())
		return 1
	}
	// ★ **먼저 조회한다. 없으면 만들지 않는다.**
	//
	// 아래 OpenSession 은 3중키 upsert 라, 이 좌표에 그 cc 의 카드가 없으면 **새 카드를
	// 만들고** 그것을 닫는다. 실물로 그 일이 났다 — board 가 인쇄한 「이 MCP 프로세스가
	// 카드를 연 값」을 그대로 넣었더니 그 호출이 카드를 하나 만들어 done 으로 내렸고 실제
	// 카드는 그대로 열려 있었다. 새 카드는 선점이 0건이라 아래 선점 가드도 안 걸린다.
	// 즉 진단하려는 사람이 카드를 하나씩 더 만들면서 진단한다.
	//
	// 조회 전용 갈래가 이미 있다(FindSession — 찾기만 하고 만들지 않는다).
	if _, ferr := a.FindSession(ctx, cc); ferr != nil {
		fmt.Fprintf(out, "안 닫았다 — 이 좌표(머신·워크트리)에 cc=%s 인 카드가 없다.\n", clip(cc, 64))
		fmt.Fprintln(out, "닫을 카드를 못 찾았을 뿐이고, 여기서 카드를 만들지는 않는다.")
		fmt.Fprintln(out, "보드의 카드 id 로 확인해라 — /clear 뒤의 대화는 새 카드이고, 옛 판에서 cc 가 옮겨진 카드도 id 는 그대로다.")
		return 1
	}

	// 선점 목록은 이 응답에 실려 온다. 따로 묻지 않는다 — 두 번 물으면 그 사이가 창이다.
	// (위 조회는 **존재 여부**만 본다. 카드는 지워지지 않으므로 그 사이에 사라질 수 없고,
	// 선점은 여전히 이 응답 하나로 읽으므로 원래의 창은 안 생긴다.)
	res, _, err := a.OpenSession(ctx, cc, "")
	if err != nil {
		fmt.Fprintf(out, "세션 좌표를 못 얻어 닫지 못했다: %v\n", err)
		return 1
	}
	return a.closeCard(ctx, res.Session.ID, res.Claims, *why, out)
}

// closeCard 는 **카드가 정해진 뒤**의 공통 꼬리다. 어느 입구로 왔든 여기서 갈리지 않는다.
//
// ★ 입구가 둘이 된 순간 이 자리를 함수로 뽑았다. 복제하면 한쪽에만 붙는 문구가 생기고,
// 그러면 사람이 받는 처방이 **어느 플래그를 썼느냐로 달라진다.**
//
// ★★ **선점 가드가 여기 있는 것이 요점이다.** 입구마다 가드를 두면 다음에 입구를 내는
// 사람이 그것을 빠뜨릴 수 있고, 빠뜨린 갈래는 시험이 그 조합을 따로 잡을 때까지 조용하다.
// 카드를 닫는 문이 이 함수 하나뿐이면 가드를 우회하려면 **이 줄을 지워야** 한다 —
// 우회할 필드가 없으면 검사할 것도 우회할 것도 없다(handlers_session.go 머리말과 같은 어법).
func (a *App) closeCard(ctx context.Context, sessionID string, claims []string, why string, out io.Writer) int {
	if len(claims) > 0 {
		fmt.Fprintf(out, "안 닫았다 — 선점 %d건이 남아 있다: %s\n",
			len(claims), strings.Join(claims, ", "))
		fmt.Fprintln(out, "닫으면 이 선점이 보드에서 사라진다 — 보드 ①은 선점을 든 카드만 낸다.")
		fmt.Fprintln(out, "먼저 끝내라: fd finish <item-id> --body …")
		return 1
	}
	sess, err := a.CloseSession(ctx, sessionID, why)
	if err != nil {
		fmt.Fprintln(out, FailureLine("닫지 못했다", err, nil))
		return 1
	}
	fmt.Fprintf(out, "close · 세션 %s 를 닫았다 [%s]\n", sess.ID, sess.State)
	fmt.Fprintln(out, "다음 프롬프트·도구·MCP 호출이 오면 이 카드는 다시 살아난다 — 닫기는 판정이 아니라 관측이다.")
	return 0
}

// ─────────────────────────────────────────────────────────────────────────────
// 랜딩 레인
// ─────────────────────────────────────────────────────────────────────────────

// flagsSet 은 **실제로 준 플래그**의 이름들이다.
//
// ★ 값으로 판정하면 안 되는 자리가 있어서 필요하다: `--fail ""` 는 값이 빈 문자열이라
// "안 줬다"와 구분되지 않는데, 둘의 뜻이 정반대다(안 줬다=줄 서기 · 빈 사유로 보고=거절).
// 값으로 접으면 사유 없는 보고가 **조용히 줄 서기로 둔갑한다.**
func flagsSet(fs *flag.FlagSet) map[string]bool {
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	return set
}

// LandExitCode 는 land 응답 하나의 종료코드다. 순수 함수다.
//
// ★ 종료코드가 답하는 질문은 "요청이 성공했나"가 아니라 **"지금 랜딩해도 되는가"** 다.
// `fd land && <랜딩>` 이 이 명령의 가장 자연스러운 쓰임이고, 거기서 waiting 에 0 을 내면
// 그 한 줄이 배타를 통째로 우회한다 — 서버는 내내 옳고 아무 로그도 안 남는다.
//
// 모르는 상태도 1 이다. 0 으로 접으면 상태 낱말이 하나 늘어난 날 그 낱말이 조용히
// "랜딩해도 된다"가 된다.
func LandExitCode(state string) int {
	switch strings.TrimSpace(state) {
	case "turn": // 레인을 쥐었다
		return 0
	case "released", "left": // 놓겠다고 한 것을 놓았다
		return 0
	default: // waiting · reclaimed · 모르는 낱말
		return 1
	}
}

// runLand 는 `fd land` 다. 랜딩 줄의 취득·보고·이탈 셋을 한 명령으로 한다.
//
// ★ 셋을 한 명령에 둔 이유: 셋 다 **자기 줄 행 하나**를 다루는 일이고, 세션이 그 셋을
// 오가는 것이 정상 경로다(서고 → 기다리고 → 쓰고 → 놓는다). MCP 의 land 도구도 같은 축이라
// 두 표면의 모양이 같아진다.
//
// ★ **회수는 여기 없다**(fd lane release 다). 회수는 세션이 자기 자리를 다루는 일이 아니라
// 사람이 남의 점유를 끊는 일이다 — MCP 의 land 도구가 release 인자를 거절하는 것과 같은 판정이고,
// 무엇보다 land 는 폴링으로 **반복해서** 부르는 명령이라 그 자리에 회수를 섞으면
// 오타 한 번이 남의 랜딩을 끊는다.
//
// 값이 성립하는지(사유가 비었나 · 종류가 ok|fail 인가)는 **서버가 판정한다.** 여기서
// 한 벌 더 두면 두 벌이 되고, 두 벌은 반드시 표류한다. 이 함수가 보는 것은
// "플래그를 줬는가"뿐이다.
func (a *App) runLand(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("land")
	project := fs.String("project", "", "워크스페이스 멤버 프로젝트에 건다(비면 이 세션의 것). 명부 밖 이름은 서버가 거절한다")
	fail := fs.String("fail", "", "검증이 깨져 반납한다 — 사유를 함께 준다")
	leave := fs.String("leave", "", "줄에서 스스로 빠진다 — 사유를 함께 준다")
	ok := fs.Bool("ok", false, "다 쓰고 반납한다(랜딩됐다는 뜻이 아니다 — 레인을 놓았다는 뜻이다)")
	push := fs.Bool("push", false, "원격 랜딩(설계 4.11): 차례를 쥐고 fetch · ff 확인 · push HEAD:<기본> · 원격 확인 · 주 트리 ff 뒤 ok 로 보고한다. 거절되면 fail 로 보고한다")
	// 자원 이름은 **자유 문자열**이다 — 열거가 아니다(env:db · db:staging 처럼 함대가 정한다).
	// 비면 서버가 "landing" 하나로 본다.
	var resources stringList
	fs.Var(&resources, "resource", "줄을 설 자원(반복 가능). 비면 landing — 줄 서기(기본 모드)에만 쓴다")
	session := fs.String("cc-session", "", "Claude Code 세션 id")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	set := flagsSet(fs)
	// ★ 불리언만 **값도 본다.** `--ok=false` 는 준 것이지만 "보고하겠다"는 뜻이 아니다.
	//   준 것만 보면 그 표기가 반납으로 둔갑하고, 그 반납은 되돌릴 수 없다.
	//   문자열 둘은 반대다 — `--fail ""` 은 "사유 없이 보고하겠다"라서 서버가 거절해야 한다.
	chose := map[string]bool{"ok": set["ok"] && *ok, "fail": set["fail"], "leave": set["leave"], "push": set["push"] && *push}

	// 둘 이상을 준 것은 도구가 조용히 하나를 고를 일이 아니다 — 보고와 이탈은 다른 원장 결과다.
	var given []string
	for _, n := range []string{"ok", "fail", "leave", "push"} {
		if chose[n] {
			given = append(given, "--"+n)
		}
	}
	if len(given) > 1 {
		fmt.Fprintf(out, "%s 를 함께 줬다 — 한 번에 하나만 해라.\n", strings.Join(given, " 와 "))
		fmt.Fprintln(out, "레인을 반납하려면 --ok|--fail <사유>, 줄에서 완전히 빠지려면 --leave <사유> 다.")
		return 2
	}

	cmd, req := CmdLandAcquire, landReq{Mode: api.LandModeAcquire, Resources: resources}
	// ★ 다른 모드에 --resource 를 주면 **거절한다.** 조용히 버리면 사람은 자원을 걸었다고
	// 믿는데 실제로는 아무 자원도 안 걸린다 — 그 어긋남은 남이 그 자원을 함께 잡을 때까지
	// 안 보인다. 인자를 받되 버리는 표면은 이 레포가 이미 한 번 겪었다(landReq.Resources 주석).
	if len(resources) > 0 && (chose["ok"] || chose["fail"] || chose["leave"] || chose["push"]) {
		fmt.Fprintln(out, "--resource 는 줄을 설 때만 쓴다 — 반납·이탈·원격 랜딩(--push, 랜딩 레인)에는 걸 자원이 없다.")
		return 2
	}
	switch {
	case chose["ok"]:
		cmd = CmdLandReport
		req = landReq{Mode: api.LandModeReport, Kind: string(model.LandingLeftOK)}
	case chose["fail"]:
		cmd = CmdLandReport
		req = landReq{Mode: api.LandModeReport, Kind: string(model.LandingLeftFail), Detail: *fail}
	case chose["leave"]:
		cmd = CmdLandLeave
		req = landReq{Mode: api.LandModeLeave, Detail: *leave}
	}

	a.cli.Flush(ctx)
	sess, err := a.sessionID(ctx, *session)
	if err != nil {
		fmt.Fprintln(out, FailureLine(cmd+" 하지 못했다", err, nil))
		return 1
	}
	a.cli.Session = sess
	req.Project, req.SessionID = a.TargetProject(*project), sess

	if chose["push"] {
		defer a.printTail(ctx, out)
		return a.runLandPush(ctx, req.Project, sess, out)
	}
	lr, sent := a.landWrite(ctx, cmd, req, out)
	if !sent {
		return 1
	}
	defer a.printTail(ctx, out)
	return LandExitCode(lr.State)
}

// landWrite 는 land 요청 하나를 보내고 응답을 그린다(fd land · fd land --push 의 차례 · 보고가 지나는 한 자리). 못 보냈거나 응답을 못
// 읽었으면 그 까닭을 찍고 false 다.
func (a *App) landWrite(ctx context.Context, cmd string, req landReq, out io.Writer) (service.LandResult, bool) {
	res, err := a.cli.Write(ctx, cmd, landingPath, req)
	if err != nil {
		fmt.Fprintln(out, FailureLine(cmd+" 하지 못했다", err, nil))
		return service.LandResult{}, false
	}
	if !res.Sent {
		// 레인 명령의 열화는 전부 거절이라 여기 오지 않는다. 그래도 조용히 성공으로 접지 않는다 —
		// 표가 바뀌는 날 "안 한 일"이 0 으로 끝나는 것이 이 자리의 유일한 사고다.
		fmt.Fprintf(out, "%s: %s\n", res.Mode, res.Reason)
		return service.LandResult{}, false
	}
	var lr service.LandResult
	if err := json.Unmarshal(res.Body, &lr); err != nil {
		fmt.Fprintf(out, "랜딩 응답 해석 실패: %v\n", err)
		return service.LandResult{}, false
	}
	fmt.Fprintln(out, strings.TrimRight(mcpsrv.RenderLand(lr, a.now()), "\n"))
	// ★ 렌더는 MCP 도구와 **공유**한다(같은 사실을 두 벌로 그리지 않는다). 그 대가로
	//   차례 안내가 도구 인자 이름(result·leave)으로 적혀 있어 이 셸에서는 부를 수 없는
	//   이름이다 — 없는 손잡이를 가리키는 문구는 이 레포가 결함으로 분류하는 부류라,
	//   그 자리에서 이 채널의 이름으로 옮겨 준다.
	if lr.State == "turn" {
		fmt.Fprintln(out, "이 셸에서는: fd land --ok · fd land --fail \"<사유>\" · fd land --leave \"<사유>\"")
	}
	return lr, true
}

// runLane 은 `fd lane <하위명령>` 이다. 있는 하위 명령은 release·wait 둘이다.
//
// 하위 명령을 하나 두려고 이름 공간을 여는 이유: 이 자리에 앞으로 오는 것들
// (레인 목록·강제 재정렬)이 전부 **레인 전체를 다루는 사람의 일**이고,
// 세션이 자기 자리를 다루는 land 와 섞이면 안 된다. wait 는 예외로 보이지만 아니다 —
// 그것도 land 를 그대로 호출하고(취득은 여전히 land POST 하나다), 다른 것은 그 사이의
// 폴링뿐이라 여기 두어도 위 규율을 깨지 않는다.
func (a *App) runLane(ctx context.Context, args []string, out io.Writer) int {
	const help = "fd lane release --row <id> --reason \"...\"  — 물린 줄 행 하나를 사람이 회수한다\n" +
		"  fd lane wait [--resource <이름>]…            — 줄을 서고 차례까지 턴 안에서 기다린다"
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		fmt.Fprintln(out, "lane 하위 명령을 줘라. 있는 것은 release·wait 다:")
		fmt.Fprintln(out, "  "+help)
		return 2
	}
	switch args[0] {
	case "release":
		return a.runLaneRelease(ctx, args[1:], out)
	case "wait":
		return a.runLaneWait(ctx, args[1:], out)
	default:
		fmt.Fprintf(out, "모르는 lane 하위 명령: %s\n  %s\n", clip(args[0], 40), help)
		return 2
	}
}

// laneActor 는 회수를 **누가 했나**다. 순수 함수다.
//
// 이 값은 회수 판단 본문에 그대로 박혀 불변으로 남는다. 그래서 지어내지 않는다:
// 세션 좌표가 있으면 그것이 가장 정확하고(어느 세션에서 끊었나), 없으면 사람 좌표로 접고,
// 둘 다 없으면 **빈 문자열**이다. 모르는 것을 "cli" 같은 고정 문자열로 채우면
// 그 판단이 영원히 "모름"을 "cli 가 했음"으로 말하게 된다.
func laneActor(fromFlag, ccSession, user, host string) string {
	if v := strings.TrimSpace(fromFlag); v != "" {
		return v
	}
	if v := strings.TrimSpace(ccSession); v != "" {
		return v
	}
	u, h := strings.TrimSpace(user), strings.TrimSpace(host)
	switch {
	case u != "" && h != "":
		return u + "@" + h
	case u != "":
		return u
	case h != "":
		return h
	default:
		return ""
	}
}

// runLaneRelease 는 `fd lane release --row <id> --reason "..."` 다.
//
// ★ **물린 레인의 유일한 탈출구다.** 자동 만료가 없고, 세션 정체가
// (machine, worktree, cc_session_id) 라 죽은 세션 명의로 land(leave) 를 부를 방법이 없다.
// 이 명령이 없으면 복구가 sqlite3 직접 UPDATE 뿐이고 — 그 경로에는 판단이 한 줄도 안 남는다.
//
// ★ **세션을 요구하지 않는다.** 요구하는 순간 탈출구가 다시 막힌다: 회수하는 사람은
// 대개 그 세션이 아니고, 그 세션은 이미 죽었다. 그래서 열지도(a.sessionID) 않는다.
func (a *App) runLaneRelease(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("lane release")
	row := fs.Int64("row", 0, "회수할 줄 행 번호(보드의 레인 절과 land 응답이 낸다)")
	reason := fs.String("reason", "", "왜 회수하나 — 필수. 판단으로 원장에 남는다")
	actor := fs.String("actor", "", "누가 회수하나(비면 이 셸의 좌표로 채운다)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	set := flagsSet(fs)
	// 여기서 보는 것은 **플래그를 줬는가**와 안내의 틀 사유 그대로인가(서버와 같은 함수)뿐이다. 값이 성립하는지(사유가 비었나 · 그 행이
	// 살아 있나)는 서버가 판정한다 — 그 판정에는 처방까지 붙어 있고, 사본을 여기에 두면 두 벌이 표류한다.
	if !set["row"] || !set["reason"] {
		fmt.Fprintln(out, "회수 대상과 사유를 줘라: fd lane release --row <id> --reason \"...\"")
		fmt.Fprintln(out, "번호는 보드의 레인 절과 land 응답이 낸다. 사유 없는 회수는 나중에 되짚을 수 없다.")
		return 2
	}
	if placeholderReasonRefused(*reason, out) {
		return 2
	}

	a.cli.Flush(ctx)
	user, _ := a.env("USER")
	if strings.TrimSpace(user) == "" {
		user, _ = a.env("LOGNAME")
	}
	res, err := a.cli.Write(ctx, CmdLaneRelease, laneReleasePath(*row), laneReleaseReq{
		Project: a.proj.ID,
		Actor:   laneActor(*actor, a.ccSessionID(""), user, a.host),
		Reason:  *reason,
	})
	if err != nil {
		fmt.Fprintln(out, FailureLine("회수하지 못했다", err, nil))
		return 1
	}
	if !res.Sent {
		fmt.Fprintf(out, "%s: %s\n", res.Mode, res.Reason)
		return 1
	}
	var rr service.LaneReleaseResult
	if err := json.Unmarshal(res.Body, &rr); err != nil {
		fmt.Fprintf(out, "회수는 됐으나 응답 해석 실패: %v\n", err)
		return 1
	}
	fmt.Fprintf(out, "lane release · 줄 행 %d 를 회수했다(세션 %s)\n", rr.RowID, rr.SessionID)
	if rr.HeldRelease {
		fmt.Fprintln(out, "레인 점유까지 풀었다 — 다음 land 가 그 자리를 가져간다.")
	} else {
		// 대기 중인 행이었다. 이 사실을 안 말하면 "레인이 풀렸다"고 오해하고
		// 진짜 점유자를 그대로 둔 채 랜딩하러 간다.
		fmt.Fprintln(out, "이 행은 대기 중이었다 — 점유는 원래 없었고 줄에서만 뺐다. 레인은 여전히 남이 쥐고 있을 수 있다.")
	}
	if rr.JudgmentID != "" {
		fmt.Fprintf(out, "판단 %s 에 남겼다 — 무엇을 관측하고 끊었는지가 거기 있다.\n", rr.JudgmentID)
	}
	return 0
}

// ─────────────────────────────────────────────────────────────────────────────
// fd lane wait — 줄을 서고 차례까지 턴 안에서 기다린다
// ─────────────────────────────────────────────────────────────────────────────

// laneWaitDeps 는 폴링의 시계 이음매다 — 시험이 sleep 을 없애고 시각을 민다.
type laneWaitDeps struct {
	now   func() time.Time
	sleep func(time.Duration)
}

// runLaneWait 는 `fd lane wait` 다 — 줄에 서고, 차례가 될 때까지 **턴 안에서** 기다린다.
//
// ★ 대기의 통로는 읽기 전용 조회(ReadFresh)다. 취득의 정본은 여전히 land(POST) 하나다 —
// 조회는 "차례로 보인다"까지만 말하고, 그 순간 POST 가 트랜잭션 안에서 다시 판정한다.
// 조회가 낡아 틀렸어도 잃는 것은 POST 한 번이다(멱등 키를 고정하지 않는 기존 판정 —
// outbox.go 의 CmdLandAcquire 갈래).
//
// ★ 서버 미도달이면 그 자리에서 1 로 끝낸다. 캐시로 줄을 재생하면 배타가 우회된다
// (ReadFresh 가 그 통로 자체를 안 갖는다). 아웃박스에도 안 싣는다 — GET 이다.
//
// ★ --background 는 없다. 백그라운드는 부르는 쪽(하네스)이 이미 갖고 있고,
// fd 가 데몬화하면 수명·정리·중복 실행이 전부 새 문제가 된다(스펙 결정 표).
func (a *App) runLaneWait(ctx context.Context, args []string, out io.Writer) int {
	return a.runLaneWaitWith(ctx, args, out, laneWaitDeps{now: a.now, sleep: time.Sleep})
}

// runLaneWaitWith 는 runLaneWait 의 본체다. deps 를 받는 이유는 시험이 sleep 을 없애고
// 시각을 미는 것 하나다 — 실행 로직 자체는 사본이 아니다(runLaneWait 는 이 함수를 그대로 부른다).
func (a *App) runLaneWaitWith(ctx context.Context, args []string, out io.Writer, d laneWaitDeps) int {
	fs := newFlagSet("lane wait")
	project := fs.String("project", "", "워크스페이스 멤버 프로젝트의 줄에 선다(비면 이 세션의 것)")
	var resources stringList
	fs.Var(&resources, "resource", "줄을 설 자원(반복 가능). 비면 landing")
	timeout := fs.Duration("timeout", 9*time.Minute, "이 시간까지 차례가 안 오면 1로 끝낸다(다시 부르면 이어진다)")
	stale := fs.Duration("stale", 30*time.Minute, "막는 세션의 무신호가 이 나이를 넘으면 1로 끝내고 사람을 부른다")
	interval := fs.Duration("interval", 2*time.Second, "첫 폴링 간격(변화가 없으면 1.5배씩, 상한 10초)")
	session := fs.String("cc-session", "", "Claude Code 세션 id")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	// ① 줄에 선다 — fd land 와 같은 쓰기 경로(열화 표·정체 규율을 그대로 탄다).
	sess, err := a.sessionID(ctx, *session)
	if err != nil {
		fmt.Fprintf(out, "lane wait 하지 못했다: %v\n", err)
		return 1
	}
	a.cli.Session = sess
	// 요청 전 관측은 첫 취득에서만 한다 - 차례를 기다리며 되풀이하는 취득이 관측을 되풀이하지 않게(observe_seam.go).
	actx := ctx
	acquire := func() (service.LandResult, bool) {
		defer func() { actx = WithoutSync(ctx) }()
		res, err := a.cli.Write(actx, CmdLandAcquire, landingPath, landReq{
			Project: a.TargetProject(*project), SessionID: sess, Mode: api.LandModeAcquire, Resources: resources,
		})
		if err != nil || !res.Sent {
			if err != nil {
				fmt.Fprintln(out, FailureLine("land 하지 못했다", err, nil))
			} else {
				fmt.Fprintf(out, "%s: %s\n", res.Mode, res.Reason)
			}
			return service.LandResult{}, false
		}
		var lr service.LandResult
		if err := json.Unmarshal(res.Body, &lr); err != nil {
			fmt.Fprintf(out, "랜딩 응답 해석 실패: %v\n", err)
			return service.LandResult{}, false
		}
		return lr, true
	}
	lr, ok := acquire()
	if !ok {
		return 1
	}
	if lr.State != "waiting" {
		fmt.Fprintln(out, strings.TrimRight(mcpsrv.RenderLand(lr, d.now()), "\n"))
		return LandExitCode(lr.State)
	}
	myRow := lr.RowID
	fmt.Fprintln(out, strings.TrimRight(mcpsrv.RenderLand(lr, d.now()), "\n"))

	// ② 차례까지 조회 폴링. 변화가 있으면 한 줄 내고 간격을 처음으로 되돌린다.
	deadline := d.now().Add(*timeout)
	wait := *interval
	lastPosKey := ""
	goneStreak := 0 // rowGone 을 연속으로 관측한 횟수 — 스냅숏 경합 배제(아래 ★)
	for {
		if d.now().After(deadline) {
			fmt.Fprintf(out, "아직 차례가 아니다(%s 경과) — fd lane wait 를 다시 불러라.\n", timeout)
			return 1
		}
		d.sleep(wait)
		body, rerr := a.cli.ReadFresh(ctx, landingQueuePath+"?project="+urlValue(a.TargetProject(*project)))
		if rerr != nil {
			fmt.Fprintf(out, "줄을 읽지 못했다(%v) — 서버가 살아 있어야 대기가 성립한다. 캐시로는 판정하지 않는다.\n", rerr)
			return 1
		}
		var view service.LaneView
		if err := json.Unmarshal(body, &view); err != nil {
			fmt.Fprintf(out, "줄 응답 해석 실패: %v\n", err)
			return 1
		}
		st := judgeLaneWait(view, myRow, sess, d.now())
		// ★ 정정(2026-08-12, 리뷰 Important #4) — 변화 감지는 **위치 사실만**(st.posKey)으로
		// 한다. 예전엔 st.line 으로 감지했는데, line 에는 FormatAge(신호 나이)가 들어 있어
		// 앞사람이 활동 중이면 매 폴링마다 line 이 달라져 간격이 2s 로 계속 리셋됐다
		// (실측: 9분 대기 = 270회 GET + 270줄 출력). posKey 는 자원·순번·점유자 세션id·
		// 앞 행 id 로만 조립돼 나이가 안 들어간다 — judgeLaneWait 주석 참고. line(나이 포함)은
		// 출력 전용이라, 찍을 때는 여전히 나이가 실린 최신 line 을 쓴다.
		if st.posKey != lastPosKey && st.posKey != "" {
			if st.line != "" {
				fmt.Fprintln(out, st.line)
			}
			lastPosKey = st.posKey
			wait = *interval // 변화가 있었다 — 간격을 되돌린다
		} else if wait = wait * 3 / 2; wait > 10*time.Second {
			wait = 10 * time.Second
		}

		// ★ rowGone — 내 줄 행이 이 조회의 어느 자원에도 안 보인다(회수됐거나 남이 닫았다).
		// acquire(POST)로 재확인하지 않는다: service.Land 는 살아 있는 행이 없으면
		// **새 행을 맨 뒤에 INSERT** 한다(재진입이 아니라 재줄서기다 — Land 의 mine, err :=
		// t.EnqueueLanding(...) 갈래). 회수는 사람이 "이 자리를 뺏는다"는 판단인데, 여기서
		// 조용히 다시 서면 그 판단이 뒤집힌다 — 취득 통로가 안전망이 되는 것은 "아직 내
		// 행인데 조회가 낡아 틀리게 보였다"뿐이지 "내 행이 아예 없어졌다"에는 안 미친다.
		// 그래서 이 갈래는 POST 를 안 치고 그 자리에서 사람을 부른다. 두 번 연속 관측만
		// 인정하는 이유는 조회와 회수가 아주 살짝 어긋난 순간(스냅숏 경합)에 멀쩡한 대기를
		// 한 번의 흔들림으로 오판하지 않기 위해서다.
		if st.rowGone {
			goneStreak++
			if goneStreak >= 2 {
				fmt.Fprintf(out, "네 줄 행(행 %d)이 사라졌다 — 회수됐거나 남이 닫았다. 사유는 `fd land` 로 확인해라.\n", myRow)
				return 1
			}
			continue
		}
		goneStreak = 0

		if st.myTurn {
			lr, ok := acquire() // 정본 판정 — 조회가 낡았으면 여기서 waiting 으로 돌아온다
			if !ok {
				return 1
			}
			fmt.Fprintln(out, strings.TrimRight(mcpsrv.RenderLand(lr, d.now()), "\n"))
			if lr.State != "waiting" {
				return LandExitCode(lr.State)
			}
			myRow = lr.RowID
		}
		if st.staleFor > *stale {
			// ★ 정정(2026-08-12, 리뷰 Important #5) — staleRowKnown 이 false 면
			// hold-without-row 어긋남이다: 점유자의 줄 행이 이 자원 큐에 없어 회수 대상
			// 행이 없다. 그때 staleRow 를 그대로 찍으면(이전에는 항상 entries[0]) 줄에
			// 나만 남은 경우 **내 행**을 회수하라고 시키는 사고가 난다 — 행 번호를
			// 아예 내지 않고 갈라 낸다.
			if !st.staleRowKnown {
				fmt.Fprintf(out, "%s 가 %s 무신호다. 점유자 %s 의 줄 행이 없다(정합 어긋남) — "+
					"회수 대상 행이 없으니 보드에서 상태를 봐라.\n그대로 더 기다리려면 fd lane wait 를 다시 불러라.\n",
					st.staleWho, st.staleFor.Round(time.Minute), st.staleWho)
				return 1
			}
			fmt.Fprintf(out, "%s 가 %s 무신호다. 자동 회수는 없다 — 사람이 판정한다:\n  fd lane release --row %d --reason \"…\"\n그대로 더 기다리려면 fd lane wait 를 다시 불러라.\n",
				st.staleWho, st.staleFor.Round(time.Minute), st.staleRow)
			return 1
		}
	}
}

// laneWaitState 는 조회 한 번의 판정이다. judgeLaneWait 는 순수 함수다 — 시험은 이것만 찌른다.
type laneWaitState struct {
	myTurn  bool // 모든 내 자원에서 entries[0].RowID==myRow && holder==nil(또는 재진입)
	rowGone bool // 내 줄 행이 이 조회의 어느 자원에도 안 보인다 — 회수됐거나 남이 닫았다.
	// myTurn=false 인 것과는 다른 사고다: myTurn=false·rowGone=false 는 "아직 내 차례가
	// 아니다"(정상 대기)이고, rowGone=true 는 "기다릴 내 자리 자체가 없다"다. 호출부가
	// 이 둘을 못 가르면 회수당한 세션이 9분 내내 "아직 차례가 아니다"를 기다리다 그
	// 사실과 다른 사유로 끝난다(리뷰 Important, 2026-08-12 — 실측 재현).
	line string // 사람이 읽는 현황 한 줄(출력 전용 — 나이가 실린다)
	// posKey 는 **변화 감지 전용** 키다(리뷰 Important #4, 2026-08-12 — 실측 재현). line 에는
	// FormatAge(신호 나이)가 들어 있어 앞사람이 활동 중이면 매 폴링마다 line 이 달라지고,
	// 옛 코드는 line 으로 변화를 감지해 그때마다 백오프 간격을 2s 로 계속 리셋했다(실측:
	// 9분 대기 = 270회 GET + 270줄 출력). posKey 는 자원·순번·점유자(또는 앞 행) 세션id·
	// 그 행 id 로만 조립돼 나이가 안 들어간다 — **위치 사실**이 바뀔 때만 바뀐다.
	posKey   string
	staleWho string        // 가장 오래 막는 상대(세션 짧은 id 와 자원)
	staleFor time.Duration // 그 상대의 무신호 나이(신호가 없으면 대기 시작 나이 · 그것도 없으면 획득 경과)
	staleRow int64         // 회수 대상 줄 행. staleRowKnown 이 false 면 의미 없다(0).
	// staleRowKnown 은 staleRow 가 실제로 회수할 수 있는 행을 가리키는지다(리뷰 Important
	// #5, 2026-08-12 — 실측 재현). false 는 hold-without-row 어긋남이다: 점유자의 줄 행이
	// 이 자원 큐에 아예 없다(landing.go 머리 불변식 위반). 그 상태에서 Entries[0]을 점유자의
	// 행으로 단정하면 — 줄에 나만 남았을 때 그것이 **내 행**이라 — 대기자 자신의 행을
	// 회수하라고 시키는 사고가 된다.
	staleRowKnown bool
}

// judgeLaneWait 는 조회(GET landingQueuePath) 응답 하나로 "지금 내 차례로 보이는가"를
// 판정한다. 순수 함수다 — 시험이 서버 없이 표로 찌른다.
//
// 자원별 규칙(내 자원 = 그 자원의 entries 안에 myRow 가 있는 자원):
//
//	entries[0].RowID == myRow && holder == nil        → 그 자원은 통과
//	holder != nil && holder.SessionID == mySession    → 통과(재진입 — front 위치와 무관하다,
//	                                                      service.Land 의 heldByMe 판정과 같은 축)
//	그 밖                                              → 막힘: 막는 이는 holder ?? entries[0].
//	                                                      신호(LastSignalAt)가 있으면 그 나이,
//	                                                      nil 이면 entries[0].EnqueuedAt 나이로 접는다.
//
// line 은 "r1: 2번째·점유 01KZ…·신호 3분 전 | r2: 1번째" 모양으로 자원별 조각을 잇는다
// (내 자원이 아닌 자원은 판정에도 화면에도 안 낸다). 전부 통과면 myTurn=true 다.
//
// ★ 브리프 문면의 "전부 통과면 myTurn=true"를 공집합에 문자 그대로 적용하면(빈 집합의
// 전칭명제는 항상 참) 내 줄 행이 어디에도 안 보일 때(예: 대기 중 회수당함)도 차례로
// 접힌다 — POST 재판정이 안전망이라 취득 자체는 안 다치지만, 그 전에 사람이 읽는 줄이
// "차례다"라고 먼저 말해 버린다. 그래서 haveMine 가드를 더한다(정정 각주 — 시험 표
// TestLaneWaitTurnJudgement 의 "내 행이 어디에도 없다" 사례가 이 축을 잠근다).
//
// ★★ 정정 각주 2(리뷰 Important, 2026-08-12, 실측 재현) — myTurn=false 로 접는 것만으로는
// 안 끝난다. 그 값 하나로는 호출부가 "아직 차례가 아니다"(정상 대기 — 계속 기다리면 된다)와
// "내 자리 자체가 없어졌다"(회수됐다 — 아무리 기다려도 안 온다)를 못 가른다. 못 가르면
// stale 안전망도 우회된다(그 자원을 아예 안 훑으므로 staleFor 가 0에 머문다) — 그러면
// 회수당한 세션은 fd lane wait 의 기본 --timeout(9분) 을 그대로 다 채운 뒤 "아직 차례가
// 아니다"라는, 사실과 다른 사유로 끝난다. 그래서 그 신호를 rowGone 으로 밖에 낸다
// (haveMine 의 부정 — 새 계산이 아니라 이미 있던 값을 노출만 한 것이다).
func judgeLaneWait(view service.LaneView, myRow int64, mySession string, now time.Time) laneWaitState {
	var fragments []string
	var posFragments []string
	haveMine := false
	allPass := true
	worstAge := time.Duration(-1)
	var worstWho string
	var worstRow int64
	var worstRowKnown bool

	for _, rl := range view.Resources {
		idx := -1
		for i, e := range rl.Entries {
			if e.RowID == myRow {
				idx = i
				break
			}
		}
		if idx < 0 {
			continue // 내 자원이 아니다
		}
		haveMine = true
		pos := idx + 1

		if (idx == 0 && rl.Holder == nil) || (rl.Holder != nil && rl.Holder.SessionID == mySession) {
			fragments = append(fragments, fmt.Sprintf("%s: %d번째", rl.Resource, pos))
			posFragments = append(posFragments, fmt.Sprintf("%s:%d:pass", rl.Resource, pos))
			continue
		}

		allPass = false
		var blockerSession string
		var lastSignal *time.Time
		var blockerRow int64
		var blockerRowKnown bool
		var blockerEnqueuedAt time.Time
		parts := []string{fmt.Sprintf("%d번째", pos)}
		if rl.Holder != nil {
			blockerSession, lastSignal = rl.Holder.SessionID, rl.Holder.LastSignalAt
			parts = append(parts, "점유 "+mcpsrv.ShortID(blockerSession))
			// ★ 정정(2026-08-12, 리뷰 Important #5, 실측 재현) — entries[0]을 점유자의
			// 행으로 **단정하지 않는다.** "살아 있는 점유에는 반드시 대응하는 살아 있는
			// 줄 행이 있다"(landing.go 머리 불변식)가 지켜질 때는 그 행이 항상 그 자원
			// 큐의 맨 앞이라 옛 가정이 맞았지만, hold-without-row 어긋남(그 불변식이 깨진
			// 상태)에서는 점유자의 행이 이 자원 큐에 아예 없다 — 그때 entries[0]은 실제
			// 대기자의 행이고, 줄에 나만 남아 있으면 그것이 **내 행**이다. 옛 코드는 그
			// 경우에도 front.RowID(=내 행)를 그대로 회수 대상으로 냈다 — "앞사람을
			// 회수해라"가 "네 자신을 회수해라"로 뒤집힌 사고다. Holder.SessionID 로 실제
			// 행을 찾고, 없으면 blockerRowKnown 이 false 로 남아 그 사실을 그대로 낸다.
			for _, e := range rl.Entries {
				if e.SessionID == rl.Holder.SessionID {
					blockerRow, blockerRowKnown, blockerEnqueuedAt = e.RowID, true, e.EnqueuedAt
					break
				}
			}
		} else {
			// entries[0]은 "지금 이 자원에서 나를 막는 자리"다 — 점유자가 없으므로(else
			// 갈래) 위 divergence 는 적용되지 않는다: 맨 앞은 항상 실재하는 대기자의 행이다.
			front := rl.Entries[0]
			blockerSession, lastSignal = front.SessionID, front.LastSignalAt
			blockerRow, blockerRowKnown, blockerEnqueuedAt = front.RowID, true, front.EnqueuedAt
			parts = append(parts, fmt.Sprintf("앞 줄 행 %d(%s)", front.RowID, mcpsrv.ShortID(blockerSession)))
		}
		var age time.Duration
		switch {
		case lastSignal != nil:
			age = now.Sub(*lastSignal)
			parts = append(parts, "신호 "+mcpsrv.FormatAge(age)+" 전")
		case blockerRowKnown:
			age = now.Sub(blockerEnqueuedAt) // ★ 신호 nil 폴백 — 대기 시작 나이로 접는다
			parts = append(parts, "신호 없음")
		default:
			// ★ 점유자의 행이 아예 없다(hold-without-row) — 대기 시작 시각도 모른다.
			// 점유 자체는 실재하므로(rl.Holder != nil) 획득 경과로 접는다.
			age = now.Sub(rl.Holder.AcquiredAt)
			parts = append(parts, "신호 없음")
		}
		fragments = append(fragments, rl.Resource+": "+strings.Join(parts, "·"))
		// posKey 조각 — 나이(FormatAge)를 뺀 **위치 사실만**. line 과 달리 폴링 백오프는
		// 이 값으로만 흔들려야 한다(runLaneWaitWith 의 ★ 정정 — 리뷰 Important #4).
		posFragments = append(posFragments,
			fmt.Sprintf("%s:%d:%s:%d", rl.Resource, pos, blockerSession, blockerRow))

		if age > worstAge {
			worstAge = age
			worstWho = fmt.Sprintf("%s(%s)", mcpsrv.ShortID(blockerSession), rl.Resource)
			worstRow, worstRowKnown = blockerRow, blockerRowKnown
		}
	}

	st := laneWaitState{
		myTurn: haveMine && allPass, rowGone: !haveMine,
		line: strings.Join(fragments, " | "), posKey: strings.Join(posFragments, "|"),
	}
	if worstAge >= 0 {
		st.staleFor, st.staleWho = worstAge, worstWho
		st.staleRow, st.staleRowKnown = worstRow, worstRowKnown
	}
	return st
}

// runClaim 은 `fd claim <하위명령>` 이다. 지금 있는 하위 명령은 release 하나다.
//
// (세션이 항목을 집는 것은 pick/MCP 의 일이라 여기 없다 — 이 명령군은 **사람의**
// 표면이다. pick 이 steal_reason 을 거절하는 것과 한 쌍의 설계다.)
func (a *App) runClaim(ctx context.Context, args []string, out io.Writer) int {
	const help = "fd claim release --item <id> [--project <p>] --reason \"...\"  — 죽은 세션의 선점 하나를 사람이 회수한다"
	// 선두가 플래그면 하위 명령을 빼먹은 것이다(runLane 과 같은 갈래) — 그대로 두면
	// `fd claim --item x` 가 "모르는 하위 명령: --item" 이라는 엉뚱한 말을 한다.
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		fmt.Fprintln(out, "claim 하위 명령을 줘라. 지금 있는 것은 release 하나다:")
		fmt.Fprintln(out, "  "+help)
		return 2
	}
	switch args[0] {
	case "release":
		return a.runClaimRelease(ctx, args[1:], out)
	default:
		fmt.Fprintf(out, "모르는 claim 하위 명령: %s\n  %s\n", clip(args[0], 40), help)
		return 2
	}
}

// claimReleaseArgs 는 `fd claim release` 의 인자다.
type claimReleaseArgs struct {
	item, project, reason, actor string
}

// parseClaimReleaseArgs 는 `fd claim release` 의 인자를 읽는다(rc 가 0 이 아니면 그 값으로 끝낸다). 칠 명령을 내는 자리
// (judge.PriorConversationClaimAdvice)의 파서 왕복 시험이 이 하나를 잰다.
//
// 여기서 보는 것은 **플래그를 줬는가**와 사유가 자리표시인가(judge.PlaceholderReason - 서버와 같은 함수)뿐이다. 값이 성립하는지(사유가
// 비었나 · 그 선점이 살아 있나)는 서버가 판정한다 — 사본을 여기 두면 두 벌이 표류한다.
func parseClaimReleaseArgs(args []string, out io.Writer) (claimReleaseArgs, int) {
	fs := newFlagSet("claim release")
	item := fs.String("item", "", "회수할 항목 id(보드의 세션 카드·창 밖 선점 줄이 낸다)")
	project := fs.String("project", "", "워크스페이스 멤버 프로젝트의 항목을 회수한다(비면 이 세션의 것)")
	reason := fs.String("reason", "", "왜 회수하나 — 필수. 판단으로 원장에 남는다")
	actor := fs.String("actor", "", "누가 회수하나(비면 이 셸의 좌표로 채운다)")
	if err := fs.Parse(args); err != nil {
		return claimReleaseArgs{}, 2
	}
	set := flagsSet(fs)
	if !set["item"] || !set["reason"] {
		fmt.Fprintln(out, "회수 대상과 사유를 줘라: fd claim release --item <id> [--project <p>] --reason \"...\"")
		fmt.Fprintln(out, "잡힌 항목은 보드가 낸다. 사유 없는 회수는 나중에 되짚을 수 없다.")
		return claimReleaseArgs{}, 2
	}
	// 안내의 틀 명령(judge.ReclaimCommand)을 사유만 안 고치고 쳤다 - 서버와 같은 함수(judge.PlaceholderReason)로 망에 내기 전에 거절한다
	// (사본이 아니다 - 값이 성립하는지의 나머지 판정은 서버 몫이다). fd lane release 도 같은 판정을 같은 자리에서 한다.
	if placeholderReasonRefused(*reason, out) {
		return claimReleaseArgs{}, 2
	}
	return claimReleaseArgs{item: *item, project: *project, reason: *reason, actor: *actor}, 0
}

// placeholderReasonRefused 는 회수 사유가 안내의 자리표시 그대로면 한 줄을 쓰고 참이다 - claim release · lane release 파서가 망에 내기 전에
// 서버와 같은 함수(judge.PlaceholderReason)로 거절한다.
func placeholderReasonRefused(reason string, out io.Writer) bool {
	if !judge.PlaceholderReason(reason) {
		return false
	}
	fmt.Fprintln(out, "사유가 안내의 자리표시(「…」 · <사유>) 그대로다 - 무엇을 보고 왜 회수하는지를 --reason 에 적어라.")
	return true
}

// runClaimRelease 는 `fd claim release --item <id> [--project <p>] --reason "..."` 다. --project 는 대상 프로젝트를 고른다(비면 이 세션 ·
// cwd · FD_PROJECT 의 프로젝트 - TargetProject). 다른 동사와 달리 명부 관문(GateTargetProject)을 지나지 않는다 - 세션 없는 사람 표면이고,
// 인가는 프로젝트 축이 아니라 쥔 세션의 계정(service.CanReclaim: 소유자 · 관리자 · 같은 계정)이다.
//
// ★ **죽은 선점의 유일한 CLI 탈출구다.** claim 에는 자동 만료가 없고(schema.sql —
// 생존 오판 실측 2회로 의식적으로 기각), 세션 정체가 (machine, worktree, cc_session_id) 라
// 죽은 세션 명의로는 아무 호출도 못 한다. 이 명령이 없으면 복구가 대시보드 폼 아니면
// sqlite3 직접 UPDATE 인데 — 후자에는 판단이 한 줄도 안 남는다.
//
// ★ **세션을 요구하지 않는다**(레인 회수와 같은 판정) — 회수하는 사람은 대개
// 그 세션이 아니고, 그 세션은 이미 죽었다.
func (a *App) runClaimRelease(ctx context.Context, args []string, out io.Writer) int {
	ca, rc := parseClaimReleaseArgs(args, out)
	if rc != 0 {
		return rc
	}

	a.cli.Flush(ctx)
	user, _ := a.env("USER")
	if strings.TrimSpace(user) == "" {
		user, _ = a.env("LOGNAME")
	}
	res, err := a.cli.Write(ctx, CmdClaimRelease, claimReleasePath(ca.item), claimReleaseReq{
		Project: a.TargetProject(ca.project),
		Actor:   laneActor(ca.actor, a.ccSessionID(""), user, a.host),
		Reason:  ca.reason,
	})
	if err != nil {
		fmt.Fprintln(out, FailureLine("회수하지 못했다", err, nil))
		return 1
	}
	if !res.Sent {
		fmt.Fprintf(out, "%s: %s\n", res.Mode, res.Reason)
		return 1
	}
	var rr service.ClaimReclaimResult
	if err := json.Unmarshal(res.Body, &rr); err != nil {
		fmt.Fprintf(out, "회수는 됐으나 응답 해석 실패: %v\n", err)
		return 1
	}
	fmt.Fprintf(out, "claim release · %s 의 선점을 회수했다(점유자였던 세션 %s)\n", rr.Item, rr.Holder)
	fmt.Fprintln(out, "항목은 open 으로 돌아갔다 — 다음 pick 이 집을 수 있다.")
	if rr.JudgmentID != "" {
		fmt.Fprintf(out, "판단 %s 에 남겼다 — 무엇을 관측하고 회수했는지가 거기 있다.\n", rr.JudgmentID)
	}
	return 0
}

// runAlloc 은 `fd alloc <counter>` 다.
func (a *App) runAlloc(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("alloc")
	name, rest := TakeFirstPositional(args)
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if name == "" {
		name = fs.Arg(0)
	}
	if strings.TrimSpace(name) == "" {
		fmt.Fprintln(out, "카운터 이름을 줘라: fd alloc <counter>")
		return 2
	}
	res, err := a.cli.Write(ctx, "alloc",
		"/api/v1/counters/"+urlPath(name)+"/next", counterReq{Project: a.proj.ID})
	if err != nil {
		fmt.Fprintln(out, FailureLine("발번하지 못했다", err, nil))
		return 1
	}
	var ar allocResp
	if err := json.Unmarshal(res.Body, &ar); err != nil {
		fmt.Fprintf(out, "발번 응답 해석 실패: %v\n", err)
		return 1
	}
	fmt.Fprintf(out, "%d\n", ar.Value)
	return 0
}

// rejectedKeyLabel 은 격리 줄의 키를 화면용으로 낸다.
//
// ★ 빈 키를 빈 칸으로 찍지 않는다. 그러면 구분자만 둘 남아 사람이 "잘린 출력"으로 읽고,
// 정작 그 줄이 이 파일에서 유일하게 **무한히 늘어나는** 종류라는 사실이 안 보인다.
func rejectedKeyLabel(r RejectedEntry) string {
	if r.Entry.Key == "" {
		return "(키 없음)"
	}
	return clip(r.Entry.Key, 48)
}

// runDoctor 는 `fd doctor` 다. 서버 축과 **이 머신의 축**을 함께 낸다.
func (a *App) runDoctor(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("doctor")
	observations := fs.Bool("observations", false, "관측 그림자 절만 낸다(계정에 묶인 관리자 토큰)")
	obsProject := fs.String("project", "", "--observations 의 프로젝트(기본: 이 저장소의 프로젝트)")
	obsDays := fs.Int("days", 0, "--observations 의 창(일, 1~14, 기본 7)")
	obsResolve := fs.Bool("resolve", false, "--observations: 최근 불일치의 지문을 이 기기 저장소에서 원문으로 맞춰 이 화면에만 찍는다")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *observations {
		return a.runDoctorObservations(ctx, *obsProject, *obsDays, *obsResolve, out)
	}
	if *obsProject != "" || *obsDays != 0 || *obsResolve {
		fmt.Fprintln(os.Stderr, "fd doctor: --project · --days · --resolve 는 --observations 와 함께 쓴다")
		return 2
	}
	cwd, cwdErr := os.Getwd()
	fmt.Fprintln(out, "■ 이 머신")
	for _, ax := range service.ProbePlatform(a.env, cwd, cwdErr) {
		if ax.Observed {
			fmt.Fprintf(out, "  ✓ %-24s %s\n", ax.Name, clip(ax.Value, 120))
		} else {
			fmt.Fprintf(out, "  ✗ %-24s 관측 안 됨 — %s\n", ax.Name, clip(ax.Detail, 160))
		}
	}
	// ★ **판 나이를 맨 위에 찍는다.** 아래 축이 전부 맞는데 답이 이상한 경우의 원인이
	// 여기였다 — 코드는 멀쩡하고 도는 판이 낡았을 뿐인데 그 사실이 어디에도 안 보였다.
	// api_version 은 계약이 깨질 때만 오르므로 이 축을 못 나른다.
	fmt.Fprintf(out, "  이 판 %s\n", buildinfo.Short(buildinfo.Self()))
	// ★ 스프레드 호출(`ExeLines(os.Executable())`)이 더 이상 안 된다 — **기대 자리**를 셋째
	// 인자로 받기 때문이다. 그 자리를 여기서 다시 조립하지 않는다: a.binDir 은 newApp 이
	// BinCacheDir 로 한 번만 채운 값이고, 판단이 두 자리에 살면 이 줄이 조용히 거짓 경보를
	// 낸다(app.go 의 binDir 주석). 빈 문자열도 **그대로 넘긴다** — ExeLines 가 그때 자리
	// 축을 안 내는 것이 계약이라 호출부가 가를 것이 없다.
	exe, exeErr := os.Executable()
	for _, line := range ExeLines(exe, exeErr, a.binDir) {
		fmt.Fprintln(out, "  "+line)
	}
	// ★ **한 줄이던 것을 둘로 가른다.** 예전에는 「상태 디렉토리」 한 줄이었는데 그 이름이
	// 이제 두 자리를 뜻한다 — 응답 캐시는 여전히 채널 사다리(CLAUDE_PLUGIN_DATA·
	// XDG_STATE_HOME)를 타고(값이 자기 시각을 달고 다녀 채널마다 갈려도 각자 옳다 —
	// cache.go 의 CacheEntry.At), 바이너리 캐시는 채널 무관한 고정 자리로 떨어져 나갔다
	// (exec 되고 나면 어느 판인지 안 말하고 답하므로 두 벌이 다르면 하나가 거짓이다).
	// 한 줄로 두면 그 갈림 자체가 화면에서 사라진다 — 2026-08-06 에 두 자리의 빌드 시각이
	// 55분 어긋나 한 응답의 서버 축과 렌더 축이 갈렸을 때, 이 줄을 본 사람은
	// "상태 디렉토리는 맞는데?"에서 멈췄다. 축이 둘이면 줄도 둘이어야 한다.
	fmt.Fprintf(out, "  응답 캐시 %s (%s)\n", a.sd.Path, a.sd.Source)
	if a.binDir == "" {
		// ★ 빈 자리를 %s 로 흘리면 「바이너리 캐시  (…)」가 되어 '못 읽었다'로 읽힌다.
		// 여기는 **자리가 없는 것이 정상 판정인** 유일한 축이다(HOME 도 FD_STATE_DIR 도
		// 없어 런처가 짓기를 거절한 상태). 값이 없으므로 답은 사유 쪽에 있다.
		fmt.Fprintf(out, "  바이너리 캐시 없음 (%s)\n", a.binSrc)
	} else {
		// 파일 이름이 아니라 **디렉토리**를 찍는다 — 이름의 키 규칙(fd-<접은 소스 트리>)은
		// 런처가 유일한 주인이라 여기서 해독하지 않는다. 지금 도는 파일이 무엇인지는
		// 바로 위 '실행 파일' 줄이 이미 답했고, 둘을 견주는 일도 그 줄이 한다.
		fmt.Fprintf(out, "  바이너리 캐시 %s (%s)\n", a.binDir, a.binSrc)
	}
	// 머신 id 는 세션 정체 3중키의 첫 축이다. **값만 찍으면 부족하고 읽은 자리를 함께 찍는다** —
	// 이 축이 채널마다 갈려 한 세션이 카드 세 장으로 떴을 때, 값이 다르다는 것보다
	// "어느 파일에서 왔나"가 원인에 이르는 열쇠였다(그 줄이 없어 /proc 을 뒤져야 했다).
	fmt.Fprintf(out, "  머신 %s (%s)\n", a.machine, a.machineSrc)
	// ★ 비콘 자리도 **사유를 함께** 찍는다. 머신 id 와 같은 이유다 — 이제 세션 정체가
	// 이 자리를 거쳐 오는데(07e5df4), 워크트리 불일치 알림을 본 사람이 여기를 못 보면
	// 자기 셸 채널의 워크트리만 보고 MCP 의 것은 못 본다. 그 불일치가 불일치의 전부인데.
	fmt.Fprintf(out, "  창 비콘 %s (%s)\n", a.beaconDir, a.beaconSrc)
	// 사람 손 판정(DESIGN 「사람 손」): 이 셸의 하네스(CLAUDE_PID)를 훅과 같은 함수로 잰다. 오판이 보이면 여기서 근거 · 사슬을 본다.
	fmt.Fprintln(out, a.humanDoctorLine(window.ExecPathOf))
	// fd agent 는 fd agent status 와 같은 줄이다(agentHealthLines - 잠금 판정 · 서비스 기록, 폴더 · 파일을 만들지 않는다).
	for _, l := range agentHealthLines(observeAgentHealth(context.Background(), a.env, false)) {
		fmt.Fprintln(out, "  "+map[bool]string{true: "! ", false: ""}[l.Warn]+l.Text)
	}
	// 자동 관측은 fd agent 줄 바로 뒤 한 줄이다(맥박을 만들지 않는 열기로 읽는다 - 폴더 · 파일을 만들지 않는다).
	shellOn, shellBy := observe.AutoSource(obsRoot(a.env, homeDir(a.env)), envGetter(a.env))
	for _, l := range obsDoctorLines(shellOn, shellBy, obsAutoPlatform, readBeats(agentRoot(a.env, homeDir(a.env))), time.Now()) {
		fmt.Fprintln(out, "  "+l)
	}
	// ★ 주소·토큰도 **어디서 읽었는지**를 찍는다. machineSrc 가 그 선례다 —
	// 값이 예상과 다를 때 "왜 저 값인가"에 답할 자리가 없으면 /proc 을 뒤지게 된다.
	fmt.Fprintf(out, "  서버 주소 %s (%s)\n", a.cli.URL, a.cli.Endpoint.URLSource)
	fmt.Fprintf(out, "  서버 토큰 %s (%s)\n",
		map[bool]string{true: "설정됨", false: "없음"}[a.cli.Token != ""], a.cli.Endpoint.TokenSource)
	// 이 기기의 평문 동의 - 서버가 말하는 전송 모드(아래 서버 절)와 따로 찍는다. 자격증명을 싣는 근거는 이쪽 하나다.
	for _, line := range PlaintextConsentLines(a.cli.URL, a.cli.Endpoint.PlaintextConsent, a.cli.AllowInsecureHTTP) {
		fmt.Fprintln(out, line)
	}
	for _, line := range a.attachDoctorLines() {
		fmt.Fprintln(out, line)
	}
	fmt.Fprintf(out, "  프로젝트 %s · 주 저장소 %s · 워크트리 %s\n", a.proj.ID, a.proj.Path, a.proj.Worktree)
	fmt.Fprintf(out, "  좌표 판정: %s\n", a.proj.Detail)
	// 처방 채널은 부재를 기본값으로 접지 않는다 — 2026-08-04 에 실측한 사실 그대로 찍는다
	// (Claude Code 2.1.221: Stop 훅 stdout 의 additionalContext 가 실제로 주입된다).
	fmt.Fprintln(out, "  처방 채널   Stop 훅 stdout      (2026-08-04 실측: 주입됨)")
	// ★ 아웃박스는 이제 **채널 무관한 고정 자리**에 있다(OutboxPath). 그래서 이 줄이 세는
	// 것은 이 채널의 대기가 아니라 **이 머신의 대기**다 — 예전에는 채널마다 달랐다.
	// 자리와 사유를 함께 찍는 것은 그대로다: 값이 예상과 다를 때 "왜 저기냐"에 답할 자리다.
	// ★ `pend` 를 블록 밖으로 뺀다 — 아래 격리 구간이 **같은 스냅숏**을 봐야 한다.
	//   거기서 List 를 다시 부르면 두 수가 서로 다른 시점을 가리키고, 그 화면은
	//   "격리된 키가 큐에 있다"를 재는 데 쓸 수 없다(그 사이에 재생이 돌 수 있다).
	pend, pendErr := a.cli.Outbox.List()
	if pendErr != nil {
		fmt.Fprintf(out, "  ! 아웃박스를 못 읽었다: %v\n", pendErr)
	} else {
		fmt.Fprintf(out, "  아웃박스 대기 %d건 (%s · %s)\n",
			len(pend), a.cli.Outbox.Dir(), a.cli.Outbox.Source())
		// ★ 다른 자격증명에 묶인 줄은 자동 재생이 안 보낸다(Client.Flush). 세지 않으면 「대기 N건」 이 영영 안 줄어드는 까닭이
		//   어디에도 안 보인다. 판정은 재생과 같은 한 함수다(JudgeReplayBinding). 묶음이 아직 안 찍힌 옛 줄은 따로 센다 - 그것은
		//   다른 자격증명의 줄이 아니라 다음 재생이 지금 자격증명을 찍을 줄이다(doctor 는 읽기만 하므로 여기서 찍지 않는다).
		server, principal := OutboxBinding(a.cli.URL, a.cli.Token)
		held, fresh, why := 0, 0, ""
		for _, e := range pend {
			if unbound(e) {
				fresh++
				continue
			}
			if ok, reason := JudgeReplayBinding(e, server, principal); !ok {
				if held == 0 {
					why = reason
				}
				held++
			}
		}
		if held > 0 {
			fmt.Fprintf(out, "  ! 그중 %d건은 다른 자격증명(서버 · 토큰)으로 쌓여 자동 재생하지 않는다 - %s\n", held, clip(why, 600))
		}
		if fresh > 0 {
			fmt.Fprintf(out, "  그중 %d건은 자격증명 묶음이 생기기 전에 쌓였다 - 다음 재생이 지금 자격증명을 찍고 보낸다\n", fresh)
		}
		for _, line := range a.cli.Outbox.RecoveryNotes(pend) {
			fmt.Fprintln(out, "  "+line)
		}
	}
	// 작업자 닫기 훅이 거절된 finish 의 원보고를 남긴 벌 수다(30일 뒤 걷힌다) - 남은 것은 아직 안 옮긴 작업자 보고일 수 있다.
	if n := workerRecoveryCount(a.env); n > 0 {
		fmt.Fprintf(out, "  작업자 닫기 복구 파일 %d벌 (%s · 30일 지나면 걷는다, 다시 보내기 · 인계 글: fd hook worker-replay <…replay.json>)\n",
			n, workerRecoveryDirPath(a.env))
	}
	// 격리된 판단은 **버려진 것이 아니라 옮겨진 것**이다. 안 찍으면 조용히 사라진 것과 같다.
	//
	// ★ **줄 수와 판단 수를 갈라 낸다.** 앞선 판은 `len(rej)` 하나를 "격리된 판단 N건"으로
	// 찍었는데, 겹친 재생 둘이 같은 판단을 두 줄로 남기므로(TallyRejected 주석에 실측)
	// 그 수는 판단 수가 아니라 줄 수였다. 사람은 판단 둘이 거절된 줄 읽었다.
	//
	// ★ 줄 목록은 **접지 않고 전량 낸다.** 같은 키의 두 줄이 400 과 404 로 사유가 다를 수
	// 있고, 그것은 중복이 아니라 서로 다른 두 사건이다. 파일에서 접으면 나중 사실이
	// 사라지고 그 자리는 회수가 없다(격리는 추가 전용이고 비우는 경로가 없다).
	// **여기서 하는 것은 세는 방식을 고치는 것뿐이고, 기록은 하나도 안 줄인다.**
	if rej, err := a.cli.Outbox.Rejected(); err != nil {
		fmt.Fprintf(out, "  ! 격리 파일을 못 읽었다: %v\n", err)
	} else if len(rej) > 0 {
		tal := TallyRejected(rej)
		// ★ 꼬리가 조건부인 이유: 격리 줄이 **전부** 키 없는 줄이면 큐에서 빠진 것이 하나도
		// 없다. 그때 "큐에서 뺐다"를 찍으면 바로 아래 줄이 그것을 부정하고, 사람은 둘 중
		// 무엇이 참인지 골라야 한다. 화면 안에서 자기모순을 만들지 않는다.
		moved := "영구 거절이라 큐에서 뺐다(버리지 않았다)"
		if tal.Keyless == tal.Lines {
			moved = "영구 거절이라 격리했다(버리지 않았다)"
		}
		fmt.Fprintf(out, "  ! 격리 기록 %d건 · 고유 판단 %d건 — %s\n", tal.Lines, tal.Judgments, moved)
		// ★ 키 없는 건수가 뜻하는 것이 **바뀌었다.** 앞선 두 판은 이 자리에서
		// "그 줄은 큐에서 안 빠진다 · 재생마다 다시 보낸다"를 말했고 그때는 참이었다.
		// 지금 `fillMissingKeys` 가 읽는 자리에서 빈 키에 본문 기준 키를 주므로 **새로
		// 격리되는 줄에는 빈 키가 없다.** 여기 남아 세이는 것은 **그 변경 전에 격리된
		// 옛 줄**뿐이고, 격리는 비우는 경로가 없어 그것들이 영원히 남는다.
		// 그 사실을 그대로 말한다 — 안 그러면 사람이 오늘도 그 줄이 생기는 줄 안다.
		if tal.Keyless > 0 {
			fmt.Fprintf(out, "  ! 그중 키 없는 %d건은 **옛 기록**이다 — 지금은 읽는 자리에서 "+
				"키를 채우므로 빈 키로 격리되지 않는다(격리는 비우는 경로가 없어 옛 줄이 남는다)\n",
				tal.Keyless)
		}
		// ★ **격리된 키가 큐에 다시 있다.** `Append` 는 격리 이력을 안 본다 — 400/409 로
		// 거절된 판단이 같은 키로 다시 쌓일 수 있다. **막지 않는 것이 판정이다**: 4xx 사유에는
		// 상태 의존이 실재하고(`claim_held` "항목을 세션이 쥐고 있다" · `missing_ref` "가리키는
		// 좌표가 없다" · `item_closed`) 잠금은 풀리고 좌표는 나중에 생길 수 있다. 막으면 그
		// 판단은 사람이 격리 파일을 손으로 뒤지기 전까지 영영 안 간다(§9). 그리고 막는 검사는
		// 값이 **O(격리 크기)** 라 Append 를 O(1) 로 만든 작업을 되돌린다.
		//
		// ★ **그래서 막는 대신 여기서 말한다. 이 자리는 값이 0 이다** — doctor 는 큐와 격리를
		// 이미 둘 다 읽었고, 여기서 하는 것은 그 두 집합의 교집합을 세는 것뿐이다.
		if pendErr == nil {
			queued := make(map[string]bool, len(pend))
			for _, e := range pend {
				if e.Key != "" {
					queued[e.Key] = true
				}
			}
			again := map[string]bool{}
			for _, r := range rej {
				if r.Entry.Key != "" && queued[r.Entry.Key] {
					again[r.Entry.Key] = true
				}
			}
			if len(again) > 0 {
				fmt.Fprintf(out, "  ! 전에 거절당한 판단 %d건이 큐에 다시 있다 — "+
					"막지 않는다(그 사이 잠금이 풀렸거나 좌표가 생겼으면 이번엔 나간다). "+
					"같은 사유로 또 거절되면 격리에 새 줄이 안 생기고 이 수만 남는다\n", len(again))
				for k := range again {
					fmt.Fprintf(out, "      %s\n", clip(k, 48))
				}
			}
		}
		for _, r := range rej {
			// ★ 키를 함께 찍는다. 안 찍으면 위 `N줄 · M건` 을 사람이 화면에서 검증할 수
			// 없다 — 어느 두 줄이 같은 판단인지 알 자리가 없기 때문이다.
			fmt.Fprintf(out, "      %s · %s · %s\n",
				r.At.Format(time.RFC3339), rejectedKeyLabel(r), clip(r.Reason, 200))
		}
	}
	// ★ 옛 채널 자리에 남은 것. 대기는 다음 재생이 **보내서** 비우고, 격리는 그 자리에 남는다
	// (보관소는 제 큐 옆에 남는 것이 설계다 — '어디서 온 것인가'가 사라지면 안 된다).
	// ★ **잠금 없이 지나간 횟수.** 이 수를 낼 자리가 없다는 것이 그 자체로 결함이었다:
	// fail-open 은 "오늘과 같은 동작으로 떨어진다"라 나빠지지는 않지만, **얼마나 자주
	// 일어나는지**를 아무도 못 보는 상태로 두면 "잠금을 넣었다"가 거짓 안심이 된다
	// (설계 §9). 경고는 stderr 로만 갔고 doctor 는 파일만 읽으므로 물을 자리가 구조적으로
	// 없었다. 잰 축과 **못 잰 축**을 함께 낸다 — 0 회가 '안전하다'로 읽히면 안 된다.
	if fo, err := a.cli.Outbox.FailOpens(); err != nil {
		fmt.Fprintf(out, "  ! 잠금 실패 기록을 못 읽었다: %v\n", err)
	} else if len(fo) > 0 {
		fmt.Fprintf(out, "  ! 잠금 없이 지나간 %d회 (마지막 %s · %s)\n",
			len(fo), fo[len(fo)-1].At.Format(time.RFC3339), clip(fo[len(fo)-1].Reason, 120))
	} else {
		fmt.Fprintln(out, "  잠금 없이 지나간 0회")
	}
	fmt.Fprintln(out, "    이 수는 잠금을 **못 잡은** 것만이다 — NFS 처럼 flock 이 조용히 "+
		"안 걸리는 자리는 잡았다고 나오고 여기 안 잡힌다(설계 §13).")
	// ★ **비우는 경로가 없는 자리의 크기.** 회전도 상한도 안 만들었다 — 이 머신에서
	// 압력이 실물로 관측된 적이 없고(실측 2026-08-11: 격리 577바이트·1건, fail-open 없음),
	// 근거 없이 회전을 만들면 "어느 시점 이후를 못 본다"는 새 구멍이 열린다. 여기서 하는
	// 것은 **그 사실을 화면에 두는 것**이다: 언젠가 커졌을 때 그 수가 거기 있고, 그때
	// 근거를 갖고 판정한다. 상한 없는 자리를 화면 밖에 두는 것이 이 항목이 지적한 결함이다.
	// ★ **자리를 함께 찍는다.** 앞선 판은 이 줄만 자리를 안 밝혔고(바로 위 「아웃박스 대기」는
	// 괄호로 찍는다), 이 수가 **고정 자리만** 재는 것이라 옛 채널 자리에 격리가 남아 있으면
	// `격리 0바이트` 다음 줄에 「옛 자리 … 격리 기록 1건」이 오는 화면이 됐다
	// (실측 2026-08-11 0.16.0). 사람은 두 줄 중 무엇이 참인지 골라야 했다.
	// 옛 자리의 크기는 아래 옛 자리 줄이 **자기 자리 이름과 함께** 낸다 — 합치지 않는 이유는
	// 보관소가 제 큐 옆에 남는 것이 설계라(§7) 그 자리 이름이 곧 처방이기 때문이다.
	if ret := a.cli.Outbox.Retention(); ret.Err != "" {
		fmt.Fprintf(out, "  ! 보관 자리를 재다 걸렸다: %s\n", clip(ret.Err, 200))
	} else {
		fmt.Fprintf(out, "  보관 자리 %s — 격리 %s · 잠금실패 기록 %s "+
			"(**둘 다 비우는 경로가 없다** — 지우려면 사람이 지운다)\n",
			a.cli.Outbox.Dir(), humanBytes(ret.Rejected), humanBytes(ret.FailOpen))
	}
	//
	// ★ 격리 쪽은 고정 자리와 **같은 축으로** 가른다. 이 자리를 빼면 처방이 이 머신에 안
	// 닿는다 — 실측(2026-08-06): 이 머신의 격리는 `~/.local/state/flightdeck/outbox` 의
	// 1줄이 전부이고 고정 자리에는 파일이 없다. 여기서 안 가르면 겹친 재생의 흔적이
	// 이 머신에서는 영영 건수 하나로만 보인다.
	for _, lo := range a.cli.LegacyLeftovers() {
		// ★ **크기를 함께 낸다.** 건수만 내면 위 「보관 자리」 줄의 바이트와 나란히 놓였을 때
		//   그 자리가 0 바이트인 것으로 읽힌다 — 이 자리도 비우는 경로가 없는데.
		fmt.Fprintf(out, "  ! 옛 자리 %s — 대기 %d건(다음 재생이 보낸다) · 격리 기록 %d건 · 고유 판단 %d건 · %s(그 자리에 남는다)\n",
			lo.Dir, lo.Pending, lo.Rejected, lo.RejectedJudgments, humanBytes(lo.RejectedBytes))
		if lo.Err != "" {
			fmt.Fprintf(out, "      ! 세다 걸렸다: %s\n", clip(lo.Err, 200))
		}
	}
	// ★ 옛 **바이너리** 자리에 남은 것. 위 아웃박스 줄과 **판이 다르다**: 저쪽은 다음 재생이
	// 보내서 스스로 비우고, 이쪽은 **아무도 안 비운다.** 자리를 고정 자리로 옮길 때 옛 자리를
	// 이관도 삭제도 안 하기로 했고(그 판정은 유효하다 — LegacyBinDirs 주석), pruneBinCache 는
	// 지금 자리 한 디렉토리만 훑는다. 그래서 이 줄이 **그 자리를 말하는 유일한 표면**이다.
	// 여기에 지우는 코드를 얹지 마라 — doctor 는 말만 한다.
	//
	// ★ ExeLines 의 "자리 밖" 줄과 **겹칠 수 있고, 겹쳐도 된다.** 축이 다르다: 그쪽은 지금
	// 도는 **프로세스**, 이쪽은 아무도 안 도는 **파일**이다. 이행 창에는 둘 다 참이고,
	// 하나로 접으면 세션이 재기동한 뒤 42MB 가 다시 안 보이게 된다(그 침묵이 이 항목이다).
	//
	// ★ **자리를 여기서 조립하지 않는다.** 후보 목록은 LegacyBinDirs 하나가 갖고,
	// 홈은 homeDir 하나가 갖는다(app.go 가 부르는 그 함수다 — 사본이 아니라 같은 주인이다).
	// 목표는 a.binDir 을 그대로 넘긴다: 지금 자리가 옛 자리로 찍히면 그 자체가 거짓이다.
	//
	// ★ **이 자리에 두는 이유** — 바로 아래 "이 채널이 계산할 수 있는 자리만" 문장이 이 줄의
	// 정직성을 떠받친다(채널마다 후보가 갈리는 것이 이 축의 성질이다). 「바이너리 캐시」 줄 옆에
	// 붙이면 그 문장과 30줄 떨어져 사람이 둘을 안 잇는다.
	for _, lb := range legacyBinLeftovers(LegacyBinDirs(a.env, homeDir(a.env), a.binDir)) {
		if lb.Err != "" {
			// 0개와 '못 셌다'를 가른다 — 침묵은 '깨끗하다'로 읽힌다(훅 배너가 큐에 대해
			// 같은 판정을 한다: hook_banner_legacy_test.go 의 "못 셌다" 축).
			fmt.Fprintf(out, "  ! 옛 바이너리 자리 %s — 세다 걸렸다: %s\n", lb.Dir, clip(lb.Err, 200))
			continue
		}
		fmt.Fprintf(out, "  ! 옛 바이너리 자리 %s — fd %d개 · %s"+
			"(아무도 안 쓴다. 지우려면 사람이 지운다)\n", lb.Dir, lb.Files, humanBytes(lb.Bytes))
	}
	// ★ **이 목록이 못 보는 범위를 함께 찍는다.** 빼면 "0건"이 '깨끗하다'로 읽히는데,
	// 그것은 안 잰 축을 잰 척하는 것이다(§13). 이 문장이 그 축의 유일한 파수꾼이다.
	// ★ 이제 **두 부류**를 덮는다(아웃박스 큐 · 바이너리 자리). 둘 다 후보가 채널 환경에서
	// 오므로 같은 한계를 갖고, 바이너리 쪽은 그 한계가 곧 "갈린 보고가 각자 옳다"의 근거다
	// (env.go 의 LegacyBinDirs ★). 이름을 안 대면 그 근거가 화면에서 사라진다.
	fmt.Fprintln(out, "  옛 자리 탐색(아웃박스 큐 · 바이너리 자리)은 이 채널이 계산할 수 있는 "+
		"자리만이다 — 다른 채널(훅·MCP 는 CLAUDE_PLUGIN_DATA)의 자리는 여기서 안 보인다.")
	if a.notice != "" {
		fmt.Fprintf(out, "  ! %s\n", a.notice)
	}

	// ── codex 절 ─────────────────────────────────────────────────────────────
	//
	// ★ **별도 절이고 clip 폭이 다르다.** 위 축들은 값이 본문인데 codex 축은 **처방이
	// 본문**이다 — 신뢰가 없으면 codex 는 훅을 조용히 건너뛰고(로그에 한 줄도 안 남는다),
	// 그때 사람이 볼 수 있는 유일한 문장이 이 줄이기 때문이다. 위 루프의 160자로 자르면
	// 그 처방이 중간에서 끊긴다.
	//
	// ★ 미관측 줄에 「관측 안 됨」을 안 붙인다. 이 절에서 미관측은 '못 쟀다'가 아니라
	// **'이 상태다'** 이고(훅이 안 깔렸다 · 신뢰가 없다), 그 둘을 같은 말로 덮으면
	// 잡으려던 침묵이 화면에서 다시 침묵이 된다.
	for i, ax := range CodexAxes(a.observeCodex()) {
		if i == 0 {
			fmt.Fprintln(out, "■ codex")
		}
		if ax.Observed {
			fmt.Fprintf(out, "  ✓ %-18s %s\n", ax.Name, clip(ax.Value, 140))
		} else {
			fmt.Fprintf(out, "  ✗ %-18s %s\n", ax.Name, clip(ax.Detail, 400))
		}
	}

	// 서버 절. **REST 에 진단 엔드포인트가 없으므로**(설계 §6 의 표에 없다)
	// /healthz 가 낼 수 있는 것만 낸다. 없는 축을 있는 척 지어내지 않는다.
	//
	// ★ 첫 /healthz 는 자격증명 없이 친다(withoutCredentials) - 게이트 앞이라 토큰이 필요 없고, 자격증명을 못 싣는 주소(동의 없는 원격 평문
	// http)에서도 서버 상태 · 전송 모드를 읽어야 진단이 선다. 그 아래 /metrics 는 지금 자격증명으로 친다(전송 판정을 그대로 탄다).
	h, herr := a.cli.withoutCredentials().Healthz(ctx)
	if herr != nil {
		fmt.Fprintln(out, RenderHealth(h, false, a.cli.URL))
		fmt.Fprintf(out, "    사유: %v\n", herr)
		return 1
	}
	fmt.Fprintln(out, RenderHealth(h, true, a.cli.URL))
	metricsRaw, merr := a.cli.ReadFresh(ctx, "/metrics") // 캐시된 계수는 「지금 누가 오나」에 답이 아니다
	fmt.Fprintln(out, RenderPrincipalRequests(string(metricsRaw), merr))
	fmt.Fprintln(out, RenderTransportRefusals(string(metricsRaw), merr))
	fmt.Fprintln(out, a.subprojectDoctorLine(ctx))
	fmt.Fprintln(out, "  프로젝트별 git 도달성은 서버 표면에 없다 — 이 도구는 그 축을 재지 않았다.")
	return 0
}

// principalMetric 은 서버 /metrics 의 주체 갈래별 요청 수 줄의 머리다(api.RenderMetrics 와 같은 글자 - 시험이 맞댄다).
const principalMetric = `flightdeck_principal_requests_total{kind="`

// RenderPrincipalRequests 는 서버 /metrics 본문에서 주체 갈래별 요청 수를 한 줄로 낸다. 순수 함수다. 계정 단계로 좁히기 전(README
// 「계정 단계로 옮기기」)에 공용 토큰(shared) · 무인증(anonymous) 요청이 아직 오는지를 서버 쪽에서 보는 보조 축이다 - 두 번 재어 그
// 사이에 늘지 않는지 본다. 이 doctor 의 /metrics 요청도 지금 자격증명의 갈래로 하나 센다. 0 이 늘지 않는 것은 쉬고 있는 옛 MCP(다음
// 호출에 공용 토큰을 실을 것)까지 증명하지 않는다 - 창 다시 열기와 기기마다 whoami 가 정본이다.
func RenderPrincipalRequests(body string, err error) string {
	if err != nil {
		return "  주체별 요청 수  못 읽었다 - " + diagOf(err)
	}
	var parts []string
	for _, lc := range labeledCounts(body, principalMetric) {
		parts = append(parts, clip(lc[0], 20)+" "+clip(lc[1], 20))
	}
	if len(parts) == 0 {
		return "  주체별 요청 수  서버가 안 낸다(옛 판)"
	}
	return "  주체별 요청 수  " + strings.Join(parts, " · ") + "  (서버가 뜬 뒤 · 이 요청 포함 - 0 이 쉬는 옛 MCP 까지 증명하지는 않는다)"
}

// labeledCounts 는 /metrics 본문에서 라벨 하나짜리 계수 줄(head 로 시작해 `"} <수>` 로 끝나는 줄)의 (라벨 값, 수)를 나온 차례대로
// 낸다. 순수 함수다. 줄 꼴은 api.RenderMetrics 가 정한다(doctor 의 두 줄 - 주체별 요청 수 · 전송 거절 수 - 이 같은 읽기를 쓴다).
func labeledCounts(body, head string) [][2]string {
	var out [][2]string
	for _, l := range strings.Split(body, "\n") {
		rest, ok := strings.CutPrefix(l, head)
		if !ok {
			continue
		}
		label, n, ok := strings.Cut(rest, `"} `)
		if !ok {
			continue
		}
		out = append(out, [2]string{label, strings.TrimSpace(n)})
	}
	return out
}

// legacyBinPrefix 는 **옛** 런처가 짓던 산출물의 이름 접두다.
//
// ★ **bincache.go 의 `binCachePrefix`("fd-")를 쓰지 않는다. 두 상수를 합치지 마라.**
// 방향이 반대다 — 저쪽은 GC 가 **안 지울 것**을 넓히는 배제 조건이라(남의 파일일 수 있다)
// 좁게 잡을수록 안전하고, 이쪽은 진단이 **말할 것**을 넓히는 포함 조건이라 좁게 잡으면
// 침묵한다. 그리고 옛 런처가 짓던 이름은 접두가 없는 그냥 `fd` 다(개정 전 bin/fd 의
// `bin="$state/bin/fd"`). "fd-" 로 세면 이 줄이 존재하는 유일한 이유인 그 두 파일이
// **정확히 0개**로 세어진다(2026-08-07 실측 잔존이 둘 다 이름 `fd` 다).
// exe.go 가 자리 축에서 같은 함정을 같은 근거로 피했다.
const legacyBinPrefix = "fd"

// legacyBin 은 옛 바이너리 자리 하나에 남은 것이다. **읽기만 한다.**
type legacyBin struct {
	Dir   string
	Files int
	Bytes int64
	Err   string // 셀 수 없었던 사유. 0개와 '못 쟀다'를 가르는 자리다
}

// legacyBinLeftovers 는 후보 자리들을 stat 해서 **남은 것이 있는 자리만** 낸다.
//
// ★ **판정이 여기 없다.** 자리를 고르는 일은 LegacyBinDirs 가, 크기 문구는 humanBytes 가,
// 출력은 runDoctor 가 한다. 여기가 하는 것은 세기뿐이다.
//
// ★ 빈 자리·없는 자리는 **안 낸다.** 후보가 셋이라 매 실행마다 세 줄이 뜨면 그것은 진단이
// 아니라 배경 소음이고, 소음이 된 줄은 정작 참인 날 아무도 안 읽는다(LegacyLeftovers 가
// 같은 판정을 같은 이유로 한다 — client.go 의 "빈 자리는 안 낸다").
//
// ★ **bincache.go 의 readBinCache 를 안 쓴다.** 그쪽 산출물은 GC 판정의 입력(경로·mtime)이라
// 크기가 없다. 크기 축을 그쪽에 얹으면 GC 의 입력 구조체가 **진단 때문에** 넓어지는데,
// GC 가 재는 축은 나이 하나다. 대신 여기에는 판정이 하나도 없어서 사본이 될 것도 없다.
//
// ★ 디렉토리는 안 센다(런처는 거기에 디렉토리를 안 짓는다). 재귀도 안 한다 — 남의 트리를
// 훑어 크기를 부풀리면 사람이 지울 대상을 오판한다.
func legacyBinLeftovers(dirs []string) []legacyBin {
	var out []legacyBin
	for _, dir := range dirs {
		ents, err := os.ReadDir(dir)
		if err != nil {
			if os.IsNotExist(err) {
				continue // 아예 없는 자리다. 이 머신이 그 판을 안 거쳤거나 사람이 이미 지웠다
			}
			out = append(out, legacyBin{Dir: dir, Err: err.Error()})
			continue
		}
		lb := legacyBin{Dir: dir}
		for _, e := range ents {
			if e.IsDir() || !strings.HasPrefix(e.Name(), legacyBinPrefix) {
				continue
			}
			info, ierr := e.Info()
			if ierr != nil {
				continue // 훑는 사이 사라졌다 — 사람이 지우는 중이다. 그것은 오류가 아니다
			}
			lb.Files++
			lb.Bytes += info.Size()
		}
		if lb.Files == 0 {
			continue
		}
		out = append(out, lb)
	}
	return out
}

// sessionID 는 이 실행이 붙을 세션 id 다.
//
// 세션 열기는 3중키로 멱등이므로(store.OpenSession) 매번 불러도 새 세션이 안 생긴다.
// 그래서 "세션 id 를 어디 적어 두고 재사용"하는 기구를 만들지 않는다 —
// 적어 둔 값은 원본이 움직이는 순간 조용히 거짓이 된다.
//
// ★ 그 멱등은 **3중키가 채널 간에 안정할 때만** 채널을 넘는다. 안정하지 않았던 적이 있다:
// 머신 축을 훅·CLI 는 상태 디렉토리의 파일에서, MCP 는 hostname 에서 만들어
// 한 Claude 세션이 보드에 카드 세 장으로 떴다. 저장층은 내내 옳았고 클라이언트가 갈렸다.
// 지금은 MachineID 가 고정 자리를 쓰고 mcpsrv 가 주입을 받는다(env.go · mcp.go).
// parseFollowups 는 --followups 의 값을 읽는다. `@<경로>` 면 그 파일에서 읽는다.
//
// 빈 문자열은 **없음**이지 오류가 아니다 — 후속이 없는 마무리가 정상이다.
//
// ★ `@<경로>` 가 있는 이유는 `--body -` 가 stdin 인 이유와 같다. 이 저장소의 후속
// 본문은 수백자에 줄바꿈·따옴표·백틱이 섞이고, 그것을 셸 인자 하나로 나르면 **셸이
// 먼저 깨뜨린다.** 그러면 (옳게도) 거절당하고, 거절당한 사람은 `fd add` 로 흘러가
// 판단 연결을 잃는다 — 이 손잡이가 막으려던 바로 그 대체 경로다. stdin 은 `--body`
// 가 이미 쓰므로 이쪽은 파일이어야 한다.
//
// 파일을 못 읽으면 **빈 목록으로 접지 않고 오류를 낸다.** 접으면 경로 오타 하나로
// 후속을 잃은 채 항목이 닫힌다 — 깨진 JSON 과 정확히 같은 종류의 침묵이다.
func parseFollowups(raw string) ([]followupReq, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	raw, err := readArgValue(raw, "후속")
	if err != nil {
		return nil, err
	}
	// 엄격히 읽는다: 모르는 키(최상위 · decision · lines 칸 안 - `decisions` · `humans` 같은 오타)는 거절이다. 버리면 사람이 고를 보기 · 사람
	// 줄이 빠진 카드가 「완료」로 닫힌다. 옛 손잡이가 붙이던 키(followupLegacyKeys)만 받아 버린다.
	var objs []map[string]json.RawMessage
	if err := decodeStrict(raw, &objs); err != nil {
		return nil, err
	}
	out := make([]followupReq, 0, len(objs))
	for i, o := range objs {
		for _, k := range followupLegacyKeys {
			delete(o, k)
		}
		// 최상위 키는 글자 그대로 맞댄다(encoding/json 은 `Decision` 을 decision 으로 받아 준다 - 철자가 다른 키는 오타로 본다).
		for k := range o {
			if !slices.Contains(followupKnownKeys, k) {
				return nil, fmt.Errorf("%d번째 후속: 모르는 키 %q (받는 키: %s)", i+1, clip(k, 40), strings.Join(followupKnownKeys, " · "))
			}
		}
		b, err := json.Marshal(o)
		if err != nil {
			return nil, err
		}
		var f followupReq
		if err := decodeStrict(string(b), &f); err != nil {
			return nil, fmt.Errorf("%d번째 후속: %w", i+1, err)
		}
		out = append(out, f)
	}
	return out, nil
}

// followupKnownKeys 는 후속 객체의 키다(followupReq 의 JSON 이름 - 시험이 맞댄다).
var followupKnownKeys = []string{"id", "title", "body", "paths", "labels", "after", "project", "decision", "lines"}

// followupLegacyKeys 는 후속 객체에서 받아 버리는 옛 키다(작업자 꼬리말의 카드 까닭 blocks - 사람이 fd finish --followups 에 그대로 옮겨 붙인다).
var followupLegacyKeys = []string{"blocks"}

// leaveClaim 은 `fd pick --leave` 다 — **이 세션이 자기 선점을 놓는다.**
//
// ★ `fd claim release` 와 다르다. 저쪽은 **남의**(죽은 세션의) 선점을 사람이 회수하는
// 표면이고 손잡이가 항목 id 다. 이쪽은 자기 것이라 세션 좌표가 필요하고, 항목 id 는
// 선택이다(안 주면 쥔 전부).
//
// 사유가 비었는지는 **서버가 판정한다.** 사본을 여기 두면 두 벌이 표류한다
// (claim release 가 같은 규율을 적어 뒀다).
func (a *App) leaveClaim(ctx context.Context, fromFlag, project string, itemIDs []string, reason string, out io.Writer) int {
	a.cli.Flush(ctx)
	// 세션은 pick 과 같은 단서 대조로 정하고(requiredSession), 그 행을 방금 읽은 cc 를 대화 증명으로 싣는다 - 같은 대화의 다른 카드가 쥔
	// 선점을 지목해 놓는 갈래는 서버가 그것을 밝힌 요청에만 연다(/clear 전 대화의 늦은 놓기가 새 대화의 형제 선점을 놓지 않게).
	sess, err := a.requiredSession(ctx, fromFlag, "pick")
	if err != nil {
		fmt.Fprintln(out, FailureLine("반납하지 못했다", err, nil))
		return 1
	}
	a.cli.Session = sess.ID
	item := ""
	if len(itemIDs) > 0 {
		item = itemIDs[0]
	}
	res, err := a.cli.Write(ctx, CmdClaimLeave, claimLeavePath(), claimLeaveReq{
		Project: project, SessionID: sess.ID, SessionCC: sess.CC, ItemID: item, Reason: reason,
	})
	if err != nil {
		fmt.Fprintln(out, FailureLine("반납하지 못했다", err, nil))
		return 1
	}
	var lr service.ClaimLeaveResult
	if err := json.Unmarshal(res.Body, &lr); err != nil {
		fmt.Fprintf(out, "반납은 됐으나 응답 해석 실패: %v\n", err)
		return 1
	}
	fmt.Fprintln(out, mcpsrv.RenderLeave(lr))
	a.printTail(ctx, out)
	return 0
}

// hasSessionAxis 는 이 실행에 세션 축이 있는가다: FD_SESSION · --cc-session · 하네스 세션 환경 가운데 하나가 찼거나, 환경이 둘 이상
// 차 부딪혔다(sessionAxis 의 사유). 없으면 세션 밖의 실행이다(사람 셸).
func (a *App) hasSessionAxis(fromFlag string) bool {
	if v, ok := a.env("FD_SESSION"); ok && strings.TrimSpace(v) != "" {
		return true
	}
	cc, why := a.sessionAxis(fromFlag, "이 명령")
	return cc != "" || why != ""
}

func (a *App) sessionID(ctx context.Context, fromFlag string) (string, error) {
	if s := strings.TrimSpace(fromFlag); s != "" {
		a.flagCC = s // 이 쓰기의 세션 cc(첨부 허용 뿌리 - attachCC)
		// ★ FD_SESSION 갈래보다 먼저 잰다 - 그 갈래가 먼저 돌아가면 환경과 다른 --cc-session 이 거절 없이 지나간다.
		if r := a.ccFlagRefusal(s); r != "" {
			return "", errors.New(r)
		}
	}
	if v, ok := a.env("FD_SESSION"); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v), nil
	}
	cc, why := a.sessionAxis(fromFlag, "이 명령")
	if why != "" {
		return "", fmt.Errorf("%s", why)
	}
	if cc == "" {
		return "", fmt.Errorf("%s 를 못 읽었다 — 그 탐지가 깨진 것이다(fd doctor 가 그 축을 잰다)", a.sessionEnvName())
	}
	res, _, err := a.OpenSession(ctx, cc, "")
	if err != nil {
		return "", err
	}
	return res.Session.ID, nil
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "(못 읽음)"
	}
	return s
}

// urlPath 는 경로 성분 하나를 이스케이프한다. 항목 id 에 '/' 가 허용되므로 필요하다.
func urlPath(s string) string {
	return strings.ReplaceAll(urlValue(s), "+", "%20")
}

const afterCutHelp = "fd after cut <item-id> --item <dep> | --job <잡> | --sha <커밋>  — 걸린 선행 하나를 끊는다"

// runAfter 는 `fd after …` 의 하위 명령을 가른다.
func (a *App) runAfter(ctx context.Context, args []string, out io.Writer) int {
	// 선두가 플래그면 하위 명령을 빼먹은 것이다(runClaim·runLane 과 같은 갈래) — 그대로 두면
	// `fd after --item x` 가 "모르는 하위 명령: --item" 이라는 엉뚱한 말을 한다.
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		fmt.Fprintln(out, "after 하위 명령을 줘라. 지금 있는 것은 cut 하나다:")
		fmt.Fprintln(out, "  "+afterCutHelp)
		return 2
	}
	switch args[0] {
	case "cut":
		return a.runAfterCut(ctx, args[1:], out)
	default:
		fmt.Fprintf(out, "모르는 after 하위 명령: %s\n  %s\n", clip(args[0], 40), afterCutHelp)
		return 2
	}
}

// runAfterCut 은 `fd after cut <item-id> --item <dep>` 이다.
//
// ★ **`after-dropped-dep` 의 유일한 탈출구다.** judge.AfterSatisfied 는 선행 항목이 폐기되면
// "기다려도 안 풀린다 — 선행을 고쳐라"를 내는데, 그 명령을 집행할 동사가 하나도 없었다:
// add·claim·finish·move·note·land·alloc·snapshot 어느 것도 item_after 행을 못 지운다.
// 처방이 있는데 수단이 없으면 항목은 영구히 굶고, `pick` 추천 1순위로는 영영 안 뜬다.
// 실측 피해 2건(image-model-8b-swap · t3-gpu-perf-measure)이 그 모양으로 멈춰 있었고,
// 그 전에도 같은 벽이 두 번 나와 둘 다 close_reason 으로 우회됐다.
//
// ★ 축을 **세 플래그로 가른다**(--dep 하나로 받지 않는다). item·job·sha 는 서로 다른 칸이고
// 처방도 다르다 — 한 칸으로 받으면 서버가 어느 축인지 추측해야 하고, 추측이 틀리면
// "그런 선행이 없다"가 나가는데 진짜 사유는 축을 틀린 것이 된다.
//
// ★ 고칠 수 있는 것은 **선행 한 축뿐이다.** 항목 본문은 이 동사가 아니라 `fd amend` 가
// 고친다(title·body·paths 축 셋으로 못박혀 있다, 2026-09-16 에 열렸다, DESIGN §11) —
// 이 동사는 그 셋을 안 건드린다. 한 축을 두 동사가 물면 "무엇을 고칠 수 있나"가 표면마다
// 갈리고 그 차이를 아무도 못 따라간다 — move 가 프로젝트 한 축으로 못박은 것과 같은 규율이다.
func (a *App) runAfterCut(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("after cut")
	depItem := fs.String("item", "", "끊을 선행 항목 id(after-dropped-dep 이 가리키는 것)")
	depJob := fs.String("job", "", "끊을 선행 잡 id")
	depSHA := fs.String("sha", "", "끊을 선행 커밋 sha(after-bad-ref 면 이쪽이다)")
	session := fs.String("cc-session", "", "Claude Code 세션 id")
	itemID, rest := TakeFirstPositional(args)
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if itemID == "" {
		itemID = fs.Arg(0)
	}
	if strings.TrimSpace(itemID) == "" {
		fmt.Fprintln(out, "선행을 끊을 항목 id 를 줘라:")
		fmt.Fprintln(out, "  "+afterCutHelp)
		return 2
	}

	// ★ 축 수를 **여기서** 센다. 빈 요청을 보내도 서버가 거절하지만, 그 왕복은 오프라인에서
	// 아웃박스에 쌓이는 쓰기가 된다 — 되돌릴 수 없는 명령은 알 수 있는 오류로 미리 세운다.
	dep := afterWire{
		Item: strings.TrimSpace(*depItem),
		Job:  strings.TrimSpace(*depJob),
		SHA:  strings.TrimSpace(*depSHA),
	}
	n := 0
	for _, v := range []string{dep.Item, dep.Job, dep.SHA} {
		if v != "" {
			n++
		}
	}
	if n != 1 {
		fmt.Fprintf(out, "끊을 선행의 축을 정확히 하나 줘라(지금 %d개다):\n", n)
		fmt.Fprintln(out, "  "+afterCutHelp)
		fmt.Fprintln(out, "지금 무엇이 걸려 있는지는 fd pick <item-id> 의 항목 절이 낸다.")
		return 2
	}

	sess, _ := a.sessionID(ctx, *session)
	a.cli.Session = sess
	// ★ 리터럴 "after cut" 대신 CmdAfterCut 을 쓴다(CmdProjectRemove 와 같은 이유) —
	// offline.go·outbox.go 가 이 이름으로 명시 갈래를 잡아 뒀다. 여기서 오타를 내면
	// 그 갈래를 못 타고 표 밖 기본값으로 조용히 떨어지는데, 상수를 쓰면 그 오타가
	// 컴파일 오류가 된다.
	res, err := a.cli.Write(ctx, CmdAfterCut, afterCutPath(itemID), afterCutReq{
		Project: a.proj.ID, SessionID: sess, Dep: dep,
	})
	if err != nil {
		fmt.Fprintln(out, FailureLine("선행을 못 끊었다", err, nil))
		return 1
	}
	var got struct {
		Cut  model.After `json:"cut"`
		Item struct {
			ID    string        `json:"ID"`
			Title string        `json:"Title"`
			After []model.After `json:"After"`
		} `json:"item"`
	}
	if uerr := json.Unmarshal(res.Body, &got); uerr != nil {
		fmt.Fprintf(out, "끊었으나 응답을 못 읽었다: %v\n", uerr)
		return 1
	}
	fmt.Fprintf(out, "after cut · %s 에서 선행 %s 를 끊었다\n", got.Item.ID, afterOneLine(got.Cut))
	// ★ **남은 선행을 낸다.** 이 명령은 하나씩 끊으므로, 남은 것이 안 보이면 "이제 집을 수 있나"에
	// 답하려고 pick 을 다시 불러야 하고 "하나 풀었더니 또 하나"가 반복된다.
	if len(got.Item.After) == 0 {
		fmt.Fprintln(out, "남은 선행: 없다 — 이제 이 항목은 선행 축에서 안 막힌다.")
	} else {
		fmt.Fprintf(out, "남은 선행 %d건:\n", len(got.Item.After))
		for _, a := range got.Item.After {
			fmt.Fprintf(out, "  · %s\n", afterOneLine(a))
		}
	}
	return 0
}

// afterOneLine 은 선행 하나를 축 이름과 함께 한 줄로 낸다.
// 축을 안 적으면 같은 값이 항목 id 인지 sha 인지 화면에서 안 갈린다.
func afterOneLine(a model.After) string {
	switch {
	case a.Job != "":
		return "job=" + clip(a.Job, 100)
	case a.SHA != "":
		return "sha=" + clip(a.SHA, 40)
	default:
		return "item=" + clip(a.Item, 100)
	}
}

// runMove 는 `fd move <item-id> --project <대상>` 이다.
//
// 왜 이 명령이 있나: 항목을 잘못된 프로젝트에 등록하면 되돌릴 길이 **0** 이었다.
// move 가 없고, drop 후 같은 id 재등록은 "id 는 전역 유일" 규칙이 409 로 막으며,
// 본문·경로를 고치는 명령도 **그때는** 없었다. 그래서 fd 항목 10건이 platform 에
// 갇혀 **fd 레포에서 `fd next` 가 그것을 하나도 못 보는** 상태가 실제로 났다.
// (셋째 조건은 2026-09-16 에 풀렸다 — `fd amend` 가 title·body·paths 를 고친다. 그래도
// 프로젝트 축은 amend 의 축이 아니라서 이 명령이 그 자리를 그대로 지킨다. 이 문단을
// 지우지 않고 과거형으로 남기는 이유는 여기가 **왜 이 명령이 생겼는지**를 적는 자리라서다.)
//
// 고칠 수 있는 것은 **프로젝트 한 축뿐이다.** amend 의 세 축으로 번지지 않게 여기서 막는다 —
// 그 셋은 `fd amend` 의 몫이고, 한 축을 두 동사가 물면 "무엇을 고칠 수 있나"가 갈린다.
func (a *App) runMove(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("move")
	to := fs.String("project", "", "대상 프로젝트 id")
	session := fs.String("cc-session", "", "Claude Code 세션 id")
	itemID, rest := TakeFirstPositional(args)
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if itemID == "" {
		itemID = fs.Arg(0)
	}
	if strings.TrimSpace(itemID) == "" {
		fmt.Fprintln(out, "옮길 항목 id 를 줘라: fd move <item-id> --project <대상>")
		return 2
	}
	if strings.TrimSpace(*to) == "" {
		fmt.Fprintln(out, "대상 프로젝트를 줘라: fd move <item-id> --project <대상>")
		return 2
	}
	sess, _ := a.sessionID(ctx, *session)
	a.cli.Session = sess
	// ★ 리터럴 "move" 대신 CmdMove 를 쓴다(CmdProjectRemove 와 같은 이유) — offline.go·
	// outbox.go 가 이 이름으로 명시 갈래를 잡아 뒀다. 오타는 여기서 컴파일 오류가 된다.
	res, err := a.cli.Write(ctx, CmdMove, "/api/v1/items/"+urlPath(itemID)+"/move", moveReq{
		Project: a.proj.ID, SessionID: sess, To: *to,
	})
	if err != nil {
		fmt.Fprintln(out, FailureLine("항목을 못 옮겼다", err, nil))
		return 1
	}
	var got struct {
		From      string `json:"from"`
		To        string `json:"to"`
		CrossRefs int    `json:"cross_refs"`
		Item      struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"item"`
	}
	if uerr := json.Unmarshal(res.Body, &got); uerr != nil {
		fmt.Fprintf(out, "옮겼으나 응답을 못 읽었다: %v\n", uerr)
		return 1
	}
	fmt.Fprintf(out, "move · %s 를 %s → %s 로 옮겼다\n", got.Item.ID, got.From, got.To)
	if got.Item.Title != "" {
		fmt.Fprintf(out, "제목: %s\n", got.Item.Title)
	}
	if got.CrossRefs > 0 {
		// ★ **문구가 뒤집혔다(증분 015).** 옛 문구는 "그 관계는 프로젝트를 넘어 표현되지
		//   않으므로 확인해라"였다 — 그때는 실제로 죽었다. 이제 이동이 그 참조를 새
		//   프로젝트로 다시 쓰므로 이 수는 **살린 건수**다. 옛 문구를 남겨 두면 사람이
		//   멀쩡한 관계를 고치러 간다.
		fmt.Fprintf(out, "옛 프로젝트에 남은 항목 %d건이 이 항목을 선행으로 가리켰고, "+
			"그 참조를 새 프로젝트로 다시 썼다(관계가 따라왔다).\n", got.CrossRefs)
	}
	return 0
}

const labelHelp = "fd label <item-id> --add <꼬리표> --rm <꼬리표>  — 이미 있는 항목의 꼬리표를 고친다(둘 다 반복 지정 가능)"

// runLabel 은 이미 있는 항목의 꼬리표를 고친다.
//
// ★ 고칠 수 있는 축은 **꼬리표 하나뿐**이다 — move 가 프로젝트 한 축으로 못박은 것과
// 같은 좁기다. 본문·제목은 이 동사가 아니라 `fd amend` 가 고친다(축 셋으로 못박혀
// 있다, 2026-09-16 에 열렸다) — 이 동사는 그 축을 안 건드린다. 선행의 사후 수정은
// 여전히 DESIGN §11 이 "안 만든다"로 판정했다.
func (a *App) runLabel(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("label")
	project := fs.String("project", "", "워크스페이스 멤버 프로젝트에 건다(비면 이 세션의 것). 명부 밖 이름은 서버가 거절한다")
	var add, rm stringList
	fs.Var(&add, "add", "더할 꼬리표(반복 지정 가능). 'tickler' 만 굶김 축에서 빠진다")
	fs.Var(&rm, "rm", "뺄 꼬리표(반복 지정 가능)")
	session := fs.String("cc-session", "", "Claude Code 세션 id")
	itemID, rest := TakeFirstPositional(args)
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if itemID == "" {
		itemID = fs.Arg(0)
	}
	if strings.TrimSpace(itemID) == "" {
		fmt.Fprintln(out, "꼬리표를 고칠 항목 id 를 줘라:")
		fmt.Fprintln(out, "  "+labelHelp)
		return 2
	}
	// ★ 빈 요청을 **여기서** 막는다. 서버도 거절하지만 그 왕복은 오프라인에서
	// 아웃박스에 쌓이는 쓰기가 된다 — runAfterCut 이 축 수를 여기서 세는 것과 같은 규율이다.
	if len(nonBlankPositionals(add))+len(nonBlankPositionals(rm)) == 0 {
		fmt.Fprintln(out, "더하거나 뺄 꼬리표를 하나는 줘라:")
		fmt.Fprintln(out, "  "+labelHelp)
		return 2
	}

	// ★ 세션 탐지가 실패하면 보내지 않는다(writeSession). 빈 세션으로 보내면 서버는 사람의 쓰기로 보고 물은 차례 관문을 연다.
	sess, err := a.writeSession(ctx, *session, "fd label", true, nil)
	if err != nil {
		fmt.Fprintf(out, "꼬리표를 고치지 않았다(쓰기 0): %v\n", err)
		return 1
	}
	a.cli.Session = sess.ID
	res, err := a.cli.Write(ctx, CmdLabel, labelPath(itemID), labelReq{
		Project: a.TargetProject(*project), SessionID: sess.ID, SessionCC: sess.CC, Add: add, Rm: rm,
	})
	if err != nil {
		fmt.Fprintln(out, FailureLine("꼬리표를 못 고쳤다", err, nil))
		return 1
	}
	// ★ mcpsrv.RenderLabel 로 낸다 — mcpbackend.go 의 SetLabels 가 같은 응답을 같은
	// 타입으로 언마셜한다. 손으로 다시 짜면(옛 코드) tickler 의 선두 규칙 문구를
	// CLI 사용자만 못 보는 결함이 난다 — RenderBoard·RenderNote·RenderPick·RenderFinish·
	// RenderLand 가 이미 지키는 규율이고 label 만 예외였다.
	var got service.LabelResult
	if uerr := json.Unmarshal(res.Body, &got); uerr != nil {
		fmt.Fprintf(out, "고쳤으나 응답을 못 읽었다: %v\n", uerr)
		return 1
	}
	fmt.Fprint(out, mcpsrv.RenderLabel(got))
	return 0
}

const amendHelp = "fd amend <item-id> --title <제목> --body <본문> --path <경로> --decision <JSON|@파일> --lines <JSON|@파일> --reason <사유>"

// runAmend 는 `fd amend` 다.
//
// ★ 고칠 수 있는 축은 title·body·paths **셋**이다(DESIGN §11, 2026-09-16 에 열렸다).
// 꼬리표는 `fd label` 이고 선행·상태는 이 동사가 안 고친다.
//
// ★ 오프라인에서 거절된다 — 재생 시점의 값이 달라지면 개정 이력이 거짓을 담는다.
func (a *App) runAmend(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("amend")
	project := fs.String("project", "", "워크스페이스 멤버 프로젝트에 건다(비면 이 세션의 것). 명부 밖 이름은 서버가 거절한다")
	title := fs.String("title", "", "새 제목(안 주면 안 고친다)")
	body := fs.String("body", "", "새 본문(- 이면 stdin 에서 읽는다. 안 주면 안 고친다)")
	var paths stringList
	fs.Var(&paths, "path", "새 경로(반복 지정 가능). **한 번이라도 주면 목록 전체를 이것으로 바꾼다**")
	reason := fs.String("reason", "", "왜 고치나(필수). 개정 이력에 남는다")
	decision := fs.String("decision", "", decisionFlagHelp+". --body 와 함께면 body 는 자유 본문, 없으면 지금 본문의 결정만 갈아 끼운다")
	lines := fs.String("lines", "", linesFlagHelp)
	session := fs.String("cc-session", "", "Claude Code 세션 id")
	itemID, rest := TakeFirstPositional(args)
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if itemID == "" {
		itemID = fs.Arg(0)
	}
	if strings.TrimSpace(itemID) == "" {
		fmt.Fprintln(out, "고칠 항목 id 를 줘라:")
		fmt.Fprintln(out, "  "+amendHelp)
		return 2
	}

	// ★ 어느 플래그가 **실제로 주어졌는가**를 본다. fs.Visit 는 준 것만 돈다 —
	//   기본값 비교로 가르면 `--title ""`(빈 제목으로 바꿔라)가 생략과 안 갈린다.
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })

	// ★ Reason 은 **판정에만** 다듬은 값을 쓴다. 전송은 원문 그대로 한다(재리뷰 M-2) —
	//   store/amend.go 가 "저장은 원문 그대로, 거절 판정에만 다듬은 값"으로 못박았고
	//   service/amend.go 는 그 계약을 지키려 일부러 in.Reason 을 안 덮었다("여기서
	//   덮으면 이 층이 그 결정을 말없이 뒤집는다"). 가장 바깥 층인 CLI 가 다듬어
	//   보내면 그 계약이 여기서부터 깨진다 — 양끝 공백이 사유에서 사라진 채로 저장된다.
	trimmedReason := strings.TrimSpace(*reason)
	req := amendReq{Reason: *reason}
	if given["title"] {
		t := *title
		req.Title = &t
	}
	if given["body"] {
		text := a.resolveBody(*body) // `-` 면 stdin
		req.Body = &text
	}
	if given["path"] {
		// ★ nonBlankPositionals(:111) 로 거른다(재리뷰 I-3) — 안 그러면 `--path ""` 는
		//   `[]` 가 아니라 `[""]` 를 그대로 보내고 store 가 빈 경로 한 칸을 저장한다.
		//   서버는 paths:[] 를 이미 일급으로 다룬다(겹침 계산 자체를 안 돌린다,
		//   커밋 f53fac9) — CLI 만 그 자리에 못 갔던 결함이었다. 이 필터가
		//   "한 번이라도 주면 목록 전체를 바꾼다"와 "공백만 든 경로는 뺀다"를
		//   동시에 지킨다 — `--path ""` 하나만 주면 목록이 정말 비워진다.
		p := nonBlankPositionals(paths)
		req.Paths = &p
	}

	// ★ 빈 요청과 빈 사유를 **여기서** 막는다. 서버도 거절하지만 그 왕복은 오프라인에서
	//   미도달 오류가 되어 사용자에게 "서버에 못 닿았다"로 보인다 — 실제 원인은 인자다.
	dec, lin, cerr := parseCardFlags(given, *decision, *lines)
	if cerr != nil {
		fmt.Fprintln(out, "고치지 않았다(쓰기 0): "+cerr.Error())
		return 2
	}
	req.Decision, req.Lines = dec, lin
	if req.Title == nil && req.Body == nil && req.Paths == nil && !req.hasCardFields() {
		fmt.Fprintln(out, "고칠 축을 하나는 줘라 — --title·--body·--path·--decision·--lines 중 하나 이상:")
		fmt.Fprintln(out, "  "+amendHelp)
		return 2
	}
	if trimmedReason == "" {
		fmt.Fprintln(out, "고친 사유를 줘라(--reason) — 사유 없는 수정은 나중에 되짚을 수 없다.")
		fmt.Fprintln(out, "  한 구절이면 된다: --reason '경로 리네임 추종'")
		return 2
	}

	sess, _ := a.sessionID(ctx, *session)
	a.cli.Session = sess
	req.Project, req.SessionID = a.TargetProject(*project), sess

	res, err := a.cli.Write(ctx, CmdAmend, amendPath(itemID), req)
	if err != nil {
		fmt.Fprintln(out, FailureLine("못 고쳤다", err, nil))
		return 1
	}
	// ★ mcpsrv.RenderAmend 로 낸다 — 손으로 다시 짜면 겹침 파급 문구를 CLI 사용자만
	//   못 보는 결함이 난다(label 이 정확히 그 결함을 겪었다).
	var got service.AmendResult
	if uerr := json.Unmarshal(res.Body, &got); uerr != nil {
		fmt.Fprintf(out, "고쳤으나 응답을 못 읽었다: %v\n", uerr)
		return 1
	}
	fmt.Fprint(out, mcpsrv.RenderAmend(got))
	// 본문의 겹침 줄이 가리키는 쌍 · 같은 일의 갈래 표지는 꼬리에 있다 - MCP amend 와 같은 함수 · 렌더다.
	a.printTailWith(ctx, out, mcpsrv.AmendOverlapTail(got))
	return 0
}

const showHelp = "fd show <item-id>  — 항목 하나의 지금 본문·개정 이력·걸린 판단을 낸다(닫힌 항목도 된다)"

// runShow 는 `fd show` 다. **읽기다** — 선점하지 않고 아무것도 안 고친다.
//
// ★ 그래서 닫힌 항목도 낸다. 그것이 이 동사의 존재 이유다: judgment_link 를 역방향으로
// 읽는 경로가 pick 하나뿐이었고 그쪽은 열린 항목만 준다(실측 2026-09-17 — 닫힌 항목에
// 걸린 판단 1,985건이 도달 불가였고 그중 ask 가 5건이다).
//
// ★ 오프라인이면 **캐시 + 배너**다(status·next 와 같은 갈래, JudgeOffline 의 CmdShow).
// 거절이 아니다 — 낡아도 값이 있고, 닫힌 항목은 애초에 안 움직인다.
func (a *App) runShow(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("show")
	project := fs.String("project", "", "워크스페이스 멤버 프로젝트의 항목을 본다(비면 이 세션의 것). 명부 밖 이름은 서버가 거절한다")
	session := fs.String("cc-session", "", "Claude Code 세션 id")
	itemID, rest := TakeFirstPositional(args)
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if itemID == "" {
		itemID = fs.Arg(0)
	}
	if strings.TrimSpace(itemID) == "" {
		fmt.Fprintln(out, "읽을 항목 id 를 줘라:")
		fmt.Fprintln(out, "  "+showHelp)
		return 2
	}
	a.cli.Flush(ctx)
	// ★ 세션을 못 얻어도 진행한다. 이 축이 하는 일은 워크스페이스 관문 하나뿐이고
	//   (서버의 GateTargetProject), 조회는 세션 없이도 성립한다 — runStatus 와 같은 규율이다.
	sess, _ := a.sessionID(ctx, *session)
	a.cli.Session = sess

	rr, err := a.cli.Read(ctx, showPath(itemID, a.TargetProject(*project), sess))
	if err != nil {
		if rr.Banner != "" {
			fmt.Fprintln(out, rr.Banner)
		}
		fmt.Fprintf(out, "항목을 못 읽었다: %v\n", err)
		return 1
	}
	if !rr.Fresh {
		fmt.Fprintln(out, rr.Banner)
		fmt.Fprintln(out, "아래는 캐시된 스냅숏이다 — 그 뒤에 얹힌 판단·개정은 여기 없다.")
	}
	// ★ mcpsrv.RenderShow 로 낸다 — 손으로 다시 짜면 예산 절단 문구나 "못 읽었다"를
	//   CLI 사용자만 못 보는 결함이 난다(label 이 정확히 그 결함을 겪었다).
	var got service.ShowResult
	if uerr := json.Unmarshal(rr.Body, &got); uerr != nil {
		fmt.Fprintf(out, "읽었으나 응답을 못 해석했다: %v\n", uerr)
		return 1
	}
	fmt.Fprint(out, mcpsrv.RenderShow(got, mcpsrv.ShowRenderOptions{Now: a.now()}))
	return 0
}
