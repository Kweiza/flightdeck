//go:build unix

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/api"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
)

// 채팅 답의 UPS 몫(chat_turn.go · turnrec.go)과 정산 자식(settle.go · delivery.go)을 가짜 서버로 잰다. 시험 서버는 이름 있는 항목(main)이고
// 훅은 사람 손 「예」(ATTENDED=1) · claude 하네스로 돈다.

const chatCC = "cc-chat-1"

var chatOptions = []string{"A안: 빠른 길로 간다", "B안: 느린 길로 간다"}

type rigReq struct {
	method, path, key string
	body              []byte
	reporter          string // 보낸 실행의 대화 머리(api.ReporterCCHeader)
}

type chatRig struct {
	t           *testing.T
	srv         *httptest.Server
	mu          sync.Mutex
	reqs        []rigReq
	hz          string
	notices     string
	actStatus   int
	hzGate      chan struct{} // 있으면 /healthz 가 닫힐 때까지 선다
	hzHit       chan struct{}
	state       string
	home        string
	cwd         string
	spawned     [][]string
	attended    string
	deliveries  string
	cards       map[string]bool          // 있는 카드 id(같은 id 는 409 duplicate)
	cardBody    map[string]string        // 카드 본문(결정 칸으로 지은 것 - 카드 읽기가 낸다)
	cardClosed  map[string]bool          // 닫힌 카드
	noticesQ    []string                 // 있으면 /notices 가 앞에서부터 하나씩 이 본문으로 답한다(빈 글은 503, 다 쓰면 notices)
	transcript  string                   // 있으면 UPS · Stop 페이로드의 transcript_path
	actQueue    []int                    // 있으면 /act 가 앞에서부터 하나씩 이 상태로 답한다(다 쓰면 actStatus)
	actCode     string                   // /act 거절 본문의 코드(비면 human_act_forbidden)
	actOutcome  string                   // 받아들인 /act 의 결과(비면 chosen - 보드가 먼저 고른 카드면 서버는 conflict)
	viewStatus  int                      // 0 이 아니면 카드 읽기(GET /items/{id})가 이 상태로 거절한다
	viewRev     int                      // 카드 읽기가 내는 개정(0 이면 4)
	sessStatus  int                      // 0 이 아니면 세션 열기(POST /sessions)가 이 상태로 거절한다
	gates       map[string]chan struct{} // "메서드 경로꼬리" → 그 요청이 닫힐 때까지 선다(기록은 먼저 - 출시 관문 시험의 중단 끼움)
	gateHit     chan string              // 선 요청의 "메서드 경로꼬리"
	cardKeys    map[string]string        // 카드 열기의 멱등 키 → 처음 연 id(같은 키는 재생 - 실제 서버의 Idempotency-Replayed 와 같다)
	actKeys     map[string]string        // /act 의 멱등 키 → 처음 받은 본문(같은 키 · 같은 바이트는 재생, 다른 바이트는 409 idempotency_conflict)
	actWrites   int                      // 재생이 아닌 /act 처리 수(같은 키 재시도는 세지 않는다 - 서버가 「한 번 적힘」으로 보는 수)
	forCC       string                   // notices asks 의 for_cc(비면 ok)
	markQueue   []string                 // 있으면 대화 표지 요청(/signals 의 mark)이 앞에서부터 하나씩 「상태 코드」로 답한다(다 쓰면 202)
	delStatus   int                      // 0 이 아니면 전달 보고가 이 상태로 거절한다(코드 delCode). 0 이면 본문의 session_id 가 그 session_cc 의 rigSession 이 아닐 때 403
	delCode     string
	autoOpen    bool                           // 참이면 notices 의 열린 물음에 카드 열기로 연 카드(닫히지 않은 것)를 연 순서로 더한다
	openMark    int                            // 0 이 아니면 autoOpen 카드의 asked_mark(넘김 · 이동으로 세대가 바뀐 꼴 - 기본 20)
	openTurn    int                            // 0 이 아니면 autoOpen 카드의 view.turn(다시 묻기로 차례가 바뀐 꼴 - 기본 11)
	opened      []string                       // 카드 열기로 새로 연 id(연 순서)
	openedDec   map[string]board.DecisionInput // 새로 연 카드의 결정 칸
	openedTitle map[string]string              // 새로 연 카드의 제목
	openedFree  map[string]string              // 새로 연 카드의 자유 본문(결정 칸 앞 - 질문 도구의 「여럿 고름」 줄)
	finishes    []string                       // 닫은(POST /items/{id}/finish 가 받아들인) 카드 id(받은 순서)
	chosen      map[string]bool                // 고른 /act 가 받아들여진 카드 - 그 카드의 닫기는 실제 서버처럼 409 already_chosen
	pickCloses  bool                           // 참이면 고른 /act 가 실제 서버처럼 카드를 닫는다(cardClosed - autoOpen 의 열린 물음에서 빠진다)
	cands       map[string]string              // 후보 /act 가 받아들여진 카드 → 그 후보 토큰(autoOpen 의 열린 물음에 candidate 로 싣는다 - 닫기는 거절하지 않는다: 클라이언트의 거르기를 잰다)
}

// rigSession 은 가짜 서버가 대화 cc 에 내는 세션 행 id 다 - 대화마다 다르다(이 대화 chatCC 는 S1). /act 는 본문의 session 이 그 session_cc 에
// 낸 id 일 때만 받는다(증명 - 다른 대화의 훑기가 제 세션으로 남의 답을 보내면 403).
func rigSession(cc string) string {
	if cc == chatCC {
		return "S1"
	}
	return "S-" + cc
}

func newChatRig(t *testing.T) *chatRig {
	r := &chatRig{t: t, state: t.TempDir(), home: t.TempDir(), cwd: t.TempDir(), actStatus: http.StatusOK, attended: "1",
		hz: `{"ok":true,"asks":true,"act_binding":true,"deliveries":true,"chat_answers":true,"act_ask_hash":true}`, deliveries: `[]`, hzHit: make(chan struct{}, 8)}
	r.srv = httptest.NewServer(http.HandlerFunc(r.serve))
	t.Cleanup(r.srv.Close)
	if err := SaveConfig(filepath.Join(r.state, "config.json"), Config{Servers: []ServerEntry{{Name: agentTestServer, URL: r.srv.URL}}}); err != nil {
		t.Fatal(err)
	}
	r.setOpen(`[` + askCardJSON("q1") + `]`)
	return r
}

func askCardJSON(item string) string {
	opts, _ := json.Marshal(chatOptions)
	return fmt.Sprintf(`{"project":"testproj","item":%q,"title":"고를 것","asked_turn":10,"asked_mark":20,"opts_hash":%q,"ask_hash":"ah-%s",`+
		`"options":%s,"recommend":%q,"view":{"rev":3,"column":"owner","human_state":"todo","turn":11}}`, item, judge.OptsHash(chatOptions), item, opts,
		chatOptions[0])
}

// setCard 는 원장에 이미 있는 카드 하나를 둔다(결정 칸으로 지은 본문 · 닫힘).
func (r *chatRig) setCard(id string, in board.DecisionInput, closed bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cards == nil {
		r.cards = map[string]bool{}
	}
	r.cards[id] = true
	r.setCardLocked(id, board.Compose("", board.CardFields{Decision: &in}), closed)
}

func (r *chatRig) setCardLocked(id, body string, closed bool) {
	if r.cardBody == nil {
		r.cardBody, r.cardClosed = map[string]string{}, map[string]bool{}
	}
	r.cardBody[id], r.cardClosed[id] = body, closed
}

// askCardOf 는 결정 칸 in 으로 지은 카드(제목 「고를 것」)의 물음 스냅숏 한 줄이다(보기 · 지문 · 추천이 서버가 지을 값과 같다).
func askCardOf(item string, in board.DecisionInput) string {
	return askCardTitled(item, "고를 것", in)
}

// askCardTitled 는 제목이 title 인 결정 칸 in 카드의 물음 스냅숏 한 줄이다 - 물음 지문(ask_hash)은 서버처럼 제목 · 지은 본문으로 잰다.
func askCardTitled(item, title string, in board.DecisionInput) string {
	return askCardComposed(item, title, "", in)
}

// askCardComposed 는 자유 본문 free 까지 서버처럼 지은(Compose(free, 결정 칸)) 카드의 물음 스냅숏 한 줄이다.
func askCardComposed(item, title, free string, in board.DecisionInput) string {
	body := board.Compose(free, board.CardFields{Decision: &in})
	opts := board.DecisionChoices(in)
	rec := ""
	for _, o := range opts {
		if strings.HasSuffix(o, board.RecommendMark) {
			rec = o
		}
	}
	b, _ := json.Marshal(opts)
	return fmt.Sprintf(`{"project":"testproj","item":%q,"title":%q,"asked_turn":10,"asked_mark":20,"opts_hash":%q,"ask_hash":%q,"options":%s,`+
		`"recommend":%q,"view":{"rev":3,"column":"owner","human_state":"todo","turn":11}}`, item, title, judge.OptsHash(opts),
		board.AskHash(title, body, board.ChoicesOf(body)), b, rec)
}

// endpoint 는 이 rig 의 훅이 접수에 적는 서버 · 토큰 지문이다(설정의 서버 항목 주소, 토큰 없음).
func (r *chatRig) endpoint() string { return endpointPrint(Endpoint{URL: r.srv.URL}) }

func (r *chatRig) setOpen(open string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.notices = `{"notes":[],"asks":{"for_cc":"FORCC","open":` + open + `,"queue_takeable":[],"recent_chosen":[],"deliveries":DELIV}}`
}

func (r *chatRig) serve(w http.ResponseWriter, q *http.Request) {
	body, _ := io.ReadAll(q.Body)
	r.mu.Lock()
	r.reqs = append(r.reqs, rigReq{q.Method, q.URL.Path, q.Header.Get("Idempotency-Key"), body, q.Header.Get(api.ReporterCCHeader)})
	forCC := r.forCC
	if forCC == "" {
		forCC = "ok"
	}
	hz, notices, st, gate := r.hz, strings.Replace(strings.Replace(r.notices, "DELIV", r.deliveries, 1), "FORCC", forCC, 1), r.actStatus, r.hzGate
	if q.URL.Path == "/api/v1/notices" && len(r.noticesQ) > 0 {
		notices, r.noticesQ = r.noticesQ[0], r.noticesQ[1:]
	}
	if q.URL.Path == "/api/v1/notices" && r.autoOpen && notices != "" {
		var extra []string
		for i, id := range r.opened {
			if !r.cardClosed[id] {
				// 물은 차례는 연 순서다(원장의 진입 기록 id 처럼 - 손으로 실은 앞 카드의 10 보다 뒤). 대체는 이 순서로 앞 카드만 닫는다.
				card := strings.Replace(askCardComposed(id, r.openedTitle[id], r.openedFree[id], r.openedDec[id]), `"asked_turn":10,`,
					`"asked_turn":`+strconv.Itoa(100+i)+`,`, 1)
				if tok := r.cands[id]; tok != "" {
					card = withCandidate(card, tok)
				}
				if r.openMark != 0 {
					card = strings.Replace(card, `"asked_mark":20,`, `"asked_mark":`+strconv.Itoa(r.openMark)+`,`, 1)
				}
				if r.openTurn != 0 {
					card = strings.Replace(card, `"turn":11}`, `"turn":`+strconv.Itoa(r.openTurn)+`}`, 1)
				}
				extra = append(extra, card)
			}
		}
		if len(extra) > 0 {
			sep := ","
			if strings.Contains(notices, `"open":[]`) {
				sep = ""
			}
			notices = strings.Replace(notices, `"open":[`, `"open":[`+strings.Join(extra, ",")+sep, 1)
		}
	}
	if strings.HasSuffix(q.URL.Path, "/act") && len(r.actQueue) > 0 {
		st, r.actQueue = r.actQueue[0], r.actQueue[1:]
	}
	markAns := ""
	if strings.HasSuffix(q.URL.Path, "/signals") && bytes.Contains(body, []byte(`"mark"`)) && len(r.markQueue) > 0 {
		markAns, r.markQueue = r.markQueue[0], r.markQueue[1:]
	}
	code, vst, vrev, sst, outcome := r.actCode, r.viewStatus, r.viewRev, r.sessStatus, r.actOutcome
	var hold chan struct{}
	holdKey := ""
	for k, g := range r.gates {
		if m, suf, _ := strings.Cut(k, " "); m == q.Method && strings.HasSuffix(q.URL.Path, suf) {
			hold, holdKey = g, k
		}
	}
	r.mu.Unlock()
	if hold != nil {
		select {
		case r.gateHit <- holdKey:
		default:
		}
		<-hold
	}
	if code == "" {
		code = "human_act_forbidden"
	}
	if vrev == 0 {
		vrev = 4
	}
	w.Header().Set("Content-Type", "application/json")
	switch p := q.URL.Path; {
	case p == "/healthz":
		select { // 받는 쪽이 없는 시험에서 묶이지 않게(버퍼가 차면 버린다)
		case r.hzHit <- struct{}{}:
		default:
		}
		if gate != nil {
			<-gate
		}
		fmt.Fprint(w, hz)
	case p == "/api/v1/sessions" && sst != 0:
		w.WriteHeader(sst)
		fmt.Fprint(w, `{"error":{"code":"unavailable","message":"x"}}`)
	case p == "/api/v1/sessions":
		var in struct {
			CC string `json:"cc_session_id"`
		}
		_ = json.Unmarshal(body, &in)
		if in.CC == "" {
			in.CC = chatCC
		}
		fmt.Fprintf(w, `{"session":{"id":%q,"cc_session_id":%q},"created":false,"project":{"id":"testproj"}}`, rigSession(in.CC), in.CC)
	case strings.HasSuffix(p, "/signals") && markAns != "":
		mst, mcode, _ := strings.Cut(markAns, " ")
		n, _ := strconv.Atoi(mst)
		w.WriteHeader(n)
		fmt.Fprintf(w, `{"error":{"code":%q,"message":"x"}}`, mcode)
	case strings.HasSuffix(p, "/signals"):
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, `{}`)
	case p == "/api/v1/notices":
		if notices == "" {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"error":{"code":"unavailable","message":"x"}}`)
			return
		}
		fmt.Fprint(w, notices)
	case strings.HasSuffix(p, "/act"):
		var in struct {
			Session   string `json:"session"`
			SessionCC string `json:"session_cc"`
			Action    string `json:"action"`
			Candidate string `json:"candidate"`
		}
		_ = json.Unmarshal(body, &in)
		key := q.Header.Get("Idempotency-Key")
		r.mu.Lock()
		first, seen := r.actKeys[key]
		switch {
		case in.SessionCC != "" && in.Session != rigSession(in.SessionCC):
			st, code = http.StatusForbidden, "human_act_forbidden" // 증명이 안 선다(다른 대화의 세션)
		case seen && key != "" && first != string(body):
			st, code = http.StatusConflict, "idempotency_conflict"
		case seen && key != "" && st == http.StatusOK:
			w.Header().Set("Idempotency-Replayed", "true")
		case st == http.StatusOK:
			if r.actKeys == nil {
				r.actKeys = map[string]string{}
			}
			if key != "" {
				r.actKeys[key] = string(body)
			}
			r.actWrites++
			if r.chosen == nil {
				r.chosen = map[string]bool{}
			}
			item := strings.TrimSuffix(strings.TrimPrefix(q.URL.Path, "/api/v1/items/"), "/act")
			switch in.Action {
			case board.ActChoose:
				r.chosen[item] = true
				if r.pickCloses {
					if r.cardClosed == nil {
						r.cardBody, r.cardClosed = map[string]string{}, map[string]bool{}
					}
					r.cardClosed[item] = true
				}
			case board.ActCandidate:
				if r.cands == nil {
					r.cands = map[string]string{}
				}
				r.cands[item] = in.Candidate
			}
		}
		r.mu.Unlock()
		w.WriteHeader(st)
		if outcome == "" {
			outcome = "chosen"
		}
		if st == http.StatusOK {
			fmt.Fprintf(w, `{"action":"choose","outcome":%q}`, outcome)
		} else {
			fmt.Fprintf(w, `{"error":{"code":%q,"message":"x"}}`, code)
		}
	case p == "/api/v1/items/card":
		var in struct {
			ID       string               `json:"id"`
			Title    string               `json:"title"`
			Body     string               `json:"body"`
			Decision *board.DecisionInput `json:"decision"`
		}
		_ = json.Unmarshal(body, &in)
		r.mu.Lock()
		if first, ok := r.cardKeys[q.Header.Get("Idempotency-Key")]; ok {
			r.mu.Unlock()
			w.Header().Set("Idempotency-Replayed", "true")
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `{"item":{"id":%q}}`, first)
			return
		}
		dup := r.cards[in.ID]
		if r.cards == nil {
			r.cards = map[string]bool{}
		}
		r.cards[in.ID] = true
		if !dup && in.Decision != nil {
			r.setCardLocked(in.ID, board.Compose(in.Body, board.CardFields{Decision: in.Decision}), false)
		}
		if !dup {
			if r.cardKeys == nil {
				r.cardKeys, r.openedDec, r.openedTitle, r.openedFree = map[string]string{}, map[string]board.DecisionInput{}, map[string]string{}, map[string]string{}
			}
			r.openedTitle[in.ID], r.openedFree[in.ID] = in.Title, in.Body
			r.cardKeys[q.Header.Get("Idempotency-Key")] = in.ID
			r.opened = append(r.opened, in.ID)
			if in.Decision != nil {
				r.openedDec[in.ID] = *in.Decision
			}
		}
		r.mu.Unlock()
		if dup {
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"error":{"code":"duplicate","message":"x"}}`)
			return
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"item":{"id":%q}}`, in.ID)
	case strings.HasSuffix(p, "/prescriptions"):
		fmt.Fprint(w, `{"shown":[],"folded":0}`)
	case strings.HasPrefix(p, "/api/v1/deliveries/"):
		var in deliveryReport
		_ = json.Unmarshal(body, &in)
		r.mu.Lock()
		dst, dcode := r.delStatus, r.delCode
		r.mu.Unlock()
		if dst == 0 && in.SessionID != rigSession(in.SessionCC) {
			dst, dcode = http.StatusForbidden, "delivery_forbidden" // 증명이 안 선다(그 대화의 지금 세션 행이 아니다 - /clear 뒤 resume)
		}
		if dst != 0 {
			w.WriteHeader(dst)
			fmt.Fprintf(w, `{"error":{"code":%q,"message":"x"}}`, dcode)
			return
		}
		fmt.Fprint(w, `{"delivery":{"id":"x","state":"emitted"},"unchanged":false}`)
	case q.Method == http.MethodPost && strings.HasPrefix(p, "/api/v1/items/") && strings.HasSuffix(p, "/finish"):
		id := strings.TrimSuffix(strings.TrimPrefix(p, "/api/v1/items/"), "/finish")
		r.mu.Lock()
		if r.chosen[id] {
			r.mu.Unlock()
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"error":{"code":"already_chosen","message":"x"}}`)
			return
		}
		r.finishes = append(r.finishes, id)
		if r.cardClosed == nil {
			r.cardBody, r.cardClosed = map[string]string{}, map[string]bool{}
		}
		r.cardClosed[id] = true
		r.mu.Unlock()
		fmt.Fprint(w, `{"item_id":"x"}`)
	case strings.HasPrefix(p, "/api/v1/items/"):
		if vst != 0 {
			w.WriteHeader(vst)
			fmt.Fprint(w, `{"error":{"code":"forbidden","message":"x"}}`)
			return
		}
		r.mu.Lock()
		id := strings.TrimPrefix(p, "/api/v1/items/")
		item, _ := json.Marshal(map[string]string{"ID": id, "Body": r.cardBody[id], "State": map[bool]string{true: "done", false: "open"}[r.cardClosed[id]]})
		r.mu.Unlock()
		fmt.Fprintf(w, `{"item":%s,"view":{"rev":%d,"column":"owner","human_state":"todo","turn":11}}`, item, vrev)
	default:
		http.NotFound(w, q)
	}
}

// lastOpened 는 카드 열기로 마지막에 새로 연 id 다(없으면 빈 글).
func (r *chatRig) lastOpened() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.opened) == 0 {
		return ""
	}
	return r.opened[len(r.opened)-1]
}

func (r *chatRig) env() map[string]string {
	m := map[string]string{"FD_STATE_DIR": r.state, "HOME": r.home, "FD_PROJECT": "testproj", "FD_LOG": "error",
		"CLAUDE_CODE_SESSION_ID": chatCC}
	if r.attended != "" {
		m["CLAUDE_CODE_SESSION_ATTENDED"] = r.attended
	}
	return m
}

// prompt 는 UPS 훅 한 번이다(시험 프로세스 안 - 정산 자식은 띄우지 않고 인자를 모은다).
func (r *chatRig) prompt(text string) string {
	r.t.Helper()
	prev := settleSpawn
	settleSpawn = func(args []string, dir string) error { r.spawned = append(r.spawned, args); return nil }
	defer func() { settleSpawn = prev }()
	payload, _ := json.Marshal(map[string]string{"session_id": chatCC, "cwd": r.cwd, "hook_event_name": "UserPromptSubmit", "prompt": text,
		"transcript_path": r.transcript})
	var out, errb bytes.Buffer
	run([]string{"hook", "user-prompt", "--harness", "claude"}, envOf(r.env()), bytes.NewReader(payload), &out, &errb)
	return out.String()
}

// settleLast 는 마지막으로 모은 정산 자식을 시험 프로세스 안에서 돌린다.
func (r *chatRig) settleLast() {
	r.t.Helper()
	if len(r.spawned) == 0 {
		r.t.Fatal("정산 자식을 안 띄웠다")
	}
	var out, errb bytes.Buffer
	run(r.spawned[len(r.spawned)-1], envOf(r.env()), strings.NewReader(""), &out, &errb)
}

func (r *chatRig) count(method, suffix string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, q := range r.reqs {
		if q.method == method && strings.HasSuffix(q.path, suffix) {
			n++
		}
	}
	return n
}

func (r *chatRig) last(method, suffix string) rigReq {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.reqs) - 1; i >= 0; i-- {
		if q := r.reqs[i]; q.method == method && strings.HasSuffix(q.path, suffix) {
			return q
		}
	}
	return rigReq{}
}

func (r *chatRig) ccDir() string {
	return filepath.Join(r.state, turnsDirName, agentTestServer, chatCC)
}

func (r *chatRig) files(suffix string) []string {
	ents, _ := os.ReadDir(r.ccDir())
	var out []string
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), suffix) {
			out = append(out, e.Name())
		}
	}
	return out
}

// 접수는 네트워크 전이다: 서버가 끊겨 훅이 세션 좌표를 못 얻고 일찍 돌아가도 .in.json 이 남고(0600 · 폴더 0700), 원문 · 출처가 실린다.
func TestPromptIntakeSurvivesADeadServer(t *testing.T) {
	r := newChatRig(t)
	r.srv.Close()
	r.prompt("q1 A안")
	ins := r.files(".in.json")
	if len(ins) != 1 {
		t.Fatalf("끊긴 서버에서 접수 기록 = %v, 하나여야 한다(접수가 네트워크 뒤로 갔다)", ins)
	}
	fi, err := os.Stat(filepath.Join(r.ccDir(), ins[0]))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("접수 파일 권한 %v (%v) - 0600 이어야 한다", fi.Mode().Perm(), err)
	}
	if di, _ := os.Stat(r.ccDir()); di.Mode().Perm() != 0o700 {
		t.Fatalf("접수 폴더 권한 %v - 0700 이어야 한다", di.Mode().Perm())
	}
	var rec turnIntake
	b, _ := os.ReadFile(filepath.Join(r.ccDir(), ins[0]))
	if json.Unmarshal(b, &rec) != nil || rec.Text != "q1 A안" || rec.Origin != judge.OriginHuman || rec.Human != judge.HumanYes || rec.Seq+".in.json" != ins[0] {
		t.Fatalf("접수 기록 = %+v", rec)
	}
	if left := r.files(".tmp"); len(left) != 0 {
		t.Fatalf("임시 파일이 남았다: %v", left)
	}
}

// 사람 손 아니오(-p 작업자 꼴)는 접수하지 않는다.
func TestPromptIntakeSkipsPrintWorkers(t *testing.T) {
	r := newChatRig(t)
	r.attended = "0"
	var out, errb bytes.Buffer
	env := r.env()
	env["CLAUDE_CODE_ENTRYPOINT"] = "sdk-cli"
	env["FD_HUMAN_DRIVEN"] = humanDrivenLegacy // 옛 규칙: ATTENDED=0 이면 아니오
	payload := `{"session_id":"` + chatCC + `","cwd":"` + r.cwd + `","prompt":"q1 A안"}`
	run([]string{"hook", "user-prompt", "--harness", "claude"}, envOf(env), strings.NewReader(payload), &out, &errb)
	if got := r.files(".in.json"); len(got) != 0 {
		t.Fatalf("사람 손 아니오 세션이 접수했다: %v", got)
	}
}

// 심볼릭은 따라가지 않는다: 접수 폴더 마디가 다른 곳을 가리키면 거기에 아무것도 안 쓴다.
func TestPromptIntakeRefusesASymlinkedFolder(t *testing.T) {
	r := newChatRig(t)
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(r.state, turnsDirName)); err != nil {
		t.Fatal(err)
	}
	r.prompt("q1 A안")
	ents, _ := os.ReadDir(elsewhere)
	if len(ents) != 0 {
		t.Fatalf("심볼릭이 가리킨 폴더에 %d 개를 썼다", len(ents))
	}
}

// 같은 시각 · 같은 무작위 몫이 겹쳐도 접수는 O_EXCL 로 둘 다 선다(진 쪽은 새 번호). 동시 접수 16 개도 번호가 안 겹친다.
func TestIntakeSeqNeverCollides(t *testing.T) {
	d, err := turnDir(t.TempDir(), agentTestServer, chatCC)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	at := time.Unix(1_800_000_000, 0)
	prev := turnRand
	t.Cleanup(func() { turnRand = prev })
	turnRand = io.MultiReader(bytes.NewReader([]byte{1, 2, 3, 4, 1, 2, 3, 4, 1, 2, 3, 5}))
	a, err1 := writeIntake(d, newIntake("첫째", chatCC, agentTestServer, at, judge.OriginHuman, judge.HumanYes, ""))
	b, err2 := writeIntake(d, newIntake("둘째", chatCC, agentTestServer, at, judge.OriginHuman, judge.HumanYes, ""))
	if err1 != nil || err2 != nil || a == b {
		t.Fatalf("겹친 번호 = %q %q (%v %v) - 둘째는 새 번호여야 한다", a, b, err1, err2)
	}
	var first turnIntake
	if readTurnJSON(d, a+".in.json", &first) != nil || first.Text != "첫째" {
		t.Fatalf("첫 접수가 덮였다: %+v", first)
	}
	turnRand = prev
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := writeIntake(d, newIntake(fmt.Sprint(i), chatCC, agentTestServer, at, judge.OriginHuman, judge.HumanYes, "")); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if seqs, _ := turnSeqs(d); len(seqs) != 18 {
		t.Fatalf("접수 수 %d, 18 이어야 한다", len(seqs))
	}
}

// UPS 의 원장 쓰기는 prompt 신호뿐이다: 확정 꼴(카드 id + 보기)이고 보드 답이 있어도 /act · 전달 보고는 0, 신호에 프롬프트 앞부분 · 순번이
// 실리고, 정산 자식을 이번 접수로 띄운다.
func TestPromptWritesOnlyTheSignal(t *testing.T) {
	r := newChatRig(t)
	r.deliveries = `[{"id":"0123456789ab","project":"testproj","item":"q9","title":"보드에서 고름","choice":"예","state":"pending","chosen_at":"2026-01-01T00:00:00Z","closes":true}]`
	out := r.prompt("q1 A안")
	for _, path := range []string{"/act", "/emitted", "/received"} {
		if n := r.count("POST", path); n != 0 {
			t.Fatalf("UPS 가 %s 에 %d 번 썼다 - 쓰기는 정산 자식의 몫이다", path, n)
		}
	}
	if !strings.Contains(out, "#d0123456789ab") {
		t.Fatalf("보드 답이 주입되지 않았다: %q", out)
	}
	sig := r.last("POST", "/signals")
	var b beatReq
	if json.Unmarshal(sig.body, &b) != nil || b.Kind != "prompt" || b.Head != "q1 A안" || b.Seq <= 0 {
		t.Fatalf("prompt 신호 = %s, 앞부분 · 순번이 실려야 한다", sig.body)
	}
	if len(r.spawned) != 1 || !strings.Contains(strings.Join(r.spawned[0], " "), "settle --background --server main --cc "+chatCC+" --seq ") {
		t.Fatalf("정산 자식 = %v", r.spawned)
	}
	if got := r.files(".emit"); len(got) != 1 {
		t.Fatalf("출력 시도 기록 = %v", got)
	}
}

// exact → 자식이 /act 를 한 번(결박 칸: 스냅숏의 차례 · 세대 · 보기 지문, 다시 읽은 개정) 보내고, 다시 돌아도 안 보낸다. 보드 답 출력 시도도
// 보고한다(한 번).
func TestSettleChildActsOnceForExact(t *testing.T) {
	r := newChatRig(t)
	r.deliveries = `[{"id":"0123456789ab","project":"testproj","item":"q9","title":"t","choice":"예","state":"pending","chosen_at":"2026-01-01T00:00:00Z","closes":true}]`
	r.prompt("q1 A안")
	r.settleLast()
	r.settleLast()
	if n := r.count("POST", "/act"); n != 1 {
		t.Fatalf("/act %d 번 - 한 번이어야 한다", n)
	}
	act := r.last("POST", "/act")
	var body map[string]any
	_ = json.Unmarshal(act.body, &body)
	if body["action"] != "choose" || body["via"] != "chat" || body["interp"] != "exact" || body["choice"] != chatOptions[0] ||
		body["expected_turn"] != 11.0 || body["expect_mark"] != 20.0 || body["expected_rev"] != 4.0 || body["opts_hash"] != judge.OptsHash(chatOptions) ||
		body["ask_hash"] != "ah-q1" || body["session"] != "S1" || body["session_cc"] != chatCC || body["seq"].(float64) <= 0 || !strings.HasPrefix(act.key, "fd-chat-") {
		t.Fatalf("/act 본문 = %s (키 %q)", act.body, act.key)
	}
	// 그 대화의 자식이 보낸 쓰기는 보낸 실행의 대화로 그 대화를 싣는다(서버가 떠난 뒤 쓰기로 세는 조건 - 본문 · 키와 따로 머리로).
	if act.reporter != chatCC || r.last("POST", "/emitted").reporter != chatCC {
		t.Fatalf("그 대화 자식의 /act · 출력 시도 보낸 대화 = %q · %q, want %q", act.reporter, r.last("POST", "/emitted").reporter, chatCC)
	}
	if n := r.count("POST", "/emitted"); n != 1 {
		t.Fatalf("출력 시도 보고 %d 번", n)
	}
	if got := r.files(".settled.json"); len(got) != 1 {
		t.Fatalf("정산 결과 = %v", got)
	}
}

// 후보 → 같은 UPS 에 확인 줄, 하네스 출처(기상 턴)에는 다시 싣고, 다음 사람 출처 프롬프트에서 거둔다. 자식은 후보를 /act candidate 로 쓴다.
func TestCandidateConfirmLineLastsUntilTheNextHumanPrompt(t *testing.T) {
	r := newChatRig(t)
	out := r.prompt("A안으로 해")
	if !strings.Contains(out, "[fd 확인 #c") {
		t.Fatalf("후보인데 확인 줄이 없다: %q", out)
	}
	r.settleLast()
	var body map[string]any
	_ = json.Unmarshal(r.last("POST", "/act").body, &body)
	if body["action"] != "candidate" || !judge.CandidateTokenOK(fmt.Sprint(body["candidate"])) {
		t.Fatalf("후보 쓰기 = %v", body)
	}
	if out := r.prompt("<task-notification>\n<task-id>x</task-id>\n</task-notification>"); !strings.Contains(out, "[fd 확인 #c") {
		t.Fatalf("기상 턴이 확인 줄을 먹었다: %q", out)
	}
	if out := r.prompt("고마워"); strings.Contains(out, "[fd 확인") {
		t.Fatalf("다음 사람 프롬프트 뒤에도 확인 줄이 남았다: %q", out)
	}
}

// 보드 답 주입은 기상 턴(하네스 출처)에도 싣는다.
func TestDeliveryInjectedOnAWakeTurn(t *testing.T) {
	r := newChatRig(t)
	r.deliveries = `[{"id":"0123456789ab","project":"testproj","item":"q9","title":"t","choice":"예","state":"pending","chosen_at":"2026-01-01T00:00:00Z","closes":false}]`
	out := r.prompt("<task-notification>\n<task-id>x</task-id>\n</task-notification>")
	if !strings.Contains(out, "#d0123456789ab") || !strings.Contains(out, "fd pick q9") {
		t.Fatalf("기상 턴에 보드 답이 없다: %q", out)
	}
}

// 프롬프트 앞부분은 사람 출처 · 사람 손 「예」만, 가린 뒤 60자다.
func TestPromptHeadOnlyForHumanTurns(t *testing.T) {
	secret := "password: " + strings.Repeat("s3cr3t", 6)
	cases := []struct {
		name, attended, text string
		want                 bool
	}{
		{"사람 · 예", "1", "이 카드를 먼저 봐 " + secret + strings.Repeat(" 덧붙임", 20), true},
		{"JSON 비밀", "1", `{"password":"s3cr3t-s3cr3t"} 이거 봐`, true},
		{"기상 턴", "1", "<task-notification>\n</task-notification>", false},
		{"사람 손 모름", "", "이 카드를 먼저 봐", false},
	}
	for _, c := range cases {
		r := newChatRig(t)
		r.attended = c.attended
		r.prompt(c.text)
		var b beatReq
		_ = json.Unmarshal(r.last("POST", "/signals").body, &b)
		if (b.Head != "") != c.want {
			t.Fatalf("%s: 앞부분 %q", c.name, b.Head)
		}
		if c.want && (strings.Contains(b.Head, "s3cr3t") || len([]rune(b.Head)) > judge.QuoteRunes) {
			t.Fatalf("%s: 앞부분이 가려지지 · 잘리지 않았다: %q", c.name, b.Head)
		}
	}
}

// 서버가 능력 표지를 안 내면(옛 서버) 새 기능을 안 켠다: 앞부분 · 물음 · 자식 0, 접수는 남는다.
func TestPromptLeavesOldServersAlone(t *testing.T) {
	r := newChatRig(t)
	r.hz = `{"ok":true}`
	r.prompt("q1 A안")
	var b beatReq
	_ = json.Unmarshal(r.last("POST", "/signals").body, &b)
	if b.Head != "" || len(r.spawned) != 0 || strings.Contains(r.last("GET", "/notices").path, "x") {
		t.Fatalf("옛 서버에 새 기능을 켰다: head=%q spawned=%v", b.Head, r.spawned)
	}
	if len(r.files(".in.json")) != 1 {
		t.Fatal("접수는 남아야 한다")
	}
}

// 403 이면 그 대화의 채팅 답을 끈다(다음 UPS 는 판정 · 확인 줄을 안 낸다). 한 번 보낸 같은 키 재시도의 403 은 끄지 않고 결과 모름이다.
func TestForbiddenTurnsChatAnswersOff(t *testing.T) {
	r := newChatRig(t)
	r.actStatus = http.StatusForbidden
	r.prompt("q1 A안")
	r.settleLast()
	if _, err := os.Stat(filepath.Join(r.ccDir(), "chat.off")); err != nil {
		t.Fatalf("403 뒤 chat.off 가 없다: %v", err)
	}
	if out := r.prompt("A안으로 해"); strings.Contains(out, "[fd 확인") {
		t.Fatalf("꺼진 대화에 확인 줄을 냈다: %q", out)
	}

	// 첫 시도는 결과 모름(503 - 본문은 .try 에 남는다), 같은 키 재시도가 403 이면 unknown 이다.
	r2 := newChatRig(t)
	r2.prompt("q1 A안")
	seq := strings.TrimSuffix(r2.files(".in.json")[0], ".in.json")
	r2.actStatus = http.StatusServiceUnavailable
	r2.settleLast()
	if got := r2.files(".settled.json"); len(got) != 0 {
		t.Fatalf("결과 모름이 정산됐다: %v", got)
	}
	r2.actStatus = http.StatusForbidden
	r2.settleLast()
	var st turnSettled
	b, _ := os.ReadFile(filepath.Join(r2.ccDir(), seq+".settled.json"))
	if json.Unmarshal(b, &st) != nil || st.Result != settledUnknown {
		t.Fatalf("재시도 403 의 정산 = %+v, unknown 이어야 한다", st)
	}
	if _, err := os.Stat(filepath.Join(r2.ccDir(), "chat.off")); err == nil {
		t.Fatal("재시도 403 이 채팅 답을 껐다")
	}
}

// 같은 카드 · 같은 차례의 미정산 둘이면 마지막만 적는다(앞 것은 superseded).
func TestSettleKeepsOnlyTheLastAnswer(t *testing.T) {
	r := newChatRig(t)
	r.prompt("q1 A안")
	if len(r.spawned) != 1 {
		t.Fatalf("정산 자식 = %v", r.spawned)
	}
	first := r.spawned[0]
	r.prompt("q1 B안")
	var out, errb bytes.Buffer
	run(first, envOf(r.env()), strings.NewReader(""), &out, &errb)
	if n := r.count("POST", "/act"); n != 0 {
		t.Fatalf("앞 답이 /act 를 %d 번 보냈다", n)
	}
	r.settleLast()
	var body map[string]any
	_ = json.Unmarshal(r.last("POST", "/act").body, &body)
	if r.count("POST", "/act") != 1 || body["choice"] != chatOptions[1] {
		t.Fatalf("마지막 답 쓰기 = %v", body)
	}
}

// 수령 표지는 주입 기록(hook_additional_context)에서 글자 경계까지 맞을 때만 찾는다.
func TestFindDeliveryMarkers(t *testing.T) {
	p := filepath.Join(t.TempDir(), "t.jsonl")
	lines := `{"type":"user","message":"#d0123456789ab"}` + "\n" +
		`{"attachment":{"type":"hook_additional_context","content":["[fd 보드 답 #d0123456789abc] x"]}}` + "\n" +
		`{"attachment":{"type":"hook_additional_context","content":["[fd 보드 답 #dfedcba987654] y"]}}` + "\n"
	if err := os.WriteFile(p, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	got, next, err := findDeliveryMarkers(t.Context(), p, 0, []string{"0123456789ab", "fedcba987654"})
	if err != nil || got["0123456789ab"] || !got["fedcba987654"] || next != int64(len(lines)) {
		t.Fatalf("찾은 표지 = %v 커서 %d (%v)", got, next, err)
	}
}

// 표지 찾기의 커서: 못 찾고 다 읽은 온전한 줄 끝까지만 나아가고(쓰는 중인 마지막 줄은 다음에 다시 읽는다), 대화 기록이 한 번에 읽는
// 상한(markerScanMax)보다 자라도 다음 찾기가 커서에서 이어 뒤쪽 표지를 찾는다(처음 실은 자리에서 같은 앞부분만 되풀이하지 않는다).
func TestDeliveryMarkerCursorAdvances(t *testing.T) {
	p := filepath.Join(t.TempDir(), "t.jsonl")
	filler := `{"type":"user","message":"` + strings.Repeat("x", 1<<20) + `"}` + "\n"
	big := strings.Repeat(filler, markerScanMax/len(filler)+2)
	mark := `{"attachment":{"type":"hook_additional_context","content":["[fd 보드 답 #dfedcba987654] y"]}}` + "\n"
	partial := `{"attachment":{"type":"hook_additional_context","content":["[fd 보드 답 #d0123456789ab] z"]}}` // 줄바꿈 전 - 쓰는 중
	if err := os.WriteFile(p, []byte(big+mark+partial), 0o600); err != nil {
		t.Fatal(err)
	}
	ids := []string{"fedcba987654", "0123456789ab"}
	got, next, err := findDeliveryMarkers(t.Context(), p, 0, ids)
	if err != nil || len(got) != 0 || next <= 0 || next > markerScanMax || next%int64(len(filler)) != 0 {
		t.Fatalf("첫 찾기 = %v 커서 %d (%v) - 상한 안의 온전한 줄 끝까지만 나아가야 한다", got, next, err)
	}
	got, next2, err := findDeliveryMarkers(t.Context(), p, next, ids)
	if err != nil || !got["fedcba987654"] || got["0123456789ab"] || next2 != int64(len(big)+len(mark)) {
		t.Fatalf("커서에서 이은 찾기 = %v 커서 %d (%v) - 뒤쪽 표지를 찾고 쓰는 중인 줄 앞에서 멈춰야 한다", got, next2, err)
	}
	if got, again, err := findDeliveryMarkers(t.Context(), p, int64(len(big)+len(mark)+len(partial))+10, ids); err != nil || len(got) != 0 ||
		again != next {
		t.Fatalf("크기보다 큰 커서(대화 기록이 줄었다) = %v %d (%v) - 처음부터 읽어야 한다(첫 찾기와 같은 커서 %d)", got, again, err, next)
	}
}

// 분리 자식은 부모 훅의 프로세스 묶음이 SIGKILL 로 죽어도 정산을 끝낸다: 실제 바이너리로 훅을 돌리고, 자식이 능력 표지를 묻는 동안
// (서버가 붙잡아 둔다) 훅의 묶음 전체를 죽인 뒤 풀어 /act 가 오는지 본다.
func TestSettleChildSurvivesParentSIGKILL(t *testing.T) {
	r := newChatRig(t)
	root, err := turnRoot(r.state, agentTestServer)
	if err != nil {
		t.Fatal(err)
	}
	// UPS 는 캐시로 능력을 읽는다 - 붙잡는 /healthz 는 자식만 친다.
	if err := writeTurnJSON(root, "caps.json", chatCaps{At: time.Now().UTC(), Asks: true, ActBinding: true, Deliveries: true, ChatAnswers: true, ActAskHash: true}); err != nil {
		t.Fatal(err)
	}
	root.close()
	gate := make(chan struct{})
	r.mu.Lock()
	r.hzGate = gate
	r.mu.Unlock()
	released := false
	defer func() {
		if !released {
			close(gate)
		}
	}()
	payload, _ := json.Marshal(map[string]string{"session_id": chatCC, "cwd": r.cwd, "prompt": "q1 A안"})
	cmd := exec.Command(testBinary(t), "hook", "user-prompt", "--harness", "claude")
	cmd.Env = []string{"FDT_RUN_AS_FD=1", "PATH=" + os.Getenv("PATH")}
	for k, v := range r.env() {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Dir = r.cwd
	cmd.Stdin = bytes.NewReader(payload)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := cmd.Process.Pid
	select {
	case <-r.hzHit:
	case <-time.After(15 * time.Second):
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		_ = cmd.Wait()
		t.Fatal("정산 자식이 능력 표지를 묻지 않았다(자식을 안 띄웠다)")
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	_ = cmd.Wait()
	close(gate)
	released = true
	deadline := time.Now().Add(15 * time.Second)
	for r.count("POST", "/act") == 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if n := r.count("POST", "/act"); n != 1 {
		t.Fatalf("부모 묶음 SIGKILL 뒤 /act %d 번 - 자식이 정산을 끝내야 한다", n)
	}
	// 자식이 결과 파일을 쓰고 끝날 때까지 기다린다(임시 폴더 정리 전에).
	for len(r.files(".settled.json")) == 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
}
