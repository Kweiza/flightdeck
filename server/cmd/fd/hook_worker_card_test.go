package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/model"
)

// 작업자 닫기 훅의 카드 규약 몫(hook_worker_replay.go · SplitWorkerFollowups)을 실물 서버 위에서 잠근다.

const handDecisionJSON = `"### 질문\nq\n### 배경\nb\n### 보기\n- A: x\n- B: y\n선택: A / B"`

func systemMessageOf(t *testing.T, out string) string {
	t.Helper()
	var sm struct {
		SystemMessage string `json:"systemMessage"`
	}
	if err := json.Unmarshal([]byte(out), &sm); err != nil {
		t.Fatalf("systemMessage 가 아니다: %v\n%s", err, out)
	}
	return sm.SystemMessage
}

func (h *harness) dispatchedBy(id string) string {
	h.t.Helper()
	var s *string
	if err := h.st.DB().QueryRow(`SELECT dispatched_by FROM item WHERE id = $1`, id).Scan(&s); err != nil {
		h.t.Fatal(err)
	}
	if s == nil {
		return ""
	}
	return *s
}

// finishJudgment 는 그 항목에 걸린 handoff 판단 본문이다(없으면 빈 글).
func (h *harness) finishJudgment(id string) string {
	h.t.Helper()
	var body string
	err := h.st.DB().QueryRow(`SELECT j.body FROM judgment j JOIN judgment_link l ON l.judgment_id = j.id
		WHERE l.target_kind = 'item' AND l.target_id = $1 AND j.kind = 'handoff' ORDER BY j.at DESC LIMIT 1`, id).Scan(&body)
	if err != nil {
		h.t.Fatalf("%s 의 판단: %v", id, err)
	}
	return body
}

func recoveryFiles(t *testing.T, h *harness) (dir string, names []string) {
	t.Helper()
	dir = filepath.Join(h.home, ".claude", "hooks", workerRejectedDir)
	ents, err := os.ReadDir(dir)
	if err != nil {
		return dir, nil
	}
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return dir, names
}

// finish 가 규약으로 통째 거절되면: 항목은 열린 채 · 실제로 뗐던 running 은 되달리고(dispatched_by 그대로) · 원보고와 다시 태울 요청이 0600 으로
// 남고(이름에 id 원문 없음) · 결과 줄은 하위 코드와 복구 명령을 싣고 · 로그엔 코드 · 개수 · 밑이름만. 요청을 고쳐 worker-replay 를 실제로 돌리면
// 같은 본문 · 후속 · 종료 사유를 직접 finish 한 것과 같은 결과가 저장된다.
func TestWorkerCloseRejectedFinishKeepsWorkAndReplays(t *testing.T) {
	h := newHarness(t)
	repo := fdRepo(t, true)
	const item = "grp/rr"
	h.addItem(item)
	tu := h.launch(repo, "fd:"+item+" 하라")
	before := h.dispatchedBy(item)
	if before == "" || !hasLabel(h.item(item), "status:running") {
		t.Fatalf("전제: running · dispatched_by(%q)", before)
	}
	body := "무엇을 했나: 고침\n비밀문구-본문-줄"
	msg := "보고\nFD_FINISH " + item + " dropped\n" + body + "\n" +
		`FD_FOLLOWUPS [{"id":"grp/rr-ask","title":"고르기","body":` + handDecisionJSON + `,"blocks":"owner"}, {"title":"잔손질","body":"문구"}]` +
		"\nFD_END\n"
	_, out := h.run(closePayload(t, repo, "agent-rej12345", tu, msg), "hook", "worker-close")
	sm := systemMessageOf(t, out)
	mustContain(t, "결과 줄", sm, "finish dropped 실패", "card_convention", "decision_handwritten", "status:running 되담", "fd hook worker-replay ")
	if strings.Contains(sm, "결과 모름") {
		t.Fatalf("확정 거절이 결과 모름으로 읽혔다: %s", sm)
	}
	// 300 룬 상한이었다면 잘렸을 처방 글(서버 guidance 끝의 「서버가 읽은 결정」 JSON)이 결과 줄에 있다.
	if !strings.Contains(sm, "서버가 읽은 결정(decision 칸 꼴)") || !strings.Contains(sm, `"name":"A"`) {
		t.Fatalf("긴 안내가 잘렸다(%d 룬):\n%s", len([]rune(sm)), sm)
	}
	it := h.item(item)
	if it.State != model.ItemOpen && it.State != model.ItemClaimed {
		t.Fatalf("거절인데 닫혔다: %s", it.State)
	}
	if !hasLabel(it, "status:running") || h.dispatchedBy(item) != before {
		t.Fatalf("running 되달기 · dispatched_by: %v %q→%q", it.Labels, before, h.dispatchedBy(item))
	}
	if _, err := h.st.GetItem(t.Context(), h.project, "grp/rr-ask"); err == nil {
		t.Fatalf("거절인데 후속이 생겼다")
	}
	// 복구 파일 둘: 0600 · 폴더 0700 · 이름은 sha256(item) 12 hex + UTC 시각, id 원문 없음
	dir, names := recoveryFiles(t, h)
	if len(names) != 2 {
		t.Fatalf("복구 파일이 %v 다", names)
	}
	if st, _ := os.Stat(dir); st.Mode().Perm() != 0o700 {
		t.Fatalf("복구 폴더 권한 %v", st.Mode().Perm())
	}
	nameRe := regexp.MustCompile(`^[0-9a-f]{12}-\d{8}T\d{6}Z\.(report\.txt|replay\.json)$`)
	var replay string
	for _, n := range names {
		if !nameRe.MatchString(n) || strings.Contains(n, "rr") {
			t.Fatalf("복구 파일 이름 %q", n)
		}
		st, _ := os.Stat(filepath.Join(dir, n))
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("%s 권한 %v", n, st.Mode().Perm())
		}
		if strings.HasSuffix(n, ".replay.json") {
			replay = filepath.Join(dir, n)
		} else if rep, _ := os.ReadFile(filepath.Join(dir, n)); !strings.HasPrefix(string(rep), "FD_FINISH "+item) || !strings.Contains(string(rep), "FD_END") {
			t.Fatalf("원보고가 FD_FINISH … FD_END 원문이 아니다:\n%s", rep)
		}
	}
	if !strings.Contains(sm, replay) {
		t.Fatalf("결과 줄에 다시 태울 경로가 없다")
	}
	// 로그: 코드 · 개수 · 밑이름만(본문 · 서버 문구 없음)
	log := h.closeLog()
	mustContain(t, "로그", log, "code=card_convention", "problems=", "decision_handwritten", "recovery=", "running=되담")
	if strings.Contains(log, "비밀문구") || strings.Contains(log, "### 질문") || strings.Contains(log, "decision 칸") {
		t.Fatalf("로그에 본문 · 서버 문구가 샜다:\n%s", log)
	}

	// 다시 태울 요청은 훅이 실제로 보낸 그대로다(폐기 사유 · 미룬 후속을 붙인 본문 · 나눈 뒤 후속).
	var w workerFinish
	raw, _ := os.ReadFile(replay)
	if err := json.Unmarshal(raw, &w); err != nil {
		t.Fatal(err)
	}
	if w.Item != item || w.Outcome != "dropped" || w.CloseReason != "작업자 보고" || !strings.Contains(w.Body, "비밀문구") ||
		!strings.Contains(w.Body, "잔손질: 문구") || strings.Contains(w.Followups, "잔손질") || strings.Contains(w.Followups, "blocks") {
		t.Fatalf("요청: %+v", w)
	}
	// 고친다: 손 꼴 결정을 decision 칸으로.
	fixed := `[{"id":"grp/rr-ask","title":"고르기","decision":` + mustJSON(t, sampleDecision()) + `}]`
	w.Followups = fixed
	raw, _ = json.Marshal(w)
	if err := os.WriteFile(replay, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if code, o := h.run("", "hook", "worker-replay", replay); code != 0 {
		t.Fatalf("worker-replay rc=%d:\n%s", code, o)
	}

	// 대조: 같은 본문 · 후속 · 종료 사유를 직접 finish 한다.
	const direct = "grp/dd"
	h.addItem(direct)
	if code, o := h.run("", "pick", direct); code != 0 {
		t.Fatalf("pick rc=%d:\n%s", code, o)
	}
	if code, o := h.run(w.Body, "finish", direct, "--body", "-", "--outcome", "dropped", "--close-reason", "작업자 보고",
		"--followups", strings.ReplaceAll(fixed, "grp/rr-ask", "grp/dd-ask")); code != 0 {
		t.Fatalf("직접 finish rc=%d:\n%s", code, o)
	}
	a, b := h.item(item), h.item(direct)
	if a.State != model.ItemDropped || a.State != b.State || a.CloseReason != b.CloseReason || a.CloseReason != "작업자 보고" {
		t.Fatalf("닫힘: %s %q / %s %q", a.State, a.CloseReason, b.State, b.CloseReason)
	}
	if ja, jb := h.finishJudgment(item), h.finishJudgment(direct); ja != jb || ja == "" {
		t.Fatalf("판단 본문이 다르다:\n%q\n%q", ja, jb)
	}
	fa, fb := h.item("grp/rr-ask"), h.item("grp/dd-ask")
	if fa.Body != fb.Body || fa.Body != board.Compose("", board.CardFields{Decision: sampleDecision()}) {
		t.Fatalf("후속 본문:\n%q\n%q", fa.Body, fb.Body)
	}
	if hasLabel(a, "status:running") {
		t.Fatalf("다시 태운 뒤 running 이 남았다: %v", a.Labels)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// running 을 실제로 떼지 않았으면(이미 없었음) 확정 거절이어도 되달지 않는다.
func TestWorkerCloseRejectedDoesNotAddRunningItNeverRemoved(t *testing.T) {
	h := newHarness(t)
	repo := fdRepo(t, true)
	h.addItem("wc-n")
	tu := h.launch(repo, "fd:wc-n 하라")
	if code, o := h.run("", "label", "wc-n", "--rm", "status:running"); code != 0 {
		t.Fatalf("전제 rc=%d:\n%s", code, o)
	}
	msg := "FD_FINISH wc-n\n본문\nFD_FOLLOWUPS [{\"id\":\"wc-n-a\",\"title\":\"t\",\"body\":" + handDecisionJSON + ",\"blocks\":\"owner\"}]\nFD_END\n"
	_, out := h.run(closePayload(t, repo, "agent-nnn12345", tu, msg), "hook", "worker-close")
	sm := systemMessageOf(t, out)
	if !strings.Contains(sm, "finish done 실패") || strings.Contains(sm, "되담") || hasLabel(h.item("wc-n"), "status:running") {
		t.Fatalf("안 뗀 running 을 되달았다: %s %v", sm, h.item("wc-n").Labels)
	}
}

// finish 결과를 모르면(응답을 잃음) 꼬리표를 건드리지 않고 그렇게 알린다. 복구 파일은 남는다.
func TestWorkerCloseUnknownOutcomeLeavesLabel(t *testing.T) {
	h := newHarness(t)
	var lose atomic.Bool
	h.down()
	h.wrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if lose.Load() && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/finish") {
				w.Header().Set("Content-Type", "text/html")
				w.WriteHeader(http.StatusBadGateway)
				_, _ = io.WriteString(w, "<html>gateway</html>")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	h.up()
	repo := fdRepo(t, true)
	h.addItem("wc-u")
	tu := h.launch(repo, "fd:wc-u 하라")
	lose.Store(true)
	_, out := h.run(closePayload(t, repo, "agent-uuu12345", tu, "FD_FINISH wc-u\n본문\nFD_END\n"), "hook", "worker-close")
	sm := systemMessageOf(t, out)
	mustContain(t, "결과 줄", sm, "결과 모름", "status:running 을 뗀 채", "fd hook worker-replay ")
	if strings.Contains(sm, "되담") || hasLabel(h.item("wc-u"), "status:running") {
		t.Fatalf("결과 모름인데 running 을 되달았다: %s", sm)
	}
	if _, names := recoveryFiles(t, h); len(names) != 2 {
		t.Fatalf("복구 파일 %v", names)
	}
}

func TestSplitWorkerFollowupsDecisionAndLines(t *testing.T) {
	raw := `[{"id":"d","title":"고르기","decision":{"question":"q"}}, {"title":"확인","body":"b","lines":{"human":["보드에서 본다"],"commit":[]}}, {"title":"x","lines":{"bogus":1}}]`
	cards, deferred := SplitWorkerFollowups("it", raw, false)
	var got []map[string]any
	if err := json.Unmarshal([]byte(cards), &got); err != nil || len(got) != 1 || got[0]["id"] != "d" || got[0]["decision"] == nil {
		t.Fatalf("decision 후속이 blocks 없이 카드가 안 됐다: %s %v", cards, err)
	}
	if len(deferred) != 2 || deferred[0] != "확인: b\n사람: 보드에서 본다" || !strings.Contains(deferred[1], `lines: {"bogus":1}`) {
		t.Fatalf("lines 만 있는 미룬 후속: %q", deferred)
	}
}

func TestWorkerRecoveryBaseHidesID(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("x", 9*3600))
	b := workerRecoveryBase("a/b", at)
	if strings.Contains(b, "a/b") || strings.Contains(b, "/") || !regexp.MustCompile(`^[0-9a-f]{12}-20260101T180405Z$`).MatchString(b) {
		t.Fatalf("밑이름 %q", b)
	}
}
