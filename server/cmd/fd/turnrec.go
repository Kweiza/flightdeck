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
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
)

// 채팅 답의 로컬 기록 - 사람이 친 프롬프트 원문을 이 기기에만 남기고(접수), 그 프롬프트가 본 이 대화 몫 물음을 덧붙이고(보강), 직전 응답이
// 사람에게 내놓은 것(제시)을 적는다. 정산(settle.go)은 이 기록만 읽어 원장에 쓴다.
//
//	<상태>/turns/<서버 이름>/<cc>/<seq>.in.json      접수(UserPromptSubmit, 네트워크 전) - 원문 2,000룬 · 해시 · 출처 · 사람 손
//	<상태>/turns/<서버 이름>/<cc>/<seq>.asks.json    보강(UserPromptSubmit, notices 뒤) - 물음 스냅숏 · 제시 · 판정 · 그 UPS 의 출력
//	<상태>/turns/<서버 이름>/<cc>/<seq>.settled.json 정산 결과(분리 자식 · Stop · SessionStart 훑기)
//	<상태>/turns/<서버 이름>/<cc>/<seq>.lock · .try  정산 잠금(O_EXCL) · 쓰기를 한 번 보냈다는 표지(같은 키 재시도의 403 을 가른다)
//	<상태>/turns/<서버 이름>/<cc>/p-<seq>.json       제시 기록(Stop 이 쓰고 그 자식이 카드를 채운다 - stop_turn.go)
//	<상태>/turns/<서버 이름>/<cc>/s-<seq>.json       Stop 이 자식에게 넘긴 일(연 결정 · 응답 글 - 자식이 끝에 지운다)
//	<상태>/turns/<서버 이름>/<cc>/<seq>.s4           그 접수의 사람 턴에서 S4 로 이미 한 번 막았다(O_EXCL)
//	<상태>/turns/<서버 이름>/<cc>/ask.json           질문 표지(계측 - 덮어씀, 다음 사람 출처 프롬프트가 지운다)
//	<상태>/turns/<서버 이름>/<cc>/confirm.json       아직 확정 안 된 확인 줄(다음 사람 출처 프롬프트까지 매 UPS 에 싣는다)
//	<상태>/turns/<서버 이름>/<cc>/n-<seq>.json       정산이 대화에 알릴 한 줄(엇갈림 - 다음 UPS 가 한 번 싣고 지운다)
//	<상태>/turns/<서버 이름>/<cc>/<id>.emit          보드 답 출력 시도(delivery.go)
//	<상태>/turns/<서버 이름>/<cc>/chat.off · deliveries.off  서버가 403 으로 거절해 그 대화에서 끈 기능
//	<상태>/turns/<서버 이름>/caps.json               서버 능력 표지 캐시(chatCaps)
//
// ★ 폴더는 0700 · 파일은 0600, 마디마다 심볼릭을 안 따라간다(privDir - 받는 곳 파일과 같은 한 벌). 쓰기는 임시 파일 → fsync → rename(접수는
//   link - 같은 이름이 있으면 서지 않는다).
// ★ 원문은 이 기기 밖으로 안 나간다. 원장에는 가린 뒤 자른 60자(judge.QuoteSnippet)만 간다.

const (
	turnsDirName  = "turns"
	turnTextRunes = 2000            // 접수가 남기는 원문 룬 상한
	turnFileMax   = 1 << 20         // 기록 파일 하나의 읽기 상한
	turnLockStale = 2 * time.Minute // 정산 잠금이 이보다 오래면 죽은 정산자의 것으로 본다
	turnLockWait  = 200 * time.Millisecond
	capsTTL       = 10 * time.Minute // 능력 표지 캐시의 수명
	turnRecordV   = 1
)

// turnRand 는 접수 번호의 무작위 몫이다(시험이 겹치는 값을 넣어 O_EXCL 을 잰다).
var turnRand io.Reader = rand.Reader

// turnIntake 는 접수 기록이다. Text 는 원문(2,000룬 이하면 그대로, 넘으면 **가린 뒤** 앞 2,000룬 + Truncated - 자른 뒤 가리면 경계에 걸친
// 비밀의 앞부분이 가림을 피한다), SHA256 · Runes 는 전체 원문의 것이다. Origin · Human 은 접수 때의 출처 · 사람 손 판정, Transcript ·
// TranscriptSize 는 그 대화 기록 자리와 접수 때의 크기(수령 표지는 그 뒤에서 찾는다)다.
type turnIntake struct {
	V              int                `json:"v"`
	Seq            string             `json:"seq"`
	CC             string             `json:"cc"`
	Server         string             `json:"server"`
	At             time.Time          `json:"at"`
	Text           string             `json:"text"`
	Truncated      bool               `json:"truncated"`
	SHA256         string             `json:"sha256"`
	Runes          int                `json:"runes"`
	Origin         judge.Origin       `json:"origin"`
	Human          judge.HumanVerdict `json:"human"`
	Transcript     string             `json:"transcript,omitempty"`
	TranscriptSize int64              `json:"transcript_size"`
}

// turnEnrich 는 보강 기록이다. Session · SessionCC 는 정산이 쓰기에 실을 대화(세션 행 id 와 그 행을 연 cc), Asks 는 notices 가 준 이 대화 몫
// 물음 그대로(사람이 답한 대상 - 차례 · 세대 · 보기 지문은 이 값), Presented 는 판정에 쓴 제시 기록 번호(없으면 빈 글), Pending 은 그때
// 내놓아 있던 확인 줄, Match 는 판정, Chat 은 채팅 답 정산이 켜졌었나, Emits 는 그 UPS 가 낸 보드 답 표지다.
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
}

// turnPresented 는 제시 기록이다(직전 응답이 사람에게 내놓은 것 - C9 의 Stop 이 쓴다).
type turnPresented struct {
	V   int    `json:"v"`
	Seq string `json:"seq"`
	judge.Presented
}

// turnConfirm 은 내놓은 확인 줄이다(Seq 는 그 후보를 낸 접수, Line 은 주입한 글 그대로).
type turnConfirm struct {
	V     int                      `json:"v"`
	Seq   string                   `json:"seq"`
	Cands []judge.PendingCandidate `json:"cands"`
	Lines []string                 `json:"lines"`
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

// intakeText 는 접수가 남길 원문이다: 상한 안이면 그대로, 넘으면 전체를 가린 뒤 앞 turnTextRunes 룬(가림 → 자름).
func intakeText(prompt string) (text string, truncated bool) {
	if utf8.RuneCountInString(prompt) <= turnTextRunes {
		return prompt, false
	}
	r := []rune(auth.RedactSecrets(prompt))
	if len(r) > turnTextRunes {
		r = r[:turnTextRunes]
	}
	return string(r), true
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
func writeIntake(d *privDir, rec turnIntake) (string, error) {
	for range 4 {
		seq, err := newTurnSeq(rec.At)
		if err != nil {
			return "", err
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

// presentedFor 는 접수 seq 의 판정에 쓸 제시 기록이다: 이 대화의 마지막 제시 기록이 **바로 앞 접수 뒤**에 쓰였을 때만(그 사이 Stop 이 돌아
// 직전 응답을 적었다). 아니면 「기록 없음」(Known 거짓 - 일반 지시어는 확정하지 않는다).
func presentedFor(d *privDir, seq string) (judge.Presented, string) {
	names, err := d.names()
	if err != nil {
		return judge.Presented{}, ""
	}
	prev, last := "", ""
	for _, n := range names {
		if s, ok := strings.CutSuffix(n, ".in.json"); ok && turnSeqShape(s) && s < seq {
			prev = s
		}
		if s, ok := strings.CutPrefix(n, "p-"); ok {
			if s, ok = strings.CutSuffix(s, ".json"); ok && turnSeqShape(s) && s < seq {
				last = s
			}
		}
	}
	if last == "" || last < prev {
		return judge.Presented{}, ""
	}
	var p turnPresented
	if err := readTurnJSON(d, "p-"+last+".json", &p); err != nil || !p.Known {
		return judge.Presented{}, ""
	}
	return p.Presented, last
}

// writePresented 는 제시 기록 seq 를 쓴다(Stop 이 직전 응답을 적고, 그 Stop 의 자식이 같은 번호에 카드를 채운다 - stop_turn.go). 번호는
// Stop 이 그 응답을 받은 때라 다음 접수보다 앞이다(presentedFor 가 그 순서로 고른다).
func writePresented(d *privDir, seq string, pr judge.Presented) error {
	pr.Known = true
	return writeTurnJSON(d, "p-"+seq+".json", turnPresented{V: turnRecordV, Seq: seq, Presented: pr})
}

// readConfirm 은 내놓아 있는 확인 줄이다(없거나 못 읽으면 빈 값).
func readConfirm(d *privDir) turnConfirm {
	var c turnConfirm
	if err := readTurnJSON(d, "confirm.json", &c); err != nil {
		return turnConfirm{}
	}
	return c
}

// turnOff 는 그 대화에서 기능(chat · deliveries)이 꺼졌나다(서버 403 - 정산이 적는다).
func turnOff(d *privDir, feature string) bool {
	_, err := d.stat(feature + ".off")
	return err == nil
}

// setTurnOff 는 그 대화에서 기능을 끈다(까닭은 코드 한 토막만).
func setTurnOff(d *privDir, feature, why string, at time.Time) error {
	return writeTurnJSON(d, feature+".off", map[string]any{"why": why, "at": at.UTC()})
}

// lockTurn 은 접수 seq 의 정산 잠금을 O_EXCL 로 쥔다. 남이 쥐었으면 거짓이다(오래된 잠금은 죽은 정산자의 것이라 한 번 걷고 다시 잰다).
// 놓기는 돌려준 함수다.
func lockTurn(d *privDir, seq string, now time.Time) (func(), bool) {
	name := seq + ".lock"
	for try := 0; try < 2; try++ {
		f, err := d.open(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			fmt.Fprintf(f, "%d %s\n", os.Getpid(), now.UTC().Format(time.RFC3339Nano))
			f.Close()
			return func() { _ = d.remove(name) }, true
		}
		if !errors.Is(err, os.ErrExist) || try > 0 {
			return nil, false
		}
		fi, serr := d.stat(name)
		if serr != nil || now.Sub(fi.ModTime()) < turnLockStale {
			return nil, false
		}
		_ = d.remove(name)
	}
	return nil, false
}

// chatCaps 는 채팅 답 · 보드 답 전달에 쓰는 서버 능력 표지다(/healthz 의 같은 이름 칸). At 은 잰 때(캐시 수명 capsTTL).
type chatCaps struct {
	At          time.Time `json:"at"`
	Asks        bool      `json:"asks"`
	ActBinding  bool      `json:"act_binding"`
	Deliveries  bool      `json:"deliveries"`
	ChatAnswers bool      `json:"chat_answers"`
}

// chat 은 채팅 답 정산을 켤 표지가 다 섰나다(물음 · 결박 · 서버 몫).
func (c chatCaps) chat() bool { return c.Asks && c.ActBinding && c.ChatAnswers }

// delivery 는 보드 답 전달을 켤 표지가 섰나다.
func (c chatCaps) delivery() bool { return c.Asks && c.Deliveries }

// capsOf 는 /healthz 응답의 능력 표지다.
func capsOf(h healthzResponse, at time.Time) chatCaps {
	return chatCaps{At: at.UTC(), Asks: h.Asks, ActBinding: h.ActBinding, Deliveries: h.Deliveries, ChatAnswers: h.ChatAnswers}
}

// readCaps 는 캐시된 능력 표지다(수명 안일 때만).
func readCaps(root *privDir, now time.Time) (chatCaps, bool) {
	var c chatCaps
	if err := readTurnJSON(root, "caps.json", &c); err != nil || c.At.IsZero() || now.Sub(c.At) > capsTTL || c.At.After(now.Add(time.Minute)) {
		return chatCaps{}, false
	}
	return c, true
}
