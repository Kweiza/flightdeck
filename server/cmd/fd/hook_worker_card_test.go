package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/model"
)

// 작업자 닫기 훅의 카드 규약 몫(hook_worker_replay.go · SplitWorkerFollowups)을 실물 서버 위에서 잠근다.

// handDecisionJSON 은 보드가 결정으로 읽는 손 꼴 결정 본문(JSON 문자열)이다 - 서버는 decision_handwritten 으로 거절한다.
const handDecisionJSON = `"### 질문\nq\n### 배경\nb\n### 보기: A\nx\n### 보기: B\ny\n선택: A / B"`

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

// notDoneOn 은 그 항목에 걸린 not-done 판단 수다(미룬 후속 수집 카드).
func (h *harness) notDoneOn(id string) int {
	h.t.Helper()
	var n int
	if err := h.st.DB().QueryRow(`SELECT count(*) FROM judgment j JOIN judgment_link l ON l.judgment_id = j.id
		WHERE l.target_kind = 'item' AND l.target_id = $1 AND j.kind = 'not-done'`, id).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

// launchHas 는 이 세션 · 띄우기의 카드 기록에 id 가 남았나다.
func (h *harness) launchHas(tu, id string) bool {
	h.t.Helper()
	a := newApp(envOf(h.env), quietLogger(), "", nil)
	m, err := a.workerLaunchCards("cc-session-uuid-1", tu)
	if err != nil {
		return false
	}
	return m[id]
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

// replayPath 는 복구 폴더의 .replay.json 하나다(정확히 하나여야 한다).
func replayPath(t *testing.T, h *harness) string {
	t.Helper()
	dir, names := recoveryFiles(t, h)
	var out []string
	for _, n := range names {
		if strings.HasSuffix(n, ".replay.json") {
			out = append(out, filepath.Join(dir, n))
		}
	}
	if len(out) != 1 {
		t.Fatalf("다시 태울 요청이 %d 개다: %v", len(out), names)
	}
	return out[0]
}

func readReplay(t *testing.T, path string) (workerFinish, workerBind) {
	t.Helper()
	var w workerFinish
	var b workerBind
	raw, _ := os.ReadFile(path)
	if err := decodeStrict(string(raw), &w); err != nil {
		t.Fatalf("요청: %v\n%s", err, raw)
	}
	braw, _ := os.ReadFile(strings.TrimSuffix(path, ".replay.json") + ".bind.json")
	if err := decodeStrict(string(braw), &b); err != nil {
		t.Fatalf("묶음: %v\n%s", err, braw)
	}
	return w, b
}

func writeReplay(t *testing.T, path string, w workerFinish) {
	t.Helper()
	raw, _ := json.MarshalIndent(w, "", "  ")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// postCounter 는 서버가 받은 쓰기 POST 를 경로 꼬리(claim · label · finish …)로 센다.
type postCounter struct {
	mu   sync.Mutex
	hits map[string]int
}

func (c *postCounter) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/items/") {
			c.mu.Lock()
			for _, k := range []string{"/claim", "/label", "/finish", "/finish/card"} {
				if strings.HasSuffix(r.URL.Path, k) {
					c.hits[k]++
				}
			}
			c.mu.Unlock()
		}
		next.ServeHTTP(w, r)
	})
}

func (c *postCounter) total() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, v := range c.hits {
		n += v
	}
	return n
}

func (c *postCounter) reset() {
	c.mu.Lock()
	c.hits = map[string]int{}
	c.mu.Unlock()
}

func countingHarness(t *testing.T) (*harness, *postCounter) {
	h := newHarness(t)
	c := &postCounter{hits: map[string]int{}}
	h.down()
	h.wrap = c.wrap
	h.up()
	return h, c
}

// rejectOne 은 카드 하나를 띄우고, 손 꼴 결정 후속 + 문자열 후속을 실은 보고로 닫기 훅을 부른다(확정 거절). systemMessage 를 낸다.
func rejectOne(t *testing.T, h *harness, repo, item, agent string) (tu, sm string) {
	t.Helper()
	h.addItem(item)
	tu = h.launch(repo, "fd:"+item+" 하라")
	msg := "보고\nFD_FINISH " + item + " dropped\n무엇을 했나: 고침\n비밀문구-본문-줄\n" +
		`FD_FOLLOWUPS [{"id":"` + item + `-ask","title":"고르기","body":` + handDecisionJSON + `,"blocks":"owner"}, {"title":"잔손질","body":"문구"}]` +
		"\nFD_END\n"
	_, out := h.run(closePayload(t, repo, agent, tu, msg), "hook", "worker-close")
	return tu, systemMessageOf(t, out)
}

// finish 가 규약으로 통째 거절되면: 항목은 열린 채 · 실제로 뗐던 running 은 되달리고(dispatched_by 그대로) · 원보고 · 실제로 보낸 요청 · 묶음이
// 한 벌로 0600 으로 남고(이름에 id 원문 없음, 같은 초에도 갈리는 난수) · 결과 줄은 하위 코드와 복구 명령을 싣고 · 로그엔 코드 · 개수 · 밑이름만.
// 요청을 고쳐 worker-replay 를 돌리면 **정상 훅이 바로 성공한 것과 같은 결과**(판단 본문 · 후속 본문 · 종료 사유 · 미룬 후속 수집 · 띄우기
// 기록에서 빠짐)가 남는다.
func TestWorkerCloseRejectedFinishKeepsWorkAndReplays(t *testing.T) {
	h := newHarness(t).withOwner()
	repo := fdRepo(t, true)
	h.addItem("wc-sink")
	h.env["FD_FOLLOWUP_SINK"] = "wc-sink"
	const item = "grp/rr"
	h.addItem(item)
	tu := h.launch(repo, "fd:"+item+" 하라")
	before := h.dispatchedBy(item)
	if before == "" || !hasLabel(h.item(item), "status:running") {
		t.Fatalf("전제: running · dispatched_by(%q)", before)
	}
	msg := "보고\nFD_FINISH " + item + " dropped\n무엇을 했나: 고침\n비밀문구-본문-줄\n" +
		`FD_FOLLOWUPS [{"id":"grp/rr-ask","title":"고르기","body":` + handDecisionJSON + `,"blocks":"owner"}, {"title":"잔손질","body":"문구"}]` +
		"\nFD_END\n"
	_, out := h.run(closePayload(t, repo, "agent-rej12345", tu, msg), "hook", "worker-close")
	sm := systemMessageOf(t, out)
	mustContain(t, "결과 줄", sm, "finish dropped 실패", "card_convention", "decision_handwritten", "status:running 되담", "고친 뒤 다시: fd hook worker-replay ")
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
	// 복구 파일 한 벌: 0600 · 폴더 0700 · 이름은 sha256(item) 12 hex + UTC 시각 + 난수 8 hex, id 원문 없음
	dir, names := recoveryFiles(t, h)
	if len(names) != 3 {
		t.Fatalf("복구 파일이 %v 다", names)
	}
	if st, _ := os.Stat(dir); st.Mode().Perm() != 0o700 {
		t.Fatalf("복구 폴더 권한 %v", st.Mode().Perm())
	}
	nameRe := regexp.MustCompile(`^[0-9a-f]{12}-\d{8}T\d{6}Z-[0-9a-f]{8}\.(report\.txt|replay\.json|bind\.json)$`)
	for _, n := range names {
		if !nameRe.MatchString(n) || strings.Contains(n, "rr") {
			t.Fatalf("복구 파일 이름 %q", n)
		}
		st, _ := os.Stat(filepath.Join(dir, n))
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("%s 권한 %v", n, st.Mode().Perm())
		}
		if strings.HasSuffix(n, ".report.txt") {
			if rep, _ := os.ReadFile(filepath.Join(dir, n)); !strings.HasPrefix(string(rep), "FD_FINISH "+item) || !strings.Contains(string(rep), "FD_END") {
				t.Fatalf("원보고가 FD_FINISH … FD_END 원문이 아니다:\n%s", rep)
			}
		}
	}
	replay := replayPath(t, h)
	if !strings.Contains(sm, replay) {
		t.Fatalf("결과 줄에 다시 태울 경로가 없다")
	}
	if _, doc := h.run("", "doctor"); !strings.Contains(doc, "작업자 닫기 복구 파일 1벌") {
		t.Fatalf("fd doctor 가 남은 복구 벌을 안 낸다:\n%s", doc)
	}
	// 로그: 코드 · 개수 · 밑이름만(본문 · 서버 문구 없음)
	log := h.closeLog()
	mustContain(t, "로그", log, "code=card_convention", "problems=", "decision_handwritten", "recovery=", "running=되담")
	if strings.Contains(log, "비밀문구") || strings.Contains(log, "### 질문") || strings.Contains(log, "decision 칸") {
		t.Fatalf("로그에 본문 · 서버 문구가 샜다:\n%s", log)
	}

	// 다시 태울 요청은 훅이 실제로 보낸 그대로다(폐기 사유 · 미룬 후속을 붙인 본문 · 나눈 뒤 후속 배열). 묶음은 고칠 칸과 따로다.
	raw, _ := os.ReadFile(replay)
	if !strings.Contains(string(raw), `"followups": [`) {
		t.Fatalf("후속이 JSON 배열이 아니다(문자열 안 JSON 이면 손으로 못 고친다):\n%s", raw)
	}
	w, b := readReplay(t, replay)
	if w.Outcome != "dropped" || w.CloseReason != "작업자 보고" || !strings.Contains(w.Body, "비밀문구") ||
		!strings.Contains(w.Body, "잔손질: 문구") || strings.Contains(string(w.Followups), "잔손질") || strings.Contains(string(w.Followups), "blocks") {
		t.Fatalf("요청: %+v", w)
	}
	if b.Item != item || b.Project != h.project || b.CCSession != "cc-session-uuid-1" || b.FDSession == "" || b.LaunchToolUse != tu ||
		b.Sink != "wc-sink" || !slices.Equal(b.Deferred, []string{"잔손질: 문구"}) || !b.Definite || b.Server == "" || b.Principal == "" {
		t.Fatalf("묶음: %+v", b)
	}
	// 고친다: 손 꼴 결정을 decision 칸으로.
	fixed := `[{"id":"grp/rr-ask","title":"고르기","decision":` + mustJSON(t, sampleDecision()) + `}]`
	w.Followups = json.RawMessage(fixed)
	writeReplay(t, replay, w)
	if code, o := h.run("", "hook", "worker-replay", replay); code != 0 {
		t.Fatalf("worker-replay rc=%d:\n%s", code, o)
	}

	// 대조: 같은 보고(고친 후속)를 정상 훅이 바로 닫는다.
	const direct = "grp/dd"
	h.addItem(direct)
	tu2 := h.launch(repo, "fd:"+direct+" 하라")
	msg2 := "보고\nFD_FINISH " + direct + " dropped\n무엇을 했나: 고침\n비밀문구-본문-줄\n" +
		`FD_FOLLOWUPS [{"id":"grp/dd-ask","title":"고르기","decision":` + mustJSON(t, sampleDecision()) + `}, {"title":"잔손질","body":"문구"}]` + "\nFD_END\n"
	_, out2 := h.run(closePayload(t, repo, "agent-dir12345", tu2, msg2), "hook", "worker-close")
	if sm2 := systemMessageOf(t, out2); !strings.Contains(sm2, direct+": finish dropped 완료") {
		t.Fatalf("대조 훅: %s", sm2)
	}
	a, d := h.item(item), h.item(direct)
	if a.State != model.ItemDropped || a.State != d.State || a.CloseReason != d.CloseReason || a.CloseReason != "작업자 보고" {
		t.Fatalf("닫힘: %s %q / %s %q", a.State, a.CloseReason, d.State, d.CloseReason)
	}
	if ja, jd := h.finishJudgment(item), h.finishJudgment(direct); strings.ReplaceAll(jd, direct, item) != ja || ja == "" {
		t.Fatalf("판단 본문이 다르다:\n%q\n%q", ja, jd)
	}
	fa, fd := h.item("grp/rr-ask"), h.item("grp/dd-ask")
	if fa.Body != fd.Body || fa.Body != board.Compose("", board.CardFields{Decision: sampleDecision()}) {
		t.Fatalf("후속 본문:\n%q\n%q", fa.Body, fd.Body)
	}
	if hasLabel(a, "status:running") {
		t.Fatalf("다시 태운 뒤 running 이 남았다: %v", a.Labels)
	}
	// 성공 꼬리가 같다: 미룬 후속이 수집 카드에 하나씩, 띄우기 기록에서 둘 다 빠짐.
	if n := h.notDoneOn("wc-sink"); n != 2 {
		t.Fatalf("수집 카드의 미룬 후속 판단 %d - 다시 태우기 1 + 정상 훅 1 이어야 한다", n)
	}
	if h.launchHas(tu, item) || h.launchHas(tu2, direct) {
		t.Fatalf("띄우기 기록에 닫은 카드가 남았다: replay=%v hook=%v", h.launchHas(tu, item), h.launchHas(tu2, direct))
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

// 확정 거절된 요청을 고치지 않고 다시 부르면 보내지 않고(쓰기 POST 0) 첫 결과를 보여 준 채 1 로 끝난다 - 서버는 같은 키에 첫 거절을
// 되돌려 줄 뿐이다. 고치면 새 요청(새 키)으로 서버가 다시 판정한다(한 번만 막는 관문을 지나는 길).
func TestWorkerReplayUnchangedDefiniteDoesNotSend(t *testing.T) {
	h, cnt := countingHarness(t)
	repo := fdRepo(t, true)
	_, sm := rejectOne(t, h, repo, "wc-same", "agent-same1234")
	if !strings.Contains(sm, "decision_handwritten") {
		t.Fatalf("전제: %s", sm)
	}
	replay := replayPath(t, h)
	cnt.reset()
	code, o := h.run("", "hook", "worker-replay", replay)
	if code != 1 || !strings.Contains(o, "고치지 않은 요청") || !strings.Contains(o, "decision_handwritten") || cnt.total() != 0 {
		t.Fatalf("rc=%d 쓰기 POST %d:\n%s", code, cnt.total(), o)
	}
	// 들여쓰기 · 칸 순서만 바뀐 것은 고친 것이 아니다.
	w, _ := readReplay(t, replay)
	raw, _ := json.Marshal(w)
	if err := os.WriteFile(replay, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if code, o := h.run("", "hook", "worker-replay", replay); code != 1 || cnt.total() != 0 {
		t.Fatalf("다시 직렬화만 한 요청 rc=%d POST %d:\n%s", code, cnt.total(), o)
	}
	// 고친다(손 꼴 결정 후속을 뺀다) - 보내서 닫힌다.
	w.Followups = nil
	writeReplay(t, replay, w)
	if code, o := h.run("", "hook", "worker-replay", replay); code != 0 || cnt.hits["/finish"] != 1 || h.item("wc-same").State != model.ItemDropped {
		t.Fatalf("고친 요청 rc=%d finish %d:\n%s", code, cnt.hits["/finish"], o)
	}
}

// 작업자의 후속이 JSON 이 아니어도 보고를 잃지 않는다: 복구 파일이 남고 followups 는 그 글 그대로의 JSON 문자열이라, 다시 태우기는
// 「배열이 아니다」로 거절해 고치게 한다.
func TestWorkerCloseBrokenFollowupsKeepsText(t *testing.T) {
	h := newHarness(t)
	repo := fdRepo(t, true)
	const item = "wc-broken"
	h.addItem(item)
	tu := h.launch(repo, "fd:"+item+" 하라")
	const broken = `[{"title":"끊긴 후속",]`
	msg := "보고\nFD_FINISH " + item + " done\n무엇을 했나: 고침\nFD_FOLLOWUPS " + broken + "\nFD_END\n"
	_, out := h.run(closePayload(t, repo, "agent-brk12345", tu, msg), "hook", "worker-close")
	sm := systemMessageOf(t, out)
	if !strings.Contains(sm, "fd hook worker-replay ") {
		t.Fatalf("복구 파일이 안 남았다: %s", sm)
	}
	w, _ := readReplay(t, replayPath(t, h))
	var s string
	if err := json.Unmarshal(w.Followups, &s); err != nil || s != broken {
		t.Fatalf("followups 가 원문 글이 아니다: %v %s", err, w.Followups)
	}
}

// 다시 태우기는 묶음과 지금 환경이 같을 때만 쓴다: 다른 프로젝트 · 다른 서버 자격 · 다른 fd 세션 · 복구 폴더 밖 파일 · 넓은 권한 · 링크 ·
// 묶음 없음 - 어느 것이든 pick · label · finish 를 하나도 보내지 않는다(종료 2).
func TestWorkerReplayBindingRefusesBeforeAnyWrite(t *testing.T) {
	h, cnt := countingHarness(t)
	repo := fdRepo(t, true)
	rejectOne(t, h, repo, "wc-bind", "agent-bind1234")
	replay := replayPath(t, h)
	w, _ := readReplay(t, replay)
	w.Followups = nil // 고친 요청이라 묶음만 막는다
	writeReplay(t, replay, w)
	with := func(k, v string) map[string]string {
		env := map[string]string{}
		for a, b := range h.env {
			env[a] = b
		}
		env[k] = v
		return env
	}
	outside := filepath.Join(t.TempDir(), filepath.Base(replay))
	for _, suf := range []string{".replay.json", ".bind.json"} {
		raw, _ := os.ReadFile(strings.TrimSuffix(replay, ".replay.json") + suf)
		if err := os.WriteFile(strings.TrimSuffix(outside, ".replay.json")+suf, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Dir(replay)
	link := filepath.Join(dir, "0-link.replay.json")
	if err := os.Symlink(replay, link); err != nil {
		t.Fatal(err)
	}
	bindLess := filepath.Join(dir, "0-nobind.replay.json")
	raw, _ := os.ReadFile(replay)
	if err := os.WriteFile(bindLess, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	// 고칠 때 칸 이름을 틀리면(close_reasn) 조용히 버리지 않고 거절한다.
	typo := filepath.Join(dir, "0-typo.replay.json")
	braw, _ := os.ReadFile(strings.TrimSuffix(replay, ".replay.json") + ".bind.json")
	if err := os.WriteFile(typo, []byte(strings.Replace(string(raw), "{", `{"close_reasn": "x",`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(strings.TrimSuffix(typo, ".replay.json")+".bind.json", braw, 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		env  map[string]string
		path string
		want string
	}{
		{"다른 프로젝트", with("FD_PROJECT", "남의-프로젝트"), replay, "프로젝트"},
		{"다른 자격", with("FD_TOKEN", "다른-토큰-값"), replay, "서버 · 자격"},
		{"다른 서버", with("FD_URL", "http://127.0.0.1:1"), replay, "서버 · 자격"},
		{"요청 키 오타", h.env, typo, "요청을 해석"},
		{"다른 fd 세션", with("FD_SESSION", "s-다른-세션"), replay, "fd 세션"},
		{"폴더 밖", h.env, outside, "복구 폴더"},
		{"링크", h.env, link, "정규 파일"},
		{"묶음 없음", h.env, bindLess, "묶음 파일"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cnt.reset()
			code, o := h.runEnv(c.env, "", "hook", "worker-replay", c.path)
			if code != 2 || !strings.Contains(o, "다시 보내지 않았다") || !strings.Contains(o, c.want) || cnt.total() != 0 {
				t.Fatalf("rc=%d 쓰기 POST %v:\n%s", code, cnt.hits, o)
			}
		})
	}
	t.Run("넓은 권한", func(t *testing.T) {
		cnt.reset()
		if err := os.Chmod(replay, 0o644); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(replay, 0o600)
		code, o := h.run("", "hook", "worker-replay", replay)
		if code != 2 || !strings.Contains(o, "0600") || cnt.total() != 0 {
			t.Fatalf("rc=%d POST %d:\n%s", code, cnt.total(), o)
		}
	})
	// 대조: 같은 파일을 같은 환경에서 부르면 보낸다.
	cnt.reset()
	if code, o := h.run("", "hook", "worker-replay", replay); code != 0 || cnt.hits["/finish"] != 1 {
		t.Fatalf("대조 rc=%d:\n%s", code, o)
	}
}

// 결과 모름(서버는 닫았는데 응답을 잃음)이었던 요청은 그대로 다시 보낸다 - 같은 요청 바이트 = 같은 키라 첫 성공이 재생돼 「완료」다.
func TestWorkerReplayUnknownOutcomeReplaysFirstSuccess(t *testing.T) {
	h := newHarness(t)
	var lose atomic.Bool
	h.down()
	h.wrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if lose.Load() && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/finish") {
				next.ServeHTTP(newDiscardWriter(), r) // 서버는 처리했다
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
	h.addItem("wc-lost")
	tu := h.launch(repo, "fd:wc-lost 하라")
	lose.Store(true)
	_, out := h.run(closePayload(t, repo, "agent-lost1234", tu, "FD_FINISH wc-lost\n본문\nFD_END\n"), "hook", "worker-close")
	sm := systemMessageOf(t, out)
	mustContain(t, "결과 줄", sm, "결과 모름", "그대로 다시")
	if h.item("wc-lost").State != model.ItemDone {
		t.Fatalf("전제: 서버는 닫았어야 한다: %s", h.item("wc-lost").State)
	}
	lose.Store(false)
	code, o := h.run("", "hook", "worker-replay", replayPath(t, h))
	if code != 0 || !strings.Contains(o, "wc-lost: finish done 완료") {
		t.Fatalf("rc=%d:\n%s", code, o)
	}
	if n := len(h.judgments(model.JudgmentHandoff)); n != 1 {
		t.Fatalf("판단 %d", n)
	}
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

// 훅이 running 을 뗀 뒤 다른 세션이 그 카드를 다시 띄우면(running · dispatched_by 를 새로 씀) 확정 거절이어도 되달지 않는다 - 새로 띄운 세션이
// 남는다.
func TestWorkerCloseDoesNotRestoreOverNewDispatch(t *testing.T) {
	h := newHarness(t)
	var redispatch atomic.Bool
	var other atomic.Value
	h.down()
	h.wrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/finish") && redispatch.CompareAndSwap(true, false) {
				env := map[string]string{}
				for k, v := range h.env {
					env[k] = v
				}
				env[claudeSessionEnv] = "cc-other-session" // 다른 대화의 창이다
				code, o := h.runEnv(env, "", "label", "wc-re", "--add", "status:running", "--cc-session", "cc-other-session")
				if code != 0 {
					t.Errorf("다른 세션의 띄우기 rc=%d:\n%s", code, o)
				}
				other.Store(h.dispatchedBy("wc-re"))
			}
			next.ServeHTTP(w, r)
		})
	}
	h.up()
	repo := fdRepo(t, true)
	h.addItem("wc-re")
	tu := h.launch(repo, "fd:wc-re 하라")
	before := h.dispatchedBy("wc-re")
	redispatch.Store(true)
	msg := "FD_FINISH wc-re\n본문\nFD_FOLLOWUPS [{\"id\":\"wc-re-a\",\"title\":\"t\",\"body\":" + handDecisionJSON + ",\"blocks\":\"owner\"}]\nFD_END\n"
	_, out := h.run(closePayload(t, repo, "agent-re123456", tu, msg), "hook", "worker-close")
	sm := systemMessageOf(t, out)
	newBy, _ := other.Load().(string)
	if newBy == "" || newBy == before {
		t.Fatalf("전제: 다른 세션이 띄웠어야 한다 %q→%q", before, newBy)
	}
	if !strings.Contains(sm, "그 사이 다시 띄워져") || strings.Contains(sm, "되담") || h.dispatchedBy("wc-re") != newBy {
		t.Fatalf("새 띄우기를 덮었다: %s dispatched_by=%q(새 %q)", sm, h.dispatchedBy("wc-re"), newBy)
	}
}

// 다른 세션이 그 카드를 쥐고 있으면(이 세션의 pick 실패) 되달지 않는다.
func TestWorkerCloseDoesNotRestoreOnOthersClaim(t *testing.T) {
	h := newHarness(t)
	repo := fdRepo(t, true)
	h.addItem("wc-cl")
	tu := h.launch(repo, "fd:wc-cl 하라")
	before := h.dispatchedBy("wc-cl")
	env := map[string]string{}
	for k, v := range h.env {
		env[k] = v
	}
	env[claudeSessionEnv] = "cc-other-claim" // 다른 대화의 창이다
	if code, o := h.runEnv(env, "", "pick", "wc-cl", "--cc-session", "cc-other-claim"); code != 0 {
		t.Fatalf("전제 pick rc=%d:\n%s", code, o)
	}
	_, out := h.run(closePayload(t, repo, "agent-cl123456", tu, "FD_FINISH wc-cl\n본문\nFD_END\n"), "hook", "worker-close")
	sm := systemMessageOf(t, out)
	if !strings.Contains(sm, "finish done 실패") || !strings.Contains(sm, "이 세션이 쥔 카드가 아니라") || strings.Contains(sm, "되담") ||
		h.dispatchedBy("wc-cl") != before {
		t.Fatalf("남이 쥔 카드에 되달았다: %s dispatched_by %q→%q", sm, before, h.dispatchedBy("wc-cl"))
	}
}

// finish 결과를 모르면(응답을 잃음) 꼬리표를 건드리지 않고 그렇게 알린다. 복구 파일은 한 벌 남는다.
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
	if _, names := recoveryFiles(t, h); len(names) != 3 {
		t.Fatalf("복구 파일 %v", names)
	}
}

// 후속 객체의 칸 키 오타(최상위 · decision · lines 안)는 조용히 버려지지 않는다: 훅은 그 보고를 거절 · 복구 길로 보내고(부모 열림 · 후속 0),
// CLI 는 보내기 전에 2 로 끝낸다.
func TestFollowupKeyTyposAreRefused(t *testing.T) {
	h, cnt := countingHarness(t)
	repo := fdRepo(t, true)
	dec := mustJSON(t, sampleDecision())
	for i, fu := range []string{
		`{"id":"ty0-ask","title":"고르기","decision":` + dec + `,"lines":{"humans":["보드에서 고른다"]}}`,
		`{"id":"ty1-ask","title":"고르기2","body":"설명","blocks":"owner","decisions":` + dec + `}`,
		`{"title":"카드 까닭 없는 오타","body":"설명","Decision":` + dec + `}`,
	} {
		item := "ty" + string(rune('0'+i))
		h.addItem(item)
		tu := h.launch(repo, "fd:"+item+" 하라")
		_, out := h.run(closePayload(t, repo, "agent-ty"+item+"12345", tu, "FD_FINISH "+item+"\n본문\nFD_FOLLOWUPS ["+fu+"]\nFD_END\n"),
			"hook", "worker-close")
		sm := systemMessageOf(t, out)
		if !strings.Contains(sm, item+": finish done 실패") || !strings.Contains(sm, "fd hook worker-replay") {
			t.Fatalf("%s: 오타 후속이 지나갔다: %s", item, sm)
		}
		if st := h.item(item).State; st == model.ItemDone {
			t.Fatalf("%s 가 닫혔다", item)
		}
	}
	var n int
	if err := h.st.DB().QueryRow(`SELECT count(*) FROM item WHERE id LIKE 'ty_-%'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("후속 %d %v", n, err)
	}
	// CLI: 오타는 2, 옛 키 blocks 는 받는다.
	h.addItem("cli-ty")
	if code, o := h.run("", "pick", "cli-ty"); code != 0 {
		t.Fatalf("pick rc=%d:\n%s", code, o)
	}
	cnt.reset()
	code, o := h.run("판단", "finish", "cli-ty", "--body", "-", "--followups", `[{"id":"cli-ty-a","title":"t","decisions":`+dec+`}]`)
	if code != 2 || !strings.Contains(o, "decisions") || cnt.hits["/finish"]+cnt.hits["/finish/card"] != 0 || h.item("cli-ty").State != model.ItemClaimed {
		t.Fatalf("CLI 오타 rc=%d finish %v:\n%s", code, cnt.hits, o)
	}
	if code, o := h.run("판단", "finish", "cli-ty", "--body", "-", "--followups", `[{"id":"cli-ty-a","title":"t","body":"b","blocks":"owner"}]`); code != 0 {
		t.Fatalf("옛 키 blocks rc=%d:\n%s", code, o)
	}
}

// 첨부가 있는 보고가 거절되면 복구 요청은 첨부를 바꾼 뒤 실제로 보낸 바이트다(로컬 경로 없음): 작업자 임시 파일이 사라진 뒤 후속만 고쳐
// 다시 태워도 같은 첨부로 닫힌다.
func TestWorkerReplayKeepsSentAttachmentRefs(t *testing.T) {
	r := newAttRig(t)
	repo := fdRepo(t, true)
	r.h.addItem("att-rj")
	tu := r.h.launch(repo, "fd:att-rj 하라")
	img := pngBytes(2700, 5)
	p := r.file(t, r.root, "rj.png", img)
	msg := "FD_FINISH att-rj\n무엇을 했나\n그림: " + p + "\n" +
		`FD_FOLLOWUPS [{"id":"att-rj-ask","title":"고르기","body":` + handDecisionJSON + `,"blocks":"owner"}]` + "\nFD_END\n"
	_, out := r.h.run(closePayload(t, repo, "agent-attrj1234", tu, msg), "hook", "worker-close")
	if sm := systemMessageOf(t, out); !strings.Contains(sm, "att-rj: finish done 실패") {
		t.Fatalf("전제: %s", sm)
	}
	replay := replayPath(t, r.h)
	w, _ := readReplay(t, replay)
	ref := "att:sha256:" + shaOf(img)
	if !strings.Contains(w.Body, ref) || strings.Contains(w.Body, p) {
		t.Fatalf("복구 요청 본문이 보낸 바이트가 아니다:\n%s", w.Body)
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	w.Followups = json.RawMessage(`[{"id":"att-rj-ask","title":"고르기","decision":` + mustJSON(t, sampleDecision()) + `}]`)
	writeReplay(t, replay, w)
	if code, o := r.h.run("", "hook", "worker-replay", replay); code != 0 {
		t.Fatalf("worker-replay rc=%d:\n%s", code, o)
	}
	if j := r.h.finishJudgment("att-rj"); !strings.Contains(j, ref) {
		t.Fatalf("판단 본문에 첨부 참조가 없다:\n%s", j)
	}
	r.assertNoLocalPaths(t)
}

func TestSplitWorkerFollowupsDecisionAndLines(t *testing.T) {
	raw := `[{"id":"d","title":"고르기","decision":{"question":"q"}}, {"title":"확인","body":"b","lines":{"human":["보드에서 본다"],"commit":[]}}, {"title":"x","lines":{"bogus":1}}, {"title":"오타","decisions":{}}]`
	cards, deferred := SplitWorkerFollowups("it", raw, false)
	var got []map[string]any
	if err := json.Unmarshal([]byte(cards), &got); err != nil || len(got) != 2 || got[0]["id"] != "d" || got[0]["decision"] == nil ||
		got[1]["title"] != "오타" || got[1]["id"] != "it-fu2" {
		t.Fatalf("decision · 모르는 키 후속이 카드 쪽으로 안 갔다: %s %v", cards, err)
	}
	if len(deferred) != 2 || deferred[0] != "확인: b\n사람: 보드에서 본다" || !strings.Contains(deferred[1], `lines: {"bogus":1}`) {
		t.Fatalf("lines 만 있는 미룬 후속: %q", deferred)
	}
}

// followupKnownKeys 는 followupReq 의 JSON 칸 이름과 같다(한쪽만 고치면 새 칸이 오타로 거절되거나 오타가 미룬 줄로 사라진다).
func TestFollowupKnownKeysMatchWire(t *testing.T) {
	var tags []string
	rt := reflect.TypeOf(followupReq{})
	for i := 0; i < rt.NumField(); i++ {
		tags = append(tags, strings.Split(rt.Field(i).Tag.Get("json"), ",")[0])
	}
	if !slices.Equal(slices.Sorted(slices.Values(tags)), slices.Sorted(slices.Values(followupKnownKeys))) {
		t.Fatalf("followupReq %v / followupKnownKeys %v", tags, followupKnownKeys)
	}
}

func TestParseFollowupsStrict(t *testing.T) {
	for _, c := range []struct {
		raw string
		ok  bool
	}{
		{`[{"id":"a","title":"t","body":"b"}]`, true},
		{`[{"id":"a","title":"t","body":"b","blocks":"owner"}]`, true},
		{`[{"id":"a","title":"t","decisions":{}}]`, false},
		{`[{"id":"a","title":"t","decision":{"question":"q","bogus":1}}]`, false},
		{`[{"id":"a","title":"t","lines":{"humans":["x"]}}]`, false},
		{`[{"id":"a","title":"t"}] []`, false},
	} {
		if _, err := parseFollowups(c.raw); (err == nil) != c.ok {
			t.Errorf("%s: err=%v", c.raw, err)
		}
	}
}

func TestWorkerRecoveryBaseHidesID(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("x", 9*3600))
	b := workerRecoveryBase("a/b", at, "0a1b2c3d")
	if strings.Contains(b, "a/b") || strings.Contains(b, "/") || !regexp.MustCompile(`^[0-9a-f]{12}-20260101T180405Z-0a1b2c3d$`).MatchString(b) {
		t.Fatalf("밑이름 %q", b)
	}
}

// 같은 초 · 같은 항목의 두 거절은 두 벌로 남는다(앞 벌을 지키고 뒷 보고도 잃지 않는다). 30일 지난 벌은 새로 남길 때 걷히고, fd doctor 가
// 남은 벌 수를 낸다.
func TestWorkerRecoverySameSecondSweepAndDoctor(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{"HOME": home}
	a := newApp(envOf(env), quietLogger(), "", nil)
	fixed := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return fixed }
	dir := workerRecoveryDirPath(envOf(env))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, "aaaaaaaaaaaa-20260101T000000Z-00000000.replay.json")
	keep := filepath.Join(dir, "남의-파일.txt")
	for _, f := range []string{old, keep} {
		if err := os.WriteFile(f, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(f, fixed.Add(-31*24*time.Hour), fixed.Add(-31*24*time.Hour))
	}
	b := workerBind{Item: "x"}
	p1, err1 := a.saveWorkerRecovery("보고 1", workerFinish{Outcome: "done", Body: "1"}, b)
	p2, err2 := a.saveWorkerRecovery("보고 2", workerFinish{Outcome: "done", Body: "2"}, b)
	if err1 != nil || err2 != nil || p1 == p2 {
		t.Fatalf("같은 초 두 벌: %v %v %q %q", err1, err2, p1, p2)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("30일 지난 벌이 남았다: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("복구 꼴이 아닌 파일을 지웠다: %v", err)
	}
	if n := workerRecoveryCount(envOf(env)); n != 2 {
		t.Fatalf("남은 벌 %d", n)
	}
}

// worker-replay 는 사람 명령이다: 도움말 · fd --help 에 있고 인자 없으면 2.
func TestWorkerReplayHelp(t *testing.T) {
	var out, errb strings.Builder
	if code := run([]string{"hook", "worker-replay"}, envOf(map[string]string{"HOME": t.TempDir()}), strings.NewReader(""), &out, &errb); code != 2 ||
		!strings.Contains(out.String(), "fd hook worker-replay") {
		t.Fatalf("rc=%d:\n%s", code, out.String())
	}
	if !strings.Contains(usage, "fd hook worker-replay") {
		t.Fatal("fd --help 에 worker-replay 가 없다")
	}
}
