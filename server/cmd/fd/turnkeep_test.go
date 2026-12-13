//go:build unix

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
)

// 채팅 답 로컬 기록의 수명 · 접수 조건 · 정산 재시도(turnkeep.go · chat_turn.go · settle.go)를 잰다.

func readSettled(t *testing.T, dir, seq string) turnSettled {
	t.Helper()
	var st turnSettled
	b, err := os.ReadFile(filepath.Join(dir, seq+".settled.json"))
	if err != nil || json.Unmarshal(b, &st) != nil {
		return turnSettled{}
	}
	return st
}

func onlySeq(t *testing.T, r *chatRig) string {
	t.Helper()
	ins := r.files(".in.json")
	if len(ins) == 0 {
		t.Fatal("접수 기록이 없다")
	}
	return strings.TrimSuffix(ins[len(ins)-1], ".in.json")
}

func writeCaps(t *testing.T, state string, c chatCaps) {
	t.Helper()
	root, err := turnRoot(state, agentTestServer)
	if err != nil {
		t.Fatal(err)
	}
	defer root.close()
	c.At = time.Now().UTC()
	if err := writeTurnJSON(root, "caps.json", c); err != nil {
		t.Fatal(err)
	}
}

// 접수는 fd 프로젝트가 묶인 실행에서만이다: FD_PROJECT 도 없고 git 저장소도 아닌 자리의 프롬프트는 아무것도 안 남긴다.
func TestIntakeNeedsABoundProject(t *testing.T) {
	r := newChatRig(t)
	env := r.env()
	delete(env, "FD_PROJECT")
	payload, _ := json.Marshal(map[string]string{"session_id": chatCC, "cwd": r.cwd, "prompt": "my password: hunter2hunter2"})
	var out, errb bytes.Buffer
	run([]string{"hook", "user-prompt", "--harness", "claude"}, envOf(env), bytes.NewReader(payload), &out, &errb)
	if got := r.files(".in.json"); len(got) != 0 {
		t.Fatalf("프로젝트가 안 묶인 실행이 접수했다: %v", got)
	}
}

// 디스크의 원문도 가린다: 2,000룬 이하 짧은 프롬프트의 비밀도 원값으로 안 남는다(해시 · 룬 수는 원문의 것). 따옴표 JSON 키 · 값(붙여 넣은
// 설정 조각)도 가린다.
func TestIntakeRedactsShortSecrets(t *testing.T) {
	jr := newChatRig(t)
	jr.srv.Close()
	jr.prompt(`{"password":"sample-pass","api_key": "two words"} 이거 봐`)
	jb, err := os.ReadFile(filepath.Join(jr.ccDir(), onlySeq(t, jr)+".in.json"))
	if err != nil || bytes.Contains(jb, []byte("sample-pass")) || bytes.Contains(jb, []byte("two words")) {
		t.Fatalf("접수 원문에 JSON 비밀이 남았다: %s (%v)", jb, err)
	}
	r := newChatRig(t)
	r.srv.Close()
	r.prompt("my password: hunter2hunter2 q1 A안")
	b, err := os.ReadFile(filepath.Join(r.ccDir(), onlySeq(t, r)+".in.json"))
	if err != nil || bytes.Contains(b, []byte("hunter2")) {
		t.Fatalf("접수 원문에 비밀이 남았다: %s (%v)", b, err)
	}
	var rec turnIntake
	if json.Unmarshal(b, &rec) != nil || !strings.Contains(rec.Text, "q1 A안") || rec.Runes != len([]rune("my password: hunter2hunter2 q1 A안")) {
		t.Fatalf("접수 기록 = %+v", rec)
	}
}

// 캐시된 능력 표지가 두 기능 다 꺼짐이면 접수 안 함, 채팅 답만 꺼짐(보드 답은 켜짐)이면 원문 없는 접수 + off 표지.
func TestIntakeFollowsKnownOffCaps(t *testing.T) {
	r := newChatRig(t)
	writeCaps(t, r.state, chatCaps{})
	r.prompt("q1 A안")
	if got := r.files(".in.json"); len(got) != 0 {
		t.Fatalf("두 기능이 꺼졌는데 접수했다: %v", got)
	}

	r2 := newChatRig(t)
	writeCaps(t, r2.state, chatCaps{Asks: true, Deliveries: true})
	r2.prompt("q1 A안")
	seq := onlySeq(t, r2)
	var rec turnIntake
	b, _ := os.ReadFile(filepath.Join(r2.ccDir(), seq+".in.json"))
	if json.Unmarshal(b, &rec) != nil || rec.Text != "" || !rec.NoText {
		t.Fatalf("채팅 답이 꺼졌는데 원문을 남겼다: %s", b)
	}
	if st := readSettled(t, r2.ccDir(), seq); st.Result != settledOff {
		t.Fatalf("꺼짐 기록의 정산 = %+v, off 여야 한다", st)
	}
}

// 캐시가 없어 /healthz 로 채팅 답이 꺼진 것을 안 대화도 원문을 지우고 off 로 닫는다(자식 없음).
func TestPromptStripsTextWhenServerSaysOff(t *testing.T) {
	r := newChatRig(t)
	r.hz = `{"ok":true,"asks":true,"deliveries":true}`
	r.prompt("q1 A안")
	seq := onlySeq(t, r)
	b, _ := os.ReadFile(filepath.Join(r.ccDir(), seq+".in.json"))
	if bytes.Contains(b, []byte("A안")) {
		t.Fatalf("꺼진 대화의 원문이 남았다: %s", b)
	}
	if st := readSettled(t, r.ccDir(), seq); st.Result != settledOff {
		t.Fatalf("정산 = %+v, off 여야 한다", st)
	}
	if len(r.spawned) != 0 {
		t.Fatalf("할 일 없는데 자식을 띄웠다: %v", r.spawned)
	}
}

// 쓸 것 없는 프롬프트는 UPS 가 바로 none 으로 닫고 자식을 안 띄운다. 쓸 것이 있으면 색인에 올리고 띄운다.
func TestPromptSpawnsOnlyWithWork(t *testing.T) {
	r := newChatRig(t)
	r.prompt("고마워")
	if st := readSettled(t, r.ccDir(), onlySeq(t, r)); st.Result != settledNone || len(r.spawned) != 0 {
		t.Fatalf("쓸 것 없는 프롬프트: 정산 %+v, 자식 %v", st, r.spawned)
	}
	r.prompt("q1 A안")
	root, _ := turnRoot(r.state, agentTestServer)
	defer root.close()
	if ix := readOpenIndex(root); len(ix) != 1 || ix[0].Seq != onlySeq(t, r) || len(r.spawned) != 1 {
		t.Fatalf("쓸 것 있는 프롬프트: 색인 %v, 자식 %v", ix, r.spawned)
	}
	r.settleLast()
	if ix := readOpenIndex(root); len(ix) != 0 {
		t.Fatalf("정산 뒤 색인에 남았다: %v", ix)
	}
}

// 같은 키 재시도는 처음 보낸 바이트 그대로다: 첫 /act 가 결과 모름(503)이고 그 사이 카드 개정이 바뀌어도 둘째 본문 · 키가 같다.
// idempotency_conflict 도 결과 모름이다(정산하지 않고 다시 보낸다).
func TestSettleRetrySendsTheSameBytes(t *testing.T) {
	r := newChatRig(t)
	r.prompt("q1 A안")
	r.actStatus = http.StatusServiceUnavailable
	r.settleLast()
	first := r.last("POST", "/act")
	r.viewRev = 9
	r.actStatus = http.StatusConflict
	r.actCode = "idempotency_conflict"
	r.settleLast()
	if got := r.files(".settled.json"); len(got) != 0 {
		t.Fatalf("idempotency_conflict 를 정산했다: %v", got)
	}
	r.actStatus, r.actCode = http.StatusOK, ""
	r.settleLast()
	third := r.last("POST", "/act")
	if r.count("POST", "/act") != 3 || !bytes.Equal(first.body, third.body) || first.key != third.key {
		t.Fatalf("재시도 본문이 바뀌었다:\n%s (%s)\n%s (%s)", first.body, first.key, third.body, third.key)
	}
	if n := r.count("GET", "/items/q1"); n != 1 {
		t.Fatalf("카드 읽기 %d 번 - 처음 한 번만이어야 한다", n)
	}
	if st := readSettled(t, r.ccDir(), onlySeq(t, r)); st.Result != settledWritten {
		t.Fatalf("정산 = %+v", st)
	}
}

// 결과 모름은 시도 settleTriesMax 번까지만 다시 보낸다 - 그 뒤는 unknown(tries)으로 닫는다.
func TestSettleGivesUpAfterTries(t *testing.T) {
	r := newChatRig(t)
	r.prompt("q1 A안")
	r.actStatus = http.StatusServiceUnavailable
	for range settleTriesMax + 2 {
		r.settleLast()
	}
	if n := r.count("POST", "/act"); n != settleTriesMax {
		t.Fatalf("/act %d 번 - %d 번이어야 한다", n, settleTriesMax)
	}
	if st := readSettled(t, r.ccDir(), onlySeq(t, r)); st.Result != settledUnknown || st.Why != "tries" {
		t.Fatalf("정산 = %+v, unknown(tries) 여야 한다", st)
	}
}

// 후보는 앞 확정을 덮지 않는다: 확정 A 의 자식이 밀린 뒤 같은 카드의 후보가 와도 A 는 /act 로 간다.
func TestCandidateDoesNotSupersedeAnExact(t *testing.T) {
	r := newChatRig(t)
	r.prompt("q1 A안")
	first := r.spawned[0]
	r.prompt("A안으로 해")
	var out, errb bytes.Buffer
	run(first, envOf(r.env()), strings.NewReader(""), &out, &errb)
	var body map[string]any
	_ = json.Unmarshal(r.last("POST", "/act").body, &body)
	if r.count("POST", "/act") < 1 || body["action"] != "choose" {
		t.Fatalf("앞 확정이 후보에 덮였다: /act %d 번, %v", r.count("POST", "/act"), body)
	}
}

// 카드 읽기(GET)의 403 은 채팅 답을 끄지 않는다(그 기록만 refused).
func TestViewForbiddenDoesNotTurnChatOff(t *testing.T) {
	r := newChatRig(t)
	r.viewStatus = http.StatusForbidden
	r.prompt("q1 A안")
	r.settleLast()
	if _, err := os.Stat(filepath.Join(r.ccDir(), "chat.off")); err == nil {
		t.Fatal("카드 읽기의 403 이 채팅 답을 껐다")
	}
	if st := readSettled(t, r.ccDir(), onlySeq(t, r)); st.Result != settledRefused || r.count("POST", "/act") != 0 {
		t.Fatalf("정산 = %+v, /act %d", st, r.count("POST", "/act"))
	}
}

// 꺼짐 표지는 turnOffTTL 이 지나면 풀린다(해제 길).
func TestTurnOffExpires(t *testing.T) {
	d, err := turnDir(t.TempDir(), agentTestServer, chatCC)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	now := time.Now()
	if err := setTurnOff(d, "chat", "403", now); err != nil {
		t.Fatal(err)
	}
	if !turnOff(d, "chat", now.Add(turnOffTTL-time.Minute)) || turnOff(d, "chat", now.Add(turnOffTTL+time.Minute)) {
		t.Fatal("꺼짐 표지의 수명이 틀렸다")
	}
	if turnOff(d, "deliveries", now) {
		t.Fatal("없는 표지를 꺼짐으로 읽었다")
	}
}

// 서버가 끊겨도 사람 출처 프롬프트는 내놓은 확인 줄을 거둔다(낡은 확인 줄이 기상 턴에 다시 실리지 않게).
func TestHumanPromptDropsTheConfirmLineOffline(t *testing.T) {
	r := newChatRig(t)
	if out := r.prompt("A안으로 해"); !strings.Contains(out, "[fd 확인") {
		t.Fatalf("확인 줄이 없다: %q", out)
	}
	r.srv.Close()
	r.prompt("고마워")
	if _, err := os.Stat(filepath.Join(r.ccDir(), confirmName(testTurnWindow))); err == nil {
		t.Fatal("끊긴 서버에서 사람 프롬프트가 확인 줄을 안 거뒀다")
	}
}

// 훅의 패닉은 0 으로 끝난다(exit 2 는 하네스가 프롬프트를 지운다).
func TestRunHookRecoversFromPanic(t *testing.T) {
	r := newChatRig(t)
	var out, errb bytes.Buffer
	code := run([]string{"hook", "user-prompt", "--harness", "claude"}, envOf(r.env()), panicReader{}, &out, &errb)
	if code != 0 {
		t.Fatalf("패닉 뒤 종료 코드 %d - 0 이어야 한다", code)
	}
}

type panicReader struct{}

func (panicReader) Read([]byte) (int, error) { panic("시험 패닉") }

// 잠금은 내 토큰일 때만 놓는다: 낡은 잠금을 걷어 새로 쥔 뒤, 걷힌 쪽의 놓기가 새 잠금을 지우지 않는다.
func TestTurnLockReleasesOnlyItsOwn(t *testing.T) {
	d, err := turnDir(t.TempDir(), agentTestServer, chatCC)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	seq := "1800000000000000000-01020304"
	now := time.Now()
	relA, ok := lockTurn(d, seq, now)
	if !ok {
		t.Fatal("첫 잠금을 못 쥐었다")
	}
	if _, ok := lockTurn(d, seq, now); ok {
		t.Fatal("쥔 잠금을 또 쥐었다")
	}
	relB, ok := lockTurn(d, seq, now.Add(turnLockStale+time.Minute))
	if !ok {
		t.Fatal("낡은 잠금을 못 걷었다")
	}
	relA()
	if _, err := d.stat(seq + ".lock"); err != nil {
		t.Fatal("걷힌 쪽의 놓기가 새 잠금을 지웠다")
	}
	relB()
	if _, err := d.stat(seq + ".lock"); err == nil {
		t.Fatal("내 잠금을 못 놓았다")
	}
}

// 가지치기: 정산된 기록은 최근 turnKeepSettled 개, 미정산은 turnKeepAge 를 넘으면 표지 뒤 지우고, 새 미정산 · 짝 잃은 꼬리를 가른다.
func TestPruneConvKeepsRecentAndExpiresOld(t *testing.T) {
	d, err := turnDir(t.TempDir(), agentTestServer, chatCC)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	now := time.Now()
	seqAt := func(at time.Time, i int) string { return fmt.Sprintf("%019d-%08x", at.UnixNano(), i) }
	var settled []string
	for i := range turnKeepSettled + 4 {
		seq := seqAt(now.Add(-time.Duration(40-i)*time.Minute), i)
		settled = append(settled, seq)
		_ = d.writeExclusive(seq+".in.json", []byte("{}"))
		_ = writeSettled(d, seq, turnSettled{Result: settledNone}, now)
	}
	oldOpen := seqAt(now.Add(-turnKeepAge-time.Hour), 100)
	newOpen := seqAt(now.Add(-time.Minute), 101)
	for _, seq := range []string{oldOpen, newOpen} {
		_ = d.writeExclusive(seq+".in.json", []byte("{}"))
		_ = d.writeExclusive(seq+".asks.json", []byte("{}"))
	}
	orphan := seqAt(now.Add(-time.Hour), 102)
	_ = d.writeExclusive(orphan+".try", []byte("{}"))
	pruneConv(d, now)
	for i, seq := range settled {
		_, err := d.stat(seq + ".in.json")
		if kept := err == nil; kept != (i >= 4) {
			t.Fatalf("정산된 %d 번째 남음=%v", i, kept)
		}
		if _, err := d.stat(seq + ".settled.json"); (err == nil) != (i >= 4) {
			t.Fatalf("정산된 %d 번째의 결과 파일이 짝과 다르다", i)
		}
	}
	if _, err := d.stat(oldOpen + ".in.json"); err == nil {
		t.Fatal("7일 넘은 미정산이 남았다")
	}
	if _, err := d.stat(newOpen + ".asks.json"); err != nil {
		t.Fatal("새 미정산을 지웠다")
	}
	if _, err := d.stat(orphan + ".try"); err == nil {
		t.Fatal("짝 잃은 꼬리가 남았다")
	}
}

// 잠잠한 대화 폴더(7일)는 훑기가 가지치기하고 다 비면 걷는다. 새 폴더는 안 건드린다.
func TestPruneIdleRemovesQuietConversations(t *testing.T) {
	state := t.TempDir()
	root, err := turnRoot(state, agentTestServer)
	if err != nil {
		t.Fatal(err)
	}
	defer root.close()
	old := time.Now().Add(-turnKeepAge - 24*time.Hour)
	for _, cc := range []string{"cc-old", "cc-new"} {
		d, err := root.sub(cc)
		if err != nil {
			t.Fatal(err)
		}
		seq := fmt.Sprintf("%019d-%08x", old.UnixNano(), 1)
		_ = d.writeExclusive(seq+".in.json", []byte("{}"))
		d.close()
	}
	dirOld := filepath.Join(state, turnsDirName, agentTestServer, "cc-old")
	_ = os.Chtimes(dirOld, old, old)
	pruneIdle(root, time.Now())
	if _, err := os.Stat(dirOld); err == nil {
		t.Fatal("잠잠한 대화 폴더가 남았다")
	}
	if _, err := os.Stat(filepath.Join(state, turnsDirName, agentTestServer, "cc-new")); err != nil {
		t.Fatal("새 대화 폴더를 걷었다")
	}
}

// ageRecord 는 대화 폴더의 접수 seq(접수 · 보강)를 ago 앞 번호로 옮긴다(훑기의 나이 문턱을 시간 없이 넘긴다). 새 번호를 돌려준다.
func ageRecord(t *testing.T, dir, seq string, ago time.Duration) string {
	t.Helper()
	old := fmt.Sprintf("%019d-%s", time.Now().Add(-ago).UnixNano(), strings.SplitN(seq, "-", 2)[1])
	for _, suf := range []string{".in.json", ".asks.json"} {
		var m map[string]any
		b, err := os.ReadFile(filepath.Join(dir, seq+suf))
		if err != nil || json.Unmarshal(b, &m) != nil {
			t.Fatalf("%s 를 못 읽었다: %v", suf, err)
		}
		m["seq"] = old
		nb, _ := json.Marshal(m)
		if err := os.WriteFile(filepath.Join(dir, old+suf), nb, 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(filepath.Join(dir, seq+suf))
	}
	return old
}

// 색인 밖에 남은 미정산 기록(접수와 색인 쓰기 사이에 죽음 · 색인 상한 openIndexMax 에서 밀려남)도 다른 대화 자식의 훑기가 폴더 다시
// 찾기(rescanFolders)로 찾아 정산한다 - 색인은 길잡이고, 빠진 줄이 영영 안 닿는 기록이 되지 않는다.
func TestSweepRescansRecordsOutsideTheIndex(t *testing.T) {
	r := newChatRig(t)
	r.prompt("q1 A안")
	ageRecord(t, r.ccDir(), onlySeq(t, r), time.Hour)
	root, _ := turnRoot(r.state, agentTestServer)
	defer root.close()
	_ = writeTurnJSON(root, openIndexFile, openIndex{V: turnRecordV}) // 색인에서 빠졌다
	child := []string{"hook", "settle", "--background", "--server", agentTestServer, "--cc", "cc-other",
		"--seq", fmt.Sprintf("%019d-%08x", time.Now().UnixNano(), 7), "--harness", "claude"}
	r.runChild(child)
	if n := r.count("POST", "/act"); n != 1 {
		t.Fatalf("색인 밖 기록의 /act %d 번 - 훑기의 폴더 다시 찾기가 정산해야 한다", n)
	}
	r.runChild(child)
	if n := r.count("POST", "/act"); n != 1 {
		t.Fatalf("정산한 기록을 다시 보냈다(/act %d 번)", n)
	}
}

// 접수는 정산 색인을 **먼저** 올린 뒤 접수 파일을 만든다(writeIntakeAfter) - 그 사이에 죽어도 「접수만 있고 색인에 없는」 기록이 남지 않는다.
// 색인을 올리는 자리가 접수 파일을 보면(이미 만들었으면) 빨갛다. 미리 할 일이 실패하면 접수하지 않는다.
func TestIntakeReservesBeforeTheFile(t *testing.T) {
	d, err := turnDir(t.TempDir(), agentTestServer, chatCC)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	rec := newIntake("q1 A안", chatCC, agentTestServer, time.Now(), judge.OriginHuman, judge.HumanYes, "")
	var reserved string
	seq, err := writeIntakeAfter(d, rec, func(s string) error {
		if _, err := d.stat(s + ".in.json"); err == nil {
			t.Fatal("색인을 올리기 전에 접수 파일이 섰다")
		}
		reserved = s
		return nil
	})
	if err != nil || seq != reserved {
		t.Fatalf("접수 %q (미리 할 일 %q) %v", seq, reserved, err)
	}
	if _, err := writeIntakeAfter(d, rec, func(string) error { return errors.New("색인 실패") }); err == nil {
		t.Fatal("미리 할 일이 실패했는데 접수했다")
	}
	if seqs, _ := turnSeqs(d); len(seqs) != 1 {
		t.Fatalf("접수 %v - 하나여야 한다", seqs)
	}
}

// 수령 표지 찾기는 정규 파일만 연다 - FIFO 면 막히지 않고 오류다.
func TestFindDeliveryMarkersRefusesAFIFO(t *testing.T) {
	p := filepath.Join(t.TempDir(), "t.jsonl")
	if err := syscall.Mkfifo(p, 0o600); err != nil {
		t.Skip("FIFO 를 못 만든다")
	}
	done := make(chan error, 1)
	go func() { _, _, err := findDeliveryMarkers(t.Context(), p, 0, []string{"0123456789ab"}); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("FIFO 를 대화 기록으로 읽었다")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("FIFO 에서 멈췄다")
	}
}

// 능력 표지를 새로 묻는 /healthz 가 붙잡혀도 UPS 는 하위 기한 안에 그것을 놓고 prompt 신호를 낸다.
func TestPromptCapsProbeHasItsOwnDeadline(t *testing.T) {
	r := newChatRig(t)
	gate := make(chan struct{})
	r.mu.Lock()
	r.hzGate = gate
	r.mu.Unlock()
	defer close(gate)
	start := time.Now()
	r.prompt("q1 A안")
	if r.count("POST", "/signals") != 1 || time.Since(start) > userPromptBudget {
		t.Fatalf("붙잡힌 /healthz 뒤 신호 %d 번, %v", r.count("POST", "/signals"), time.Since(start))
	}
}
