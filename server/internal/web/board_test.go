package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"html/template"
	"image/png"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/lang"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/screen"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// getBoard 는 처리기에서 보드 페이지(GET /)를 받는다. 보드 문서는 서비스를 안 부른다 - 원장 없이 선다.
func getBoard(t *testing.T, opts ...Option) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	New(nil, opts...).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d: %s", rec.Code, rec.Body.String())
	}
	return rec
}

// scriptOf 는 보드 문서의 인라인 스크립트 속이다.
func scriptOf(t *testing.T, doc string) string {
	t.Helper()
	body, ok := inlineBlock(doc, "script")
	if !ok {
		t.Fatal("보드 문서에 <script> 덩이가 없다")
	}
	return body
}

// TestBoardPageAtRootAndDashboardRedirects 는 뿌리가 보드이고(캐시 금지 · HTML · 칸반 | 진행 바꾸기), 옛 대시보드 주소가 보드의 진행 화면으로,
// 갈래 관리 화면 주소가 보드의 갈래 화면으로 넘어가며(보던 프로젝트만 싣고 접두 안에 착지), 옛 화면 쓰기 셋(회수 · 폐기 · 줄 회수)의 라우트가 없어졌는지 본다.
func TestBoardPageAtRootAndDashboardRedirects(t *testing.T) {
	rec := getBoard(t)
	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Fatalf("Content-Type = %q", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q - 낡은 판을 보이면 안 된다", cc)
	}
	doc := rec.Body.String()
	for _, col := range []string{board.ColumnWaiting, board.ColumnHuman, board.ColumnRunning, board.ColumnDone} {
		mustContain(t, doc, `data-col="`+col+`"`, "열 키가 board 의 열 상수와 다르다")
	}
	mustContain(t, doc, `data-page="kanban"`, "머리에 칸반 화면 단추가 없다")
	mustContain(t, doc, `data-page="progress"`, "머리에 진행 화면 단추가 없다")
	mustNotContain(t, doc, `href="dashboard"`, "보드가 지운 옛 대시보드로 링크한다")
	mustContain(t, doc, `--s0:#338ced`, "보드가 공용 팔레트를 안 부른다")
	mustContain(t, doc, `--ground:#0E1216`, "보드가 출발표 토큰(boardTokens)을 안 부른다")

	f := newFixture(t)
	for _, c := range []struct{ path, want string }{
		{screen.DashboardPath + "?project=" + testProject + "&notice=drop&q=x", "/dcp-dev-board/?page=progress&project=" + testProject},
		{screen.DashboardPath, "/dcp-dev-board/?page=progress"},
		// 갈래 관리 화면 주소는 보드의 갈래 화면으로 넘어간다(키는 질의로만). %2F 를 품은 키도 경로 접두 안에 착지한다(기준은 이스케이프된 경로).
		{screen.SubprojectsPath(testProject), "/dcp-dev-board/?page=subprojects&project=" + testProject},
		{screen.SubprojectsPath("a/b c"), "/dcp-dev-board/?page=subprojects&project=a%2Fb+c"},
		// 키 안의 `..` 는 점 마디가 아니다 - 질의 · 마디 안의 점으로 뿌리에 접지 않는다(옛 대시보드 넘기기도 같은 함수다).
		{screen.SubprojectsPath("lib..v2"), "/dcp-dev-board/?page=subprojects&project=lib..v2"},
		{screen.DashboardPath + "?project=lib..v2", "/dcp-dev-board/?page=progress&project=lib..v2"},
		// 걷은 로컬 Python 보드의 책갈피(알림 글의 /index.html?project=&item=)는 서버 보드의 그 카드로 넘어간다 - 두 인자만 원값 그대로.
		{screen.BoardBookmarkPath + "?project=" + testProject + "&item=card-1&q=drop", "/dcp-dev-board/?item=card-1&project=" + testProject},
		{screen.BoardBookmarkPath + "?item=a%2Fb+c", "/dcp-dev-board/?item=a%2Fb+c"},
		{screen.BoardBookmarkPath, "/dcp-dev-board/"},
	} {
		got := f.get(c.path)
		if got.Code != http.StatusSeeOther {
			t.Fatalf("GET %s = %d, 바라는 것 303", c.path, got.Code)
		}
		if landed := resolveFrom(t, c.path, got.Header().Get("Location")); landed.String() != "http://fd.example"+c.want {
			t.Errorf("GET %s → %s, 바라는 것 %s", c.path, landed, c.want)
		}
	}
	for _, gone := range []string{"/actions/reclaim", "/actions/drop", "/actions/lane-release"} {
		if got := f.post(gone, nil); got.Code != http.StatusNotFound {
			t.Errorf("POST %s = %d, 바라는 것 404(라우트 없음 - 화면 쓰기는 /ui/*)", gone, got.Code)
		}
	}
}

// TestBoardCSPMatchesServedInlineBlocks 는 CSP 의 해시가 실제로 나간 스크립트 · 스타일 덩이의 것인지 잰다(한국어 · 영어 둘 다 - 영어는
// 스크립트 안 글자도 옮겨지므로 해시가 갈린다). 앞선 게이트가 단 정책에는 덧붙인다.
func TestBoardCSPMatchesServedInlineBlocks(t *testing.T) {
	for _, l := range []lang.Lang{lang.Korean, lang.English} {
		// 평문 표지가 든 문서(WithPlaintextNotice)도 같은 규칙이다. 지금은 두 벌의 덩이가 같다(표지는 덩이 밖, 색 규칙은 늘 있다) - 표지나
		// 색을 인라인 덩이 안에 조건으로 넣는 날을 위해 두 벌을 잰다.
		for _, plain := range []bool{false, true} {
			opts := []Option{WithLang(l)}
			if plain {
				opts = append(opts, WithPlaintextNotice(auth.PlaintextOnScreens(plainPolicy)))
			}
			rec := getBoard(t, opts...)
			doc, csp := rec.Body.String(), rec.Header().Get("Content-Security-Policy")
			if plain != strings.Contains(doc, `id="plaintext"`) {
				t.Fatalf("lang=%v plain=%v: 재려던 문서가 아니다(평문 표지 %v)", l, plain, !plain)
			}
			script, _ := inlineBlock(doc, "script")
			style, _ := inlineBlock(doc, "style")
			for _, want := range []string{"script-src " + cspSource(script) + ";", "style-src " + cspSource(style) + ";",
				"default-src 'none'", "connect-src 'self'", "; img-src 'self'; media-src 'self'; font-src 'self';", "frame-ancestors 'none'", "base-uri 'none'", "form-action 'self'",
				"; frame-src http: https:;"} {
				if !strings.Contains(csp, want) {
					t.Errorf("lang=%v plain=%v: CSP %q 에 %q 가 없다", l, plain, csp, want)
				}
			}
			if strings.Contains(csp, "unsafe-inline") || strings.Contains(csp, "unsafe-eval") {
				t.Errorf("lang=%v plain=%v: CSP 가 인라인 · eval 을 통으로 연다: %s", l, plain, csp)
			}
		}
	}
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Security-Policy", "sandbox")
	New(nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.HasPrefix(csp, "sandbox; default-src 'none'") {
		t.Fatalf("앞선 정책에 덧붙이지 않았다: %q", csp)
	}
}

// TestBoardScriptBuildsNoMarkupFromStrings 는 보드 스크립트가 문자열을 HTML 로 읽히는 길을 하나도 안 쓰는지, 외부 원천 · 그림 대용
// 그리기가 없는지 본다(카드 본문 · 판단은 남이 쓴 글이다 - 저장 XSS 의 자리).
func TestBoardScriptBuildsNoMarkupFromStrings(t *testing.T) {
	doc := getBoard(t).Body.String()
	script := scriptOf(t, doc)
	for _, bad := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(", "new Function",
		"setAttribute(\"style\"", ".style.", "DOMParser", "srcdoc"} {
		mustNotContain(t, script, bad, "문자열이 HTML · 코드로 읽히는 길이다")
	}
	// <link> 는 실린 글꼴의 preload 하나씩만 허락한다(같은 출처 ui/font - TestBoardFontsAreServed). 그것을 걷은 문서에 <link> 가 없다.
	selfContained := doc
	for n := range boardFonts.byName {
		selfContained = strings.Replace(selfContained, fontPreload(n), "", 1)
	}
	for _, bad := range []string{" style=\"", "<svg", "<img", "<link", "<iframe", " src=\"", "cdn"} {
		mustNotContain(t, selfContained, bad, "보드 문서는 자족적이고 그림을 코드로 대신 그리지 않는다")
	}
	// 미리보기 틀을 짓는 자리는 frameEl 하나이고 거기서 sandbox · 리퍼러 막기를 단다 - sandbox 없는 틀을 짓는 길이 스크립트에 없다.
	if n := strings.Count(script, `"iframe"`); n != 1 {
		t.Fatalf("보드 스크립트에 \"iframe\" 이 %d 번 나온다 - 틀은 frameEl 한 자리만 짓는다", n)
	}
	_, frame, _ := strings.Cut(script, "function frameEl(")
	frame, _, _ = strings.Cut(frame, "\n  }\n")
	for _, want := range []string{`document.createElement("iframe")`, `setAttribute("sandbox", "allow-scripts allow-same-origin allow-forms allow-pointer-lock")`,
		`setAttribute("referrerpolicy", "no-referrer")`} {
		if !strings.Contains(frame, want) {
			t.Errorf("frameEl 에 %s 가 없다", want)
		}
	}
	// 보드는 열릴 때 탑재 이름을 이 출처의 localStorage 에 적는다 - 탑재 밖 안내 화면(landing.gohtml)이 그 값으로 넘어간다. 이름은 문서 경로에서
	// 꼴로 고른 것(mountOfPath)뿐이고, 적는 자리는 init 하나다.
	_, boot, _ := strings.Cut(script, "function init() {")
	boot, _, _ = strings.Cut(boot, "\n  }\n")
	if !strings.Contains(boot, `var mount = P.mountOfPath(location.pathname); if (mount) localStorage.setItem("fd.mount", mount);`) ||
		strings.Count(script, `localStorage.setItem("fd.mount"`) != 1 {
		t.Error("보드 init 이 탑재 이름을 localStorage(fd.mount)에 한 자리에서 적지 않는다")
	}
	// allow-popups 는 부분 문자열로 allow-popups-to-escape-sandbox 도 덮는다 - 틀 안 화면이 새 창(보드처럼 보이는 로그인 창)을 띄우지 못한다.
	for _, bad := range []string{"allow-top-navigation", "allow-popups", "allow-modals"} {
		mustNotContain(t, script, bad, "미리보기 틀이 보드를 밀어내거나 sandbox 를 벗거나 새 창을 띄우는 길이다")
	}
	// 틀은 사람이 누른 뒤에만 싣는다: frameEl 을 부르는 자리는 [여기서 열기] click 처리기 하나다(정의 + 그 부름 = 둘). 처리기 밖에서 부르면
	// 카드를 여는 것만으로 카드 작성자가 고른 주소로 열람자 브라우저가 요청을 보낸다.
	if n := strings.Count(script, "frameEl("); n != 2 {
		t.Errorf("보드 스크립트에 frameEl( 이 %d 번 나온다 - 정의와 [여기서 열기] 처리기 안의 부름 하나뿐이어야 한다", n)
	}
	if !regexp.MustCompile(`btn\("", "여기서 열기", function \(\) \{[^\n]*frameEl\(plan\.url\)`).MatchString(script) {
		t.Error("frameEl 부름이 [여기서 열기] click 처리기 안에 없다")
	}
	for _, r := range doc {
		if (r >= 0x1F300 && r <= 0x1FAFF) || (r >= 0x2600 && r <= 0x27BF) {
			t.Fatalf("보드 문서에 그림 글자 %q 가 있다 - 표시는 글 칩으로 한다", r)
		}
	}
}

// TestBoardPathsAreRelative 는 보드가 부르는 경로가 전부 상대 경로인지 본다 - 절대 경로는 리버스 프록시의 경로 접두 뒤에서 원점으로 샌다.
func TestBoardPathsAreRelative(t *testing.T) {
	doc := getBoard(t).Body.String()
	for _, rel := range []string{`"ui/projects.json"`, `"ui/board.json?project="`, `"ui/item.json?project="`, `"events?project="`,
		`"ui/act"`, `"ui/assign"`, `"ui/add"`, `"ui/project-view"`, `"ui/progress.json?project="`, `"ui/judgments.json?project="`,
		`"ui/reclaim"`, `"ui/lane-release"`, `"ui/drop"`, `"ui/decisions.json?project="`, `"ui/parent"`, `"ui/subprojects.json?project="`,
		`"ui/subprojects"`, `"ui/timeline.json?"`, `"ui/stats.json?"`, `url("ui/img/`, `href="device"`, `href="admin"`,
		`action="logout"`} {
		mustContain(t, doc, rel, "보드가 부르는 상대 경로가 없다")
	}
	abs := regexp.MustCompile(`["'](/(?:ui|events|dashboard|device|admin|logout|api)\b[^"']*)["']`)
	if m := abs.FindAllString(doc, -1); len(m) > 0 {
		t.Fatalf("절대 경로가 있다: %v", m)
	}
}

// boardRow 는 Python 보드 기능 점검표의 한 행이다: 행 이름 → 보드 문서의 표지 · 스크립트가 읽는 데이터 칸. 표지는 문서에, 칸은
// 스크립트(".칸")와 서버 응답 JSON 둘 다에 있어야 한다 - 화면과 데이터가 한 이름으로 맞물린다.
type boardRow struct {
	row    string
	marks  []string
	fields []string
}

// boardChecklist 는 점검표의 1차(읽기) 몫이다.
var boardChecklist = []boardRow{
	{"열 넷 · 열 수 · 사람 차례 안 묶음(할 일 · 접힌 받아 감)", []string{`data-col="waiting"`, `data-col="owner"`, `data-col="running"`, `data-col="done"`,
		`el("div", "group-title", "할 일")`, `"Claude 가 받아 감 "`}, []string{"cards", "counts", "column", "owner_state"}},
	{"카드: 상태 칸 · 때 · 제목 · 다음 행동 · 작업 줄 · 다시 볼 날 칩 · 버림", []string{"P.cardView(", "P.workLine(", `chip("버림"`, "labelChip(l)"},
		[]string{"title", "summary", "id", "labels", "status_labels", "created_at", "closed_at", "back_at", "turn_at", "state"}},
	{"규약 줄 사람: · 선택:(다음 행동)", []string{"ownerFirst(c.owner)", `nOf("N개 보기 중 하나", c.choices.length)`, "nextAction(c)"}, []string{"owner", "choices"}},
	{"결정 카드: 추천(다음 행동)", []string{`"추천 "`}, []string{"decision", "recommended"}},
	{"결정 묶음 보기", []string{`"의견 갈림"`, `"고름: "`, `"배경"`},
		[]string{"question", "background", "options", "recommendation", "judges", "split", "chosen", "who", "pick", "choice"}},
	{"끝남 30장씩 더 보기 · 끝남 전체 수", []string{`id="more-done"`, `"&done="`}, []string{"counts"}},
	{"검색 · 꼬리표 · 담당자 · 주소 거르기(서버가 거른다) · 칩 · 거절 탈출", []string{`id="q"`, `id="label"`, `id="assignee"`, "P.boardSent(S)",
		"P.boardFresh(sent, S)", "renderLabels(v.labels)", "assigneeOptions", "P.readAddress(", "P.extraChips(", "P.filterRefused(r)",
		"refused: true }", `id="filterbar"`, "renderFilterBar", "R.requery()", "filter_keys", "P.unfiltered(S.board)", "var qLater = later(function () { refilter(); }, SEARCH_WAIT);", "var SEARCH_WAIT = 300;"},
		[]string{"commits", "sha", "filter", "labels", "done_read"}},
	{"프로젝트 고르기 · 핀 먼저 · 보관 접음", []string{`id="project"`, `"보관"`, `" (핀)"`}, nil},
	{"폰 너비 · 판(정적 기본은 어두운 판, 스크립트가 고른 판 · 시스템 설정으로 갈아 단다 · 밝기 단추는 폰에서 누름 높이 44px)", []string{"@media (max-width: 900px)",
		`<html lang="ko" data-board data-theme="dark">`, `document.documentElement.setAttribute("data-theme", P.themeOf(`,
		"details.fold > summary, .mpanel .themes button { min-height: 44px; }"}, nil},
	{"상세: 본문 마크다운 · 닫은 까닭 · 경로 · 판단 전문 · 개정 이력", []string{"mdTree", `"본문"`, `"닫은 까닭"`, `"경로"`, `"판단 ("`, `"개정 이력 ("`},
		[]string{"item", "Body", "CloseReason", "Paths", "judgments", "revisions", "Title", "Kind", "At", "Rev", "Reason", "Changed", "via", "act"}},
	{"사람 축 · 내 차례", []string{`"미확인"`, `id="mine"`, `"view", "all"`, "계정 없는 로그인이라 담당자로 거르지 않는다"},
		[]string{"people", "author", "assignee", "worker", "account", "machine", "branch", "signal_at", "dispatched", "unfilled", "my_turn", "viewer"}},
	{"갱신: 화면 SSE + 폴링 물러남", []string{"makeRefresher", "EventSource", "visibilitychange"}, []string{"at", "failures", "axis"}},
}

// boardChecklistSecond 는 점검표의 2차(화면 쓰기) 몫이다. 칸은 화면이 쓰기 기대값으로 돌려보내거나 쓰기 응답에서 읽는 이름이다 - 칸반 ·
// 상세의 표지(mark · view)와 쓰기 결과(사람 동작 · 담당자 · 프로젝트 보기)의 JSON 에 있어야 한다. 오류 본문(error · current)과 머리의
// 계정 목록(accounts)은 api 패키지의 꼴이라 그쪽 실제 라우터 시험이 잰다.
var boardChecklistSecond = []boardRow{
	{"고르기(확정 줄)", []string{`slot("choose"`, `"이것으로 고르기"`, `"」 로 확정한다"`, `act(v, "choose"`, `"ui/act"`, "expected_turn", "expected_human_state"},
		[]string{"view", "rev", "turn", "human_state", "acted", "chosen"}},
	{"고르기(결정 묶음 없이 선택: 줄만 있는 카드 · 묶음은 선택: 짝 있는 보기만)", []string{"choicesOf", `section("선택"`, "choicesEl", `picks.indexOf(o.choice)`},
		[]string{"decision", "choices", "options", "choice"}},
	{"했어", []string{`slot("act")`, `"했어"`, `act(v, "done"`, "canAct"}, []string{"human_state", "acted"}},
	{"상태 옮기기(끌어 놓기 · 메뉴, 끝남 없음)", []string{`slot("move")`, `"dragstart"`, `"drop"`, "moveCard", `act(v, "move"`, "moveTargets", "dragOf", "canDrop",
		"expected_rev", "expected_column"}, []string{"mark", "rev", "column", "project"}},
	{"댓글(⌘/Ctrl+Enter)", []string{`slot("comment")`, `act(box.v, "note"`, "isSubmitKey", "⌘/Ctrl+Enter 로도 보낸다"}, nil},
	{"새 카드", []string{`data-write="add"`, `id="add-panel"`, `"ui/add"`, `"새 카드"`}, []string{"item", "ID"}},
	{"담당자 고르기", []string{`slot("assignee")`, `"ui/assign"`, `"담당자 바꾸기"`}, []string{"login", "before", "after"}},
	{"프로젝트 핀 · 보관 바꾸기", []string{`data-write="project-view"`, `"ui/project-view"`, `"핀 풀기"`, `"보관 풀기"`},
		[]string{"pinned", "archived"}},
	{"결과 모름 · 지금 표지 거절", []string{"makeKeyBook", "Idempotency-Key", "adoptCurrent", "nextView", "결과를 모른다"}, nil},
}

// boardChecklistThird 는 점검표의 3차(결정 화면 · 미리보기 · 링크 · 커밋 링크 · 폰 너비) 몫이다.
var boardChecklistThird = []boardRow{
	{"결정 화면: 목록 · 검색 · 카드 · 쓴 사람 · 기간 · 쪽", []string{`data-page="decisions"`, `id="dq"`, `id="dcard"`, `id="dauthor"`, `id="dfrom"`,
		`id="dto"`, `id="dprev"`, `id="dnext"`, `"ui/decisions.json?project="`, "decisionURL", "decisionPageText", "authorChoices", `"계정 없음"`},
		[]string{"results", "total", "offset", "authors", "count", "person", "superseded_by", "clipped", "via", "author"}},
	{"결정 쪽: 쪽 크기 · 상한은 응답으로, 상한이면 좁히라는 안내", []string{`id="dcap"`, "decisionPager", "DECISION_CAPPED", "renderPager", "decStep"},
		[]string{"limit", "offset_max"}},
	{"결정 줄: 걸린 카드 · 본문 펼침", []string{"judgmentRowEl(d.project, r, {})", "openBodies", `el("summary", "", "자세히")`, "P.linkedCards(r)"},
		[]string{"cards", "here", "title", "project", "Body", "ID"}},
	{"카드 → 결정", []string{`"이 카드의 결정 보기 ("`, "showCardDecisions", "decisionCount"}, []string{"judgments", "Kind", "Project"}},
	{"미리보기 틀 · 새 탭 · 못 여는 까닭", []string{"frameEl", "previewPlan", `id="detail-preview"`, `"새 탭에서 열기"`, `"여기서 열기"`,
		"Cross-Origin-Resource-Policy: cross-origin", "PREVIEW_WHY", "previewHint", "self.crossOriginIsolated", "previewMissingText"},
		[]string{"previews", "preview_missing"}},
	{"미리보기 바깥 내용 표지 · 같은 호스트 경고", []string{"previewNotes", `"바깥 내용 · "`, "보드와 같은 호스트다", "보드 화면이 아니다",
		"chip(notes.label", "notes.banner), frameEl(plan.url)", "notes.sameHost ? el(", "x.warn ?"}, nil},
	{"링크: · 커밋 링크(바로 가기 - 칸반 카드 · 상세)", []string{"quickLinks", `"바로 가기"`, `"cardbox"`, `"qa"`},
		[]string{"links", "name", "url", "commits", "sha"}},
	{"폰 너비(결정 거르기)", []string{"#dfilter-panel input, #dfilter-panel select { min-height: 44px; }", "#table-menu .mpanel, #dfilter-panel { left: 0; right: 0; min-width: 0; }"}, nil},
}

// boardChecklistFourth 는 점검표의 4차(갈래 · 서브태스크 구조) 몫이다. 갈래 · 낡음 · 사다리 · 닫을 차례는 서버가 판정해 싣는다 - 화면은 고르고
// 묶고 그린다(글도 서버 것: 갈래 text · 건강 line · notes).
var boardChecklistFourth = []boardRow{
	{"갈래 거르기 · 열 안 묶기(갈래 · 부모)", []string{`id="branch"`, `id="group"`, `value="branch"`, `value="parent"`, "branchOptions", "branchFilterOff",
		"groupInColumn", `HEAD_KEYS = ["q", "label", "branch", "assignee"]`, "P.addressPairs(S)", `"kidcards"`},
		[]string{"branches", "kind", "name", "text", "open", "project_share_open", "subproject", "family", "parent", "project", "item"}},
	{"카드 머리 칩(갈래 · 걸침 · 고정 · 잃은 고정)", []string{"branchChips", "structChips", ".chip.pin", ".chip.span", "SPAN_WHY"},
		[]string{"subproject", "branch", "pinned", "why", "text", "pin_lost_text"}},
	{"가족 칩 · 자식 목록 · 닫을 차례", []string{"familyChips", "childText", `"닫을 차례"`, `section("가족"`, "familyEl", "boardCard"},
		[]string{"family", "parent", "parent_missing", "parent_out_of_scope", "children", "close_turn", "open", "total", "out_of_scope", "truncated",
			"title", "state", "worker", "account"}},
	{"갈래마다 조정 세션 · 카드가 갈 사다리 칸(받는 계정마다)", []string{`id="branchbar"`, "ladderText", "coordLines", "coordSummary", "coordBox",
		"launchText", `section("알림이 갈 칸"`, "barOpen", "coordSessions(l, project, now)", `el("div", "kids", sessLine(f, now)`,
		`"받는 곳은 받는 계정마다 그 계정 기기에서`, `if (S.page !== "kanban") hideBranches();`},
		[]string{"coordinator", "coordinators", "project_coordinator", "route", "rule", "accounts", "account_id", "rung", "sessions", "launch_rel",
			"subproject", "degraded", "in_span"}},
	{"낡음 건강 줄 · 가려진 정의 · 잃은 고정 수", []string{"renderBranches", "h.line", "on || off || notes.length || h || healthGone"}, []string{"subproject_health", "line", "warn", "unknown", "notes"}},
	{"부모로 묶기 · 떼기(본 부모 · 본 개정, 409 면 다시 읽기)", []string{`slot("parent")`, `"이 카드를 아래로 묶기"`, `"부모에서 떼기"`, `"ui/parent"`,
		"parentBody", "parentChoices", "candSource", "loadCands", `"후보 읽기"`, "expected_parent", "parent_mismatch", "rev_mismatch"},
		[]string{"Parent", "rev", "after", "flattened_from", "unchanged", "item"}},
	{"폰 너비(거르기 메뉴 칸 한 줄씩 · 칩 줄바꿈)", []string{"#filter-menu select { width: 100%; }", ".chip { white-space: normal;"}, nil},
}

// boardChecklistFifth 는 점검표의 5차(갈래 관리 화면) 몫이다. 열린 수 · 낡음 · 조정 세션 · 이력은 서버가 판정해 싣고 화면은 이름으로 맞대
// 그린다. 쓰기는 본 개정(rev)을 expected_rev 로 싣는다. 관리자 화면의 잇기는 그 화면 시험(TestAdminProjectsLinkToSubprojects)이 잰다.
var boardChecklistFifth = []boardRow{
	{"갈래 목록: 범위 · 열린 수 · 고정 · 가려짐 · 조정 세션", []string{`data-page="subprojects"`, `id="subs"`, `"ui/subprojects.json?project="`, "subRows",
		"memberRows", "subRowEl", `panelEl("서브 프로젝트", rows.length`, `"멤버 · 프로젝트 몫"`, "coordBox(P.coordAt(v.branches, r.branch.coordinator), 2, r.name"},
		[]string{"project", "rev", "subprojects", "members", "root", "shadowed", "branches", "open", "pinned", "coordinator", "project_share_open",
			"project_coordinator", "paths", "path", "id", "name"}},
	{"낡음: 서버 글 · 제안 채우기(보내기는 사람)", []string{"looseDrift", "driftEl", "subFill", `fillBtn(it.fix, "제안")`, `fillBtn(it.alt, "다른 제안")`},
		[]string{"health", "items", "texts", "level", "fix", "alt", "template", "after_landing", "line", "warn", "unknown", "notes", "subproject"}},
	{"더하기 · 고치기 · 지우기 · 확인(본 개정 409)", []string{`"서브 프로젝트 더하기"`, `"범위 고치기"`, `wbtn("지우기"`, `"확인(ack)"`, `"ui/subprojects"`,
		"subBody", "subTarget", "subFormStale", "expected_rev", "scopeLines", "subDoneText"},
		[]string{"rev", "change", "unchanged", "pinned", "base", "top", "before", "after"}},
	// 리뷰 고침: 더하기는 그 한 장에 없는 이름만, 초안은 사람이 고친 것만 기준(개정 · 범위)과 함께 남고 그사이 그 범위가 바뀌었으면 지금 범위 /
	// 내 초안을 보인 채 고르기 전에는 기준 개정(409)으로, 결과 확인의 옛 성공은 초안 판이 그대로일 때만 닫는다.
	{"더하기 이름 · 범위 초안 기준 · 초안 판", []string{"P.subAddRefusal(t, name)", "P.subDraftOpen(", "{ t: P.subBound(t, d)", "f.t = P.subBound(f.t, d)", "P.subStale(f.t, f.d, v)",
		"P.subRebase(", `"지금 범위로 다시 채우기"`, "P.subDraftStill(S.subForm.d, ver)", "P.subDraftStill(S.drafts[t.key], ver)", "f.d.ver = ++S.subVer"}, nil},
	{"개정 이력 · 되돌리기", []string{`panelEl("개정 이력", P.subHistoryCount(v)`, "P.subHistoryShown(v)", "historyEl", "historyText", "viaText", "P.revertPlan(v, r)", "P.revertLines(plan)",
		`"이 개정 앞으로 되돌리기"`, "fd project sub ls --history", "P.subDoneText(r.body, t)"},
		[]string{"history", "history_more", "history_open", "op", "author_login", "author", "via", "session_id", "machine", "reason", "at"}},
	{"폰 너비(갈래 단추 줄)", []string{"main.subs .wbar > button { flex: 1 1 auto; }"}, nil},
}

// boardChecklistSixth 는 점검표의 6차(표 보기 · 보기 탭 줄 · 폰 너비) 몫이다. 카드 집합 · 선행 · 마지막 판단은 서버(BoardQuery)가 싣고, 정렬 ·
// 묶기 · 열 고르기는 화면 한 곳(P.tableRows · tableCols)이 한다. 보기 · 탭 쓰기는 본 rev · prefs_rev 를 싣는다(write 한 길).
var boardChecklistSixth = []boardRow{
	{"표: 열 고르기 · 정렬 · 두 단계 묶기(화면 한 곳, 키 표는 서버)", []string{`data-page="table"`, `id="table"`, `id="tablebar"`, `id="tg1"`, `id="tg2"`,
		`id="tsort"`, `id="tdir"`, `id="tcols"`, "P.tableRows(v.cards, S, x)", "P.tableCols(S.cols, S.viewCols, tableBranched())", "P.nextSort(S.sort, k)",
		"P.toggleCol(S.cols, o.value, S.viewCols, tableBranched())", `"aria-sort"`, "view_columns", "view_groups", "query: boardPath(s)", `"ui/query.json?"`},
		[]string{"cards", "column", "updated_at", "labels", "counts", "done_read"}},
	{"표 출발표 꼴: 표 칸 메뉴 하나 · 상태 칸 열 · 없음 빈칸 · 숫자 오른쪽 · 기본 갈래 열은 정의가 있을 때만", []string{`<details id="table-menu" class="menu table-view">`,
		`if (k === "column") return "slot";`, "P.slotCell(c)", "P.cellKind(c, k, x)", "P.noneText(k)", `P.VALS[k].num ? "num" : ""`, "P.tableCtx(S.board).branched",
		".cardtable td { height: var(--row-mini); }", ".cardtable .num { text-align: right;",
		`"sort:" + k`, "boxUiPut(box, ui);"},
		[]string{"cards", "branches"}},
	{"부모 진행 막대 · 선행 칩 · 마지막 판단 한 줄(모름 ≠ 없음)", []string{`el("progress")`, "P.progressOf(c.state, c.family.children)", "P.afterChips(c, x)",
		"P.familyChips(c)", `"마지막 판단"`, `"막히는 것 "`, "P.tableCtx(v)"},
		[]string{"family", "children", "after", "blocks", "items", "total", "hidden", "out_of_scope", "missing", "last_judgment", "line", "kind", "at", "failures"}},
	{"행 → 카드 상세 · 폰 너비 카드 목록", []string{"openItem(c.project, c.id)", `"(max-width: 640px)"`, "narrowEl(rows, cardCtx(v))", "cardEl(r.card, cx)",
		`S.page === "kanban" && !S.mine`}, []string{"project", "id"}},
	{"보기 탭 줄: 첫 탭 내 차례 · 바뀜 · 되돌리기 · 저장(공용 · 나만) · 이름 · 지우기", []string{`id="tabs"`, `id="mine"`, `id="tab-panel"`,
		`"ui/views.json?project="`, `"ui/views"`, "P.currentTab(S, vs)", "P.tabAddress(t, S.project)", "P.viewSpecOf(S, S.filterSingle)", `"바뀜"`,
		`"되돌리기"`, `"이 보기에 저장"`, `"보기 저장"`, `"나만 보기"`, `"이름 바꾸기"`, "expected_rev: t.rev", "expected_rev: p.t.rev", "P.viewsFresh(sent, S)",
		"filter_single", "applyTab(P.FIXED_TABS[0])"},
		[]string{"views", "can_write", "can_delete", "unreadable", "personal", "rev", "spec", "query", "view", "name", "project"}},
	{"탭 관리: 차례 · 숨김 · 두 탭 409", []string{`"탭 관리"`, `"ui/view-prefs"`, "P.prefsDraft(vs)", "P.moveTab(d.order, i, -1)", "P.prefsBody(d)",
		`"탭 자리 저장"`, "다른 곳(다른 탭 · 창)에서 탭 자리가 바뀌었다"}, []string{"prefs_rev", "hidden"}},
	{"편집 기준 · 쓰기 답의 자리 · 저장 관문 · 화면 실패 줄(순수 함수를 화면이 그 자리에서 부른다)", []string{
		"S.tabBase = P.baseAfterList(S.tabBase, S.tab, S.views)", `function () { saveInto(base); }`, "P.updateBody(S, base, S.filterSingle, lists())",
		`"그사이 바뀜(다른 곳에서 고쳤다)"`, `"새 판 열기"`, "viewWritten(P.writeAt(S)", "var spot = P.writeSpot(at, S)", "if (then && spot.tab) then(r.body)", "P.saveRefusal(S, S.filterSingle)",
		"S.boardQ = P.filterKey(S)", `P.screenFailures(v.failures, "kanban")`, `P.screenFailures(v.failures, "table", cols, S.sort)`},
		[]string{"rev", "failures"}},
}

// boardChecklistSeventh 는 점검표의 7차(타임라인) 몫이다. 카드 집합 · 구간 · 점 · 세션 · 사람은 서버(service.Timeline - buildBoardQuery 와 같은
// 거르기)가 싣고, 줄 묶기 · 칸 자리 · 눈금은 화면 한 곳(P.timelineRows · timelineLayout · timeTicks)이 한다. 그림 없이 표 칸(colspan)으로 놓는다.
var boardChecklistSeventh = []boardRow{
	{"타임라인: 머리 단추 · 기간 칸(줄 · 기간 · 확대 · 축소 · 이전 · 다음 · 지금) · 기간까지 실은 질의", []string{`data-page="timeline"`, `id="timeline"`,
		`id="timebar"`, `id="trows"`, `id="tspan"`, `id="tzin"`, `id="tzout"`, `id="tprev"`, `id="tnext"`, `id="tnow"`, `"ui/timeline.json?"`,
		"setPeriod(P.zoomSpan(pd().span, -1), pd().end)", "setPeriod(pd().span, P.shiftEnd(pd().end, pd().span, -1, tlNow()))", "P.periodRefused(r)",
		"P.spanOptions(pd.span)", "S.tperiod = P.periodPairs(span, end)", "setPeriod(P.TL_SPAN, \"\")", "P.periodOf(S.tperiod)",
		"quiet: function () { return P.pastWindow(S); }"},
		[]string{"start", "end", "live", "at", "labels", "viewer"}},
	{"표 · 타임라인 머리 하나(갈래 고르기 · 거르기 줄 · 꼬리표 · 실패 줄 · 갈래 꺼짐 줄) · 열린 막대 글 · 안 보임 ≠ 없음", []string{
		"function paintCardsHead(v, box, failures)", `if (off) add(box, el("div", "bad-text", off));`,
		`paintCardsHead(v, box, P.screenFailures(v.failures, "table", cols, S.sort))`,
		`paintCardsHead(v, box, P.screenFailures(v.failures, "timeline"))`, "P.openBarText(live)", "tlBarEl(c.x, project, v.live)",
		"emptyLine(P.timelineEmptyText(v))"},
		[]string{"point_cards", "branches"}},
	{"줄 = 카드 · 세션 · 사람(다시 읽지 않는다) · 막대 · 점 · 안 그린 것 줄", []string{"P.timelineRows(v, S.trows)",
		"P.timelineLayout(g.rows, v.start, v.end, slots)", "P.timeTicks(v.start, v.end, slots", "P.timelineNotes(v, g.idle)", "td.colSpan = c.w",
		"name.rowSpan = r.lanes.length", `"화면(세션 없음)"`, `"계정 미확인"`, `"계정 없음"`},
		[]string{"cards", "spans", "points", "sessions", "people", "omitted", "outside_read", "landings_unmatched", "item", "session", "end_kind",
			"items", "judgment_kind", "act", "line", "author", "found", "label", "machine", "account", "title", "failures"}},
	{"점 → 카드 상세의 판단 전문(강조 · 내려가기) · 「+n」 목록 · 저장된 타임라인 보기", []string{"openPoint(project, p, row.item)",
		`openItem(project, id, p.kind === "landing" ? "" : p.key)`, `je.setAttribute("data-jid", j.ID)`, "focusJudgment()", `panelEl("이 자리의 점", pick.points.length`,
		"S.tlPick = P.repickPoints(S.tlPick, r.body, sent.query)", "S.boardFrom = sent.query", "from: S.boardFrom",
		"S.tlPick.from === S.boardFrom", "S.recover = null; S.tlPick = null;",
		`P.screenFailures(v.failures, "timeline")`, `t.kind === "kanban" || t.kind === "timeline" ? t.kind : "table"`},
		[]string{"key", "kind", "points"}},
}

func TestBoardChecklistSeventhPass(t *testing.T) { checkBoardRows(t, boardChecklistSeventh) }

// boardChecklistEighth 는 점검표의 8차(대시보드) 몫이다. 카드 집합 · 타일 수 · 타일의 표 질의 · 차트의 수는 서버(service.Dashboard -
// buildBoardQuery 와 같은 거르기, V1 은 service.HumanTurnWaits)가 싣고, 축 · 띠 · 막대 · 선의 자리는 화면 한 곳(P.dayBands · yOf · barPath ·
// stackSegs · linePath)이 한다. 그림은 ui/img 의 파일뿐이다(serveImage - 이름 목록은 TestBoardImagesAreTheScriptList).
var boardChecklistEighth = []boardRow{
	{"대시보드: 머리 단추 · 날 수 칸 · 날 수 · 시간대까지 실은 질의 · 기간 거절 · 보기로 저장 안 함", []string{`data-page="dashboard"`, `id="dashboard"`,
		`id="dashbar"`, `id="ddays"`, `"ui/stats.json?"`, "P.dashDayOptions(d)", "S.dperiod = P.dashPeriodPairs(days)",
		"dperiod: A0.dperiod, tz: browserZone()", `(S.page === "timeline" || S.page === "dashboard") && P.periodRefused(r)`, "dashResetBtn()",
		`if (S.page === "dashboard") return;`, `if (S.page === "dashboard" && S.board && S.boardFrom !== sent.query) dimDashboard();`, `box.classList.add("stale");`},
		[]string{"period", "days", "tz", "start", "day_starts", "viewer", "labels", "branches", "failures"}},
	{"타일 넷(그림 · 수 · 이름) → 그 거르기의 표 · 모름 ≠ 0 · 빈 상태 그림 · 막힌 카드 목록", []string{"P.tileAddress(t)", "openAddress(addr)",
		"if (P.tileLive(drawn, S)) openAddress(addr)", "P.tileCount(t)", `imgEl("tile-" + t.key)`, `imgEl("empty")`, "P.statsEmpty(v)", "P.emptyClears(v)",
		`el("span", "dimg dimg-" + name)`, "openerEl({ project: project, id: c.id }, c.title)", "paintCardsHead(v, box, v.failures)"},
		[]string{"tiles", "key", "count", "query", "cards", "blocked", "more", "title", "line", "at"}},
	{"차트 넷: 사람 차례 응답(p50 · p90 선) · 날마다 랜딩(막대) · 날마다 판단(종류별 쌓기) · 낡은 기기 · 서브 프로젝트(가로 막대) · 툴팁 · 표로 보기 · 모름",
		[]string{"P.turnSeries(v.turns)", "P.linePath(pts)", "P.barPath(b.cx - b.bw / 2, y, b.bw, f.h - f.b - y, P.CHART.round)",
			"P.stackSegs(c, max, f)", "P.staleGroups(v)", "P.hbarPath(f.l, y, w, bh, P.CHART.round)", `P.chartTip("turns", v, i)`,
			`P.chartTable("judgments", v)`, `"표로 보기"`, `unknownChart("turns", title, v)`, "createElementNS(SVGNS, tag)", ".c0 { --c: var(--s0); }",
			"--s0:#257de0", "--s0:#338ced"},
		[]string{"turns", "entries", "answered", "unanswered", "p50", "p90", "n", "landings", "unmatched", "judgments", "series", "machines",
			"threshold_s", "stale", "fresh", "unknown", "cards_unknown", "list", "machine", "state", "subprojects", "defined", "warn", "pending"}},
	{"폰 너비(타일 둘씩 · 차트 한 줄 · 좁은 틀)", []string{".tiles { grid-template-columns: repeat(2, minmax(0, 1fr)); }",
		".charts { grid-template-columns: minmax(0, 1fr); }", `P.CHART[S.narrow ? "narrow" : "wide"]`, `if (S.page === "dashboard") renderDashboard();`}, nil},
}

func TestBoardChecklistEighthPass(t *testing.T) { checkBoardRows(t, boardChecklistEighth) }

// boardChecklistEighthFix 는 8차(대시보드) 리뷰 고침의 몫이다: 흐린 타일 막기 · 같은 질의 갱신의 펼침 · 초점 · 읽은 장 밖 줄 · 넷째 차트 표 · 못 읽은
// 차트의 까닭 · 지금 기다림 · 사건 읽기 간격.
var boardChecklistEighthFix = []boardRow{
	{"흐린 동안 타일을 막고(그린 질의로만 연다) 같은 질의의 갱신은 펼친 표 · 초점을 옮긴다", []string{"function dimDashboard()",
		`box.querySelectorAll("button.tile"), function (b) { b.disabled = true; }`, `P.dashUiCarry(box.getAttribute("data-from"), S.boardFrom, boxUiNow(box))`,
		"boxUiPut(box, carry);", `dk(b, "tile:" + t.key)`, `"table:" + kind`, `"sum:" + kind`}, nil},
	{"읽은 장 밖 줄 · 넷째 차트 표 · 못 읽은 차트의 까닭 · 지금 기다림", []string{"P.outsideLine(v)", `P.chartTable("stale", v)`, "P.chartWhy(kind, v)",
		"P.turnLines(v.turns)"}, []string{"outside_read", "waiting"}},
	{"대시보드 사건 읽기 30 초 간격(폴링 그대로)", []string{`eventGap: function () { return S.page === "dashboard" ? P.DASH_EVENT_GAP : 0; }`,
		"now: function () { return Date.now(); }"}, nil},
}

func TestBoardChecklistEighthFixPass(t *testing.T) { checkBoardRows(t, boardChecklistEighthFix) }

// boardChecklistAttach 는 카드 상세 · 칸반의 첨부 보기 몫이다(스펙 4.7 · 4.6.2). 줄 갈래와 참조 대조는 서버(board.MediaOf · service.MediaFor ·
// kanbanThumbs)가 하고, 화면은 그릴 꼴(P.mediaPlan)만 고른다. 바이트는 그림 · 영상 요소 · fetch · 내려받기 링크로만 부른다.
var boardChecklistAttach = []boardRow{
	{"상세 첨부: 그림 썸네일(lazy) · 누르면 원본 상자(새 탭 · 닫기) · 영상(metadata · Range 는 브라우저) · 판단마다 첨부",
		[]string{"mediaList(v.media)", "mediaList(j.media)", `i.loading = "lazy";`, `lightbox(href, label)`, `"새 탭에서 열기"`, `v.preload = "metadata";`,
			"v.playsInline = true;", `lbox.showModal();`},
		[]string{"media", "state", "sha", "class", "mime", "size", "kind", "name"}},
	{"글 첨부: 열 때 읽기 · 첫 파일만 열림 · 끝 200줄(Range 끝 바이트 - 206 · Content-Range 검증) · 받는 바이트 상한 · 문자 집합 · md 는 보드 마크다운 나무 · 못 읽음", []string{
		`opt.headers = { Range: "bytes=-" + P.ATT_TAIL_BYTES };`, "P.tailLines(t, P.ATT_TAIL_LINES, rg.cut)",
		`P.rangeOf(r.status, r.headers.get("Content-Range"), cap)`, "return P.readCapped(r, cap).then(", "rd.cancel();",
		`new TextDecoder(cs).decode(bytes)`, `P.charsetOf(r.headers.get("Content-Type"))`,
		`if (p.view === "md") { add(box, md(t)); return; }`, `"못 읽음: "`, `d.addEventListener("toggle"`}, nil},
	{"영상 못 읽음: 빈 재생기 대신 글 + 내려받기", []string{`v.addEventListener("error"`, `"영상을 못 연다(참조할 수 없거나 이 브라우저가 못 여는 형식): "`}, nil},
	{"내려받기 · 글 칩(참조할 수 없는 첨부 · 못 올림 · 이관 전 로컬 경로 - 못 올림 · 이관 전은 서버가 지은 소유자 말 한 줄 board.FailedText · LegacyText)",
		[]string{`a.setAttribute("download", "");`, `"참조할 수 없는 첨부"`, `return { view: "note", text: m.text || "", bad: true, whole: true };`,
			`return { view: "note", text: m.text || "", whole: true };`, `p.whole ? p.text : kind + ": " + p.text`}, []string{"text"}},
	{"칸반 카드 썸네일(서버가 참조를 확인한 그림 앞 3장 - 상세와 같은 판정 P.mediaPlan)", []string{
		`(c.thumbs || []).filter(function (m) { return P.mediaPlan(m).view === "image"; })`, ".card .thumbs img"}, []string{"thumbs"}},
}

func TestBoardChecklistAttachPass(t *testing.T) { checkBoardRows(t, boardChecklistAttach) }

// boardChecklistRedesign 은 점검표의 9차(출발표 다시 짓기) 몫이다. 머리 한 줄 · 메뉴 넷(운영 · 계정 · 보기 · 거르기) · 끊김만 보이는 상태 글 ·
// 폰 머리 두 줄.
var boardChecklistRedesign = []boardRow{
	{"머리 한 줄 · 메뉴 넷", []string{`id="ops-menu"`, `id="account-menu"`, `id="filter-menu"`, `id="view-menu"`, `placeholder="카드 찾기"`,
		`<h1 class="vh">`}, nil},
	{"접힌 메뉴의 요약 글(지금 보기 · 켜진 거르기 수 · 운영 화면 이름)", []string{"P.filterCount(S)", `<summary>운영<span id="ops-name"></span></summary>`, `id="view-name"`}, nil},
	{"상태 글은 끊김 · 실패만", []string{"P.statusLine(s)", "#status:empty { display: none; }"}, nil},
	{"상태 띠: 내 차례 · 막힘 · 진행 중 · 대기 · 끝남(도구 줄 - 누르면 그 보기로)", []string{`<nav id="strip" class="strip kanban-view" aria-label="상태 띠">`,
		`data-strip="mine"`, `data-strip="blocked"`, `data-strip="running"`, `data-strip="waiting"`, `data-strip="done"`, "P.stripView(v, S, S.phone)"}, []string{"counts"}},
	{"내 차례 출발표 행 · 상태 칸 · 빈 내 차례", []string{`<ol id="mine-rows" aria-label="내 차례"></ol>`, "P.mineRows(v.cards)", "P.slotOf(c)", "P.rowView(c, now, turnUnk, location.href)",
		`<div id="mine-empty" class="dempty" hidden><span>지금 내 차례가 없다</span></div>`, `imgEl("empty")`, ".slot.stop { color: var(--stop); }"},
		[]string{"turn_at", "at_unknown", "my_turn"}},
	{"상세 서랍: 대화 상자 · 어둡게 깔기 · 머리 · 바닥 띠 고정", []string{`role="dialog" aria-modal="true" aria-labelledby="detail-title"`, `<div id="detail-dim"></div>`,
		`id="detail-foot"`, "--drawer:620px;", `#detail[hidden] + #detail-dim { display: none; }`}, nil},
	{"결정 숫자 키 · 폰 아래 띠", []string{`<div id="pick-bar" role="group" aria-label="고르기" hidden></div>`, "P.detailKey(", "P.barChoice(", "P.pickBarView(",
		"env(safe-area-inset-bottom)", `" · 숫자 키로 고른다"`}, nil},
	{"짝 없는 보기: 고를 수 없음", []string{`"고를 수 없음 - 선택: 줄에 이 이름이 없다"`}, []string{"options", "choice"}},
	{"본문은 규약 줄 · 결정 묶음을 뺀 나머지만(서버 board.BodyRest) · 커밋은 「자세히」 안 짧은 sha 하나", []string{`section("본문", md(v.body_rest))`,
		"P.shortSha(x.sha)"}, []string{"body_rest", "commits"}},
	{"판단 본문도 첨부 줄을 뺀 나머지만(서버 board.MediaRest) - 첨부 줄은 첨부 목록에 한 번", []string{"j.body_rest ? md(j.body_rest) : null"},
		[]string{"body_rest", "media"}},
	{"판 · 차트 머리는 h2 - 마크업(panelEl · chartBox · 문서의 판)과 CSS 가 같은 꼴", []string{".gpanel h2 {", `<section id="glance-run" class="gpanel" hidden><h2>`,
		`<section class="gpanel"><h2>결정 <span id="dsummary"`, ".chart h2 {"}, nil},
}

func TestBoardChecklistRedesignPass(t *testing.T) { checkBoardRows(t, boardChecklistRedesign) }

// boardChecklistGlance 는 한눈의 서버 칸이다: 기다림(할 일은 사람 차례 진입 시각 turn_at, 돌아간 것은 돌아간 때 back_at) · 막힘 · 하는 중 ·
// 방금 반영을 거르기 전 카드에서 서버가 싣는다(service.BoardGlance · KanbanCard 의 turn_at · back_at · blocked · counts.blocked). 화면 표지는
// 상태 띠 · 행의 기다림 · 아래 판 둘이다. back_at 은 화면이 직접 안 읽고(돌아간 것은 행이 아니라 아래 판 answered 의 시각이 말한다) 서버 칸만
// 재므로 checkBoardRows(스크립트가 칸을 읽는가) 대신 이 시험이 문서 표지와 응답 칸을 따로 잰다.
var boardChecklistGlance = []boardRow{
	{"한눈: 기다림 · 막힘 · 하는 중 · 방금 반영", []string{`id="strip"`, "rowEl(c, now, turnUnk)", `P.waitCell({ turn_at: w.getAttribute("data-at"), at_unknown: w.hasAttribute("data-at-unknown") }, now, unk)`,
		"P.glancePanels(v)", `<section id="glance-run" class="gpanel" hidden><h2>Claude 가 하는 중 <span class="n"></span></h2>`,
		`<section id="glance-stop" class="gpanel" hidden><h2>막힘 · 방금 한 것 <span class="n"></span></h2>`}, []string{"turn_at", "back_at", "blocked", "glance", "running", "answered"}},
}

func TestBoardChecklistGlanceKeys(t *testing.T) {
	keys := boardJSONKeys(t)
	doc := getBoard(t).Body.String()
	for _, row := range boardChecklistGlance {
		for _, m := range row.marks {
			if !strings.Contains(doc, m) {
				t.Errorf("[%s] 보드 문서에 표지 %s 가 없다", row.row, m)
			}
		}
		for _, f := range row.fields {
			if !keys[f] {
				t.Errorf("[%s] 서버 응답에 칸 %q 가 없다", row.row, f)
			}
		}
	}
}

// fnBody 는 보드 스크립트의 바깥 함수(두 칸 들여쓴 function name(…) { … }) 몸이다 - 표지를 함수 선언이 아니라 그 함수 안의 호출 자리 글로
// 재려고 쓴다(선언만 남고 호출이 빠진 배선이 초록이지 않게).
func fnBody(t *testing.T, script, name string) string {
	t.Helper()
	i := strings.Index(script, "\n  function "+name+"(")
	if i < 0 {
		t.Fatalf("스크립트에 함수 %s 가 없다", name)
	}
	j := strings.Index(script[i+1:], "\n  }\n")
	if j < 0 {
		t.Fatalf("함수 %s 가 안 닫혔다", name)
	}
	return script[i : i+1+j]
}

// TestBoardMenuWiringCallSites 는 메뉴 배선을 호출 자리로 잰다: init 이 wireMenus 를 부르고, Esc 는 상세 닫기보다 먼저 멈추고 closeMenus 를
// 지나며, closeMenus 가 초점을 품은 메뉴를 접을 때 초점을 요약으로 옮기고, 화면을 바꾸면(paintPage) 메뉴를 접고, 거르기 거절은 처음 한 번만
// 거르기 메뉴를 열며, 보기 요약 · 거르기 수 · 내 차례 전체 수가 제자리에서 그려진다. 운영 요약의 「운영」은 문서 글이라 영어 화면이 옮긴다.
// 폰 머리는 order 없이 빈칸이 둘째 줄을 연다(문서 순서 = Tab 순서 = 보이는 순서).
func TestBoardMenuWiringCallSites(t *testing.T) {
	doc := getBoard(t).Body.String()
	script := scriptOf(t, doc)
	want := map[string][]string{
		"wireMenus":       {"e.stopImmediatePropagation(); closeMenus(null);"},
		"closeMenus":      {"var held = d.contains(document.activeElement);", `if (held) d.querySelector("summary").focus();`},
		"paintPage":       {"\n    closeMenus(null);", `$("ops-name").textContent = `},
		"loadBoard":       {"var firstRefusal = !S.refused;", `if (firstRefusal) $("filter-menu").open = true;`, "S.boardRecv = Date.now();"},
		"renderTabs":      {"\n    paintViewName(cur);\n"},
		"renderFilterBar": {`$("filter-n").textContent = n ? " " + n : "";`},
		"renderBoard": {"\n    if (S.mine) paintMine(v);\n", "\n    paintStrip(v);\n", "\n    stripGo();", "var mark = focusMark();", "\n    focusBack(mark);\n    stripGo();",
			`if (S.mine) $("mine-view").appendChild(sentEl); else $("branchbar").parentNode.insertBefore(sentEl, $("branchbar"));`,
			// 폰 열 탭(.on - P.colOn) · 데스크톱 띠로 고른 열(.picked) · 사람 차례 열의 받아 감 접힘(board-rd-08)
			"on = P.colOn(S)", `sec.classList.toggle("on", col === on);`, `sec.classList.toggle("picked", col === S.stripCol);`,
			"if (g.back.length) add(box, backFold(g.back, cx, names));", "cx = cardCtx(v)"},
		"clearBoard": {"\n    paintStrip(null);\n", `$("mine-view").hidden = true;`},
		// 고르기의 200 은 outcome(엇갈림 · 같음)으로 알린다 - okText 를 그대로 성공으로 알리지 않는다(P.chooseSay).
		"act": {`var told = action === "choose" || action === "correct" ? P.chooseSay(r.body, P.pickedText(extra), okText) : { text: okText, bad: false };`, "say(told.text, told.bad);",
			"P.actBody(v.project, v.card.id, view, action, extra)"},
		"init": {"\n    wireMenus();\n", `stripPick(b.getAttribute("data-strip"));`, "setInterval(tickWaits, 60000);"},
		// 띠 누름 한 규칙(P.stripTarget): 고정 탭을 연 뒤(adoptAddress 가 옛 열을 비운다) 눌린 열 · 갈 자리를 둔다 - 순서는 아래 따로 잰다.
		"stripPick":    {"var a = P.stripPress(key, S, S.phone);", "if (a.tab !== null) applyTab(P.FIXED_TABS[a.tab]);", "S.stripCol = a.stripCol;", "S.stripGo = a.go;"},
		"stripGo":      {"var key = S.stripGo;\n    S.stripGo = \"\";\n    if (!key) return;"},
		"adoptAddress": {"resetStripCols();"},
		"refilter":     {"resetStripCols();"},
		"paintStrip":   {"var view = P.stripView(v, S, S.phone);", `b.querySelector("b").textContent = x.b;`, `b.classList.toggle("zero", x.zero);`, `if (x.pressed !== null) b.setAttribute("aria-pressed", String(x.pressed));`},
		"paintMine":    {"syncRowPick(v, rows);", "rowEl(c, now, turnUnk)", "\n    paintGlance(v);", `failed(v, "turn_at")`, "P.liveNow(v.at, S.boardRecv, Date.now())", `note.hidden = !!(v.viewer && v.viewer.account);`, `$("mine-table").hidden = !rows.length;`},
		"tickWaits":    {"P.liveNow(v.at, S.boardRecv, Date.now())", `fillWait(w, P.waitCell({ turn_at: w.getAttribute("data-at"), at_unknown: w.hasAttribute("data-at-unknown") }, now, unk));`},
		"rowEl": {"P.rowView(c, now, turnUnk, location.href)", "fillWait(wait, r.wait);", "slotEl(r.slot)", "actEls(a, true)", "r.links.map(qaEl).concat([rowPickBtn(project, c), open])", "rowPickEl(project, c.id)",
			`open.setAttribute("aria-label", r.open);`, `row.addEventListener("click", function (e) { if (!e.target.closest("a")) openItem(project, c.id); });`},
		// 행 안 고르기(board-rd-16): 단추 · 칸 누름은 행으로 안 올라가고, 기대값은 칸이 읽은 상세의 표지(P.actBody), 확정 줄은 서랍과 같은 confirmLine.
		"rowPickBtn":  {"if (!P.choicesOf(c).length) return null;", "e.stopPropagation(); rowPickToggle(project, c.id);", `b.setAttribute("aria-expanded", `},
		"rowPickEl":   {"var v = P.rowPickView(rp)", `box.addEventListener("click", function (e) { e.stopPropagation(); });`, "confirmLine(v.confirm, function () { rowChoose(rp, v.confirm); }"},
		"loadRowPick": {`getJSON("ui/item.json?project=" + encodeURIComponent(rp.project) + "&id=" + encodeURIComponent(rp.id))`, "if (S.rpick !== rp || r.status === 401) return;"},
		"syncRowPick": {"if (!c) { S.rpick = null; return; }", "if (P.rowPickStale(rp, c)) loadRowPick();"},
		"rowChoose":   {`write("ui/act", P.actBody(d.project, d.card.id, d.view, "choose", { choice: choice })`, "P.chooseSay(r.body, choice, P.choseText(choice))", "say(told.text, told.bad);", "R.reload();"},
		"paintGlance": {"var p = P.glancePanels(v), project = v.project;", `paintPanel($("glance-run"), p.run, project);`, `paintPanel($("glance-stop"), p.stop, project);`},
		"paintPanel":  {`sec.querySelector("h2 .n").textContent = panel.head;`, "panel.rows.map(function (r) { return miniEl(r, project); })", "sec.hidden = !panel.rows.length;"},
		"miniEl":      {"function () { openItem(project, r.id); }", `b.setAttribute("data-id", r.id);`, "if (project !== S.project) return;", "openAddress(P.blockedAddress(project));", "stripPick(r.go);"},
		"actEls":      {`a.em ? el("em", "", a.em) : null`, "rich ? inlineEls(P.mdInline(a.t)) : [a.t]"},
		// 전체 칸반 카드(board-rd-08): 그림은 P.cardView 하나, 다음 행동은 행과 같은 actEls(카드는 단추라 링크 없이), 끝남은 버림만, 끌기는 데스크톱만.
		"cardEl": {"var v = P.cardView(c, cx.now, cx.unk, cx.viewer, cx.sent);", "slotEl(v.slot), whenEl(v.when)", "actEls(v.act, false)", `chip("버림", "bad")`,
			"structChips(c)", "v.chips.map(function (x) { return chip(x.t, x.cls); })", "!S.phone", "P.quickLinks(c, location.href)"},
		"backFold":   {"fold.open = S.backOpen;", `fold.addEventListener("toggle", function () { S.backOpen = fold.open; });`},
		"drawDetail": {`add(head, el("div", "dslot", slotEl(P.slotOf(c))));`},
	}
	for fn, marks := range want {
		body := fnBody(t, script, fn)
		for _, m := range marks {
			if !strings.Contains(body, m) {
				t.Errorf("함수 %s 안에 호출 자리 %q 가 없다", fn, m)
			}
		}
	}
	if n := strings.Count(script, `$("filter-n")`); n != 1 {
		t.Errorf("거르기 수(#filter-n)를 쓰는 자리 = %d, 바라는 것 하나(renderFilterBar)", n)
	}
	if n := strings.Count(fnBody(t, script, "renderFilterBar"), "filter-menu"); n != 0 {
		t.Errorf("renderFilterBar 가 거르기 메뉴를 연다(%d) - 갱신마다 억지로 열린다, 거절이 처음 올 때(loadBoard)만 연다", n)
	}
	if s := fnBody(t, script, "stripPick"); strings.Index(s, "applyTab(") > strings.Index(s, "S.stripCol = a.stripCol;") {
		t.Error("stripPick 이 눌린 열을 탭 열기보다 먼저 둔다 - 탭을 열며(adoptAddress) 지워진다")
	}
	if n := strings.Count(fnBody(t, script, "rowEl"), "btn("); n != 0 {
		t.Errorf("rowEl 의 단추가 제 동작을 단다(%d) - 여는 길은 행의 누름 하나다(단추 누름이 행으로 올라온다, 두 번 열지 않게)", n)
	}
	if !strings.Contains(doc, `{ box: "board", homes: "[data-id]" }`) {
		t.Error("칸반(#board)의 초점 집(data-id)이 없다 - SSE 다시 그리기가 행 · 아래 판 · 카드의 초점을 잃는다")
	}
	if strings.Contains(fnBody(t, script, "drawDetail"), "P.turnText(") {
		t.Error("서랍 머리가 차례 칩(P.turnText)을 그린다 - 서랍 머리는 상태 칸(P.slotOf) 하나다")
	}
	for _, gone := range []string{"내가 할 일 (담당자가 나)", "나에게 돌아온 것 (내가 만든 카드)", "mine-sum", "paintMineSum"} {
		if strings.Contains(doc, gone) {
			t.Errorf("내 차례 화면의 옛 소제목 · 전체 수 줄 %q 이 남았다 - 상태 띠 · 행 표 · 아래 판이 대신한다", gone)
		}
	}
	if strings.Contains(script, `"운영`) {
		t.Error("스크립트가 「운영」 글을 짓는다 - 스크립트 글은 영어 화면에서 안 옮겨진다, 문서의 요약 글을 두고 #ops-name 만 채운다")
	}
	if en := getBoard(t, WithLang(lang.English)).Body.String(); !strings.Contains(en, `<summary>Ops<span id="ops-name"></span></summary>`) {
		t.Error("영어 화면의 운영 요약이 Ops 가 아니다")
	}
	i := strings.Index(doc, "@media (max-width: 640px) {\n") // 줄로 열린 폰 덩이(토큰 한 줄짜리 덩이 말고)
	if i < 0 {
		t.Fatal("폰 너비 규칙이 없다")
	}
	phone := doc[i : i+strings.Index(doc[i:], "\n}\n")]
	if !strings.Contains(phone, "header.top .grow { flex: 1 1 100%; }") {
		t.Error("폰 머리 두 줄: 빈칸(.grow)이 한 줄 폭으로 둘째 줄을 열지 않는다")
	}
	for _, ln := range strings.Split(phone, "\n") {
		if regexp.MustCompile(`[\s;{]order:`).MatchString(ln) {
			t.Errorf("폰 너비 규칙이 order 로 순서를 바꾼다 - Tab 순서가 보이는 순서와 갈린다: %s", strings.TrimSpace(ln))
		}
	}
	head := doc[strings.Index(doc, `<header class="top">`):strings.Index(doc, "</header>")]
	last := -1
	for _, m := range []string{`id="project"`, `class="pages"`, `class="grow"`, `id="q"`, `data-write="add"`, `id="ops-menu"`, `id="account-menu"`} {
		k := strings.Index(head, m)
		if k <= last {
			t.Errorf("머리 문서 순서: %s 가 앞 것보다 앞이거나 없다(%d <= %d) - 프로젝트 · 탭 셋 / 찾기 · 새 카드 · 운영 · 계정", m, k, last)
		}
		last = k
	}
}

// TestBoardDetailOrder 는 상세 한 장의 순서를 drawDetail 몸의 호출 자리 글로 잰다: 행동 묶음(#detail-act - 결정 · 선택 · 할 일 · 작업 중 한 줄 ·
// slot("act"))이 본문보다 앞이고, 「자세히」 덩이가 댓글 뒤이며, 드문 쓰기 자리 넷(옮기기 · 담당 · 부모 · 폐기)은 「자세히」 뒤 접힌 덩이 하나 안이다.
// 행동 묶음 자리는 문서에서도 미리보기보다 앞이다. 빈 절 · 해명 문장은 다시 들어오지 않는다. 쓰기 자리 찾기 · 메뉴 숨김 · 편 상태 · 「못 읽음」 줄 ·
// 단추 동작은 호출 자리 글로 못박는다.
func TestBoardDetailOrder(t *testing.T) {
	doc := getBoard(t).Body.String()
	script := scriptOf(t, doc)
	body := fnBody(t, script, "drawDetail")
	order := []string{`clear($("detail-act"))`, `add(top, section("결정"`,
		`P.workLine(c.people.worker, now)`, `add(top, el("div", "work" + (wl.stale ? " bad-text" : wl.unk ? " unk" : ""), wl.t))`, `add(top, slot("act"))`,
		`add(body, section("본문"`, `add(body, section("판단 (" + v.judgments.length + ")", cardJudgmentsEl(v, now)))`, `add(body, slot("comment"))`, `add(body, foldEl("dmore", "자세히"`,
		`foldEl("dacts", "옮기기 · 담당 · 부모 · 폐기", key + "|acts", [slot("move"), slot("assignee"), slot("parent"), slot("drop")])`, "fillWrites(v);",
		`acts.hidden = !acts.querySelector("[data-write] > *");`}
	last := -1
	for _, m := range order {
		k := strings.Index(body, m)
		if k <= last {
			t.Errorf("drawDetail 순서: %s 가 앞 것보다 앞이거나 없다(%d <= %d)", m, k, last)
		}
		if k >= 0 {
			last = k
		}
	}
	if i, j := strings.Index(doc, `id="detail-act"`), strings.Index(doc, `id="detail-preview"`); i < 0 || i > j {
		t.Errorf("문서에서 행동 묶음 자리(#detail-act)가 미리보기보다 앞이 아니다(%d, %d)", i, j)
	}
	more := fnBody(t, script, "moreEls")
	for _, m := range []string{`row("id"`, `row("작성자"`, `row("담당자"`, "workerParts(w, u, now)", `section("갈래"`, `section("가족", fam)`,
		`section("알림이 갈 칸"`, `section("종료 선언"`, `section("닫은 까닭"`, `section("경로"`, `section("커밋"`, `section("판단 표면"`, `section("개정 이력 ("`} {
		if !strings.Contains(more, m) {
			t.Errorf("「자세히」(moreEls) 안에 %s 가 없다", m)
		}
	}
	if !strings.Contains(fnBody(t, script, "familyEl"), "return box.firstChild ? box : null;") {
		t.Error("빈 가족에 familyEl 이 null 을 내지 않는다 - 빈 절이 그려진다")
	}
	if a := fnBody(t, script, "actEl"); !strings.Contains(a, `picking ? wbtn("고르지 않고 돌려보내기"`) || !strings.Contains(a, `c.owner && c.owner.length ? "primary" : ""`) {
		t.Error("결정 · 선택 카드의 했어를 낮추고 사람: 카드에서만 강조하는 자리가 없다")
	}
	// 호출 자리 글로 못박는 동작들 - 한 글자라도 바뀌면(자리 되돌리기 · 숨김 고정 · 편 상태 버리기 · 못 읽음 줄 지우기 · 단추 동작 바꾸기) 빨갛다.
	sites := []struct{ fn, want, why string }{
		{"fillWrites", `$("detail").querySelectorAll("[data-write]")`, "쓰기 자리를 상세 전체에서 찾지 않는다 - 행동 묶음(#detail-act)의 고르기 · 했어가 빈다"},
		{"fillWrites", `recoverEl(P.dropTarget(v), "폐기", "이 카드를 버린다" + (v.claim ? " - 살아 있는 선점도 함께 닫는다" : ""))`, "폐기 확정 줄이 선점이 있을 때 함께 닫힌다고 말하지 않는다"},
		{"foldEl", `d.open = !!S.folds[k];`, "접힌 덩이가 다시 그릴 때 편 상태를 되살리지 않는다"},
		{"foldEl", `d.addEventListener("toggle", function () { S.folds[k] = d.open; });`, "접힌 덩이의 편 상태를 적어 두지 않는다"},
		{"moreEls", `} else if (!sp && failed(v, "subproject")) out.push(section("갈래", unread("갈래")));`, "「자세히」가 못 읽은 갈래를 말하지 않는다"},
		{"moreEls", `var decl = P.closeDeclText(c.close_declared, now);`, "「자세히」가 종료 선언 글(못 읽음 포함)을 P.closeDeclText 로 짓지 않는다"},
		{"moreEls", `if (decl) out.push(section("종료 선언", el("div", "warn", decl)));`, "「자세히」가 종료 선언(못 읽음 포함)을 그리지 않는다"},
		{"closeDeclText", `if (!d) return "종료 선언 " + UNKNOWN + "(못 읽음)";`, "못 읽은 종료 선언이 빈 글(없음)로 빠진다"},
		{"familyEl", `if (!f) return unread("가족");`, "못 읽은 가족이 「못 읽음」 줄 없이 빠진다"},
		{"actEl", `wbtn("고르지 않고 돌려보내기", function () { act(v, "done", {}, "고르지 않고 돌려보냈다 - 조정자 차례로 돌아갔다."); }, "link")`, "낮춘 돌려보내기 단추가 했어(done)를 보내지 않는다"},
		{"actEl", `wbtn("했어", function () { act(v, "done", {}, "했어를 남겼다 - 조정자 차례로 돌아갔다."); }`, "했어 단추가 done 을 보내지 않는다"},
		{"actEl", `btn("link", "댓글 쓰기", function () { if (S.commentBox) { S.commentBox.ta.scrollIntoView({ block: "center" }); S.commentBox.ta.focus(); } })`, "댓글 쓰기가 댓글 칸으로 초점을 옮기지 않는다"},
		{"cardJudgmentsEl", `el("span", "", j.author ? P.personLabel(j.author) : unknown())`, "판단 쓴 사람을 모를 때 「미확인」이 아니라 아무것도 안 그린다"},
		{"drawDetail", `if (v.body_rest) add(body, section("본문", md(v.body_rest)));`, "본문 절이 규약 줄 · 결정 묶음을 뺀 나머지(서버 body_rest)가 아니라 원문을 또 그린다"},
		{"drawDetail", `P.quickLinks(c, location.href).filter(function (q) { return q.kind !== "commit"; })`, "상세 머리 바로 가기에 커밋이 남아 「자세히」 커밋과 두 번 나온다"},
		{"moreEls", `var t = P.shortSha(x.sha), a = h ? extA(h, t) : el("span", "", t);`, "「자세히」 커밋이 7자 짧은 sha 가 아니다"},
	}
	for _, x := range sites {
		if !strings.Contains(fnBody(t, script, x.fn), x.want) {
			t.Errorf("%s: %s (%s 가 없다)", x.fn, x.why, x.want)
		}
	}
	// 한 스크립트 안 같은 이름 함수 둘은 뒤의 것이 앞의 것을 말없이 덮는다(상세의 판단 목록이 운영 「판단」 화면의 judgmentsEl 을 덮은 적이 있다).
	seen := map[string]bool{}
	for _, m := range regexp.MustCompile(`\n  function ([A-Za-z0-9_$]+)\(`).FindAllStringSubmatch(script, -1) {
		if seen[m[1]] {
			t.Errorf("스크립트에 함수 %s 가 둘이다 - 뒤의 것이 앞의 것을 덮는다", m[1])
		}
		seen[m[1]] = true
	}
	if len(seen) < 100 {
		t.Errorf("함수 머리를 %d 개만 찾았다 - 찾는 꼴이 어긋났다", len(seen))
	}
	if strings.Count(body, "fillWrites(v);") != 1 || strings.Count(body, "acts.hidden") != 1 {
		t.Error("drawDetail 이 쓰기 자리를 한 번 채운 뒤 그 결과로만 메뉴를 숨겨야 한다")
	}
	for _, gone := range []string{"부모도 자식도 없다", "고친 적이 없다", `"판단이 없다."`, "본문이 없다.", "끝남은 조정자가", "본 부모 · 본 개정을 함께 보낸다",
		"사람이 할 일 (사람:)", "열린 · 선점 카드를 버린다", "없다 - 닫으려다", `id="detail-status"`, "선점이 없어 status:running", "structSections"} {
		if strings.Contains(doc, gone) {
			t.Errorf("상세에서 지운 글 %q 가 남았다", gone)
		}
	}
}

// TestBoardDecisionDrawer 는 결정 서랍(board-rd-05)을 호출 자리 글로 잰다: 서랍은 대화 상자 규칙(열 때 초점 안 · Esc · 바깥 누름은 닫고 연 자리로 ·
// Tab 가둠)이고, 숫자 키 · 폰 띠 · 보기 안 단추 셋 다 같은 확정 줄(startConfirm → confirming · confirmEl)로 오며 개정 대조(rev · turn)를 그대로 싣는다.
// 띠는 고를 수 있는 카드(P.slotsOf 의 choose)에만, 짝 없는 보기는 번호 · 고르기 없이 「고를 수 없음」 한 줄이다. 추천 상자 · 갈림 띠 · 판정자 목록 ·
// 「질문」 굵은 머리는 다시 들어오지 않는다.
func TestBoardDecisionDrawer(t *testing.T) {
	doc := getBoard(t).Body.String()
	script := scriptOf(t, doc)
	sites := []struct{ fn, want, why string }{
		{"init", "\n    wireDetail();\n", "init 이 서랍 배선을 부르지 않는다"},
		{"wireDetail", `$("detail-dim").addEventListener("click", closeItem);`, "어둡게 깐 바깥을 눌러도 안 닫힌다"},
		{"wireDetail", `k = P.detailKey(e, !box.hidden, !!document.querySelector("dialog[open]"), S.detail, S);`,
			"키 대상이 서랍 열림 · 그림 상자 · 그린 상세 · 연 카드(P.detailKey)로 갈리지 않는다 - 그림 상자 위 Esc 가 서랍을 닫거나 옛 카드에 고른다"},
		{"wireDetail", `if (k === "close") { closeItem(); return; }`, "Esc 로 안 닫힌다"},
		{"wireDetail", `if (k === "tab") { trapTab(e, box); return; }`, "Tab 이 서랍 밖으로 나간다"},
		{"wireDetail", "startConfirm(S.detail, k.choice);", "숫자 키가 확정 줄이 아닌 길로 간다"},
		{"act", `if (!P.isOpenCard(v, S)) { say(`, "쓰기 직전에 그린 상세가 지금 연 카드인지 대조하지 않는다 - 다른 카드를 읽는 중 옛 카드에 쓴다"},
		{"openItem", `if (S.item !== id) { S.detail = null; S.confirm = null;`, "다른 카드를 열 때 옛 상세를 쥔 채다 - 읽는 동안 숫자 키 · 다시 그리기가 옛 카드로 간다"},
		{"loadItem", "S.detail = null;", "읽기 실패(404) 뒤 옛 상세가 남아 키를 받는다"},
		{"openItem", "showDetail();", "서랍을 띄울 때 뒤를 inert 로 안 막는다"},
		{"loadItem", "showDetail();", "다시 읽어 띄울 때 뒤를 inert 로 안 막는다"},
		{"showDetail", "backdrop(true);", "서랍이 떠도 뒤(머리 · main)가 inert 가 아니다"},
		{"hideDetail", "backdrop(false);", "서랍을 닫아도 뒤가 inert 로 남는다"},
		{"backdrop", `if (x.id !== "detail" && x.id !== "detail-dim" && !/^(DIALOG|SCRIPT)$/.test(x.tagName)) x.inert = on;`, "inert 가 서랍 · 바깥 어둠 · 그림 상자까지 막거나 뒤를 안 막는다"},
		{"confirmLine", `noRepeat(wbtn("확정"`, "확정 단추가 누른 채 되풀이된 Enter 를 받는다 - 「이것으로 고르기」 Enter 가 확정까지 누른다"},
		{"noRepeat", "if (P.repeatPress(e)) e.preventDefault();", "되풀이 키를 안 막는다"},
		{"focusMark", "/^(BUTTON|SELECT|SUMMARY)$/.test(a.tagName)", "다시 그리기 전 서랍 안 단추 · select · summary 초점을 적지 않는다"},
		{"focusBack", "m.home ? focusFind(m) : null", "다시 그린 뒤 단추 · select · summary 초점을 되찾지 않는다(제목으로 간다)"},
		{"renderDetail", "focusBack(mark);", "다시 그린 뒤 초점을 되돌리지 않는다"},
		{"trapTab", "if (e.shiftKey && (out || a === f[0])) { e.preventDefault(); f[f.length - 1].focus(); }", "Shift+Tab 이 처음에서 마지막으로 안 돈다"},
		{"trapTab", "else if (!e.shiftKey && (out || a === f[f.length - 1])) { e.preventDefault(); f[0].focus(); }", "Tab 이 마지막에서 처음으로 안 돈다"},
		{"openItem", `if ($("detail").hidden) S.opener = document.activeElement;`, "연 자리를 적어 두지 않는다"},
		{"openItem", `$("detail").focus({ preventScroll: true });`, "열 때 초점이 서랍 안으로 안 간다"},
		{"closeItem", "focusOpener(id);", "닫을 때 초점이 연 자리로 안 돌아간다"},
		{"renderDetail", "keepFocusIn();", "다시 그려 떨어진 초점이 서랍 밖에 남는다"},
		{"drawDetail", "bar = pickBar(v, picks)", "띠 보기를 상세에서 고르지 않는다"},
		{"drawDetail", "decisionEl(c.decision, chosen, picks, bar)", "결정 보기에 띠 보기를 안 넘긴다"},
		{"drawDetail", "drawPickBar(v, bar);", "폰 띠를 안 그린다"},
		{"pickBar", "P.slotsOf(v).choose ? P.barChoice(v.card.decision, picks, pickOf(key).bar) : null", "고를 수 없는 카드에도 띠가 뜨거나 추천을 안 미리 고른다"},
		{"pickBar", "if (S.narrow) b.pick = function (choice) {", "띠가 안 보이는 넓은 화면에서도 보기 카드 누름 · 이름 단추가 띠 보기를 바꾼다"},
		{"pickBar", "S.confirm = null;", "띠 보기를 바꿔도 앞 보기의 확정 줄이 남는다"},
		{"drawPickBar", "bv = P.pickBarView(b, !!cf && confirming(v, cf.choice))", "띠 꼴을 P.pickBarView 로 정하지 않는다"},
		{"drawPickBar", "box.hidden = !bv;", "폰 띠가 안 뜬다(clearDetail 이 숨긴 채다)"},
		{"drawPickBar", "if (bv.confirm) { add(box, confirmEl(v, cf.choice)); return; }", "띠가 확정 줄로 안 바뀐다"},
		{"drawPickBar", "startConfirm(v, bv.choice); }, \"primary\")", "띠 단추가 확정 줄을 안 띄운다"},
		{"optEl", `var name = el(on ? "button" : "div", "oname"`, "폰 보기 이름 줄이 단추가 아니다 - 키보드로 띠 보기를 못 바꾼다"},
		{"optEl", `name.setAttribute("aria-pressed", String(mine));`, "이름 단추가 띠 보기인지 말하지 않는다"},
		{"optEl", "if (!hit || hit === name) bar.pick(o.choice);", "이름 단추 · 카드 빈 자리 누름이 띠 보기를 안 바꾸거나 다른 단추 누름도 바꾼다"},
		{"chooseEl", "if (confirming(v, choice)) return confirmEl(v, choice);", "보기 안 고르기가 띠 · 숫자 키와 다른 확정 줄이다"},
		{"confirmShown", "cf.rev === v.view.rev && cf.turn === v.view.turn", "확정 줄이 그때 본 개정 · 차례를 대조하지 않는다"},
		{"confirming", "P.confirmShown(S.confirm, v)", "확정 줄 판정이 Esc 의 판정(P.confirmShown)과 갈린다"},
		{"confirmEl", `act(v, "choose", { choice: choice }`, "확정이 고르기를 보내지 않는다"},
		{"optEl", `n ? null : el("div", "hint", "고를 수 없음`, "짝 없는 보기가 왜 단추가 없는지 말하지 않는다"},
		{"optEl", `if (n) add(opt, slot("choose", { "data-choice": o.choice }));`, "짝 없는 보기에 고르기가 붙거나 짝 있는 보기에 안 붙는다"},
		{"decisionEl", `o.recommended && P.recWhy(d.recommendation, o.name) ? el("div", "why", md(P.recWhy(d.recommendation, o.name))) : null`, "추천 까닭이 추천 보기 안에 없다(첫 줄 「→ 이름」은 뺀다)"},
		{"decisionEl", `section("판정자" + (split ? " · " + split : ""), dl)`, "판정자 절 머리가 갈림을 말하지 않는다"},
	}
	for _, x := range sites {
		if !strings.Contains(fnBody(t, script, x.fn), x.want) {
			t.Errorf("%s: %s (%s 가 없다)", x.fn, x.why, x.want)
		}
	}
	if _, nar, _ := strings.Cut(script, "var onNarrow = function"); !strings.Contains(strings.SplitN(nar, "\n    };", 2)[0], "if (S.detail) renderDetail(S.detail);") ||
		!strings.Contains(script, "onMedia(narrow, onNarrow);") {
		t.Error("폰 너비가 바뀌어도 상세를 다시 그리지 않는다 - 띠 · 이름 단추가 옛 너비를 따른다")
	}
	if !strings.Contains(doc, `<div id="detail" hidden role="dialog"`) || strings.Contains(doc, "<aside") {
		t.Error("서랍은 role=dialog 를 단 div 다(aside 랜드마크에 dialog 역할을 덮지 않는다)")
	}
	for _, gone := range []string{`"band rec"`, `"band split"`, "판정자 의견이 갈렸다", `el("strong", "", "질문")`, ".band.rec", ".band.split"} {
		if strings.Contains(doc, gone) {
			t.Errorf("결정 서랍에서 지운 것 %q 가 남았다", gone)
		}
	}
	if strings.Count(script, "S.confirm = { key:") != 1 {
		t.Error("확정 줄을 띄우는 자리가 하나(startConfirm)가 아니다 - 숫자 키 · 띠 · 보기 단추가 갈린다")
	}
}

// TestBoardMenusHoldTheirEntries 는 메뉴로 옮긴 진입로가 그 메뉴 덩이 안에 모두 있는지 잰다(문서를 <details id="…"> … </details> 로 잘라 찾는다):
// 운영 화면 넷의 data-page 와 핀 · 보관 쓰기 자리, 계정 링크 · 로그아웃, 보기 탭 · 보기 칸, 거르기 칸 넷 · 주소 거르기 줄. 머리 탭은 셋뿐이다 -
// 운영 화면 진입로가 메뉴 밖에서 사라지거나 머리로 새지 않게.
func TestBoardMenusHoldTheirEntries(t *testing.T) {
	doc := getBoard(t).Body.String()
	menu := func(id string) string {
		i := strings.Index(doc, `<details id="`+id+`"`)
		if i < 0 {
			t.Fatalf("메뉴 %s 가 없다", id)
		}
		j := strings.Index(doc[i:], "</details>")
		if j < 0 {
			t.Fatalf("메뉴 %s 가 안 닫혔다", id)
		}
		return doc[i : i+j]
	}
	want := map[string][]string{
		"ops-menu":     {`data-page="timeline"`, `data-page="progress"`, `data-page="decisions"`, `data-page="subprojects"`, `data-write="project-view"`},
		"account-menu": {`id="viewer"`, `href="device"`, `href="admin"`, `action="logout"`},
		"view-menu":    {`id="tabs"`, `id="mine"`, `id="tablist"`, `id="tab-panel"`},
		"filter-menu":  {`id="label"`, `id="branch"`, `id="assignee"`, `id="group"`, `id="filterbar"`},
	}
	for id, marks := range want {
		m := menu(id)
		for _, w := range marks {
			if !strings.Contains(m, w) {
				t.Errorf("메뉴 %s 안에 %s 가 없다", id, w)
			}
		}
	}
	pages := regexp.MustCompile(`(?s)<span class="pages"[^>]*>(.*?)</span>`).FindStringSubmatch(doc)
	if pages == nil {
		t.Fatal("머리 탭(.pages)이 없다")
	}
	got := regexp.MustCompile(`data-page="(\w+)"`).FindAllStringSubmatch(pages[1], -1)
	var names []string
	for _, g := range got {
		names = append(names, g[1])
	}
	if strings.Join(names, ",") != "kanban,table,dashboard" {
		t.Errorf("머리 탭 = %v, 바라는 것 칸반 · 표 · 대시보드 셋", names)
	}
}

// TestBoardChartAxesAreTheStoreAxes 는 보드 스크립트의 CHART_AXES(차트마다 재료 축 이름 - 못 읽은 차트의 까닭 줄을 고른다)가 서버의 축 이름
// 상수와 같은지 잰다(이름이 갈리면 「미확인」 차트에 까닭이 조용히 빠진다).
func TestBoardChartAxesAreTheStoreAxes(t *testing.T) {
	m := regexp.MustCompile(`var CHART_AXES = (\{[^}]*\});`).FindStringSubmatch(scriptOf(t, getBoard(t).Body.String()))
	if m == nil {
		t.Fatal("보드 스크립트에 CHART_AXES 가 없다")
	}
	var got map[string][]string
	if err := json.Unmarshal([]byte(regexp.MustCompile(`(\w+):`).ReplaceAllString(m[1], `"$1":`)), &got); err != nil {
		t.Fatalf("CHART_AXES 를 못 읽었다(%v): %s", err, m[1])
	}
	want := map[string][]string{"turns": {store.AxisDashboardTurns, store.AxisTimelineJudgments}, "landings": {store.AxisTimelineSpans},
		"judgments": {store.AxisTimelineJudgments}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("CHART_AXES %v - 서버 축 이름 %v 와 같아야 한다", got, want)
	}
}

// dashImages 는 보드 스크립트의 DASH_IMAGES(대시보드 그림 이름)다.
func dashImages(t *testing.T, script string) []string {
	t.Helper()
	m := regexp.MustCompile(`var DASH_IMAGES = \[([^\]]*)\];`).FindStringSubmatch(script)
	if m == nil {
		t.Fatal("보드 스크립트에 DASH_IMAGES 가 없다")
	}
	var names []string
	if err := json.Unmarshal([]byte("["+m[1]+"]"), &names); err != nil {
		t.Fatal(err)
	}
	return names
}

// boardImageThemes 는 대시보드 그림 한 이름의 판마다 파일 이름 꼬리다: 어두운 판 <이름>.png, 밝은 판 <이름>.light.png.
var boardImageThemes = []string{"", ".light"}

// TestBoardImagesAreTheScriptList 는 보드 그림의 허용 목록을 잰다: 이 꾸러미가 싣는 PNG(BoardImageDir)가 보드 스크립트의 DASH_IMAGES 이름마다
// 판 둘(<이름>.png · <이름>.light.png)이고 그 밖은 없으며, GET /ui/img/<파일> 이 그 PNG 를 image/png · ETag 로 내고(같은 ETag 면 304), 목록 밖
// 이름 · 꼴 밖 경로는 404 다(경로를 되비추지 않는다).
func TestBoardImagesAreTheScriptList(t *testing.T) {
	names := dashImages(t, scriptOf(t, getBoard(t).Body.String()))
	if len(names) != 5 || len(boardImages.byName) != len(boardImageThemes)*len(names) {
		t.Fatalf("스크립트 그림 %v · 실린 그림 %d장 - 타일 넷 · 빈 상태 하나가 판마다 한 장이어야 하고 같은 집합이어야 한다", names, len(boardImages.byName))
	}
	get := getter(New(nil))
	for _, n := range names {
		for _, th := range boardImageThemes {
			if _, ok := boardImages.byName[n+th]; !ok {
				t.Fatalf("스크립트의 그림 %q 의 판 그림 %q 가 꾸러미에 없다", n, n+th+".png")
			}
			checkAssetServed(t, get, BoardImageDir, "/ui/img/", n+th+".png", "image/png", "\x89PNG\r\n\x1a\n")
		}
	}
	for _, bad := range []string{"/ui/img/nope.png", "/ui/img/tile-open", "/ui/img/tile-open.PNG", "/ui/img/tile-open.png.png", "/ui/img/.png",
		"/ui/img/tile-open.light", "/ui/img/tile-open.dark.png", "/ui/img/tile-open.light.light.png", "/ui/img/.light.png",
		"/ui/img/%2e%2e%2fweb.go", "/ui/img/..%2fboard.go"} {
		rec := get(bad, nil)
		if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "web.go") || strings.Contains(rec.Body.String(), "nope") ||
			rec.Header().Get("Cache-Control") == BoardAssetCache {
			t.Errorf("GET %s = %d %.80q - 404 여야 하고 경로를 되비추지 않아야 한다", bad, rec.Code, rec.Body.String())
		}
	}
	if rec := get("/ui/img/tile-open.png", nil); rec.Code != http.StatusOK {
		t.Fatal("타일 그림을 못 낸다")
	}
}

// checkAssetServed 는 보드 파일 하나(dir 에 실린 file, 라우트 route+file)의 응답을 처리기 밖에서 잰다: 200 본문이 꾸러미 파일과 같은 바이트이고
// (magic 으로 시작), ETag 가 **응답 바이트에서 따로 잰** 값(sha256 앞 12바이트 hex)이며, 하루 캐시다. 그 ETag 면 304 · 하루 캐시, 다른 ETag
// 면 200 · 온 본문이다. 성공이 아닌 조건부 · 범위 응답(If-Match 불일치 412, 못 맞추는 Range 416)은 하루 캐시가 아니라 no-store 다.
func checkAssetServed(t *testing.T, get func(string, http.Header) *httptest.ResponseRecorder, dir, route, file, contentType, magic string) {
	t.Helper()
	want, err := files.ReadFile(dir + "/" + file)
	if err != nil {
		t.Fatal(err)
	}
	p := route + file
	rec := get(p, nil)
	sum := sha256.Sum256(rec.Body.Bytes())
	etag := `"` + hex.EncodeToString(sum[:12]) + `"`
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != contentType || !strings.HasPrefix(rec.Body.String(), magic) ||
		!bytes.Equal(rec.Body.Bytes(), want) || rec.Header().Get("ETag") != etag || rec.Header().Get("Cache-Control") != BoardAssetCache {
		t.Fatalf("GET %s = %d %q %d바이트(꾸러미 %d) ETag %q(본문에서 잰 값 %q) 캐시 %q", p, rec.Code, rec.Header().Get("Content-Type"),
			rec.Body.Len(), len(want), rec.Header().Get("ETag"), etag, rec.Header().Get("Cache-Control"))
	}
	if rec := get(p, http.Header{"If-None-Match": {etag}}); rec.Code != http.StatusNotModified || rec.Header().Get("Cache-Control") != BoardAssetCache {
		t.Errorf("같은 ETag 의 GET %s = %d %q - 304 · 하루 캐시여야 한다", p, rec.Code, rec.Header().Get("Cache-Control"))
	}
	if rec := get(p, http.Header{"If-None-Match": {`"0000"`}}); rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), want) ||
		rec.Header().Get("Cache-Control") != BoardAssetCache {
		t.Errorf("다른 ETag 의 GET %s = %d %d바이트 %q - 200 · 온 본문 · 하루 캐시여야 한다", p, rec.Code, rec.Body.Len(), rec.Header().Get("Cache-Control"))
	}
	for _, c := range []struct {
		hdr  http.Header
		code int
	}{
		{http.Header{"If-Match": {`"0000"`}}, http.StatusPreconditionFailed},
		{http.Header{"Range": {"bytes=99999999-"}}, http.StatusRequestedRangeNotSatisfiable},
	} {
		if rec := get(p, c.hdr); rec.Code != c.code || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("GET %s %v = %d %q - %d · no-store 여야 한다(오류 응답을 하루 캐시하지 않는다)", p, c.hdr, rec.Code, rec.Header().Get("Cache-Control"), c.code)
		}
	}
	if rec := get(p, http.Header{"Range": {"bytes=0-3"}}); rec.Code != http.StatusPartialContent || rec.Body.String() != magic[:4] ||
		rec.Header().Get("Cache-Control") != BoardAssetCache {
		t.Errorf("GET %s Range 0-3 = %d %q %q - 206 · 앞 4바이트 · 하루 캐시여야 한다", p, rec.Code, rec.Body.String(), rec.Header().Get("Cache-Control"))
	}
}

// getter 는 h 에 머리(hdr)를 단 GET 하나를 보내는 함수다.
func getter(h http.Handler) func(path string, hdr http.Header) *httptest.ResponseRecorder {
	return func(path string, hdr http.Header) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		for k, v := range hdr {
			req.Header[k] = v
		}
		h.ServeHTTP(rec, req)
		return rec
	}
}

// fontPreload 는 실린 글꼴 name 의 preload 줄이다(보드 머리에 하나씩).
func fontPreload(name string) string {
	return `<link rel="preload" href="ui/font/` + name + `.woff2" as="font" type="font/woff2" crossorigin>`
}

// TestBoardFontsAreServed 는 보드 글꼴의 허용 목록을 잰다: 이 꾸러미가 싣는 woff2(BoardFontDir)와 보드 스타일의 @font-face url · 머리의 preload
// 가 같은 이름 집합이고, GET /ui/font/<이름>.woff2 가 그 woff2 를 font/woff2 · ETag 로 내며(같은 ETag 면 304), 목록 밖 이름 · 꼴 밖 경로는 404 다
// (경로를 되비추지 않는다 - 라이선스 OFL.txt 도 글꼴 라우트로는 안 나간다). OFL.txt 는 글꼴 곁에 실려 있어야 한다(SIL OFL 1.1 의 조건).
func TestBoardFontsAreServed(t *testing.T) {
	doc := getBoard(t).Body.String()
	style, _ := inlineBlock(doc, "style")
	faces := regexp.MustCompile(`@font-face \{[^}]*url\("ui/font/([^"]+)\.woff2"\)`).FindAllStringSubmatch(style, -1)
	if len(faces) == 0 || len(faces) != len(boardFonts.byName) {
		t.Fatalf("@font-face %d개 · 실린 글꼴 %d벌 - 같은 집합이어야 한다", len(faces), len(boardFonts.byName))
	}
	get := getter(New(nil))
	for _, m := range faces {
		n := m[1]
		if _, ok := boardFonts.byName[n]; !ok {
			t.Fatalf("스타일의 글꼴 %q 가 꾸러미에 없다", n)
		}
		mustContain(t, doc, fontPreload(n), "글꼴 preload 가 없다")
		checkAssetServed(t, get, BoardFontDir, "/ui/font/", n+".woff2", "font/woff2", "wOF2")
	}
	for _, bad := range []string{"/ui/font/nope.woff2", "/ui/font/OFL.txt", "/ui/font/OFL", "/ui/font/.woff2", "/ui/font/WantedSansVariable",
		"/ui/font/WantedSansVariable.WOFF2", "/ui/font/WantedSansVariable.woff2.woff2", "/ui/font/%2e%2e%2fweb.go", "/ui/font/..%2fboard.go",
		"/ui/img/WantedSansVariable.woff2", "/ui/font/empty.png"} {
		rec := get(bad, nil)
		if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "web.go") || strings.Contains(rec.Body.String(), "nope") ||
			rec.Header().Get("Cache-Control") == BoardAssetCache {
			t.Errorf("GET %s = %d %.80q - 404 여야 하고 경로를 되비추지 않아야 한다", bad, rec.Code, rec.Body.String())
		}
	}
	ofl, err := files.ReadFile(BoardFontDir + "/OFL.txt")
	if err != nil || !strings.Contains(string(ofl), "SIL Open Font License, Version 1.1") || !strings.Contains(string(ofl), "Wanted Sans") {
		t.Fatalf("글꼴 곁 OFL.txt 가 꾸러미에 없거나 OFL 1.1 이 아니다: %v", err)
	}
}

// TestBoardRulesUseTokens 는 보드 스타일의 색 · 그림 주소 · 글자 크기 · 여백 값이 토큰 덩이(:root[data-board] {…} 와 밝은 판 덩이
// :root[data-board][data-theme="light"] {…})에만 있는지 잰다: 덩이 밖 선언에 #색 · rgb() · hsl() · url( 값이 0이고(@font-face 의 글꼴 주소는 빼고),
// 글자 크기(font-size · font 줄임)의 px 가 0이며, 여백(margin · padding · gap · scroll-padding)의 px 는
// 가는 맞춤(boardHairlineMaxPx 이하 - 테두리 · 겹침 보정)만 남는다. 그리고 덩이에 선언한 토큰은 모두 규칙이 쓴다 - 아직 쓸 자리가 없는 것은
// boardTokensForLaterCards 에 그 카드와 함께 이름을 적는다. 밝은 판 · 글자 단계를 바꾸는 날 토큰 덩이 하나만 갈아 끼우면 되게 하는 약속이다.
// 문서 원본(템플릿)을 잰다 - 공용 palette 는 계정 화면 몫이라 템플릿 호출 한 줄로만 들어온다.
func TestBoardRulesUseTokens(t *testing.T) {
	style := tokenStyle(t, BoardFile)
	tok := boardTokenBlock
	rest := rulesOutsideTokens(t, style, 100)
	declared := regexp.MustCompile(`(--[a-z0-9-]+)\s*:`).FindAllStringSubmatch(tok.FindString(style), -1)
	if len(declared) < 40 {
		t.Fatalf("토큰 덩이의 선언 %d개 - 덩이를 못 읽었다", len(declared))
	}
	for _, m := range declared {
		used := strings.Contains(rest, "var("+m[1]+")") || strings.Contains(rest, "var("+m[1]+",")
		later, reserved := boardTokensForLaterCards[m[1]]
		switch {
		case !used && !reserved:
			t.Errorf("토큰 %s 를 선언했는데 덩이 밖 규칙이 안 쓴다 - 규칙에 잇거나, 쓸 카드가 따로 있으면 boardTokensForLaterCards 에 적는다", m[1])
		case used && reserved:
			t.Errorf("토큰 %s 를 이제 규칙이 쓴다 - boardTokensForLaterCards 에서 뺀다(%s)", m[1], later)
		}
	}
}

// TestBoardTextLinksAreUnderlined 는 글 링크(카드 상세 본문 .md a 를 품은 한 규칙)가 늘 밑줄이고 밑줄 색이 글 색(currentColor)인지 잰다: 링크 글
// (--ink-2)과 둘레 본문(--ink)은 색만으로 3:1 이 안 되므로(WCAG 1.4.1) 밑줄이 링크를 가른다 - 장식 선 색이면 어두운 판에서 밑줄이 안 보인다.
// 그리고 다른 규칙이 그 링크의 밑줄을 걷거나(text-decoration: none) 밑줄 색을 덮지 않는다.
func TestBoardTextLinksAreUnderlined(t *testing.T) {
	style := tokenStyle(t, BoardFile)
	links := []string{"nav.links a", ".notice a", ".md a", ".qa a", ".quick a", ".pv a"}
	var main int
	for _, m := range regexp.MustCompile(`([^{}]*)\{([^{}]*)\}`).FindAllStringSubmatch(style, -1) {
		sel, body := strings.TrimSpace(m[1]), m[2]
		hit := false
		for _, part := range strings.Split(sel, ",") {
			part = strings.TrimSpace(part)
			for _, l := range links {
				if rest, ok := strings.CutPrefix(part, l); ok && (rest == "" || !strings.ContainsAny(rest[:1], "abcdefghijklmnopqrstuvwxyz0123456789-_")) {
					hit = true
				}
			}
		}
		if !hit {
			continue
		}
		if strings.Contains(sel, ".md a") && strings.Contains(body, "text-decoration: underline") {
			main++
			if !strings.Contains(body, "text-decoration-color: currentColor") {
				t.Errorf("글 링크 규칙의 밑줄 색이 currentColor 가 아니다: %.200s", body)
			}
			continue
		}
		if regexp.MustCompile(`text-decoration(?:-line)?:\s*none|text-decoration-color:`).MatchString(body) {
			t.Errorf("글 링크(%s)의 밑줄을 걷거나 밑줄 색을 덮는 규칙이 있다: %.200s", sel, body)
		}
	}
	if main != 1 {
		t.Fatalf("상세 본문 링크(.md a)를 품은 밑줄 규칙 %d개 - 하나여야 한다", main)
	}
}

// rulesOutsideTokens 는 펼친 스타일(tokenStyle)에서 토큰 덩이(boardTokenBlock)를 걷은 나머지이고, 그 나머지의 선언이 토큰만 쓰는지 잰다: #색 ·
// rgb() · hsl() · url( 값이 0이고(@font-face 의 글꼴 주소는 빼고), 글자 크기(font-size · font 줄임)의 px 가 0이며, 여백(margin · padding · gap ·
// scroll-padding)의 px 는 가는 맞춤(boardHairlineMaxPx 이하)만 남는다. minDecls 는 「스타일을 읽었다」의 아래끝이다. 보드 원본과 계정 화면 틀이 같은
// 잣대를 쓴다.
func rulesOutsideTokens(t *testing.T, style string, minDecls int) string {
	t.Helper()
	tok := boardTokenBlock
	if n := len(tok.FindAllString(style, -1)); n < 3 || !strings.Contains(tok.FindString(style), "--ground:") {
		t.Fatalf("토큰 덩이(:root[data-board] {…} - --ground 를 품은 · 밝은 판 덩이 둘)가 없다(%d)", n)
	}
	rest := tok.ReplaceAllString(style, "")
	color := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b|\b(?:rgba?|hsla?)\(|\burl\(`)
	decls := regexp.MustCompile(`\{[^{}]*\}`).FindAllString(rest, -1)
	if len(decls) < minDecls {
		t.Fatalf("선언 덩이 %d개 - 스타일을 못 읽었다", len(decls))
	}
	fontPx := regexp.MustCompile(`\bfont(?:-size)?\s*:[^;}]*?\d+(?:\.\d+)?px`)
	spaceDecl := regexp.MustCompile(`\b(?:margin|padding|gap|row-gap|column-gap|scroll-padding)(?:-[a-z]+)?\s*:\s*([^;}]*)`)
	px := regexp.MustCompile(`(?:^|[^\w.-])-?(\d+(?:\.\d+)?)px`)
	for _, d := range decls {
		if strings.Contains(d, "font-family:") && strings.Contains(d, "src:") {
			continue // @font-face 는 규칙이 아니라 글꼴 선언이다
		}
		if c := color.FindString(d); c != "" {
			t.Errorf("토큰 덩이 밖 선언에 색 · 그림 주소 값 %q 가 있다: %.120s", c, d)
		}
		if f := fontPx.FindString(d); f != "" {
			t.Errorf("토큰 덩이 밖 선언에 글자 크기 px %q 가 있다 - var(--fs-…) 를 쓴다: %.120s", f, d)
		}
		for _, m := range spaceDecl.FindAllStringSubmatch(d, -1) {
			for _, v := range px.FindAllStringSubmatch(m[1], -1) {
				if n, _ := strconv.ParseFloat(v[1], 64); n > boardHairlineMaxPx {
					t.Errorf("토큰 덩이 밖 여백 %q 에 %spx 가 있다 - var(--sp-…) · --edge-x · --col-gap 을 쓴다(가는 맞춤 %vpx 이하만 예외): %.120s",
						m[0], v[1], boardHairlineMaxPx, d)
				}
			}
		}
	}
	return rest
}

// tokenStyle 은 문서 원본(file - 보드 원본 · 계정 화면 틀)의 <style> 덩이에서 주석을 걷고, 출발표 토큰 호출({{template "boardTokens"}})을 그 덩이의
// 렌더 결과(palette.gohtml)로 편 것이다 - 토큰 값은 두 문서가 함께 부르는 한 벌이라 원본에는 호출 한 줄로만 있다. 차트 슬롯(palette 호출)은 펴지
// 않는다(계정 화면 · 보드 공용이고 바탕과의 대비는 palette 쪽 몫이다).
func tokenStyle(t *testing.T, file string) string {
	t.Helper()
	src, err := files.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	style, ok := inlineBlock(string(src), "style")
	if !ok {
		t.Fatalf("%s 에 <style> 덩이가 없다", file)
	}
	const call = `{{template "boardTokens"}}`
	if strings.Count(style, call) != 1 {
		t.Fatalf("%s 의 스타일이 출발표 토큰(%s)을 한 번 부르지 않는다", file, call)
	}
	var b strings.Builder
	if err := template.Must(template.New("").ParseFS(files, "palette.gohtml")).ExecuteTemplate(&b, "boardTokens", nil); err != nil {
		t.Fatal(err)
	}
	style = strings.Replace(style, call, b.String(), 1)
	return regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(style, "")
}

// boardTokenBlock 은 토큰 덩이 셋이다: 어두운 판 :root[data-board] {…}, 고른 밝은 판 :root[data-board][data-theme="light"] {…}, data-theme 이 없는
// 문서의 시스템 밝은 판 :root[data-board]:not([data-theme]) {…}(앞 둘과 같은 board-light 한 벌).
var boardTokenBlock = regexp.MustCompile(`:root\[data-board\](?:\[data-theme="light"\]|:not\(\[data-theme\]\))? \{[^}]*\}`)

// boardHairlineMaxPx 는 토큰 덩이 밖 여백에 남아도 되는 px 의 위끝이다: 1 · 2 · 3px 은 4 단위 여백이 아니라 테두리 두께 · 겹침 · 기준선 보정(칩 안
// 위아래, 타임라인 칸, 숨김 글의 -1px)이다.
const boardHairlineMaxPx = 3

// boardTokensForLaterCards 는 토큰 덩이에 선언만 있고 아직 쓰는 규칙이 없는 토큰과, 그것을 쓸 카드다. 그 카드가 규칙에 이으면 여기서 뺀다
// (시험이 둘 다 잰다 - 이어졌는데 남아 있으면 빨갛다).
var boardTokensForLaterCards = map[string]string{}

// boardThemeTokens 는 보드 원본 스타일의 두 판 토큰 덩이다(이름 → 선언 값): dark = :root[data-board] {…}(첫 덩이 - 글자 · 여백 토큰도 품는다),
// light = 밝은 판 덩이 :root[data-board][data-theme="light"] {…}(하나뿐이어야 한다). style 은 주석을 걷은 원본 스타일이다.
func boardThemeTokens(t *testing.T) (dark, light map[string]string, style string) {
	t.Helper()
	style = tokenStyle(t, BoardFile)
	decl := regexp.MustCompile(`(--[a-z0-9-]+)\s*:\s*([^;]*);`)
	read := func(body string) map[string]string {
		out := map[string]string{}
		for _, m := range decl.FindAllStringSubmatch(body, -1) {
			out[m[1]] = strings.TrimSpace(m[2])
		}
		return out
	}
	d := regexp.MustCompile(`:root\[data-board\] \{([^}]*)\}`).FindStringSubmatch(style)
	l := regexp.MustCompile(`:root\[data-board\]\[data-theme="light"\] \{([^}]*)\}`).FindAllStringSubmatch(style, -1)
	if d == nil || !strings.Contains(d[1], "color-scheme: dark;") {
		t.Fatal("어두운 판 토큰 덩이(:root[data-board] {…} - color-scheme: dark)가 없다")
	}
	if len(l) != 1 || !strings.Contains(l[0][1], "color-scheme: light;") {
		t.Fatalf("밝은 판 토큰 덩이(:root[data-board][data-theme=\"light\"] {…} - color-scheme: light)가 하나가 아니다(%d)", len(l))
	}
	return read(d[1]), read(l[0][1]), style
}

// themeValue 는 판 덩이가 다시 정하는 값의 꼴이다(색 #RRGGBB · rgba() · 그림 주소 url()).
var themeValue = regexp.MustCompile(`^(?:#[0-9A-Fa-f]{6}|rgba\([^)]*\)|url\("[^"]*"\))$`)

// TestBoardThemeBlocks 는 밝은 판 덩이가 어두운 판 덩이의 색 토큰을 **같은 이름 집합으로** 다시 정하는지다(DESIGN 「서버 보드」 절의 「판 · 글꼴」): 어두운 덩이에서
// 값이 색 · rgba · 그림 주소인 토큰 = 밝은 덩이의 토큰(빠진 것도 더한 것도 없다 - 빠지면 밝은 판에 어두운 값이 새고, 글자 · 여백 토큰은 한 벌이다).
// 그리고 대시보드 그림(DASH_IMAGES)마다 두 덩이에 판 그림 주소(--img-<이름>)가 있고 규칙 .dimg-<이름> 이 그 토큰을 쓴다(그림은 CSS 가 판을 따라
// 바꾼다 - 스크립트가 판을 모른다). 그림 이름은 .dimg- 접두로 묶는다 - 맨 이름(.empty)이면 같은 이름의 글 규칙이 그림 자리에 걸린다.
func TestBoardThemeBlocks(t *testing.T) {
	dark, light, style := boardThemeTokens(t)
	want := map[string]bool{}
	for k, v := range dark {
		if themeValue.MatchString(v) {
			want[k] = true
		}
	}
	if len(want) < 20 {
		t.Fatalf("어두운 판 덩이의 색 토큰 %d개 - 덩이를 못 읽었다", len(want))
	}
	for k := range want {
		if _, ok := light[k]; !ok {
			t.Errorf("밝은 판 덩이에 %s 가 없다 - 밝은 판에서 어두운 값(%s)이 샌다", k, dark[k])
		}
	}
	for k, v := range light {
		if !want[k] {
			t.Errorf("밝은 판 덩이의 %s 는 어두운 판의 색 토큰이 아니다 - 밝은 판은 색 · 그림만 다시 정한다(글자 · 여백은 한 벌)", k)
		}
		if !themeValue.MatchString(v) {
			t.Errorf("밝은 판 덩이의 %s 값 %q 가 색 · 그림 주소 꼴이 아니다", k, v)
		}
	}
	for _, k := range []string{"--amber-fill", "--scrim", "--shadow"} {
		if !want[k] {
			t.Errorf("판마다 갈라야 할 토큰 %s 가 어두운 판 덩이에 없다", k)
		}
	}
	names := dashImages(t, scriptOf(t, getBoard(t).Body.String()))
	imgs := 0
	for k := range want {
		if strings.HasPrefix(k, "--img-") {
			imgs++
		}
	}
	if imgs != len(names) {
		t.Errorf("그림 토큰 %d개 · DASH_IMAGES %d개 - 같아야 한다", imgs, len(names))
	}
	for _, n := range names {
		k := "--img-" + n
		if dark[k] != `url("ui/img/`+n+`.png")` || light[k] != `url("ui/img/`+n+`.light.png")` {
			t.Errorf("%s = 어두운 판 %q · 밝은 판 %q - url(\"ui/img/%s.png\") · url(\"ui/img/%s.light.png\") 여야 한다", k, dark[k], light[k], n, n)
		}
		if !strings.Contains(style, ".dimg-"+n+" { --img: var("+k+"); }") {
			t.Errorf("규칙 .dimg-%s 가 %s 를 쓰지 않는다", n, k)
		}
	}
	if !strings.Contains(style, ".dimg { display: inline-block; background: var(--img) center / contain no-repeat; }") {
		t.Error("그림 자리 .dimg 가 --img 를 배경으로 그리지 않는다")
	}
	// 호박 면(강조 단추 · 글 고름)은 --amber-fill 이다 - 글 호박(--amber)을 면으로 깔면 밝은 판에서 짙은 갈색 면 위 검은 글이 된다. 서랍 깔개 · 그림자는
	// 판마다 정한 --scrim · --shadow 다 - 바탕(--slot)을 섞으면 밝은 판에서 밝게 깔린다.
	for _, want := range []string{"::selection { background: var(--amber-fill); color: var(--amber-ink); }",
		"button.primary { background: var(--amber-fill); border-color: var(--amber); color: var(--amber-ink); }",
		"box-shadow: -24px 0 48px var(--shadow);", "#detail-dim { position: fixed; inset: 0; z-index: 4; background: var(--scrim); }"} {
		if !strings.Contains(style, want) {
			t.Errorf("규칙 %s 가 없다", want)
		}
	}
	if m := regexp.MustCompile(`background(?:-color)?:\s*var\(--amber\)|color-mix\(`).FindString(style); m != "" {
		t.Errorf("글 호박을 면으로 깔거나 바탕을 섞는 규칙이 있다(%s) - 면은 --amber-fill, 깔개 · 그림자는 --scrim · --shadow", m)
	}
}

// linRGB 는 #RRGGBB 의 선형 sRGB 다(감마를 푼 0~1).
func linRGB(t *testing.T, hex string) [3]float64 {
	t.Helper()
	if !regexp.MustCompile(`^#[0-9A-Fa-f]{6}$`).MatchString(hex) {
		t.Fatalf("색 %q 가 #RRGGBB 가 아니다 - 대비를 못 잰다", hex)
	}
	var out [3]float64
	for i := range out {
		v, _ := strconv.ParseUint(hex[1+2*i:3+2*i], 16, 8)
		c := float64(v) / 255
		if c <= 0.04045 {
			out[i] = c / 12.92
		} else {
			out[i] = math.Pow((c+0.055)/1.055, 2.4)
		}
	}
	return out
}

// relLum 은 #RRGGBB 의 WCAG 2.x 상대 휘도다.
func relLum(t *testing.T, hex string) float64 {
	t.Helper()
	c := linRGB(t, hex)
	return 0.2126*c[0] + 0.7152*c[1] + 0.0722*c[2]
}

// contrastOf 는 두 색의 WCAG 2.x 대비다.
func contrastOf(t *testing.T, a, b string) float64 {
	t.Helper()
	x, y := relLum(t, a), relLum(t, b)
	return (math.Max(x, y) + 0.05) / (math.Min(x, y) + 0.05)
}

// boardRule 은 토큰 덩이 밖 규칙 하나다: 머리(쉼표로 가른 선택자들)와 선언 덩이의 속성 → 쓴 토큰.
type boardRule struct {
	sels []string
	decl map[string][]string
}

// boardRuleColors 는 토큰 덩이 밖 규칙이 칠하는 색 토큰과 그 토큰을 쓰는 규칙 머리다: grounds = 바탕으로 까는 토큰(background · background-color,
// 그리고 SVG 도형의 fill), texts = 글 색 토큰(color, 그리고 SVG 글의 fill). SVG 이름은 스크립트가 svgEl("<태그>", {…}, "<이름> …") 으로 짓는
// 첫 이름이다 - fill 규칙 머리의 마지막 이름이 글(text) 이름이면 글 색, 도형 이름이면 바탕이고, 둘 다 아니면(모르는 이름 · 이름 없는 머리) 가르지
// 못하니 실패다. rules 는 규칙마다 머리 · 선언이다(한 규칙이 바탕과 글을 함께 정하는지, 그 바탕 안 글 규칙이 무엇인지 잴 때 쓴다).
func boardRuleColors(t *testing.T, style, script string) (grounds, texts map[string][]string, rules []boardRule) {
	t.Helper()
	textCls, shapeCls := map[string]bool{}, map[string]bool{}
	for _, m := range regexp.MustCompile(`svgEl\("([a-z]+)", \{[^}]*\}, "([a-z][a-z0-9-]*)`).FindAllStringSubmatch(script, -1) {
		if m[1] == "text" {
			textCls[m[2]] = true
		} else {
			shapeCls[m[2]] = true
		}
	}
	if len(textCls) < 3 || len(shapeCls) < 3 {
		t.Fatalf("스크립트가 짓는 SVG 글 이름 %d개 · 도형 이름 %d개 - svgEl(…) 을 못 읽었다", len(textCls), len(shapeCls))
	}
	rest := regexp.MustCompile(`:root\[data-board\](?:\[data-theme="light"\])? \{[^}]*\}`).ReplaceAllString(style, "")
	grounds, texts = map[string][]string{}, map[string][]string{}
	last := regexp.MustCompile(`\.([a-z][a-z0-9-]*)\s*$`)
	use := regexp.MustCompile(`var\((--[a-z0-9-]+)`)
	for _, m := range regexp.MustCompile(`([^{}]*)\{([^{}]*)\}`).FindAllStringSubmatch(rest, -1) {
		sel := strings.TrimSpace(m[1])
		block := map[string][]string{}
		var sels []string
		for _, part := range strings.Split(sel, ",") {
			sels = append(sels, strings.TrimSpace(part))
		}
		for _, d := range strings.Split(m[2], ";") {
			prop, val, ok := strings.Cut(d, ":")
			if !ok {
				continue
			}
			prop = strings.TrimSpace(prop)
			for _, u := range use.FindAllStringSubmatch(val, -1) {
				tok := u[1]
				block[prop] = append(block[prop], tok)
				switch prop {
				case "background", "background-color":
					grounds[tok] = append(grounds[tok], sel)
				case "color":
					texts[tok] = append(texts[tok], sel)
				case "fill":
					for _, part := range sels {
						c := last.FindStringSubmatch(part)
						switch {
						case c != nil && textCls[c[1]]:
							texts[tok] = append(texts[tok], part)
						case c != nil && shapeCls[c[1]]:
							grounds[tok] = append(grounds[tok], part)
						default:
							t.Errorf("fill 규칙 %q 의 마지막 이름이 스크립트가 짓는 SVG 글 · 도형 이름이 아니다 - 글 색인지 바탕인지 못 가른다", part)
						}
					}
				}
			}
		}
		rules = append(rules, boardRule{sels, block})
	}
	return grounds, texts, rules
}

// boardNotGrounds 는 규칙이 바탕으로 까는데 글이 올라가지 않는 토큰과 그 까닭이다 - 대비 곱에서 뺀다.
var boardNotGrounds = map[string]string{
	"--scrim": "서랍 뒤 깔개(#detail-dim)는 빈 층이다 - 글은 그 위 서랍에 있다",
	"--c":     "차트 계열 색(palette 의 --s0~ · --so)은 막대 · 점 · 견본 면이다 - 글이 안 올라가고 바탕과의 대비는 palette 쪽이 잰다",
	"--img":   "그림 자리(.dimg)는 배경 그림이다 - 글이 없다",
}

// boardOnlyOn 은 짝을 좁히는 예외와 그 까닭이다: 글 토큰 → 그 글이 올라가는 바탕 하나(그 바탕 위에도 이 글만 온다). 한 규칙이 바탕과 글을 함께
// 정해야 예외가 참이다 - 시험이 잰다(그 바탕을 까는 덩이는 모두 이 글 색을, 이 글 색을 쓰는 덩이는 모두 그 바탕을 함께 둔다. 그리고 머리가 그
// 바탕 규칙의 선택자를 품은 규칙 - 예: 그 단추 안 자손 · 올림 - 이 글 색을 정하면 이 글 색뿐이다).
var boardOnlyOn = map[string]struct{ ground, why string }{
	"--amber-ink": {"--amber-fill", "호박 면 위 글이다(강조 단추 · 글 고름) - 호박 면은 글 호박(--amber)과 갈라 둔 면 색이고 그 위 글은 늘 이것이다"},
}

// boardBoundaries 는 3:1(WCAG 1.4.11)로 재는 경계 토큰과 그 까닭이다(선 --line · --line-2 는 장식이라 뺀다). 바탕은 글과 같이 규칙에서 뽑은 바탕
// 모두다(boardOnlyOn 의 면은 빼는데, 그 면의 경계는 면 밖 바탕과 갈리는 테두리라서다) - 단추 · 입력칸 · 카드가 그 위에 앉는다.
var boardBoundaries = map[string]string{
	"--amber": "초점 테두리 · 눌린 단추 · 강조 단추 테두리 · 내 차례 왼쪽 선",
	"--edge":  "입력칸 · 보조 단추 테두리",
}

// TestBoardThemeContrast 는 두 판 덩이의 값으로 대비를 잰다(WCAG 2.x). 글: 규칙이 바탕으로 까는 토큰 모두 × 글 색 토큰 모두가 4.5:1 이다(짝은
// 규칙에서 뽑는다 - 손으로 적은 표가 아니다. 짝을 좁히는 것은 까닭을 단 예외 boardNotGrounds · boardOnlyOn 뿐이고, 예외도 규칙과 맞댄다). 새 바탕
// (예: 표 행 올림)이 생기면 모든 글 색과 저절로 잰다. 경계: boardBoundaries × 같은 바탕(boardOnlyOn 의 면 빼고)이 3:1. 올림(:hover) 바탕은
// --hover 하나다. 값을 바꾸는 날도 시험이 대비로 지킨다.
func TestBoardThemeContrast(t *testing.T) {
	dark, light, style := boardThemeTokens(t)
	grounds, texts, rules := boardRuleColors(t, style, scriptOf(t, getBoard(t).Body.String()))
	themeTok := func(k string) bool { return themeValue.MatchString(dark[k]) && !strings.HasPrefix(k, "--img-") }
	for k, sels := range grounds {
		_, skip := boardNotGrounds[k]
		if !skip && !themeTok(k) {
			t.Errorf("바탕 토큰 %s(%s)가 판 덩이의 색이 아니다 - 덩이에 두거나, 글이 안 올라가면 까닭과 함께 boardNotGrounds 에 적는다", k, sels[0])
		}
	}
	for k, sels := range texts {
		if !themeTok(k) {
			t.Errorf("글 색 토큰 %s(%s)가 판 덩이의 색이 아니다 - 두 판에서 대비를 못 잰다", k, sels[0])
		}
	}
	for k := range boardNotGrounds {
		if len(grounds[k]) == 0 {
			t.Errorf("예외 boardNotGrounds 의 %s 를 바탕으로 까는 규칙이 없다 - 낡은 예외를 지운다", k)
		}
	}
	for k, o := range boardOnlyOn {
		if len(texts[k]) == 0 || len(grounds[o.ground]) == 0 {
			t.Errorf("예외 boardOnlyOn 의 %s · %s 를 쓰는 규칙이 없다 - 낡은 예외를 지운다", k, o.ground)
		}
		var on []string // 그 바탕을 까는 선택자
		for _, r := range rules {
			b := r.decl
			bg := slices.Contains(b["background"], o.ground) || slices.Contains(b["background-color"], o.ground)
			if fg := slices.Contains(b["color"], k); bg != fg {
				t.Errorf("한 규칙이 바탕 %s 와 글 %s 를 함께 정하지 않는다(바탕 %v · 글 %v: %v) - 예외 boardOnlyOn 이 거짓이 된다", o.ground, k, bg, fg, b)
			}
			if bg {
				on = append(on, r.sels...)
			}
		}
		for _, r := range rules {
			if len(r.decl["color"]) == 0 || slices.Equal(r.decl["color"], []string{k}) {
				continue
			}
			for _, sel := range r.sels {
				for _, g := range on {
					if strings.Contains(sel, g) {
						t.Errorf("%s 바탕(%s) 안의 글 규칙 %s 가 글 색 %v 를 쓴다 - 그 바탕 위 글은 %s 뿐이다(대비를 안 잰 짝)", o.ground, g, sel, r.decl["color"], k)
					}
				}
			}
		}
	}
	// 올림(:hover)의 바탕은 --hover 하나다 - 판 · 올림 층(--panel · --raise)을 올림에 다시 쓰면 밝은 판에서 바탕과 대비 1.05 로 안 보인다
	for _, r := range rules {
		for _, sel := range r.sels {
			if strings.Contains(sel, ":hover") {
				for _, tok := range append(slices.Clone(r.decl["background"]), r.decl["background-color"]...) {
					if tok != "--hover" {
						t.Errorf("올림 규칙 %s 의 바탕이 %s 다 - 올림 바탕은 --hover 다", sel, tok)
					}
				}
			}
		}
	}
	var gs, ts []string
	for k := range grounds {
		if _, skip := boardNotGrounds[k]; !skip {
			gs = append(gs, k)
		}
	}
	for k := range texts {
		ts = append(ts, k)
	}
	slices.Sort(gs)
	slices.Sort(ts)
	if len(gs) < 5 || len(ts) < 6 {
		t.Fatalf("바탕 %d개 · 글 색 %d개 - 규칙을 못 읽었다", len(gs), len(ts))
	}
	only := func(fg, bg string) bool {
		if o, ok := boardOnlyOn[fg]; ok {
			return o.ground == bg
		}
		for _, o := range boardOnlyOn {
			if o.ground == bg {
				return false
			}
		}
		return true
	}
	n := 0
	for _, th := range []struct {
		name string
		tok  map[string]string
	}{{"어두운 판", dark}, {"밝은 판", light}} {
		for _, fg := range ts {
			for _, bg := range gs {
				if !only(fg, bg) {
					continue
				}
				n++
				if r := contrastOf(t, th.tok[fg], th.tok[bg]); r < 4.5 {
					t.Errorf("%s: 글 %s(%s · %s) / 바탕 %s(%s · %s) 대비 %.2f < 4.5", th.name, fg, th.tok[fg], texts[fg][0], bg, th.tok[bg], grounds[bg][0], r)
				}
			}
		}
		for _, k := range slices.Sorted(maps.Keys(boardBoundaries)) {
			for _, bg := range gs {
				if !only("", bg) {
					continue
				}
				n++
				if r := contrastOf(t, th.tok[k], th.tok[bg]); r < 3 {
					t.Errorf("%s: 경계 %s(%s - %s) / %s(%s) 대비 %.2f < 3", th.name, k, th.tok[k], boardBoundaries[k], bg, th.tok[bg], r)
				}
			}
		}
	}
	t.Logf("바탕 %v · 글 색 %v - 잰 짝 %d개(두 판)", gs, ts, n)
}

// boardStatusColors 는 상태 셋이다: 사람 · 내 차례(--amber), 진행(--run), 막힘(--stop).
var boardStatusColors = []string{"--amber", "--run", "--stop"}

// boardCVDs 는 적록 색각 흉내 둘이다(Machado 2009 심도 1 - 선형 sRGB 에 거는 행렬): 제1색맹(적) · 제2색맹(녹).
var boardCVDs = []struct {
	name string
	m    [3][3]float64
}{
	{"제1색맹(적)", [3][3]float64{{0.152286, 1.052583, -0.204868}, {0.114503, 0.786281, 0.099216}, {-0.003882, -0.048116, 1.051998}}},
	{"제2색맹(녹)", [3][3]float64{{0.367322, 0.860646, -0.227968}, {0.280085, 0.672501, 0.047413}, {-0.011820, 0.042940, 0.968881}}},
}

// cvdLab 은 #RRGGBB 를 색각 행렬 m 으로 흉내 낸 색의 CIELAB(D65)다.
func cvdLab(t *testing.T, hex string, m [3][3]float64) [3]float64 {
	t.Helper()
	c := linRGB(t, hex)
	var s [3]float64
	for i := range s {
		s[i] = math.Min(1, math.Max(0, m[i][0]*c[0]+m[i][1]*c[1]+m[i][2]*c[2]))
	}
	xyz := [3]float64{
		(0.4124564*s[0] + 0.3575761*s[1] + 0.1804375*s[2]) / 0.95047,
		0.2126729*s[0] + 0.7151522*s[1] + 0.0721750*s[2],
		(0.0193339*s[0] + 0.1191920*s[1] + 0.9503041*s[2]) / 1.08883,
	}
	f := func(v float64) float64 {
		if v > 216.0/24389 {
			return math.Cbrt(v)
		}
		return (24389.0/27*v + 16) / 116
	}
	return [3]float64{116*f(xyz[1]) - 16, 500 * (f(xyz[0]) - f(xyz[1])), 200 * (f(xyz[1]) - f(xyz[2]))}
}

// boardStatusDeltaMin 은 상태 셋 짝의 적록 색각 흉내 거리(ΔE76) 아래끝이다 - 두 판 · 두 색각 모두.
const boardStatusDeltaMin = 15.0

// TestBoardStatusColorsApartForRedGreen 은 상태 셋(boardStatusColors)이 적록 색각(boardCVDs - 제1 · 제2색맹)에서도 서로 갈리는지 잰다: 두 판 ·
// 두 색각 모두 짝마다 흉내 낸 색의 거리가 boardStatusDeltaMin 이상. 상태는 글 · 자리로도 갈리지만 한눈에 가르는 것은 색이다 - 밝은 판에서 주홍
// 막힘은 짙은 호박과 같아진다.
func TestBoardStatusColorsApartForRedGreen(t *testing.T) {
	dark, light, _ := boardThemeTokens(t)
	for _, th := range []struct {
		name string
		tok  map[string]string
	}{{"어두운 판", dark}, {"밝은 판", light}} {
		for _, cvd := range boardCVDs {
			for i, a := range boardStatusColors {
				for _, b := range boardStatusColors[i+1:] {
					la, lb := cvdLab(t, th.tok[a], cvd.m), cvdLab(t, th.tok[b], cvd.m)
					if d := math.Sqrt((la[0]-lb[0])*(la[0]-lb[0]) + (la[1]-lb[1])*(la[1]-lb[1]) + (la[2]-lb[2])*(la[2]-lb[2])); d < boardStatusDeltaMin {
						t.Errorf("%s · %s: %s(%s) · %s(%s) 가 ΔE %.1f < %v - 상태가 색으로 안 갈린다", th.name, cvd.name, a, th.tok[a], b, th.tok[b], d, boardStatusDeltaMin)
					}
				}
			}
		}
	}
}

// TestBoardThemePick 은 판 고르기다(DESIGN 「서버 보드」 절의 「판 · 글꼴」): 계정 메뉴에 밝기 단추 셋(시스템 · 밝게 · 어둡게 - data-theme-pick,
// 눌림은 aria-pressed), 저장 키는 0.90 전 토글과 같은 fd-board-theme, 판은 스크립트가 맨 먼저(첫 그리기 전 - init · 상태 짓기보다 앞) 단다.
// 스크립트는 머리에 있고 화면 짓기(init)는 DOMContentLoaded 뒤다. palette 의 시스템 설정 덩이는 보드가 밝은 판을 고르면 비켜 가고(차트 슬롯이 밝은
// 값), 계정 화면(data-theme 없음)은 시스템 설정 그대로다.
// 결정(저장 값 · 시스템 · 바꿈)은 순수 시험(P.themeOf)과 그리기 시험이 잰다.
func TestBoardThemePick(t *testing.T) {
	doc := getBoard(t).Body.String()
	i := strings.Index(doc, `<details id="account-menu"`)
	j := strings.Index(doc[max(i, 0):], "</details>")
	if i < 0 || j < 0 {
		t.Fatal("계정 메뉴가 없다")
	}
	menu := doc[i : i+j]
	mustContain(t, menu, `<div class="themes" role="group" aria-labelledby="theme-name"><span id="theme-name">밝기</span>`+
		`<button type="button" data-theme-pick="system" aria-pressed="false">시스템</button>`+
		`<button type="button" data-theme-pick="light" aria-pressed="false">밝게</button>`+
		`<button type="button" data-theme-pick="dark" aria-pressed="false">어둡게</button></div>`, "계정 메뉴에 밝기 단추 셋이 없다")
	if n := strings.Count(doc, "data-theme-pick="); n != 3 {
		t.Errorf("밝기 단추 %d개 - 계정 메뉴의 셋뿐이어야 한다", n)
	}
	script := scriptOf(t, doc)
	mustContain(t, script, `var THEME_KEY = "fd-board-theme";`, "저장 키가 0.90 전 토글의 fd-board-theme 가 아니다")
	start, cols := strings.Index(script, "\n  var P = FDPure;\n"), strings.Index(script, "\n  var COLS = P.COLUMN_NAMES")
	if call := strings.Index(script, "\n  applyTheme();\n"); start < 0 || call < start || cols < call {
		t.Error("판을 스크립트 맨 앞(P 바로 뒤 · 상태 짓기와 init 앞)에서 달지 않는다 - 밝은 판이 어두운 판으로 한 번 깜빡인다")
	}
	// 스크립트는 머리에 있다 - 몸을 읽기 전에 돌아 판이 첫 그리기보다 먼저다(몸 끝 스크립트는 부하에서 파서가 쉬는 틈에 한 번 그려졌다). 화면 짓기는
	// 문서를 다 읽은 뒤다.
	if sc, hd, bd := strings.Index(doc, "<script>"), strings.Index(doc, "</head>"), strings.Index(doc, "<body>"); sc < 0 || hd < sc || bd < hd {
		t.Error("보드 스크립트가 머리(head) 안에 없다 - 몸 끝 스크립트는 판을 달기 전에 한 번 그려질 수 있다")
	}
	if !regexp.MustCompile(`\n  document\.addEventListener\("DOMContentLoaded", init\);[^\n]*\n\}\)\(\);\s*$`).MatchString(script) {
		t.Error("init 을 문서를 다 읽은 뒤(DOMContentLoaded)에 부르지 않는다 - 머리의 스크립트가 아직 없는 몸을 짓는다")
	}
	// 다른 탭에서 고른 판(storage - 같은 키, 저장소를 통째 지우면 key 가 null)도, 뒤로 · 앞으로 캐시에서 돌아올 때(pageshow persisted)도 이 탭이 따른다. 단추 값은 P.themeChoice 하나가 가른다.
	for _, c := range [][2]string{
		{"applyTheme", `document.documentElement.setAttribute("data-theme", P.themeOf(themePick, !!(themeSys && themeSys.matches)));`},
		{"setTheme", "var c = P.themeChoice(pick);\n    themePick = c === \"system\" ? null : c;"},
		{"setTheme", `if (themePick) localStorage.setItem(THEME_KEY, themePick); else localStorage.removeItem(THEME_KEY);`},
		{"storedTheme", `try { return localStorage.getItem(THEME_KEY); } catch (e) { return null; }`},
		{"init", "onMedia(themeSys, applyTheme);\n    window.addEventListener(\"storage\", function (e) {\n" +
			"      if (e.key === THEME_KEY || e.key === null) { themePick = storedTheme(); applyTheme(); }"},
		{"init", "window.addEventListener(\"pageshow\", function (e) {\n      if (e.persisted) { themePick = storedTheme(); applyTheme(); }"},
	} {
		if !strings.Contains(fnBody(t, script, c[0]), c[1]) {
			t.Errorf("%s 에 %s 가 없다", c[0], c[1])
		}
	}
	mustContain(t, script, "\n  var themePick = storedTheme();\n  applyTheme();\n", "판을 맨 앞에서 저장 값(storedTheme)으로 달지 않는다")
	mustContain(t, script, `var themeSys = window.matchMedia ? window.matchMedia("(prefers-color-scheme: light)") : null;`, "시스템 설정(밝음)을 읽지 않는다")
	mustContain(t, doc, `@media (prefers-color-scheme: dark) { :root:not([data-theme="light"]) {`, "palette 의 시스템 설정 덩이가 보드의 밝은 판을 덮는다")
	acct := body(t, adminFixture())
	if tag := regexp.MustCompile(`<html[^>]*>`).FindString(acct); tag == "" || strings.Contains(tag, "data-theme") || !strings.Contains(acct, `:root:not([data-theme="light"])`) {
		t.Errorf("계정 화면(%s)은 data-theme 없이 palette 의 시스템 설정을 따라야 한다", tag)
	}
}

// boardJSONKeys 는 칸반 · 카드 상세 · 화면 쓰기 · 결정 화면 · 갈래 관리 · 타임라인 응답이 실을 수 있는 JSON 키 전부다(빈 칸 없이 채운 표본을 직렬화한다).
func boardJSONKeys(t *testing.T) map[string]bool {
	t.Helper()
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	p := &board.Person{ID: "a", Login: "a", Name: "A", Disabled: true}
	brief := &model.ItemBrief{ItemRef: model.ItemRef{Project: "p", Item: "par"}, Title: "t", State: model.ItemOpen}
	yes := true
	card := service.KanbanCard{
		Card: board.Card{ID: "x", Decision: &board.Decision{Options: []board.Option{{Name: "A"}}, Judges: []board.Judge{{Who: "w"}}},
			ClosedAt: &at, Directives: board.Directives{Commits: []board.Commit{{SHA: "abc"}}}},
		People: board.People{Author: p, Assignee: p, Worker: &board.Worker{Account: p, SignalAt: &at, Dispatched: true}},
		Subproject: &service.KanbanAttach{SubprojectAttach: judge.SubprojectAttach{Branch: &judge.BranchRef{Kind: "subproject", Name: "w"},
			Pinned: true, Why: "pinned", Span: []judge.BranchRef{{}}, SpanMore: 1, PinLost: &judge.PinLost{Name: "o"}}, Text: "t", PinLostText: "t"},
		Family: &service.KanbanFamily{Parent: brief, Children: &model.ChildCount{Open: 1, Total: 2}},
		After: []service.KanbanAfter{{Project: "p", Item: "par", Title: "t", TitleTruncated: true, State: model.ItemOpen, Missing: true,
			OutOfScope: true}, {Job: "j"}, {SHA: "abc"}},
		Blocks:       &service.KanbanBlocks{Items: []model.ItemBrief{*brief}, Total: 2, Hidden: 1},
		LastJudgment: &service.KanbanJudgmentLine{ID: "j", Kind: model.JudgmentHandoff, Line: "l", At: at},
		Blocked:      &yes, TurnAt: &at, BackAt: &at, AtUnknown: true,
	}
	line := []service.BoardCardLine{{ID: "x", Title: "t", Column: board.ColumnRunning, At: at, Line: "l"}}
	media := []service.KanbanMedia{{Media: board.Media{Kind: "그림", State: board.MediaAtt, SHA: "s", Name: "n", Text: "t"}, Class: "image", Mime: "m", Size: 1}}
	card.Thumbs = media
	rel, zero := "", 0
	coord := &service.ProgressCoordinator{Rule: "r", Degraded: true, Accounts: []service.ProgressCoordAccount{{AccountID: "a", Account: p,
		Rung: 2, Name: "n", Subproject: "w", Sessions: []service.ProgressCoordSession{{Project: "p", LaunchRel: &rel}}}}}
	failures := service.Derived{Failures: []service.DerivedFailure{{Axis: "branch"}}}
	v := []any{
		service.KanbanView{BoardQueryView: service.BoardQueryView{Cards: []service.KanbanCard{card}, Derived: failures,
			Counts: map[string]int{service.CountBlocked: 1},
			Branches: &service.KanbanBranches{Branches: []service.KanbanBranch{{Text: "t", Coordinator: &zero}},
				Coordinators: []*service.ProgressCoordinator{coord}, ProjectCoordinator: &zero, Notes: []string{"n"}}},
			Glance:           &service.BoardGlance{Blocked: line, Running: line, Answered: line},
			SubprojectHealth: &service.KanbanHealth{Line: "l"}},
		service.KanbanItemView{Card: card, View: &board.View{}, Derived: failures, Route: coord,
			Item:      model.Item{Parent: &brief.ItemRef},
			Family:    &model.ItemFamily{Parent: brief, OutOfScope: 1, Children: []model.ItemBrief{*brief}, Truncated: true},
			Media:     media,
			Judgments: []service.KanbanJudgment{{Author: p, Media: media}}, Revisions: []service.KanbanRevision{{ItemRevision: model.ItemRevision{Changed: []string{"x"}}}}},
		service.HumanActResult{View: board.View{}}, service.AssignResult{}, service.ProjectViewResult{}, []board.Person{*p},
		service.ItemParentResult{After: &brief.ItemRef, FlattenedFrom: &brief.ItemRef},
		service.DecisionsView{Results: []service.DecisionRow{{JudgmentRow: service.JudgmentRow{Author: p, SupersededBy: "x",
			LinkedJudgment: service.LinkedJudgment{Cards: []service.LinkedCard{{}}}}}}, Authors: []service.DecisionAuthor{{Person: p}}, Derived: failures},
		service.SubprojectsBoardView{Subprojects: []service.SubprojectView{{}}, Members: []service.SubprojectMember{{}},
			Branches: &service.KanbanBranches{Branches: []service.KanbanBranch{{Coordinator: &zero}}}, Shadowed: []judge.SubprojectShadow{{}},
			Health: &service.SubprojectsBoardHealth{Texts: []string{"t"}, KanbanHealth: service.KanbanHealth{SubprojectHealth: service.SubprojectHealth{
				Items: []judge.Drift{{Subproject: "w", Fix: &judge.DriftFix{AfterLanding: true, Template: true}, Alt: &judge.DriftFix{}}}}}},
			History: []service.SubprojectHistoryRow{{AuthorLogin: "a", Machine: "m", SessionID: "s"}}, Derived: failures},
		service.SubprojectResult{Change: &service.SubprojectChange{}, Pinned: &service.SubprojectPinnedView{}, Base: service.SubprojectBase{Top: []string{"a"}}},
		service.ViewsView{Views: []service.ViewTab{{ViewRow: service.ViewRow{Unreadable: true, CanDelete: true}, Hidden: true}}, CanWrite: true},
		service.ViewResult{View: &service.ViewRow{}}, service.ViewPrefsResult{},
		service.TimelineView{Cards: []service.TimelineCard{{}}, Spans: []service.TimelineSpan{{End: &at}}, Points: []service.TimelinePoint{{
			JudgmentKind: model.JudgmentDecision, Act: "note", Items: []string{"x"}}}, Sessions: []service.TimelineSession{{}}, People: []board.Person{*p},
			Branches: &service.KanbanBranches{}, Derived: failures},
		service.DashboardView{Period: service.DashboardPeriod{DayStarts: []string{"2026-01-02"}}, Cards: []service.DashboardCard{{}},
			Tiles: []service.DashboardTile{{}}, Blocked: &service.DashboardBlocked{Cards: []service.BoardCardLine{{}}},
			Turns: &service.TurnLatency{Days: []service.TurnDay{{}}}, Landings: &service.DashboardLandings{Days: []int{0}},
			Judgments: &service.DashboardJudgments{Series: []string{"x"}, Days: [][]int{{0}}},
			Machines:  service.DashboardMachines{List: []service.DashboardMachine{{SignalAt: &at}}}, Subprojects: &service.DashboardSubprojects{},
			Branches: &service.KanbanBranches{}, Derived: failures},
	}
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var any0 any
	if err := json.Unmarshal(raw, &any0); err != nil {
		t.Fatal(err)
	}
	keys := map[string]bool{}
	var walk func(any)
	walk = func(x any) {
		switch x := x.(type) {
		case map[string]any:
			for k, v := range x {
				keys[k] = true
				walk(v)
			}
		case []any:
			for _, v := range x {
				walk(v)
			}
		}
	}
	walk(any0)
	return keys
}

// TestBoardChecklistFirstPass 는 Python 보드 기능 점검표의 1차 행마다 화면 표지와 데이터 칸이 있는지 잰다.
func TestBoardChecklistFirstPass(t *testing.T) { checkBoardRows(t, boardChecklist) }

// TestBoardChecklistSecondPass 는 점검표의 2차(화면 쓰기) 행을 같은 잣대로 잰다. 뒤 카드의 행은 여기 없다(설계의 점검표가 그 몫을 적는다).
func TestBoardChecklistSecondPass(t *testing.T) { checkBoardRows(t, boardChecklistSecond) }

// TestBoardChecklistThirdPass 는 점검표의 3차(결정 화면 · 미리보기 · 링크 · 커밋 링크) 행을 같은 잣대로 잰다.
func TestBoardChecklistThirdPass(t *testing.T) { checkBoardRows(t, boardChecklistThird) }

// TestBoardChecklistFourthPass 는 점검표의 4차(갈래 · 서브태스크 구조) 행을 같은 잣대로 잰다.
func TestBoardChecklistFourthPass(t *testing.T) { checkBoardRows(t, boardChecklistFourth) }

// TestBoardChecklistFifthPass 는 점검표의 5차(갈래 관리 화면) 행을 같은 잣대로 잰다.
func TestBoardChecklistFifthPass(t *testing.T) { checkBoardRows(t, boardChecklistFifth) }

// TestBoardChecklistSixthPass 는 점검표의 6차(표 보기 · 보기 탭 줄 · 폰 너비) 행을 같은 잣대로 잰다.
func TestBoardChecklistSixthPass(t *testing.T) { checkBoardRows(t, boardChecklistSixth) }

func checkBoardRows(t *testing.T, rows []boardRow) {
	t.Helper()
	doc := getBoard(t).Body.String()
	script := scriptOf(t, doc)
	keys := boardJSONKeys(t)
	for _, row := range rows {
		for _, m := range row.marks {
			if !strings.Contains(doc, m) {
				t.Errorf("[%s] 보드 문서에 표지 %s 가 없다", row.row, m)
			}
		}
		for _, f := range row.fields {
			if !keys[f] {
				t.Errorf("[%s] 서버 응답에 칸 %q 가 없다 - 화면이 읽는 이름과 데이터가 갈렸다", row.row, f)
			}
			if !regexp.MustCompile(`\.` + regexp.QuoteMeta(f) + `\b`).MatchString(script) {
				t.Errorf("[%s] 보드 스크립트가 칸 %q 를 안 읽는다", row.row, f)
			}
		}
	}
}

// viewQueryFixture 는 서버 거르기 키 표와 저장된 보기의 query 표다(JSON {keys, views: [{name, query}]}) - 서버가 보기 목록에 싣는 글을 같은 길(board.ParseViewSpec 의 정규
// 거르기 → board.Filter.Query, 프로젝트를 좌표로)로 짓는다. node 시험이 이 글을 화면 주소 → 칸반 질의로 돌려 같은 거르기인지 잰다(보기 ·
// 주소 · 질의 왕복이 서버 글에 묶인다 - 손으로 쓴 글이 서버와 갈라져도 초록이지 않게).
func viewQueryFixture(t *testing.T) []byte {
	t.Helper()
	type vq struct {
		Name  string          `json:"name"`
		Kind  string          `json:"kind"`
		Query string          `json:"query"`
		Spec  json.RawMessage `json:"spec"`
	}
	var out []vq
	for _, c := range []struct{ name, kind, spec string }{
		{"거르기 없는 전체 보기", "kanban", `{}`},
		{"내 차례", "kanban", `{"filter":{"turn":"mine"}}`},
		{"꼬리표 둘(OR)", "kanban", `{"filter":{"label":["bug","urgent"]}}`},
		{"꼬리표 하나 + 담당자 @me", "kanban", `{"filter":{"label":["@ops"],"assignee":["@me"]}}`},
		{"머리 칸 밖 키들", "kanban", `{"filter":{"column":["done","owner"],"author":["bob"],"parent":["@none"],"from":"2026-12-01T00:00:00Z"}}`},
		{"검색 둘 · 정규형(앞뒤 공백 · 탭)", "kanban", `{"filter":{"q":["  화면 & 봐 ","a\tb"]}}`},
		{"갈래 · 작업자 · 기기 + 내 차례", "kanban", `{"filter":{"branch":["subproject:web","share"],"worker":["@none"],"machine":["맥 북"],"turn":"mine"}}`},
		{"& = + 가 든 값", "kanban", `{"filter":{"label":["x&y=z+1"],"q":["50% off"]}}`},
		{"칸반 · 부모로 묶기", "kanban", `{"filter":{"label":["ui"]},"group":["parent"]}`},
		{"표 · 두 단계 묶기 · 열 · 내림 정렬", "table", `{"filter":{"label":["bug"],"turn":"mine"},"group":["assignee","label"],` +
			`"columns":["title","after","last_judgment"],"sort":{"key":"updated_at","desc":true}}`},
		{"표 · 기본 열 · 오름 정렬", "table", `{"filter":{"column":["waiting"]},"group":["parent"],"sort":{"key":"age","desc":false}}`},
		{"표 · 거르기 없음", "table", `{}`},
		{"타임라인 · 꼬리표 · 내 차례", "timeline", `{"filter":{"label":["ui"],"turn":"mine"}}`},
		{"타임라인 · 거르기 없음", "timeline", `{}`},
	} {
		spec, canon, err := board.ParseViewSpec([]byte(c.spec))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		f := spec.Filter
		f.Project = "p/1"
		out = append(out, vq{Name: c.name, Kind: c.kind, Query: f.Query(), Spec: canon})
	}
	// 검색 낱말의 서버 정규형(board.ParseFilterQuery 가 지은 값 - 화면 P.normalQ 가 같아야 저장한 바로 뒤 「바뀜」이 안 뜬다). 공백뿐인 낱말은
	// 서버가 거절한다(빈 글로 적는다 - 화면은 싣지 않는다).
	var qs [][2]string
	for _, raw := range []string{"  찾기 ", "a\tb\r\nc", "\u00a0넓은\u3000", "\u0085다음\u2028", "\ufeff안\ufeff", "\u200b폭\u200b", "\v\f둘",
		"\u1680\u2000\u200a\u202f\u205f끝\u2029", "   ", "\u00a0\u3000"} {
		norm := ""
		if f, err := board.ParseFilterQuery(url.Values{"project": {"p"}, "q": {raw}}); err == nil {
			norm = f.Q[0]
		}
		qs = append(qs, [2]string{raw, norm})
	}
	// 화면이 쓰는 키 표는 projects.json 과 같은 값이다(handlers_ui) - 화면 시험이 그 표로 주소 · 보기 spec 을 왕복한다.
	b, err := json.Marshal(struct {
		Keys    []string    `json:"keys"`
		Single  []string    `json:"single"`
		Columns []string    `json:"columns"`
		Groups  []string    `json:"groups"`
		Views   []vq        `json:"views"`
		Q       [][2]string `json:"q"`
	}{board.FilterKeys, board.FilterSingleKeys(), board.ViewColumnKeys, board.ViewGroupKeys, out, qs})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestBoardHandoffMaxMatchesTheServer 는 보드의 넘기기 상한(HANDOFF_MAX)이 서버의 요청 상한(service.HandoffCardsMax)과 같은지다 - 다르면
// 「모두 넘기기」가 상한 넘는 요청을 보내 400 으로 전부 거절된다.
func TestBoardHandoffMaxMatchesTheServer(t *testing.T) {
	want := "var HANDOFF_MAX = " + strconv.Itoa(service.HandoffCardsMax) + ";"
	if !strings.Contains(scriptOf(t, getBoard(t).Body.String()), want) {
		t.Fatalf("보드 스크립트에 %q 가 없다", want)
	}
}

// TestBoardPureJS 는 보드 스크립트의 순수 덩이(마크다운 · 거르기 · 사람 칸 · 갱신 물러남)를 node 로 돈다. node 가 없으면 건너뛴다.
func TestBoardPureJS(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node 가 없다 - 보드 스크립트의 순수 덩이 시험을 못 돌린다")
	}
	script := scriptOf(t, getBoard(t).Body.String())
	pureOf := func(script string) string {
		_, rest, ok := strings.Cut(script, `"fd:pure:start";`)
		pure, _, ok2 := strings.Cut(rest, `"fd:pure:end";`)
		if !ok || !ok2 {
			t.Fatal("보드 스크립트에 순수 덩이 표지 문장(fd:pure:start · fd:pure:end)이 없다")
		}
		return pure
	}
	pure := pureOf(script)
	enPure := pureOf(scriptOf(t, getBoard(t, WithLang(lang.English)).Body.String())) // 영어 화면의 최종 표시값을 잰다
	for _, bad := range []string{"document", "window", "location", "localStorage", "fetch("} {
		if strings.Contains(pure, bad) {
			t.Fatalf("순수 덩이가 %s 를 안다 - 문서 없이 돌아야 한다", bad)
		}
	}
	dir := t.TempDir()
	file, whole, enFile := filepath.Join(dir, "pure.js"), filepath.Join(dir, "script.js"), filepath.Join(dir, "pure_en.js")
	if err := os.WriteFile(file, []byte(pure), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(enFile, []byte(enPure), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(whole, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	queries := filepath.Join(dir, "view_queries.json")
	if err := os.WriteFile(queries, viewQueryFixture(t), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, filepath.Join("testdata", "board_pure_test.js"), file, whole, queries, enFile).CombinedOutput()
	if err != nil {
		t.Fatalf("보드 순수 덩이 시험이 실패했다(%v):\n%s", err, out)
	}
	if !regexp.MustCompile(`(?m)^OK [1-9]\d*$`).Match(out) {
		t.Fatalf("보드 순수 덩이 시험 출력에 OK 줄이 없다:\n%s", out)
	}
	t.Logf("%s", strings.TrimSpace(string(out)))
}

// TestBoardDrawJS 는 보드 스크립트 전체를 가짜 문서(testdata/board_dom.js) 위에서 node 로 돌려 그리는 함수가 지은 나무(꼴 · 클래스 · 글 · aria ·
// 누름)를 단정한다(testdata/board_draw_test.js). 순수 덩이 시험과 같은 길이다 - 렌더한 문서(한국어 · 영어)를 파일로 쓰고 넘긴다. node 가 없으면 건너뛴다.
func TestBoardDrawJS(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node 가 없다 - 보드 그리기 시험을 못 돌린다")
	}
	dir := t.TempDir()
	write := func(name, s string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ko, en := getBoard(t).Body.String(), getBoard(t, WithLang(lang.English)).Body.String()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute) // 그리기가 멎으면(끝없는 되풀이) 패키지 시한 대신 여기서 끊는다
	defer cancel()
	out, err := exec.CommandContext(ctx, node, filepath.Join("testdata", "board_draw_test.js"),
		write("page.html", ko), write("script.js", scriptOf(t, ko)), write("page_en.html", en), write("script_en.js", scriptOf(t, en))).CombinedOutput()
	if err != nil {
		t.Fatalf("보드 그리기 시험이 실패했다(%v):\n%s", err, out)
	}
	if !regexp.MustCompile(`(?m)^OK [1-9]\d*$`).Match(out) {
		t.Fatalf("보드 그리기 시험 출력에 OK 줄이 없다:\n%s", out)
	}
	t.Logf("%s", strings.TrimSpace(string(out)))
}

// TestBoardMineViewEnglish 는 영어 화면(FD_LANG=en)의 내 차례 화면이다: 문서 글(띠 · 띠 이름 · 표 머리 · 판 이름 · 빈 글)이 줄째 영어이고(앞 조각
// 규칙이 먼저 맞아 반쪽 줄로 되돌아가지 않는다), 스크립트가 짓는 글(상태 칸 · 기다림 칸 · 다음 행동 · 열기 · 아래 판의 모름 줄 · 외 N장)의 리터럴에
// 한글이 남지 않는다. 대기(열 - Queued)와 기다림(행의 기다린 길이 - Waiting)은 다른 말이다.
func TestBoardMineViewEnglish(t *testing.T) {
	en := getBoard(t, WithLang(lang.English)).Body.String()
	for _, want := range []string{
		`<nav id="strip" class="strip kanban-view" aria-label="Status">`,
		`data-strip="mine" aria-pressed="false">My turn <b></b>`, `data-strip="blocked">Blocked <b></b>`, `data-strip="running" aria-pressed="false">Running <b></b>`,
		`data-strip="waiting" aria-pressed="false">Queued <b></b>`, `data-strip="done" aria-pressed="false">Done <b></b>`,
		`<span>Waiting</span><span>To do</span><span>Card</span><span>Next</span>`, `<ol id="mine-rows" aria-label="My turn"></ol>`,
		`<span>Nothing is your turn now</span>`, `<h2>Claude is working on <span class="n"></span></h2>`, `<h2>Blocked · just done <span class="n"></span></h2>`,
	} {
		if !strings.Contains(en, want) {
			t.Errorf("영어 화면에 %s 가 없다", want)
		}
	}
	for _, block := range [][2]string{{`<nav id="strip"`, "</nav>"}, {`<div id="mine-view"`, `<section class="col"`}} {
		i := strings.Index(en, block[0])
		if j := strings.Index(en[i:], block[1]); i < 0 || j < 0 || lang.HasHangul(en[i:i+j]) {
			t.Errorf("영어 화면의 %s 덩이에 한글이 남았다", block[0])
		}
	}
	script := scriptOf(t, en)
	lit := regexp.MustCompile(`"(?:[^"\\\n]|\\.)*"`)
	for _, fn := range []string{"slotOf", "ownerFirst", "waitCell", "nextAction", "rowView", "glancePanels", "rowEl", "fillWait", "miniEl",
		"rowPickBtn", "rowPickEl", "rowChoose", "rowPickView", "confirmLine", "choseText"} {
		for _, l := range lit.FindAllString(fnBody(t, script, fn), -1) {
			if lang.HasHangul(l) {
				t.Errorf("영어 화면의 %s 가 한국어 글 %s 를 짓는다 - 언어 표(jsCatalog)에 리터럴 통째로 더한다", fn, l)
			}
		}
	}
	for _, want := range []string{`{ t: "Working", cls: "run" }`, `unit: "just now"`, `"Open: " + c.title`, `"Recommended: " + d.recommended`, `nOf("N options, pick one", n)`,
		`nOf("+N more", owner.length - 1)`, `nOf("+N more", more)`, `blocked: "Blocked: unknown - could not read (see the failure line above)"`} {
		if !strings.Contains(script, want) {
			t.Errorf("영어 화면 스크립트에 %s 가 없다", want)
		}
	}
}

// TestBoardAllColumnsCards 는 전체 칸반 카드 · 폰 열 탭이다(board-rd-08): 카드에서 지운 것(작성 · 담당 줄, 작업자 넷 칸 줄, 차례 · 선택 수 · 첨부 수 ·
// 선점됨 칩, 원시 꼬리표, id · 시각)이 돌아오지 않고, 사람 차례 열의 옛 소제목이 없으며, 폰(≤ 900px)은 열을 가로로 흘리지 않고 띠로 고른 한 열만
// 보인다(사람 차례 띠는 폰에서만). 영어 화면에서 새 순수 함수 · 카드 그리기의 리터럴에 한글이 없다.
func TestBoardAllColumnsCards(t *testing.T) {
	doc := getBoard(t).Body.String()
	script := scriptOf(t, doc)
	for _, gone := range []string{"function peopleRow", "function workerRow", "function turnText", "할 일 (담당자 차례)", "돌아간 것 (조정자 차례)",
		"작업자를 띄운 세션:", "owner-line"} {
		if strings.Contains(doc, gone) {
			t.Errorf("전체 칸반의 옛 꼴 %q 이 남았다", gone)
		}
	}
	card := fnBody(t, script, "cardEl")
	for _, gone := range []string{`"선점됨"`, `"선택 "`, `"추천: "`, `"그림 "`, `"영상 "`, `"파일 "`, "c.labels", `"meta"`, "fmtAt(", "c.summary", "P.turnText("} {
		if strings.Contains(card, gone) {
			t.Errorf("칸반 카드가 %s 를 다시 그린다 - 그림은 P.cardView 하나다", gone)
		}
	}
	if !strings.Contains(doc, `.strip button[data-strip="owner"] { display: none; }`) {
		t.Error("사람 차례 띠가 데스크톱에서도 보인다 - 데스크톱은 열 넷이 다 보인다")
	}
	// 폰 문턱은 하나다: 스크립트의 P.PHONE_MAX(끌기 · 열 탭 판정 - matchMedia)와 CSS 의 폰 칸반 @media 가 같은 수다.
	m := regexp.MustCompile(`var PHONE_MAX = (\d+);`).FindStringSubmatch(script)
	if m == nil {
		t.Fatal("스크립트에 폰 문턱 PHONE_MAX 가 없다")
	}
	if !strings.Contains(script, `window.matchMedia("(max-width: " + P.PHONE_MAX + "px)")`) || strings.Contains(script, `"(max-width: 900px)"`) {
		t.Error("폰 판정이 P.PHONE_MAX 로 matchMedia 를 짓지 않는다 - 문턱을 따로 적었다")
	}
	if !strings.Contains(script, "onMedia(phone, onPhone);") || !strings.Contains(fnBody(t, script, "onMedia"), `mq.addEventListener("change", f)`) {
		t.Error("폰 문턱을 넘나들 때(창 크기 · 회전) 칸반을 다시 그리지 않는다 - 끌기 여부가 옛 값으로 남는다")
	}
	i := strings.Index(doc, "@media (max-width: "+m[1]+"px) {\n")
	if i < 0 {
		t.Fatalf("폰 칸반 규칙(@media max-width %spx - PHONE_MAX)이 없다", m[1])
	}
	phone := doc[i : i+strings.Index(doc[i:], "\n}\n")]
	for _, want := range []string{"main.board > section.col:not(.on) { display: none; }", `.strip button[data-strip="owner"] { display: flex; }`,
		".strip { flex-wrap: wrap; overflow-x: visible; }"} {
		if !strings.Contains(phone, want) {
			t.Errorf("폰 칸반 규칙에 %s 가 없다 - 띠가 열 탭이어야 한다(한 번에 한 열, 탭 여섯이 다 보인다)", want)
		}
	}
	// 숨은 화면 읽기 글(기다림)은 P.cardWhen 의 sr 그대로 · 끝남 카드는 가족 칩(P.cardView 의 family)을 그린다 · 폰 열 탭은 P.stripPress 로.
	if !strings.Contains(fnBody(t, script, "whenEl"), `w.sr ? [el("span", "vh", w.sr), w.t] : w.t`) {
		t.Error("카드 때의 숨은 화면 읽기 글(기다림)을 그리지 않는다")
	}
	if !strings.Contains(card, "chipsEl(v.family)") {
		t.Error("끝남 카드가 가족 칩(후속 N개 열림)을 그리지 않는다")
	}
	pick := fnBody(t, script, "stripPick")
	for _, want := range []string{"P.stripPress(key, S, S.phone)", "if (a.tab !== null) applyTab(", "S.phoneCol = a.phoneCol;"} {
		if !strings.Contains(pick, want) {
			t.Errorf("띠 누름이 %s 를 하지 않는다 - 폰 열 탭은 열만 바꾸고 거르기를 둔다", want)
		}
	}
	for _, fn := range []string{"refilter", "adoptAddress"} {
		if b := fnBody(t, script, fn); !strings.Contains(b, "resetStripCols();") || strings.Contains(b, "S.stripCol = \"\"") {
			t.Errorf("%s 가 띠 열을 P.stripReset 으로 맞추지 않는다 - 거르기가 바뀌어도 폰의 고른 열은 남는다", fn)
		}
	}
	if strings.Contains(phone, "scroll-snap") {
		t.Error("폰 칸반이 열을 가로로 흘린다(scroll-snap) - 띠가 곧 열 탭이다")
	}
	for _, want := range []string{".tile .dimg { width: 32px; height: 32px; flex: none; }", ".dempty .dimg { width: 320px; max-width: 80%; aspect-ratio: 4 / 3; }"} {
		if !strings.Contains(doc, want) {
			t.Errorf("그림 표시 크기 %s 가 없다 - 2배 그림(타일 64px · 빈 그림 640×480)을 반으로 그린다", want)
		}
	}

	en := getBoard(t, WithLang(lang.English)).Body.String()
	if !strings.Contains(en, `data-strip="owner" aria-pressed="false">Human turn <b></b>`) {
		t.Error("영어 화면의 사람 차례 띠가 Human turn 이 아니다")
	}
	enScript := scriptOf(t, en)
	lit := regexp.MustCompile(`"(?:[^"\\\n]|\\.)*"`)
	for _, fn := range []string{"cardView", "cardWhen", "assigneeNote", "cardChips", "labelChip", "childText", "colOn", "cardEl", "whenEl", "actEls", "backFold"} {
		for _, l := range lit.FindAllString(fnBody(t, enScript, fn), -1) {
			if lang.HasHangul(l) {
				t.Errorf("영어 화면의 %s 가 한국어 글 %s 를 짓는다 - 언어 표(jsCatalog)에 리터럴 통째로 더한다", fn, l)
			}
		}
	}
}

// TestBoardDashboardPlain 은 대시보드 글 정리다(board-rd-10): 늘 보이던 해명(보기로 저장 안 함 줄 · 기간 글)이 없고, 질의는 차례 쌍을 빼며(늘 프로젝트
// 전체), 응답 시간은 답이 없으면 한 줄 · 넷째 판은 볼 것이 있을 때만 그린다. 영어 화면에서 작업 줄 · 단위 표 · 대시보드 새 글의 리터럴에 한글이 없다.
func TestBoardDashboardPlain(t *testing.T) {
	doc := getBoard(t).Body.String()
	script := scriptOf(t, doc)
	for _, gone := range []string{"DASH_NO_SAVE", `id="dwin"`, `$("dwin")`, "날마다 랜딩", "p50 · p90)", "전체 p50", "~ 지금 · 날 경계", "P.emptyFixes(", `"전체 보기", function () { setMine(false); }`} {
		if strings.Contains(doc, gone) {
			t.Errorf("대시보드의 옛 글 · 칸 %q 이 남았다", gone)
		}
	}
	for fn, want := range map[string]string{
		"statsQuery": `filterPairs(s, true).filter(function (kv) { return kv[0] !== "turn"; })`,
		"workLine":   `nOf("신호 끊김 · N", since(w.signal_at, now))`, // 넷째 판 조건 · 답 없는 응답 시간 · 끝낸 일 줄은 그리기 시험이 잰다
	} {
		if !strings.Contains(fnBody(t, script, fn), want) {
			t.Errorf("%s 에 %s 가 없다", fn, want)
		}
	}
	// 단위 글은 표(UNIT) 하나다 - 길이를 짓는 함수가 단위 리터럴을 따로 쓰지 않는다
	unitLit := regexp.MustCompile(`"(초|분|시간|일| 전)"`)
	for _, fn := range []string{"ago", "since", "spanText", "dashDayOptions", "durUnit", "durText", "staleGroups", "dashResetBtn"} {
		if l := unitLit.FindString(fnBody(t, script, fn)); l != "" {
			t.Errorf("%s 가 단위 리터럴 %s 를 따로 쓴다 - UNIT 표를 읽는다", fn, l)
		}
	}
	if !strings.Contains(script, `var UNIT = { s: "초", m: "분", h: "시간", d: "일", ago: " 전" };`) {
		t.Error("단위 표 UNIT 이 없다")
	}
	enScript := scriptOf(t, getBoard(t, WithLang(lang.English)).Body.String())
	lit := regexp.MustCompile(`"(?:[^"\\\n]|\\.)*"`)
	for _, fn := range []string{"workLine", "since", "ago", "durUnit", "durText", "turnLine", "turnChart", "landingChart"} {
		for _, l := range lit.FindAllString(fnBody(t, enScript, fn), -1) {
			if lang.HasHangul(l) {
				t.Errorf("영어 화면의 %s 가 한국어 글 %s 를 짓는다 - 언어 표(jsCatalog)에 리터럴 통째로 더한다", fn, l)
			}
		}
	}
	for _, want := range []string{`var UNIT = { s: "s", m: "m", h: "h", d: "d", ago: " ago" };`, `var TURN_NAMES = { p50: "Typical", p90: "Slow" };`,
		`var TURN_NONE = "No answers yet";`} {
		if !strings.Contains(enScript, want) {
			t.Errorf("영어 화면 스크립트에 %s 가 없다", want)
		}
	}
}

// TestBoardImagesAreDoubleDensity 는 실린 대시보드 그림이 판마다 2배 밀도인지다: 타일 넷은 64×64(css 32px), 빈 그림은 640×480(css 320×240) -
// 밝은 판 그림(<이름>.light.png)도 어두운 판 짝과 같은 크기다(판을 바꿔도 자리가 안 움직인다).
func TestBoardImagesAreDoubleDensity(t *testing.T) {
	want := map[string][2]int{"tile-open": {64, 64}, "tile-running": {64, 64}, "tile-human": {64, 64}, "tile-blocked": {64, 64}, "empty": {640, 480}}
	for name, wh := range want {
		for _, th := range boardImageThemes {
			f, err := files.Open(BoardImageDir + "/" + name + th + ".png")
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := png.DecodeConfig(f)
			f.Close()
			if err != nil {
				t.Fatalf("%s%s: %v", name, th, err)
			}
			if cfg.Width != wh[0] || cfg.Height != wh[1] {
				t.Errorf("%s%s.png = %d×%d, 바라는 것 %d×%d", name, th, cfg.Width, cfg.Height, wh[0], wh[1])
			}
		}
	}
}

// TestBoardOpsPlain 은 운영 화면 진행 · 결정 기록이 출발표 판 꼴이고 해명 문장 · 빈 지표를 늘어놓지 않는지다: 지운 글이 없고, 곁 절은 P.opsShown 으로
// 그리며(비면 안 그림 · 못 읽으면 한 줄), 판단 줄 셋(결정 기록 · 판단 목록 · 막힘 · 물음)이 judgmentRowEl 하나를 쓰고, 결정 거르기는 검색만 밖에 두고
// 나머지 칸을 메뉴에 접는다(칸은 그대로 있다). 영어 화면에서 새 순수 함수가 한국어 글을 짓지 않는다.
func TestBoardOpsPlain(t *testing.T) {
	doc := getBoard(t).Body.String()
	script := scriptOf(t, doc)
	for _, gone := range []string{"창은 표시 구간이지 생존 판정이 아니다", "경로 축에서 아무도 안 막는다): ", "분포 0 이 아니라 기록 0 이다",
		"확인 안 된 끝난 잡이 없다", "보관된 스냅숏이 없다", "비우면 최근 handoff", "최근 handoff · decision", `"표면 " + (r.via || "모름")`,
		"function decisionRowEl", "chip(r.Kind)", "이 축은 지금 관측되지 않는다", `h2("막힘 · 요청")`} {
		if strings.Contains(doc, gone) {
			t.Errorf("운영 화면의 옛 글 · 꼴 %q 이 남았다", gone)
		}
	}
	// 판 차례(막힘 · 물음이 맨 위) · 판 머리 h2 · 판단 줄 꼴은 그리기 시험(TestBoardDrawJS)이 그린 나무로 잰다. CSS(.gpanel h2)와 짝은 점검표가 잰다.
	if !strings.Contains(fnBody(t, script, "sessLine"), "P.kindText(f.note.kind)") {
		t.Error("sessLine 에 P.kindText(f.note.kind) 가 없다")
	}
	dp := fnBody(t, script, "drawProgress")
	for _, axis := range []string{"v.footless", "v.held", "rj.evals", "v.jobs", "sn.rows"} {
		if !strings.Contains(dp, "P.opsShown("+axis) && !strings.Contains(dp, "P.opsShown(rj === null ? null : "+axis) &&
			!strings.Contains(dp, "P.opsShown(sn === null ? null : "+axis) {
			t.Errorf("곁 절 %s 를 P.opsShown 으로 가르지 않는다", axis)
		}
	}
	at := strings.Index(doc, `<details id="dfilter-menu" class="menu">`)
	if at < 0 {
		t.Fatal("결정 거르기 메뉴가 없다")
	}
	menu := doc[at : at+strings.Index(doc[at:], `</details>`)]
	for _, id := range []string{`id="dcard"`, `id="dauthor"`, `id="dfrom"`, `id="dto"`, `id="dclear"`} {
		if !strings.Contains(menu, id) {
			t.Errorf("결정 거르기 메뉴에 %s 가 없다", id)
		}
	}
	if strings.Contains(menu, `id="dq"`) {
		t.Error("결정 검색 칸이 메뉴 안에 접혔다 - 검색은 밖에 보인다")
	}
	enScript := scriptOf(t, getBoard(t, WithLang(lang.English)).Body.String())
	lit := regexp.MustCompile(`"(?:[^"\\\n]|\\.)*"`)
	for _, fn := range []string{"judgmentSlot", "judgmentView", "healthParts", "outsideSessionsLine"} {
		for _, l := range lit.FindAllString(fnBody(t, enScript, fn), -1) {
			if lang.HasHangul(l) {
				t.Errorf("영어 화면의 %s 가 한국어 글 %s 를 짓는다 - 언어 표(jsCatalog)에 리터럴 통째로 더한다", fn, l)
			}
		}
	}
}

// TestBoardOpsTimelineSubsPlain 은 운영 화면 타임라인 · 갈래(board-rd-12)를 잰다: 그리는 방식의 해명 · 수 줄 · 빈 절 글이 없고, 둘 다 진행 화면과
// 같은 판(panelEl) 하나를 쓰며, 개정 0 이면 이력 판을 안 그리고(P.subHistoryShown), 새 순수 글은 영어 화면에서 한글이 없다.
func TestBoardOpsTimelineSubsPlain(t *testing.T) {
	doc := getBoard(t).Body.String()
	script := scriptOf(t, doc)
	for _, gone := range []string{"줄을 짓지 않았다", `" 줄 " + g.rows.length`, "구성원 누구나 고친다", "정의가 없다 - 이 프로젝트의 카드는",
		`emptyLine("개정이 없다.")`, "ack 는 범위를 안 바꿔 되돌릴 앞 값이 없다.\")", "명부(커밋한 파일)가 정본이다", `h2("갈래 - "`, `h2("서브 프로젝트 ("`,
		"function subsSummary", `el("strong", "", "이 자리의 점 "`,
		// board-rd-13: 남은 해명 글 - 빈 타임라인의 「위 줄」 가리킴, ack 이력 줄의 해명, 조정 세션 줄 밑의 후보 범위 안내
		"(위 줄: 빼거나 못 읽은 것)", "범위는 그대로, 그때 기본 브랜치", "받는 곳은 모든 기기의 세션에서 고른다"} {
		if strings.Contains(doc, gone) {
			t.Errorf("타임라인 · 갈래의 옛 글 · 꼴 %q 이 남았다", gone)
		}
	}
	// 판 꼴(이름 · 수 · 줄 · 빈 줄 글 · 이력 판의 조건)은 그리기 시험(TestBoardDrawJS)이 그린 나무로 잰다.
	if strings.Contains(fnBody(t, script, "drawSubs"), "h2(") {
		t.Error("갈래 화면이 아직 h2 절 머리를 쓴다 - 판(panelEl) 머리로 옮긴다")
	}
	enScript := scriptOf(t, getBoard(t, WithLang(lang.English)).Body.String())
	lit := regexp.MustCompile(`"(?:[^"\\\n]|\\.)*"`)
	for _, fn := range []string{"timelineNotes", "subsHead"} {
		for _, l := range lit.FindAllString(fnBody(t, enScript, fn), -1) {
			if lang.HasHangul(l) {
				t.Errorf("영어 화면의 %s 가 한국어 글 %s 를 짓는다 - 언어 표(jsCatalog)에 리터럴 통째로 더한다", fn, l)
			}
		}
	}
}

// codeLiterals 는 스크립트의 문자열 리터럴(큰따옴표 · 홑따옴표 · 백틱) 중 주석(//) 밖의 것이다 - 화면에 글을 올리는 길은 이 리터럴과 서버
// 값뿐이다. 줄마다 따옴표 안팎을 따라가며, 따옴표 밖의 // 를 만나면 그 줄의 나머지를 주석으로 본다. 언어 표(jsCatalog)는 큰따옴표 꼴로 적지만
// 번역(lang.jsLiteral)은 세 꼴을 다 옮기므로, 어느 꼴이든 한글이 남으면 영어 화면에 한글이 뜬다.
func codeLiterals(script string) []string {
	var out []string
	for _, ln := range strings.Split(script, "\n") {
		var q byte
		start := 0
	scan:
		for i := 0; i < len(ln); i++ {
			c := ln[i]
			switch {
			case q != 0 && c == '\\':
				i++
			case q != 0 && c == q:
				out = append(out, ln[start:i+1])
				q = 0
			case q != 0:
			case c == '"' || c == '\'' || c == '`':
				q, start = c, i
			case strings.HasPrefix(ln[i:], "//"):
				break scan
			}
		}
	}
	return out
}

// TestBoardHeadIsEnglish 는 영어 화면(FD_LANG=en)의 최종 글에 한글이 없는지다(board-rd-13). 셋을 잰다:
//  1. 머리 · 메뉴 넷(운영 · 계정 · 보기 · 거르기 · 표 칸) · 상태 띠 · 서랍 고정 덩이의 보이는 글과 속성(계획의 단정 - 덩이를 지목한다),
//  2. 문서 전체의 보이는 글 · 보이는 속성(텍스트 노드 · placeholder · title · aria-label · alt),
//  3. 영어 스크립트의 주석 밖 문자열 리터럴 전부 - 스크립트가 화면에 올리는 글의 원천 전수다(순수 함수 몇 개가 아니다).
//
// 그리고 대표 최종 글(머리 · 메뉴 · 띠 · 서랍 · 결정 기록 거르기 · 표 칸 · 상태 글 틀)이 영어 꼴 그대로인지 본다. 표가 「없음」을
// 먼저 먹어 「Then by none」이 되던 반쪽 줄처럼, 한글은 없어도 틀린 꼴은 이 단정이 잡는다.
func TestBoardHeadIsEnglish(t *testing.T) {
	en := getBoard(t, WithLang(lang.English)).Body.String()
	if !strings.Contains(en, `<html lang="en"`) {
		t.Fatal("영어 문서가 아니다")
	}
	for _, block := range [][2]string{{`<header class="top">`, "</header>"}, {`<div id="tools"`, `<div id="sent"`},
		{`<details id="dfilter-menu"`, "</details>"}, {`<div id="detail"`, `<div id="detail-dim">`}} {
		i := strings.Index(en, block[0])
		j := -1
		if i >= 0 {
			j = strings.Index(en[i:], block[1])
		}
		if i < 0 || j < 0 {
			t.Errorf("영어 문서에 %s 덩이가 없다", block[0])
			continue
		}
		for _, line := range visibleLines(en[i : i+j]) {
			if lang.HasHangul(line) {
				t.Errorf("영어 화면의 %s 덩이에 한글이 남았다 - internal/lang/catalog.go 에 넣어라: %q", block[0], line)
			}
		}
	}
	for _, line := range visibleLines(en) {
		if lang.HasHangul(line) {
			t.Errorf("영어 화면 문서에 한글이 남았다 - internal/lang/catalog.go 에 넣어라: %q", line)
		}
	}
	script := scriptOf(t, en)
	lits := codeLiterals(script)
	if len(lits) < 1000 {
		t.Fatalf("스크립트 리터럴 %d개 - 스크립트를 못 읽었다", len(lits))
	}
	for _, l := range lits {
		if lang.HasHangul(l) {
			t.Errorf("영어 화면 스크립트가 한국어 글 %s 를 짓는다 - 언어 표(jsCatalog)에 리터럴 통째로 더한다", l)
		}
	}
	for _, want := range []string{
		`<h1 class="vh">flightdeck board</h1>`, `<select id="project" aria-label="Project"></select>`, `<span class="pages" role="group" aria-label="Screens">`,
		`data-page="table" aria-pressed="false">Table</button>`, `data-page="dashboard" aria-pressed="false">Dashboard</button>`,
		`title="Searches title · id · summary · commits · labels · to-dos"`,
		`<summary>Ops<span id="ops-name"></span></summary>`, `data-page="timeline" aria-pressed="false">Timeline</button>`,
		`data-page="progress" aria-pressed="false">Progress</button>`, `data-page="decisions" aria-pressed="false">Decision log</button>`,
		`data-page="subprojects" aria-pressed="false">Branches</button>`, `<summary>Account</summary>`, `<button type="submit">Log out</button>`,
		`<span id="theme-name">Theme</span><button type="button" data-theme-pick="system" aria-pressed="false">System</button>` +
			`<button type="button" data-theme-pick="light" aria-pressed="false">Light</button><button type="button" data-theme-pick="dark" aria-pressed="false">Dark</button>`,
		`<nav id="strip" class="strip kanban-view" aria-label="Status">`, `<summary>View<span id="view-name"></span></summary>`,
		`<option value="">All labels</option>`, `<option value="branch">Group by branch</option>`, `<option value="parent">Group by parent</option>`,
		`<option value="">No second grouping</option>`, `<label>From <input id="dfrom" type="date"></label>`, `<label>To <input id="dto" type="date"></label>`,
		`<h2>Decisions <span id="dsummary" class="n"></span></h2>`, `aria-label="Card details"`, `<button id="detail-close" type="button">Close</button>`,
		`var UNIT = { s: "s", m: "m", h: "h", d: "d", ago: " ago" };`, `nOf("Read failed Nx", s.fails) + " - " + nOf("retrying in N", sec + UNIT.s)`,
		`"Live updates lost - " + nOf("polling every N", sec + UNIT.s)`, `nOf("Work machines (by signal, stale after N)", (m.threshold_s || 0) + UNIT.s)`,
		`nOf("Default period (N · now)", P.spanText(P.TL_SPAN))`, `nOf("Default period (N)", P.DASH_DAYS_DEFAULT + P.UNIT.d)`,
		`var PAGE_NAMES = { kanban: "Board", table: "Table", timeline: "Timeline", dashboard: "Dashboard", progress: "Progress", decisions: "Decision log", subprojects: "Branch definitions" };`,
	} {
		if !strings.Contains(en, want) {
			t.Errorf("영어 화면에 %s 가 없다", want)
		}
	}
	if strings.Contains(en, "Then by none") {
		t.Error("「둘째 묶기 없음」이 「Then by none」으로 반쪽 옮겨졌다 - 「없음」 규칙보다 앞에 둔다")
	}
}

// TestAccountScreensKeepBoardWordsOff 는 계정 화면 원본(관리 · 프로젝트 지우기)의 영어가 보드 낱말 표(lang 의 boardCatalog)를 타지 않고 계정 화면 표
// (screenCatalog)의 뜻으로 옮겨지는지다(board-rd-13 리뷰): 관리 화면의 「갈래」는 서브 프로젝트이고 보드의 「Branches」가 아니다.
func TestAccountScreensKeepBoardWordsOff(t *testing.T) {
	for file, want := range map[string][]string{
		"admin.gohtml":          {`<tr><th>Project</th><th>Display</th><th>Subprojects</th><th>Archive</th><th>Remove</th></tr>`, `">Manage subprojects</a></td>`},
		"remove_project.gohtml": {`<tr><th>Table</th><th>Rows</th></tr>`},
	} {
		raw, err := files.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		en := string(lang.English.HTML(raw))
		for _, w := range want {
			if !strings.Contains(en, w) {
				t.Errorf("영어 %s 에 %s 가 없다 - 계정 화면 표의 뜻으로 안 옮겨졌다", file, w)
			}
		}
		if strings.Contains(en, "Branches") {
			t.Errorf("영어 %s 에 보드 낱말 「Branches」가 샜다", file)
		}
	}
}
