//go:build unix

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
)

// Stop 의 채팅 답 몫(stop_turn.go)과 그 자식(settleStop)을 chatRig 가짜 서버로 잰다.

// 응답 꼴 셋: 읽히는 결정(추천 있음) · 결정으로 읽혔는데 추천이 없어 못 쓰는 산문 고르는 질문 · 예/아니오 질문.
const (
	stopDecisionText = "배포는 어느 쪽으로 할까요?\n\n1. 빠른 길 (추천): 오늘 끝난다\n2. 느린 길: 다음 주에 끝난다"
	stopAskGround    = "배포는 어느 쪽으로 할까요?" // stopDecisionText 의 「같은 질문」 근거(카드 id 재료)
	stopOtherQText   = "어떤 길로 갈까요?\n\n1. 빠른 길 (추천): 오늘 끝난다\n2. 느린 길: 다음 주에 끝난다"
	stopProseText    = "어느 쪽으로 할까요?\n\n1. 빠른 길: 오늘 끝난다\n2. 느린 길: 다음 주에 끝난다"
	stopYesNoText    = "고쳤다. 지금 배포할까요?"
)

// decisionOf 는 응답 글 text 의 첫 결정 칸이다(Stop 이 읽는 것과 같은 판정).
func decisionOf(t *testing.T, text string) board.DecisionInput {
	t.Helper()
	a := board.ChatAskOf(text)
	if len(a.Decisions) == 0 {
		t.Fatalf("결정으로 안 읽힌다: %q", text)
	}
	return a.Decisions[0].Input
}

// stop 은 Stop 훅 한 번이다(시험 프로세스 안 - 자식은 띄우지 않고 인자를 모은다). kind 는 normal · wait · reentry.
func (r *chatRig) stop(text, kind string) string {
	r.t.Helper()
	prev := settleSpawn
	settleSpawn = func(args []string, dir string) error { r.spawned = append(r.spawned, args); return nil }
	defer func() { settleSpawn = prev }()
	p := map[string]any{"session_id": chatCC, "cwd": r.cwd, "hook_event_name": "Stop", "last_assistant_message": text,
		"transcript_path": r.transcript}
	switch kind {
	case stopTurnWait:
		p["background_tasks"] = []map[string]string{{"id": "b1", "type": "shell"}}
	case stopTurnReentry:
		p["stop_hook_active"] = true
	}
	payload, _ := json.Marshal(p)
	var out, errb bytes.Buffer
	run([]string{"hook", "stop", "--harness", "claude"}, envOf(r.env()), bytes.NewReader(payload), &out, &errb)
	return out.String()
}

// lastStopChild 는 마지막으로 모은 Stop 자식 인자다(없으면 시험 실패).
func (r *chatRig) lastStopChild() []string {
	r.t.Helper()
	for i := len(r.spawned) - 1; i >= 0; i-- {
		if slices.Contains(r.spawned[i], "--stop") {
			return r.spawned[i]
		}
	}
	r.t.Fatal("Stop 이 정산 자식을 안 띄웠다")
	return nil
}

func (r *chatRig) runChild(args []string) {
	var out, errb bytes.Buffer
	run(args, envOf(r.env()), strings.NewReader(""), &out, &errb)
}

func (r *chatRig) mark() (askMark, bool) {
	var m askMark
	b, err := os.ReadFile(filepath.Join(r.ccDir(), askMarkFile))
	return m, err == nil && json.Unmarshal(b, &m) == nil
}

func (r *chatRig) cardIDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for id := range r.cards {
		out = append(out, id)
	}
	return out
}

// 정산은 가드 앞이다: 재진입 · 대기 턴 Stop 도 남은 기록의 정산 자식을 띄우고(그 자식이 /act 를 한 번), 그 갈래의 stdout 은 0바이트 ·
// /prescriptions 0회다. 같은 기록을 두 번 정산해도 /act 는 한 번이다.
func TestStopSettlesBeforeTheGuards(t *testing.T) {
	for _, kind := range []string{stopTurnReentry, stopTurnWait} {
		r := newChatRig(t)
		r.prompt("q1 A안")
		if out := r.stop("끝냈다.", kind); out != "" {
			t.Fatalf("%s: stdout %q - 0바이트여야 한다", kind, out)
		}
		if n := r.count("POST", "/prescriptions"); n != 0 {
			t.Fatalf("%s: /prescriptions %d 번 - 그 갈래는 부르지 않는다", kind, n)
		}
		child := r.lastStopChild()
		r.runChild(child)
		r.runChild(child)
		if n := r.count("POST", "/act"); n != 1 {
			t.Fatalf("%s: /act %d 번 - Stop 자식이 남은 기록을 한 번 정산해야 한다", kind, n)
		}
	}
}

// 같은 카드 · 같은 차례의 미정산 둘이면 Stop 자식도 마지막만 적는다(앞 것은 superseded).
func TestStopKeepsOnlyTheLastAnswer(t *testing.T) {
	r := newChatRig(t)
	r.prompt("q1 A안")
	first := strings.TrimSuffix(r.files(".in.json")[0], ".in.json")
	r.prompt("q1 B안")
	r.stop("알겠다.", stopTurnNormal)
	r.runChild(r.lastStopChild())
	var body map[string]any
	_ = json.Unmarshal(r.last("POST", "/act").body, &body)
	if r.count("POST", "/act") != 1 || body["choice"] != chatOptions[1] {
		t.Fatalf("/act %d 번, 마지막 쓰기 %v - B 하나여야 한다", r.count("POST", "/act"), body)
	}
	var st turnSettled
	b, _ := os.ReadFile(filepath.Join(r.ccDir(), first+".settled.json"))
	if json.Unmarshal(b, &st) != nil || st.Result != settledSuperseded {
		t.Fatalf("앞 답의 정산 = %+v, superseded 여야 한다", st)
	}
}

// 대기 턴의 산문 질문은 막음 0 · 카드 0 · 표지 1 이고, 되풀이되면 표지를 덮어쓴다(카드 0). 예/아니오 질문도 표지다.
func TestStopWaitTurnProseQuestionOnlyMarks(t *testing.T) {
	r := newChatRig(t)
	r.prompt("시작해")
	if out := r.stop(stopProseText, stopTurnWait); out != "" {
		t.Fatalf("대기 턴 stdout %q - 막지 않는다", out)
	}
	m1, ok := r.mark()
	if !ok || m1.Shape != judge.ShapeProse || m1.Turn != stopTurnWait || m1.Head == "" {
		t.Fatalf("표지 = %+v (%v)", m1, ok)
	}
	r.stop(stopProseText, stopTurnWait)
	m2, _ := r.mark()
	if m2.Seq == m1.Seq || len(r.files(askMarkFile)) != 1 {
		t.Fatalf("되풀이가 표지를 덮어쓰지 않았다: %+v → %+v", m1, m2)
	}
	for _, args := range r.spawned {
		if slices.Contains(args, "--stop") {
			r.runChild(args)
		}
	}
	if n := r.count("POST", "/items/card"); n != 0 {
		t.Fatalf("산문 질문에 카드 %d 장", n)
	}
	r.stop(stopYesNoText, stopTurnWait)
	if m, _ := r.mark(); m.Shape != judge.ShapeYesNo {
		t.Fatalf("예/아니오 표지 = %+v", m)
	}
}

// 결정 꼴 → 카드(src:chat-ask). 질문 첫 줄이 같으면 되풀이돼도 카드 1, 보기 집합만 같은 다른 질문은 카드 2.
func TestStopDecisionOpensOneCardPerQuestion(t *testing.T) {
	r := newChatRig(t)
	r.prompt("골라 줘")
	for range 2 {
		r.stop(stopDecisionText, stopTurnWait)
		r.runChild(r.lastStopChild())
	}
	if ids := r.cardIDs(); len(ids) != 1 || !strings.HasPrefix(ids[0], "chat-ask-") {
		t.Fatalf("같은 질문 둘의 카드 = %v - 하나여야 한다", ids)
	}
	var body struct {
		Labels   []string             `json:"labels"`
		Decision *board.DecisionInput `json:"decision"`
		Session  string               `json:"session_id"`
	}
	_ = json.Unmarshal(r.last("POST", "/items/card").body, &body)
	if !slices.Contains(body.Labels, board.SrcChatAsk) || body.Decision == nil || body.Decision.Recommend.Name != "빠른 길" || body.Session != "S1" {
		t.Fatalf("카드 본문 = %+v", body)
	}
	r.stop(stopOtherQText, stopTurnNormal)
	r.runChild(r.lastStopChild())
	if ids := r.cardIDs(); len(ids) != 2 {
		t.Fatalf("보기만 같은 두 질문의 카드 = %v - 둘이어야 한다", ids)
	}
	if chatAskID(chatCC, " 배포는 어느 쪽으로  할까요? ") != chatAskID(chatCC, stopAskGround) {
		t.Fatal("근거 정규화가 공백에 흔들린다")
	}
}

// S4: 보통 사람 턴의 산문 질문은 한 번만 막는다 - 재진입은 막지 않고 표지, 같은 사람 턴의 다음 보통 Stop 도 표지. 다음 사람 프롬프트가
// 표지를 지우고, 하네스 출처(기상 턴)는 안 지운다.
func TestStopS4BlocksOncePerHumanTurn(t *testing.T) {
	r := newChatRig(t)
	r.prompt("어떻게 할지 물어봐")
	out := r.stop(stopProseText, stopTurnNormal)
	if !strings.Contains(out, `"decision":"block"`) || !strings.Contains(out, "[fd 질문 꼴]") {
		t.Fatalf("첫 산문 질문이 안 막혔다: %q", out)
	}
	if _, ok := r.mark(); ok {
		t.Fatal("막은 턴에 표지를 남겼다")
	}
	if out := r.stop(stopProseText, stopTurnReentry); out != "" {
		t.Fatalf("재진입이 출력했다: %q", out)
	}
	if out := r.stop(stopProseText, stopTurnNormal); strings.Contains(out, "block") {
		t.Fatalf("같은 사람 턴에 두 번 막았다: %q", out)
	}
	if m, ok := r.mark(); !ok || m.Shape != judge.ShapeProse {
		t.Fatalf("막음 뒤 표지 = %+v (%v)", m, ok)
	}
	r.prompt("<task-notification>\n<task-id>x</task-id>\n</task-notification>")
	if _, ok := r.mark(); !ok {
		t.Fatal("기상 턴 프롬프트가 표지를 지웠다")
	}
	if out := r.stop(stopProseText, stopTurnNormal); strings.Contains(out, "block") {
		t.Fatalf("기상 턴(하네스 출처) 뒤에 막았다: %q", out)
	}
	r.prompt("그냥 빠른 길로")
	if _, ok := r.mark(); ok {
		t.Fatal("사람 프롬프트 뒤에도 표지가 남았다")
	}
}

// 제시 기록에는 이 Stop 이 연 카드 · 응답 글에 글자 그대로 나온 카드 id · 응답에 나온 확인 줄 토큰이 실린다(카드는 물음의 차례 · 세대 ·
// 보기 지문과 함께). 응답 글에 없는 카드는 안 실린다.
func TestStopPresentedRecord(t *testing.T) {
	r := newChatRig(t)
	r.prompt("A안으로 해") // 후보 → 확인 줄
	var cf turnConfirm
	b, _ := os.ReadFile(filepath.Join(r.ccDir(), confirmName(testTurnWindow)))
	if json.Unmarshal(b, &cf) != nil || len(cf.Cands) != 1 {
		t.Fatalf("확인 줄 = %s", b)
	}
	tok := cf.Cands[0].Token
	text := "q1 은 " + cf.Lines[0] + " 그리고 q2x 는 따로 본다.\n\n" + stopDecisionText // 확인 줄은 낸 글 그대로 보인다
	askID := chatAskID(chatCC, board.ChatAskOf(text).Decisions[0].Ground)
	r.setOpen(`[` + askCardJSON("q1") + `,` + askCardJSON("q2") + `,` + askCardOf(askID, decisionOf(t, stopDecisionText)) + `]`)
	r.stop(text, stopTurnNormal)
	r.runChild(r.lastStopChild())
	ps := r.files(".json")
	var p turnPresented
	for _, n := range ps {
		if strings.HasPrefix(n, "p-") {
			b, _ := os.ReadFile(filepath.Join(r.ccDir(), n))
			_ = json.Unmarshal(b, &p)
		}
	}
	var items []string
	for _, c := range p.Cards {
		items = append(items, c.Item)
		want := judge.OptsHash(chatOptions)
		if c.Item == askID {
			want = judge.OptsHash(board.DecisionChoices(decisionOf(t, stopDecisionText)))
		}
		if c.AskedTurn != 10 || c.AskedMark != 20 || c.OptsHash != want {
			t.Fatalf("제시 카드의 차례 · 세대 · 지문 = %+v", c)
		}
	}
	slices.Sort(items)
	want := []string{askID, "q1"}
	slices.Sort(want)
	if !p.Known || !slices.Equal(items, want) || !slices.Equal(p.Tokens, []string{tok}) {
		t.Fatalf("제시 기록 = %+v (카드 %v) - 카드 %v · 토큰 %s 여야 한다", p, items, want, tok)
	}
	if len(r.files(".json")) != len(ps) || len(filesWithPrefix(r, "s-")) != 0 {
		t.Fatal("자식이 일 파일을 안 지웠다")
	}
}

func filesWithPrefix(r *chatRig, prefix string) []string {
	ents, _ := os.ReadDir(r.ccDir())
	var out []string
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), prefix) {
			out = append(out, e.Name())
		}
	}
	return out
}

// 수령: 실은 보드 답의 표지가 대화 기록(주입 기록)에 있으면 Stop 자식이 received(근거 transcript)를 보고하고, 없으면 그대로 둔다.
func TestStopReportsReceiptFromTheTranscript(t *testing.T) {
	for _, seen := range []bool{true, false} {
		r := newChatRig(t)
		r.transcript = filepath.Join(t.TempDir(), "t.jsonl")
		if err := os.WriteFile(r.transcript, []byte(`{"type":"user"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		r.deliveries = `[{"id":"0123456789ab","project":"testproj","item":"q9","title":"t","choice":"예","state":"pending","chosen_at":"2026-01-01T00:00:00Z","closes":true}]`
		r.prompt("고마워")
		if seen {
			f, _ := os.OpenFile(r.transcript, os.O_APPEND|os.O_WRONLY, 0o600)
			_, _ = f.WriteString(`{"attachment":{"type":"hook_additional_context","content":["[fd 보드 답 #d0123456789ab] q9"]}}` + "\n")
			f.Close()
		}
		r.stop("확인했다.", stopTurnNormal)
		r.runChild(r.lastStopChild())
		n := r.count("POST", "/received")
		if seen && (n != 1 || !strings.Contains(string(r.last("POST", "/received").body), `"receipt":"transcript"`)) {
			t.Fatalf("표지가 있는데 수령 %d 번: %s", n, r.last("POST", "/received").body)
		}
		if !seen && n != 0 {
			t.Fatalf("표지가 없는데 수령 %d 번", n)
		}
	}
}

// 이어 붙임: Stop 이 연 카드의 제시 기록이 다음 사람 프롬프트의 일반 지시어(「추천대로」)를 확정한다. 제시 기록이 없으면(Stop 이 안 돎)
// 같은 프롬프트는 확정이 아니다.
func TestStopPresentedCardLetsTheNextAnswerSettle(t *testing.T) {
	for _, withStop := range []bool{true, false} {
		r := newChatRig(t)
		askID := chatAskID(chatCC, stopAskGround)
		r.setOpen(`[` + askCardOf(askID, decisionOf(t, stopDecisionText)) + `]`)
		r.prompt("골라 줘")
		if withStop {
			r.stop(stopDecisionText, stopTurnNormal)
			r.runChild(r.lastStopChild())
		}
		r.prompt("추천대로")
		r.settleLast()
		var body map[string]any
		_ = json.Unmarshal(r.last("POST", "/act").body, &body)
		exact := body["action"] == "choose" && body["interp"] == "exact"
		if exact != withStop {
			t.Fatalf("Stop %v: /act = %v", withStop, body)
		}
	}
}

// 할 일이 없으면(남은 기록 · 출력 시도 · 결정 · 물음 카드 언급 없음) Stop 은 자식을 안 띄운다. 제시 기록은 그래도 남는다. 응답이 물음 카드
// id 를 담으면 띄운다.
func TestStopSpawnsOnlyWithWork(t *testing.T) {
	r := newChatRig(t)
	r.prompt("q1 A안")
	r.settleLast()
	r.spawned = nil
	r.stop("다 했다.", stopTurnNormal)
	if len(r.spawned) != 0 || len(filesWithPrefix(r, "p-")) != 1 {
		t.Fatalf("할 일 없는 Stop: 자식 %v, 제시 기록 %v", r.spawned, filesWithPrefix(r, "p-"))
	}
	r.stop("q1 은 끝났다.", stopTurnNormal)
	if len(r.spawned) != 1 {
		t.Fatalf("물음 카드를 가리킨 Stop 의 자식 = %v", r.spawned)
	}
}

// noticesJSON 은 물음 몫(열린 물음 · 대기열 인수 후보)을 지정한 notices 본문이다(noticesQ 에 싣는다).
func noticesJSON(open, queue string) string {
	return `{"notes":[],"asks":{"for_cc":"ok","open":[` + open + `],"queue_takeable":[` + queue + `],"recent_chosen":[],"deliveries":[]}}`
}

// presented 는 이 대화의 마지막 제시 기록이다.
func (r *chatRig) presented() turnPresented {
	r.t.Helper()
	var p turnPresented
	ps := filesWithPrefix(r, "p-")
	slices.Sort(ps)
	if len(ps) > 0 {
		b, _ := os.ReadFile(filepath.Join(r.ccDir(), ps[len(ps)-1]))
		_ = json.Unmarshal(b, &p)
	}
	return p
}

func presentedItems(p turnPresented) []string {
	var out []string
	for _, c := range p.Cards {
		out = append(out, c.Item)
	}
	return out
}

// 막음: 같은 대화 · 같은 질문 첫 줄의 **다른** 결정은 열린 옛 카드(다른 보기)를 제시하지 않고 제 카드를 연다 - 「추천대로」가 옛 카드의 추천으로
// 확정되지 않는다(목록 꼴 질문 첫 줄은 「어느 쪽으로 할까요?」처럼 흔하다).
func TestStopSameHeadOtherDecisionGetsItsOwnCard(t *testing.T) {
	r := newChatRig(t)
	oldID := chatAskID(chatCC, stopAskGround)
	x := decisionOf(t, "배포는 어느 쪽으로 할까요?\n\n1. A안 (추천): 빠르다\n2. B안: 느리다")
	r.setCard(oldID, x, false)
	r.setOpen(`[` + askCardOf(oldID, x) + `]`)
	r.prompt("다음 거 물어봐")
	r.stop("배포는 어느 쪽으로 할까요?\n\n1. 빨간 버튼 (추천): 눈에 띈다\n2. 파란 버튼: 차분하다", stopTurnNormal)
	r.runChild(r.lastStopChild())
	ids := r.cardIDs()
	slices.Sort(ids)
	newID := ""
	for _, id := range ids {
		if id != oldID {
			newID = id
		}
	}
	if len(ids) != 2 || !strings.HasPrefix(newID, "chat-ask-") || !strings.Contains(r.cardBody[newID], "빨간 버튼") {
		t.Fatalf("카드 = %v (새 카드 본문 %q) - 옛 카드 말고 빨간/파란 카드가 따로 열려야 한다", ids, r.cardBody[newID])
	}
	if items := presentedItems(r.presented()); slices.Contains(items, oldID) {
		t.Fatalf("제시 기록 = %v - 보기가 다른 옛 카드를 제시했다", items)
	}
	r.prompt("추천대로")
	r.settleLast()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, q := range r.reqs {
		var body map[string]any
		_ = json.Unmarshal(q.body, &body)
		if strings.HasSuffix(q.path, "/items/"+oldID+"/act") && body["action"] != "candidate" {
			t.Fatalf("옛 카드에 후보 아닌 쓰기: %s", q.body) // 제시 기록이 없는 일반 지시어는 후보까지만이다
		}
	}
}

// 같은 질문의 되풀이: 409 duplicate 면 그 카드를 읽어 열려 있고 보기가 같을 때만 제시한다. 닫혔으면 다음 id 로 새 카드를 열고, 카드를 못
// 읽으면(결과 모름) 제시하지 않고 일 파일을 남긴다(다음 자식이 잇는다). 열기 전 물음 스냅숏은 못 읽은 판이다(기존 카드 찾기를 건너뛴다).
func TestStopDuplicateCardIsJudgedBeforeItIsPresented(t *testing.T) {
	dec := decisionOf(t, stopDecisionText)
	id0 := chatAskID(chatCC, stopAskGround)
	id1 := chatAskIDNext(id0, judge.OptsHash(board.DecisionChoices(dec)), 1)
	cases := []struct {
		name      string
		closed    bool
		viewFails bool
		wantPosts int
		want      string // 제시할 카드(빈 글이면 제시 0)
	}{
		{"열린 같은 질문", false, false, 1, id0},
		{"닫힌 같은 질문", true, false, 2, id1},
		{"카드를 못 읽음", false, true, 1, ""},
	}
	for _, c := range cases {
		r := newChatRig(t)
		r.setCard(id0, dec, c.closed)
		r.prompt("골라 줘")
		if c.viewFails {
			r.viewStatus = http.StatusServiceUnavailable
		}
		r.mu.Lock()
		r.noticesQ = []string{"", noticesJSON(askCardOf(id0, dec)+`,`+askCardOf(id1, dec), ``)}
		r.mu.Unlock()
		r.stop(stopDecisionText, stopTurnNormal)
		r.runChild(r.lastStopChild())
		items := presentedItems(r.presented())
		if n := r.count("POST", "/items/card"); n != c.wantPosts || (c.want == "") != (len(items) == 0) ||
			(c.want != "" && !slices.Equal(items, []string{c.want})) {
			t.Fatalf("%s: 카드 쓰기 %d 번 · 제시 %v - %d 번 · %q 여야 한다", c.name, n, items, c.wantPosts, c.want)
		}
		if jobs := filesWithPrefix(r, stopJobPrefix); (len(jobs) == 1) != c.viewFails {
			t.Fatalf("%s: 남은 일 파일 %v", c.name, jobs)
		}
	}
}

// 이 Stop 이 새로 연 카드라도 지금 물음의 보기 지문이 결정과 다르면(그 사이 고쳐짐) 제시하지 않는다.
func TestStopPresentsAnOpenedCardOnlyWithItsOptions(t *testing.T) {
	r := newChatRig(t)
	askID := chatAskID(chatCC, stopAskGround)
	r.prompt("골라 줘")
	r.mu.Lock()
	r.noticesQ = []string{noticesJSON(``, ``), noticesJSON(askCardJSON(askID), ``)} // 연 뒤의 스냅숏은 다른 보기(chatOptions)
	r.mu.Unlock()
	r.stop(stopDecisionText, stopTurnNormal)
	r.runChild(r.lastStopChild())
	if n, items := r.count("POST", "/items/card"), presentedItems(r.presented()); n != 1 || len(items) != 0 {
		t.Fatalf("카드 쓰기 %d 번 · 제시 %v - 보기가 다른 카드는 제시하지 않는다", n, items)
	}
}

// askCardTitled 는 제목(카드를 연 결정의 질문 첫 줄)이 title 인 물음 카드 한 장이다.
func askCardTitled(item, title string, in board.DecisionInput) string {
	return strings.Replace(askCardOf(item, in), `"title":"고를 것"`, `"title":`+strconv.Quote(title), 1)
}

// 기존 카드: 같은 근거의 열린 카드(같은 카드 id - 열기의 409 대조가 가른다)와, 결정 덩이 바로 위에 적힌 대기열 인수 후보 카드(옮겨 적은
// 결정 - 그 id 의 카드가 하나뿐일 때 · 새로 열지 않는다)는 그 카드를 제시한다. 제목만 같은 카드 · 보기 지문만 같은 다른 질문의 카드는 합치지
// 않는다(새 카드를 연다). 지문이 다르면 적혀 있어도 그 카드로 보지 않는다.
func TestStopDecisionReusesTheExistingCard(t *testing.T) {
	dec := decisionOf(t, stopDecisionText)
	other := decisionOf(t, "어느 쪽으로 할까요?\n\n1. A안 (추천): 빠르다\n2. B안: 느리다")
	sameID := chatAskID(chatCC, stopAskGround)
	cases := []struct {
		name, open, queue, text string
		wantPosts               int
		want                    string
	}{
		{"같은 근거의 열린 카드", askCardOf(sameID, dec), ``, stopDecisionText, 1, sameID},
		{"제목만 같은 다른 id 카드", askCardTitled("chat-ask-earlier00", stopAskGround, dec), ``, stopDecisionText, 1, ""},
		{"첫 줄이 다른 같은 보기 카드", askCardTitled("chat-ask-earlier00", "어느 쪽으로 할까요?", dec), ``, stopOtherQText, 1, ""},
		{"옮겨 적은 대기열 카드", ``, askCardOf("fd-card-x", dec), "fd-card-x 의 결정을 옮겨 적는다.\n\n" + stopDecisionText, 0, "fd-card-x"},
		{"두 프로젝트에 같은 id", ``, askCardOf("fd-card-x", dec) + `,` + strings.Replace(askCardOf("fd-card-x", dec), `"testproj"`, `"otherproj"`, 1),
			"fd-card-x 의 결정을 옮겨 적는다.\n\n" + stopDecisionText, 1, ""},
		{"보기가 다른 카드", ``, askCardOf("fd-card-x", other), "fd-card-x 의 결정을 옮겨 적는다.\n\n" + stopDecisionText, 1, ""},
	}
	for _, c := range cases {
		r := newChatRig(t)
		r.setCard(sameID, dec, false)
		r.setOpen(c.open)
		r.prompt("골라 줘")
		r.mu.Lock()
		r.notices = noticesJSON(c.open, c.queue)
		r.mu.Unlock()
		r.stop(c.text, stopTurnNormal)
		r.runChild(r.lastStopChild())
		items := presentedItems(r.presented())
		if n := r.count("POST", "/items/card"); n != c.wantPosts || (c.want != "" && !slices.Equal(items, []string{c.want})) {
			t.Fatalf("%s: 카드 쓰기 %d 번 · 제시 %v - %d 번 · %q 여야 한다", c.name, n, items, c.wantPosts, c.want)
		}
		if slices.Contains(items, "chat-ask-earlier00") { // 응답에 적힌 카드 id 는 따로 제시된다(fillPresented)
			t.Fatalf("%s: 제시 %v - 질문이 다른 기존 카드를 제시했다", c.name, items)
		}
	}
}

// 보기만 같은 다른 질문: 열린 카드 X(배포 시점)와 새 질문 Y(백업 시점)의 보기가 둘 다 「지금(추천) / 나중에」여도 Y 는 제 카드를 연다. Y 를
// 보고 친 「추천대로」가 X 를 확정하지 않는다.
func TestStopSameOptionsOtherQuestionIsNotMerged(t *testing.T) {
	r := newChatRig(t)
	x := decisionOf(t, "언제 배포할까요?\n\n1. 지금 (추천): 오늘 낸다\n2. 나중에: 다음 주에 낸다")
	r.setCard("chat-ask-deploy00", x, false)
	open := askCardTitled("chat-ask-deploy00", "언제 배포할까요?", x)
	r.setOpen(`[` + open + `]`)
	r.mu.Lock()
	r.notices = noticesJSON(open, ``)
	r.mu.Unlock()
	r.prompt("다음 거 물어봐")
	r.stop("백업은 언제 할까요?\n\n1. 지금 (추천): 오늘 낸다\n2. 나중에: 다음 주에 낸다", stopTurnNormal)
	r.runChild(r.lastStopChild())
	if n, items := r.count("POST", "/items/card"), presentedItems(r.presented()); n != 1 || slices.Contains(items, "chat-ask-deploy00") {
		t.Fatalf("카드 쓰기 %d 번 · 제시 %v - 백업 질문은 제 카드를 열고 배포 카드를 제시하지 않아야 한다", n, items)
	}
	r.prompt("추천대로")
	r.settleLast()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, q := range r.reqs {
		var body map[string]any
		_ = json.Unmarshal(q.body, &body)
		if strings.HasSuffix(q.path, "/items/chat-ask-deploy00/act") && body["action"] != "candidate" {
			t.Fatalf("배포 카드에 후보 아닌 쓰기: %s", q.body)
		}
	}
}

// 목록 꼴의 질문 줄은 대개 「어느 쪽으로 할까요?」 한 줄이고 무엇을 묻는지는 빈 줄 위 주제 문단에 있다. 보기가 같은 배포 시점 X 와 백업 시점
// Y 가 그 한 줄을 같이 써도 Y 는 제 카드를 연다 - 제목이 같은 열린 카드로도, 같은 질문 줄로 지은 카드 id 의 409 대조로도 X 로 합치지 않는다.
// Y 를 보고 친 「추천대로」가 X 를 확정하지 않는다.
func TestStopGenericQuestionLineIsNotTheSameQuestion(t *testing.T) {
	const opts = "\n\n어느 쪽으로 할까요?\n\n1. 지금 (추천): 오늘 낸다\n2. 나중에: 다음 주에 낸다"
	x := decisionOf(t, "배포 시점을 정해야 합니다."+opts)
	for _, xid := range []string{"chat-ask-deploy00", chatAskID(chatCC, "어느 쪽으로 할까요?")} {
		r := newChatRig(t)
		r.setCard(xid, x, false)
		open := askCardTitled(xid, cardTitle(x.Question), x)
		r.setOpen(`[` + open + `]`)
		r.mu.Lock()
		r.notices = noticesJSON(open, ``)
		r.mu.Unlock()
		r.prompt("다음 거 물어봐")
		r.stop("이번엔 백업 시점입니다."+opts, stopTurnNormal)
		r.runChild(r.lastStopChild())
		if ids, items := r.cardIDs(), presentedItems(r.presented()); len(ids) != 2 || slices.Contains(items, xid) {
			t.Fatalf("%s: 카드 %v · 제시 %v - 백업 질문은 제 카드를 열고 배포 카드를 제시하지 않아야 한다", xid, ids, items)
		}
		r.prompt("추천대로")
		r.settleLast()
		r.mu.Lock()
		for _, q := range r.reqs {
			var body map[string]any
			_ = json.Unmarshal(q.body, &body)
			if strings.HasSuffix(q.path, "/items/"+xid+"/act") && body["action"] != "candidate" {
				r.mu.Unlock()
				t.Fatalf("%s: 배포 카드에 후보 아닌 쓰기: %s", xid, q.body)
			}
		}
		r.mu.Unlock()
	}
}

// 근거가 일반 물음 줄뿐인 결정(주제 문단 없음)은 어느 카드와도 같은 질문이 아니다 - 같은 글을 되풀이해도 응답마다 새 카드다(안전 쪽).
// 주제 문단이 같으면 질문 줄을 조금 바꾼 되물음(「어느 쪽으로 할까요?」 → 「어떤 게 나을까요?」)도 같은 카드다.
func TestStopAskGround(t *testing.T) {
	const list = "\n\n1. 지금 (추천): 오늘 낸다\n2. 나중에: 다음 주에 낸다"
	cases := []struct {
		name        string
		first, next string
		wantCards   int
	}{
		{"일반 물음 줄뿐", "어느 쪽으로 할까요?" + list, "어느 쪽으로 할까요?" + list, 2},
		{"주제 같은 되물음", "배포 시점을 정해야 합니다.\n\n어느 쪽으로 할까요?" + list, "배포 시점을 정해야 합니다.\n\n어떤 게 나을까요?" + list, 1},
		{"주제 다른 같은 물음 줄", "배포 시점을 정해야 합니다.\n\n어느 쪽으로 할까요?" + list, "백업 시점을 정해야 합니다.\n\n어느 쪽으로 할까요?" + list, 2},
	}
	for _, c := range cases {
		r := newChatRig(t)
		r.prompt("골라 줘")
		r.stop(c.first, stopTurnNormal)
		r.runChild(r.lastStopChild())
		r.stop(c.next, stopTurnNormal)
		r.runChild(r.lastStopChild())
		if ids := r.cardIDs(); len(ids) != c.wantCards {
			t.Fatalf("%s: 카드 %v - %d 장이어야 한다", c.name, ids, c.wantCards)
		}
	}
}

// 일 파일에는 응답 원문이 없다(가린 결정 칸 · 카드 id 꼴 낱말만). 카드 본문도 칸마다 가린다. 자식이 일찍 죽으면(능력 표지를 못 읽음) 일 파일이
// 남고, 할 일 없는 다음 Stop 도 자식을 띄워 그 일을 잇는다(카드를 열고 일 파일을 지운다).
func TestStopJobCarriesNoRawTextAndIsResumed(t *testing.T) {
	const secret = "sk-abcdefghijklmnopqrstuvwxyz0123456789"
	r := newChatRig(t)
	r.prompt("골라 줘")
	r.mu.Lock()
	r.hz = "not json"
	r.mu.Unlock()
	r.stop("메모 "+secret+" 는 지웠다.\n\n어느 쪽으로 할까요?\n\n1. 빠른 길 (추천): 키 "+secret+" 로 간다\n2. 느린 길: 다음 주", stopTurnNormal)
	jobs := filesWithPrefix(r, stopJobPrefix)
	if len(jobs) != 1 {
		t.Fatalf("일 파일 = %v", jobs)
	}
	b, _ := os.ReadFile(filepath.Join(r.ccDir(), jobs[0]))
	if strings.Contains(string(b), "abcdefghij") || strings.Contains(string(b), "메모") {
		t.Fatalf("일 파일에 원문 · 비밀이 남았다: %s", b)
	}
	r.runChild(r.lastStopChild())
	if n := r.count("POST", "/items/card"); n != 0 || len(filesWithPrefix(r, stopJobPrefix)) != 1 {
		t.Fatalf("죽은 자식: 카드 %d · 일 파일 %v", n, filesWithPrefix(r, stopJobPrefix))
	}
	r.mu.Lock()
	r.hz = `{"ok":true,"asks":true,"act_binding":true,"deliveries":true,"chat_answers":true,"act_ask_hash":true}`
	r.mu.Unlock()
	before := len(r.spawned)
	r.stop("다 했다.", stopTurnNormal)
	if len(r.spawned) != before+1 {
		t.Fatal("남은 일 파일이 있는데 다음 Stop 이 자식을 안 띄웠다")
	}
	r.runChild(r.lastStopChild())
	if n := r.count("POST", "/items/card"); n != 1 || len(filesWithPrefix(r, stopJobPrefix)) != 0 {
		t.Fatalf("이어받기: 카드 %d · 일 파일 %v", n, filesWithPrefix(r, stopJobPrefix))
	}
	if body := string(r.last("POST", "/items/card").body); strings.Contains(body, "abcdefghij") {
		t.Fatalf("카드 본문에 비밀: %s", body)
	}
}

// 자식은 카드 열기 · 제시 채우기를 남은 기록 정산보다 먼저 한다(기한을 사람의 다음 답이 기다리는 몫이 먼저 쓴다).
func TestStopOpensCardsBeforeSettling(t *testing.T) {
	r := newChatRig(t)
	r.prompt("q1 A안") // 정산 자식은 돌리지 않는다 - 남은 기록
	r.stop(stopDecisionText, stopTurnNormal)
	r.runChild(r.lastStopChild())
	card, act := -1, -1
	r.mu.Lock()
	for i, q := range r.reqs {
		switch {
		case q.method == "POST" && strings.HasSuffix(q.path, "/items/card") && card < 0:
			card = i
		case q.method == "POST" && strings.HasSuffix(q.path, "/act") && act < 0:
			act = i
		}
	}
	r.mu.Unlock()
	if card < 0 || act < 0 || card > act {
		t.Fatalf("카드 쓰기 %d 번째 · 정산 %d 번째 - 카드가 먼저여야 한다", card, act)
	}
}

// 제시 기록은 창마다 마지막 하나만 남는다(presentedFor 가 읽는 것은 그것뿐이다 - 다음 접수의 가지치기가 걷는다).
func TestPruneKeepsOnlyTheLastPresented(t *testing.T) {
	r := newChatRig(t)
	r.prompt("시작")
	for range 3 {
		r.stop("다 했다.", stopTurnNormal)
	}
	r.prompt("다음")
	if ps := filesWithPrefix(r, "p-"); len(ps) != 1 {
		t.Fatalf("제시 기록 %v - 하나여야 한다", ps)
	}
}

// 카드는 사람 손 「예」인 세션만 연다(모름 세션의 결정 꼴은 일 파일에 안 싣는다).
func TestStopOpensCardsOnlyForAttendedSessions(t *testing.T) {
	r := newChatRig(t)
	r.attended = ""
	r.prompt("골라 줘")
	r.stop(stopDecisionText, stopTurnNormal)
	for _, args := range r.spawned {
		if slices.Contains(args, "--stop") {
			r.runChild(args)
		}
	}
	if n := r.count("POST", "/items/card"); n != 0 {
		t.Fatalf("사람 손 모름 세션이 카드 %d 장을 열었다", n)
	}
}

// 이번 턴에 처음 말한 id 꼴 카드(마지막 보강 스냅숏에 없음)도 자식이 새 물음으로 갈라 제시 기록에 싣는다.
func TestStopPresentsANewlyMentionedCard(t *testing.T) {
	r := newChatRig(t)
	r.prompt("카드 열어 줘")
	r.setOpen(`[` + askCardJSON("q1") + `,` + askCardJSON("new-card-1") + `]`)
	before := len(r.spawned)
	r.stop("카드 new-card-1 을 열었다. 보드에서 골라 줘.", stopTurnNormal)
	if len(r.spawned) != before+1 {
		t.Fatal("id 꼴 낱말이 있는데 자식을 안 띄웠다")
	}
	r.runChild(r.lastStopChild())
	if items := presentedItems(r.presented()); !slices.Equal(items, []string{"new-card-1"}) {
		t.Fatalf("제시 기록 = %v", items)
	}
}

// refsIn: id 글자 덩이 전체와 「.」 조각의 이음만 낱말이고(덩이 안의 부분 글은 아니다), 스냅숏 밖은 「-」 와 글자를 품은 꼴만 든다.
func TestRefsIn(t *testing.T) {
	got := refsIn("카드 v1.2-fix. 그리고 foo/bar-baz, chat-ask-0123456789ab 와 q1 은 끝. q1x 도. 2026-12-13", map[string]bool{"q1": true, "bar-baz": true})
	for _, w := range []string{"v1.2-fix", "foo/bar-baz", "chat-ask-0123456789ab", "q1"} {
		if !slices.Contains(got, w) {
			t.Fatalf("%q 가 없다: %v", w, got)
		}
	}
	for _, w := range []string{"bar-baz", "q1x", "2026-12-13", "fix"} {
		if slices.Contains(got, w) {
			t.Fatalf("%q 가 들었다: %v", w, got)
		}
	}
}

// 결정 꼴 카드 id 는 대화마다 갈린다(같은 질문 첫 줄이어도 다른 대화의 카드를 잇지 않는다).
func TestChatAskIDIsPerConversation(t *testing.T) {
	if chatAskID("cc-a", "어느 쪽으로 할까요?") == chatAskID("cc-b", "어느 쪽으로 할까요?") {
		t.Fatal("다른 대화의 같은 질문이 같은 카드 id 다")
	}
	base := chatAskID("cc-a", "어느 쪽으로 할까요?")
	if chatAskIDNext(base, "o1", 0) != base || chatAskIDNext(base, "o1", 1) == chatAskIDNext(base, "o2", 1) ||
		chatAskIDNext(base, "o1", 1) == chatAskIDNext(base, "o1", 2) {
		t.Fatal("이음 id 가 보기 지문 · 차례에 갈리지 않는다")
	}
}

// S4 는 그 대화의 채팅 답이 꺼졌으면(403 꺼짐 표지) 막지 않는다 - 표지로 남긴다.
func TestStopS4RespectsChatOff(t *testing.T) {
	r := newChatRig(t)
	r.prompt("어떻게 할지 물어봐")
	off, _ := json.Marshal(map[string]any{"why": "forbidden", "at": time.Now().UTC()})
	if err := os.WriteFile(filepath.Join(r.ccDir(), "chat.off"), off, 0o600); err != nil {
		t.Fatal(err)
	}
	if out := r.stop(stopProseText, stopTurnNormal); strings.Contains(out, "block") {
		t.Fatalf("꺼진 대화에서 막았다: %q", out)
	}
	if _, ok := r.mark(); !ok {
		t.Fatal("막지 않은 산문 질문에 표지가 없다")
	}
}

// Stop 훅의 패닉도 0 으로 끝난다(runHook 의 회수가 Stop 에도 닿는다 - exit 2 면 하네스가 턴을 되살린다).
func TestStopHookRecoversFromPanic(t *testing.T) {
	r := newChatRig(t)
	var out, errb bytes.Buffer
	if code := run([]string{"hook", "stop", "--harness", "claude"}, envOf(r.env()), panicReader{}, &out, &errb); code != 0 || out.Len() != 0 {
		t.Fatalf("패닉 뒤 종료 코드 %d · stdout %q", code, out.String())
	}
}

// gitOut 은 묶인 git 을 기한에 끊는다(훅 앞머리의 rev-parse 가 Stop · UPS 를 붙잡지 않게).
func TestGitOutHasADeadline(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\nexec sleep 5\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	prev := gitOutTimeout
	gitOutTimeout = 200 * time.Millisecond
	defer func() { gitOutTimeout = prev }()
	start := time.Now()
	_, err := gitOut(t.TempDir(), "rev-parse", "--show-toplevel")
	if err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("묶인 git: 오류 %v · %s - 기한에 끊겨야 한다", err, time.Since(start))
	}
}

// fd 가 넣는 줄(확인 줄 · 보드 답 · 엇갈림 · 질문 꼴)을 모델이 옮기고 그 뒤에 제 질문을 이어 쓰면 그 질문은 「다른 질문」으로 남고, 줄만
// 옮기면 묻기가 아니다 - judge 의 fd 줄 정형 꼬리가 여기서 짓는 줄과 짝인지 잰다.
func TestFdLinesKeepTheModelsOwnQuestion(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	one := judge.ChatMatch{Token: "c0000beef", Targets: []judge.ChatTarget{{Item: "q1", Choice: "B안"}}}
	two := judge.ChatMatch{Token: "c0000beef", Targets: []judge.ChatTarget{{Item: "q1", Choice: "B안"}, {Item: "q2", Choice: "가"}}}
	lines := map[string]string{
		"확인 줄":    judge.ConfirmLine(one.Token, one.Targets),
		"묶음 확인 줄": judge.ConfirmLine(two.Token, two.Targets),
		"보드 답":    deliveryLine(service.AskDelivery{ID: "0123456789ab", Item: "q9", Title: "배포할까요?", Choice: "지금", ChosenAt: now.Add(-3 * time.Minute), Closes: true}, now),
		"보드 답 처리": deliveryLine(service.AskDelivery{ID: "0123456789ab", Item: "q9", Title: "배포할까요?", Choice: "지금", ChosenAt: now.Add(-3 * time.Minute)}, now),
		"엇갈림":     conflictLine("q9"),
		"질문 꼴":    s4Line("추천이 없다"),
	}
	for name, line := range lines {
		if got := judge.AskShape(line); got != judge.ShapeNone {
			t.Errorf("%s 만: 묻기 꼴 %q - fd 줄은 묻기가 아니다: %q", name, got, line)
		}
		if got := judge.AskShape(line + " 이제 푸시할까요?"); got != judge.ShapeYesNo {
			t.Errorf("%s 뒤 모델의 질문: 묻기 꼴 %q, want yesno: %q", name, got, line)
		}
	}
}

// 중요: 「예」 승격은 확인 줄의 핵심 부분(표지 + (카드, 보기) + 「적을까요?」)이 보였는지로 잰다 - 모델이 꼬리 안내를 빼거나, 따옴표를
// 둥근 꼴로 바꾸거나, 표지를 굵게 옮겨 적어도 사람이 본 (카드, 보기)는 같다. (토큰을 다른 보기로 옮긴 줄의 승격 0 은
// TestConfirmTokenMovedToAnotherChoiceIsNotPromoted 가 잰다.)
func TestConfirmLineReformattedStillPromotes(t *testing.T) {
	for _, c := range []struct {
		name string
		f    func(string) string
	}{
		{"꼬리 뺌", func(l string) string { return strings.TrimSuffix(l, ", 아니면 보기 이름") }},
		{"꼬리 다 뺌", func(l string) string { return l[:strings.Index(l, "적을까요?")+len("적을까요?")] }},
		{"표지 굵게", func(l string) string {
			i := strings.Index(l, "]")
			return "**" + l[:i+1] + "**" + l[i+1:]
		}},
		{"둥근 따옴표", func(l string) string {
			return strings.Replace(strings.Replace(l, "'", "‘", 1), "'", "’", 1)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newChatRig(t)
			r.prompt("A안으로 해")
			var cf turnConfirm
			b, _ := os.ReadFile(filepath.Join(r.ccDir(), confirmName(testTurnWindow)))
			if json.Unmarshal(b, &cf) != nil || len(cf.Lines) != 1 {
				t.Fatalf("확인 줄 = %s", b)
			}
			tok := cf.Cands[0].Token
			line := c.f(cf.Lines[0])
			r.setOpen(`[` + withCandidate(askCardJSON("q1"), tok) + `]`)
			r.stop(line, stopTurnNormal)
			r.runChild(r.lastStopChild())
			if p := r.presented(); !slices.Equal(p.Tokens, []string{tok}) || p.OtherAsk != judge.ShapeNone {
				t.Fatalf("응답 %q: 제시 토큰 %v · 다른 질문 %q - 토큰 하나 · 다른 질문 없음이어야 한다", line, p.Tokens, p.OtherAsk)
			}
			r.prompt("예")
			r.settleLast()
			var chosen int
			for _, a := range r.actsTo("q1") {
				if a["action"] == "choose" {
					chosen++
				}
			}
			if chosen != 1 {
				t.Fatalf("응답 %q 뒤 「예」의 고르기 %d 번 - 한 번이어야 한다", line, chosen)
			}
		})
	}
}
