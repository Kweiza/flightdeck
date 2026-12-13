//go:build unix

package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/service"
)

// 대화 표지 올리기(session_marks.go)를 chatRig 가짜 서버로 잰다: 로컬 표지 셋(질문 · 미확인 · 사람 손)이 정산 자식 끝의 길 하나로
// /sessions/{id}/signals 의 표지 kind 로 올라가는지.

const marksHZ = `{"ok":true,"asks":true,"act_binding":true,"deliveries":true,"chat_answers":true,"act_ask_hash":true,"session_marks":true}`

func newMarksRig(t *testing.T) *chatRig {
	r := newChatRig(t)
	r.hz = marksHZ
	r.setOpen(`[]`)
	return r
}

// sentMark 는 받은 표지 요청 하나다.
type sentMark struct {
	key  string
	body markBody
}

// markPosts 는 받은 표지 요청이다(받은 순서 - 재시도 포함).
func (r *chatRig) markPosts(kind string) []sentMark {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []sentMark
	for _, q := range r.reqs {
		if q.method != http.MethodPost || !strings.HasSuffix(q.path, "/signals") {
			continue
		}
		var b markBody
		if json.Unmarshal(q.body, &b) == nil && b.Kind == kind && strings.Contains(string(q.body), `"mark"`) {
			out = append(out, sentMark{q.key, b})
		}
	}
	return out
}

// runAll 은 아직 안 돌린 자식을 모두 돌린다(모은 차례대로).
func (r *chatRig) runAll(from int) int {
	for ; from < len(r.spawned); from++ {
		r.runChild(r.spawned[from])
	}
	return from
}

// 보통 턴의 예/아니오 질문 표지는 Stop 자식이 한 번 올리고(대화 cc · 꼴 · 앞부분 · 고정 멱등 키), 다시 돌려도 한 번이며, 다음 사람 지시가
// 그 표지를 지우면 지움을 올린다. 사람 손 판정은 바뀔 때만 한 번이다.
func TestMarksReachTheBoardThroughTheSettleChild(t *testing.T) {
	r := newMarksRig(t)
	r.prompt("시작해")
	ran := r.runAll(0)
	if hs := r.markPosts(service.MarkKindHuman); len(hs) != 1 || hs[0].body.Mark.Verdict != "yes" || hs[0].body.Mark.Via == "" ||
		hs[0].body.Mark.CC != chatCC {
		t.Fatalf("사람 손 표지 = %+v", hs)
	}
	r.stop(stopYesNoText, stopTurnNormal)
	if len(r.spawned) == ran {
		t.Fatal("올릴 표지가 있는데 Stop 이 자식을 안 띄웠다")
	}
	ran = r.runAll(ran)
	asks := r.markPosts(service.MarkKindAsk)
	m, _ := r.mark()
	if len(asks) != 1 || asks[0].body.Mark.CC != chatCC || asks[0].body.Mark.Shape != board.AskShapeYesNo || asks[0].body.Mark.Head == "" ||
		asks[0].body.Mark.Seq != turnSeqNum(m.Seq) || !strings.HasPrefix(asks[0].key, "fd-mark-") {
		t.Fatalf("질문 표지 요청 = %+v (로컬 %+v)", asks, m)
	}
	r.runChild(r.lastStopChild())
	if n := len(r.markPosts(service.MarkKindAsk)); n != 1 {
		t.Fatalf("올린 표지를 다시 보냈다: %d", n)
	}
	r.prompt("응 배포해")
	r.runAll(ran)
	asks = r.markPosts(service.MarkKindAsk)
	if len(asks) != 2 || asks[1].body.Mark.Shape != board.AskCleared || asks[1].body.Mark.Head != "" {
		t.Fatalf("지움 표지 = %+v", asks)
	}
	if n := len(r.markPosts(service.MarkKindHuman)); n != 1 {
		t.Fatalf("같은 사람 손 판정을 다시 올렸다: %d", n)
	}
}

// 대기 턴 · 재진입의 질문 표지는 올리지 않는다(계측만). 그런 표지가 앞 표지를 덮어써도 지움을 보내지 않는다.
func TestMarksSkipWaitTurnQuestions(t *testing.T) {
	r := newMarksRig(t)
	r.prompt("시작해")
	ran := r.runAll(0)
	r.stop(stopYesNoText, stopTurnNormal)
	ran = r.runAll(ran)
	r.stop(stopProseText, stopTurnWait)
	r.stop(stopYesNoText, stopTurnReentry)
	r.runAll(ran)
	asks := r.markPosts(service.MarkKindAsk)
	if len(asks) != 1 || asks[0].body.Mark.Shape != board.AskShapeYesNo {
		t.Fatalf("대기 · 재진입 표지를 올렸다: %+v", asks)
	}
}

// 사람 손이 「예」가 아닌 대화(모름 · 아니오)의 질문 표지는 올리지 않는다 - 카드와 같은 문턱이다(그 대화의 프롬프트는 로컬 표지를 못 거두고
// 서버의 뒤 지시도 안 남아 보드에 끝없이 남는다). 같은 대화가 「예」로 돌아온 뒤의 질문은 올린다.
func TestMarksOnlyFromHumanYesConversations(t *testing.T) {
	for _, attended := range []string{"", "0"} {
		t.Run("attended="+attended, func(t *testing.T) {
			r := newMarksRig(t)
			r.attended = attended
			r.prompt("시작해")
			ran := r.runAll(0)
			r.stop(stopYesNoText, stopTurnNormal)
			ran = r.runAll(ran)
			if m, ok := r.mark(); !ok || m.Human == "yes" {
				t.Fatalf("로컬 표지(계측)는 남고 판정이 실려야 한다: %+v %v", m, ok)
			}
			if asks := r.markPosts(service.MarkKindAsk); len(asks) != 0 {
				t.Fatalf("사람 손 %q 대화의 질문 표지를 올렸다: %+v", attended, asks)
			}
			r.attended = "1"
			r.stop(stopYesNoText, stopTurnNormal)
			r.runAll(ran)
			if asks := r.markPosts(service.MarkKindAsk); len(asks) != 1 || asks[0].body.Mark.Shape != board.AskShapeYesNo {
				t.Fatalf("「예」 대화의 질문 표지 = %+v", asks)
			}
		})
	}
}

// 사람 손 판정이 예 → 예 아님 → 예로 돌아오면 세 번 다 올라가고 멱등 키가 서로 다르다 - 키가 판정 글만이면 셋째 요청이 첫 요청의 재생으로
// 삼켜져 서버에는 앞 판정이 남는다.
func TestHumanMarkKeyFollowsTheIntake(t *testing.T) {
	r := newMarksRig(t)
	ran := 0
	for _, attended := range []string{"1", "0", "1"} {
		r.attended = attended
		r.prompt("다음")
		ran = r.runAll(ran)
	}
	hs := r.markPosts(service.MarkKindHuman)
	if len(hs) != 3 || hs[0].body.Mark.Verdict != "yes" || hs[1].body.Mark.Verdict == "yes" || hs[2].body.Mark.Verdict != "yes" {
		t.Fatalf("사람 손 표지 = %+v", hs)
	}
	if hs[0].key == hs[2].key || hs[0].key == hs[1].key || hs[1].key == hs[2].key {
		t.Fatalf("판정이 돌아온 표지의 멱등 키가 앞 요청과 같다: %q %q %q", hs[0].key, hs[1].key, hs[2].key)
	}
}

// 다른 지문(FD_URL · FD_TOKEN 을 덮은 셸)이 남긴 표지는 올리지 않는다.
func TestMarksFromAnotherEndpointStayLocal(t *testing.T) {
	r := newMarksRig(t)
	r.prompt("시작해")
	ran := r.runAll(0)
	r.stop(stopYesNoText, stopTurnNormal)
	path := filepath.Join(r.ccDir(), askMarkFile)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	_ = json.Unmarshal(b, &raw)
	raw["endpoint"] = "다른 지문"
	b, _ = json.Marshal(raw)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	r.runAll(ran)
	if asks := r.markPosts(service.MarkKindAsk); len(asks) != 0 {
		t.Fatalf("다른 지문의 표지를 올렸다: %+v", asks)
	}
}

// 결과 모름 · 서버 실패는 상태를 안 적어 다음 자식이 같은 키로 다시 보낸다. 꼴 거절 · 대화 바뀜은 버린다(다시 안 보냄). 표지 경로가 없는
// 서버(옛 판으로 내림)면 그 실행은 더 안 보낸다.
func TestMarksRetryDropAndStop(t *testing.T) {
	r := newMarksRig(t)
	r.prompt("시작해")
	ran := r.runAll(0)
	r.markQueue = []string{"503 unavailable"}
	r.stop(stopYesNoText, stopTurnNormal)
	child := r.lastStopChild()
	r.runAll(ran)
	r.runChild(child)
	asks := r.markPosts(service.MarkKindAsk)
	if len(asks) != 2 || asks[0].key != asks[1].key {
		t.Fatalf("실패 뒤 같은 키로 다시 보내지 않았다: %+v", asks)
	}
	r.runChild(child)
	if n := len(r.markPosts(service.MarkKindAsk)); n != 2 {
		t.Fatalf("성공한 표지를 또 보냈다: %d", n)
	}

	r.markQueue = []string{"409 " + service.CodeCCChanged}
	r.stop(stopYesNoText, stopTurnNormal) // 새 질문 표지
	r.runChild(child)
	r.runChild(child)
	if n := len(r.markPosts(service.MarkKindAsk)); n != 3 {
		t.Fatalf("버린 표지를 다시 보냈다(또는 안 보냈다): %d", n)
	}

	r.markQueue = []string{"404 no_route"}
	writeUnlinkedForTest(t, r, "1767225600000000001-0000000a")
	writeUnlinkedForTest(t, r, "1767225600000000002-0000000b")
	r.stop(stopYesNoText, stopTurnNormal)
	r.runChild(child)
	if n := len(r.markPosts(service.MarkKindUnlinked)); n != 0 {
		t.Fatalf("표지 경로가 없는 서버에 이어 보냈다: %d", n)
	}
	r.runChild(child) // 다음 실행은 능력 표지(이 rig 는 그대로 켜짐)를 다시 읽어 보낸다
	if n := len(r.markPosts(service.MarkKindUnlinked)); n != 2 {
		t.Fatalf("미확인 표지 %d, want 2", n)
	}
}

// writeUnlinkedForTest 는 정산이 남기는 미확인 표지 하나를 지금 지문으로 적는다.
func writeUnlinkedForTest(t *testing.T, r *chatRig, seq string) {
	t.Helper()
	b, _ := json.Marshal(unlinkedMark{V: turnRecordV, Seq: seq, Head: "A로 해", Why: "bare_named", Endpoint: r.endpoint()})
	if err := os.WriteFile(filepath.Join(r.ccDir(), unlinkedPrefix+seq+".json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// 서버가 표지를 모르면(능력 표지 없음) 표지를 올리지 않고, 올리려고 자식을 늘리지도 않는다.
func TestMarksNeedTheServerMarker(t *testing.T) {
	r := newChatRig(t)
	r.setOpen(`[]`)
	r.prompt("시작해")
	ran := r.runAll(0)
	r.stop("끝냈다.", stopTurnNormal)
	ran2 := len(r.spawned)
	r.runAll(ran)
	r.stop(stopYesNoText, stopTurnNormal)
	if len(r.spawned) != ran2 {
		t.Fatalf("표지를 모르는 서버인데 예/아니오 질문에 자식을 띄웠다: %v", r.spawned[ran2:])
	}
	for _, k := range []string{service.MarkKindAsk, service.MarkKindHuman, service.MarkKindUnlinked} {
		if n := len(r.markPosts(k)); n != 0 {
			t.Fatalf("표지를 모르는 서버에 %s 를 보냈다: %d", k, n)
		}
	}
}

// 질문 도구의 예/아니오 질문(카드 없음)도 표지가 있으면 같은 자식이 올리고, Post 의 답이 표지를 지우면 지움을 올린다.
func TestMarksFromTheAskTool(t *testing.T) {
	r := newAskqRig(t)
	r.hz = strings.Replace(askqHZ, `"ask_tool":true`, `"ask_tool":true,"session_marks":true`, 1)
	r.prompt("시작해")
	r.runAll(0)
	qs := []map[string]any{askqQ("지금 배포할까요?", false, "Yes, proceed", "No")}
	r.askq(askqID, qs, nil)
	kids := r.askqChildren()
	if len(kids) != 1 {
		t.Fatalf("표지를 올릴 자식 %d", len(kids))
	}
	r.runChild(kids[0])
	asks := r.markPosts(service.MarkKindAsk)
	if len(asks) != 1 || asks[0].body.Mark.Shape != board.AskShapeYesNo || asks[0].body.Mark.Head == "" || asks[0].body.Mark.Seq <= 0 {
		t.Fatalf("질문 도구 표지 = %+v (순번은 표지를 남긴 때 - 서버가 뒤 지시의 순번과 맞댄다)", asks)
	}
	r.askq(askqID, qs, map[string]string{"지금 배포할까요?": "Yes, proceed"})
	kids = r.askqChildren()
	r.runChild(kids[len(kids)-1])
	if asks = r.markPosts(service.MarkKindAsk); len(asks) != 2 || asks[1].body.Mark.Shape != board.AskCleared {
		t.Fatalf("Post 뒤 지움 = %+v", asks)
	}
	if r.count(http.MethodPost, "/items/card") != 0 {
		t.Fatal("예/아니오 질문에 카드를 열었다")
	}
}

// 표지 요청 몸의 칸 이름은 서버(api 의 signalRequest · markRequest - TestSignalsCarryConversationMarks 가 같은 이름으로 보낸다)와 같다.
func TestMarkBodyWire(t *testing.T) {
	b, _ := json.Marshal(markBody{Kind: service.MarkKindAsk, Mark: markField{CC: "c", Seq: 1, Shape: "s", Head: "h", Why: "w", Verdict: "v", Via: "x"}})
	const want = `{"kind":"ask_mark","mark":{"cc":"c","seq":1,"shape":"s","text":"h","why":"w","verdict":"v","basis":"x"}}`
	if string(b) != want {
		t.Fatalf("표지 몸 = %s, want %s", b, want)
	}
}

// writeLateUnlinkedForTest 는 끝난 대화에 남은 미확인 표지 하나(기록의 세션 행 session 이 적힌 것 - 기기 훑기의 몫)를 지금 지문으로 적는다.
func writeLateUnlinkedForTest(t *testing.T, r *chatRig, seq, session string) {
	t.Helper()
	d, err := turnDir(r.state, agentTestServer, chatCC) // 대화 폴더를 연다(처음이면 만든다)
	if err != nil {
		t.Fatal(err)
	}
	d.close()
	b, _ := json.Marshal(unlinkedMark{V: turnRecordV, Seq: seq, Head: "A로 해", Why: "bare_named", Endpoint: r.endpoint(), Session: session})
	if err := os.WriteFile(filepath.Join(r.ccDir(), unlinkedPrefix+seq+".json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// 기기 훑기가 표지에 적힌 세션 행으로 올린 미확인 표지가 세션 행 없음(404 not_found) · 남의 기기 행(403 session_not_yours)으로 거절되면 버린다 -
// 다시 보내도 안 적히므로 매 훑기가 같은 거절에 예산을 쓰지 않는다. 결과 모름(503)은 다음 훑기가 같은 키로 다시 보낸다.
func TestLateMarksDropAGoneOrForeignSession(t *testing.T) {
	r := newMarksRig(t)
	seqs := []string{"1767225600000000001-0000000a", "1767225600000000002-0000000b", "1767225600000000003-0000000c"}
	for i, seq := range seqs {
		writeLateUnlinkedForTest(t, r, seq, "S"+strconv.Itoa(i+7))
	}
	r.markQueue = []string{"404 not_found", "403 session_not_yours", "503 unavailable"}
	r.sweepHere()
	if n := len(r.markPosts(service.MarkKindUnlinked)); n != 3 {
		t.Fatalf("첫 훑기의 표지 요청 %d, want 3", n)
	}
	r.sweepHere()
	r.sweepHere()
	got := r.markPosts(service.MarkKindUnlinked)
	if len(got) != 4 || got[3].body.Mark.Seq != turnSeqNum(seqs[2]) || got[3].key != got[2].key {
		t.Fatalf("훑기 셋 뒤 표지 요청 %+v - 버린 둘은 다시 안 보내고 결과 모름 하나만 같은 키로 한 번 더여야 한다", got)
	}
}

// 표지의 멱등 키는 세션 행과 무관하다(대화 · 종류 · 표지 이름): 같은 표지가 다른 세션 행으로 가도 같은 키이고, 서버가 그 키를 이미 다른 행으로
// 적었다고 거절하면(409 idempotency_conflict) 적힌 것으로 치고 다시 안 보낸다 - 같은 대화의 세션 행 둘에 표지가 두 번 남지 않는다.
func TestMarkKeyIgnoresTheSessionRow(t *testing.T) {
	r := newMarksRig(t)
	const seq = "1767225600000000001-0000000a"
	writeLateUnlinkedForTest(t, r, seq, "S7")
	r.sweepHere()
	// 그 표지를 다른 세션 행으로 다시 보내게 한다(올린 상태를 지우고 표지의 세션 행을 바꾼다).
	if err := os.Remove(filepath.Join(r.ccDir(), marksSentFile)); err != nil {
		t.Fatal(err)
	}
	writeLateUnlinkedForTest(t, r, seq, "S8")
	r.markQueue = []string{"409 " + service.CodeIdempotencyConflict}
	r.sweepHere()
	r.sweepHere()
	got := r.markPosts(service.MarkKindUnlinked)
	if len(got) != 2 || got[0].key != got[1].key {
		t.Fatalf("표지 요청 %+v - 두 세션 행에 같은 키로 한 번씩이어야 한다(거절된 둘째는 다시 안 보낸다)", got)
	}
	if to := r.unlinkedPostsTo("S8"); len(to) != 1 {
		t.Fatalf("둘째 세션 행으로 간 요청 %d, want 1", len(to))
	}
}
