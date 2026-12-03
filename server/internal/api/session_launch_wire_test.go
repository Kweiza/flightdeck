package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// 전선 계약 — 띄운 자리(launch_rel) · 사람이 연 세션인가(attended), 증분 026.
//
//   - 세션 열기는 두 칸을 받아도(호환) **저장하지 않는다** - 응답 Session 에 두 칸이 없고 원장도 NULL 이다. launch_rel 은 응답의
//     launch(배너 갈래) 계산에만 쓴다.
//   - 경로 의미 검사에 걸린 launch_rel 은 세션 열기를 거절하지 않는다(로그는 입구 · 사유 코드 · 바이트 수만).
//   - 풀기가 거절하는 것(NUL · 잘못된 형)은 지금처럼 400 이고 원장이 안 바뀐다.
//   - 받는 곳 적기가 관측을 쓰는 유일한 자리다: launch_observed 표지가 있으면 빈 칸은 관측 실패(NULL), 표지 없이 값만 실어도 관측이고,
//     검사에 걸린 launch_rel 은 관측 실패로 적는다(로그는 받는 곳 적기 입구로 가른다).

// launchOf 는 세션 열기 응답의 두 칸이다. 칸이 응답에 없으면 has 가 거짓이다.
type launchOf struct {
	rel, att       string
	hasRel, hasAtt bool
}

func sessionLaunchOf(t *testing.T, raw string) launchOf {
	t.Helper()
	var res struct {
		Session map[string]json.RawMessage
	}
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatalf("세션 응답 해석 실패: %v\n%s", err, raw)
	}
	var out launchOf
	if v, ok := res.Session["LaunchRel"]; ok {
		out.rel, out.hasRel = string(v), true
	}
	if v, ok := res.Session["Attended"]; ok {
		out.att, out.hasAtt = string(v), true
	}
	return out
}

func TestOpenSessionDoesNotStoreTheLaunchFields(t *testing.T) {
	e := newEnv(t, nil)
	open := func(extra string) launchOf {
		t.Helper()
		body := `{"project":"p","project_path":"` + e.repo + `","machine_id":"m1","hostname":"box","worktree":"/w/a",` +
			`"cc_session_id":"cc-1","label":"","harness":"claude"` + extra + `}`
		rec := e.write("POST", "/api/v1/sessions", body)
		if !okOpen(rec.Code) {
			t.Fatalf("세션 열기(%s)가 %d:\n%s", extra, rec.Code, rec.Body.String())
		}
		return sessionLaunchOf(t, rec.Body.String())
	}
	for _, extra := range []string{"", `,"launch_rel":"board/src","attended":true`, `,"launch_rel":"","attended":false`,
		`,"launch_rel":null,"attended":null`, `,"launch_rel":"secret-dir//x","attended":true`} {
		if got := open(extra); got != (launchOf{}) {
			t.Fatalf("세션 열기(%s) 응답에 관측 칸이 실렸다: %+v", extra, got)
		}
	}
	logs := e.logs.String()
	if !strings.Contains(logs, `"where":"open"`) || !strings.Contains(logs, `"reason":"empty_part"`) || !strings.Contains(logs, `"bytes":13`) ||
		strings.Contains(logs, "secret-dir") {
		t.Fatalf("받지 않은 띄운 자리의 로그가 입구 · 사유 코드 · 바이트 수만이 아니다:\n%s", logs)
	}

	// 풀기가 거절하는 꼴은 400 이다.
	for _, bad := range []string{`,"launch_rel":"a\u0000b"`, `,"attended":"yes"`, `,"launch_rel":7`} {
		body := `{"project":"p","project_path":"` + e.repo + `","machine_id":"m1","hostname":"box","worktree":"/w/a",` +
			`"cc_session_id":"cc-1","label":""` + bad + `}`
		if rec := e.write("POST", "/api/v1/sessions", body); rec.Code != 400 {
			t.Fatalf("%s 를 %d 로 받았다(기대 400):\n%s", bad, rec.Code, rec.Body.String())
		}
	}
	if n := e.rawCell(`SELECT COUNT(*) FROM session WHERE launch_rel IS NOT NULL OR attended IS NOT NULL`); n != "0" {
		t.Fatalf("세션 열기 뒤 관측이 적힌 행 %s 개 - 0 이어야 한다", n)
	}
}

// 받는 곳 적기의 관측 세 상태를 전선에서 잰다.
func TestPutInboxLaunchObservationStates(t *testing.T) {
	e := newEnv(t, nil)
	id := e.openSessionWith("cc-obs", map[string]any{"harness": "claude"})
	cell := func() string {
		return e.rawCell(`SELECT COALESCE(launch_rel, '<NULL>') || '|' || COALESCE(attended::text, '<NULL>') FROM session WHERE id = '` + id + `'`)
	}
	put := func(label string, body map[string]any, want string) {
		t.Helper()
		if w := e.write(http.MethodPut, "/api/v1/sessions/"+id+"/inbox", body); w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", label, w.Code, w.Body.String())
		}
		if got := cell(); got != want {
			t.Fatalf("%s: (launch_rel|attended) = %s, 기대 %s", label, got, want)
		}
	}
	put("관측", map[string]any{"socket": "/tmp/fd-test/o.sock", "launch_observed": true, "launch_rel": "board", "attended": true}, "board|true")
	put("같은 소켓의 생략", map[string]any{"socket": "/tmp/fd-test/o.sock"}, "board|true")
	put("관측 실패 둘(표지만)", map[string]any{"socket": "/tmp/fd-test/o.sock", "launch_observed": true}, "<NULL>|<NULL>")
	put("다시 관측", map[string]any{"socket": "/tmp/fd-test/o.sock", "launch_observed": true, "launch_rel": "board", "attended": true}, "board|true")
	put("관측 실패(표지 + 빈 칸)", map[string]any{"socket": "/tmp/fd-test/o.sock", "launch_observed": true, "attended": true}, "<NULL>|true")
	put("표지 없이 값만", map[string]any{"socket": "/tmp/fd-test/o.sock", "launch_rel": "docs"}, "docs|<NULL>")
	put("검사에 걸린 값", map[string]any{"socket": "/tmp/fd-test/o.sock", "launch_observed": true, "launch_rel": "secret-dir//x", "attended": true},
		"<NULL>|true")
	if logs := e.logs.String(); !strings.Contains(logs, `"where":"inbox"`) || strings.Contains(logs, "secret-dir") {
		t.Fatalf("받는 곳 적기의 검사 로그가 입구를 가르지 않거나 원문을 실었다:\n%s", logs)
	}
	put("다른 소켓의 생략", map[string]any{"socket": "/tmp/fd-test/p.sock"}, "<NULL>|<NULL>")
}

// 세션 열기 응답의 launch(띄운 자리의 갈래)는 이번 요청이 launch_rel 을 실어 받았을 때만 실린다 - 생략으로 둔 옛 관측은 새로 확인한
// 자리처럼 내지 않는다. 검사 생략도 같다. 정의가 없는 프로젝트의 자리는 프로젝트 몫({})이다.
func TestOpenSessionLaunchPlaceOnlyForThisRequest(t *testing.T) {
	e := newEnv(t, nil)
	open := func(extra string) string {
		t.Helper()
		body := `{"project":"p","project_path":"` + e.repo + `","machine_id":"m1","hostname":"box","worktree":"/w/a",` +
			`"cc_session_id":"cc-1","label":"","harness":"claude"` + extra + `}`
		rec := e.write("POST", "/api/v1/sessions", body)
		if !okOpen(rec.Code) {
			t.Fatalf("세션 열기(%s)가 %d:\n%s", extra, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	if got := open(`,"launch_rel":"board/src","attended":true`); !strings.Contains(got, `"launch":{}`) {
		t.Fatalf("실은 열기의 응답에 launch 가 {} 가 아니다:\n%s", got)
	}
	if got := open(""); strings.Contains(got, `"launch"`) {
		t.Fatalf("생략한 열기의 응답에 launch 가 실렸다:\n%s", got)
	}
	if got := open(`,"launch_rel":"../x"`); strings.Contains(got, `"launch"`) {
		t.Fatalf("검사 생략한 열기의 응답에 launch 가 실렸다:\n%s", got)
	}
}
