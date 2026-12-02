package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// 전선 계약 — 세션 열기의 띄운 자리(launch_rel) · 사람이 연 세션인가(attended), 증분 026.
//
//   - 실은 칸만 덮고, 첫 POST 응답이 방금 덮은 값을 싣는다(갱신 전 행을 내지 않는다).
//   - 칸 없음과 JSON null 은 같은 생략이다 - 옛 클라이언트 · 프롬프트 훅의 생략은 이미 적힌 관측("" · false 포함)을 안 덮는다.
//   - 경로 의미 검사에 걸린 launch_rel 은 세션 열기를 거절하지 않고 생략으로 친다(있던 값 유지, 로그는 사유 코드 · 바이트 수만).
//   - 풀기가 거절하는 것(NUL · 잘못된 형)은 지금처럼 400 이고 원장이 안 바뀐다.
//   - 값이 없는 세션의 응답에는 두 칸이 아예 없다(옛 응답 바이트 그대로).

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

func TestOpenSessionLaunchFieldsOverwriteOnlyWhenDeclared(t *testing.T) {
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
	want := func(label string, got launchOf, rel, att string) {
		t.Helper()
		w := launchOf{rel: rel, att: att, hasRel: rel != "", hasAtt: att != ""}
		if got != w {
			t.Fatalf("%s: 응답 칸 %+v(기대 %+v)", label, got, w)
		}
	}

	want("옛 클라이언트의 첫 열기", open(""), "", "")
	want("첫 선언", open(`,"launch_rel":"board/src","attended":true`), `"board/src"`, "true")
	want("생략", open(""), `"board/src"`, "true")
	want("null", open(`,"launch_rel":null,"attended":null`), `"board/src"`, "true")
	want("뿌리 · 거짓", open(`,"launch_rel":"","attended":false`), `""`, "false")
	want("뿌리 · 거짓 뒤 생략", open(""), `""`, "false")
	want("한 칸만", open(`,"launch_rel":"cli"`), `"cli"`, "false")

	// 경로 의미 오류는 그 칸만 생략으로 친다 - 함께 온 attended 는 덮는다.
	want("빈 성분", open(`,"launch_rel":"secret-dir//x","attended":true`), `"cli"`, "true")
	logs := e.logs.String()
	if !strings.Contains(logs, `"reason":"empty_part"`) || !strings.Contains(logs, `"bytes":13`) || strings.Contains(logs, "secret-dir") {
		t.Fatalf("받지 않은 띄운 자리의 로그가 사유 코드 · 바이트 수만이 아니다:\n%s", logs)
	}
	want("점점", open(`,"launch_rel":"../x"`), `"cli"`, "true")

	// 풀기가 거절하는 꼴은 400 이고 원장이 안 바뀐다.
	for _, bad := range []string{`,"launch_rel":"a\u0000b"`, `,"attended":"yes"`, `,"launch_rel":7`} {
		body := `{"project":"p","project_path":"` + e.repo + `","machine_id":"m1","hostname":"box","worktree":"/w/a",` +
			`"cc_session_id":"cc-1","label":""` + bad + `}`
		if rec := e.write("POST", "/api/v1/sessions", body); rec.Code != 400 {
			t.Fatalf("%s 를 %d 로 받았다(기대 400):\n%s", bad, rec.Code, rec.Body.String())
		}
	}
	sess, err := e.st.FindSession(context.Background(), "m1", "/w/a", "cc-1")
	if err != nil {
		t.Fatal(err)
	}
	if sess.LaunchRel == nil || *sess.LaunchRel != "cli" || sess.Attended == nil || !*sess.Attended {
		t.Fatalf("거절 뒤 원장의 두 칸이 %v %v(기대 cli · true)", sess.LaunchRel, sess.Attended)
	}

	// 다른 세션(값 없음)의 응답에는 두 칸이 없다.
	rec := e.write("POST", "/api/v1/sessions", `{"project":"p","project_path":"`+e.repo+`","machine_id":"m1","hostname":"box",`+
		`"worktree":"/w/b","cc_session_id":"cc-2","label":""}`)
	if !okOpen(rec.Code) || strings.Contains(rec.Body.String(), "LaunchRel") || strings.Contains(rec.Body.String(), "Attended") ||
		strings.Contains(rec.Body.String(), `"launch"`) {
		t.Fatalf("값 없는 세션의 응답(%d)에 두 칸이 실렸다:\n%s", rec.Code, rec.Body.String())
	}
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
