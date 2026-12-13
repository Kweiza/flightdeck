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

func TestAskqPicked(t *testing.T) {
	single := askqItem{Options: []askqOption{{Label: "빠른 길"}, {Label: "느린 길 (추천)"}}}
	multi := askqItem{Multi: true, Options: []askqOption{{Label: "사과"}, {Label: "배"}}}
	cases := []struct {
		it   askqItem
		ans  string
		want []string
		ok   bool
	}{
		{single, "빠른 길", []string{"빠른 길"}, true},
		{single, "느린 길 (추천)", []string{"느린 길"}, true},
		{single, "빠른 길, 느린 길", nil, false}, // 단일 고름은 가르지 않는다 - Other
		{single, "아무 말", nil, false},
		{multi, "배, 사과", []string{"배", "사과"}, true},
		{multi, "사과, 그리고 다른 것", nil, false}, // 하나라도 보기가 아니면 통째로 Other
		{multi, "사과", []string{"사과"}, true},
	}
	for _, c := range cases {
		got, ok := askqPicked(c.it, c.ans)
		if ok != c.ok || !slices.Equal(got, c.want) {
			t.Errorf("askqPicked(%q) = %v %v, 기대 %v %v", c.ans, got, ok, c.want, c.ok)
		}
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
