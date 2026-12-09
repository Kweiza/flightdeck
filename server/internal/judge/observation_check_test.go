package judge

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
)

var (
	shaA = strings.Repeat("a", 40)
	shaB = strings.Repeat("b", 40)
	shaC = strings.Repeat("c", 40)
	shaD = strings.Repeat("d", 40)
)

// obsBody 는 꼴이 맞는 관측 본문(JSON)에 덮을 조각을 얹는다. over 의 값이 nil 이면 그 칸을 뺀다.
func obsBody(t *testing.T, over map[string]any) model.ObservationPut {
	t.Helper()
	base := map[string]any{
		"project": "p", "repo_fingerprint": []string{shaA}, "seq": 1, "observed_at": "2026-12-01T09:00:00Z", "age_ms": 250,
		"trigger": "agent:tick", "default_branch": map[string]any{"name": "main", "local_sha": shaA},
		"worktrees": []any{map[string]any{"path": "/w/a", "is_main": true,
			"changed":     map[string]any{"paths": []string{"b.go", "a.go"}, "delta": map[string]any{"a.go": map[string]int{"add": 1}}},
			"uncommitted": map[string]any{"paths": []string{}}}},
	}
	for k, v := range over {
		if v == nil {
			delete(base, k)
		} else {
			base[k] = v
		}
	}
	raw, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	var out model.ObservationPut
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("시험 본문 풀기: %v", err)
	}
	return out
}

func obsCode(err error) string {
	var r *ObsRefusal
	if errors.As(err, &r) {
		return r.Code
	}
	return fmt.Sprint(err)
}

// 누락 · null · 빈 배열 · 축 오류를 서로 가른다 - 누락 · null 을 빈 값으로 읽으면 기존 워크트리를 지우거나 「바뀐 것 없음」을 적는다.
func TestCheckObservationTellsMissingNullEmptyAndAxisError(t *testing.T) {
	wtWith := func(over map[string]any) []any {
		w := map[string]any{"path": "/w/a", "changed": map[string]any{"paths": []string{}}, "uncommitted": map[string]any{"paths": []string{}}}
		for k, v := range over {
			if v == nil {
				delete(w, k)
			} else {
				w[k] = v
			}
		}
		return []any{w}
	}
	raw := func(s string) json.RawMessage { return json.RawMessage(s) }
	cases := []struct {
		name string
		over map[string]any
		want string
	}{
		{"워크트리 누락", map[string]any{"worktrees": nil}, ObsFieldMissing},
		{"워크트리 null", map[string]any{"worktrees": raw("null")}, ObsFieldNull},
		{"빈 워크트리", map[string]any{"worktrees": []any{}}, ""},
		{"축 null", map[string]any{"worktrees": wtWith(map[string]any{"changed": raw("null")})}, ObsFieldNull},
		{"축도 오류도 없음", map[string]any{"worktrees": wtWith(map[string]any{"changed": nil})}, ObsAxisUnknown},
		{"축 대신 오류", map[string]any{"worktrees": wtWith(map[string]any{"changed": nil, "errors": map[string]string{"changed": "git diff 실패"}})}, ""},
		{"축과 오류 함께", map[string]any{"worktrees": wtWith(map[string]any{"errors": map[string]string{"changed": "x"}})}, ObsBadField},
		{"축 paths 누락", map[string]any{"worktrees": wtWith(map[string]any{"changed": map[string]any{"truncated": true}})}, ObsFieldMissing},
		{"축 paths null", map[string]any{"worktrees": wtWith(map[string]any{"changed": map[string]any{"paths": nil}})}, ObsFieldNull},
		{"모르는 오류 축", map[string]any{"worktrees": wtWith(map[string]any{"errors": map[string]string{"status": "x"}})}, ObsBadField},
		{"delta 키가 paths 밖", map[string]any{"worktrees": wtWith(map[string]any{"changed": map[string]any{"paths": []string{"a"},
			"delta": map[string]any{"b": map[string]int{}}}})}, ObsBadField},
		{"상대 경로 .. 마디", map[string]any{"worktrees": wtWith(map[string]any{"changed": map[string]any{"paths": []string{"a/../b"}}})}, ObsBadField},
		{"나무 null", map[string]any{"worktrees": wtWith(map[string]any{"tree": raw("null")})}, ObsFieldNull},
		{"답 null", map[string]any{"answers": raw("null")}, ObsFieldNull},
		{"답 누락", map[string]any{"answers": nil}, ""},
		{"age_ms 누락", map[string]any{"age_ms": nil}, ObsFieldMissing},
		{"age_ms null", map[string]any{"age_ms": raw("null")}, ObsFieldNull},
		{"age_ms 상한 밖", map[string]any{"age_ms": 5001}, ObsBadField},
		{"기본 브랜치 누락", map[string]any{"default_branch": nil}, ObsFieldMissing},
		{"원격 끝만", map[string]any{"default_branch": map[string]any{"name": "main", "remote_sha": shaA}}, ObsBadField},
		{"서버 경로 꼴 아님", map[string]any{"worktrees": wtWith(map[string]any{"path": "w/a"})}, ObsBadField},
		{"윈도 경로", map[string]any{"worktrees": wtWith(map[string]any{"path": `C:\w\a`})}, ""},
		{"UNC 경로", map[string]any{"worktrees": wtWith(map[string]any{"path": `\\host\w`})}, ""},
		{"경로 제어 문자", map[string]any{"worktrees": wtWith(map[string]any{"path": "/w/a\x7f"})}, ObsBadField},
		{"주 워크트리 둘", map[string]any{"worktrees": []any{
			map[string]any{"path": "/a", "is_main": true, "errors": map[string]string{"changed": "x", "uncommitted": "x"}},
			map[string]any{"path": "/b", "is_main": true, "errors": map[string]string{"changed": "x", "uncommitted": "x"}}}}, ObsBadField},
		{"같은 경로 둘", map[string]any{"worktrees": []any{
			map[string]any{"path": "/a", "errors": map[string]string{"changed": "x", "uncommitted": "x"}},
			map[string]any{"path": "/a", "errors": map[string]string{"changed": "x", "uncommitted": "x"}}}}, ObsPathDuplicate},
		{"trigger 꼴", map[string]any{"trigger": "Agent tick"}, ObsBadField},
		{"seq 0", map[string]any{"seq": 0}, ObsBadField},
		{"지문 꼴", map[string]any{"repo_fingerprint": []string{"abc"}}, ObsBadField},
		{"같은 물음에 저장 답 · bad-ref", map[string]any{"answers": map[string]any{"ancestry": []any{
			map[string]string{"sha": shaA, "tip_sha": shaB, "result": "ancestor"},
			map[string]string{"sha": shaA, "tip_sha": shaB, "result": "bad-ref"}}}}, ObsAnswerConflict},
		{"파일 답 둘 다", map[string]any{"answers": map[string]any{"files": []any{
			map[string]any{"commit": shaA, "path": ".flightdeck.yaml", "content_b64": "", "error": "too_large"}}}}, ObsBadField},
	}
	for _, c := range cases {
		_, err := CheckObservation(obsBody(t, c.over))
		if got := obsCode(err); (c.want == "" && err != nil) || (c.want != "" && got != c.want) {
			t.Errorf("%s: %v (want %q)", c.name, err, c.want)
		}
	}
}

// 상한은 자르지 않고 거절이다.
func TestCheckObservationLimits(t *testing.T) {
	many := func(n int, f func(i int) any) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = f(i)
		}
		return out
	}
	errsOnly := map[string]string{"changed": "x", "uncommitted": "x"}
	for name, over := range map[string]map[string]any{
		"워크트리 257": {"worktrees": many(model.ObsWorktreesMax+1, func(i int) any { return map[string]any{"path": fmt.Sprintf("/w/%d", i), "errors": errsOnly} })},
		"경로 4097":  {"worktrees": []any{map[string]any{"path": "/" + strings.Repeat("x", model.ObsPathBytesMax), "errors": errsOnly}}},
		"축 경로 5001": {"worktrees": []any{map[string]any{"path": "/w", "uncommitted": map[string]any{"paths": []string{}},
			"changed": map[string]any{"paths": many(model.ObsAxisPathsMax+1, func(i int) any { return fmt.Sprintf("f%d", i) })}}}},
		"조상 답 65": {"answers": map[string]any{"ancestry": many(model.ObsAncestryMax+1, func(i int) any {
			return map[string]string{"sha": fmt.Sprintf("%040x", i), "tip_sha": shaB, "result": "ancestor"}
		})}},
		"top 201": {"default_branch": map[string]any{"name": "main", "tree": map[string]any{"commit": shaA,
			"top": many(model.ObsTopMax+1, func(i int) any { return fmt.Sprintf("d%d", i) })}}},
	} {
		if _, err := CheckObservation(obsBody(t, over)); obsCode(err) != ObsBadField {
			t.Errorf("%s: %v", name, err)
		}
	}
	// 상한 바로 아래는 지난다 - 긴 경로 4096 바이트.
	if _, err := CheckObservation(obsBody(t, map[string]any{"worktrees": []any{map[string]any{"path": "/" +
		strings.Repeat("x", model.ObsPathBytesMax-1), "errors": errsOnly}}})); err != nil {
		t.Errorf("4096 바이트 경로: %v", err)
	}
}

// 지문 계약: age_ms · 기기 채집 시각 · 워크트리 순서 · 축 paths 순서가 달라도 같은 지문, top 순서 · 답이 다르면 다른 지문이다.
func TestObservationBodySHAContract(t *testing.T) {
	sha := func(over map[string]any) string {
		t.Helper()
		c, err := CheckObservation(obsBody(t, over))
		if err != nil {
			t.Fatal(err)
		}
		return c.BodySHA
	}
	two := func(a, b string, top []string) []any {
		w := func(p string) map[string]any {
			return map[string]any{"path": p, "changed": map[string]any{"paths": []string{"y", "x"}}, "uncommitted": map[string]any{"paths": []string{}},
				"tree": map[string]any{"commit": shaA, "top": top}}
		}
		return []any{w(a), w(b)}
	}
	base := sha(map[string]any{"worktrees": two("/a", "/b", []string{"s", "t"})})
	if got := sha(map[string]any{"worktrees": two("/b", "/a", []string{"s", "t"}), "age_ms": 4999}); got != base {
		t.Error("age_ms · 워크트리 순서가 지문을 바꿨다")
	}
	if got := sha(map[string]any{"worktrees": two("/a", "/b", []string{"s", "t"}), "observed_at": "2026-12-01T09:00:01Z"}); got != base {
		t.Error("기기 채집 시각이 지문을 바꿨다(같은 seq 재전송이 409 가 된다)")
	}
	for name, over := range map[string]map[string]any{
		"top 순서":    {"worktrees": two("/a", "/b", []string{"t", "s"})},
		"저장 안 하는 답": {"worktrees": two("/a", "/b", []string{"s", "t"}), "answers": map[string]any{"ancestry": []any{map[string]string{"sha": shaA, "tip_sha": shaB, "result": "bad-ref"}}}},
	} {
		if sha(over) == base {
			t.Errorf("%s 가 지문을 안 바꿨다", name)
		}
	}
	c, err := CheckObservation(obsBody(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	if got := *c.Worktrees[0].Changed; got != `{"paths":["a.go","b.go"],"delta":{"a.go":{"add":1,"del":0}},"truncated":false}` {
		t.Errorf("축 정규형 %s", got)
	}
}

// bad-ref · orphan 은 저장 답에서 빠지고 요약(unasked)과 Unstored 로 간다.
func TestCheckObservationUnstoredAnswers(t *testing.T) {
	c, err := CheckObservation(obsBody(t, map[string]any{"answers": map[string]any{
		"ancestry": []any{map[string]string{"sha": shaB, "tip_sha": shaA, "result": "orphan"}, map[string]string{"sha": shaA, "tip_sha": shaB, "result": "ancestor"}},
		"files":    []any{map[string]any{"commit": shaA, "path": ".flightdeck.yaml", "error": "bad-ref"}, map[string]any{"commit": shaB, "path": "x", "content_b64": "aGk="}},
	}}))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Answers) != 2 || c.Answers[0].Kind != ObsKindAncestry || c.Answers[1].Kind != ObsKindFile {
		t.Fatalf("저장 답 %+v", c.Answers)
	}
	if c.Unasked == nil || len(c.Unstored) != 2 || !c.Unstored[ObsKey{ObsKindAncestry, shaB, shaA}] || !c.Unstored[ObsKey{ObsKindFile, shaA, ".flightdeck.yaml"}] {
		t.Fatalf("저장 안 하는 답 %v %v", c.Unasked, c.Unstored)
	}
}
