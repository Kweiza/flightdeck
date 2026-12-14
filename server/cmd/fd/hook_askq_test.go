//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
)

// 질문 도구(hook_askq.go)를 chatRig 가짜 서버로 잰다. payload 꼴은 실측 꼴(questions[].{question, header, options[].{label, description},
// multiSelect} · Post 의 tool_response.answers - 키는 질문 글, 여럿 고름은 「, 」로 이은 글, Other 는 글 그대로)이다.

const askqHZ = `{"ok":true,"asks":true,"act_binding":true,"deliveries":true,"chat_answers":true,"act_ask_hash":true,"ask_tool":true}`

const askqID = "toolu_01ABCdef"

// askqQ 는 시험 질문 하나다.
func askqQ(q string, multi bool, labels ...string) map[string]any {
	var opts []map[string]string
	for _, l := range labels {
		opts = append(opts, map[string]string{"label": l, "description": l + " 설명"})
	}
	return map[string]any{"question": q, "header": "머리", "options": opts, "multiSelect": multi}
}

func newAskqRig(t *testing.T) *chatRig {
	r := newChatRig(t)
	r.hz, r.autoOpen = askqHZ, true
	r.setOpen(`[]`)
	return r
}

// askq 는 질문 도구 훅 한 번이다(시험 프로세스 안 - 자식은 모은다). answers 가 nil 이면 Pre, 아니면 Post. stdout 을 돌려준다.
func (r *chatRig) askq(id string, questions []map[string]any, answers map[string]string) string {
	r.t.Helper()
	prev := settleSpawn
	settleSpawn = func(args []string, dir string) error { r.spawned = append(r.spawned, args); return nil }
	defer func() { settleSpawn = prev }()
	p := map[string]any{"session_id": chatCC, "cwd": r.cwd, "tool_name": "AskUserQuestion", "tool_use_id": id,
		"hook_event_name": "PreToolUse", "tool_input": map[string]any{"questions": questions}}
	if answers != nil {
		p["hook_event_name"] = "PostToolUse"
		p["tool_input"] = map[string]any{"questions": questions, "answers": answers, "annotations": map[string]any{}}
		p["tool_response"] = map[string]any{"questions": questions, "answers": answers, "annotations": map[string]any{}}
	}
	payload, _ := json.Marshal(p)
	var out, errb bytes.Buffer
	run([]string{"hook", "ask-tool", "--harness", "claude"}, envOf(r.env()), bytes.NewReader(payload), &out, &errb)
	return out.String()
}

// askqChildren 는 모은 질문 도구 자식 인자 수다.
func (r *chatRig) askqChildren() [][]string {
	var out [][]string
	for _, a := range r.spawned {
		if slices.Contains(a, "--askq") {
			out = append(out, a)
		}
	}
	return out
}

// actBodies 는 받은 /act 본문이다(받은 순서).
func (r *chatRig) actBodies() []actReq {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []actReq
	for _, q := range r.reqs {
		if strings.HasSuffix(q.path, "/act") {
			var b actReq
			_ = json.Unmarshal(q.body, &b)
			out = append(out, b)
		}
	}
	return out
}

// cardReq 는 질문 도구 카드 열기 본문이다(마지막 것).
func (r *chatRig) cardReq() addReq {
	var a addReq
	_ = json.Unmarshal(r.last(http.MethodPost, "/items/card").body, &a)
	return a
}

// Pre: 로컬 기록(0600) → 자식 → 카드 하나(src:ask-tool · origin tool · 추천 없음 · 멱등 id). 훅 출력은 0바이트다.
func TestAskToolPreOpensACardWithoutARecommendation(t *testing.T) {
	r := newAskqRig(t)
	qs := []map[string]any{askqQ("배포 방식을 고르세요", false, "빠른 길", "느린 길")}
	if out := r.askq(askqID, qs, nil); out != "" {
		t.Fatalf("Pre 훅이 출력했다: %q", out)
	}
	fi, err := os.Stat(filepath.Join(r.ccDir(), askqPrefix+askqID+".json"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("질문 기록이 0600 으로 없다: %v %v", fi, err)
	}
	kids := r.askqChildren()
	if len(kids) != 1 {
		t.Fatalf("질문 도구 자식이 %d개다", len(kids))
	}
	if r.count(http.MethodPost, "/items/card") != 0 {
		t.Fatal("훅이 네트워크로 카드를 열었다 - 자식 몫이다")
	}
	r.runChild(kids[0])
	a := r.cardReq()
	want := askToolID(chatCC, askqID, 0)
	if a.ID != want || !slices.Contains(a.Labels, board.SrcAskTool) || a.Decision == nil || a.Decision.Origin != board.DecisionOriginTool ||
		a.Decision.Recommend != (board.RecommendInput{}) || len(a.Decision.Options) != 2 || a.Decision.Options[0].Name != "빠른 길" {
		t.Fatalf("카드 열기 본문이 다르다: %+v %+v", a, a.Decision)
	}
	if len(r.actBodies()) != 0 {
		t.Fatal("답 없는 질문에 /act 를 보냈다")
	}
	// 같은 자식을 다시 돌려도(일이 끝났다) 카드 열기는 그대로 하나다.
	r.runChild(kids[0])
	if n := r.count(http.MethodPost, "/items/card"); n != 1 {
		t.Fatalf("카드 열기가 %d번이다", n)
	}
}

// Pre 는 서버가 꺼져 있어도 0바이트이고 기록은 남는다(네트워크 0).
func TestAskToolPreIsSilentWhenTheServerIsDown(t *testing.T) {
	r := newAskqRig(t)
	r.srv.Close()
	if out := r.askq(askqID, []map[string]any{askqQ("고르세요", false, "가", "나")}, nil); out != "" {
		t.Fatalf("서버가 꺼졌는데 Pre 가 출력했다: %q", out)
	}
	if _, err := os.Stat(filepath.Join(r.ccDir(), askqPrefix+askqID+".json")); err != nil {
		t.Fatalf("서버가 꺼지면 기록도 안 남는다: %v", err)
	}
	r.runChild(r.askqChildren()[0]) // 자식도 막지 않는다(능력 표지를 못 읽음 - 아무것도 안 씀)
}

// 예/아니오 꼴: 카드 0 · 자식 0 · 질문 표지 1(Pre), Post 의 답이 그 표지를 지운다.
func TestAskToolYesNoMarksInsteadOfACard(t *testing.T) {
	r := newAskqRig(t)
	qs := []map[string]any{askqQ("지금 배포할까요?", false, "Yes, proceed", "No")}
	r.askq(askqID, qs, nil)
	m, ok := r.mark()
	if !ok || m.Shape != judge.ShapeYesNo || m.Turn != askqTurn || m.Seq != askqID {
		t.Fatalf("예/아니오 표지가 다르다: %+v %v", m, ok)
	}
	if len(r.askqChildren()) != 0 || len(r.files(".json")) != 1 {
		t.Fatalf("예/아니오 질문에 자식 · 기록을 남겼다: %v %v", r.askqChildren(), r.files(".json"))
	}
	r.askq(askqID, qs, map[string]string{"지금 배포할까요?": "Yes, proceed"})
	if _, ok := r.mark(); ok {
		t.Fatal("Post 의 답이 표지를 안 지웠다")
	}
	// 다른 호출의 표지는 지우지 않는다.
	r.askq("toolu_other", qs, nil)
	r.askq(askqID, qs, map[string]string{"지금 배포할까요?": "No"})
	if _, ok := r.mark(); !ok {
		t.Fatal("다른 호출의 Post 가 표지를 지웠다")
	}
	if r.count(http.MethodPost, "/items/card") != 0 {
		t.Fatal("예/아니오 질문에 카드를 열었다")
	}
}

// 단일 고름: Post 의 고른 라벨 → choose(via chat · interp tool · 보기 이름 · 대화 결박) 한 번. 다시 돌려도 한 번이다.
func TestAskToolPostChoosesTheLabel(t *testing.T) {
	r := newAskqRig(t)
	qs := []map[string]any{askqQ("배포 방식을 고르세요", false, "빠른 길", "느린 길")}
	r.askq(askqID, qs, nil)
	r.runChild(r.askqChildren()[0])
	r.askq(askqID, qs, map[string]string{"배포 방식을 고르세요": "느린 길"})
	kids := r.askqChildren()
	r.runChild(kids[len(kids)-1])
	acts := r.actBodies()
	if len(acts) != 1 {
		t.Fatalf("/act 가 %d번이다", len(acts))
	}
	b := acts[0]
	if b.Action != board.ActChoose || b.Choice != "느린 길" || len(b.Choices) != 0 || b.Via != "chat" || b.Interp != judge.InterpTool ||
		b.Session != rigSession(chatCC) || b.SessionCC != chatCC || b.Seq == 0 || b.ExpectMark == nil || b.OptsHash == "" {
		t.Fatalf("/act 본문이 다르다: %+v", b)
	}
	if !strings.HasSuffix(r.last(http.MethodPost, "/act").path, "/"+askToolID(chatCC, askqID, 0)+"/act") {
		t.Fatal("/act 가 질문 도구 카드로 안 갔다")
	}
	r.runChild(kids[len(kids)-1])
	if r.actWrites != 1 || len(r.actBodies()) != 1 {
		t.Fatalf("끝난 일을 다시 보냈다: writes=%d bodies=%d", r.actWrites, len(r.actBodies()))
	}
}

// Pre 가 실패해도(기록 · 자식 없음) Post 만으로 카드와 답이 함께 남는다 - 같은 카드 id.
func TestAskToolPostAloneOpensTheCardAndAnswers(t *testing.T) {
	r := newAskqRig(t)
	qs := []map[string]any{askqQ("배포 방식을 고르세요", false, "빠른 길", "느린 길"), askqQ("어느 지역?", false, "서울", "부산")}
	r.askq(askqID, qs, map[string]string{"배포 방식을 고르세요": "빠른 길", "어느 지역?": "부산"})
	kids := r.askqChildren()
	if len(kids) != 1 {
		t.Fatalf("Post 가 자식을 %d개 띄웠다", len(kids))
	}
	r.runChild(kids[0])
	if n := r.count(http.MethodPost, "/items/card"); n != 2 {
		t.Fatalf("카드 열기가 %d번이다 - 질문마다 하나", n)
	}
	acts := r.actBodies()
	if len(acts) != 2 || acts[0].Choice != "빠른 길" || acts[1].Choice != "부산" {
		t.Fatalf("답이 다르다: %+v", acts)
	}
	// Pre 자식이 늦게 돌아도(같은 id) 카드를 새로 안 연다.
	r.runChild(kids[0])
	if n := len(r.opened); n != 2 {
		t.Fatalf("새로 연 카드가 %d장이다", n)
	}
}

// 여럿 고름: 본문 「여럿 고름」 줄, 「, 」로 이은 답은 choices 로.
func TestAskToolMultiSelectSendsChoices(t *testing.T) {
	r := newAskqRig(t)
	qs := []map[string]any{askqQ("과일을 고르세요", true, "사과", "바나나", "배")}
	r.askq(askqID, qs, map[string]string{"과일을 고르세요": "배, 사과"})
	r.runChild(r.askqChildren()[0])
	if a := r.cardReq(); a.Body != board.MultiChoiceLine {
		t.Fatalf("여럿 고름 카드 본문이 %q 다", a.Body)
	}
	acts := r.actBodies()
	if len(acts) != 1 || acts[0].Choice != "" || !slices.Equal(acts[0].Choices, []string{"배", "사과"}) {
		t.Fatalf("여럿 고른 답이 다르다: %+v", acts)
	}
	raw := string(r.last(http.MethodPost, "/act").body)
	if !strings.Contains(raw, `"choices":["배","사과"]`) {
		t.Fatalf("choices 칸이 안 실렸다: %s", raw)
	}
}

// 단일 고름 카드는 여럿 고름 줄이 없다(choices 는 그 줄 있는 카드만 받는다).
func TestAskToolSingleSelectHasNoMultiLine(t *testing.T) {
	r := newAskqRig(t)
	r.askq(askqID, []map[string]any{askqQ("고르세요", false, "가", "나")}, nil)
	r.runChild(r.askqChildren()[0])
	if a := r.cardReq(); a.Body != "" {
		t.Fatalf("단일 고름 카드 본문이 %q 다", a.Body)
	}
}

// Other 자유 글: 채팅 답 규칙(제시 근거 = 이 질문 하나). 보기 이름에 조사 · 어미가 붙은 꼴은 확정(interp exact), 답이 아닌 글은 쓰기 0.
func TestAskToolOtherTextFollowsTheChatRules(t *testing.T) {
	cases := []struct {
		answer string
		acts   int
		interp string
	}{
		{"느린 길로 해", 1, judge.InterpExact},
		{"잘 모르겠다, 설명을 더 해 줘", 0, ""},
	}
	for _, c := range cases {
		t.Run(c.answer, func(t *testing.T) {
			r := newAskqRig(t)
			qs := []map[string]any{askqQ("배포 방식을 고르세요", false, "빠른 길", "느린 길")}
			r.askq(askqID, qs, map[string]string{"배포 방식을 고르세요": c.answer})
			r.runChild(r.askqChildren()[0])
			acts := r.actBodies()
			if len(acts) != c.acts {
				t.Fatalf("/act 가 %d번이다(기대 %d)", len(acts), c.acts)
			}
			if c.acts > 0 && (acts[0].Interp != c.interp || acts[0].Choice != "느린 길") {
				t.Fatalf("Other 답이 다르다: %+v", acts[0])
			}
		})
	}
}

// 취소(Post 없음): 카드는 사람 차례로 남는다 - 닫기 · /act 0.
func TestAskToolCancelLeavesTheCardOpen(t *testing.T) {
	r := newAskqRig(t)
	r.askq(askqID, []map[string]any{askqQ("고르세요", false, "가", "나")}, nil)
	r.runChild(r.askqChildren()[0])
	if len(r.actBodies()) != 0 || len(r.finishes) != 0 || r.cardClosed[askToolID(chatCC, askqID, 0)] {
		t.Fatal("취소된 질문의 카드를 건드렸다")
	}
}

// 옛 서버(ask_tool 표지 없음): 캐시된 표지가 꺼짐을 말하면 훅은 기록 · 자식이 없고, 캐시가 없으면 자식이 새 표지를 보고 기록을 걷는다.
func TestAskToolNeedsTheServerMarker(t *testing.T) {
	r := newAskqRig(t)
	r.hz = `{"ok":true,"asks":true,"act_binding":true,"deliveries":true,"chat_answers":true,"act_ask_hash":true}`
	qs := []map[string]any{askqQ("고르세요", false, "가", "나")}
	r.askq(askqID, qs, nil)
	r.runChild(r.askqChildren()[0])
	if r.count(http.MethodPost, "/items/card") != 0 {
		t.Fatal("표지 없는 서버에 질문 도구 카드를 열었다")
	}
	if _, err := os.Stat(filepath.Join(r.ccDir(), askqPrefix+askqID+".json")); !os.IsNotExist(err) {
		t.Fatalf("표지 없는 서버의 질문 기록이 남았다: %v", err)
	}
	// 이제 캐시(caps.json)가 꺼짐을 안다 - 다음 호출은 기록도 자식도 없다.
	before := len(r.askqChildren())
	r.askq("toolu_second", qs, nil)
	if len(r.askqChildren()) != before {
		t.Fatal("꺼짐을 아는데 자식을 띄웠다")
	}
}

// 사람 손 「예」가 아닌 세션은 카드를 열지 않는다(결정 꼴 카드와 같은 문턱).
func TestAskToolOpensCardsOnlyForAttendedSessions(t *testing.T) {
	r := newAskqRig(t)
	r.attended = "0"
	r.askq(askqID, []map[string]any{askqQ("고르세요", false, "가", "나")}, nil)
	if len(r.askqChildren()) != 0 {
		t.Fatal("사람 손 「예」가 아닌 세션에서 자식을 띄웠다")
	}
}

// 결과 모름(/act 5xx)은 끝내지 않는다: 다음 Stop 자식이 같은 키 · 같은 바이트로 잇는다.
func TestAskToolRetriesThroughTheStopChild(t *testing.T) {
	r := newAskqRig(t)
	r.actQueue = []int{http.StatusBadGateway}
	qs := []map[string]any{askqQ("배포 방식을 고르세요", false, "빠른 길", "느린 길")}
	r.askq(askqID, qs, map[string]string{"배포 방식을 고르세요": "빠른 길"})
	r.runChild(r.askqChildren()[0])
	if r.actWrites != 0 {
		t.Fatal("5xx 를 적힘으로 셌다")
	}
	d, err := turnDir(r.state, agentTestServer, chatCC)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	if got := askqPending(d, chatCC, r.endpoint(), time.Now()); !slices.Equal(got, []string{askqID}) {
		t.Fatalf("남은 일이 %v 다", got)
	}
	r.stop("고르셨군요.", stopTurnNormal)
	r.runChild(r.lastStopChild())
	reqs := r.actBodies()
	if r.actWrites != 1 || len(reqs) != 2 {
		t.Fatalf("Stop 자식이 잇지 않았다: writes=%d sent=%d", r.actWrites, len(reqs))
	}
	var keys []string
	r.mu.Lock()
	for _, q := range r.reqs {
		if strings.HasSuffix(q.path, "/act") {
			keys = append(keys, q.key)
		}
	}
	r.mu.Unlock()
	if keys[0] != keys[1] {
		t.Fatal("재시도가 다른 멱등 키로 갔다")
	}
	if got := askqPending(d, chatCC, r.endpoint(), time.Now()); len(got) != 0 {
		t.Fatalf("끝난 일이 남았다: %v", got)
	}
}

func TestAskqPick(t *testing.T) {
	q := func(multi bool, labels ...string) askqQuestion {
		out := askqQuestion{MultiSelect: multi}
		for _, l := range labels {
			out.Options = append(out.Options, askqOption{Label: l})
		}
		return out
	}
	single, multi := q(false, "빠른 길", "느린 길 (추천)"), q(true, "사과", "배")
	plain := q(false, "기본", "기본 (추천)") // 정규화(끝 「(추천)」 떼기)가 한 이름으로 접는 서로 다른 두 보기
	cases := []struct {
		q         askqQuestion
		ans       string
		picked    []int
		rest      []string
		ambiguous bool
	}{
		{single, "빠른 길", []int{0}, nil, false},
		{single, "느린 길 (추천)", []int{1}, nil, false},
		{single, "느린 길", []int{1}, nil, false},  // 원문 일치가 없고 정규화 결과가 하나뿐 - 보조로 맞춘다
		{single, "빠른 길, 느린 길", nil, nil, false}, // 단일 고름은 가르지 않는다 - Other
		{single, "아무 말", nil, nil, false},
		{multi, "배, 사과", []int{1, 0}, nil, false},
		{multi, "사과, 그리고 다른 것", []int{0}, []string{"그리고 다른 것"}, false}, // 아는 보기는 고르고 나머지는 남긴다
		{multi, "사과, 사과", []int{0}, nil, false},
		{multi, "딴 것", nil, []string{"딴 것"}, false},
		{q(true, "a, b", "c"), "a, b", []int{0}, nil, false}, // 보기에 가름이 있으면 가르지 않는다(답 전체가 한 보기)
		{q(false, "token reset", "key rotate"), "key rotate", []int{1}, nil, false},
		// 막음(정규화가 다른 보기를 접음): 원문 일치를 먼저 본다 - 「기본 (추천)」은 둘째, 「기본」은 첫째다.
		{plain, "기본 (추천)", []int{1}, nil, false},
		{plain, "기본", []int{0}, nil, false},
		{q(true, "기본", "기본 (추천)", "다른 것"), "기본 (추천), 다른 것", []int{1, 2}, nil, false},
		// 원문이 같은 보기가 둘 · 원문 일치 없이 정규화 결과가 둘이면 가를 수 없다(어느 보기인지 지어내지 않는다).
		{q(false, "가", "가"), "가", nil, nil, true},
		{q(false, "가 (추천)", "가(추천)"), "가", nil, nil, true},
		{q(true, "가 (추천)", "가(추천)", "나"), "나, 가", nil, nil, true},
	}
	for _, c := range cases {
		picked, rest, amb := askqPick(c.q, c.ans)
		if !slices.Equal(picked, c.picked) || !slices.Equal(rest, c.rest) || amb != c.ambiguous {
			t.Errorf("askqPick(%q) = %v %q %v, 기대 %v %q %v", c.ans, picked, rest, amb, c.picked, c.rest, c.ambiguous)
		}
	}
}

// 가림이 보기 이름을 겹치게 하면 카드 보기 이름은 서수를 단다(결정 칸이 같은 이름을 거절한다). 겹치지 않으면 그대로다.
func TestAskqOptionNamesOrdinalOnRedactionClash(t *testing.T) {
	clash := askqRedact(askqQuestion{Question: "q", Options: []askqOption{{Label: "token: alpha"}, {Label: "token: beta"}}})
	names := clash.optionNames()
	if len(names) != 2 || !strings.HasPrefix(names[0], "1. ") || !strings.HasPrefix(names[1], "2. ") || strings.Contains(names[0], "alpha") {
		t.Fatalf("겹친 보기 이름이 %q 다", names)
	}
	if _, why := askqDecision(clash); why != "" {
		t.Fatalf("서수 단 결정이 %q 로 거절됐다", why)
	}
	plain := askqItem{Options: []askqOption{{Label: "빠른 길"}, {Label: "느린 길"}}}
	if got := plain.optionNames(); !slices.Equal(got, []string{"빠른 길", "느린 길"}) {
		t.Fatalf("안 겹친 이름이 %q 다", got)
	}
	prefix := askqItem{Options: []askqOption{{Label: "배포"}, {Label: "배포 미루기"}}} // 머리 겹침도 결정 칸이 거절한다
	if got := prefix.optionNames(); got[0] != "1. 배포" || got[1] != "2. 배포 미루기" {
		t.Fatalf("머리 겹친 이름이 %q 다", got)
	}
}

// 중요(가린 뒤 맞댐): 고른 보기는 가리기 전 원문으로 정한다. 「token reset」 · 「key rotate」를 여럿 고르면 choices 둘(가린 이름),
// 「token: alpha」 · 「token: beta」 단일 고름은 서수 단 카드가 열리고 고른 보기의 서수 이름으로 choose 한다.
func TestAskToolPicksBeforeRedaction(t *testing.T) {
	t.Run("여럿 고름", func(t *testing.T) {
		r := newAskqRig(t)
		qs := []map[string]any{askqQ("무엇을 할까요", true, "token reset", "key rotate", "그대로 둠")}
		r.askq(askqID, qs, map[string]string{"무엇을 할까요": "token reset, key rotate"})
		r.runChild(r.askqChildren()[0])
		acts := r.actBodies()
		want := askqRedact(askqQuestion{Options: []askqOption{{Label: "token reset"}, {Label: "key rotate"}}}).optionNames()
		if len(acts) != 1 || acts[0].Action != board.ActChoose || acts[0].Interp != judge.InterpTool || !slices.Equal(acts[0].Choices, want) {
			t.Fatalf("여럿 고른 답이 %+v 다(기대 choices %q)", acts, want)
		}
		if raw, _ := os.ReadFile(filepath.Join(r.ccDir(), askqPrefix+askqID+".json")); bytes.Contains(raw, []byte("reset")) {
			t.Fatalf("기록에 원문이 남았다: %s", raw)
		}
	})
	t.Run("단일 고름 · 가림이 겹침", func(t *testing.T) {
		r := newAskqRig(t)
		qs := []map[string]any{askqQ("어느 토큰?", false, "token: alpha", "token: beta")}
		r.askq(askqID, qs, map[string]string{"어느 토큰?": "token: beta"})
		r.runChild(r.askqChildren()[0])
		if r.count(http.MethodPost, "/items/card") != 1 {
			t.Fatal("가림으로 겹친 보기의 카드가 안 열렸다")
		}
		acts := r.actBodies()
		if len(acts) != 1 || acts[0].Choice != r.cardReq().Decision.Options[1].Name || !strings.HasPrefix(acts[0].Choice, "2. ") {
			t.Fatalf("고른 답이 %+v 다", acts)
		}
	})
}

// 여럿 고름에 보기 아닌 조각이 섞이면 아는 보기는 choices 로 고르고 나머지 글은 인용으로 싣는다(Other 글을 잃지 않는다).
func TestAskToolMultiSelectKeepsTheOtherText(t *testing.T) {
	r := newAskqRig(t)
	qs := []map[string]any{askqQ("과일을 고르세요", true, "사과", "바나나", "배")}
	r.askq(askqID, qs, map[string]string{"과일을 고르세요": "사과, 그리고 망고"})
	r.runChild(r.askqChildren()[0])
	acts := r.actBodies()
	if len(acts) != 1 || !slices.Equal(acts[0].Choices, []string{"사과"}) || acts[0].Interp != judge.InterpTool || acts[0].Quote != "그리고 망고" {
		t.Fatalf("섞인 답이 %+v 다", acts)
	}
}

// Other 자유 글이 채팅 답 규칙에서 후보(확인 줄로 굳히는 답 - 조건이 남은 「느린 길로 하되 내일」)로 읽히면 적지 않는다(확인 줄이 대화에
// 안 보여 매달린다).
func TestAskToolOtherTextNeverWritesACandidate(t *testing.T) {
	r := newAskqRig(t)
	qs := []map[string]any{askqQ("배포 방식을 고르세요", false, "빠른 길", "느린 길")}
	r.askq(askqID, qs, map[string]string{"배포 방식을 고르세요": "느린 길로 하되 내일"})
	r.runChild(r.askqChildren()[0])
	if acts := r.actBodies(); len(acts) != 0 {
		t.Fatalf("Other 글이 /act 를 보냈다: %+v", acts)
	}
}

// 가림이 바꾼 Other 자유 글은 가린 보기 이름과 맞대지 않는다 - 「token zzz로 해」가 가려 「token •••」 보기(원문 token reset)를 고르지 않는다.
func TestAskToolMaskedOtherTextNeverMatchesAMaskedOption(t *testing.T) {
	r := newAskqRig(t)
	qs := []map[string]any{askqQ("무엇을 할까요", false, "token reset", "그대로 둠")}
	r.askq(askqID, qs, map[string]string{"무엇을 할까요": "token zzz로 해"})
	r.runChild(r.askqChildren()[0])
	if acts := r.actBodies(); len(acts) != 0 {
		t.Fatalf("가린 Other 글이 보기를 골랐다: %+v", acts)
	}
}

// askqState 는 이 rig 의 질문 도구 처리 상태다.
func (r *chatRig) askqState(id string) askqState {
	r.t.Helper()
	var st askqState
	raw, err := os.ReadFile(filepath.Join(r.ccDir(), askqPrefix+id+askqStateSuffix))
	if err != nil || json.Unmarshal(raw, &st) != nil {
		r.t.Fatalf("처리 상태를 못 읽었다: %v", err)
	}
	return st
}

// 보내기 전 실패(스냅숏을 못 읽음)는 시도로 세도 「보냄」이 아니다: 그 뒤 첫 /act 의 403 은 이 대화의 채팅 답 거절(forbidden)이다.
func TestAskToolFirstSendForbiddenAfterASnapshotFailure(t *testing.T) {
	r := newAskqRig(t)
	qs := []map[string]any{askqQ("배포 방식을 고르세요", false, "빠른 길", "느린 길")}
	r.askq(askqID, qs, nil)
	r.runChild(r.askqChildren()[0]) // 카드를 연다
	r.askq(askqID, qs, map[string]string{"배포 방식을 고르세요": "빠른 길"})
	kid := r.askqChildren()[len(r.askqChildren())-1]
	r.mu.Lock()
	r.noticesQ = []string{""} // 첫 스냅숏 503
	r.mu.Unlock()
	r.runChild(kid)
	if st := r.askqState(askqID); st.Items[0].Tries != 1 || st.Items[0].Body != nil {
		t.Fatalf("스냅숏 실패 뒤 상태가 %+v 다", st.Items[0])
	}
	r.actQueue = []int{http.StatusForbidden}
	r.runChild(kid)
	if st := r.askqState(askqID); st.Items[0].Result != askqForbidden {
		t.Fatalf("첫 보냄의 403 이 %q 다(기대 %q)", st.Items[0].Result, askqForbidden)
	}
}

// 중요(취소 뒤 되물음): 같은 대화가 같은 질문을 다시 물으면 새 카드가 답 없는 앞 카드를 대체로 닫는다(finish dropped). 다른 질문 · 이 기기
// 기록에 답이 적힌 앞 카드는 닫지 않는다. 여럿 고름 카드도 같은 규칙이다(물음 지문이 「여럿 고름」 줄까지 같다).
func TestAskToolSupersedesTheCancelledSameQuestion(t *testing.T) {
	for _, multi := range []bool{false, true} {
		r := newAskqRig(t)
		qs := []map[string]any{askqQ("배포 방식을 고르세요", multi, "빠른 길", "느린 길")}
		r.askq("toolu_first", qs, nil) // Esc 취소 - Post 없음
		r.runChild(r.askqChildren()[0])
		first := askToolID(chatCC, "toolu_first", 0)
		r.askq("toolu_other", []map[string]any{askqQ("다른 질문", multi, "가", "나")}, nil)
		r.runChild(r.askqChildren()[1])
		if len(r.finishes) != 0 {
			t.Fatalf("multi=%v: 다른 질문이 앞 카드를 닫았다: %v", multi, r.finishes)
		}
		r.askq("toolu_second", qs, nil)
		r.runChild(r.askqChildren()[2])
		if !slices.Equal(r.finishes, []string{first}) {
			t.Fatalf("multi=%v: 같은 질문의 되물음이 닫은 카드 %v (기대 [%s])", multi, r.finishes, first)
		}
		if !r.cardClosed[first] || r.cardClosed[askToolID(chatCC, "toolu_second", 0)] {
			t.Fatalf("multi=%v: 닫힘이 다르다: %v", multi, r.cardClosed)
		}
	}
	// 한 호출에 같은 질문이 둘이면 서로를 대체하지 않는다(이 호출의 카드).
	twin := newAskqRig(t)
	same := askqQ("배포 방식을 고르세요", false, "빠른 길", "느린 길")
	twin.askq("toolu_twin", []map[string]any{same, same}, nil)
	twin.runChild(twin.askqChildren()[0])
	if len(twin.opened) != 2 || len(twin.finishes) != 0 {
		t.Fatalf("한 호출의 같은 질문 둘: opened=%v finishes=%v", twin.opened, twin.finishes)
	}
	// 앞 호출의 답이 기록에 있다(정산이 아직 안 닿음 - /act 5xx) - 되물음이 그 카드를 닫지 않는다.
	r := newAskqRig(t)
	qs := []map[string]any{askqQ("배포 방식을 고르세요", false, "빠른 길", "느린 길")}
	r.actQueue = []int{http.StatusBadGateway}
	r.askq("toolu_first", qs, map[string]string{"배포 방식을 고르세요": "빠른 길"})
	r.runChild(r.askqChildren()[0])
	r.askq("toolu_second", qs, nil)
	r.runChild(r.askqChildren()[1])
	if len(r.finishes) != 0 {
		t.Fatalf("답이 기다리는 앞 카드를 닫았다: %v", r.finishes)
	}
}

// 카드를 연 뒤 대체 스냅숏을 못 읽었으면(Swept 거짓) Esc 길(답 없음)에서도 남은 일로 한 번 더 남아, 다음 자식이 앞 카드를 대체로 닫는다.
// 두 번 다 못 읽으면 놓는다(매 Stop 이 자식을 띄우지 않게).
func TestAskToolRetriesTheMissedSupersedeOnce(t *testing.T) {
	r := newAskqRig(t)
	qs := []map[string]any{askqQ("배포 방식을 고르세요", false, "빠른 길", "느린 길")}
	r.askq("toolu_first", qs, nil)
	r.runChild(r.askqChildren()[0])
	first := askToolID(chatCC, "toolu_first", 0)
	r.askq("toolu_second", qs, nil) // Esc 뒤 같은 질문 - 대체 스냅숏이 503
	kid := r.askqChildren()[1]
	r.mu.Lock()
	r.noticesQ = []string{""}
	r.mu.Unlock()
	r.runChild(kid)
	d, err := turnDir(r.state, agentTestServer, chatCC)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	if st := r.askqState("toolu_second"); st.Items[0].Card == "" || st.Swept || st.SweepMiss != 1 || len(r.finishes) != 0 {
		t.Fatalf("스냅숏 실패 뒤 상태 %+v · 닫음 %v", st, r.finishes)
	}
	if got := askqPending(d, chatCC, r.endpoint(), time.Now()); !slices.Equal(got, []string{"toolu_second"}) {
		t.Fatalf("대체를 못 한 기록이 남은 일이 아니다: %v", got)
	}
	r.runChild(kid)
	if !slices.Equal(r.finishes, []string{first}) || !r.askqState("toolu_second").Swept {
		t.Fatalf("다시 한 대체가 닫은 카드 %v (기대 [%s])", r.finishes, first)
	}
	if got := askqPending(d, chatCC, r.endpoint(), time.Now()); len(got) != 0 {
		t.Fatalf("대체를 마친 기록이 남은 일 %v 다", got)
	}
	// 두 번 다 못 읽으면 놓는다.
	r2 := newAskqRig(t)
	r2.askq("toolu_x", qs, nil)
	r2.mu.Lock()
	r2.noticesQ = []string{"", ""}
	r2.mu.Unlock()
	r2.runChild(r2.askqChildren()[0])
	r2.runChild(r2.askqChildren()[0])
	d2, err := turnDir(r2.state, agentTestServer, chatCC)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.close()
	if st := r2.askqState("toolu_x"); st.Swept || st.SweepMiss != askqSweepTries {
		t.Fatalf("두 번 못 읽은 상태 %+v", st)
	}
	if got := askqPending(d2, chatCC, r2.endpoint(), time.Now()); len(got) != 0 {
		t.Fatalf("두 번 못 읽은 기록이 아직 남은 일 %v 다", got)
	}
}

// 작음(대체 앞 답): Pre 자식이 카드를 못 열었으면(돌지 못함 · 결과 모름) Post 자식이 카드를 열고 바로 답한다 - 고르기는 같은 Tx 에서 새 카드를 닫으므로,
// 대체는 답 **앞**이어야 새 카드가 열린 물음에 보여 Esc 로 취소된 앞 카드를 닫는다. Pre 의 대체 스냅숏이 실패해 Post 자식이 다시 하는 길도
// 같다.
func TestAskToolSupersedesBeforeTheAnswerClosesTheNewCard(t *testing.T) {
	qs := []map[string]any{askqQ("배포 방식을 고르세요", false, "빠른 길", "느린 길")}
	ans := map[string]string{"배포 방식을 고르세요": "느린 길"}
	for _, c := range []struct {
		name string
		pre  func(r *chatRig) // 둘째 호출의 Pre 자식이 겪는 일
	}{
		{"Pre 자식이 카드를 못 엶(돌지 못함)", func(r *chatRig) {}},
		{"Pre 의 대체 스냅숏 실패", func(r *chatRig) {
			r.mu.Lock()
			r.noticesQ = []string{""}
			r.mu.Unlock()
			r.runChild(r.askqChildren()[1])
		}},
	} {
		r := newAskqRig(t)
		r.pickCloses = true
		r.askq("toolu_first", qs, nil) // Esc 취소 - Post 없음
		r.runChild(r.askqChildren()[0])
		first, second := askToolID(chatCC, "toolu_first", 0), askToolID(chatCC, "toolu_second", 0)
		r.askq("toolu_second", qs, nil)
		c.pre(r)
		if len(r.finishes) != 0 {
			t.Fatalf("%s: Pre 자식이 이미 닫았다: %v", c.name, r.finishes)
		}
		r.askq("toolu_second", qs, ans)
		kids := r.askqChildren()
		r.runChild(kids[len(kids)-1])
		if !slices.Equal(r.finishes, []string{first}) || !r.cardClosed[second] || len(r.actsTo(second)) != 1 {
			t.Fatalf("%s: 닫은 카드 %v (기대 [%s]) · 새 카드 닫힘 %v · 새 카드 /act %d", c.name, r.finishes, first, r.cardClosed[second],
				len(r.actsTo(second)))
		}
		if st := r.askqState("toolu_second"); !st.Done || !st.Swept {
			t.Fatalf("%s: 끝 상태 %+v", c.name, st)
		}
	}
}

// 작음(대체가 기한을 먹음): 대체는 답 앞이라, 답이 기다리는 질문이 있으면 대체는 자식 기한에서 답 몫(askqAnswerReserve)을 뺀 하위 기한 안에서만
// 한다. 대체 몫이 모자라면(여기서는 0) 못 한 시도로 세고(다음 자식이 다시 한다) 답은 그대로 적는다 - 사람이 고른 답이 best-effort 인 대체
// 뒤에서 기한을 잃지 않는다.
func TestAskToolAnswersWhenTheSupersedeEatsTheDeadline(t *testing.T) {
	qs := []map[string]any{askqQ("배포 방식을 고르세요", false, "빠른 길", "느린 길")}
	r := newAskqRig(t)
	r.pickCloses = true
	r.askq("toolu_first", qs, nil) // Esc 취소 - Post 없음
	r.runChild(r.askqChildren()[0])
	second := askToolID(chatCC, "toolu_second", 0)
	r.askq("toolu_second", qs, map[string]string{"배포 방식을 고르세요": "느린 길"}) // Pre 자식은 못 돌았다 - Post 자식이 열고 답한다
	// 대체의 닫기(앞 카드 finish)가 선다 - 대체가 하위 기한 없이 돌면 그 요청이 자식 기한을 다 먹고 답을 못 적는다. 자식 기한은 답 몫
	// (askqAnswerReserve)보다 짧게 둔다 - 대체 몫이 없으니 고친 길은 대체를 보내지도 않는다.
	hold := make(chan struct{})
	r.mu.Lock()
	r.gates = map[string]chan struct{}{"POST /finish": hold}
	r.mu.Unlock()
	t.Cleanup(func() { close(hold) })
	old := settleChildDeadline
	settleChildDeadline = 3 * time.Second
	t.Cleanup(func() { settleChildDeadline = old })
	kids := r.askqChildren()
	r.runChild(kids[len(kids)-1])
	if len(r.actsTo(second)) != 1 || !r.cardClosed[second] {
		t.Fatalf("대체가 기한을 먹은 뒤 새 카드 /act %d · 닫힘 %v - 답을 적어야 한다", len(r.actsTo(second)), r.cardClosed[second])
	}
	if st := r.askqState("toolu_second"); st.Swept || st.SweepMiss != 1 || len(r.finishes) != 0 {
		t.Fatalf("하위 기한을 넘긴 대체 뒤 상태 %+v · 닫음 %v - 못 한 시도 하나여야 한다", st, r.finishes)
	}
}

// 작음(빈 자식): 대체가 남은 일인데 자식이 대체까지 못 가면(서버가 꺼짐 · 세션 좌표를 못 얻음) 그것도 못 한 시도로 센다 - askqSweepTries 에
// 닿으면 남은 일이 아니어서 매 Stop 이 할 일 없는 자식을 띄우지 않는다. 이 대화의 채팅 답이 꺼졌으면 그 기록은 꺼진 동안 이 실행의 일이 아니다
// (askqOurs) - 셀 것 없이 곧바로 남은 일이 아니다.
func TestAskToolCountsAChildThatCannotReachTheSupersede(t *testing.T) {
	qs := []map[string]any{askqQ("배포 방식을 고르세요", false, "빠른 길", "느린 길")}
	for _, c := range []struct {
		name string
		cut  func(r *chatRig, d *privDir)
	}{
		{"서버 꺼짐", func(r *chatRig, d *privDir) { r.srv.Close() }},
		{"세션 좌표 못 얻음", func(r *chatRig, d *privDir) {
			r.mu.Lock()
			r.sessStatus = http.StatusServiceUnavailable
			r.mu.Unlock()
		}},
	} {
		r := newAskqRig(t)
		r.askq(askqID, qs, nil)
		r.mu.Lock()
		r.noticesQ = []string{""} // 카드는 열고 대체 스냅숏은 못 읽는다(못 한 시도 1)
		r.mu.Unlock()
		kid := r.askqChildren()[0]
		r.runChild(kid)
		d, err := turnDir(r.state, agentTestServer, chatCC)
		if err != nil {
			t.Fatal(err)
		}
		if st := r.askqState(askqID); st.Items[0].Card == "" || st.Swept || st.SweepMiss != 1 {
			t.Fatalf("%s: 스냅숏 실패 뒤 상태 %+v", c.name, st)
		}
		c.cut(r, d)
		r.runChild(kid)
		if st := r.askqState(askqID); st.Swept || st.SweepMiss != askqSweepTries {
			t.Fatalf("%s: 대체까지 못 간 자식 뒤 상태 %+v - 못 한 시도로 세야 한다", c.name, st)
		}
		if got := askqPending(d, chatCC, r.endpoint(), time.Now()); len(got) != 0 {
			t.Fatalf("%s: 시도를 다 쓴 기록이 아직 남은 일 %v 다", c.name, got)
		}
		d.close()
	}
}

// 카드를 다 열고 답이 없는 기록(Esc 취소)은 남은 일이 아니다 - 매 Stop 이 자식을 띄우지 않는다. 카드를 못 연 기록은 남은 일이다.
func TestAskqPendingSkipsOpenedUnansweredCards(t *testing.T) {
	r := newAskqRig(t)
	qs := []map[string]any{askqQ("고르세요", false, "가", "나")}
	r.askq(askqID, qs, nil)
	d, err := turnDir(r.state, agentTestServer, chatCC)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	if got := askqPending(d, chatCC, r.endpoint(), time.Now()); !slices.Equal(got, []string{askqID}) {
		t.Fatalf("카드를 아직 안 연 기록의 남은 일이 %v 다", got)
	}
	r.runChild(r.askqChildren()[0])
	if got := askqPending(d, chatCC, r.endpoint(), time.Now()); len(got) != 0 {
		t.Fatalf("카드를 열고 답 없는 기록이 남은 일 %v 다", got)
	}
	stops := func() int {
		n := 0
		for _, a := range r.spawned {
			if slices.Contains(a, "--stop") {
				n++
			}
		}
		return n
	}
	before := stops()
	r.stop("끝났다.", stopTurnNormal)
	if stops() != before {
		t.Fatal("답 없는 질문 기록이 Stop 자식을 띄웠다")
	}
}

// 옛 서버로 내렸어도 앞서 연 카드가 있으면 기록을 지우지 않고 표지 없음(nocap)으로 끝낸다 - 카드는 사람 차례로 남는다.
func TestAskToolKeepsTheRecordOfAnOpenedCardOnDowngrade(t *testing.T) {
	r := newAskqRig(t)
	qs := []map[string]any{askqQ("배포 방식을 고르세요", false, "빠른 길", "느린 길")}
	r.askq(askqID, qs, nil)
	r.runChild(r.askqChildren()[0])
	r.hz = `{"ok":true,"asks":true,"act_binding":true,"deliveries":true,"chat_answers":true,"act_ask_hash":true}`
	root, err := turnRoot(r.state, agentTestServer)
	if err != nil {
		t.Fatal(err)
	}
	_ = root.remove("caps.json") // 캐시된 표지를 버려 자식이 새로 읽게
	root.close()
	r.askq(askqID, qs, map[string]string{"배포 방식을 고르세요": "빠른 길"})
	r.runChild(r.askqChildren()[len(r.askqChildren())-1])
	if _, err := os.Stat(filepath.Join(r.ccDir(), askqPrefix+askqID+".json")); err != nil {
		t.Fatalf("연 카드가 있는 기록을 지웠다: %v", err)
	}
	if st := r.askqState(askqID); !st.Done || st.Items[0].Result != askqNoCap || len(r.actBodies()) != 0 {
		t.Fatalf("옛 서버 끝이 다르다: %+v acts=%d", st, len(r.actBodies()))
	}
}

func TestAskqDecisionShapes(t *testing.T) {
	if _, why := askqDecision(askqItem{Question: "할까요?", Options: []askqOption{{Label: "네"}, {Label: "아니요"}}}); why != askqYesNo {
		t.Fatalf("예/아니오가 %q 다", why)
	}
	if _, why := askqDecision(askqItem{Question: "q", Options: []askqOption{{Label: "하나"}}}); why != askqInvalid {
		t.Fatalf("보기 하나가 %q 다", why)
	}
	if _, why := askqDecision(askqItem{Question: "q", Multi: true, Options: []askqOption{{Label: "a, b"}, {Label: "c"}}}); why != askqInvalid {
		t.Fatalf("가름 든 여럿 고름 보기가 %q 다", why)
	}
	in, why := askqDecision(askqItem{Question: "q", Options: []askqOption{{Label: "가"}, {Label: "나", Description: "설명"}}})
	if why != "" || in.Options[0].Body != askqNoBody || in.Origin != board.DecisionOriginTool || len(board.CheckDecision(in)) != 0 {
		t.Fatalf("고르는 질문의 결정이 다르다: %+v %q", in, why)
	}
}

func TestSettleArgsAskq(t *testing.T) {
	if !settleArgsOK(chatCC, "", "", askqID, false) || settleArgsOK(chatCC, "", "", "../x", false) ||
		settleArgsOK(chatCC, "1-ab", "", askqID, false) || settleArgsOK("", "", "", askqID, true) {
		t.Fatal("--askq 인자 꼴 판정이 다르다")
	}
}

// ── R4 처방: 사람이 본 물음에 결박 · 먼저 고른 카드 · 가를 수 없는 답 · 가린 질문 대체 · 긴 장애 · 여럿 고름 예/아니오 ──

// editOpened 는 연 카드 id 의 결정 칸을 f 로 고친다(보드에서 카드 질문 · 설명을 고친 꼴 - autoOpen 스냅숏이 고친 물음으로 지문을 낸다).
func (r *chatRig) editOpened(id string, f func(in *board.DecisionInput)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	in := r.openedDec[id]
	in.Options = slices.Clone(in.Options)
	f(&in)
	r.openedDec[id] = in
}

// chooseOnBoard 는 보드가 연 카드 id 를 먼저 골라 닫은 꼴이다: 열린 물음에서 빠지고 최근 고름(recent_chosen)에 실린다. truncated 면 최근 고름
// 목록이 상한에 잘려 그 카드가 안 실린다.
func (r *chatRig) chooseOnBoard(id string, truncated bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cardClosed[id] = true
	recent := ""
	if !truncated {
		card := askCardComposed(id, r.openedTitle[id], r.openedFree[id], r.openedDec[id])
		recent = strings.TrimSuffix(card, "}") + fmt.Sprintf(`,"chosen_at":%q,"via":"board"}`, time.Now().UTC().Format(time.RFC3339Nano))
	}
	r.notices = fmt.Sprintf(`{"notes":[],"asks":{"for_cc":"FORCC","open":[],"queue_takeable":[],"recent_chosen":[%s],"recent_chosen_truncated":%v,`+
		`"deliveries":DELIV}}`, recent, truncated)
}

// 막음(사람이 본 물음에 결박): 도구 창이 떠 있는 동안 카드의 질문 · 보기 설명 · 제목이 고쳐지거나(보기 이름은 그대로) 차례 · 세대가 바뀌면
// 옛 물음에 고른 답을 새 물음의 답으로 확정하지 않는다 - /act 0, 카드는 사람 차례로 남고 끝 까닭은 changed.
func TestAskToolAnswerIsBoundToTheShownQuestion(t *testing.T) {
	qs := []map[string]any{askqQ("배포 방식을 고르세요", false, "빠른 길", "느린 길")}
	for _, c := range []struct {
		name string
		edit func(r *chatRig, id string)
	}{
		{"질문", func(r *chatRig, id string) {
			r.editOpened(id, func(in *board.DecisionInput) { in.Question = "롤백 방식을 고르세요" })
		}},
		{"보기 설명", func(r *chatRig, id string) {
			r.editOpened(id, func(in *board.DecisionInput) { in.Options[1].Body = "운영 DB 를 지우고 다시 만든다" })
		}},
		{"제목", func(r *chatRig, id string) { r.mu.Lock(); r.openedTitle[id] = "다른 제목"; r.mu.Unlock() }},
		{"세대", func(r *chatRig, id string) { r.mu.Lock(); r.openMark = 21; r.mu.Unlock() }},
		{"차례", func(r *chatRig, id string) { r.mu.Lock(); r.openTurn = 12; r.mu.Unlock() }},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newAskqRig(t)
			r.askq(askqID, qs, nil)
			r.runChild(r.askqChildren()[0]) // 카드를 열고 처음 본 차례 · 세대를 적는다
			id := askToolID(chatCC, askqID, 0)
			if st := r.askqState(askqID); st.Items[0].Seen == nil {
				t.Fatalf("Pre 자식이 처음 본 차례 · 세대를 안 적었다: %+v", st.Items[0])
			}
			c.edit(r, id)
			r.askq(askqID, qs, map[string]string{"배포 방식을 고르세요": "느린 길"})
			kids := r.askqChildren()
			r.runChild(kids[len(kids)-1])
			if acts := r.actBodies(); len(acts) != 0 {
				t.Fatalf("고쳐진 물음에 옛 답을 적었다: %+v", acts)
			}
			if st := r.askqState(askqID); !st.Items[0].Done || st.Items[0].Result != askqChanged || r.cardClosed[id] {
				t.Fatalf("끝 상태 %+v · 닫힘 %v", st.Items[0], r.cardClosed[id])
			}
		})
	}
	// 고치지 않았으면 같은 길이 답을 적는다(위 빨강이 결박 때문이라는 대조).
	r := newAskqRig(t)
	r.askq(askqID, qs, nil)
	r.runChild(r.askqChildren()[0])
	r.askq(askqID, qs, map[string]string{"배포 방식을 고르세요": "느린 길"})
	kids := r.askqChildren()
	r.runChild(kids[len(kids)-1])
	if acts := r.actBodies(); len(acts) != 1 || acts[0].Choice != "느린 길" {
		t.Fatalf("고치지 않은 물음의 답이 %+v 다", acts)
	}
}

// 막음(보드가 먼저 고름): 보드에서 A 를 고른 뒤 도구에서 B 를 고르면 그 카드는 최근 고름에 있다 - 찾아 /act 로 보내 서버가 엇갈림
// (conflict)으로 남기게 하고(보드 [정정]의 재료), 엇갈림 한 줄을 대화에 알린다. 최근 고름 목록이 잘려 안 보이면 gone 이 아니라 결과 모름이다.
func TestAskToolAnswerReachesACardTheBoardChoseFirst(t *testing.T) {
	qs := []map[string]any{askqQ("배포 방식을 고르세요", false, "빠른 길", "느린 길")}
	t.Run("엇갈림", func(t *testing.T) {
		r := newAskqRig(t)
		r.actOutcome = "conflict"
		r.askq(askqID, qs, nil)
		r.runChild(r.askqChildren()[0])
		id := askToolID(chatCC, askqID, 0)
		r.chooseOnBoard(id, false)
		r.askq(askqID, qs, map[string]string{"배포 방식을 고르세요": "느린 길"})
		kids := r.askqChildren()
		r.runChild(kids[len(kids)-1])
		acts := r.actsTo(id)
		if len(acts) != 1 || acts[0]["choice"] != "느린 길" || acts[0]["take_queue"] == true {
			t.Fatalf("보드가 먼저 고른 카드에 도구 답을 안 보냈다: %+v", acts)
		}
		if st := r.askqState(askqID); st.Items[0].Result != askqWritten || st.Items[0].Outcome != "conflict" {
			t.Fatalf("끝 상태 %+v", st.Items[0])
		}
		notes, _ := filepath.Glob(filepath.Join(r.ccDir(), "n-*.json"))
		if len(notes) != 1 {
			t.Fatalf("엇갈림 알림 줄이 %d개다", len(notes))
		}
		if raw, _ := os.ReadFile(notes[0]); !bytes.Contains(raw, []byte(id)) {
			t.Fatalf("엇갈림 알림 줄이 그 카드가 아니다: %s", raw)
		}
	})
	t.Run("최근 고름 잘림", func(t *testing.T) {
		r := newAskqRig(t)
		r.askq(askqID, qs, nil)
		r.runChild(r.askqChildren()[0])
		r.chooseOnBoard(askToolID(chatCC, askqID, 0), true)
		r.askq(askqID, qs, map[string]string{"배포 방식을 고르세요": "느린 길"})
		kids := r.askqChildren()
		r.runChild(kids[len(kids)-1])
		if st := r.askqState(askqID); st.Items[0].Done || st.Items[0].Tries != 1 || len(r.actBodies()) != 0 {
			t.Fatalf("잘린 목록에서 안 보인 카드를 끝냈다: %+v", st.Items[0])
		}
	})
}

// 막음(가를 수 없는 답): 한 호출에 질문 글이 같고 머리만 다른 두 질문은 답(키가 질문 글)이 어느 질문의 것인지 모른다 - 둘 다 적지 않는다.
// 서로 다른 보기 「기본」 · 「기본 (추천)」은 원문으로 가른다 - 둘째를 고르면 둘째다.
func TestAskToolNeverGuessesAnAmbiguousAnswer(t *testing.T) {
	t.Run("같은 질문 글", func(t *testing.T) {
		r := newAskqRig(t)
		other := askqQ("어느 쪽?", false, "가", "나")
		other["header"] = "다른 머리"
		qs := []map[string]any{askqQ("어느 쪽?", false, "가", "나"), other}
		r.askq(askqID, qs, map[string]string{"어느 쪽?": "가"})
		r.runChild(r.askqChildren()[0])
		if n := r.count(http.MethodPost, "/items/card"); n != 2 {
			t.Fatalf("카드 열기가 %d번이다", n)
		}
		if acts := r.actBodies(); len(acts) != 0 {
			t.Fatalf("어느 질문의 답인지 모르는 답을 적었다: %+v", acts)
		}
		for i, is := range r.askqState(askqID).Items {
			if !is.Done || is.Result != askqAmbiguous {
				t.Fatalf("질문 %d 의 끝 상태 %+v", i, is)
			}
		}
	})
	t.Run("같은 보기 둘", func(t *testing.T) {
		r := newAskqRig(t)
		qs := []map[string]any{askqQ("어느 쪽?", false, "가", "가")}
		r.askq(askqID, qs, map[string]string{"어느 쪽?": "가"})
		r.runChild(r.askqChildren()[0])
		if acts := r.actBodies(); len(acts) != 0 {
			t.Fatalf("어느 보기인지 모르는 답을 적었다: %+v", acts)
		}
		if is := r.askqState(askqID).Items[0]; !is.Done || is.Result != askqAmbiguous {
			t.Fatalf("끝 상태 %+v", is)
		}
	})
	t.Run("기본 · 기본 (추천)", func(t *testing.T) {
		r := newAskqRig(t)
		qs := []map[string]any{askqQ("설정은?", false, "기본", "기본 (추천)")}
		r.askq(askqID, qs, map[string]string{"설정은?": "기본 (추천)"})
		r.runChild(r.askqChildren()[0])
		acts := r.actBodies()
		if len(acts) != 1 || acts[0].Choice != r.cardReq().Decision.Options[1].Name {
			t.Fatalf("둘째 보기를 골랐는데 %+v 다(카드 보기 %+v)", acts, r.cardReq().Decision.Options)
		}
	})
}

// 중요(가림이 바꾼 질문): 같은 대화에서 대상 메일 주소만 다른 두 질문은 가린 뒤 제목 · 질문 · 보기가 같아진다 - 둘째 카드가 답 없는 첫째
// 카드를 대체로 닫지 않는다.
func TestAskToolRedactedQuestionNeverSupersedes(t *testing.T) {
	r := newAskqRig(t)
	r.askq("toolu_first", []map[string]any{askqQ("alice@example.com 에게 보낼까요?", false, "보냄", "보류")}, nil)
	r.runChild(r.askqChildren()[0])
	r.askq("toolu_second", []map[string]any{askqQ("bob@example.com 에게 보낼까요?", false, "보냄", "보류")}, nil)
	kids := r.askqChildren()
	r.runChild(kids[len(kids)-1])
	if r.count(http.MethodPost, "/items/card") != 2 {
		t.Fatal("두 질문의 카드가 안 열렸다")
	}
	if a, b := r.openedTitle[askToolID(chatCC, "toolu_first", 0)], r.openedTitle[askToolID(chatCC, "toolu_second", 0)]; a != b {
		t.Fatalf("시험 전제: 가린 두 제목이 같아야 한다(%q · %q)", a, b)
	}
	if len(r.finishes) != 0 {
		t.Fatalf("가림으로 같아 보인 다른 질문의 카드를 닫았다: %v", r.finishes)
	}
	if st := r.askqState("toolu_second"); !st.Swept {
		t.Fatalf("대체를 해 본 것으로 안 셌다: %+v", st)
	}
}

// postWhileDown 은 Pre 자식이 카드를 연 뒤 서버가 꺼진 동안 Post 가 답한 꼴이다(Post 자식은 능력 표지를 못 읽어 아무것도 안 쓴다). 기록 파일을
// age 만큼 늙힌다.
func postWhileDown(t *testing.T, r *chatRig, qs []map[string]any, ans map[string]string, age time.Duration) string {
	t.Helper()
	r.askq(askqID, qs, nil)
	r.runChild(r.askqChildren()[0])
	r.mu.Lock()
	hz := r.hz
	r.hz = "down"
	r.mu.Unlock()
	r.askq(askqID, qs, ans)
	kids := r.askqChildren()
	r.runChild(kids[len(kids)-1])
	r.mu.Lock()
	r.hz = hz
	r.mu.Unlock()
	if len(r.actBodies()) != 0 {
		t.Fatal("시험 전제: 서버가 꺼진 동안 답을 적었다")
	}
	at := time.Now().Add(-age)
	if err := os.Chtimes(filepath.Join(r.ccDir(), askqPrefix+askqID+".json"), at, at); err != nil {
		t.Fatal(err)
	}
	return askToolID(chatCC, askqID, 0)
}

// 중요(긴 장애): 서버가 한 시간 넘게 꺼져 있어도 사람이 고른 답은 보존 기한 안에서 이어 적는다 - 그 대화의 Stop 자식이 잇고, 대화가
// 끝났으면 기기 훑기가 적어 둔 세션 행으로 잇는다. 보존 기한까지 못 적으면 지우기 전에 「연결할 카드 미확인」 표지를 남긴다.
func TestAskToolKeepsAnAnswerThroughALongOutage(t *testing.T) {
	qs := []map[string]any{askqQ("배포 방식을 고르세요", false, "빠른 길", "느린 길")}
	ans := map[string]string{"배포 방식을 고르세요": "느린 길"}
	t.Run("Stop 자식", func(t *testing.T) {
		r := newAskqRig(t)
		id := postWhileDown(t, r, qs, ans, 2*time.Hour)
		d, err := turnDir(r.state, agentTestServer, chatCC)
		if err != nil {
			t.Fatal(err)
		}
		defer d.close()
		if got := askqPending(d, chatCC, r.endpoint(), time.Now()); !slices.Equal(got, []string{askqID}) {
			t.Fatalf("한 시간 넘은 답 있는 기록이 남은 일 %v 이 아니다", got)
		}
		r.stop("고르셨군요.", stopTurnNormal)
		r.runChild(r.lastStopChild())
		if acts := r.actsTo(id); len(acts) != 1 || acts[0]["choice"] != "느린 길" {
			t.Fatalf("Stop 자식이 답을 안 이었다: %+v", acts)
		}
	})
	t.Run("기기 훑기", func(t *testing.T) {
		r := newAskqRig(t)
		id := postWhileDown(t, r, qs, ans, 2*time.Hour)
		r.runChild([]string{"hook", "settle", "--background", "--server", agentTestServer, "--sweep"})
		acts := r.actsTo(id)
		if len(acts) != 1 || acts[0]["choice"] != "느린 길" || acts[0]["session"] != rigSession(chatCC) {
			t.Fatalf("훑기가 답을 적어 둔 세션 행으로 안 이었다: %+v", acts)
		}
		// 대화 없는 훑기(SessionStart --sweep)는 보낸 실행의 대화를 안 싣는다 - 서버는 떠난 뒤 쓰기로 안 센다.
		if got := r.last(http.MethodPost, "/act").reporter; got != "" {
			t.Fatalf("대화 없는 훑기의 /act 가 보낸 대화 %q 를 실었다", got)
		}
		if n := r.count(http.MethodPost, "/sessions"); n != 1 {
			t.Fatalf("세션 열기가 %d번이다 - 훑기는 세션을 새로 열지 않는다", n)
		}
	})
	t.Run("보존 기한", func(t *testing.T) {
		r := newAskqRig(t)
		postWhileDown(t, r, qs, ans, turnKeepAge+time.Hour)
		d, err := turnDir(r.state, agentTestServer, chatCC)
		if err != nil {
			t.Fatal(err)
		}
		defer d.close()
		var rec askqRecord
		if err := readTurnJSON(d, askqPrefix+askqID+".json", &rec); err != nil {
			t.Fatal(err)
		}
		pruneConv(d, time.Now())
		if _, err := os.Stat(filepath.Join(r.ccDir(), askqPrefix+askqID+".json")); !os.IsNotExist(err) {
			t.Fatalf("보존 기한을 넘은 기록이 남았다: %v", err)
		}
		var u unlinkedMark
		if err := readTurnJSON(d, unlinkedPrefix+rec.AnswerSeq+".json", &u); err != nil || u.Why != unlinkedExpired || u.Head != "느린 길" ||
			u.Endpoint != rec.Endpoint {
			t.Fatalf("못 적은 답의 미확인 표지가 %+v (%v) 다", u, err)
		}
	})
	t.Run("적은 답은 표지 없음", func(t *testing.T) {
		r := newAskqRig(t)
		r.askq(askqID, qs, ans)
		r.runChild(r.askqChildren()[0])
		at := time.Now().Add(-turnKeepAge - time.Hour)
		if err := os.Chtimes(filepath.Join(r.ccDir(), askqPrefix+askqID+".json"), at, at); err != nil {
			t.Fatal(err)
		}
		d, err := turnDir(r.state, agentTestServer, chatCC)
		if err != nil {
			t.Fatal(err)
		}
		defer d.close()
		pruneConv(d, time.Now())
		if us, _ := filepath.Glob(filepath.Join(r.ccDir(), unlinkedPrefix+"*")); len(us) != 0 {
			t.Fatalf("적은 답에 미확인 표지를 남겼다: %v", us)
		}
	})
}

// 중요(여럿 고름 예/아니오): 「Yes」 · 「No」를 여럿 고르게 하는 질문은 둘 다 고를 수 있다 - 예/아니오 표지가 아니라 카드다.
func TestAskToolMultiSelectYesNoIsACard(t *testing.T) {
	r := newAskqRig(t)
	qs := []map[string]any{askqQ("시험 데이터에 넣을 응답값은?", true, "Yes", "No")}
	r.askq(askqID, qs, nil)
	if _, ok := r.mark(); ok {
		t.Fatal("여럿 고름 질문에 예/아니오 표지를 세웠다")
	}
	r.runChild(r.askqChildren()[0])
	if n := r.count(http.MethodPost, "/items/card"); n != 1 {
		t.Fatalf("여럿 고름 예/아니오 질문의 카드 열기가 %d번이다", n)
	}
	r.askq(askqID, qs, map[string]string{"시험 데이터에 넣을 응답값은?": "Yes, No"})
	kids := r.askqChildren()
	r.runChild(kids[len(kids)-1])
	if acts := r.actBodies(); len(acts) != 1 || !slices.Equal(acts[0].Choices, []string{"Yes", "No"}) {
		t.Fatalf("여럿 고른 답이 %+v 다", acts)
	}
}

// 작음(대체 닫기가 기한에 잘림): 대체의 닫기(앞 카드 finish)가 하위 기한까지 서면 그 대체는 해 본 것이 아니다 - 못 한 시도로 세고(다음
// 자식이 다시 한다) 답은 남은 몫으로 적는다.
func TestAskToolCountsASupersedeCutByTheDeadline(t *testing.T) {
	qs := []map[string]any{askqQ("배포 방식을 고르세요", false, "빠른 길", "느린 길")}
	r := newAskqRig(t)
	r.pickCloses = true
	r.askq("toolu_first", qs, nil)
	r.runChild(r.askqChildren()[0])
	second := askToolID(chatCC, "toolu_second", 0)
	r.askq("toolu_second", qs, map[string]string{"배포 방식을 고르세요": "느린 길"})
	hold := make(chan struct{})
	r.mu.Lock()
	r.gates = map[string]chan struct{}{"POST /finish": hold}
	r.gateHit = make(chan string, 4)
	r.mu.Unlock()
	t.Cleanup(func() { close(hold) })
	old := settleChildDeadline
	settleChildDeadline = askqAnswerReserve + 2*time.Second // 대체 몫 2초 - 스냅숏은 읽고 닫기가 선다
	t.Cleanup(func() { settleChildDeadline = old })
	kids := r.askqChildren()
	r.runChild(kids[len(kids)-1])
	select {
	case <-r.gateHit:
	default:
		t.Fatal("시험 전제: 대체가 닫기까지 가지 않았다")
	}
	if st := r.askqState("toolu_second"); st.Swept || st.SweepMiss != 1 {
		t.Fatalf("기한에 잘린 대체를 해 본 것으로 셌다: %+v", st)
	}
	if len(r.actsTo(second)) != 1 {
		t.Fatal("대체가 잘린 뒤 답을 안 적었다")
	}
}

// ── R4 Q7: 끝난 대화의 미확인 표지 · 이 실행의 일 판정 하나 · 엇갈림 모으기 · 카드 질문만 · 하루 지난 gone ──

// marksAskqHZ 는 질문 도구와 대화 표지를 둘 다 아는 서버 표지다.
var marksAskqHZ = strings.Replace(askqHZ, `"ask_tool":true`, `"ask_tool":true,"session_marks":true`, 1)

// unlinkedPostsTo 는 받은 미확인 표지 요청 가운데 세션 행 session 의 신호 길로 간 것이다.
func (r *chatRig) unlinkedPostsTo(session string) []markBody {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []markBody
	for _, q := range r.reqs {
		var b markBody
		if q.method == http.MethodPost && q.path == "/api/v1/sessions/"+session+"/signals" && json.Unmarshal(q.body, &b) == nil &&
			b.Kind == "unlinked" {
			out = append(out, b)
		}
	}
	return out
}

// readUnlinked 는 대화 폴더의 미확인 표지 seq 다.
func (r *chatRig) readUnlinked(seq string) (unlinkedMark, error) {
	var u unlinkedMark
	raw, err := os.ReadFile(filepath.Join(r.ccDir(), unlinkedPrefix+seq+".json"))
	if err == nil {
		err = json.Unmarshal(raw, &u)
	}
	return u, err
}

// 중요(끝난 대화의 미확인 표지): 서버가 꺼진 동안 고른 질문 도구 답을 보존 기한까지 못 적고 대화가 끝났으면, 기한(7일)에 남긴 「연결할 카드
// 미확인」 표지를 다른 대화의 기기 훑기가 그 기록의 세션 행으로 올린다 - 세션을 새로 열지 않는다. 표지에 세션 행이 없으면(자식이 얻지 못함)
// 훑기는 못 올린다(받아들인 비용).
func TestAskToolExpiredMarkReachesTheBoardFromAnotherSweep(t *testing.T) {
	qs := []map[string]any{askqQ("배포 방식을 고르세요", false, "빠른 길", "느린 길")}
	ans := map[string]string{"배포 방식을 고르세요": "느린 길"}
	r := newAskqRig(t)
	r.hz = marksAskqHZ
	postWhileDown(t, r, qs, ans, turnKeepAge+time.Hour)
	old := time.Now().Add(-turnKeepAge - time.Hour)
	if err := os.Chtimes(r.ccDir(), old, old); err != nil { // 잠잠한 대화 폴더(끝난 대화)
		t.Fatal(err)
	}
	sweep := []string{"hook", "settle", "--background", "--server", agentTestServer, "--sweep"}
	r.runChild(sweep) // 가지치기가 기한을 넘은 기록을 표지 뒤 걷는다
	r.runChild(sweep) // 폴더 다시 찾기가 남은 표지를 올린다
	got := r.unlinkedPostsTo(rigSession(chatCC))
	if len(got) != 1 || got[0].Mark.CC != chatCC || got[0].Mark.Head != "느린 길" || got[0].Mark.Why != unlinkedExpired {
		t.Fatalf("끝난 대화의 미확인 표지가 그 세션 행으로 안 올라갔다: %+v (전체 %+v)", got, r.markPosts("unlinked"))
	}
	if n := r.count(http.MethodPost, "/sessions"); n != 1 {
		t.Fatalf("세션 열기가 %d번이다 - 훑기는 세션을 새로 열지 않는다", n)
	}
	r.runChild(sweep)
	if n := len(r.markPosts("unlinked")); n != 1 {
		t.Fatalf("올린 표지를 다시 보냈다: %d", n)
	}
}

// 채팅 답 기록도 같다: 7일 넘은 미정산 기록을 훑기가 닫으며 남긴 표지는 그 기록의 세션 행(앞 보강)으로 곧바로 올라간다. 세션 행을 모르는 옛
// 표지(session 없음)는 훑기가 올리지 않는다.
func TestChatExpiredMarkReachesTheBoardFromTheSweep(t *testing.T) {
	r := newChatRig(t)
	r.hz = marksHZ
	prior := time.Now().Add(-turnKeepAge - 2*time.Hour)
	r.writePrior(prior, prior, askCardJSON("q1"))
	seq := r.bareRecord("A안으로 해", turnKeepAge+time.Hour)
	writeUnlinkedForTest(t, r, "1767225600000000001-0000000a") // 옛 꼴 - 세션 행 없음
	r.sweepHere()
	u, err := r.readUnlinked(seq)
	if err != nil || u.Session != "S1" {
		t.Fatalf("만료 표지에 기록의 세션 행이 없다: %+v (%v)", u, err)
	}
	got := r.unlinkedPostsTo("S1")
	if len(got) != 1 || got[0].Mark.Seq != turnSeqNum(seq) || got[0].Mark.Why != unlinkedExpired {
		t.Fatalf("만료 표지가 그 세션 행으로 안 올라갔다: %+v", got)
	}
	if all := r.markPosts("unlinked"); len(all) != 1 {
		t.Fatalf("세션 행이 없는 옛 표지까지 올렸다: %+v", all)
	}
	if n := r.count(http.MethodPost, "/sessions"); n != 0 {
		t.Fatalf("훑기가 세션을 %d번 열었다", n)
	}
}

// 작음(이 실행의 일): 다른 지문 · 다른 대화 · 채팅 답이 꺼진 대화의 질문 기록은 남은 일(askqPending · askqSweepRef)이 아니고 Stop 이 그 기록으로
// 자식을 띄우지 않으며, 기기 훑기의 처리(sweepAskq)도 아무것도 안 하고 거짓이다.
func TestAskqWorkIsOnlyThisRunsRecord(t *testing.T) {
	qs := []map[string]any{askqQ("배포 방식을 고르세요", false, "빠른 길", "느린 길")}
	r := newAskqRig(t)
	id := postWhileDown(t, r, qs, map[string]string{"배포 방식을 고르세요": "느린 길"}, 2*time.Hour)
	d, err := turnDir(r.state, agentTestServer, chatCC)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	now := time.Now()
	if got := askqPending(d, chatCC, r.endpoint(), now); !slices.Equal(got, []string{askqID}) {
		t.Fatalf("대조: 이 실행의 남은 일 %v", got)
	}
	if got := askqSweepRef(d, chatCC, r.endpoint(), now); len(got) != 1 {
		t.Fatalf("대조: 훑기 몫 %v", got)
	}
	for _, c := range []struct{ name, cc, endpoint string }{{"다른 지문", chatCC, "다른 지문"}, {"다른 대화", "other-cc", r.endpoint()}} {
		if got := askqPending(d, c.cc, c.endpoint, now); len(got) != 0 {
			t.Fatalf("%s: 남은 일 %v", c.name, got)
		}
		if got := askqSweepRef(d, c.cc, c.endpoint, now); len(got) != 0 {
			t.Fatalf("%s: 훑기 몫 %v", c.name, got)
		}
	}
	// 세션 행을 얻어 두지 않은 기록은 훑기 몫이 아니다(세션을 새로 열지 않는다).
	stPath := filepath.Join(r.ccDir(), askqPrefix+askqID+askqStateSuffix)
	saved, _ := os.ReadFile(stPath)
	st := r.askqState(askqID)
	st.Session = ""
	raw, _ := json.Marshal(st)
	if err := os.WriteFile(stPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := askqSweepRef(d, chatCC, r.endpoint(), now); len(got) != 0 {
		t.Fatalf("세션 행 없는 기록의 훑기 몫 %v", got)
	}
	if err := os.WriteFile(stPath, saved, 0o600); err != nil {
		t.Fatal(err)
	}
	foreign := &settler{endpoint: "다른 지문", now: time.Now}
	if foreign.sweepAskq(context.Background(), d, chatCC, askqID) {
		t.Fatal("다른 지문의 기록을 처리했다고 했다")
	}
	if err := setTurnOff(d, "chat", "test", now); err != nil {
		t.Fatal(err)
	}
	if got := askqPending(d, chatCC, r.endpoint(), now); len(got) != 0 {
		t.Fatalf("채팅 답이 꺼진 대화의 남은 일 %v", got)
	}
	if got := askqSweepRef(d, chatCC, r.endpoint(), now); len(got) != 0 {
		t.Fatalf("채팅 답이 꺼진 대화의 훑기 몫 %v", got)
	}
	before := len(r.spawned)
	r.stop("끝냈다.", stopTurnNormal)
	if len(r.spawned) != before {
		t.Fatalf("처리하지 않을 기록으로 Stop 이 자식을 띄웠다: %v", r.spawned[before:])
	}
	if acts := r.actsTo(id); len(acts) != 0 {
		t.Fatalf("꺼진 대화의 답을 적었다: %+v", acts)
	}
}

// chooseAllOnBoard 는 보드가 카드 ids 를 먼저 골라 닫은 꼴이다(chooseOnBoard 의 여럿 - 최근 고름에 다 실린다).
func (r *chatRig) chooseAllOnBoard(ids ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var recent []string
	for _, id := range ids {
		r.cardClosed[id] = true
		card := askCardComposed(id, r.openedTitle[id], r.openedFree[id], r.openedDec[id])
		recent = append(recent, strings.TrimSuffix(card, "}")+fmt.Sprintf(`,"chosen_at":%q,"via":"board"}`, time.Now().UTC().Format(time.RFC3339Nano)))
	}
	r.notices = fmt.Sprintf(`{"notes":[],"asks":{"for_cc":"FORCC","open":[],"queue_takeable":[],"recent_chosen":[%s],"recent_chosen_truncated":false,`+
		`"deliveries":DELIV}}`, strings.Join(recent, ","))
}

// conflictNotes 는 대화 폴더의 엇갈림 알림 줄 전부다.
func (r *chatRig) conflictNotes() []string {
	var out []string
	files, _ := filepath.Glob(filepath.Join(r.ccDir(), "n-*.json"))
	for _, f := range files {
		var ls []string
		raw, _ := os.ReadFile(f)
		_ = json.Unmarshal(raw, &ls)
		out = append(out, ls...)
	}
	return out
}

// 작음(엇갈림 모으기): 한 기록의 질문 둘이 모두 보드가 먼저 고른 카드면 엇갈림 줄도 둘이다 - 한 실행에서 적었든(모아 한 번), 자식 둘에 걸쳐
// 적었든(같은 답 번호의 앞 줄을 덮지 않고 합친다).
func TestAskToolConflictsOfOneRecordAreAllNoted(t *testing.T) {
	qs := []map[string]any{askqQ("배포 방식을 고르세요", false, "빠른 길", "느린 길"), askqQ("롤백 방식을 고르세요", false, "즉시", "수동")}
	ans := map[string]string{"배포 방식을 고르세요": "느린 길", "롤백 방식을 고르세요": "수동"}
	for _, split := range []bool{false, true} {
		r := newAskqRig(t)
		r.actOutcome = "conflict"
		r.askq(askqID, qs, nil)
		r.runChild(r.askqChildren()[0])
		a, b := askToolID(chatCC, askqID, 0), askToolID(chatCC, askqID, 1)
		r.chooseAllOnBoard(a, b)
		if split {
			r.actQueue = []int{http.StatusOK, http.StatusServiceUnavailable} // 둘째는 다음 자식이
		}
		r.askq(askqID, qs, ans)
		kids := r.askqChildren()
		r.runChild(kids[len(kids)-1])
		if split {
			if n := len(r.conflictNotes()); n != 1 {
				t.Fatalf("나눔: 첫 자식 뒤 엇갈림 줄 %d", n)
			}
			r.runChild(kids[len(kids)-1])
		}
		notes := r.conflictNotes()
		if len(notes) != 2 || !strings.Contains(strings.Join(notes, "\n"), a) || !strings.Contains(strings.Join(notes, "\n"), b) {
			t.Fatalf("나눔 %v: 엇갈림 줄 %q - 두 카드 다 있어야 한다", split, notes)
		}
	}
}

// 작음(엇갈림 줄과 UPS): 엇갈림 줄은 카드마다 파일 하나다 - UPS 가 알림 줄을 읽은 뒤 · 지우기 전에 자식이 같은 답 번호의 새 엇갈림을 적어도,
// UPS 는 읽은 파일만 지우므로 새 줄은 다음 UPS 가 읽는다. 같은 카드의 줄은 같은 파일이라 둘이 되지 않는다.
func TestConflictNotesSurviveTheUPSRemoval(t *testing.T) {
	d, err := turnDir(t.TempDir(), agentTestServer, chatCC)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	s := &settler{now: time.Now}
	conflict := func(items ...string) turnSettled {
		var out turnSettled
		for _, it := range items {
			out.Targets = append(out.Targets, settledTarget{Project: "p", Item: it, Outcome: service.OutcomeConflict})
		}
		return out
	}
	const seq = "1767225600000000001-0000000a"
	s.noteConflicts(d, seq, conflict("q1"))
	lines, names := readSettleNotes(d) // UPS 가 읽었다
	s.noteConflicts(d, seq, conflict("q1", "q2"))
	for _, n := range names { // UPS 가 실은 줄을 지운다(commitEmits)
		_ = d.remove(n)
	}
	next, _ := readSettleNotes(d)
	if len(lines) != 1 || !strings.Contains(lines[0], "q1") || len(next) != 1 || !strings.Contains(next[0], "q2") {
		t.Fatalf("첫 UPS %q · 다음 UPS %q - q1 한 줄 뒤 q2 한 줄이어야 한다", lines, next)
	}
}

// 작음(카드 질문만): 미확인 표지는 카드 질문의 답만 센다 - 예/아니오 질문(카드 없음)의 답이 앞에 있어도 머리글은 카드 질문의 답이다.
func TestAskToolUnlinkedMarkCountsOnlyCardQuestions(t *testing.T) {
	qs := []map[string]any{askqQ("지금 배포할까요?", false, "Yes", "No"), askqQ("배포 방식을 고르세요", false, "빠른 길", "느린 길")}
	r := newAskqRig(t)
	r.hz = "down" // 처음부터 꺼져 있다 - 자식이 예/아니오 질문도 못 끝냈다
	r.askq(askqID, qs, nil)
	r.askq(askqID, qs, map[string]string{"지금 배포할까요?": "Yes", "배포 방식을 고르세요": "느린 길"})
	r.runAll(0)
	at := time.Now().Add(-turnKeepAge - time.Hour)
	if err := os.Chtimes(filepath.Join(r.ccDir(), askqPrefix+askqID+".json"), at, at); err != nil {
		t.Fatal(err)
	}
	d, err := turnDir(r.state, agentTestServer, chatCC)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	var rec askqRecord
	if err := readTurnJSON(d, askqPrefix+askqID+".json", &rec); err != nil {
		t.Fatal(err)
	}
	pruneConv(d, time.Now())
	if u, err := r.readUnlinked(rec.AnswerSeq); err != nil || u.Head != "느린 길" {
		t.Fatalf("미확인 표지 %+v (%v) - 머리글은 카드 질문의 답이어야 한다", u, err)
	}
	// 카드 질문이 없으면(예/아니오 답만 못 끝냄) 표지가 없다.
	if _, ok := askqUnlinkedAnswer(askqRecord{Questions: rec.Questions[:1]}, askqState{}, true); ok {
		t.Fatal("예/아니오 질문의 답을 미확인으로 셌다")
	}
}

// 작음(하루 지난 gone): 카드를 연 지(기록의 처음 번호 - Pre) 최근 고름 창(하루)이 지나 카드가 어디에도 안 보이면 닫힘인지 창 밖인지 모른다 -
// 보드가 Pre 직후 골랐으면 도구 답이 방금 왔어도 그 고름은 최근 고름에서 빠졌다. gone 으로 조용히 끝내지 않고 써졌는지 모름으로 끝내며 그
// 즉시 「연결할 카드 미확인」 표지를 남기고 그 대화의 자식이 올린다. 창 안이면 gone(표지 없음)이다.
func TestAskToolLateGoneIsUnknownWithAMark(t *testing.T) {
	qs := []map[string]any{askqQ("배포 방식을 고르세요", false, "빠른 길", "느린 길")}
	for _, late := range []bool{false, true} {
		r := newAskqRig(t)
		r.hz = marksAskqHZ
		r.askq(askqID, qs, nil)
		r.runChild(r.askqChildren()[0])
		id := askToolID(chatCC, askqID, 0)
		r.mu.Lock()
		r.cardClosed[id] = true // 어디에도 안 보인다(최근 고름에도 없다)
		r.mu.Unlock()
		r.askq(askqID, qs, map[string]string{"배포 방식을 고르세요": "느린 길"})
		path := filepath.Join(r.ccDir(), askqPrefix+askqID+".json")
		var rec askqRecord
		raw, _ := os.ReadFile(path)
		if err := json.Unmarshal(raw, &rec); err != nil {
			t.Fatal(err)
		}
		if late { // 카드를 연 때(기록의 처음 번호)가 하루 전이다 - 도구 답은 방금(답 번호는 지금)이다
			seq, _ := newTurnSeq(time.Now().Add(-judge.AskChosenWindow - time.Hour))
			rec.Seq = seq
			raw, _ = json.Marshal(rec)
			if err := os.WriteFile(path, raw, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		kids := r.askqChildren()
		r.runChild(kids[len(kids)-1])
		st := r.askqState(askqID)
		u, uerr := r.readUnlinked(rec.AnswerSeq)
		switch {
		case !late && (st.Items[0].Result != askqGone || uerr == nil):
			t.Fatalf("창 안: 끝 %+v · 표지 %v", st.Items[0], uerr)
		case late && (st.Items[0].Result != askqUnknown || uerr != nil || u.Why != unlinkedUnknown || u.Head != "느린 길" || u.Session != "S1"):
			t.Fatalf("창 밖: 끝 %+v · 표지 %+v (%v)", st.Items[0], u, uerr)
		case late && len(r.unlinkedPostsTo("S1")) != 1:
			t.Fatalf("써졌는지 모름 표지를 그 대화의 자식이 안 올렸다: %+v", r.markPosts("unlinked"))
		}
	}
}
