//go:build unix

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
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
	if got := askqPending(d, time.Now()); !slices.Equal(got, []string{askqID}) {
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
	if got := askqPending(d, time.Now()); len(got) != 0 {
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
	cases := []struct {
		q      askqQuestion
		ans    string
		picked []int
		rest   []string
	}{
		{single, "빠른 길", []int{0}, nil},
		{single, "느린 길 (추천)", []int{1}, nil},
		{single, "빠른 길, 느린 길", nil, nil}, // 단일 고름은 가르지 않는다 - Other
		{single, "아무 말", nil, nil},
		{multi, "배, 사과", []int{1, 0}, nil},
		{multi, "사과, 그리고 다른 것", []int{0}, []string{"그리고 다른 것"}}, // 아는 보기는 고르고 나머지는 남긴다
		{multi, "사과, 사과", []int{0}, nil},
		{multi, "딴 것", nil, []string{"딴 것"}},
		{q(true, "a, b", "c"), "a, b", []int{0}, nil}, // 보기에 가름이 있으면 가르지 않는다(답 전체가 한 보기)
		{q(false, "token reset", "key rotate"), "key rotate", []int{1}, nil},
	}
	for _, c := range cases {
		picked, rest := askqPick(c.q, c.ans)
		if !slices.Equal(picked, c.picked) || !slices.Equal(rest, c.rest) {
			t.Errorf("askqPick(%q) = %v %q, 기대 %v %q", c.ans, picked, rest, c.picked, c.rest)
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
	if got := askqPending(d, time.Now()); !slices.Equal(got, []string{"toolu_second"}) {
		t.Fatalf("대체를 못 한 기록이 남은 일이 아니다: %v", got)
	}
	r.runChild(kid)
	if !slices.Equal(r.finishes, []string{first}) || !r.askqState("toolu_second").Swept {
		t.Fatalf("다시 한 대체가 닫은 카드 %v (기대 [%s])", r.finishes, first)
	}
	if got := askqPending(d, time.Now()); len(got) != 0 {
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
	if got := askqPending(d2, time.Now()); len(got) != 0 {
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

// 작음(빈 자식): 대체가 남은 일인데 자식이 대체까지 못 가면(서버가 꺼짐 · 세션 좌표를 못 얻음 · 이 대화의 채팅 답이 꺼짐) 그것도 못 한 시도로
// 센다 - askqSweepTries 에 닿으면 남은 일이 아니어서 매 Stop 이 할 일 없는 자식을 띄우지 않는다.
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
		{"채팅 답 꺼짐", func(r *chatRig, d *privDir) {
			if err := setTurnOff(d, "chat", "test", time.Now()); err != nil {
				t.Fatal(err)
			}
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
		if got := askqPending(d, time.Now()); len(got) != 0 {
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
	if got := askqPending(d, time.Now()); !slices.Equal(got, []string{askqID}) {
		t.Fatalf("카드를 아직 안 연 기록의 남은 일이 %v 다", got)
	}
	r.runChild(r.askqChildren()[0])
	if got := askqPending(d, time.Now()); len(got) != 0 {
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
