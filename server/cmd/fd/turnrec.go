package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/window"
)

// 채팅 답의 로컬 기록 - 사람이 친 프롬프트 원문을 이 기기에만 남기고(접수), 그 프롬프트가 본 이 대화 몫 물음을 덧붙이고(보강), 직전 응답이
// 사람에게 내놓은 것(제시)을 적는다. 정산(settle.go)은 이 기록만 읽어 원장에 쓴다.
//
//	<상태>/turns/<서버 이름>/<cc>/<seq>.in.json      접수(UserPromptSubmit, 네트워크 전) - **가린** 원문 2,000룬 · 해시 · 출처 · 사람 손
//	<상태>/turns/<서버 이름>/<cc>/<seq>.asks.json    보강(UserPromptSubmit, notices 뒤) - 물음 스냅숏 · 제시 · 판정 · 그 UPS 의 출력
//	<상태>/turns/<서버 이름>/<cc>/<seq>.settled.json 정산 결과(UPS 의 로컬 정산 none · off, 분리 자식 · Stop · 훑기, 가지치기의 expired)
//	<상태>/turns/<서버 이름>/<cc>/<seq>.lock         정산 잠금(O_EXCL, 소유 토큰 - 내 것일 때만 놓는다)
//	<상태>/turns/<서버 이름>/<cc>/<seq>.try          보낸 시도 수와 동작마다 처음 보낸 /act 본문(같은 키 재시도는 같은 바이트 - settle.go)
//	<상태>/turns/<서버 이름>/<cc>/p-<seq>.json       제시 기록(Stop 이 쓰고 그 자식이 카드를 채운다 - stop_turn.go, 응답을 보여 준 창에 묶임)
//	<상태>/turns/<서버 이름>/<cc>/s-<seq>.json       Stop 이 자식에게 넘긴 일(연 결정 · 응답 글 - 자식이 끝에 지운다)
//	<상태>/turns/<서버 이름>/<cc>/<seq>.s4           그 접수의 사람 턴에서 「[fd 질문 꼴]」로 이미 한 번 막았다(O_EXCL)
//	<상태>/turns/<서버 이름>/<cc>/ask.json           질문 표지(계측 - 덮어씀, 다음 사람 출처 프롬프트가 지운다)
//	<상태>/turns/<서버 이름>/<cc>/confirm-<창>.json  아직 확정 안 된 확인 줄(창마다 하나 - 그 창의 다음 사람 출처 프롬프트가 거둔다, 서버
//	                                                 상태와 무관하게. 창을 모르면 · 옛 판은 confirm.json)
//	<상태>/turns/<서버 이름>/<cc>/n-<seq>.json       정산이 대화에 알릴 한 줄(엇갈림 - 다음 UPS 가 한 번 싣고 지운다)
//	<상태>/turns/<서버 이름>/<cc>/nc-<seq>.json      미룬 답이 후보로 정산된 확인 줄(그 창의 다음 사람 출처 UPS 가 확인 줄로 내놓고 지운다)
//	<상태>/turns/<서버 이름>/<cc>/u-<seq>.json       「연결할 카드 미확인」 표지(보강 없는 답 · 7일 넘은 미정산 - settle_bare.go)
//	<상태>/turns/<서버 이름>/<cc>/<id>.emit          보드 답 출력 시도(delivery.go)
//	<상태>/turns/<서버 이름>/<cc>/chat.off           서버가 /act 를 403 으로 거절해 그 대화에서 끈 채팅 답(turnOffTTL 동안 - 지나면 다시 잰다)
//	<상태>/turns/<서버 이름>/caps.json               서버 능력 표지 캐시(chatCaps)
//	<상태>/turns/<서버 이름>/open.json               정산할 기록 색인(사람 출처 접수 때 올리고 정산하면 뺀다 - 훑기는 이것만 읽는다,
//	                                                 turnkeep.go)
//
// ★ 폴더는 0700 · 파일은 0600, 마디마다 심볼릭을 안 따라간다(privDir - 받는 곳 파일과 같은 한 벌). 쓰기는 임시 파일 → fsync → rename(접수는
//   link - 같은 이름이 있으면 서지 않는다).
// ★ 원문은 이 기기 밖으로 안 나간다. 원장에는 가린 뒤 자른 60자(judge.QuoteSnippet)만 간다. 디스크에도 가린 원문만 쓴다(intakeText).
// ★ 같은 대화(cc)를 두 창에서 재개하면 한 폴더를 함께 쓴다. 접수 · 제시 기록 · 확인 줄에는 그것을 쓴 창(turnWindowOf - 하네스 pid 와 그
//   시작 시각)을 적고, 판정은 같은 창의 제시 기록만 읽는다(presentedFor). 창을 못 가리면 제시 기록을 「없음」으로 읽는다 - 일반 지시어는
//   확정하지 않는다(안전 쪽).
// ★ 접수는 fd 프로젝트가 묶인 실행에서만(turnScope), 채팅 답이 꺼진 것을 알면 원문 없이(꺼짐 표지 off 와 함께), 두 기능이 다 꺼진 것을
//   알면 아예 안 한다. 남는 기록은 가지치기(turnkeep.go)가 정산된 것 최근 turnKeepSettled 개 · 미정산 turnKeepAge 로 묶는다.

const (
	turnsDirName  = "turns"
	turnTextRunes = 2000            // 접수가 남기는 원문 룬 상한
	turnFileMax   = 1 << 20         // 기록 파일 하나의 읽기 상한
	turnLockStale = 2 * time.Minute // 정산 잠금이 이보다 오래면 죽은 정산자의 것으로 본다
	turnLockWait  = 200 * time.Millisecond
	capsTTL       = 10 * time.Minute // 능력 표지 캐시의 수명
	capsProbe     = time.Second      // UPS 가 능력 표지를 새로 물을 때의 하위 기한(prompt 신호 몫을 남긴다)
	// turnOffTTL 은 403 으로 끈 기능(chat.off)이 꺼진 채 머무는 시간이다. 지나면 다음 쓰기가 다시 잰다(해제 길 - 서버가
	// 토큰을 바꿨거나 권한을 고쳤으면 그때 켜진다). 공용 토큰 배포는 한 시간에 /act 403 한 번을 더 받는다 - 원장 변화 0 이다.
	turnOffTTL  = time.Hour
	turnRecordV = 1
)

// presentWaitMax 는 Stop 이 카드를 열 일을 자식에게 넘긴 제시 기록이 카드 연결을 기다리는 상한이다(제시 기록 번호 = Stop 시각부터). 그
// 안의 답은 미정산으로 두고 연결된 뒤 정산한다. 넘으면 연결 안 된 제시 기록은 카드 0 으로 읽는다(자식이 죽었거나 카드 열기가 거절됨 -
// 일반 지시어는 확정하지 않는다). 자식 기한 settleChildDeadline 을 넘는다(시작 때의 값 - 시험이 자식 기한을 줄여도 그대로다).
var presentWaitMax = settleChildDeadline + 10*time.Second

// turnRand 는 접수 번호의 무작위 몫이다(시험이 겹치는 값을 넣어 O_EXCL 을 잰다).
var turnRand io.Reader = rand.Reader

// turnIntake 는 접수 기록이다. Text 는 가린 원문(넘으면 앞 2,000룬 + Truncated - intakeText), NoText 면 채팅 답이 꺼져 원문을 안 남겼다
// (Text 가 빔), SHA256 · Runes 는 전체 원문의 것이다. Origin · Human 은 접수 때의 출처 · 사람 손 판정, Transcript ·
// TranscriptSize 는 그 대화 기록 자리와 접수 때의 크기(수령 표지는 그 뒤에서 찾는다)다.
type turnIntake struct {
	V         int                `json:"v"`
	Seq       string             `json:"seq"`
	CC        string             `json:"cc"`
	Server    string             `json:"server"`
	At        time.Time          `json:"at"`
	Text      string             `json:"text"`
	Truncated bool               `json:"truncated"`
	NoText    bool               `json:"no_text,omitempty"`
	SHA256    string             `json:"sha256"`
	Runes     int                `json:"runes"`
	Origin    judge.Origin       `json:"origin"`
	Human     judge.HumanVerdict `json:"human"`
	// HumanVia 는 사람 손 판정의 근거 낱말이다(judge 의 HumanVia* - 보드 세션 줄의 사람 손 표지로 올린다). 옛 판의 기록에는 없다(올리지 않는다).
	HumanVia       string `json:"human_via,omitempty"`
	Transcript     string `json:"transcript,omitempty"`
	TranscriptSize int64  `json:"transcript_size"`
	Window         string `json:"window,omitempty"` // 프롬프트를 받은 창(turnWindowOf - 못 가리면 빈 글)
	// Endpoint 는 접수한 실행의 서버 주소 · 토큰 지문이다(endpointPrint). 정산 · 보고는 같은 지문의 실행만 한다 - FD_URL · FD_TOKEN 을 덮은
	// 셸의 훑기가 남의 기록을 엉뚱한 서버 · 주체로 정산하지 않게.
	Endpoint string `json:"endpoint,omitempty"`
}

// turnEnrich 는 보강 기록이다. Session · SessionCC 는 정산이 쓰기에 실을 대화(세션 행 id 와 그 행을 연 cc), Asks 는 notices 가 준 이 대화 몫
// 물음 그대로(사람이 답한 대상 - 차례 · 세대 · 보기 지문은 이 값), Presented 는 판정에 쓴 제시 기록 번호(없으면 빈 글), Pending 은 그때
// 내놓아 있던 확인 줄, Match 는 판정, Chat 은 채팅 답 정산이 켜졌었나, Emits 는 그 UPS 가 낸 보드 답 표지다. Late 는 UPS 가 아니라 정산자가
// 보강 없는 기록에 늦게 지은 보강 · 카드 연결을 기다린 기록에 다시 지은 보강의 표지다(settle_bare.go · settle.go - 접수 뒤에 읽은 물음이라
// 다음 기록의 「접수 전」 근거가 아니다). ReadAt 은 그 물음을 받은 때(notices 응답 뒤 - 스냅숏 시각의 위 끝), Wait 는 판정을 미룬 제시 기록
// 번호다(그 응답의 카드 연결이 끝나기 전에 온 답 - 정산이 연결 뒤 다시 판정한다).
type turnEnrich struct {
	V         int                      `json:"v"`
	Seq       string                   `json:"seq"`
	Session   string                   `json:"session"`
	SessionCC string                   `json:"session_cc"`
	Asks      *service.NoticeAsks      `json:"asks,omitempty"`
	Presented string                   `json:"presented,omitempty"`
	Pending   []judge.PendingCandidate `json:"pending,omitempty"`
	Match     judge.ChatMatch          `json:"match"`
	Chat      bool                     `json:"chat"`
	Emits     []string                 `json:"emits,omitempty"`
	Late      string                   `json:"late,omitempty"`
	ReadAt    time.Time                `json:"read_at,omitempty"`
	Wait      string                   `json:"wait,omitempty"`
}

// turnPresented 는 제시 기록이다(직전 응답이 사람에게 내놓은 것 - Stop 이 쓴다). Window 는 그 응답을 보여 준 창, Await 는 Stop 이 카드를
// 열거나 찾을 일을 자식에게 넘겼다(카드는 자식이 채운다), Linked 는 자식이 그 일을 다 끝내고 카드를 채웠다(찾은 카드가 0 장이어도),
// FilledAt 은 자식이 카드를 채울 때 물음을 읽은 때다(그 카드 차례가 그때 열려 있었다는 근거 - settle_bare.go).
type turnPresented struct {
	V        int       `json:"v"`
	Seq      string    `json:"seq"`
	Window   string    `json:"window,omitempty"`
	Await    bool      `json:"await,omitempty"`
	Linked   bool      `json:"linked,omitempty"`
	FilledAt time.Time `json:"filled_at,omitempty"`
	judge.Presented
}

// view 는 판정이 읽을 제시 기록과 「카드 연결을 기다리는 중」이다: 카드 일을 넘겼는데 아직 연결 전이면, presentWaitMax 안은 기다림(wait),
// 넘었으면 카드 0 으로 읽는다(채워진 카드가 일부여도 - 연결을 다 못 끝낸 카드 묶음은 사람이 본 묶음이 아니다).
func (p turnPresented) view(now time.Time) (judge.Presented, bool) {
	pr := p.Presented
	if !p.Await || p.Linked {
		return pr, false
	}
	if now.Sub(turnSeqTime(p.Seq)) < presentWaitMax {
		return pr, true
	}
	pr.Cards = nil
	return pr, false
}

// turnConfirm 은 내놓은 확인 줄이다(Seq 는 그 후보를 낸 접수, Lines 는 Cands 와 같은 순서로 주입한 글 그대로, Window 는 그 줄을 받은 창).
type turnConfirm struct {
	V      int                      `json:"v"`
	Seq    string                   `json:"seq"`
	Window string                   `json:"window,omitempty"`
	Cands  []judge.PendingCandidate `json:"cands"`
	Lines  []string                 `json:"lines"`
}

// newTurnSeq 는 접수 번호다: <받은 시각 ns 19자리>-<무작위 4바이트 hex>. 글자 순서가 시각 순서다.
func newTurnSeq(at time.Time) (string, error) {
	var b [4]byte
	if _, err := io.ReadFull(turnRand, b[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%019d-%s", at.UnixNano(), hex.EncodeToString(b[:])), nil
}

// turnSeqNum 은 접수 번호의 시각 몫이다(원장의 순번 - /act 의 seq · 프롬프트 머리). 꼴이 아니면 0 이다.
func turnSeqNum(seq string) int64 {
	head, _, ok := strings.Cut(seq, "-")
	if !ok || len(head) != 19 {
		return 0
	}
	n, err := strconv.ParseInt(head, 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// turnSeqShape 는 접수 번호 꼴인가다(파일 이름에서 읽은 값을 다시 이름으로 쓰기 전에 잰다).
func turnSeqShape(seq string) bool {
	head, tail, ok := strings.Cut(seq, "-")
	if !ok || len(tail) != 8 || turnSeqNum(seq) == 0 || len(head) != 19 {
		return false
	}
	_, err := hex.DecodeString(tail)
	return err == nil
}

// turnRoot 는 서버 하나의 접수 폴더 묶음(<상태>/turns/<서버 이름>)을 재고(없으면 만든다) 연다.
func turnRoot(state, server string) (*privDir, error) {
	if err := JudgeServerName(server); err != nil {
		return nil, err
	}
	return openPrivDir(state, turnsDirName, server)
}

// turnDir 은 대화 cc 의 접수 폴더를 재고(없으면 만든다) 연다.
func turnDir(state, server, cc string) (*privDir, error) {
	if !ccShape.MatchString(cc) {
		return nil, fmt.Errorf("대화 id 꼴이 아니다(%d자)", len(cc))
	}
	root, err := turnRoot(state, server)
	if err != nil {
		return nil, err
	}
	defer root.close()
	return root.sub(cc)
}

// intakeText 는 접수가 남길 원문이다: 늘 전체를 가린 뒤(auth.RedactSecrets) 상한 turnTextRunes 룬을 넘으면 앞을 자른다(가림 → 자름 - 자른 뒤
// 가리면 경계에 걸친 비밀의 앞부분이 가림을 피한다). 짧은 프롬프트도 가린다 - 「password: …」 한 줄도 디스크에 원값으로 안 남긴다.
func intakeText(prompt string) (text string, truncated bool) {
	r := []rune(auth.RedactSecrets(prompt))
	if len(r) <= turnTextRunes {
		return string(r), false
	}
	return string(r[:turnTextRunes]), true
}

// chatPrompt 는 접수 rec 를 판정 입력으로 옮긴다(pending 은 그 창에 내놓아 있던 확인 줄 후보).
func (rec turnIntake) chatPrompt(pending []judge.PendingCandidate) judge.ChatPrompt {
	return judge.ChatPrompt{Text: rec.Text, Truncated: rec.Truncated, Origin: rec.Origin, Human: rec.Human, CC: rec.CC, Seq: rec.Seq,
		Pending: pending}
}

// newIntake 는 프롬프트 하나의 접수 기록이다(번호는 writeIntake 가 정한다).
func newIntake(prompt, cc, server string, at time.Time, origin judge.Origin, human judge.HumanVerdict, transcript string) turnIntake {
	text, cut := intakeText(prompt)
	sum := sha256.Sum256([]byte(prompt))
	rec := turnIntake{V: turnRecordV, CC: cc, Server: server, At: at.UTC(), Text: text, Truncated: cut,
		SHA256: hex.EncodeToString(sum[:]), Runes: utf8.RuneCountInString(prompt), Origin: origin, Human: human, Transcript: transcript}
	if transcript != "" {
		if fi, err := os.Stat(transcript); err == nil && fi.Mode().IsRegular() {
			rec.TranscriptSize = fi.Size()
		}
	}
	return rec
}

// writeIntake 는 접수 기록을 새 번호로 만든다(O_EXCL - 같은 번호가 이미 있으면 새 번호로 다시 고른다, 네 번까지). 만든 번호를 돌려준다.
func writeIntake(d *privDir, rec turnIntake) (string, error) { return writeIntakeAfter(d, rec, nil) }

// writeIntakeAfter 는 writeIntake 에 「접수 파일을 만들기 **전에** 그 번호로 할 일」(reserve - 정산 색인 올리기)을 더한 것이다. reserve 가
// 실패하면 접수하지 않는다. 접수와 색인 사이에 죽어도(SIGKILL) 접수만 있고 색인에 없는 기록이 남지 않는다 - 색인만 있고 접수가 없는 줄은
// 훑기가 sweepAge 뒤 뺀다.
func writeIntakeAfter(d *privDir, rec turnIntake, reserve func(seq string) error) (string, error) {
	for range 4 {
		seq, err := newTurnSeq(rec.At)
		if err != nil {
			return "", err
		}
		if reserve != nil {
			if err := reserve(seq); err != nil {
				return "", err
			}
		}
		rec.Seq = seq
		buf, err := json.Marshal(rec)
		if err != nil {
			return "", err
		}
		switch err := d.writeExclusive(seq+".in.json", buf); {
		case err == nil:
			return seq, nil
		case !errors.Is(err, os.ErrExist):
			return "", err
		}
	}
	return "", errors.New("접수 번호가 네 번 겹쳤다")
}

// readTurnJSON 은 d 안의 기록 하나를 읽는다(없으면 os.ErrNotExist).
func readTurnJSON(d *privDir, name string, v any) error {
	b, err := d.read(name, turnFileMax)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// writeTurnJSON 은 d 안의 기록 하나를 fsync 해 바꾼다.
func writeTurnJSON(d *privDir, name string, v any) error {
	buf, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return d.writeDurable(name, buf)
}

// turnSeqs 는 d 안의 접수 번호 전부다(글자 순 = 시각 순).
func turnSeqs(d *privDir) ([]string, error) {
	names, err := d.names()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range names {
		if seq, ok := strings.CutSuffix(n, ".in.json"); ok && turnSeqShape(seq) {
			out = append(out, seq)
		}
	}
	return out, nil
}

// presentedPick 은 접수 하나의 판정에 쓸 제시 기록이다: pr(없으면 Known 거짓), 그 번호, 그 응답의 카드 연결을 기다리는 중인가(wait).
type presentedPick struct {
	pr   judge.Presented
	seq  string
	wait bool
}

// presentedScan 은 presentedFor 가 같은 창의 바로 앞 접수를 찾을 때 읽는 접수 수 상한이다(넘으면 그 자리를 바로 앞 접수로 본다 - 안전 쪽).
const presentedScan = 32

// presentedFor 는 창 win 이 받은 접수 seq 의 판정에 쓸 제시 기록이다: 이 대화에서 **같은 창**의 마지막 제시 기록이 그 창의 **바로 앞
// 접수 뒤**에 쓰였을 때만(그 사이 그 창의 Stop 이 돌아 직전 응답을 적었다). 같은 cc 를 재개한 다른 창의 제시 기록은 읽지 않는다 - 그 창의
// 사람이 본 물음이 아니다. 창을 못 가렸으면(win 빈 글) 늘 「기록 없음」이다(Known 거짓 - 일반 지시어는 확정하지 않는다). 바로 앞 접수는
// 창이 같거나 창을 모르는(옛 판이 쓴) 접수다 - 모르는 접수를 앞 접수로 쳐야 낡은 제시 기록을 덜 고른다(안전 쪽).
func presentedFor(d *privDir, seq, win string, now time.Time) presentedPick {
	if win == "" {
		return presentedPick{}
	}
	names, err := d.names()
	if err != nil {
		return presentedPick{}
	}
	var intakes, prez []string
	for _, n := range names {
		if s, ok := strings.CutSuffix(n, ".in.json"); ok && turnSeqShape(s) && s < seq {
			intakes = append(intakes, s)
		}
		if s, ok := strings.CutPrefix(n, "p-"); ok {
			if s, ok = strings.CutSuffix(s, ".json"); ok && turnSeqShape(s) && s < seq {
				prez = append(prez, s)
			}
		}
	}
	sort.Strings(intakes)
	sort.Strings(prez)
	prev := ""
	for i, looked := len(intakes)-1, 0; i >= 0; i, looked = i-1, looked+1 {
		var rec turnIntake
		if looked >= presentedScan || readTurnJSON(d, intakes[i]+".in.json", &rec) != nil || rec.Window == win || rec.Window == "" {
			prev = intakes[i]
			break
		}
	}
	for i := len(prez) - 1; i >= 0 && prez[i] > prev; i-- {
		var p turnPresented
		if readTurnJSON(d, "p-"+prez[i]+".json", &p) != nil || p.Seq != prez[i] || p.Window != win {
			continue
		}
		if !p.Known {
			return presentedPick{}
		}
		pr, wait := p.view(now)
		return presentedPick{pr: pr, seq: prez[i], wait: wait}
	}
	return presentedPick{}
}

// writePresented 는 제시 기록 p.Seq 를 쓴다(Stop 이 직전 응답을 적고, 그 Stop 의 자식이 같은 번호에 카드를 채운다 - stop_turn.go). 번호는
// Stop 이 그 응답을 받은 때라 다음 접수보다 앞이다(presentedFor 가 그 순서로 고른다).
func writePresented(d *privDir, p turnPresented) error {
	p.V, p.Known = turnRecordV, true
	return writeTurnJSON(d, "p-"+p.Seq+".json", p)
}

// confirmLegacyName 은 창을 모르는 확인 줄 · 옛 판이 쓴 확인 줄(대화당 하나)의 자리다.
const confirmLegacyName = "confirm.json"

// confirmName 은 창 win 의 확인 줄 파일이다(창마다 하나 - 같은 cc 를 재개한 다른 창의 새 후보가 이 창에 내놓은 줄을 덮지 않는다). 창을
// 모르면(빈 글) 옛 자리다. 창 식별자는 이 기기가 지은 꼴(ccShape)일 때만 이름에 쓴다 - 아니면 빈 글(확인 줄을 안 적는다).
func confirmName(win string) string {
	switch {
	case win == "":
		return confirmLegacyName
	case ccShape.MatchString(win):
		return "confirm-" + win + ".json"
	}
	return ""
}

// isConfirmName 은 확인 줄 파일 이름인가다(가지치기).
func isConfirmName(n string) bool {
	return n == confirmLegacyName || strings.HasPrefix(n, "confirm-") && strings.HasSuffix(n, ".json")
}

// readConfirm 은 창 win 에 내놓아 있는 확인 줄과 그 파일 이름이다(없거나 못 읽거나 다른 창의 줄이면 빈 값 - 그 창의 사람이 본 줄이
// 아니다). 창 자리에 없으면 옛 판이 쓴 대화당 하나 자리에서 그 창의 줄을 읽는다(섞인 판).
func readConfirm(d *privDir, win string) (turnConfirm, string) {
	for _, name := range []string{confirmName(win), confirmLegacyName} {
		var c turnConfirm
		if name != "" && readTurnJSON(d, name, &c) == nil && c.Window == win {
			return c, name
		}
	}
	return turnConfirm{}, ""
}

// writeConfirm 은 확인 줄 c 를 그 창(c.Window)의 자리에 쓴다(창 식별자가 이름에 못 쓰는 꼴이면 쓰지 않는다 - 「예」 승격 0, 안전 쪽).
func writeConfirm(d *privDir, c turnConfirm) error {
	name := confirmName(c.Window)
	if name == "" {
		return errors.New("확인 줄 자리를 못 지었다")
	}
	return writeTurnJSON(d, name, c)
}

// harnessProcOf 는 이 훅을 띄운 하네스 프로세스다: 조상 사슬로 검증한 하네스 pid(CLAUDE_PID - 사람 손 판정과 같은 관측)와 그 프로세스의 시작
// 시각(window.LaunchedOf). /clear 를 넘어 같다(같은 하네스 프로세스). 못 가리면(하네스를 못 잼 · 시작 시각을 못 읽는 플랫폼) 0 과 빈 글이다.
// 채팅 답의 창 식별(turnWindowOf)과 대화 비콘(conv_beacon.go)이 이 하나로 창을 잰다. 시험이 바꿔 끼운다(시험 프로세스 안의 훅에는 하네스
// 조상이 없다).
var harnessProcOf = func(a *App) (pid int, started string) {
	pid = a.human().Claude.PID
	if pid <= 0 && a.human().Config.Legacy { // 끄는 손잡이면 사람 손 판정이 하네스를 안 쟀다 - 창 식별만 따로 잰다
		env, _ := a.env("CLAUDE_PID")
		pid = probeClaude(env).PID
	}
	if pid <= 0 {
		return 0, ""
	}
	started, err := window.LaunchedOf(pid)
	if err != nil || strings.TrimSpace(started) == "" {
		return 0, ""
	}
	return pid, started
}

// turnWindowOf 는 이 훅을 띄운 대화 창의 식별자다: 그 창 좌표(harnessWindow - 하네스 pid · 시작 시각 · pid 표)의 창 식별(windowIDOf). 같은 cc 를
// 재개한 다른 창과는 다르다. 못 가리면 빈 글이다. 시험이 바꿔 끼운다.
var turnWindowOf = func(a *App) string {
	k := a.harnessWindow()
	if !k.Valid() {
		return ""
	}
	return windowIDOf(k)
}

// turnOff 는 그 대화에서 기능(chat)이 꺼져 있나다(서버 403 - 정산이 적는다). 끈 지 turnOffTTL 이 지났으면 꺼짐이 아니다
// (해제 길 - 다음 쓰기가 다시 잰다). 못 읽는 표지는 꺼짐으로 본다(닫힌 쪽).
func turnOff(d *privDir, feature string, now time.Time) bool {
	var off struct {
		At time.Time `json:"at"`
	}
	if err := readTurnJSON(d, feature+".off", &off); err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	return !off.At.IsZero() && now.Sub(off.At) < turnOffTTL
}

// setTurnOff 는 그 대화에서 기능을 끈다(까닭은 코드 한 토막만).
func setTurnOff(d *privDir, feature, why string, at time.Time) error {
	return writeTurnJSON(d, feature+".off", map[string]any{"why": why, "at": at.UTC()})
}

// lockTurn 은 접수 seq 의 정산 잠금을 O_EXCL 로 쥔다(내용은 이 쥠의 무작위 토큰 - link 로 놓아 내용째 원자로 선다). 남이 쥐었으면 거짓이다.
// 오래된 잠금(turnLockStale)과 쥔 프로세스가 없어진 잠금(내용의 pid 가 이 기기에 없음 - SIGKILL 로 죽은 정산자)은 한 번 걷고 다시 잰다
// (pid 가 다른 프로세스로 다시 쓰였으면 살아 있는 쪽으로 읽혀 turnLockStale 을 기다린다 - 안전 쪽). 놓기는 돌려준 함수다 - 잠금이 아직 내
// 토큰일 때만 지운다.
//
// ★ 걷기 · 놓기는 「이름을 무작위 자리로 옮기고 → 옮긴 것의 내용을 잰다 → 아니면 되돌린다」다(takeLock). 「재고 → 지우기」는 그 사이 남이
// 새로 쥔 잠금을 지운다(두 정산자가 같은 낡은 잠금을 걷으면 늦은 쪽이 앞 쪽의 새 잠금을 지웠다).
func lockTurn(d *privDir, seq string, now time.Time) (func(), bool) {
	l, ok := takeTurnLock(d, seq, now)
	if !ok {
		return nil, false
	}
	return l.release, true
}

// turnLock 은 쥔 정산 잠금이다(lockTurn). release 는 놓기(아직 제 토큰일 때만 지운다), held 는 잠금이 아직 제 토큰인가다 - 낡은 잠금 걷기
// (takeLock)가 옮긴 잠금을 제자리로 못 되돌리면(그 틈에 남이 새로 쥠) 원래 쥔 쪽은 잠금을 잃는다. 정산자는 기록을 쓰기 직전에 held 로 잰다.
type turnLock struct {
	d    *privDir
	name string
	mine []byte
}

func (l *turnLock) release() { takeLock(l.d, l.name, l.mine) }

func (l *turnLock) held() bool {
	got, err := l.d.read(l.name, 256)
	return err == nil && string(got) == string(l.mine)
}

// takeTurnLock 은 lockTurn 의 몸이다(쥔 잠금을 돌려준다).
func takeTurnLock(d *privDir, seq string, now time.Time) (*turnLock, bool) {
	name := seq + ".lock"
	var tok [8]byte
	if _, err := io.ReadFull(rand.Reader, tok[:]); err != nil {
		return nil, false
	}
	mine := []byte(fmt.Sprintf("%s %d %s\n", hex.EncodeToString(tok[:]), os.Getpid(), now.UTC().Format(time.RFC3339Nano)))
	for try := 0; try < 2; try++ {
		err := d.writeExclusive(name, mine)
		if err == nil {
			return &turnLock{d: d, name: name, mine: mine}, true
		}
		if !errors.Is(err, os.ErrExist) || try > 0 {
			return nil, false
		}
		fi, serr := d.stat(name)
		if serr != nil {
			return nil, false
		}
		old, rerr := d.read(name, 256)
		if rerr != nil || (now.Sub(fi.ModTime()) < turnLockStale && !lockHolderGone(old)) || !takeLock(d, name, old) {
			return nil, false
		}
	}
	return nil, false
}

// lockHolderGone 은 잠금 내용(lockTurn 이 쓴 「토큰 pid 시각」)의 pid 가 이 기기에 없나다. 이 프로세스 자신 · 못 읽는 내용은 거짓이다.
func lockHolderGone(content []byte) bool {
	f := strings.Fields(string(content))
	if len(f) < 2 {
		return false
	}
	pid, err := strconv.Atoi(f[1])
	if err != nil || pid <= 0 || pid == os.Getpid() {
		return false
	}
	return processGone(pid)
}

// takeLock 은 잠금 name 의 내용이 want 일 때만 지운다: 무작위 자리로 옮겨(rename - 한 쪽만 선다) 옮긴 것을 재고, 다르면(그 사이 남이 새로
// 쥠) 제자리로 되돌린다(link - 그 사이 또 새 잠금이 섰으면 덮지 않는다). 지웠으면 참이다.
func takeLock(d *privDir, name string, want []byte) bool {
	var raw [6]byte
	if _, err := io.ReadFull(rand.Reader, raw[:]); err != nil {
		return false
	}
	grave := name + ".gone-" + hex.EncodeToString(raw[:])
	if renameAt(d, name, grave) != nil {
		return false
	}
	got, err := d.read(grave, 256)
	if err == nil && string(got) == string(want) {
		_ = d.remove(grave)
		return true
	}
	_ = linkAt(d, grave, name)
	_ = d.remove(grave)
	return false
}

// chatCaps 는 채팅 답 · 보드 답 전달에 쓰는 서버 능력 표지다(/healthz 의 같은 이름 칸). At 은 잰 때(캐시 수명 capsTTL).
type chatCaps struct {
	At          time.Time `json:"at"`
	Asks        bool      `json:"asks"`
	ActBinding  bool      `json:"act_binding"`
	Deliveries  bool      `json:"deliveries"`
	ChatAnswers bool      `json:"chat_answers"`
	ActAskHash  bool      `json:"act_ask_hash"`
	AskTool     bool      `json:"ask_tool"`
	// SessionMarks 는 대화 표지 올리기(session_marks.go)의 표지다. 옛 판이 쓴 캐시에는 칸이 없다(거짓 - 올리지 않는다).
	SessionMarks bool `json:"session_marks"`
	// WorkerRuns 는 작업자 run 표시 보고(hook_worker_run.go)의 표지다. 옛 판이 쓴 캐시에는 칸이 없다(거짓 - 보내지 않는다).
	WorkerRuns bool `json:"worker_runs"`
}

// chat 은 채팅 답 정산을 켤 표지가 다 섰나다(물음 · 결박 · 서버 몫 · 물음 지문 대조).
func (c chatCaps) chat() bool { return c.Asks && c.ActBinding && c.ChatAnswers && c.ActAskHash }

// askTool 은 질문 도구 카드(hook_askq.go)를 켤 표지가 섰나다 - 채팅 답 정산의 표지 전부(답을 같은 /act 결박으로 적는다)와 질문 도구 꼴.
func (c chatCaps) askTool() bool { return c.chat() && c.AskTool }

// delivery 는 보드 답 전달을 켤 표지가 섰나다.
func (c chatCaps) delivery() bool { return c.Asks && c.Deliveries }

// capsOf 는 /healthz 응답의 능력 표지다.
func capsOf(h healthzResponse, at time.Time) chatCaps {
	return chatCaps{At: at.UTC(), Asks: h.Asks, ActBinding: h.ActBinding, Deliveries: h.Deliveries, ChatAnswers: h.ChatAnswers,
		ActAskHash: h.ActAskHash, AskTool: h.AskTool, SessionMarks: h.SessionMarks, WorkerRuns: h.WorkerRuns}
}

// readCaps 는 캐시된 능력 표지다(수명 안일 때만).
func readCaps(root *privDir, now time.Time) (chatCaps, bool) {
	var c chatCaps
	if err := readTurnJSON(root, "caps.json", &c); err != nil || c.At.IsZero() || now.Sub(c.At) > capsTTL || c.At.After(now.Add(time.Minute)) {
		return chatCaps{}, false
	}
	return c, true
}
