package main

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// 서브 프로젝트 낡음의 CLI 표면을 잰다: 칠 명령의 실제 파서 왕복, ls 블록 · 쓰기 뒤 「남은 낡음」 · doctor 줄 · 조정 세션 배너 꼬리,
// 그리고 고정물(옛 서버의 칸 없음 · 실제 text/plain 404 · 오프라인 캐시 · POST 성공 뒤 GET 실패).

// shellWords 는 명령 한 줄을 진짜 셸로 나눈다(사람이 그 줄을 붙여 넣을 때와 같은 나눔).
func shellWords(t *testing.T, cmd string) []string {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("셸이 없다 - 붙여 넣기 나눔을 잴 수 없다")
	}
	out, err := exec.Command("sh", "-c", "printf '%s\\0' "+strings.TrimPrefix(cmd, "fd ")).Output()
	if err != nil {
		t.Fatalf("셸이 명령을 못 나눴다(%v): %s", err, cmd)
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
}

// 칠 명령(DriftFix.Command)은 셸로 나눠 실제 쓰기 파서(parseSubWrite)에 넣으면 같은 이름 · 범위 · 기대 개정 · 사유 · 프로젝트로
// 돌아온다 - 공백 · 작은따옴표 · 콜론 · 한글 경로와 프로젝트 이름까지. `-` 로 시작하는 경로는 따옴표로도 못 막는다(파서가 깃발로
// 읽는다) - 그래서 판정은 그런 범위의 명령을 틀로 내린다.
func TestDriftFixCommandRoundTripsThroughTheParser(t *testing.T) {
	for _, f := range []judge.DriftFix{
		{Op: model.SubprojectSet, Project: "p q", Name: "board", Rev: 7, Reason: "board 를 web/board 로 옮김 'x'",
			Paths: []string{"web/board", "my dir/x", "it's", ":(top)a", "한글/경로", "a=b"}},
		{Op: model.SubprojectSet, Project: "p", Name: "웹 앱", Rev: 1, Reason: "r", Paths: []string{"web"}},
		{Op: model.SubprojectRm, Project: "p", Name: "a'b", Rev: 3, Reason: "지운다"},
		{Op: model.SubprojectAck, Project: "한글", Reason: judge.DriftAckReason},
	} {
		cmd := f.Command()
		w := shellWords(t, cmd)
		if len(w) < 3 || !slices.Equal(w[:3], []string{"project", "sub", f.Op}) {
			t.Fatalf("머리가 다르다: %q", w)
		}
		got, why, ok := parseSubWrite(f.Op, w[3:])
		if !ok {
			t.Fatalf("파서가 거절했다(%s): %s", why, cmd)
		}
		var rev *int64
		if f.Op != model.SubprojectAck {
			rev = &f.Rev
		}
		if got.req.Name != f.Name || !slices.Equal(got.req.Paths, f.Paths) || got.req.Reason != f.Reason || got.project != f.Project ||
			(rev == nil) != (got.req.ExpectedRev == nil) || (rev != nil && *rev != *got.req.ExpectedRev) {
			t.Errorf("왕복이 어긋났다:\n명령 %s\n받음 %+v · 프로젝트 %q", cmd, got.req, got.project)
		}
	}
	dash := judge.DriftFix{Op: model.SubprojectSet, Project: "p", Name: "board", Rev: 1, Reason: "r", Paths: []string{"-x"}}
	if got, _, ok := parseSubWrite(dash.Op, shellWords(t, dash.Command())[3:]); ok && slices.Equal(got.req.Paths, dash.Paths) {
		t.Fatalf("`-x` 경로가 구체 꼴로 왕복했다 - 이 시험의 전제(따옴표로 못 막는다)가 깨졌다: %+v", got.req)
	}
}

// 틀 명령(DriftFix.Template)은 셸로 나눠 실제 쓰기 파서에 넣으면 거절된다 - 채우지 않은 자리표시(`<사유>` · `<새 경로…>`)가 원장에
// 남지 않는다(서버 쪽 거절은 service 시험). 셸이 자리표시를 리다이렉트로 읽지 않게 따옴표 안에 있다.
func TestDriftTemplateCommandsAreRefusedByTheParser(t *testing.T) {
	for _, f := range []judge.DriftFix{
		{Op: model.SubprojectSet, Project: "p", Name: "board", Rev: 7, Template: true},
		{Op: model.SubprojectRm, Project: "p", Name: "board", Rev: 7, Template: true, Reason: "멤버 m 자리와 겹쳐 지움"},
		{Op: model.SubprojectAck, Project: "p", Template: true},
	} {
		cmd := f.Command()
		w := shellWords(t, cmd)
		if _, why, ok := parseSubWrite(f.Op, w[3:]); ok || !strings.Contains(why, "자리표시") {
			t.Fatalf("틀이 파서를 지났다(%q): %s", why, cmd)
		}
	}
	// 자리표시 하나만 남겨도(나머지는 채움) 거절이다 - 경로 · 사유 · 프로젝트 각각.
	for _, args := range [][]string{
		{"board", "<새 경로…>", "--project", "p", "--reason", "옮김"},
		{"board", "web", "--project", "p", "--reason", "<사유>"},
		{"board", "web", "--project", "<프로젝트>", "--reason", "옮김"},
	} {
		if _, _, ok := parseSubWrite(model.SubprojectSet, args); ok {
			t.Fatalf("자리표시가 지났다: %q", args)
		}
	}
	if _, why, ok := parseSubWrite(model.SubprojectSet, []string{"board", "web", "--project", "p", "--reason", "옮김 <x>"}); !ok {
		t.Fatalf("자리표시 꼴이 아닌 사유를 거절했다: %s", why)
	}
}

// ls 블록: 정의가 없으면 아무 줄도 없고, 칸이 없으면(옛 서버) 「재지 않았다」, 캐시면 지금 경고가 아니라고 적고, 자른 건수를 낸다.
func TestRenderSubprojectHealth(t *testing.T) {
	defs := []service.SubprojectView{{Name: "board", Paths: []string{"board"}}}
	render := func(p service.SubprojectsPage, fresh bool) string {
		var b bytes.Buffer
		renderSubprojectHealth(&b, p, fresh)
		return b.String()
	}
	if s := render(service.SubprojectsPage{}, true); s != "" {
		t.Fatalf("정의 0: %q", s)
	}
	if s := render(service.SubprojectsPage{Subprojects: defs}, true); s != "낡음: 이 서버는 안 낸다(재지 않았다 - /fd-update 로 서버를 올리면 낸다)\n" {
		t.Fatalf("옛 서버: %q", s)
	}
	clean := &service.SubprojectHealth{Rev: 3, BaseRev: 2, Tip: strings.Repeat("a", 40)}
	if s := render(service.SubprojectsPage{Subprojects: defs, Health: clean}, false); s !=
		"낡음 없음(기본 브랜치 aaaaaaaaaaaa · 개정 3 · 기준 개정 2) - 캐시된 응답이라 지금 경고가 아니다\n" {
		t.Fatalf("깨끗 · 캐시: %q", s)
	}
	warn := &service.SubprojectHealth{Rev: 3, Warn: 1, Unknown: 1, More: 4, Items: []judge.Drift{
		{Kind: judge.DriftScopeEmpty, Level: judge.DriftWarn, Subproject: "board", Paths: []string{"board"}},
		{Kind: judge.DriftTopUnknown, Level: judge.DriftUnknown, Why: judge.DriftWhyNoBaseline},
	}}
	want := "낡음(기본 브랜치 ? · 개정 3 · 기준 없음): 낡음 1건 · 미확인 1\n  ⚠ board 범위 비움\n" +
		"  ? 새 최상위: 미확인(기준 없음, fd project sub ack)\n" +
		"  외 4건(응답 상한에서 잘렸다 - 위 건수는 자르기 전 수다)\n"
	if s := render(service.SubprojectsPage{Subprojects: defs, Health: warn}, true); s != want {
		t.Fatalf("경고:\n%s\n---\n%s", s, want)
	}
	pend := &service.SubprojectHealth{Rev: 3, Pending: 2, Items: []judge.Drift{
		{Kind: judge.DriftScopePending, Level: judge.DriftInfo, Subproject: "board", Paths: []string{"board"}, Branch: "mu-x"}}}
	if s := render(service.SubprojectsPage{Subprojects: defs, Health: pend}, true); s !=
		"낡음(기본 브랜치 ? · 개정 3 · 기준 없음): 낡음 0건 · 아직 없음 2\n  · board, 브랜치 mu-x 에 있음\n" {
		t.Fatalf("아직 없음만: %q", s)
	}
	if subprojectBannerTail(nil) != "" || subprojectBannerTail(clean) != "" ||
		subprojectBannerTail(&service.SubprojectHealth{Pending: 2, Unknown: 1}) != "" ||
		subprojectBannerTail(warn) != " · 서브 프로젝트 낡음 1건(fd project sub ls)" {
		t.Fatal("배너 꼬리는 경고가 있을 때만이다")
	}
}

// 고정물: 실제 서버 조립 위에서 GET subprojects 를 갈아 끼운다 - 옛 서버(health 칸을 지운 진짜 응답), 실제 http.NotFound(text/plain
// 404), 정의 0. 쓰기는 진짜로 서고, 그 뒤 읽기만 실패해도 종료 코드는 0 이며 「쓰기는 끝났다」를 낸다. ls 는 오프라인 캐시를 지금
// 경고로 내지 않는다.
func TestSubprojectHealthCLIFixtures(t *testing.T) {
	h, dev := newSubprojectOwnerHarness(t)
	var mode atomic.Value
	mode.Store("")
	h.down()
	h.wrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/subprojects") {
				next.ServeHTTP(w, r)
				return
			}
			switch mode.Load().(string) {
			case "old":
				rec := httptest.NewRecorder()
				next.ServeHTTP(rec, r)
				var m map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
					t.Errorf("진짜 응답 해석 실패: %v", err)
				}
				if _, ok := m["health"]; !ok {
					t.Errorf("옛 서버 고정물의 전제: 진짜 응답에 health 칸이 있어야 한다: %s", rec.Body.String())
				}
				delete(m, "health")
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(m)
			case "404":
				http.NotFound(w, r)
			case "empty":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"project":"testproj","rev":0,"subprojects":[],"members":[]}`))
			default:
				next.ServeHTTP(w, r)
			}
		})
	}
	h.up()
	owner := maps.Clone(h.env)
	owner["FD_TOKEN"] = dev
	if code, out := h.runEnv(owner, "", "add", "--id", "card", "--title", "제목", "--body", "본문"); code != 0 { // 세션을 열어 프로젝트를 등록한다
		t.Fatalf("add rc=%d:\n%s", code, out)
	}
	delete(owner, "CLAUDE_CODE_SESSION_ID") // 아래 쓰기는 세션 밖(via cli)이다

	code, out := h.runEnv(owner, "", "project", "sub", "set", "board", "board", "--reason", "정한다")
	if code != 0 || !strings.Contains(out, "set board: (없음) → [board] (개정 1 · via cli)\n남은 낡음(쓰기 개정 1 · 지금 개정 1): 서브 프로젝트 낡음") {
		t.Fatalf("set 뒤 남은 낡음 rc=%d:\n%s", code, out)
	}
	if code, out := h.runEnv(owner, "", "project", "sub", "ls"); code != 0 || !strings.Contains(out, "낡음") ||
		strings.Contains(out, "재지 않았다") || strings.Contains(out, "캐시된 응답") {
		t.Fatalf("ls rc=%d:\n%s", code, out)
	}

	mode.Store("404")
	code, out = h.runEnv(owner, "", "project", "sub", "set", "web", "web", "--reason", "웹")
	if code != 0 || !strings.Contains(out, "set web: (없음) → [web] (개정 2 · via cli)\n쓰기는 끝났다(개정 2). 남은 낡음은 못 읽었다(HTTP 404)") {
		t.Fatalf("POST 성공 뒤 GET 404 rc=%d:\n%s", code, out)
	}
	if got := h.subprojectRevisions(); len(got) != 2 {
		t.Fatalf("쓰기가 안 섰다: %q", got)
	}
	if _, out := h.runEnv(owner, "", "doctor"); !strings.Contains(out, "  서브 프로젝트 낡음  못 읽었다(HTTP 404)\n") {
		t.Fatalf("doctor 404:\n%s", out)
	}

	mode.Store("old")
	if code, out := h.runEnv(owner, "", "project", "sub", "ls"); code != 0 ||
		!strings.Contains(out, "낡음: 이 서버는 안 낸다(재지 않았다") {
		t.Fatalf("옛 서버 ls rc=%d:\n%s", code, out)
	}
	if _, out := h.runEnv(owner, "", "doctor"); !strings.Contains(out, "  서브 프로젝트 낡음  이 서버는 서브 프로젝트 낡음을 안 낸다(재지 않았다)\n") {
		t.Fatalf("doctor 옛 서버:\n%s", out)
	}
	if code, out := h.runEnv(owner, "", "project", "sub", "rm", "web", "--reason", "접는다"); code != 0 || strings.Contains(out, "남은 낡음") ||
		strings.Contains(out, "못 읽었다") {
		t.Fatalf("옛 서버의 쓰기 뒤는 남은 낡음 줄이 없다 rc=%d:\n%s", code, out)
	}

	mode.Store("empty")
	if _, out := h.runEnv(owner, "", "doctor"); !strings.Contains(out, "  서브 프로젝트 낡음  서브 프로젝트 없음\n") {
		t.Fatalf("doctor 정의 0:\n%s", out)
	}

	mode.Store("")
	if _, out := h.runEnv(owner, "", "doctor"); !strings.Contains(out, "  서브 프로젝트 낡음  서브 프로젝트 낡음") {
		t.Fatalf("doctor:\n%s", out)
	}
	if code, out := h.runEnv(owner, "", "project", "sub", "ls"); code != 0 || strings.Contains(out, "캐시된 응답") {
		t.Fatalf("ls(캐시 채우기) rc=%d:\n%s", code, out)
	}
	h.down()
	if code, out := h.runEnv(owner, "", "project", "sub", "ls"); code != 0 || !strings.Contains(out, "아래는 캐시된 정의다.") ||
		!strings.Contains(out, " - 캐시된 응답이라 지금 경고가 아니다\n") {
		t.Fatalf("오프라인 ls rc=%d:\n%s", code, out)
	}
	h.up()
}

// 조정 세션 배너 꼬리: 사람이 띄운 claude 세션(받는 소켓이 있다)의 첫 줄에만, 보드가 지금 받은 것일 때만 붙는다. 작업자(ATTENDED=0)
// · 오프라인 캐시 보드에는 없다. 낡음 칸은 진짜 보드 응답에 꽂아 넣는다(이 하네스의 프로젝트는 저장소가 없어 경고가 안 선다).
func TestSessionStartSubprojectBannerTail(t *testing.T) {
	h := newHarness(t)
	h.down()
	h.wrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/dashboard.json" {
				next.ServeHTTP(w, r)
				return
			}
			rec := httptest.NewRecorder()
			next.ServeHTTP(rec, r)
			var m map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
				t.Errorf("보드 응답 해석 실패: %v", err)
			}
			m["subproject_health"] = map[string]any{"rev": 1, "tip": "", "warn": 2, "pending": 0, "unknown": 0, "items": []any{}}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(m)
		})
	}
	h.up()
	const tail = " · 서브 프로젝트 낡음 2건(fd project sub ls)"
	firstSessionLine := func(env map[string]string) string {
		t.Helper()
		code, out := h.runEnv(env, sessionStartPayload("cc-session-uuid-1", "/tmp"), "hook", "session-start", "--harness", "claude")
		if code != 0 {
			t.Fatalf("훅 rc=%d: %s", code, out)
		}
		var p struct {
			HookSpecificOutput struct {
				AdditionalContext string `json:"additionalContext"`
			} `json:"hookSpecificOutput"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &p); err != nil {
			t.Fatalf("훅 출력: %v\n%s", err, out)
		}
		for _, l := range strings.Split(p.HookSpecificOutput.AdditionalContext, "\n") {
			if strings.HasPrefix(l, "flightdeck 세션 ") {
				return l
			}
		}
		t.Fatalf("세션 줄이 없다:\n%s", p.HookSpecificOutput.AdditionalContext)
		return ""
	}
	coord := inboxEnv(h, nil)
	if l := firstSessionLine(coord); !strings.HasSuffix(l, tail) {
		t.Fatalf("조정 세션: %q", l)
	}
	if l := firstSessionLine(inboxEnv(h, map[string]string{"CLAUDE_CODE_SESSION_ATTENDED": "0"})); strings.Contains(l, "서브 프로젝트 낡음") {
		t.Fatalf("작업자: %q", l)
	}
	h.down()
	if l := firstSessionLine(coord); strings.Contains(l, "서브 프로젝트 낡음") {
		t.Fatalf("오프라인 캐시 보드: %q", l)
	}
	h.up()
}

// 섞인 판: land 차례 · finish 응답의 낡음 꼬리(subproject_drift)는 새 서버면 렌더에 한 줄로 나오고, 옛 서버(진짜 응답에서 그 칸을 지운
// 것)면 CLI 가 깨지지 않고 같은 종료 코드로 아무 말도 안 한다(「0건」이라고 지어내지 않는다).
func TestDriftTailOldServerFixture(t *testing.T) {
	h := newHarness(t)
	var old atomic.Bool
	sawField := map[string]bool{}
	h.down()
	h.wrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			what := ""
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/landing":
				what = "land"
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/finish"):
				what = "finish"
			}
			if what == "" {
				next.ServeHTTP(w, r)
				return
			}
			rec := httptest.NewRecorder()
			next.ServeHTTP(rec, r)
			var m map[string]any
			if json.Unmarshal(rec.Body.Bytes(), &m) == nil {
				if _, ok := m["subproject_drift"]; ok {
					sawField[what] = true
				}
				if old.Load() {
					delete(m, "subproject_drift")
				}
			}
			maps.Copy(w.Header(), rec.Header())
			w.WriteHeader(rec.Code)
			if m != nil {
				_ = json.NewEncoder(w).Encode(m)
			} else {
				_, _ = w.Write(rec.Body.Bytes())
			}
		})
	}
	h.up()
	for _, id := range []string{"t-new", "t-old"} {
		if code, out := h.runEnv(h.env, "", "add", "--id", id, "--title", "제목", "--body", "본문"); code != 0 {
			t.Fatalf("add rc=%d:\n%s", code, out)
		}
	}
	at := time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
	if _, err := h.st.DB().Exec(`INSERT INTO project_subproject(project, name, paths, created_at, updated_at) VALUES ($1, 'board', '["board"]', $2, $2)`,
		h.project, at); err != nil {
		t.Fatal(err)
	}
	// 이 하네스의 프로젝트 경로는 시험이 도는 저장소다 - 기본 브랜치를 없는 이름으로 두어 꼬리가 늘 한 줄(미확인)을 내게 한다.
	if _, err := h.st.DB().Exec(`UPDATE project SET default_branch = 'no-such-branch' WHERE id = $1`, h.project); err != nil {
		t.Fatal(err)
	}
	const tail = "서브 프로젝트 낡음(이 브랜치 몫): 미확인(기본 브랜치가 없다)"
	for _, round := range []struct {
		item string
		old  bool
	}{{"t-new", false}, {"t-old", true}} {
		old.Store(round.old)
		sawField = map[string]bool{}
		code, out := h.runEnv(h.env, "", "land")
		if code != 0 || !strings.Contains(out, "land · 네 차례다") || strings.Contains(out, tail) == round.old {
			t.Fatalf("land(옛 서버 %v) rc=%d:\n%s", round.old, code, out)
		}
		if code, out := h.runEnv(h.env, "", "pick", round.item); code != 0 {
			t.Fatalf("pick rc=%d:\n%s", code, out)
		}
		code, out = h.runEnv(h.env, "", "finish", round.item, "--outcome", "done", "--title", "끝", "--body", "본문")
		if code != 0 || !strings.Contains(out, "finish · "+round.item) || strings.Contains(out, tail) == round.old || strings.Contains(out, "0건(이 브랜치") {
			t.Fatalf("finish(옛 서버 %v) rc=%d:\n%s", round.old, code, out)
		}
		if !sawField["land"] || !sawField["finish"] {
			t.Fatalf("고정물의 전제: 진짜 응답에 칸이 있어야 한다: %v", sawField)
		}
	}
}
