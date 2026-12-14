//go:build unix

package main

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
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
	// 다른 대화의 훑기가 대신 보낸 보고는 보낸 실행의 대화로 그 다른 대화를 싣는다 - 서버는 쓰기의 대화(chatCC)와 달라 떠난 뒤 쓰기로 안 센다.
	if e, rc := r.last("POST", "/emitted"), r.last("POST", "/received"); e.reporter != "cc-other" || rc.reporter != "cc-other" {
		t.Fatalf("훑기가 대신 보낸 보고의 보낸 대화 = %q · %q, want cc-other", e.reporter, rc.reporter)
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

// lostLock 은 기록 seq 의 잠금을 쥔 뒤 남에게 잃은 꼴(낡은 잠금 걷기가 제자리로 못 되돌린 틈에 남이 새로 쥠)을 만든다.
func lostLock(t *testing.T, d *privDir, seq string) *turnLock {
	t.Helper()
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
	return l
}

// rigSettler 는 rig 의 서버 · 지문으로 지은 이 대화(chatCC)의 정산자다(능력 표지 다 켬).
func rigSettler(r *chatRig) *settler {
	return &settler{a: newApp(envOf(r.env()), quietLogger(), r.cwd, strings.NewReader("")), state: r.state, server: agentTestServer, endpoint: r.endpoint(),
		own: chatCC, now: time.Now, caps: chatCaps{Asks: true, ActBinding: true, Deliveries: true, ChatAnswers: true, ActAskHash: true}}
}

// 잠금을 잃은 정산자(낡은 잠금 걷기가 제자리로 못 되돌린 틈에 남이 새로 쥠)는 결과도 시도 셈도 보낸 본문도 적지 않는다. 원장에 안 가는 결과
// (none - 시도 셈 없이 정해진다)도 적지 않는다(settleLocked 의 마지막 대조).
func TestSettlerThatLostTheLockWritesNothing(t *testing.T) {
	r := newChatRig(t)
	seq := agedAnswer(t, r)
	d, err := turnDir(r.state, agentTestServer, chatCC)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	l := lostLock(t, d, seq)
	s := rigSettler(r)
	if _, _, ok := s.nextTry(d, seq, l); ok {
		t.Fatal("잠금을 잃은 시도 셈이 보내도 된다고 했다")
	}
	if got := s.settleLocked(t.Context(), d, seq, l); got != "" {
		t.Fatalf("잠금을 잃은 정산 결과 %q", got)
	}
	for _, suf := range []string{".settled.json", ".try"} {
		if _, err := d.stat(seq + suf); err == nil {
			t.Fatalf("잠금을 잃은 정산자가 %s 를 적었다", suf)
		}
	}
	if n := r.count("POST", "/act"); n != 0 {
		t.Fatalf("잠금을 잃은 정산자가 /act %d 번", n)
	}
	r.prompt("고마워")
	none := onlySeq(t, r)
	_ = d.remove(none + ".settled.json") // UPS 가 로컬로 닫은 none 을 미정산으로 되돌린다(정산자가 정할 몫)
	if out := s.decide(t.Context(), d, readIntake(t, d, none), readEnrich(t, d, none), nil); out.Result != settledNone {
		t.Fatalf("시험 전제: 「고마워」 = %+v, want none", out)
	}
	if got := s.settleLocked(t.Context(), d, none, lostLock(t, d, none)); got != "" {
		t.Fatalf("잠금을 잃은 정산자의 none 결과 %q", got)
	}
	if _, err := d.stat(none + ".settled.json"); err == nil {
		t.Fatal("잠금을 잃은 정산자가 none 결과를 적었다")
	}
}

// readIntake · readEnrich 는 기록 seq 의 접수 · 보강이다.
func readIntake(t *testing.T, d *privDir, seq string) (rec turnIntake) {
	t.Helper()
	if err := readTurnJSON(d, seq+".in.json", &rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

func readEnrich(t *testing.T, d *privDir, seq string) (en turnEnrich) {
	t.Helper()
	if err := readTurnJSON(d, seq+".asks.json", &en); err != nil {
		t.Fatal(err)
	}
	return en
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

// SessionStart 의 훑기 자식은 기기 단위 문턱(sweepMarkDue)을 지난다: 밀린 기록이 있어도 문턱 안의 두 번째 SessionStart 는 또 띄우지 않는다.
func TestSessionStartSweepIsWiredToTheThreshold(t *testing.T) {
	r := newChatRig(t)
	agedAnswer(t, r)
	var sweeps int
	prev := settleSpawn
	settleSpawn = func(args []string, dir string) error {
		if slices.Contains(args, "--sweep") {
			sweeps++
		}
		return nil
	}
	defer func() { settleSpawn = prev }()
	a := newApp(envOf(r.env()), quietLogger(), r.cwd, strings.NewReader(""))
	a.harness = model.HarnessClaude
	a.startSweep(r.cwd)
	a.startSweep(r.cwd)
	if sweeps != 1 {
		t.Fatalf("SessionStart 두 번에 훑기 자식 %d 번 - 문턱 안에서는 하나여야 한다", sweeps)
	}
}

// 물음 지문 대조 표지(act_ask_hash)가 없는 서버(그 칸을 모르는 판)에는 채팅 답을 안 쓴다(/act 0 - 옛 물음에 한 답을 못 가른다). 캐시된
// 능력 표지는 capsTTL 안에서만 쓴다(넘으면 /healthz 를 다시 잰다 - 서버를 내린 뒤 옛 표지로 쓰지 않게).
func TestChatAnswersNeedTheAskHashMark(t *testing.T) {
	r := newChatRig(t)
	r.hz = `{"ok":true,"asks":true,"act_binding":true,"deliveries":true,"chat_answers":true}`
	r.prompt("q1 A안")
	for range r.spawned {
		r.settleLast()
	}
	if n := r.count("POST", "/act"); n != 0 {
		t.Fatalf("물음 지문 표지 없는 서버에 /act %d 번", n)
	}
	root, err := turnRoot(r.state, agentTestServer)
	if err != nil {
		t.Fatal(err)
	}
	defer root.close()
	now := time.Now()
	all := chatCaps{Asks: true, ActBinding: true, Deliveries: true, ChatAnswers: true, ActAskHash: true}
	for _, c := range []struct {
		at   time.Time
		want bool
	}{{now.Add(-capsTTL + time.Minute), true}, {now.Add(-capsTTL - time.Minute), false}} {
		all.At = c.at.UTC()
		_ = writeTurnJSON(root, "caps.json", all)
		if _, ok := readCaps(root, now); ok != c.want {
			t.Fatalf("%v 전에 잰 능력 표지의 캐시 = %v, want %v", now.Sub(c.at).Round(time.Minute), ok, c.want)
		}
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

// plantEmit 은 대화 chatCC 폴더에 보드 답 id 의 출력 시도 기록 하나를 둔다: 처음 실은 접수는 first 때, reported 면 그 출력 시도는 이미
// 보고했다. 대화 기록(r.transcript)이 있으면 커서를 그 끝에 둔다(표지가 안 오는 「막힌」 기록 - 다시 찾아도 바뀔 것이 없다). 색인 줄을 낸다.
func plantEmit(t *testing.T, r *chatRig, id string, first time.Time, reported bool) openRef {
	t.Helper()
	d, err := turnDir(r.state, agentTestServer, chatCC)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	seq := fmt.Sprintf("%019d-%08x", first.UnixNano(), 1)
	e := emitRecord{V: turnRecordV, ID: id, Project: "testproj", Item: "q9", Session: rigSession(chatCC), SessionCC: chatCC, Endpoint: r.endpoint(),
		Transcript: r.transcript, Seqs: []string{seq}}
	if fi, err := os.Stat(r.transcript); err == nil {
		e.From, e.Cursor = fi.Size(), fi.Size()
	}
	if reported {
		e.Reported = []string{seq}
	}
	if err := writeTurnJSON(d, id+".emit", e); err != nil {
		t.Fatal(err)
	}
	return openRef{CC: chatCC, Seq: seq, Emit: id}
}

// deliveryReports 는 받은 전달 보고(출력 시도 · 수령) 수다.
func (r *chatRig) deliveryReports() int {
	return r.count("POST", "/emitted") + r.count("POST", "/received")
}

// indexFirst 는 정산 색인을 refs 다음 접수 seq 한 줄로 다시 쓴다(막힌 줄이 접수보다 앞에 선다).
func indexFirst(t *testing.T, r *chatRig, refs []openRef, seq string) {
	t.Helper()
	root, err := turnRoot(r.state, agentTestServer)
	if err != nil {
		t.Fatal(err)
	}
	defer root.close()
	if err := writeTurnJSON(root, openIndexFile, openIndex{V: turnRecordV, Open: append(refs, openRef{CC: chatCC, Seq: seq})}); err != nil {
		t.Fatal(err)
	}
}

// 훑기의 상한은 실제 네트워크 보고만 센다: 보낼 것 없는 출력 시도 기록 - 다 보고하고 수령 표지만 기다리는 줄, 실은 실행과 서버 · 토큰
// 지문이 다른 줄 - 이 상한보다 많이 색인 앞에 서도 그 뒤 밀린 접수가 정산되고, 그 뒤 보낼 것 있는 출력 시도 줄도 같은 훑기에서 보고된다.
// 바뀐 것이 없는 출력 시도 기록은 다시 쓰지 않는다(수정 시각이 그대로 - 다시 쓰면 묵은 기록 · 잠잠한 대화 폴더의 가지치기를 피한다).
func TestStuckEmitsDoNotStarveTheSweep(t *testing.T) {
	for _, form := range []string{"marker", "endpoint"} {
		t.Run(form, func(t *testing.T) {
			r := newChatRig(t)
			r.transcript = filepath.Join(t.TempDir(), "t.jsonl")
			if err := os.WriteFile(r.transcript, []byte(`{"type":"user"}`+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			seq := agedAnswer(t, r)
			var refs []openRef
			old := time.Now().Add(-time.Hour)
			for i := 0; i < sweepMax+2; i++ {
				id := fmt.Sprintf("%012x", i+1)
				refs = append(refs, plantEmit(t, r, id, time.Now().Add(-time.Hour), form == "marker"))
				if form == "endpoint" {
					d, err := turnDir(r.state, agentTestServer, chatCC)
					if err != nil {
						t.Fatal(err)
					}
					var e emitRecord
					_ = readTurnJSON(d, id+".emit", &e)
					e.Endpoint = "0000000000000000" // 다른 서버 · 토큰으로 실은 줄
					_ = writeTurnJSON(d, id+".emit", e)
					d.close()
				}
				_ = os.Chtimes(filepath.Join(r.ccDir(), id+".emit"), old, old)
			}
			live := plantEmit(t, r, "0123456789ab", time.Now().Add(-time.Hour), false)
			indexFirst(t, r, append(refs, live), seq)
			r.sweepHere()
			if n := r.count("POST", "/act"); n != 1 || readSettled(t, r.ccDir(), seq).Result != settledWritten {
				t.Fatalf("막힌 출력 시도 %d 개 뒤 접수의 /act %d 번 · 정산 %+v - 보낼 것 없는 줄이 훑기 상한을 먹었다", len(refs), n,
					readSettled(t, r.ccDir(), seq))
			}
			if n := r.count("POST", "/emitted"); n != 1 || !strings.Contains(r.last("POST", "/emitted").path, live.Emit) {
				t.Fatalf("막힌 출력 시도 %d 개 뒤 보낼 줄의 전달 보고 %d 번 - 보낼 것 없는 줄이 전달 보고 상한을 먹었다", len(refs), n)
			}
			for _, o := range refs {
				if fi, err := os.Stat(filepath.Join(r.ccDir(), o.Emit+".emit")); err != nil || !fi.ModTime().Equal(old) {
					t.Fatalf("바뀐 것 없는 출력 시도 %s 를 다시 썼다(%v)", o.Emit, err)
				}
			}
		})
	}
}

// 훑기는 접수 정산과 전달 보고의 예산을 따로 센다: 거절(403 · 404) · 결과 모름(5xx · 라우트 없는 404)이 되풀이되는 출력 시도 줄이 상한보다
// 많이 색인 앞에 서도 그 뒤 밀린 접수가 같은 훑기에서 정산된다. 전달 보고는 한 훑기에 sweepMax 줄까지다.
func TestFailingEmitsDoNotStarveTheSweep(t *testing.T) {
	for _, c := range []struct {
		st   int
		code string
	}{{http.StatusForbidden, "delivery_forbidden"}, {http.StatusNotFound, "not_found"}, {http.StatusInternalServerError, "internal"}} {
		t.Run(fmt.Sprint(c.st), func(t *testing.T) {
			r := newChatRig(t)
			seq := agedAnswer(t, r)
			var refs []openRef
			for i := 0; i < sweepMax+2; i++ {
				refs = append(refs, plantEmit(t, r, fmt.Sprintf("%012x", i+1), time.Now().Add(-time.Hour), false))
			}
			indexFirst(t, r, refs, seq)
			r.delStatus, r.delCode = c.st, c.code
			r.sweepHere()
			if n := r.count("POST", "/act"); n != 1 || readSettled(t, r.ccDir(), seq).Result != settledWritten {
				t.Fatalf("%d 를 받는 출력 시도 %d 개 뒤 접수의 /act %d 번 - 전달 보고가 접수 정산의 예산을 먹었다", c.st, len(refs), n)
			}
			if n := r.count("POST", "/emitted"); n != sweepMax {
				t.Fatalf("한 훑기의 전달 보고 %d 번, want %d(전달 보고 예산)", n, sweepMax)
			}
		})
	}
}

// 전달 보고의 404(그 대화에 없는 줄)는 세 번째에 기록을 지운다(emitRefuseMax - 훑기마다 한 번이라 몇 분 안이다). 그 앞에는 기록을 둔다.
func TestEmitRefuseMaxIsThree(t *testing.T) {
	r := newChatRig(t)
	refs := []openRef{plantEmit(t, r, "0123456789ab", time.Now().Add(-time.Hour), false)}
	indexFirst(t, r, refs, refs[0].Seq)
	r.delStatus, r.delCode = http.StatusNotFound, "not_found"
	for i := 1; i <= 3; i++ {
		r.sweepHere()
		_, err := os.Stat(filepath.Join(r.ccDir(), "0123456789ab.emit"))
		if gone := err != nil; gone != (i == 3) || r.count("POST", "/emitted") != i {
			t.Fatalf("404 %d 번째 뒤 기록 지움 = %v(보고 %d 번) - 세 번째에만 지운다", i, gone, r.count("POST", "/emitted"))
		}
	}
}

// 출력 시도 보고의 403 · 404 는 서버 · 토큰 지문이 같으면 남의 대화 훑기와 그 대화의 자식이 같은 판정이다(보내는 바이트가 같다): 403 은 그
// 기록만 지우고, 404 는 한 번으로는 지우지 않는다(시도 상한 전). 어느 쪽도 그 대화의 전달을 끄지 않는다. 첫 실은 접수가 settleRetryAge 를
// 넘었으면 404 한 번에 지운다.
func TestDeliveryRefusalIsTheSameForAnyConversation(t *testing.T) {
	for _, st := range []int{http.StatusForbidden, http.StatusNotFound} {
		for _, foreign := range []bool{false, true} {
			t.Run(fmt.Sprint(st, foreign), func(t *testing.T) {
				r := newChatRig(t)
				r.deliveries = `[{"id":"0123456789ab","project":"testproj","item":"q9","title":"t","choice":"예","state":"pending","chosen_at":"2026-01-01T00:00:00Z","closes":true}]`
				r.delStatus, r.delCode = st, "x"
				r.prompt("고마워")
				if foreign {
					root, _ := turnRoot(r.state, agentTestServer)
					old := fmt.Sprintf("%019d-%08x", time.Now().Add(-time.Hour).UnixNano(), 1)
					_ = writeTurnJSON(root, openIndexFile, openIndex{V: turnRecordV, Open: []openRef{{CC: chatCC, Seq: old, Emit: "0123456789ab"}}})
					root.close()
					r.runChild(otherChild())
				} else {
					r.settleLast()
				}
				if r.count("POST", "/emitted") != 1 {
					t.Fatalf("출력 시도 보고 %d 번", r.count("POST", "/emitted"))
				}
				if _, err := os.Stat(filepath.Join(r.ccDir(), "0123456789ab.emit")); (err == nil) != (st == http.StatusNotFound) {
					t.Fatalf("거절 한 번(%d) 뒤 기록 남음 = %v - 403 은 지우고 404 는 둔다", st, err == nil)
				}
				if _, err := os.Stat(filepath.Join(r.ccDir(), "deliveries.off")); err == nil {
					t.Fatalf("%d 가 그 대화의 전달을 껐다", st)
				}
			})
		}
	}
	r := newChatRig(t)
	refs := []openRef{plantEmit(t, r, "0123456789ab", time.Now().Add(-settleRetryAge-time.Hour), false)}
	indexFirst(t, r, refs, refs[0].Seq)
	r.delStatus, r.delCode = http.StatusNotFound, "x"
	r.sweepHere()
	if _, err := os.Stat(filepath.Join(r.ccDir(), "0123456789ab.emit")); err == nil || r.count("POST", "/emitted") != 1 {
		t.Fatalf("나이 상한을 넘은 출력 시도의 404 뒤 기록이 남았다(보고 %d 번)", r.count("POST", "/emitted"))
	}
}

// 반례(/clear 뒤 resume): 대화 X 가 다른 세션 행에서 산다 - 지난 세션으로 적힌 X 의 출력 시도 기록은 보고가 403(증명 안 섬)을 받는다. 그
// 403 은 그 기록만 지운다: X 의 다음 UPS 는 보드 답을 그대로 싣고 기록을 지금 세션으로 다시 적고, 그 보고는 받아들여진다.
func TestForbiddenEmitKeepsTheConversationDelivering(t *testing.T) {
	r := newChatRig(t)
	r.deliveries = `[{"id":"0123456789ab","project":"testproj","item":"q9","title":"t","choice":"예","state":"pending","chosen_at":"2026-01-01T00:00:00Z","closes":true}]`
	refs := []openRef{plantEmit(t, r, "0123456789ab", time.Now().Add(-time.Hour), false)}
	d, err := turnDir(r.state, agentTestServer, chatCC)
	if err != nil {
		t.Fatal(err)
	}
	var e emitRecord
	if err := readTurnJSON(d, "0123456789ab.emit", &e); err != nil {
		t.Fatal(err)
	}
	e.Session = "S-before-clear" // 지난 세션 행 - 대화는 지금 rigSession(chatCC) 에서 산다
	if err := writeTurnJSON(d, "0123456789ab.emit", e); err != nil {
		t.Fatal(err)
	}
	d.close()
	indexFirst(t, r, refs, refs[0].Seq)
	r.sweepHere()
	if n := r.count("POST", "/emitted"); n != 1 {
		t.Fatalf("지난 세션 기록의 보고 %d 번", n)
	}
	out := r.prompt("다음")
	if !strings.Contains(out, deliveryMarker("0123456789ab")) {
		t.Fatalf("지난 세션 기록의 403 뒤 그 대화의 UPS 가 보드 답을 안 실었다: %q", out)
	}
	d, err = turnDir(r.state, agentTestServer, chatCC)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	if err := readTurnJSON(d, "0123456789ab.emit", &e); err != nil || e.Session != rigSession(chatCC) {
		t.Fatalf("출력 시도 기록이 지금 세션으로 다시 적히지 않았다: %+v (%v)", e, err)
	}
	r.settleLast()
	if n := r.count("POST", "/emitted"); n != 2 {
		t.Fatalf("지금 세션으로 다시 적은 기록의 보고 %d 번(누적), want 2", n)
	}
	if !strings.Contains(string(r.last("POST", "/emitted").body), `"session_id":"`+rigSession(chatCC)+`"`) {
		t.Fatalf("다시 적은 기록의 보고 본문 %s", r.last("POST", "/emitted").body)
	}
}

// 403 의 지우기는 폴더 잠금 아래 다시 읽은 기록의 대화가 거절받은 대화와 같을 때만이다 - 그사이 UPS 가 지금 세션으로 고쳐 쓴 기록은 남긴다.
func TestForbiddenEmitSparesARewrittenRecord(t *testing.T) {
	r := newChatRig(t)
	plantEmit(t, r, "0123456789ab", time.Now().Add(-time.Hour), false)
	d, err := turnDir(r.state, agentTestServer, chatCC)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	var e emitRecord
	if err := readTurnJSON(d, "0123456789ab.emit", &e); err != nil {
		t.Fatal(err)
	}
	stale := e
	stale.Session = "S-before-clear"
	rigSettler(r).dropRefusedEmit(d, "0123456789ab", stale)
	if _, err := os.Stat(filepath.Join(r.ccDir(), "0123456789ab.emit")); err != nil {
		t.Fatal("거절받은 대화와 다른(고쳐 쓴) 기록을 지웠다")
	}
	rigSettler(r).dropRefusedEmit(d, "0123456789ab", e)
	if _, err := os.Stat(filepath.Join(r.ccDir(), "0123456789ab.emit")); err == nil {
		t.Fatal("거절받은 대화 그대로인 기록을 안 지웠다")
	}
}

// 라우트가 없다는 404(no_route · 코드 없는 평문 404)는 그 줄이 없다는 거절이 아니다: 기록 · 거절 수를 그대로 두고, 능력 표지 캐시를 지우며,
// 이번 실행의 남은 줄은 보내지 않는다.
func TestNoRouteEmitIsNotARefusal(t *testing.T) {
	for _, c := range []struct{ code, run string }{{"no_route", "sweep"}, {"", "sweep"}, {"no_route", "own"}} {
		t.Run(c.code+"-"+c.run, func(t *testing.T) {
			r := newChatRig(t)
			refs := []openRef{plantEmit(t, r, "0123456789ab", time.Now().Add(-time.Hour), false),
				plantEmit(t, r, "0123456789ac", time.Now().Add(-time.Hour), false)}
			indexFirst(t, r, refs, refs[0].Seq)
			r.delStatus, r.delCode = http.StatusNotFound, c.code
			if c.run == "own" { // 그 대화의 자식(reportDeliveries - 폴더의 모든 출력 시도)
				r.runChild([]string{"hook", "settle", "--background", "--server", agentTestServer, "--cc", chatCC,
					"--seq", fmt.Sprintf("%019d-%08x", time.Now().UnixNano(), 9), "--harness", "claude"})
			} else {
				r.sweepHere()
			}
			if n := r.count("POST", "/emitted"); n != 1 {
				t.Fatalf("라우트 없는 404 뒤 같은 실행의 전달 보고 %d 번, want 1", n)
			}
			d, err := turnDir(r.state, agentTestServer, chatCC)
			if err != nil {
				t.Fatal(err)
			}
			defer d.close()
			for _, ref := range refs {
				var e emitRecord
				if err := readTurnJSON(d, ref.Emit+".emit", &e); err != nil || e.Refused != 0 {
					t.Fatalf("라우트 없는 404 가 기록 %s 를 거절로 셌다: %+v (%v)", ref.Emit, e, err)
				}
			}
			if _, err := os.Stat(filepath.Join(r.state, turnsDirName, agentTestServer, "caps.json")); err == nil {
				t.Fatal("라우트 없는 404 뒤 능력 표지 캐시가 남았다")
			}
		})
	}
}

// 출력 시도 기록의 수명은 처음 실은 접수의 시각이다(turnKeepAge): 훑기는 넘은 기록을 보고 없이 지우고 색인 줄을 뺀다. 가지치기도 수정 시각이
// 아니라 그 시각으로 잰다 - 방금 다시 쓴 묵은 기록은 지우고, 수정 시각만 오래된 새 기록은 남긴다.
func TestEmitLifetimeIsTheFirstSeq(t *testing.T) {
	r := newChatRig(t)
	refs := []openRef{plantEmit(t, r, "0123456789ab", time.Now().Add(-turnKeepAge-time.Hour), false)}
	indexFirst(t, r, refs, refs[0].Seq)
	r.sweepHere()
	if _, err := os.Stat(filepath.Join(r.ccDir(), "0123456789ab.emit")); err == nil || r.deliveryReports() != 0 {
		t.Fatalf("수명을 넘은 출력 시도를 훑기가 안 지웠다(보고 %d 번)", r.deliveryReports())
	}
	root, _ := turnRoot(r.state, agentTestServer)
	defer root.close()
	for _, o := range readOpenIndex(root) {
		if o.Emit != "" {
			t.Fatalf("지운 출력 시도의 색인 줄이 남았다: %v", o)
		}
	}
	// 서버 표지가 전달을 끈 동안의 수명 넘은 줄도 훑기가 지운다 - 보고를 안 하는 동안에도 나이는 간다.
	refs = []openRef{plantEmit(t, r, "00000000000c", time.Now().Add(-turnKeepAge-time.Hour), false)}
	indexFirst(t, r, refs, refs[0].Seq)
	hz := r.hz
	r.hz = `{"ok":true,"asks":true,"act_binding":true,"chat_answers":true,"act_ask_hash":true}`
	r.sweepHere()
	r.hz = hz
	if _, err := os.Stat(filepath.Join(r.ccDir(), "00000000000c.emit")); err == nil || r.deliveryReports() != 0 {
		t.Fatalf("표지가 전달을 끈 서버에서 수명 넘은 출력 시도를 훑기가 안 지웠다(보고 %d 번)", r.deliveryReports())
	}
	// 그 대화 자식의 보고(reportDeliveries)도 수명 넘은 기록은 보내지 않고 지운다.
	plantEmit(t, r, "00000000000d", time.Now().Add(-turnKeepAge-time.Hour), false)
	r.runChild([]string{"hook", "settle", "--background", "--server", agentTestServer, "--cc", chatCC,
		"--seq", fmt.Sprintf("%019d-%08x", time.Now().UnixNano(), 9), "--harness", "claude"})
	if _, err := os.Stat(filepath.Join(r.ccDir(), "00000000000d.emit")); err == nil || r.deliveryReports() != 0 {
		t.Fatalf("그 대화 자식이 수명 넘은 출력 시도를 남겼다(보고 %d 번)", r.deliveryReports())
	}
	plantEmit(t, r, "00000000000a", time.Now().Add(-turnKeepAge-time.Hour), false) // 묵었지만 방금 쓴 기록
	plantEmit(t, r, "00000000000b", time.Now(), false)                             // 새 기록 - 수정 시각만 오래됨
	stale := time.Now().Add(-turnKeepAge - time.Hour)
	_ = os.Chtimes(filepath.Join(r.ccDir(), "00000000000b.emit"), stale, stale)
	d, err := turnDir(r.state, agentTestServer, chatCC)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	pruneConv(d, time.Now())
	if _, err := os.Stat(filepath.Join(r.ccDir(), "00000000000a.emit")); err == nil {
		t.Fatal("가지치기가 수명을 넘은 출력 시도를 수정 시각 때문에 남겼다")
	}
	if _, err := os.Stat(filepath.Join(r.ccDir(), "00000000000b.emit")); err != nil {
		t.Fatal("가지치기가 새 출력 시도를 수정 시각 때문에 지웠다")
	}
}

// 출력 시도 보고는 실은 실행과 서버 · 토큰 지문이 같을 때만 보낸다(다른 토큰의 훑기는 그 기록을 안 건드린다).
func TestEmitReportNeedsTheSameEndpoint(t *testing.T) {
	r := newChatRig(t)
	refs := []openRef{plantEmit(t, r, "0123456789ab", time.Now().Add(-time.Hour), false)}
	indexFirst(t, r, refs, refs[0].Seq)
	env := r.env()
	env["FD_TOKEN"] = "fdd_" + strings.Repeat("z", 40)
	var out, errb bytes.Buffer
	run([]string{"hook", "settle", "--background", "--server", agentTestServer, "--sweep"}, envOf(env), strings.NewReader(""), &out, &errb)
	if n := r.count("POST", "/emitted"); n != 0 {
		t.Fatalf("다른 토큰의 훑기가 출력 시도를 %d 번 보고했다", n)
	}
	r.sweepHere()
	if n := r.count("POST", "/emitted"); n != 1 {
		t.Fatalf("같은 지문의 훑기 보고 %d 번", n)
	}
}
