package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/api"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// 채팅 답 정산 - 접수 · 보강 기록(turnrec.go) 하나를 원장 쓰기(/act 의 고르기 · 정정 · 후보)로 옮긴다. 부르는 자리는 넷이고 함수는 하나다
// (settleRecord): UserPromptSubmit 의 분리 자식(이번 접수를 곧바로 - 그 턴에 모델이 카드를 고치기 전에), 그 자식의 기기 훑기, Stop 의
// 분리 자식(이 대화의 남은 기록 - stop_turn.go), SessionStart 의 분리 자식(`--sweep` - 그 기기의 밀린 기록을 대화 가리지 않고 훑는다).
//
// ★ UPS 는 원장에 답 · 후보 · 전달을 쓰지 않는다. 쓰기는 모두 이 자식이다(`fd hook settle --background` - 새 세션이라 훅 부모가 SIGKILL 로
//   죽어도 정산을 끝낸다, 한 기한 settleChildDeadline).
// ★ 같은 기록은 몇 번 돌아도 한 번만 적힌다: 기록마다 O_EXCL 잠금, 끝나면 정산 결과 파일, 쓰기는 (대화, 접수 번호, 카드, 차례, 동작)의 같은
//   멱등 키 · **같은 바이트**(처음 보낸 본문을 .try 에 적고 재시도는 그것을 그대로 - 재시도마다 개정 · 열을 다시 읽으면 첫 시도가 커밋된
//   뒤의 재시도가 idempotency_conflict 로 떨어졌다). 결과 모름(미도달 · 5xx · 응답을 못 읽음 · idempotency_conflict)은 결과 파일 없이 두고
//   다음 정산자가 같은 키 · 같은 본문으로 다시 보낸다 - 시도 settleTriesMax 번 · 접수 뒤 settleRetryAge 까지, 넘으면 unknown 으로 닫는다.
// ★ /act 의 기대값: 차례(view.turn) · 세대 · 보기 지문 · 물음 지문 · 후보 토큰은 **보강 스냅숏**(사람이 답한 물음)의 값, 개정 · 열 · 사람
//   상태는 **정산 직전에 다시 읽은** 값이다 - 모델이 그 턴에 본문을 고치거나 열을 옮겨도 사람이 본 물음은 그대로다. 보기가 바뀌었으면 보기
//   지문이, 선택 이름 · 차례는 그대로인데 제목 · 질문 · 보기 설명이 바뀌었으면 물음 지문(ask_hash - 서버가 지금 카드와 맞댄다, 409
//   ask_changed)이 거른다. 개정은 물음 아닌 본문 고치기 · 꼬리표에도 오르므로 기대값으로 쓰지 않는다.
// ★ /act 의 403 이면 그 대화의 채팅 답을 turnOffTTL 동안 끈다(chat.off - 공용 토큰 배포는 늘 403 이다). 정산 직전 카드 읽기(GET)의 403 은
//   끄지 않는다(그 기록만 refused). 같은 동작을 이미 한 번 보낸 기록(.try 에 본문 있음)의 403 은 「안 써짐」이 아니다(첫 시도가 커밋된 뒤
//   /clear 로 대화 증명이 바뀐 재시도일 수 있다) - 결과 모름(unknown)으로 닫는다.
// ★ 같은 카드 · 같은 차례의 앞 답은 뒤 답이 확정(exact) · 정정(correct)이고 아직 미정산일 때만 덮는다(superseded). 후보 · 이미 정산된 뒤 답은
//   덮지 않는다 - 그 순서는 서버가 순번으로 가른다(같은 대화의 늦은 순번 corrected · 앞선 순번 outran). 덮기는 (프로젝트, 카드, 차례)
//   대상마다다 - 묶음 답(「둘 다 추천대로」)의 한 카드만 뒤 답이 덮으면 나머지 카드는 그대로 적는다.
// ★ 직전 응답의 카드 연결을 기다리며 판정을 미룬 기록(turnEnrich.Wait)은 연결이 끝난 뒤(또는 presentWaitMax 뒤 카드 0 으로) 지금 물음을
//   다시 읽어 판정한다(resolveWait). 그 전에는 정산하지 않는다. 연결을 끝낸 Stop 자식이 그 기록을 다른 정산자가 쥐어 건너뛰었으면 잠깐 뒤
//   한 번 더 보고(stopBusyWait), 그래도 남으면 가지치기가 그 기록이 기다리는 제시 기록을 남겨 다음 정산자가 같은 판정을 한다(pruneConv).
//   물음을 못 읽은 결과 모름도 시도 수(settleTriesMax)에 든다. 후보로 정산되면 그 확인 줄을 다음 사람 프롬프트에 넘긴다(noteDeferredConfirm).
// ★ 보강 없는 기록(접수 뒤 훅이 죽었거나 notices 를 못 읽음)은 접수 뒤 sweepAge 가 지나야 귀속한다(settle_bare.go): 원문이 카드 id 를
//   지목하고 그 차례가 접수 전에 열려 있었으면(접수 시각 전에 받은 물음 · 채운 제시 기록에 같은 차례로 있었다) 그 카드로, 아니면 새로 열린 카드에 맞추지 않고
//   「연결할 카드 미확인」으로 닫는다.

const (
	sweepMax       = 8               // 훑기 한 번에 정산하는 기록 수 · 보내는 전달 보고 줄 수(따로 센다)
	sweepBudget    = 5 * time.Second // 훑기 한 번의 상한
	settleTriesMax = 6               // 한 기록의 /act 시도 상한(결과 모름이 되풀이되면 unknown 으로 닫는다)
	settleRetryAge = 24 * time.Hour  // 결과 모름 재시도를 이어 가는 접수 뒤 나이(그 뒤의 물음은 대개 다른 차례다)
)

// settleChildDeadline 은 분리 자식 한 번의 기한이다(프로세스 시작부터). 변수인 것은 시험이 기한이 모자란 갈래(질문 도구의 대체가 답 몫을
// 먹는 길 - askqAnswerReserve)를 20초를 기다리지 않고 재게 하려는 것뿐이다 - 제품 코드는 바꾸지 않는다.
var settleChildDeadline = 20 * time.Second

// sweepAge 는 훑기가 집는 미정산 기록 · 보강 없는 기록을 귀속하는 접수 뒤 나이다(진행 중인 대화의 몫을 안 빼앗는다 - UPS 예산
// userPromptBudget 을 넉넉히 넘는다). 변수인 것은 실제 바이너리로 도는 출시 관문 시험(settle_gate_test.go)이 30초를 기다리지 않게 하려는
// 것뿐이다 - 제품 코드는 바꾸지 않는다.
var sweepAge = 30 * time.Second

// 정산 결과(turnSettled.Result)다.
const (
	settledWritten    = "written"    // 모든 대상의 쓰기가 받아들여졌다(결과는 대상마다 Outcome)
	settledNone       = "none"       // 쓸 것이 없다(답이 아님 · 보류 · 보기 없는 후보)
	settledSuperseded = "superseded" // 같은 카드 · 같은 차례에 이 대화의 더 늦은 답이 있다(마지막만 적는다)
	settledStale      = "stale"      // 서버가 낡은 답으로 거절했다(409 - 차례 · 세대 · 보기 · 후보가 바뀜)
	settledRefused    = "refused"    // 서버가 요청을 거절했다(400 · 404)
	settledForbidden  = "forbidden"  // 서버가 이 대화의 채팅 답을 거절했다(403) - 그 대화의 채팅 답을 끈다
	settledUnknown    = "unknown"    // 써졌는지 모른다(한 번 보낸 같은 키 재시도의 403 · 시도 상한 · 나이 상한)
	settledOff        = "off"        // 채팅 답이 꺼져 있다(UPS 때 표지가 없었거나 그 대화가 403 으로 꺼짐)
	settledNoCap      = "nocap"      // 지금 서버가 결박 · 서버 몫 표지를 안 낸다(옛 서버로 내림)
	settledUnlinked   = "unlinked"   // 보강 없는 답을 연결할 카드를 못 정했다(「연결할 카드 미확인」 표지 - settle_bare.go)
)

// settledTarget 은 대상 하나의 쓰기 결과다(Outcome 은 /act 의 outcome, 거절이면 Code).
type settledTarget struct {
	Project string `json:"project"`
	Item    string `json:"item"`
	Action  string `json:"action"`
	Outcome string `json:"outcome,omitempty"`
	Code    string `json:"code,omitempty"`
}

// turnSettled 는 정산 결과 기록이다.
type turnSettled struct {
	V       int             `json:"v"`
	Seq     string          `json:"seq"`
	Result  string          `json:"result"`
	Targets []settledTarget `json:"targets,omitempty"`
	Why     string          `json:"why,omitempty"`
	At      time.Time       `json:"at"`
}

// turnTry 는 기록 하나의 보낸 시도다(<seq>.try): 시도 수와 동작(멱등 키)마다 처음 보낸 /act 본문. 본문이 있는 동작은 「한 번 보냈다」다.
// 본문은 칸 값 그대로 두고 보낼 때마다 같은 형으로 직렬화한다 - 같은 값의 같은 형은 같은 바이트다(TestSettleRetrySendsTheSameBytes).
type turnTry struct {
	V      int               `json:"v"`
	N      int               `json:"n"`
	Bodies map[string]actReq `json:"bodies,omitempty"`
}

// settler 는 정산 한 벌의 재료다: 서버(그 이름의 접수 폴더 묶음), 지금 능력 표지, 이 실행의 서버 · 토큰 지문(endpointPrint - 같은 지문의
// 기록만 정산 · 보고한다), 이 자식을 띄운 대화(own - 그 밖의 대화 기록은 「남의 대화」다: 채팅 답 /act 가 받은 403 · 404 로 닫거나 끄지
// 않는다. 전달 보고의 403 · 404 는 지문이 같으면 대화와 무관하게 같은 판정이다 - delivery.go postDelivery).
type settler struct {
	a        *App
	state    string
	server   string
	caps     chatCaps
	endpoint string
	own      string
	now      func() time.Time
}

// reporter 는 정산 자식의 원장 쓰기(채팅 답 postAct · 전달 보고 postDelivery · 대화 표지 postMark)에 더할 머리다: 이 자식을 띄운 대화(own)가
// 있으면 보낸 실행의 대화(api.ReporterCCHeader)를 싣는다. 서버는 그것이 쓰기의 대화와 같을 때만 떠난 뒤 쓰기로 센다 - 기기 훑기가 떠난
// 대화의 밀린 몫을 대신 보낸 것은 세지 않는다(그 대화가 아직 살아 있다는 증거가 아니다). 대화 없는 훑기(SessionStart --sweep)는 안 싣는다.
// 본문 · 멱등 키는 건드리지 않는다 - 같은 기록의 재시도는 어느 실행이 보내도 같은 바이트다.
func (s *settler) reporter() http.Header {
	if s.own == "" {
		return nil
	}
	return http.Header{api.ReporterCCHeader: {s.own}}
}

// settleSpawn 은 UPS 가 정산 자식을 띄우는 자리다(운영은 spawnDetached - 시험 바이너리는 TestMain 이 막고 시험마다 바꾼다).
var settleSpawn = spawnDetached

// runSettle 은 숨은 하위 명령 `fd hook settle --background --server <이름> --cc <cc> --seq <seq>` 다: 이번 접수를 정산하고, 이 대화의 보드
// 답 출력 시도를 보고하고, 이 기기의 밀린 기록을 훑는다. `--seq` 대신 `--stop <번호>` 면 Stop 의 몫이다(settleStop - 이 대화만),
// `--sweep`(대화 없음)이면 SessionStart 의 몫이다(이 기기의 밀린 기록 훑기만 - 대화를 가리지 않는다). 늘 0 으로 끝난다(훅의 자식 - 사유는
// 로그).
func (a *App) runSettle(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("settle", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	bg := fs.Bool("background", false, "")
	server := fs.String("server", "", "")
	cc := fs.String("cc", "", "")
	seq := fs.String("seq", "", "")
	stop := fs.String("stop", "", "")
	sweepOnly := fs.Bool("sweep", false, "")
	askq := fs.String("askq", "", "")
	if err := fs.Parse(args); err != nil || !*bg || JudgeServerName(*server) != nil || !settleArgsOK(*cc, *seq, *stop, *askq, *sweepOnly) {
		a.log.Warn("settle: 인자가 틀렸다", "reason", "bad_args")
		return 0
	}
	if a.cli.Endpoint.Server != *server {
		a.log.Warn("settle: 이 실행이 고른 서버가 접수한 서버가 아니다 - 정산하지 않는다", "reason", "server_mismatch")
		return 0
	}
	ctx, cancel := context.WithTimeout(ctx, settleChildDeadline)
	defer cancel()
	s := &settler{a: a, state: agentRoot(a.env, homeDir(a.env)), server: *server, endpoint: endpointPrint(a.cli.Endpoint), own: *cc, now: a.now}
	capsOK := s.loadCaps(ctx)
	if *sweepOnly {
		if capsOK {
			s.sweep(ctx, "")
		}
		return 0
	}
	if !capsOK && *stop == "" && *askq == "" {
		return 0
	}
	d, err := turnDir(s.state, s.server, *cc)
	if err != nil {
		a.log.Warn("settle: 접수 폴더를 못 열었다", "error", err.Error())
		return 0
	}
	defer d.close()
	if !capsOK {
		// 서버에 못 닿았다 - 아무것도 안 쓰고, 질문 도구의 앞 카드 대체만 못 한 시도로 센다(askqState 의 ★ - 매 Stop 이 빈 자식을 띄우지 않게).
		ids := []string{*askq}
		if *stop != "" {
			ids = askqPending(d, *cc, s.endpoint, s.now())
		}
		s.askqUnreached(d, *cc, ids)
		return 0
	}
	// 대화 표지 올리기(session_marks.go)는 이 대화 몫의 끝에 한 번 - 세 갈래가 같은 길이다.
	defer s.reportMarks(ctx, d, *cc)
	if *stop != "" {
		s.settleStop(ctx, d, *cc, *stop) // Stop 의 몫은 이 대화만 - 기기 훑기는 UPS · SessionStart 의 몫이다
		return 0
	}
	if *askq != "" {
		s.settleAskq(ctx, d, *cc, *askq) // 질문 도구 Pre · Post 의 몫은 그 호출 하나(hook_askq.go)
		return 0
	}
	s.settleRecord(ctx, d, *seq)
	if s.deliveryOn() {
		s.reportDeliveries(ctx, d)
	}
	s.sweep(ctx, *cc+"/"+*seq)
	return 0
}

// settleArgsOK 는 정산 자식의 몫 인자가 한 꼴인가다: 이번 접수(--cc · --seq), Stop(--cc · --stop), 질문 도구(--cc · --askq <tool_use_id>),
// 기기 훑기(--sweep 만 - 대화 없음).
func settleArgsOK(cc, seq, stop, askq string, sweepOnly bool) bool {
	switch {
	case sweepOnly:
		return cc == "" && seq == "" && stop == "" && askq == ""
	case askq != "":
		return ccShape.MatchString(cc) && seq == "" && stop == "" && askqIDShape.MatchString(askq)
	}
	return ccShape.MatchString(cc) && (seq == "") != (stop == "") && turnSeqShape(seq+stop)
}

// loadCaps 는 지금 서버의 능력 표지를 읽어(/healthz) 캐시에 적는다. 못 읽으면 거짓(이번 자식은 아무것도 안 쓴다).
func (s *settler) loadCaps(ctx context.Context) bool {
	h, err := s.a.cli.Healthz(ctx)
	if err != nil {
		s.a.log.Warn("settle: 능력 표지를 못 읽었다", "reason", healthzFailure(err))
		return false
	}
	s.caps = capsOf(h, s.now())
	if root, err := turnRoot(s.state, s.server); err == nil {
		_ = writeTurnJSON(root, "caps.json", s.caps)
		root.close()
	}
	return true
}

// chatOn 은 지금 서버 표지와 그 대화의 꺼짐 표지로 채팅 답 쓰기를 하는가, deliveryOn 은 지금 서버 표지로 보드 답 보고를 하는가다(UPS
// 자식 · Stop 자식의 한 판정). 보드 답 보고는 대화마다 끄지 않는다 - 403 은 그 기록만 지운다(reportDeliveries).
func (s *settler) chatOn(d *privDir) bool { return s.caps.chat() && !turnOff(d, "chat", s.now()) }
func (s *settler) deliveryOn() bool       { return s.caps.delivery() }

// settleRecord 는 대화 폴더 d 의 접수 seq 하나를 정산한다(잠금 · 결과 파일 · 같은 멱등 키 - 몇 번 불러도 한 번만 적힌다). 결과를 돌려준다
// (빈 글이면 이번에 정산하지 않았다 - 남이 쥠 · 이미 끝남 · 아직 어린 보강 없는 기록 · 결과 모름).
//
// 보강이 없는 기록은 접수 뒤 sweepAge 가 지난 뒤에만 귀속한다(settleBare - 카드 id 지목이면 늦은 보강을 지어 같은 정산으로, 아니면
// 「연결할 카드 미확인」). 그 전에는 UPS 가 아직 보강하는 중일 수 있다.
func (s *settler) settleRecord(ctx context.Context, d *privDir, seq string) string {
	r, _ := s.settleTurn(ctx, d, seq)
	return r
}

// settleTurn 은 settleRecord 에 「기록 잠금을 남이 쥐어 건너뛰었다」(busy)를 더한 것이다 - Stop 자식이 잠깐 뒤 한 번 더 볼 기록을 가른다.
func (s *settler) settleTurn(ctx context.Context, d *privDir, seq string) (result string, busy bool) {
	l, ok := takeTurnLock(d, seq, s.now())
	if !ok {
		_, err := d.stat(seq + ".lock")
		return "", err == nil
	}
	defer l.release()
	return s.settleLocked(ctx, d, seq, l), false
}

// settleLocked 는 잠금 l 안에서 기록 seq 하나를 정산한다(settleRecord). 접수한 실행과 서버 · 토큰 지문(endpointPrint)이 다른 기록은 건드리지
// 않는다(그 지문의 실행이 정산한다 - 오래 남으면 가지치기가 로컬로 닫는다). 결과를 적기 직전에 잠금이 아직 제 것인지 다시 잰다(l.held -
// 낡은 잠금 걷기가 제자리로 못 되돌린 틈에 남이 새로 쥐었으면 그 정산자에게 맡기고 아무것도 안 적는다).
func (s *settler) settleLocked(ctx context.Context, d *privDir, seq string, l *turnLock) string {
	if _, err := d.stat(seq + ".settled.json"); err == nil {
		return ""
	}
	var rec turnIntake
	if readTurnJSON(d, seq+".in.json", &rec) != nil || rec.Seq != seq || rec.Endpoint != s.endpoint {
		return ""
	}
	var en turnEnrich
	var out turnSettled
	switch err := readTurnJSON(d, seq+".asks.json", &en); {
	case err == nil && en.Seq == seq:
		out = s.decide(ctx, d, rec, en, l)
	case errors.Is(err, os.ErrNotExist):
		if s.now().Sub(turnSeqTime(seq)) < sweepAge {
			return ""
		}
		out = s.settleBare(ctx, d, rec, l)
	default:
		return ""
	}
	if out.Result == "" || !l.held() {
		return ""
	}
	if err := writeSettled(d, seq, out, s.now()); err != nil {
		s.a.log.Warn("settle: 정산 결과를 못 적었다", "error", err.Error())
		return ""
	}
	if err := openIndexDrop(s.state, s.server, rec.CC, seq); err != nil {
		s.a.log.Debug("settle: 정산 색인에서 못 뺐다(다음 훑기가 결과 파일을 보고 뺀다)", "reason", "index_write")
	}
	s.noteConflicts(d, seq, out)
	s.noteDeferredConfirm(d, rec, out)
	s.a.log.Info("settle: 채팅 답 정산", "event", "chat.answer", "result", out.Result, "why", out.Why, "targets", len(out.Targets))
	return out.Result
}

// chatAct 는 대상 하나에 보낼 사람 동작이다. choices 는 여럿 고름 카드의 보기 묶음이다(질문 도구의 여럿 고른 답 - 있으면 t.Choice 대신 싣는다).
type chatAct struct {
	t         judge.ChatTarget
	action    string
	interp    string
	candidate string
	choices   []string
}

// actsOf 는 판정 m 이 원장에 쓸 동작들이다(none · defer · 보기 없는 후보는 없음).
func actsOf(m judge.ChatMatch) []chatAct {
	var out []chatAct
	for _, t := range m.Targets {
		if t.Choice == "" {
			continue
		}
		switch m.Kind {
		case judge.MatchExact:
			a := chatAct{t: t, action: board.ActChoose, interp: m.Interp}
			if m.Interp == judge.InterpConfirmed {
				a.candidate = m.Token
			}
			out = append(out, a)
		case judge.MatchCorrect:
			out = append(out, chatAct{t: t, action: board.ActCorrect, interp: m.Interp})
		case judge.MatchCandidate:
			if m.Token != "" {
				out = append(out, chatAct{t: t, action: board.ActCandidate, candidate: m.Token})
			}
		}
	}
	return out
}

// decide 는 기록 하나의 정산이다(잠금 l 안). 다른 대화의 기록(rec.CC 가 이 자식의 대화가 아님 - 기기 훑기)이 받은 403 · 404 는 결과 모름으로
// 남긴다(닫지도 그 대화의 채팅 답을 끄지도 않는다 - 시도 수에는 든다).
func (s *settler) decide(ctx context.Context, d *privDir, rec turnIntake, en turnEnrich, l *turnLock) turnSettled {
	foreign := rec.CC != s.own
	foreignRefusal := func(status int) bool {
		return foreign && (status == http.StatusForbidden || status == http.StatusNotFound)
	}
	if en.Wait != "" && en.Chat {
		var st waitState
		switch en, st = s.resolveWait(ctx, d, rec, en); st {
		case waitPending:
			return turnSettled{} // 카드 연결 전 - 다음 정산자
		case waitUnknown:
			return s.countTry(d, rec.Seq, l) // 물음을 못 읽음 · 보강을 못 씀 - 시도 수에 넣고 다음 정산자(상한이면 unknown)
		}
	}
	acts := actsOf(en.Match)
	var gone []settledTarget
	switch {
	case len(acts) == 0:
		return turnSettled{Result: settledNone}
	case !en.Chat || turnOff(d, "chat", s.now()):
		return turnSettled{Result: settledOff}
	case !s.caps.chat():
		return turnSettled{Result: settledNoCap}
	}
	if acts, gone = dropSuperseded(acts, supersededTargets(d, rec.Seq)); len(acts) == 0 {
		return turnSettled{Result: settledSuperseded, Targets: gone}
	}
	try, stop, ok := s.nextTry(d, rec.Seq, l)
	if !ok {
		return stop
	}
	if try.Bodies == nil {
		try.Bodies = map[string]actReq{}
	}
	out := turnSettled{Result: settledWritten, Targets: gone}
	for _, act := range acts {
		key := actKey(rec.CC, rec.Seq, act)
		r := settledTarget{Project: act.t.Project, Item: act.t.Item, Action: act.action}
		body, sent := try.Bodies[key]
		if !sent {
			var status int
			var built bool
			if body, built, status = s.actBody(ctx, rec, en, act, &r); !built {
				out.Targets = append(out.Targets, r)
				if status == 0 || status >= 500 || foreignRefusal(status) {
					return turnSettled{} // 카드를 못 읽음(결과 모름) · 남의 대화가 받은 거절 - 다음 정산자가 다시
				}
				if out.Result == settledWritten {
					out.Result = settledRefused // 카드 읽기의 4xx(403 포함)는 이 기록만 거절이다 - 기능을 끄지 않는다
				}
				continue
			}
			try.Bodies[key] = body
			if !l.held() || writeTurnJSON(d, rec.Seq+".try", try) != nil {
				return turnSettled{} // 본문을 못 적으면(잠금을 잃었으면) 보내지 않는다(재시도가 같은 바이트를 못 낸다)
			}
		}
		status := s.postAct(ctx, act.t.Item, body, key, &r)
		out.Targets = append(out.Targets, r)
		switch {
		case status == 0 || status >= 500 || foreignRefusal(status):
			return turnSettled{} // 결과 모름 · 남의 대화가 받은 거절 - 같은 키 · 같은 본문으로 다음 정산자가 다시 보낸다
		case status == http.StatusForbidden:
			if sent {
				out.Result = settledUnknown
				continue
			}
			out.Result = settledForbidden
			_ = setTurnOff(d, "chat", "403 "+diagCode(r.Code), s.now())
		case status == http.StatusConflict && out.Result == settledWritten:
			out.Result = settledStale
		case status >= 400 && out.Result == settledWritten:
			out.Result = settledRefused
		}
	}
	return out
}

// targetKey 는 덮기 · 완료를 재는 대상 열쇠다(프로젝트, 카드, 물은 차례).
func targetKey(t judge.ChatTarget) string {
	return t.Project + "\x00" + t.Item + "\x00" + strconv.FormatInt(t.AskedTurn, 10)
}

// supersededTargets 는 이 대화에 접수 seq 보다 늦은 **미정산** 기록이 확정(exact) · 정정(correct)으로 가리킨 대상 열쇠(targetKey)다 - 그
// 대상의 앞 답은 덮인다(마지막만 적는다 - 「A로 해」 뒤 「아니 B로 해」면 B 만). 후보는 덮지 않는다(앞 확정이 순간 장애로 밀렸을 때 다음
// 프롬프트의 후보가 그것을 지우면 안 된다), 이미 정산된 뒤 기록도 안 본다(실패로 끝났을 수 있다 - 그 순서는 서버가 순번으로 가른다).
// 판정을 미룬 기록(Wait)은 아직 대상이 없어 덮지 않는다. 읽는 보강은 미정산 · 더 늦은 것뿐이다(폴더 이름 한 번 + 그 수만큼).
func supersededTargets(d *privDir, seq string) map[string]bool {
	names, err := d.names()
	if err != nil {
		return nil
	}
	have := map[string]bool{}
	for _, n := range names {
		have[n] = true
	}
	out := map[string]bool{}
	for _, n := range names {
		later, ok := strings.CutSuffix(n, ".asks.json")
		if !ok || !turnSeqShape(later) || later <= seq || have[later+".settled.json"] {
			continue
		}
		var en turnEnrich
		if readTurnJSON(d, n, &en) != nil || (en.Match.Kind != judge.MatchExact && en.Match.Kind != judge.MatchCorrect) {
			continue
		}
		for _, a := range actsOf(en.Match) {
			out[targetKey(a.t)] = true
		}
	}
	return out
}

// dropSuperseded 는 동작 acts 가운데 덮인 대상(gone 열쇠)의 것을 빼고, 뺀 대상의 결과 줄(superseded)을 함께 돌려준다. 순수 함수다.
func dropSuperseded(acts []chatAct, gone map[string]bool) ([]chatAct, []settledTarget) {
	var keep []chatAct
	var dropped []settledTarget
	for _, a := range acts {
		if gone[targetKey(a.t)] {
			dropped = append(dropped, settledTarget{Project: a.t.Project, Item: a.t.Item, Action: a.action, Code: settledSuperseded})
			continue
		}
		keep = append(keep, a)
	}
	return keep, dropped
}

// nextTry 는 기록 seq 의 시도 하나를 센다(<seq>.try 의 N 을 올려 적는다): 보낸 본문을 못 읽으면 unknown(try_unreadable), 시도 상한
// settleTriesMax · 나이 상한 settleRetryAge 를 넘었으면 unknown(tries) 을 결과로, 세기를 못 적으면 빈 결과(다음 정산자)를 돌려준다 - 셋 다
// 거짓이다. /act 를 보내기 전과 미룬 판정의 결과 모름(물음을 못 읽음)이 이 한 셈을 쓴다. 적기 직전에 잠금 l 이 아직 제 것인지 다시 잰다
// (잃었으면 적지 않고 빈 결과 - 새로 쥔 정산자의 셈 · 보낸 본문을 덮지 않는다).
func (s *settler) nextTry(d *privDir, seq string, l *turnLock) (turnTry, turnSettled, bool) {
	var try turnTry
	if err := readTurnJSON(d, seq+".try", &try); err != nil && !errors.Is(err, os.ErrNotExist) {
		return try, turnSettled{Result: settledUnknown, Why: "try_unreadable"}, false // 보낸 본문을 모르면 같은 바이트로 못 보낸다 - 다시 안 보낸다
	}
	if try.N >= settleTriesMax || (try.N > 0 && s.now().Sub(turnSeqTime(seq)) > settleRetryAge) {
		return try, turnSettled{Result: settledUnknown, Why: "tries"}, false
	}
	try.V, try.N = turnRecordV, try.N+1
	if !l.held() || writeTurnJSON(d, seq+".try", try) != nil {
		return try, turnSettled{}, false // 시도를 못 세면 보내지 않는다(상한 · 403 을 가를 근거가 없다)
	}
	return try, turnSettled{}, true
}

// countTry 는 보내지 않고 시도 하나만 센다(상한이면 그 결과, 아니면 빈 결과 - 다음 정산자).
func (s *settler) countTry(d *privDir, seq string, l *turnLock) turnSettled {
	_, stop, _ := s.nextTry(d, seq, l)
	return stop
}

// noteDeferredConfirm 은 미룬 판정이 후보로 정산됐을 때(후보 표지를 서버에 적음) 그 확인 줄을 다음 사람 프롬프트에 실을 표지로 남긴다
// (nc-<seq>.json - 그 기록의 창에 묶은 확인 줄). 미룬 답의 UPS 는 확인 줄을 싣지 않았다 - 이 표지가 없으면 「예」로 승격할 길이 없다.
// 같은 창의 다음 사람 출처 UPS 가 이번 판정에 제 후보가 없을 때 이것을 확인 줄로 내놓는다(chat_turn.go adoptDeferredConfirm).
func (s *settler) noteDeferredConfirm(d *privDir, rec turnIntake, out turnSettled) {
	if out.Result != settledWritten {
		return
	}
	var en turnEnrich
	if readTurnJSON(d, rec.Seq+".asks.json", &en) != nil || en.Seq != rec.Seq || en.Late != enrichLateWait ||
		en.Match.Kind != judge.MatchCandidate || en.Match.Token == "" {
		return
	}
	line := judge.ConfirmLine(en.Match.Token, en.Match.Targets)
	cf := turnConfirm{V: turnRecordV, Seq: rec.Seq, Window: rec.Window,
		Cands: []judge.PendingCandidate{{Token: en.Match.Token, Targets: en.Match.Targets}}, Lines: []string{line}}
	if err := writeTurnJSON(d, deferredConfirmPrefix+rec.Seq+".json", cf); err != nil {
		s.a.log.Warn("settle: 미룬 답의 확인 줄을 못 남겼다", "reason", "deferred_confirm_write")
	}
}

// enrichLateWait 는 카드 연결을 기다린 기록에 정산자가 다시 지은 보강의 표지다(turnEnrich.Late).
const enrichLateWait = "presented_wait"

// waitState 는 미룬 판정의 결과다.
type waitState int

const (
	waitResolved waitState = iota // 판정했다(보강을 다시 적음)
	waitPending                   // 기다린 제시 기록이 아직 연결 전이고 presentWaitMax 안이다
	waitUnknown                   // 물음을 못 읽었거나 보강을 못 적었다(결과 모름 - 시도 수에 든다)
)

// resolveWait 는 판정을 미룬 기록을 판정한다(잠금 안): 기다린 제시 기록이 아직 연결 전이고 presentWaitMax 안이면 waitPending. 연결된
// 카드가 있으면 그 카드 몫 물음을 지금 원장에서 다시 읽어(asksFor) 판정한다 - 못 읽으면 waitUnknown. 제시 기록이 없으면(가지치기는 미정산
// 기록이 기다리는 제시 기록을 남긴다 - 그래도 없으면 손으로 지운 것이다) 「기록 없음」(일반 지시어 확정 0 - 안전 쪽)으로 판정한다.
func (s *settler) resolveWait(ctx context.Context, d *privDir, rec turnIntake, en turnEnrich) (turnEnrich, waitState) {
	var p turnPresented
	pr := judge.Presented{} // 제시 기록이 지워졌으면 「기록 없음」(일반 지시어 확정 0)
	if readTurnJSON(d, "p-"+en.Wait+".json", &p) == nil && p.Seq == en.Wait && p.Known {
		var wait bool
		if pr, wait = p.view(s.now()); wait {
			return en, waitPending
		}
	}
	asks := en.Asks
	if len(pr.Cards) > 0 {
		cur := s.asksFor(ctx, en.Session, rec.CC, pr.Cards[0].Project)
		switch {
		case cur == nil:
			return en, waitUnknown // 결과 모름 - 다음 정산자
		case cur.ForCC != service.AsksForCCOK:
			pr.Cards = nil // 그 대화의 증명이 지금 안 선다 - 카드 0 으로
		default:
			asks = cur
		}
	}
	out := en
	out.Asks, out.Wait, out.Late, out.ReadAt = asks, "", enrichLateWait, s.now().UTC()
	out.Match = judge.MatchChatAnswer(rec.chatPrompt(en.Pending), service.ChatAsksOf(asks), pr)
	if err := writeTurnJSON(d, rec.Seq+".asks.json", out); err != nil {
		return en, waitUnknown
	}
	return out, waitResolved
}

// actReq 는 사람 동작 요청의 본문이다(api 의 actRequest 와 같은 칸 이름 - 채팅 답 몫만).
type actReq struct {
	Project            string   `json:"project"`
	Action             string   `json:"action"`
	ExpectedRev        *int64   `json:"expected_rev"`
	ExpectedColumn     *string  `json:"expected_column"`
	ExpectedTurn       *int64   `json:"expected_turn"`
	ExpectedHumanState *string  `json:"expected_human_state"`
	Choice             string   `json:"choice"`
	Choices            []string `json:"choices,omitempty"`
	Via                string   `json:"via"`
	Interp             string   `json:"interp,omitempty"`
	Quote              string   `json:"quote,omitempty"`
	Session            string   `json:"session"`
	SessionCC          string   `json:"session_cc"`
	Seq                int64    `json:"seq"`
	ExpectMark         *int64   `json:"expect_mark"`
	OptsHash           string   `json:"opts_hash"`
	AskHash            string   `json:"ask_hash,omitempty"`
	Candidate          string   `json:"candidate,omitempty"`
	TakeQueue          bool     `json:"take_queue,omitempty"`
}

// snapshotCard 는 보강 스냅숏에서 카드 (project, item) 이다(열린 물음 · 대기열 · 최근 고름 순).
func snapshotCard(a *service.NoticeAsks, project, item string) (service.AskCard, bool) {
	if a == nil {
		return service.AskCard{}, false
	}
	for _, list := range [][]service.AskCard{a.Open, a.QueueTakeable} {
		for _, c := range list {
			if c.Project == project && c.Item == item {
				return c, true
			}
		}
	}
	for _, c := range a.RecentChosen {
		if c.Project == project && c.Item == item {
			return c.AskCard, true
		}
	}
	return service.AskCard{}, false
}

// actKey 는 사람 동작 하나의 멱등 키다: (대화, 접수 번호, 카드, 차례, 동작) - 같은 기록을 누가 몇 번 정산해도 같은 키다.
func actKey(cc, seq string, act chatAct) string {
	h := sha256.New()
	for _, v := range []string{cc, seq, act.t.Project, act.t.Item, strconv.FormatInt(act.t.AskedTurn, 10), act.action} {
		h.Write([]byte(strconv.Itoa(len(v)) + ":" + v + "\x00"))
	}
	return "fd-chat-" + hex.EncodeToString(h.Sum(nil))[:32]
}

// actBody 는 대상 하나에 처음 보낼 /act 본문이다(스냅숏의 차례 · 세대 · 보기 지문 + 지금 다시 읽은 개정 · 열 · 사람 상태). 못 지으면
// 거짓과 그 상태(0 이면 결과 모름), 까닭은 r.Code.
func (s *settler) actBody(ctx context.Context, rec turnIntake, en turnEnrich, act chatAct, r *settledTarget) (actReq, bool, int) {
	card, ok := snapshotCard(en.Asks, act.t.Project, act.t.Item)
	if !ok {
		r.Code = "not_in_snapshot"
		return actReq{}, false, http.StatusBadRequest
	}
	return s.actBodyOf(ctx, card, act, actBinding{Quote: judge.QuoteSnippet(rec.Text, en.Match.Span, judge.QuoteRunes), Session: en.Session,
		SessionCC: en.SessionCC, Seq: turnSeqNum(rec.Seq)}, r)
}

// actBinding 은 /act 본문의 대화 결박 · 인용 몫이다(답을 쓴 대화의 세션 행 · cc · 그 대화 안 순번, 가린 뒤 자른 인용).
type actBinding struct {
	Quote, Session, SessionCC string
	Seq                       int64
}

// actBodyOf 는 스냅숏 카드 card 에 보낼 /act 본문이다 - 채팅 답 정산(actBody)과 질문 도구 답(hook_askq.go)의 한 자리: 차례(view.turn) ·
// 세대 · 보기 지문 · 물음 지문은 스냅숏(사람이 답한 물음)의 값, 개정 · 열 · 사람 상태는 지금 다시 읽은 값이다. 못 지으면 거짓과 그 상태(0
// 이면 결과 모름), 까닭은 r.Code.
func (s *settler) actBodyOf(ctx context.Context, card service.AskCard, act chatAct, b actBinding, r *settledTarget) (actReq, bool, int) {
	view, status := s.itemView(ctx, act.t.Project, act.t.Item)
	if view == nil {
		r.Code = "view_unread"
		return actReq{}, false, status
	}
	turn, mark := card.View.Turn, act.t.AskedMark
	body := actReq{Project: act.t.Project, Action: act.action, ExpectedRev: &view.Rev, ExpectedColumn: &view.Column,
		ExpectedTurn: &turn, ExpectedHumanState: &view.HumanState, Choice: act.t.Choice, Via: model.HumanActViaChat,
		Interp: act.interp, Quote: b.Quote, Session: b.Session, SessionCC: b.SessionCC, Seq: b.Seq, ExpectMark: &mark,
		OptsHash: act.t.OptsHash, AskHash: card.AskHash, Candidate: act.candidate, TakeQueue: act.t.Queue && act.action != board.ActCandidate}
	if len(act.choices) > 0 {
		body.Choice, body.Choices = "", act.choices
	}
	return body, true, http.StatusOK
}

// postAct 는 대상 하나의 사람 동작 본문(처음 지은 값 그대로)을 보낸다. status 0 은 결과 모름(미도달 · 응답을 못 읽음 · 같은 키의
// 다른 본문으로 읽힌 idempotency_conflict - 써졌는지 모른다, 다시 읽는다)이다.
func (s *settler) postAct(ctx context.Context, item string, body actReq, key string, r *settledTarget) int {
	raw, _, err := s.a.cli.doWith(ctx, http.MethodPost, "/api/v1/items/"+urlPath(item)+"/act", body, key, s.reporter())
	if err == nil {
		var res service.HumanActResult
		if json.Unmarshal(raw, &res) != nil {
			return 0
		}
		r.Outcome = res.Outcome
		return http.StatusOK
	}
	var ae *APIError
	if !errors.As(err, &ae) {
		return 0
	}
	r.Code = diagCode(ae.Code)
	if ae.Status == http.StatusConflict && ae.Code == "idempotency_conflict" {
		return 0
	}
	return ae.Status
}

// itemShow 는 카드 상세(GET /api/v1/items/{id})의 항목과 표지다. 못 읽으면 빈 값과 그 상태(0 이면 결과 모름 - 다시 한다). 정산 직전의 기대값
// (itemView)과 결정 꼴 카드의 같은 id 대조(openCard)가 같이 쓴다.
func (s *settler) itemShow(ctx context.Context, project, item string) (model.Item, *board.View, int) {
	raw, err := s.a.cli.ReadFresh(ctx, "/api/v1/items/"+urlPath(item)+"?project="+url.QueryEscape(project))
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) && ae.Status < 500 {
			return model.Item{}, nil, ae.Status
		}
		return model.Item{}, nil, 0
	}
	var res struct {
		Item model.Item  `json:"item"`
		View *board.View `json:"view"`
	}
	if json.Unmarshal(raw, &res) != nil {
		return model.Item{}, nil, 0
	}
	return res.Item, res.View, http.StatusOK
}

// itemView 는 정산 직전에 다시 읽은 카드 표지다(상세의 view - 개정 · 열 · 사람 상태의 기대값). 못 읽으면 nil 과 그 상태(0 이면 결과 모름 -
// 다시 정산한다).
func (s *settler) itemView(ctx context.Context, project, item string) (*board.View, int) {
	_, v, st := s.itemShow(ctx, project, item)
	if st == http.StatusOK && v == nil {
		return nil, 0
	}
	return v, st
}

// conflictLine 은 엇갈림 한 줄이다(끝 문장은 judge 의 fd 줄 정형 꼬리와 짝이다).
func conflictLine(item string) string {
	return "[fd 답 엇갈림] " + clip(item, 80) + " 는 이미 다른 답으로 확정됐다 - 채팅 답은 엇갈림으로만 남겼다. 바꾸려면 보드 「정정」"
}

// noteConflicts 는 엇갈림(보드 · 다른 대화가 먼저 고른 카드)을 다음 UPS 가 대화에 한 번 알릴 줄로 남긴다 - 줄마다 파일 하나
// (conflictNoteName - n-<답 번호>-<카드 지문>.json)이다. 같은 카드의 줄은 같은 이름이라 알리기 전에 또 적혀도 하나다. 한 파일에 합쳐 쓰면 UPS 가 그
// 파일을 읽은 뒤 · 지우기 전에 자식이 새 줄을 합쳐 다시 쓴 것을 UPS 가 지워 새 줄을 잃는다(readSettleNotes 는 읽은 파일만 지운다 - 새
// 이름의 파일은 다음 UPS 가 읽는다). 질문 도구는 한 기록의 질문 여럿이 한 답 번호를 나누고 자식 여럿에 걸쳐 적힐 수 있다.
func (s *settler) noteConflicts(d *privDir, seq string, out turnSettled) {
	for _, t := range out.Targets {
		if t.Outcome != service.OutcomeConflict {
			continue
		}
		_ = writeTurnJSON(d, conflictNoteName(seq, t.Item), []string{conflictLine(t.Item)})
	}
}

// conflictNoteName 은 답 번호 seq 의 카드 item 엇갈림 줄 파일 이름이다(카드 id 는 지문으로 - 파일 이름에 남의 글자를 싣지 않는다). 순수 함수다.
func conflictNoteName(seq, item string) string {
	sum := sha256.Sum256([]byte(item))
	return "n-" + seq + "-" + hex.EncodeToString(sum[:8]) + ".json"
}

// sweep 은 이 기기 · 이 서버의 정산 색인(open.json)에서 밀린 기록(접수 뒤 sweepAge 넘음 - 보강 없는 기록 포함)을 정산한다 - 대화를 가리지
// 않는다(답하고 창을 닫은 대화도 다음 사람 활동 · 다음 SessionStart 가 잇는다). 읽는 것은 색인 하나와 고른 기록뿐이다(폴더를 다 훑지
// 않는다). 한 번에 sweepBudget 안, 정산한 기록 sweepMax 개 · 실제로 보낸 전달 보고 줄 sweepMax 개 - 둘은 예산을 따로 센다(결과 모름 ·
// 거절이 되풀이되는 출력 시도 줄이 색인 앞에 서도 그 뒤 밀린 답의 정산을 굶기지 않는다). 결과 파일이 있거나 기록이 없어진 줄은 색인에서
// 빼고, turnKeepAge 를 넘은 줄은 닫는다(expireRecord - 「연결할 카드 미확인」 표지 뒤 지움 - 그 표지는 곧바로 그 기록의 세션 행으로 올린다,
// sweepMarks. 가지치기가 남긴 표지는 다음 훑기의 폴더 다시 찾기가 올린다). 그다음 잠잠한 대화 폴더를 가지치기한다
// (pruneIdle). skip 은 이미 정산한 「cc/seq」 다.
func (s *settler) sweep(ctx context.Context, skip string) {
	ctx, cancel := context.WithTimeout(ctx, sweepBudget)
	defer cancel()
	root, err := turnRoot(s.state, s.server)
	if err != nil {
		return
	}
	defer root.close()
	done, sent, now := 0, 0, s.now()
	indexed := readOpenIndex(root)
	work := append(indexed, rescanFolders(root, indexed, s.endpoint, now)...)
	for _, o := range work {
		if done >= sweepMax && sent >= sweepMax || ctx.Err() != nil {
			break
		}
		if o.Emit != "" && sent >= sweepMax || o.Emit == "" && done >= sweepMax {
			continue
		}
		if o.CC+"/"+o.Seq == skip && o.Emit == "" || now.Sub(turnSeqTime(o.Seq)) < sweepAge {
			continue
		}
		d, err := checkDirAt(root, o.CC)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				_ = openIndexDrop(s.state, s.server, o.CC, o.Seq)
				if o.Emit != "" {
					_ = openIndexDropEmit(s.state, s.server, o.CC, o.Emit)
				}
			}
			continue
		}
		if o.Emit != "" {
			if s.sweepEmit(ctx, d, o) {
				sent++
			}
			d.close()
			continue
		}
		if o.Askq != "" { // 끝난 대화의 못 적은 질문 도구 답(askqSweepRef) - 그 기록의 세션 행으로 답만 잇는다
			if s.sweepAskq(ctx, d, o.CC, o.Askq) {
				done++
				s.sweepMarks(ctx, d, o.CC) // 써졌는지 모름이 정해졌으면 그 표지를 곧바로(askqWriteUnlinked)
			}
			d.close()
			continue
		}
		if o.Marks { // 끝난 대화에 남은 미확인 표지(lateMarksPending) - 그 표지의 세션 행으로 올린다
			if s.sweepMarks(ctx, d, o.CC) {
				done++
			}
			d.close()
			continue
		}
		_, inErr := d.stat(o.Seq + ".in.json")
		_, stErr := d.stat(o.Seq + ".settled.json")
		switch {
		case errors.Is(inErr, os.ErrNotExist) || stErr == nil:
			_ = openIndexDrop(s.state, s.server, o.CC, o.Seq)
		case now.Sub(turnSeqTime(o.Seq)) >= turnKeepAge:
			if expireRecord(d, o.Seq, now) {
				_ = openIndexDrop(s.state, s.server, o.CC, o.Seq)
				s.sweepMarks(ctx, d, o.CC) // 방금 남긴 미확인 표지를 그 기록의 세션 행으로
			}
		case s.settleRecord(ctx, d, o.Seq) != "":
			done++
		}
		d.close()
	}
	if ctx.Err() == nil {
		pruneIdle(root, now)
	}
}

// sweepEmit 은 훑기의 출력 시도 줄 o 하나를 보고한다(전달 보고가 켜졌을 때). .emit 이 없어졌으면(보고가 끝남 · 가지치기) 줄을 빼고, 수명을
// 넘었으면(emitExpired - 처음 실은 접수부터 turnKeepAge) 꺼졌어도 기록과 줄을 뺀다. 실제로 전달 보고를 보냈을 때만 참이다(훑기의 전달
// 보고 상한에 든다) - 다 보고하고 수령 표지만 기다리는 줄 · 지문이 다른 줄 · 표지가 꺼진 서버의 줄이 상한을 먹으면 그 뒤 출력 시도 줄이
// 영영 안 닿는다.
func (s *settler) sweepEmit(ctx context.Context, d *privDir, o openRef) bool {
	var e emitRecord
	switch err := readTurnJSON(d, o.Emit+".emit", &e); {
	case errors.Is(err, os.ErrNotExist):
		_ = openIndexDropEmit(s.state, s.server, o.CC, o.Emit)
		return false
	case err == nil && emitExpired(e, s.now()):
		_ = d.remove(o.Emit + ".emit")
		_ = openIndexDropEmit(s.state, s.server, o.CC, o.Emit)
		return false
	}
	if !s.deliveryOn() {
		return false
	}
	sent := s.reportDelivery(ctx, d, o.Emit)
	if _, err := d.stat(o.Emit + ".emit"); errors.Is(err, os.ErrNotExist) {
		_ = openIndexDropEmit(s.state, s.server, o.CC, o.Emit)
	}
	return sent
}

// spawnSettle 은 이번 접수의 정산 자식을 띄운다(기다리지 않는다). 자식은 같은 저장소 자리(dir)에서 떠 같은 서버를 고른다.
func (a *App) spawnSettle(server, cc, seq, dir string) {
	a.spawnSettleArgs([]string{"--server", server, "--cc", cc, "--seq", seq}, dir)
}

// startSweep 은 SessionStart 가 이 기기의 밀린 기록 훑기 자식을 띄운다(`--sweep` - 기다리지 않는다). 판정은 로컬뿐이다(정산 색인에 접수
// 뒤 sweepAge 넘은 줄이 있나) - 이 대화의 cc 와 무관하다: 답하고 창을 닫아 다시 열지 않는 대화의 기록을 다른 대화의 시작이 잇는다. 기기
// 단위 문턱: 마지막으로 띄운 지 sweepAge 안이면 안 띄운다(sweep.at - 창 여럿이 한꺼번에 열려도 훑기 자식은 하나다).
func (a *App) startSweep(dir string) {
	server := a.cli.Endpoint.Server
	if !agentSupported || a.harness != model.HarnessClaude || JudgeServerName(server) != nil || a.cli.Endpoint.Refuse != "" {
		return
	}
	state, now := agentRoot(a.env, homeDir(a.env)), a.now()
	if !openIndexDue(state, server, now) || !sweepMarkDue(state, server, now) {
		return
	}
	a.spawnSettleArgs([]string{"--server", server, "--sweep"}, dir)
}

// sweepMarkDue 는 SessionStart 훑기의 기기 단위 문턱이다: 마지막으로 띄운 때(서버 폴더의 sweep.at)가 sweepAge 안이면 거짓, 아니면 지금
// 시각을 적고 참이다(못 적으면 거짓 - 문턱을 못 세우면 띄우지 않는다, 다음 UPS 자식의 훑기가 잇는다).
func sweepMarkDue(state, server string, now time.Time) bool {
	root, err := turnRoot(state, server)
	if err != nil {
		return false
	}
	defer root.close()
	var at time.Time
	if readTurnJSON(root, sweepMarkFile, &at) == nil && now.Sub(at) < sweepAge && !at.After(now.Add(time.Minute)) {
		return false
	}
	return writeTurnJSON(root, sweepMarkFile, now.UTC()) == nil
}

// spawnSettleArgs 는 정산 자식 하나를 띄운다(UPS · Stop 이 같은 한 자리 - 인자는 고르는 몫만).
func (a *App) spawnSettleArgs(pick []string, dir string) {
	if dir == "" {
		dir, _ = os.Getwd()
	}
	args := append([]string{"hook", "settle", "--background"}, pick...)
	if a.harness != "" {
		args = append(args, "--harness", a.harness)
	}
	if err := settleSpawn(args, dir); err != nil {
		a.log.Warn("정산 자식을 못 띄웠다", "reason", "spawn_failed")
	}
}
