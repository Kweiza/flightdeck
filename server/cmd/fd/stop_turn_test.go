//go:build unix

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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

// askedCard 는 응답 글 text 의 첫 결정으로 이 대화가 연 카드 item 의 물음 스냅숏 한 줄이다(제목 · 물음 지문이 Stop 이 열 카드와 같다 -
// 글자 그대로 되물으면 대체 대상).
func askedCard(t *testing.T, item, text string) string {
	t.Helper()
	a := board.ChatAskOf(text)
	if len(a.Decisions) == 0 {
		t.Fatalf("결정으로 안 읽힌다: %q", text)
	}
	d := stopDecisionOf(chatCC, "1", a.Decisions[0], nil)
	return askCardTitled(item, cardTitle(d), d.Input)
}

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

// 결정 꼴 → 카드(src:chat-ask). 같은 질문을 되풀이하면 응답마다 새 카드를 열고 답 없는 앞 카드는 닫는다(대체) - 열린 카드는 늘 마지막 하나다.
// 보기 집합만 같은 다른 질문도 새 카드다(옛 카드로 합치지 않는다).
func TestStopDecisionOpensOneCardPerQuestion(t *testing.T) {
	r := newChatRig(t)
	r.autoOpen = true
	r.setOpen(`[]`)
	r.prompt("골라 줘")
	for range 2 {
		r.stop(stopDecisionText, stopTurnWait)
		r.runChild(r.lastStopChild())
	}
	r.mu.Lock()
	opened, finished := slices.Clone(r.opened), slices.Clone(r.finishes)
	r.mu.Unlock()
	if len(opened) != 2 || !strings.HasPrefix(opened[1], "chat-ask-") || !slices.Equal(finished, opened[:1]) {
		t.Fatalf("같은 질문 둘: 연 카드 %v · 닫은 카드 %v - 새 카드를 열고 앞 카드를 닫아야 한다", opened, finished)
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
	if ids, items := r.cardIDs(), presentedItems(r.presented()); len(ids) != 3 || !slices.Equal(items, []string{r.lastOpened()}) {
		t.Fatalf("보기만 같은 다른 질문의 카드 %v · 제시 %v - 새 카드를 열어 그것만 제시해야 한다", ids, items)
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

// 같은 id 의 카드가 이미 있으면(409 duplicate) 열려 있든 닫혔든 그 카드를 읽지도 제시하지도 않고 이 Stop 범위의 다음 id 로 새 카드를 연다.
// 글자 그대로 같은 물음의 열린 카드는 대체로 닫는다(답 없음 · 후보 없음일 때만).
func TestStopDuplicateCardIsNeverPresented(t *testing.T) {
	dec := decisionOf(t, stopDecisionText)
	id0 := chatAskID(chatCC, stopAskGround)
	for _, closed := range []bool{false, true} {
		r := newChatRig(t)
		r.autoOpen = true
		r.setCard(id0, dec, closed)
		open := ``
		if !closed {
			open = askedCard(t, id0, stopDecisionText)
		}
		r.setOpen(`[` + open + `]`)
		r.prompt("골라 줘")
		r.stop(stopDecisionText, stopTurnNormal)
		r.runChild(r.lastStopChild())
		next := r.lastOpened()
		items := presentedItems(r.presented())
		r.mu.Lock()
		finished := slices.Clone(r.finishes)
		r.mu.Unlock()
		if n := r.count("POST", "/items/card"); n != 2 || next == "" || next == id0 || !slices.Equal(items, []string{next}) ||
			r.count("GET", "/items/"+id0) != 0 {
			t.Fatalf("닫힘 %v: 카드 쓰기 %d 번 · 새 카드 %q · 제시 %v · 옛 카드 읽기 %d 번 - 새 카드만 제시해야 한다", closed, n, next, items,
				r.count("GET", "/items/"+id0))
		}
		if want := map[bool][]string{false: {id0}, true: nil}[closed]; !slices.Equal(finished, want) {
			t.Fatalf("닫힘 %v: 대체로 닫은 카드 %v, want %v", closed, finished, want)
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

// 기존 카드: 결정 덩이 바로 위에 적힌 대기열 인수 후보 카드(옮겨 적은 결정 - 그 id 의 카드가 하나뿐일 때 · 새로 열지 않는다)만 그 카드를
// 제시한다. 같은 근거의 열린 카드(같은 첫 카드 id - 409) · 제목만 같은 카드 · 보기 지문만 같은 다른 질문의 카드는 합치지 않는다(새 카드를
// 연다). 지문이 다르면 적혀 있어도 그 카드로 보지 않는다.
func TestStopDecisionReusesTheExistingCard(t *testing.T) {
	dec := decisionOf(t, stopDecisionText)
	other := decisionOf(t, "어느 쪽으로 할까요?\n\n1. A안 (추천): 빠르다\n2. B안: 느리다")
	sameID := chatAskID(chatCC, stopAskGround)
	cases := []struct {
		name, open, queue, text string
		wantPosts               int
		want                    string
	}{
		{"같은 근거의 열린 카드", askCardOf(sameID, dec), ``, stopDecisionText, 2, ""},
		{"제목만 같은 다른 id 카드", askCardTitled("chat-ask-earlier00", stopAskGround, dec), ``, stopDecisionText, 2, ""},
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
		if slices.Contains(items, "chat-ask-earlier00") || c.want == "" && slices.Contains(items, sameID) { // 응답에 적힌 카드 id 는 따로 제시된다(fillPresented)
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
		open := askCardTitled(xid, cardTitle(stopDecision{Input: x}), x)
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

// 작음(id 바닥): 같은 질문을 chatAskTries 번 넘게 되풀이해도 매번 새 카드가 열리고(이음 id 가 Stop 범위라 앞 회차 카드와 겹쳐 바닥나지
// 않는다) 제시는 늘 그 새 카드 하나다. 근거(주제 문단)가 같으면 답 없는 앞 카드는 차례로 닫히고, 근거가 없으면(일반 물음 줄뿐 - 같은
// 질문인지 모른다) 앞 카드는 열린 채 남는다(TestStopGroundlessDecisionDoesNotSupersede).
func TestStopRepeatedQuestionNeverRunsOutOfIDs(t *testing.T) {
	const list = "\n\n1. 지금 (추천): 오늘 낸다\n2. 나중에: 다음 주에 낸다"
	for _, c := range []struct {
		text       string
		supersedes bool
	}{{"배포 시점을 정해야 합니다.\n\n어느 쪽으로 할까요?" + list, true}, {"어느 쪽으로 할까요?" + list, false}} {
		text := c.text
		r := newChatRig(t)
		r.autoOpen = true
		r.setOpen(`[]`)
		r.prompt("골라 줘")
		const rounds = chatAskTries + 2
		for i := range rounds {
			r.stop(text, stopTurnNormal)
			r.runChild(r.lastStopChild())
			if items := presentedItems(r.presented()); len(r.cardIDs()) != i+1 || !slices.Equal(items, []string{r.lastOpened()}) {
				t.Fatalf("%q %d 회: 카드 %v · 제시 %v - 회마다 새 카드를 열어 그것만 제시해야 한다", text, i+1, r.cardIDs(), items)
			}
		}
		r.mu.Lock()
		opened, finished := slices.Clone(r.opened), slices.Clone(r.finishes)
		r.mu.Unlock()
		want := []string{}
		if c.supersedes {
			want = opened[:rounds-1]
		}
		if !slices.Equal(finished, want) {
			t.Fatalf("%q: 닫은 카드 %v, want %v", text, finished, want)
		}
	}
}

// 중요(보드 구별): 근거(주제 문단)는 카드 배경 앞머리에 실리고, 제목은 근거다 - 물음 줄이 「어느 쪽으로 할까요?」뿐인 배포 · 백업 두 카드가
// 보드에서 갈린다. 근거가 없으면(일반 물음 줄뿐) 제목은 질문 첫 줄이다. 제목 · 배경의 비밀은 가린다.
func TestStopCardCarriesTheGround(t *testing.T) {
	const list = "\n\n어느 쪽으로 할까요?\n\n1. 지금 (추천): 오늘 낸다\n2. 나중에: 다음 주에 낸다"
	cases := []struct{ text, title, bgHead string }{
		{"배포 시점을 정해야 합니다." + list, "배포 시점을 정해야 합니다.", "배포 시점을 정해야 합니다.\n\n어느 쪽으로 할까요?"},
		{"## 백업 시점" + list, "백업 시점", "백업 시점"},
		{"키 sk-abcdefghijklmnop0123 로 백업 시점을 정합니다." + list, "키 sk-••• 로 백업 시점을 정합니다.", "키 sk-••• 로"},
		{strings.TrimPrefix(list, "\n\n"), "어느 쪽으로 할까요?", "어느 쪽으로 할까요?"},
	}
	for _, c := range cases {
		r := newChatRig(t)
		r.prompt("골라 줘")
		r.stop(c.text, stopTurnNormal)
		r.runChild(r.lastStopChild())
		var body struct {
			Title    string               `json:"title"`
			Decision *board.DecisionInput `json:"decision"`
		}
		_ = json.Unmarshal(r.last("POST", "/items/card").body, &body)
		if body.Title != c.title || body.Decision == nil || !strings.HasPrefix(body.Decision.Background, c.bgHead) ||
			strings.TrimSpace(body.Decision.Background) != body.Decision.Background {
			t.Fatalf("%q: 제목 %q · 배경 %+v - 제목 %q · 배경 머리 %q, 끝 공백 없음이어야 한다", c.text, body.Title, body.Decision, c.title, c.bgHead)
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
	r.stop("메모 "+secret+" 는 지웠다.\n\n배포 건입니다.\n\n어느 쪽으로 할까요?\n\n1. 빠른 길 (추천): 키 "+secret+" 로 간다\n2. 느린 길: 다음 주", stopTurnNormal)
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
	if chatAskIDNext(base, "o1", "s1", 0) != base || chatAskIDNext(base, "o1", "s1", 1) == chatAskIDNext(base, "o2", "s1", 1) ||
		chatAskIDNext(base, "o1", "s1", 1) == chatAskIDNext(base, "o1", "s1", 2) ||
		chatAskIDNext(base, "o1", "s1", 1) == chatAskIDNext(base, "o1", "s2", 1) ||
		chatAskIDNext(base, "o1", "s1", 1) != chatAskIDNext(base, "o1", "s1", 1) {
		t.Fatal("이음 id 가 보기 지문 · 범위(Stop 번호) · 차례에 갈리지 않는다")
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

// 막음(리뷰 반례): 일반 머리 문단(「결정이 하나 필요합니다.」)만 근거인 두 질문은 같은 첫 카드 id 를 짓는다. 앞 질문 X 의 카드가 열린 채로
// 보기 이름이 같은 다음 질문 Y 를 물으면 Y 는 409 뒤에도 X 로 합쳐 제시되지 않고 제 카드를 연다 - Y 를 보고 친 「추천대로」는 Y 의 답이고
// X 를 고르지 않는다.
func TestStopGenericHeaderDoesNotMergeIntoTheOpenCard(t *testing.T) {
	const head = "결정이 하나 필요합니다.\n\n어느 쪽으로 할까요?\n\n"
	r := newChatRig(t)
	r.autoOpen = true
	r.setOpen(`[]`)
	r.prompt("배포 일정 정리해 줘")
	r.stop(head+"1. 지금 (추천): 오늘 배포한다\n2. 나중에: 다음 주에 배포한다", stopTurnNormal)
	r.runChild(r.lastStopChild())
	x := r.lastOpened()
	r.prompt("백업은?")
	r.stop(head+"1. 지금 (추천): 오늘 백업한다\n2. 나중에: 다음 주에 백업한다", stopTurnNormal)
	r.runChild(r.lastStopChild())
	y := r.lastOpened()
	if items := presentedItems(r.presented()); x == "" || y == x || !slices.Equal(items, []string{y}) {
		t.Fatalf("X %q · Y %q · 제시 %v - Y 는 제 카드를 열어 그것만 제시해야 한다", x, y, items)
	}
	r.prompt("추천대로")
	r.settleLast()
	if acts := r.actsTo(x); len(acts) != 0 {
		t.Fatalf("Y 를 보고 친 「추천대로」가 X 에 쓰였다: %v", acts)
	}
	if acts := r.actsTo(y); len(acts) != 1 || acts[0]["action"] != "choose" {
		t.Fatalf("Y 의 /act %v - 고르기 한 번이어야 한다", acts)
	}
	r.mu.Lock()
	finished := slices.Clone(r.finishes)
	r.mu.Unlock()
	if slices.Contains(finished, x) || r.count("POST", "/"+x+"/finish") != 0 {
		t.Fatalf("닫은 카드 %v - 보기만 같은 다른 질문 Y 가 답 없는 X 를 대체로 닫았다", finished)
	}
}

// 반례 A 의 묶음 꼴 · 반례 B · C(막음 - 대체가 같은 응답의 카드 · 다른 질문 카드를 닫음): 대체는 물음 지문이 글자 그대로 같고 이 자식이 제
// 카드로 쓰지 않는 앞 카드만이다.
const twoSameOptionsText = "배포 시점을 정해야 합니다.\n\n배포는 언제 할까요?\n\n1. 지금 (추천): 오늘\n2. 나중에: 다음 주\n\n" +
	"백업 시점도 정해야 합니다.\n\n백업은 언제 할까요?\n\n1. 지금 (추천): 오늘\n2. 나중에: 다음 주"

// 한 응답의 두 결정(보기 같음)을 연 일 파일이 남아(기한 · 지우기 전 중단) 재시도되면, 재시도는 형제 카드를 닫지 않는다.
func TestStopRetryDoesNotSupersedeASibling(t *testing.T) {
	for _, text := range []string{twoSameOptionsText} {
		r := newChatRig(t)
		r.autoOpen = true
		r.setOpen(`[]`)
		r.prompt("골라 줘")
		r.stop(text, stopTurnNormal)
		child := r.lastStopChild()
		jobs := filesWithPrefix(r, stopJobPrefix)
		if len(jobs) != 1 {
			t.Fatalf("일 파일 = %v", jobs)
		}
		raw, err := os.ReadFile(filepath.Join(r.ccDir(), jobs[0]))
		if err != nil {
			t.Fatal(err)
		}
		r.runChild(child)
		if err := os.WriteFile(filepath.Join(r.ccDir(), jobs[0]), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		r.runChild(child)
		r.mu.Lock()
		opened, finished := slices.Clone(r.opened), slices.Clone(r.finishes)
		r.mu.Unlock()
		if len(opened) != 2 || len(finished) != 0 || r.count("POST", "/finish") != 0 {
			t.Fatalf("%q: 연 카드 %v · 닫은 카드 %v - 두 카드를 열고 재시도가 형제를 닫지 않아야 한다", text, opened, finished)
		}
	}
}

// 배포 시점(지금 / 나중에) 카드에 답이 없는 채, 다음 응답이 백업 시점을 같은 보기로 물어도 배포 카드는 닫히지 않는다.
func TestStopOtherQuestionWithSameOptionsDoesNotSupersede(t *testing.T) {
	r := newChatRig(t)
	r.autoOpen = true
	r.setOpen(`[]`)
	r.prompt("배포 정리")
	r.stop("배포 시점을 정해야 합니다.\n\n배포는 언제 할까요?\n\n1. 지금 (추천): 오늘\n2. 나중에: 다음 주", stopTurnNormal)
	r.runChild(r.lastStopChild())
	x := r.lastOpened()
	r.prompt("백업은?")
	r.stop("백업 시점을 정해야 합니다.\n\n백업은 언제 할까요?\n\n1. 지금 (추천): 오늘\n2. 나중에: 다음 주", stopTurnNormal)
	r.runChild(r.lastStopChild())
	r.mu.Lock()
	finished := slices.Clone(r.finishes)
	r.mu.Unlock()
	if y := r.lastOpened(); y == x || len(finished) != 0 || r.count("POST", "/finish") != 0 {
		t.Fatalf("X %q · Y %q · 닫은 카드 %v - 다른 질문 Y 가 답 없는 X 를 닫았다", x, y, finished)
	}
}

// 응답 글에 적혀 제시되는 카드(refs)는 같은 물음 지문의 새 카드가 열려도 대체로 닫지 않는다. 앞 Stop 의 남은 일이 재시도로 제 카드로 쓴
// 카드도 닫지 않는다(이 자식이 맡은 일의 카드).
func TestStopDoesNotSupersedeCardsThisChildUses(t *testing.T) {
	old := "chat-ask-old000000001"
	r := newChatRig(t)
	r.setCard(old, decisionOf(t, stopDecisionText), false)
	r.setOpen(`[` + askedCard(t, old, stopDecisionText) + `]`)
	r.prompt("골라 줘")
	r.stop(stopDecisionText+"\n\n지난번 "+old+" 와 같은 물음이다.", stopTurnNormal)
	r.runChild(r.lastStopChild())
	if items := presentedItems(r.presented()); !slices.Contains(items, old) || r.count("POST", "/items/card") != 1 || r.count("POST", "/finish") != 0 {
		t.Fatalf("제시 %v · 카드 열기 %d · 닫기 %d - 새 카드를 열고, 적힌 %s 는 제시하고 닫지 않아야 한다", items,
			r.count("POST", "/items/card"), r.count("POST", "/finish"), old)
	}

	r = newChatRig(t)
	r.autoOpen = true
	r.setOpen(`[]`)
	r.prompt("골라 줘")
	r.stop(stopDecisionText, stopTurnNormal)
	jobs := filesWithPrefix(r, stopJobPrefix)
	raw, err := os.ReadFile(filepath.Join(r.ccDir(), jobs[0]))
	if err != nil {
		t.Fatal(err)
	}
	r.runChild(r.lastStopChild())
	x := r.lastOpened()
	if err := os.WriteFile(filepath.Join(r.ccDir(), jobs[0]), raw, 0o600); err != nil { // 앞 자식이 일 파일을 못 지웠다
		t.Fatal(err)
	}
	r.stop(stopDecisionText, stopTurnNormal)
	r.runChild(r.lastStopChild())
	if y := r.lastOpened(); y == x || r.count("POST", "/"+x+"/finish") != 0 {
		t.Fatalf("X %q · Y %q · X 닫기 %d - 남은 일이 재생한 X 를 닫지 않아야 한다", x, y, r.count("POST", "/"+x+"/finish"))
	}
}

// 같은 응답에서 명시 id 로 옮겨 적어 제시한 기존 카드 OLD 를 같은 응답의 형제 결정(같은 물음 지문)이 대체로 닫지 않는다.
func TestStopSiblingDoesNotSupersedeTheNamedCard(t *testing.T) {
	const deploy = "배포는 언제 할까요?\n\n1. 지금 (추천): 오늘\n2. 나중에: 다음 주"
	old := "chat-ask-old000000001"
	r := newChatRig(t)
	r.setCard(old, decisionOf(t, deploy), false)
	r.setOpen(`[` + askedCard(t, old, deploy) + `]`)
	r.prompt("골라 줘")
	r.stop(old+" 의 결정을 옮겨 적는다.\n\n"+deploy+"\n\n같은 것을 다시 적는다.\n\n"+deploy, stopTurnNormal)
	r.runChild(r.lastStopChild())
	r.mu.Lock()
	finished := slices.Clone(r.finishes)
	r.mu.Unlock()
	if items := presentedItems(r.presented()); !slices.Contains(items, old) || len(finished) != 0 || r.count("POST", "/finish") != 0 {
		t.Fatalf("제시 %v · 닫은 카드 %v - 제시한 %s 를 형제 결정이 닫지 않아야 한다", items, finished, old)
	}
}

// 중요(대체): 새 결정 꼴 카드를 열면 열기 전 스냅숏의 이 대화 열린 물음 가운데 같은 프로젝트 · chat-ask- id · 같은 물음 지문(제목 · 질문 ·
// 배경 · 보기 - 글자 그대로 되물음) · 후보 없음인 카드만 finish dropped 로 닫는다 - 스냅숏의 물은 차례 · 세대를 조건으로(그 사이 고름 ·
// 넘김 · 이동이면 서버가 거절). 보기가 다른 카드 · 보기만 같고 물음이 다른 카드 · 후보가 걸린 카드 · 다른 프로젝트 · 작업 카드는
// 그대로다. 스냅숏을 못 읽으면 아무것도 닫지 않는다.
func TestStopSupersedesOnlyTheUnansweredSameAsk(t *testing.T) {
	dec := decisionOf(t, stopDecisionText)
	other := decisionOf(t, "어느 쪽으로 할까요?\n\n1. A안 (추천): 빠르다\n2. B안: 느리다")
	open := strings.Join([]string{
		askedCard(t, "chat-ask-same00000001", stopDecisionText),
		askCardOf("chat-ask-other0000001", other),
		askCardOf("chat-ask-optsonly0001", dec), // 보기 · 질문은 같고 제목이 다르다 - 물음 지문이 다르다
		askedCard(t, "chat-ask-otherq000001", stopOtherQText),
		withCandidate(askedCard(t, "chat-ask-cand00000001", stopDecisionText), "c0000beef"),
		askedCard(t, "fd-work-card", stopDecisionText),
		strings.Replace(askedCard(t, "chat-ask-proj00000001", stopDecisionText), `"testproj"`, `"otherproj"`, 1),
	}, ",")
	r := newChatRig(t)
	r.setOpen(`[` + open + `]`)
	r.autoOpen = true // 연 카드가 닫기 직전 스냅숏에 보인다(물은 차례가 앞 카드보다 뒤 - stillSuperseded)
	r.prompt("골라 줘")
	r.stop(stopDecisionText, stopTurnNormal)
	r.runChild(r.lastStopChild())
	newID := r.lastOpened()
	r.mu.Lock()
	finished := slices.Clone(r.finishes)
	r.mu.Unlock()
	if !slices.Equal(finished, []string{"chat-ask-same00000001"}) {
		t.Fatalf("닫은 카드 %v - 같은 보기 · 후보 없는 이 프로젝트 결정 꼴 카드 하나만이어야 한다", finished)
	}
	var fin finishReq
	_ = json.Unmarshal(r.last("POST", "/chat-ask-same00000001/finish").body, &fin)
	if fin.Outcome != "dropped" || fin.ExpectTurn != 10 || fin.ExpectMark != 20 || fin.SessionID != "S1" || fin.SessionCC != chatCC ||
		fin.Project != "testproj" || !strings.Contains(fin.CloseReason, newID) || !strings.Contains(fin.Body, newID) {
		t.Fatalf("닫기 본문 %+v - dropped · 스냅숏 차례 10 · 세대 20 · 이 대화 · 새 카드 %s 를 가리켜야 한다", fin, newID)
	}

	r = newChatRig(t)
	r.prompt("골라 줘")
	r.mu.Lock()
	r.noticesQ = []string{"", noticesJSON(askedCard(t, "chat-ask-same00000001", stopDecisionText), ``)} // 열기 전 스냅숏을 못 읽음
	r.mu.Unlock()
	r.stop(stopDecisionText, stopTurnNormal)
	r.runChild(r.lastStopChild())
	if n := r.count("POST", "/finish"); n != 0 || r.count("POST", "/items/card") != 1 {
		t.Fatalf("스냅숏 못 읽음: 닫기 %d 번 · 카드 열기 %d 번 - 닫기 0 · 열기 1 이어야 한다", n, r.count("POST", "/items/card"))
	}
}

// 중요(대체 전 정산): X 를 보고 친 「추천대로」가 정산되기 전에 같은 물음을 글자 그대로 다시 물어도, Stop 자식은 그 답을 먼저 X 로
// 정산하고(/act 가 X 대체보다 앞) 그 뒤에 X 를 대체로 닫으려 한다 - 답이 닿은 X 는 서버가 already_chosen 으로 거절해 열린 채(고른 채)
// 남는다. 사람의 답이 대체된 카드로 가 조용히 stale 로 사라지지 않는다. 새 카드 Y 에는 쓰지 않는다(사람은 Y 를 보기 전에 쳤다). 대체
// 뒤에 온 늦은 답의 거절(409 item_closed → stale)은 서비스 시험 TestSupersededAskRefusesTheLateAnswer 가 잰다.
func TestStopSettlesThePendingAnswerBeforeSuperseding(t *testing.T) {
	r := newChatRig(t)
	r.autoOpen = true
	r.setOpen(`[]`)
	r.prompt("골라 줘")
	r.stop(stopDecisionText, stopTurnNormal)
	r.runChild(r.lastStopChild())
	x := r.lastOpened()
	r.prompt("추천대로") // 정산 자식은 아직 안 돈다
	seq := r.lastSeq()
	r.stop(stopDecisionText, stopTurnNormal)
	r.runChild(r.lastStopChild()) // Y 를 열고, 남은 기록을 정산한 뒤 X 대체를 시도한다
	y := r.lastOpened()
	r.mu.Lock()
	finished, reqs := slices.Clone(r.finishes), slices.Clone(r.reqs)
	r.mu.Unlock()
	actAt, finAt := -1, -1
	for i, q := range reqs {
		switch {
		case actAt < 0 && strings.HasSuffix(q.path, "/items/"+x+"/act"):
			actAt = i
		case finAt < 0 && strings.HasSuffix(q.path, "/items/"+x+"/finish"):
			finAt = i
		}
	}
	if y == x || len(finished) != 0 || actAt < 0 || finAt < actAt {
		t.Fatalf("X %q · Y %q · 닫은 카드 %v · X /act 자리 %d · X 닫기 자리 %d - 답을 X 로 먼저 보내고, 닫기는 그 뒤(거절)여야 한다", x, y,
			finished, actAt, finAt)
	}
	if ax, ay := r.actsTo(x), r.actsTo(y); len(ax) != 1 || ax[0]["action"] != "choose" || len(ay) != 0 || settledFor(r, seq).Result != settledWritten {
		t.Fatalf("미정산 답: X /act %v · Y /act %v · 정산 %+v - X 로 고르기 한 번, written 이어야 한다", ax, ay, settledFor(r, seq))
	}
}

// 중요(제시 먼저): 대체 닫기는 제시 기록을 채운 뒤에 한다 - 닫기가 서 있는(기한을 먹는) 동안에도 제시 기록에는 새 카드가 이미 있다.
func TestStopFillsPresentedBeforeSuperseding(t *testing.T) {
	r := newChatRig(t)
	r.autoOpen = true
	r.setOpen(`[]`)
	r.prompt("골라 줘")
	r.stop(stopDecisionText, stopTurnNormal)
	r.runChild(r.lastStopChild())
	x := r.lastOpened()
	r.stop(stopDecisionText, stopTurnNormal)
	release := make(chan struct{})
	r.mu.Lock()
	r.gates, r.gateHit = map[string]chan struct{}{"POST /" + x + "/finish": release}, make(chan string, 4)
	r.mu.Unlock()
	done := make(chan struct{})
	go func() { r.runChild(r.lastStopChild()); close(done) }()
	select {
	case <-r.gateHit:
	case <-done:
		t.Fatal("X 를 닫으려 하지 않았다")
	}
	y := r.lastOpened()
	items := presentedItems(r.presented())
	close(release)
	<-done
	if y == x || !slices.Equal(items, []string{y}) {
		t.Fatalf("닫기가 선 동안 제시 %v - 새 카드 %s 가 이미 있어야 한다", items, y)
	}
}

// 같은 Stop 일의 재시도(응답을 잃어 일 파일이 남음)가 받은 재생 카드가 아직 열려 있으면 그 카드를 제시하고, 열기 전 스냅숏에 그 카드가
// 실려 있어도 대체로 닫지 않는다(제 카드를 닫지 않는다).
func TestStopRetriedJobDoesNotSupersedeItsOwnCard(t *testing.T) {
	r := newChatRig(t)
	r.autoOpen = true
	r.setOpen(`[]`)
	r.prompt("골라 줘")
	r.stop(stopDecisionText, stopTurnNormal)
	child := r.lastStopChild()
	jobs := filesWithPrefix(r, stopJobPrefix)
	if len(jobs) != 1 {
		t.Fatalf("일 파일 = %v", jobs)
	}
	raw, err := os.ReadFile(filepath.Join(r.ccDir(), jobs[0]))
	if err != nil {
		t.Fatal(err)
	}
	r.runChild(child)
	if err := os.WriteFile(filepath.Join(r.ccDir(), jobs[0]), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	r.runChild(child)
	r.mu.Lock()
	finished := slices.Clone(r.finishes)
	r.mu.Unlock()
	if id := r.lastOpened(); len(finished) != 0 || !slices.Equal(presentedItems(r.presented()), []string{id}) {
		t.Fatalf("재시도: 닫은 카드 %v · 제시 %v - 제 카드 %s 를 닫지 않고 제시해야 한다", finished, presentedItems(r.presented()), id)
	}
}

// 중요(후보가 닿은 앞 카드): X 를 보고 친 「응」이 Stop 자식의 남은 기록 정산에서 X 의 후보로 적힌 뒤에는(고르기가 아니라 확인 줄을 기다리는
// 답), 같은 물음을 글자 그대로 다시 물은 새 카드가 X 를 대체로 닫지 않는다 - 카드를 열기 전 스냅숏에는 후보가 없어도, 닫기 직전 다시 읽은
// 스냅숏이 후보를 본다(stillSuperseded). 이 가짜 서버는 후보 카드의 닫기를 거절하지 않는다 - 서버의 같은 거절(refuseDroppingAnsweredAsk)과
// 따로 클라이언트의 거르기를 잰다(서버 몫은 서비스 시험 TestSupersedeRefusesACardWithACandidate).
func TestStopDoesNotSupersedeACardThatGotACandidate(t *testing.T) {
	r := newChatRig(t)
	r.autoOpen = true
	r.setOpen(`[]`)
	r.prompt("골라 줘")
	r.stop(stopDecisionText, stopTurnNormal)
	r.runChild(r.lastStopChild())
	x := r.lastOpened()
	r.prompt("응")
	r.stop(stopDecisionText, stopTurnNormal)
	r.runChild(r.lastStopChild())
	acts := r.actsTo(x)
	if len(acts) != 1 || acts[0]["action"] != board.ActCandidate {
		t.Fatalf("X 로 간 동작 %v - 「응」이 후보 하나로 정산돼야 한다(시험 전제)", acts)
	}
	if y := r.lastOpened(); y == x {
		t.Fatalf("되물음이 새 카드를 열지 않았다(%s) - 시험 전제", y)
	}
	r.mu.Lock()
	finished := slices.Clone(r.finishes)
	r.mu.Unlock()
	if len(finished) != 0 || r.count("POST", "/"+x+"/finish") != 0 {
		t.Fatalf("후보가 닿은 X(%s)를 대체로 닫으려 했다: 닫음 %v", x, finished)
	}
}

// 앞 카드의 물은 차례가 새 카드보다 뒤면(늦게 돈 옛 호출의 자식이 연 카드 - 더 새로 물은 카드가 이미 있다) 닫지 않는다: 순서는 물은 차례로
// 잰다. 새 카드가 닫기 직전 스냅숏에 안 보여도 순서를 모르니 닫지 않는다.
func TestStopSupersedesOnlyAnEarlierAskedTurn(t *testing.T) {
	for _, c := range []struct {
		name     string
		turn     string
		autoOpen bool
		want     int
	}{
		{"앞 카드가 먼저 물음", `"asked_turn":10`, true, 1},
		{"앞 카드가 나중에 물음", `"asked_turn":1000`, true, 0},
		{"새 카드가 안 보임", `"asked_turn":10`, false, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			same := strings.Replace(askedCard(t, "chat-ask-same00000001", stopDecisionText), `"asked_turn":10`, c.turn, 1)
			r := newChatRig(t)
			r.autoOpen = c.autoOpen
			r.prompt("골라 줘")
			r.mu.Lock()
			r.noticesQ = []string{noticesJSON(same, ``)}
			r.notices = noticesJSON(same, ``)
			r.mu.Unlock()
			r.stop(stopDecisionText, stopTurnNormal)
			r.runChild(r.lastStopChild())
			if r.count("POST", "/items/card") != 1 {
				t.Fatalf("카드 열기 %d 번 - 시험 전제는 1", r.count("POST", "/items/card"))
			}
			if n := r.count("POST", "/chat-ask-same00000001/finish"); n != c.want {
				t.Fatalf("앞 카드 닫기 %d 번, want %d", n, c.want)
			}
		})
	}
}

// 대체 직전 다시 읽은 스냅숏이 앞 카드를 대체할 수 없다고 말하면(못 읽음 · 다시 물어 차례가 바뀜 · 후보 · 안 보임) 닫기를 보내지 않는다.
// 열기 전 스냅숏은 첫 notices 하나(noticesQ)이고, 그 뒤 읽기는 r.notices 다.
func TestStopRereadsTheSnapshotBeforeSuperseding(t *testing.T) {
	same := askedCard(t, "chat-ask-same00000001", stopDecisionText)
	for _, c := range []struct {
		name, after string // after 는 닫기 직전 스냅숏의 열린 물음(빈 글이면 못 읽음)
		want        int
	}{
		{"그대로", same, 1},
		{"못 읽음", "", 0},
		{"다시 물음", strings.Replace(same, `"asked_turn":10`, `"asked_turn":12`, 1), 0},
		{"세대 바뀜", strings.Replace(same, `"asked_mark":20`, `"asked_mark":21`, 1), 0},
		{"후보", withCandidate(same, "c0000beef"), 0},
		{"물음 지문 바뀜", strings.Replace(same, `"ask_hash":"`, `"ask_hash":"x`, 1), 0},
		{"다른 프로젝트", strings.Replace(same, `"testproj"`, `"otherproj"`, 1), 0},
		{"안 보임", askCardOf("chat-ask-other0000001", decisionOf(t, stopDecisionText)), 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newChatRig(t)
			r.autoOpen = true
			r.prompt("골라 줘")
			r.mu.Lock()
			r.noticesQ = []string{noticesJSON(same, ``)}
			r.notices = ""
			if c.after != "" {
				r.notices = noticesJSON(c.after, ``)
			}
			r.mu.Unlock()
			r.stop(stopDecisionText, stopTurnNormal)
			r.runChild(r.lastStopChild())
			if r.count("POST", "/items/card") != 1 {
				t.Fatalf("카드 열기 %d 번 - 시험 전제는 1", r.count("POST", "/items/card"))
			}
			if n := r.count("POST", "/chat-ask-same00000001/finish"); n != c.want {
				t.Fatalf("앞 카드 닫기 %d 번, want %d", n, c.want)
			}
		})
	}
}

// 중요(근거 없는 결정): 일반 물음 줄 · 보기뿐인 결정(근거 없음 - 제목이 「어느 쪽으로 할까요?」로 떨어진다)은 서로 다른 응답 회차의 다른
// 질문이 같은 물음 지문을 지어도 앞 카드를 대체하지 않는다. 근거 있는 같은 꼴 되물음은 대체한다(TestStopSupersedesOnlyTheUnansweredSameAsk).
func TestStopGroundlessDecisionDoesNotSupersede(t *testing.T) {
	const generic = "어느 쪽으로 할까요?\n\n1. 지금 (추천): 오늘\n2. 나중에: 다음 주"
	r := newChatRig(t)
	r.autoOpen = true
	r.setOpen(`[]`)
	r.prompt("배포 정리")
	r.stop(generic, stopTurnNormal)
	r.runChild(r.lastStopChild())
	x := r.lastOpened()
	r.prompt("백업은?")
	r.stop(generic, stopTurnNormal)
	r.runChild(r.lastStopChild())
	if y := r.lastOpened(); y == "" || y == x {
		t.Fatalf("두 응답이 카드 둘을 열어야 한다: X=%s Y=%s", x, y)
	}
	r.mu.Lock()
	finished := slices.Clone(r.finishes)
	title := r.openedTitle[x]
	r.mu.Unlock()
	if len(finished) != 0 {
		t.Fatalf("근거 없는 결정이 앞 카드 %s(제목 %q)를 닫았다: %v", x, title, finished)
	}
}

// 판올림 창: 앞 카드의 물음 지문을 서버가 옛 판(「a0:…」)으로 냈어도, 대체 판정은 그 판으로 새 결정의 지문을 지어 맞대므로(board.DecisionAskHashAs)
// 글자 그대로 되물은 앞 카드를 닫는다. 같은 옛 판이라도 다른 물음이면 닫지 않는다.
func TestStopSupersedeMatchesTheServersAskHashVersion(t *testing.T) {
	restore := board.AddAskHashVersionForTest("a0", func(title, _ string, _ []string) string { return "old-" + title })
	t.Cleanup(restore)
	a := board.ChatAskOf(stopDecisionText)
	title := cardTitle(stopDecisionOf(chatCC, "1", a.Decisions[0], nil))
	reAsk := func(card string) string {
		return regexp.MustCompile(`"ask_hash":"[^"]*"`).ReplaceAllString(card, `"ask_hash":"a0:old-`+title+`"`)
	}
	open := strings.Join([]string{
		reAsk(askedCard(t, "chat-ask-oldver000001", stopDecisionText)),
		strings.Replace(reAsk(askedCard(t, "chat-ask-oldver000002", stopDecisionText)), "a0:old-", "a0:old-x", 1),
	}, ",")
	r := newChatRig(t)
	r.setOpen(`[` + open + `]`)
	r.autoOpen = true
	r.prompt("골라 줘")
	r.stop(stopDecisionText, stopTurnNormal)
	r.runChild(r.lastStopChild())
	r.mu.Lock()
	finished := slices.Clone(r.finishes)
	r.mu.Unlock()
	if !slices.Equal(finished, []string{"chat-ask-oldver000001"}) {
		t.Fatalf("닫은 카드 %v - 옛 판 지문이 같은 물음인 카드 하나만이어야 한다", finished)
	}
}
