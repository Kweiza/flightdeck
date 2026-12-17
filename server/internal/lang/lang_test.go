package lang

import (
	"bytes"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
)

// 표의 규칙 하나하나가 컴파일되고, 번역문이 **없는 캡처를 가리키지 않는다.**
//
// ★ 이 시험이 없어서 난 일(2026-09-25, 첫 빌드): 칸 종류가 없는 `{}` 를 읽다가
// compileRule 이 패닉했고, 그 패닉이 SessionStart 훅을 죽였다 — 훅은 fail-open 이
// 계약인데 번역이 그 아래에서 계약을 깼다. 지금은 Text 가 패닉을 삼키지만, 삼킨 규칙은
// 영영 영어를 못 낸다. 그래서 규칙은 여기서 전부 한 번씩 컴파일한다.
func TestEveryRuleCompilesAndReferencesOnlyItsCaptures(t *testing.T) {
	ref := regexp.MustCompile(`\{(\d+)\}`)
	check := func(table string, rows [][2]string) {
		seen := map[string]bool{}
		for i, p := range rows {
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("%s[%d] %q 가 컴파일 중 패닉했다: %v", table, i, p[0], r)
					}
				}()
				r := compileRule(p[0], p[1])
				groups := r.re.NumSubexp()
				for _, m := range ref.FindAllStringSubmatch(p[1], -1) {
					n, _ := strconv.Atoi(m[1])
					if n < 1 || n > groups {
						t.Errorf("%s[%d] %q 의 번역이 {%d} 를 쓰는데 캡처는 %d개다", table, i, p[0], n, groups)
					}
				}
				if !HasHangul(p[0]) {
					t.Errorf("%s[%d] %q 에 한글이 없다 — 이 규칙은 한국어 출력을 못 만난다", table, i, p[0])
				}
				if HasHangul(p[1]) {
					t.Errorf("%s[%d] 번역 %q 에 한글이 남았다", table, i, p[1])
				}
			}()
			if seen[p[0]] {
				t.Errorf("%s[%d] %q 가 두 번 나온다 — 뒤의 것은 영영 안 맞는다", table, i, p[0])
			}
			seen[p[0]] = true
		}
	}
	check("catalog", catalog)
	check("jsCatalog", jsCatalog)
	if len(rules()) != len(catalog) || len(jsRules()) != len(jsCatalog) {
		t.Fatalf("컴파일된 규칙 수가 표와 다르다: %d/%d, %d/%d", len(rules()), len(catalog), len(jsRules()), len(jsCatalog))
	}
}

// 한국어(기본값)는 **한 바이트도** 안 바꾼다 — 기존 시험 수천 개가 그 문장을 잠그고 있다.
func TestKoreanIsIdentity(t *testing.T) {
	in := "잡혀 있는 작업 3건 (선점 기준이다 — 세션의 생사가 아니다)\n<b>보드</b>"
	for _, v := range []string{"", "ko", "KO", "ko-KR", "korean", "fr"} {
		l, _ := Parse(v)
		if got := l.Text(in); got != in {
			t.Errorf("FD_LANG=%q 가 글을 바꿨다: %q", v, got)
		}
		if got := string(l.HTML([]byte(in))); got != in {
			t.Errorf("FD_LANG=%q 가 HTML 을 바꿨다: %q", v, got)
		}
	}
	if _, ok := Parse("fr"); ok {
		t.Error("모르는 값(fr)을 아는 값으로 받았다 — 조용히 한국어로 떨어졌다는 사실을 호출자가 못 본다")
	}
	for _, v := range []string{"en", "EN", "en-US", "en_US.UTF-8", "english"} {
		if l, ok := Parse(v); !ok || l != English {
			t.Errorf("FD_LANG=%q 가 영어가 아니다: %q %v", v, l, ok)
		}
	}
}

func TestTextTranslatesBoardLines(t *testing.T) {
	cases := map[string]string{
		"잡혀 있는 작업 3건 (선점 기준이다 — 세션의 생사가 아니다)":                                   "Claimed work: 3 (counted by claims — not by whether a session is alive)",
		"land · 너는 2번째다 (줄 행 2 · 자원 landing)":                                   "land · you are #2 in line (row 2 · resource landing)",
		"land · 네 차례다 — landing 를 쥐었다 (줄 행 1)":                                  "land · your turn — you hold landing (row 1)",
		" 01M3ADY6… add-rate-limit · ● 활동 4초 전":                                 " 01M3ADY6… add-rate-limit · ● active 4s ago",
		"큐 열림 3건(최고령 1시간 5분)":                                                   "Queue: 3 open (oldest 1h 5m)",
		"flightdeck 세션 신규(S1) · 프로젝트 p · /w · 서브 프로젝트 낡음 2건(fd project sub ls)": "flightdeck new session (S1) · project p · /w · 2 stale subproject definition(s) (fd project sub ls)",
		"flightdeck 세션 재개(S1) · 프로젝트 p · /w · 이 세션: 서브 프로젝트 board 조정(보드 알림 받는 곳 등록됨) · 서브 프로젝트 낡음 2건(fd project sub ls)": "flightdeck session resumed (S1) · project p · /w · this session: coordinates sub-project board (board notification receiver registered) · 2 stale subproject definition(s) (fd project sub ls)",
		"flightdeck 세션 신규(S1) · 프로젝트 p · /w · 이 세션: 프로젝트 조정(보드 알림 받는 곳 건너뜀)":                                             "flightdeck new session (S1) · project p · /w · this session: coordinates the project (board notification receiver skipped)",
		"flightdeck 세션 신규(S1) · 프로젝트 p · /w · 이 세션: 프로젝트 조정(보드 알림 받는 곳 등록 못 함)":                                          "flightdeck new session (S1) · project p · /w · this session: coordinates the project (could not register the board notification receiver)",
		"서브 프로젝트 낡음(이 브랜치 몫) 2건(미확인 1):":                                                                                 "Subproject staleness (this branch): 2 (1 unconfirmed):",
		"  외 4건(이 브랜치 몫이라 fd project sub ls 에는 없다)":                                                                      "  4 more (this branch's share - fd project sub ls does not list them)",
		"서브 프로젝트 낡음 3건(기본 브랜치, 이 브랜치 탓인지는 안 쟀다): fd project sub ls":                                                      "3 stale subproject definition(s) on the default branch (not checked whether this branch caused them): fd project sub ls",
		"서브 프로젝트 낡음(이 브랜치 몫): 미확인(시간 초과)":                                                                                "Subproject staleness (this branch): unconfirmed (timed out)",
		"● 활동 방금":               "● active just now",
		"· 열림 방금":               "· opened just now",
		"1 ← 01M3AF (점유 중, 방금)": "1 ← 01M3AF (holding, just now)",
		"2 ← 01M3AG (대기 방금)":    "2 ← 01M3AG (queued just now)",
		"   api · claude · add-rate-limit +0 · active · 경로 2: a.go, b.go · tool 8초": "   api · claude · add-rate-limit +0 · active · paths (2): a.go, b.go · tool 8s",
	}
	for in, want := range cases {
		if got := English.Text(in); got != want {
			t.Errorf("\n in: %q\ngot: %q\nwant %q", in, got, want)
		}
	}
	// 반쪽 줄을 내지 않는다 — 단어 규칙("경로"·"항목")만 맞는 문장은 줄째 원문이다.
	half := "경로 실재: 이 문장은 표에 없고 항목이라는 낱말만 있다"
	if got := English.Text(half); got != half {
		t.Errorf("반쪽 번역이 나왔다: %q", got)
	}
	// 여러 줄이면 줄마다 따로 판정한다.
	if got := English.Text("큐 열림 2건\n이 줄은 표에 없다"); got != "Queue: 2 open\n이 줄은 표에 없다" {
		t.Errorf("줄마다 따로 판정하지 않았다: %q", got)
	}
	// 표에 없는 문장은 한국어 그대로다 — 추측 번역을 내지 않는다.
	if got := English.Text("이런 문장은 표에 없다"); got != "이런 문장은 표에 없다" {
		t.Errorf("표에 없는 문장이 바뀌었다: %q", got)
	}
	// "$" 가 들어 있는 원문·번역이 치환 문법으로 새지 않는다.
	if got := English.Text("이 셸에서는: fd land --ok · fd land --fail \"<사유>\" · fd land --leave \"<사유>\""); strings.Contains(got, "${") || HasHangul(got) {
		t.Errorf("치환 문법이 샜거나 번역이 안 됐다: %q", got)
	}
}

func TestHTMLTranslatesTextAttributesAndScriptStringsOnly(t *testing.T) {
	doc := `<!doctype html><html lang="ko"><head><title>보드</title><style>.a::after{content:"회수"}</style></head>` +
		`<body><h2>⑥ 판단 검색</h2><input placeholder="판단 전문 검색(FTS5)" value="회수" data-x="회수">` +
		`<p>선점 없는 세션 2건은 안 낸다 — 겹침 처방은 그 세션들도 그대로 본다.</p><p>이 줄은 표에 없다 &amp; 그대로 남는다</p>` +
		`<script>// 주석은 그대로: 더보기
var s = "더보기 " + 3 + "건 (남은 " + 5 + "건)";</script></body></html>`
	got := string(English.HTML([]byte(doc)))
	for _, want := range []string{
		`<html lang="en">`,
		`<h2>⑥ Judgment search</h2>`,
		`placeholder="Full-text judgment search (FTS5)"`,
		`value="회수" data-x="회수"`, // 폼 값·data 는 안 건드린다
		`content:"회수"`,           // style 안은 안 건드린다
		`// 주석은 그대로: 더보기`,        // 스크립트 주석은 안 건드린다
		`"More " + 3 + " (" + 5 + " left)"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("결과에 %q 가 없다:\n%s", want, got)
		}
	}
	if strings.Contains(got, "선점 없는 세션") {
		t.Errorf("텍스트 노드가 안 옮겨졌다:\n%s", got)
	}
	// 표에 없는 줄은 원문 그대로, 이스케이프도 그대로다.
	if !strings.Contains(got, "<p>이 줄은 표에 없다 &amp; 그대로 남는다</p>") {
		t.Errorf("표에 없는 줄이 바뀌었다:\n%s", got)
	}
}

func TestLineWriterTranslatesCompleteLinesAndFlushesTheRest(t *testing.T) {
	var buf bytes.Buffer
	w := English.Writer(&buf)
	_, _ = w.Write([]byte("큐 열림 2건\n큐 열"))
	if got := buf.String(); got != "Queue: 2 open\n" {
		t.Fatalf("완성된 줄만 나가야 한다: %q", got)
	}
	_, _ = w.Write([]byte("림 5건"))
	_ = w.Flush()
	if got := buf.String(); got != "Queue: 2 open\nQueue: 5 open" {
		t.Fatalf("조각이 이어 붙어 번역돼야 한다: %q", got)
	}
	var kb bytes.Buffer
	kw := Korean.Writer(&kb)
	_, _ = kw.Write([]byte("큐 열림 2건"))
	if kb.String() != "큐 열림 2건" {
		t.Fatalf("한국어 writer 는 그대로 흘려야 한다: %q", kb.String())
	}
}

// TestBoardWordsStayOnBoard 는 보드 문서 전용 표(boardCatalog)와 계정 화면 전용 표(screenCatalog · screenWords)가 제 문서 밖 출력에 닿지 않는지다
// (board-rd-13 리뷰). 문서 밖 출력 - 레인 회수 판단 본문(service 의 laneReleaseBody), MCP show 의 갈래 줄, CLI 의 낱말 줄 - 의 영어는 보드 표가
// 생기기 전(그 커밋의 부모 판)의 출력과 같아야 한다: 아래 want 는 그 판에서 잰 값이다. 계정 화면(HTML)은 제 표의 뜻으로 옮겨지고(갈래 = 서브
// 프로젝트, 표 · 행 = 원장의 표 · 행 수) 보드의 뜻(「Branches」)을 타지 않는다. 같은 낱말이 보드 문서(BoardHTML)에서는 보드의 뜻으로 옮겨진다.
func TestBoardWordsStayOnBoard(t *testing.T) {
	for in, want := range map[string]string{
		"줄 행: 7 · 세션 s-1 (대기 시작 2026-01-02T03:04:05Z · 경과 1m0s)": "줄 행: 7 · 세션 s-1 (대기 시작 2026-01-02T03:04:05Z · 경과 1m0s)", // laneReleaseBody
		"갈래: web": "갈래: web", // mcpsrv 의 갈래 줄
		"프로젝트":    "프로젝트", "표": "표", "갈래": "갈래", "시작": "시작", "끝": "끝", "다음": "다음", "지금": "지금", "닫기": "닫기", "결정": "결정", "진행": "진행",
		"보관": "Archive",                                    // 부모 판부터 일반 표에 있던 낱말은 그대로 옮겨진다
		"역할": "역할", "회원": "회원", "셈": "셈", "쓴 사람": "Author", // 계정 화면 낱말은 CLI 에 안 샌다(「쓴 사람」은 일반 표의 결정 기록 뜻 그대로)
	} {
		if got := English.Text(in); got != want {
			t.Errorf("보드 밖 글 %q 의 영어가 %q 다 - 보드 문서 표가 생기기 전과 같아야 한다(%q)", in, got, want)
		}
	}
	for in, want := range map[string]string{
		`<tr><th>프로젝트</th><th>표시</th><th>갈래</th><th>보관</th><th>지우기</th></tr>`: `<tr><th>Project</th><th>Display</th><th>Subprojects</th><th>Archive</th><th>Remove</th></tr>`, // admin.gohtml
		`<td><a href="x">갈래 관리</a></td>`:                                      `<td><a href="x">Manage subprojects</a></td>`,
		`<tr><th>표</th><th>행</th></tr>`:                                       `<tr><th>Table</th><th>Rows</th></tr>`, // remove_project.gohtml
		`<th>쓴 사람</th>`:                                                       `<th>Used by</th>`,                     // admin.gohtml 초대 표 - 일반 표의 「Author」가 아니다
	} {
		if got := string(English.HTML([]byte(in))); got != want {
			t.Errorf("계정 화면 조각 %q 의 영어가 %q 다 - 계정 화면 표의 뜻이어야 한다(%q)", in, got, want)
		}
	}
	board := string(English.BoardHTML([]byte(`<h2>결정 <span></span></h2><label>시작 <input></label><label>끝 <input></label><button>닫기</button><span aria-label="갈래">표</span>`)))
	if want := `<h2>Decisions <span></span></h2><label>From <input></label><label>To <input></label><button>Close</button><span aria-label="Branches">Table</span>`; board != want {
		t.Errorf("보드 문서의 낱말이 안 옮겨졌다:\n got %s\nwant %s", board, want)
	}
}

// TestScriptLiteralsOfEveryQuote 는 스크립트의 홑따옴표 · 백틱 리터럴도 큰따옴표 리터럴과 같은 표(jsCatalog)로 옮겨지는지다 - 따옴표 꼴만 다른
// 같은 글이 영어 화면에 한글로 남지 않는다. 안쪽에 큰따옴표가 있거나 자리표시(${)가 든 백틱은 맞댈 수 없어 그대로다.
func TestScriptLiteralsOfEveryQuote(t *testing.T) {
	doc := "<script>var a = \"자세히\", b = '자세히', c = `자세히`, d = `자세히 ${x}`, e = '자세히 \"x\"';</script>"
	got := string(English.HTML([]byte(doc)))
	if want := "<script>var a = \"Details\", b = 'Details', c = `Details`, d = `자세히 ${x}`, e = '자세히 \"x\"';</script>"; got != want {
		t.Errorf("리터럴 번역:\n got %s\nwant %s", got, want)
	}
	if got := jsLiteral(`'고른 보기'`); got != `'Your pick'` {
		t.Errorf("홑따옴표 리터럴 = %s", got)
	}
}

// ★ 사람 회수 한 줄(judge.ReclaimLine)을 꼬리로 싣는 줄은 영어로 한글 없이 옮겨진다 - 싣는 줄의 규칙이 {$} 로 꼬리를 먼저 삼키면 남은
// 조건 글을 옮길 규칙이 없어 줄 전체가 한국어로 되돌아간다(catalog 의 규칙 순서).
func TestReclaimLineCarriersTranslateWithoutHangul(t *testing.T) {
	for _, s := range []string{
		judge.ReclaimLine("p", "x"),
		judge.PriorConversationClaimAdvice("p", "x"),
		"서버를 올려라(/fd-update). 그 전에는 " + judge.ReclaimLine("p", "x"),
	} {
		if got := English.Text(s); HasHangul(got) {
			t.Errorf("영어에 한글이 남았다: %q", got)
		}
	}
}

// ★ 쥔 대화의 끝 관측 한 줄(judge.EndLine)은 갈래마다 영어로 한글 없이 옮겨진다 - 보드 카드 꼬리로 붙어도(앞 글 뒤 " · ") 같다.
func TestHolderEndLinesTranslateWithoutHangul(t *testing.T) {
	at := time.Date(2026, 12, 1, 3, 4, 0, 0, time.UTC)
	for _, e := range []judge.EndView{{How: judge.EndSessionEnd, At: at}, {How: judge.EndProcessGone, At: at}, {How: judge.EndWindowLeft, At: at},
		{How: judge.EndSessionEnd}, {How: judge.EndProcessGone}, {How: judge.EndWindowLeft}, {How: judge.EndNone}, {How: judge.EndNoRecord}, {How: judge.EndUnread}} {
		line := judge.EndLine(e)
		for _, s := range []string{line, "s1 x · activity 3m · " + line} {
			if got := English.Text(s); HasHangul(got) || !strings.Contains(got, "holding conversation") {
				t.Errorf("%+v: 영어 = %q", e, got)
			}
		}
	}
}

// ★ 보드 레인 절의 원격 랜딩 못 봄 줄(judge.LandUnseenLine)은 상태마다 영어로 한글 없이 옮겨진다 - 머리의 {$} 가 까닭 글을 삼킨 뒤 까닭
// 규칙이 그것을 옮긴다(catalog 의 규칙 순서).
func TestLandUnseenLinesTranslateWithoutHangul(t *testing.T) {
	rep := judge.LandPushReport{Tip: "origin/main", SHA: strings.Repeat("a", 40)}
	for _, st := range []string{judge.LandUnseenNoObs, judge.LandUnseenOther, judge.LandUnseenBefore, judge.LandUnseenAbsent, judge.LandUnseenPending} {
		for _, obs := range []string{"", "origin/main"} {
			for _, more := range []int{0, 2} {
				line := judge.LandUnseenLine(judge.LandUnseenView{State: st, Report: rep, Row: 3, Session: "s1", Observed: obs,
					ObservedSHA: strings.Repeat("b", 40), Ago: "3분", More: more})
				if got := English.Text(line); line == "" || HasHangul(got) || !strings.Contains(got, "not yet seen on the remote") ||
					(more > 0) != strings.Contains(got, "2 more for the same reason") {
					t.Errorf("%s · 외 %d: 영어 = %q", st, more, got)
				}
			}
		}
	}
	fold := "…원격에서 아직 못 본 랜딩 5건(다른 까닭)은 접었다 — detail=true 로 전부 본다"
	if got := English.Text(fold); HasHangul(got) || !strings.Contains(got, "5 more landings") {
		t.Errorf("접힘 줄 영어 = %q", got)
	}
}
