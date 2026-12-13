//go:build unix

package main

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 정산 · 전달 보고의 복구 몫(서버 · 토큰 지문, 남의 대화가 받은 거절, 출력 시도 색인, 잠금 잃음, 훑기 문턱, 결과 모름의 시도 셈)을 잰다.

// runChildEnv 는 정산 자식 한 번을 rig 환경에 extra 를 덮어 돈다(시험 프로세스 안).
func (r *chatRig) runChildEnv(args []string, extra map[string]string) {
	env := r.env()
	for k, v := range extra {
		env[k] = v
	}
	var out, errb bytes.Buffer
	run(args, envOf(env), strings.NewReader(""), &out, &errb)
}

// otherChild 는 다른 대화(cc-other)의 UPS 정산 자식 인자다(이번 접수는 없는 번호 - 훑기만 한다).
func otherChild() []string {
	return []string{"hook", "settle", "--background", "--server", agentTestServer, "--cc", "cc-other",
		"--seq", fmt.Sprintf("%019d-%08x", time.Now().UnixNano(), 7), "--harness", "claude"}
}

// agedAnswer 는 「q1 A안」 접수 하나를 훑기 나이를 넘긴 미정산 기록으로 둔다(색인 줄은 새 번호로).
func agedAnswer(t *testing.T, r *chatRig) string {
	t.Helper()
	r.prompt("q1 A안")
	seq := ageRecord(t, r.ccDir(), onlySeq(t, r), time.Hour)
	root, _ := turnRoot(r.state, agentTestServer)
	defer root.close()
	if err := writeTurnJSON(root, openIndexFile, openIndex{V: turnRecordV, Open: []openRef{{CC: chatCC, Seq: seq}}}); err != nil {
		t.Fatal(err)
	}
	return seq
}

// 서버 · 토큰 지문: FD_TOKEN 을 덮은 실행의 훑기는 다른 지문으로 접수한 기록을 정산하지 않는다(엉뚱한 주체로 보내 403 · 404 로 닫지 않게).
// 접수한 실행과 같은 지문의 훑기는 정산한다.
func TestSweepSettlesOnlyTheSameEndpoint(t *testing.T) {
	r := newChatRig(t)
	seq := agedAnswer(t, r)
	r.runChildEnv(otherChild(), map[string]string{"FD_TOKEN": "fdd_" + strings.Repeat("z", 40)})
	if n := r.count("POST", "/act"); n != 0 {
		t.Fatalf("다른 토큰의 훑기가 /act %d 번 - 지문이 다른 기록은 건드리지 않아야 한다", n)
	}
	if s := readSettled(t, r.ccDir(), seq); s.Result != "" {
		t.Fatalf("다른 토큰의 훑기가 기록을 닫았다: %+v", s)
	}
	r.runChild(otherChild())
	if n := r.count("POST", "/act"); n != 1 || readSettled(t, r.ccDir(), seq).Result != settledWritten {
		t.Fatalf("같은 지문의 훑기 /act %d 번 · 정산 %+v", n, readSettled(t, r.ccDir(), seq))
	}
}

// 남의 대화를 훑다 받은 403 · 404 는 그 기록을 닫지도 그 대화의 채팅 답을 끄지도 않는다(그 대화 몫으로 남긴다). 같은 403 을 그 대화의 자식이
// 받으면 지금처럼 forbidden 으로 닫고 끈다.
func TestForeignRefusalLeavesTheRecord(t *testing.T) {
	for _, st := range []int{http.StatusForbidden, http.StatusNotFound} {
		t.Run(fmt.Sprint(st), func(t *testing.T) {
			r := newChatRig(t)
			seq := agedAnswer(t, r)
			r.actStatus = st
			r.runChild(otherChild())
			if n := r.count("POST", "/act"); n != 1 {
				t.Fatalf("/act %d 번", n)
			}
			if s := readSettled(t, r.ccDir(), seq); s.Result != "" {
				t.Fatalf("남의 대화 훑기가 받은 %d 로 기록을 닫았다: %+v", st, s)
			}
			if _, err := os.Stat(filepath.Join(r.ccDir(), "chat.off")); err == nil {
				t.Fatalf("남의 대화 훑기가 받은 %d 로 그 대화의 채팅 답을 껐다", st)
			}
			if st != http.StatusForbidden {
				return
			}
			own := []string{"hook", "settle", "--background", "--server", agentTestServer, "--cc", chatCC, "--seq", seq, "--harness", "claude"}
			r.runChild(own)
			if s := readSettled(t, r.ccDir(), seq); s.Result != settledUnknown {
				t.Fatalf("그 대화 자식의 같은 키 재시도 403 = %+v, want unknown(한 번 보낸 키)", s)
			}
		})
	}
}

// 보드 답 출력 시도는 정산 색인에 오른다: 실은 UPS 의 보고 자식이 죽고 그 창이 닫혀도 다른 대화의 훑기가 출력 시도 · 수령을 보고하고, 끝나면
// 기록과 색인 줄을 뺀다.
func TestSweepReportsAnOrphanedDelivery(t *testing.T) {
	r := newChatRig(t)
	r.transcript = filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(r.transcript, []byte(`{"type":"user"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.deliveries = `[{"id":"0123456789ab","project":"testproj","item":"q9","title":"t","choice":"예","state":"pending","chosen_at":"2026-01-01T00:00:00Z","closes":true}]`
	r.prompt("고마워")
	root, _ := turnRoot(r.state, agentTestServer)
	defer root.close()
	var emit openRef
	for _, o := range readOpenIndex(root) {
		if o.Emit == "0123456789ab" {
			emit = o
		}
	}
	if emit.Emit == "" {
		t.Fatalf("출력 시도가 색인에 없다: %v", readOpenIndex(root))
	}
	old := fmt.Sprintf("%019d-%s", time.Now().Add(-time.Hour).UnixNano(), strings.SplitN(emit.Seq, "-", 2)[1])
	_ = writeTurnJSON(root, openIndexFile, openIndex{V: turnRecordV, Open: []openRef{{CC: chatCC, Seq: old, Emit: emit.Emit}}})
	f, err := os.OpenFile(r.transcript, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(f, `{"attachment":{"type":"hook_additional_context","content":["[fd 보드 답 #d0123456789ab] q9"]}}`)
	f.Close()
	r.runChild(otherChild())
	if r.count("POST", "/emitted") != 1 || r.count("POST", "/received") != 1 {
		t.Fatalf("다른 대화의 훑기 뒤 출력 시도 %d · 수령 %d - 하나씩이어야 한다", r.count("POST", "/emitted"), r.count("POST", "/received"))
	}
	if _, err := os.Stat(filepath.Join(r.ccDir(), "0123456789ab.emit")); err == nil {
		t.Fatal("수령 뒤에도 출력 시도 기록이 남았다")
	}
	if ix := readOpenIndex(root); len(ix) != 0 {
		t.Fatalf("수령 뒤 색인 %v", ix)
	}
}

// 전달 보고의 같은 키 · 다른 본문 거절(409 idempotency_conflict)은 「끝난 줄」이 아니라 결과 모름이다 - 출력 시도 기록을 지우지 않는다.
// 키는 보고하는 대화의 몫을 품는다(같은 줄을 다른 대화가 보고하면 다른 키).
func TestDeliveryIdempotencyConflictKeepsTheRecord(t *testing.T) {
	r := newChatRig(t)
	r.deliveries = `[{"id":"0123456789ab","project":"testproj","item":"q9","title":"t","choice":"예","state":"pending","chosen_at":"2026-01-01T00:00:00Z","closes":true}]`
	r.delStatus, r.delCode = http.StatusConflict, "idempotency_conflict"
	r.prompt("고마워")
	r.settleLast()
	if r.count("POST", "/emitted") == 0 {
		t.Fatal("출력 시도를 보고하지 않았다")
	}
	if _, err := os.Stat(filepath.Join(r.ccDir(), "0123456789ab.emit")); err != nil {
		t.Fatal("같은 키 · 다른 본문 거절에 출력 시도 기록을 지웠다")
	}
	key := r.last("POST", "/emitted").key
	if tag := deliveryKeyTag("S1", chatCC); !strings.HasSuffix(key, "-"+tag) || deliveryKeyTag("S1", "cc-x") == tag {
		t.Fatalf("전달 보고 키 %q 에 대화 몫(%s)이 없다", key, tag)
	}
	r.delStatus, r.delCode = http.StatusConflict, "delivery_superseded"
	r.prompt("고마워")
	r.settleLast()
	if _, err := os.Stat(filepath.Join(r.ccDir(), "0123456789ab.emit")); err == nil {
		t.Fatal("덮인 줄(409 delivery_superseded)의 출력 시도 기록이 남았다")
	}
}

// 잠금을 잃은 정산자(낡은 잠금 걷기가 제자리로 못 되돌린 틈에 남이 새로 쥠)는 결과도 보낸 본문도 적지 않는다.
func TestSettlerThatLostTheLockWritesNothing(t *testing.T) {
	r := newChatRig(t)
	seq := agedAnswer(t, r)
	d, err := turnDir(r.state, agentTestServer, chatCC)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	l, ok := takeTurnLock(d, seq, time.Now())
	if !ok || !l.held() {
		t.Fatal("잠금을 못 쥐었다")
	}
	_ = d.remove(seq + ".lock")
	if err := d.writeExclusive(seq+".lock", []byte("남의 토큰 1 x\n")); err != nil {
		t.Fatal(err)
	}
	if l.held() {
		t.Fatal("남이 새로 쥔 잠금을 제 것으로 읽었다")
	}
	s := &settler{a: newApp(envOf(r.env()), quietLogger(), r.cwd, strings.NewReader("")), state: r.state, server: agentTestServer, endpoint: r.endpoint(), own: chatCC, now: time.Now,
		caps: chatCaps{Asks: true, ActBinding: true, Deliveries: true, ChatAnswers: true, ActAskHash: true}}
	if got := s.settleLocked(t.Context(), d, seq, l); got != "" {
		t.Fatalf("잠금을 잃은 정산 결과 %q", got)
	}
	if _, err := d.stat(seq + ".settled.json"); err == nil {
		t.Fatal("잠금을 잃은 정산자가 결과를 적었다")
	}
	if _, err := d.stat(seq + ".try"); err == nil {
		var try turnTry
		if readTurnJSON(d, seq+".try", &try) == nil && len(try.Bodies) > 0 {
			t.Fatal("잠금을 잃은 정산자가 보낸 본문을 적었다")
		}
	}
	if n := r.count("POST", "/act"); n != 0 {
		t.Fatalf("잠금을 잃은 정산자가 /act %d 번", n)
	}
}

// SessionStart 훑기의 기기 단위 문턱: 띄운 지 sweepAge 안이면 다른 창의 SessionStart 는 또 띄우지 않는다.
func TestSessionStartSweepHasAMachineThreshold(t *testing.T) {
	state := t.TempDir()
	now := time.Now()
	if !sweepMarkDue(state, agentTestServer, now) {
		t.Fatal("처음 훑기를 막았다")
	}
	if sweepMarkDue(state, agentTestServer, now.Add(sweepAge/2)) {
		t.Fatal("문턱 안의 두 번째 훑기를 띄웠다")
	}
	if !sweepMarkDue(state, agentTestServer, now.Add(sweepAge+time.Second)) {
		t.Fatal("문턱 뒤의 훑기를 막았다")
	}
}

// 보강 없는 기록의 「물음을 못 읽음」(결과 모름)도 시도 수에 든다 - 서버가 notices 를 끝내 못 주면 상한에서 unknown 으로 닫힌다(되풀이 무한 0).
func TestBareUnreadAsksCountsTries(t *testing.T) {
	r := newChatRig(t)
	youngAge(t)
	r.prompt("어떻게 할까") // 앞 보강(카드 q1 이 접수 전에 열려 있었다는 근거) - none 으로 닫힌다
	seq := r.bareRecord("q1 A안", 0)
	r.noticesQ = []string{"", "", "", "", "", "", "", ""}
	for i := 0; i < settleTriesMax+1; i++ {
		r.sweepHere()
	}
	if s := settledFor(r, seq); s.Result != settledUnknown || s.Why != "tries" {
		t.Fatalf("물음을 못 읽는 보강 없는 기록 = %+v, want unknown(tries)", s)
	}
	if n := r.count("POST", "/act"); n != 0 {
		t.Fatalf("/act %d 번", n)
	}
}

// 보강 없는 기록이 카드 id 를 지목해도 그 대화의 증명이 지금 서지 않으면(notices asks 의 for_cc 가 ok 아님 - 세션 행이 다른 대화로 바뀜)
// 그 카드에 쓰지 않고 「연결할 카드 미확인」(for_cc)으로 닫는다.
func TestBareRecordWithoutProofIsUnlinked(t *testing.T) {
	r := newChatRig(t)
	youngAge(t)
	r.prompt("어떻게 할까") // 앞 보강(q1 · 차례 10)
	seq := r.bareRecord("q1 A안", 0)
	r.forCC = "refused"
	r.sweepHere()
	if s := settledFor(r, seq); s.Result != settledUnlinked || s.Why != unlinkedProof {
		t.Fatalf("증명 없는 보강 없는 기록 = %+v, want unlinked(for_cc)", s)
	}
	if n := r.count("POST", "/act"); n != 0 {
		t.Fatalf("/act %d 번", n)
	}
}

// 수령 표지 찾기는 커서를 기록에 남긴다: 대화 기록이 한 번에 읽는 상한보다 자란 뒤에 표지가 오면 첫 보고는 못 찾고 커서를 옮기고, 다음 보고가
// 커서에서 이어 찾아 수령을 보고한다(처음 실은 자리의 같은 앞부분만 되풀이해 읽으면 영영 못 찾는다).
func TestDeliveryReportKeepsTheMarkerCursor(t *testing.T) {
	r := newChatRig(t)
	r.transcript = filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(r.transcript, []byte(`{"type":"user"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.deliveries = `[{"id":"0123456789ab","project":"testproj","item":"q9","title":"t","choice":"예","state":"pending","chosen_at":"2026-01-01T00:00:00Z","closes":true}]`
	r.prompt("고마워")
	f, err := os.OpenFile(r.transcript, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	filler := `{"type":"user","message":"` + strings.Repeat("x", 1<<20) + `"}` + "\n"
	fmt.Fprint(f, strings.Repeat(filler, markerScanMax/len(filler)+2))
	fmt.Fprintln(f, `{"attachment":{"type":"hook_additional_context","content":["[fd 보드 답 #d0123456789ab] q9"]}}`)
	f.Close()
	r.settleLast()
	if n := r.count("POST", "/received"); n != 0 {
		t.Fatalf("상한 밖 표지를 첫 보고가 찾았다(%d) - 시험 전제가 틀렸다", n)
	}
	r.settleLast()
	if n := r.count("POST", "/received"); n != 1 {
		t.Fatalf("커서에서 이은 보고의 수령 %d 번 - 하나여야 한다", n)
	}
}

// 남의 대화를 훑다 받은 전달 보고의 403 · 404 는 출력 시도 기록을 지우지도 그 대화의 전달을 끄지도 않는다(그 대화 몫으로 남긴다).
func TestForeignDeliveryRefusalLeavesTheRecord(t *testing.T) {
	for _, st := range []int{http.StatusForbidden, http.StatusNotFound} {
		t.Run(fmt.Sprint(st), func(t *testing.T) {
			r := newChatRig(t)
			r.deliveries = `[{"id":"0123456789ab","project":"testproj","item":"q9","title":"t","choice":"예","state":"pending","chosen_at":"2026-01-01T00:00:00Z","closes":true}]`
			r.prompt("고마워")
			root, _ := turnRoot(r.state, agentTestServer)
			defer root.close()
			old := fmt.Sprintf("%019d-%08x", time.Now().Add(-time.Hour).UnixNano(), 1)
			_ = writeTurnJSON(root, openIndexFile, openIndex{V: turnRecordV, Open: []openRef{{CC: chatCC, Seq: old, Emit: "0123456789ab"}}})
			r.delStatus, r.delCode = st, "x"
			r.runChild(otherChild())
			if r.count("POST", "/emitted") != 1 {
				t.Fatalf("출력 시도 보고 %d 번", r.count("POST", "/emitted"))
			}
			if _, err := os.Stat(filepath.Join(r.ccDir(), "0123456789ab.emit")); err != nil {
				t.Fatalf("남의 대화 훑기가 받은 %d 로 출력 시도 기록을 지웠다", st)
			}
			if _, err := os.Stat(filepath.Join(r.ccDir(), "deliveries.off")); err == nil {
				t.Fatalf("남의 대화 훑기가 받은 %d 로 그 대화의 전달을 껐다", st)
			}
		})
	}
}
