package main

import (
	"errors"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
)

// 채팅 답 로컬 기록의 수명 - 정산 색인(훑기가 읽는 단 하나의 목록)과 가지치기(정산된 기록 최근 n개 · 미정산 7일).
//
// ★ 어디서 도나 · 비용 상한:
//   - UPS 접수(intakePrompt): 그 대화 폴더 하나만 가지치기한다(pruneConv - 폴더 읽기 한 번 + 지우기 pruneRemoveMax 개).
//   - 정산 자식의 훑기(sweep): 색인(open.json)에서 정산할 기록을 고르고(sweepMax 개 · sweepBudget), 그다음 오래 잠잠한 대화 폴더(폴더
//     시각이 turnKeepAge 넘음)를 pruneIdleMax 개까지 가지치기한다(서버 폴더 읽기 한 번 + 대화 폴더마다 stat 한 번). 다 지운 폴더는 걷는다.
// ★ 미정산이 turnKeepAge 를 넘으면 「연결할 카드 미확인 표지(사람 출처만) → 정산 표지(settled expired) → 지우기」 순서로 닫는다
//   (expireRecord). 정산 색인(사람 출처 접수가 올림)에 있는 것은 훑기가, 없는 것은 대화 폴더 가지치기가 닫는다. 둘 다 로컬이다(UPS 의
//   가지치기도 네트워크를 안 쓴다).

const (
	// turnKeepSettled 는 대화마다 남기는 정산된 기록 수다. 판정이 다시 읽는 것은 바로 앞 접수(presentedFor · lastIntake)와 미정산 기록뿐이라
	// 나머지는 「최근 몇 턴이 왜 이렇게 적혔나」를 이 기기에서 볼 재료다 - 짧은 작업 한 판의 사람 턴을 덮는 16 개로 묶는다.
	turnKeepSettled = 16
	turnKeepAge     = 7 * 24 * time.Hour // 미정산 기록 · 잠잠한 대화 폴더 · 묵은 표지의 수명(설계 「미정산 7일」)
	turnScrapAge    = time.Hour          // Stop 의 일 파일 · 잠금 무덤 · 임시 파일의 수명(자식 기한 settleChildDeadline 을 넉넉히 넘는다)
	pruneRemoveMax  = 256                // 가지치기 한 번에 지우는 파일 수
	pruneIdleMax    = 4                  // 훑기 한 번에 가지치기하는 잠잠한 대화 폴더 수
	openIndexMax    = 512                // 정산 색인의 줄 수(넘으면 오래된 것부터 뺀다 - 그 기록은 훑기의 폴더 다시 찾기 rescanFolders 가 찾는다)
	openIndexFile   = "open.json"
	rescanDirs      = 4             // 훑기 한 번에 다시 찾는 대화 폴더 수(rescanFolders - 커서로 돌아가며 모든 폴더에 닿는다)
	rescanFile      = "rescan.json" // 폴더 다시 찾기의 커서(마지막으로 본 대화 폴더 이름)
	sweepMarkFile   = "sweep.at"    // SessionStart 가 훑기 자식을 마지막으로 띄운 때(파일 시각 - 기기 단위 문턱 sweepAge)
)

// settledExpired 는 미정산인 채 turnKeepAge 를 넘어 지운 기록의 표지다(지우기 직전에 쓴다).
const settledExpired = "expired"

// writeSettled 는 정산 결과를 적는다(번호 · 시각을 채운다).
func writeSettled(d *privDir, seq string, out turnSettled, now time.Time) error {
	out.V, out.Seq, out.At = turnRecordV, seq, now.UTC()
	return writeTurnJSON(d, seq+".settled.json", out)
}

// settleLocal 은 네트워크 없이 정해지는 정산(쓸 것 없음 · 꺼짐)을 잠금 아래 적는다. 이미 정산됐거나 남이 쥐었으면 그대로 둔다.
func settleLocal(d *privDir, seq, result string, now time.Time) {
	release, ok := lockTurn(d, seq, now)
	if !ok {
		return
	}
	defer release()
	if _, err := d.stat(seq + ".settled.json"); err == nil {
		return
	}
	_ = writeSettled(d, seq, turnSettled{Result: result}, now)
}

// convWork 는 대화 폴더에 정산 자식이 할 일(보강 있는 미정산 기록 · 보고할 보드 답 출력 시도)이 있나다(UPS · Stop 이 자식을 띄울지 가른다).
func convWork(d *privDir) bool {
	names, err := d.names()
	if err != nil {
		return false
	}
	have := map[string]bool{}
	for _, n := range names {
		have[n] = true
	}
	for _, n := range names {
		if id, ok := strings.CutSuffix(n, ".emit"); ok && deliveryIDShape(id) {
			return true
		}
		if seq, ok := strings.CutSuffix(n, ".asks.json"); ok && turnSeqShape(seq) && have[seq+".in.json"] && !have[seq+".settled.json"] {
			return true
		}
	}
	return false
}

// ── 정산 색인 ──

// openRef 는 정산 색인 한 줄이다: 사람 출처 미정산 기록(보강이 아직 없는 것 포함 - Emit 빈 글) 또는 보고할 보드 답 출력 시도(Emit = 전달
// 줄 id, Seq = 그 보드 답을 실은 접수 - 나이를 그 번호로 잰다). 출력 시도도 색인에 오른다 - 보드 답을 실은 뒤 보고 자식이 죽고 그 창이
// 닫혀도 다른 대화의 훑기가 수령 · 닫기를 잇는다.
//
// ★ 섞인 판: Emit 을 모르는 옛 판은 출력 시도 줄을 같은 (cc, seq) 의 접수 줄로 읽는다 - 그 접수는 정산됐으니 옛 훑기가 줄을 빼고, 옛 판이
//
//	색인을 다시 쓰면 Emit 이 빠진다. 그 출력 시도는 .emit 파일로 남아 새 판 훑기의 폴더 다시 찾기(rescanFolders)가 잇는다.
//
// Askq 는 폴더 다시 찾기만 내는 질문 도구 줄이다(askqSweepRef - 끝난 대화의 못 적은 도구 답, Seq 는 빈 글). Marks 도 폴더 다시 찾기만 내는
// 줄이다: 그 대화 폴더에 기기 훑기가 올릴 미확인 표지가 있다(lateMarksPending - sweepMarks, Seq 는 빈 글). 둘 다 색인에는 넣지 않는다.
type openRef struct {
	CC    string `json:"cc"`
	Seq   string `json:"seq"`
	Emit  string `json:"emit,omitempty"`
	Askq  string `json:"askq,omitempty"`
	Marks bool   `json:"marks,omitempty"`
}

type openIndex struct {
	V    int       `json:"v"`
	Open []openRef `json:"open"`
}

// readOpenIndex 는 서버 폴더 root 의 정산 색인이다(없거나 못 읽으면 빈 목록 - 색인은 길잡이다: 빠진 기록도 그 대화의 Stop 자식이 정산한다).
func readOpenIndex(root *privDir) []openRef {
	var ix openIndex
	if readTurnJSON(root, openIndexFile, &ix) != nil {
		return nil
	}
	out := ix.Open[:0]
	for _, o := range ix.Open {
		if ccShape.MatchString(o.CC) && turnSeqShape(o.Seq) && (o.Emit == "" || deliveryIDShape(o.Emit)) {
			out = append(out, o)
		}
	}
	return out
}

// editOpenIndex 는 서버 폴더 잠금 아래 색인을 읽고-고쳐-쓴다(번호 순 · 상한 openIndexMax).
func editOpenIndex(state, server string, edit func([]openRef) []openRef) error {
	root, err := turnRoot(state, server)
	if err != nil {
		return err
	}
	defer root.close()
	return withDirLock(root, turnLockWait, func() error {
		open := edit(readOpenIndex(root))
		sort.Slice(open, func(i, j int) bool { return open[i].Seq < open[j].Seq })
		if len(open) > openIndexMax {
			open = open[len(open)-openIndexMax:]
		}
		return writeTurnJSON(root, openIndexFile, openIndex{V: turnRecordV, Open: open})
	})
}

// openIndexAdd 는 정산할 기록 하나를 색인에 올린다.
func openIndexAdd(state, server, cc, seq string) error {
	return openIndexPut(state, server, openRef{CC: cc, Seq: seq})
}

// openIndexAddEmit 은 보고할 보드 답 출력 시도(전달 줄 id, 실은 접수 seq)를 색인에 올린다(같은 id 는 한 줄 - 가장 늦게 실은 접수로).
func openIndexAddEmit(state, server, cc, seq, id string) error {
	return editOpenIndex(state, server, func(open []openRef) []openRef {
		return append(dropRef(open, openRef{CC: cc, Emit: id}), openRef{CC: cc, Seq: seq, Emit: id})
	})
}

// openIndexPut 은 줄 o 를 색인에 올린다(같은 줄이 있으면 그대로).
func openIndexPut(state, server string, o openRef) error {
	return editOpenIndex(state, server, func(open []openRef) []openRef {
		if slices.Contains(open, o) {
			return open
		}
		return append(open, o)
	})
}

// openIndexDrop 은 기록 하나를 색인에서 뺀다(정산했거나 기록이 없어졌다). 같은 번호의 출력 시도 줄은 남긴다.
func openIndexDrop(state, server, cc, seq string) error {
	return editOpenIndex(state, server, func(open []openRef) []openRef { return dropRef(open, openRef{CC: cc, Seq: seq}) })
}

// openIndexDropEmit 은 출력 시도 줄 하나(대화 cc 의 전달 줄 id)를 색인에서 뺀다(보고가 끝났거나 .emit 이 없어졌다).
func openIndexDropEmit(state, server, cc, id string) error {
	return editOpenIndex(state, server, func(open []openRef) []openRef { return dropRef(open, openRef{CC: cc, Emit: id}) })
}

// dropRef 는 open 에서 key 에 맞는 줄을 뺀 것이다: Emit 이 있으면 (cc, emit) 출력 시도 줄, 없으면 (cc, seq) 접수 줄. 순수 함수다.
func dropRef(open []openRef, key openRef) []openRef {
	out := open[:0]
	for _, o := range open {
		hit := o.CC == key.CC && (key.Emit != "" && o.Emit == key.Emit || key.Emit == "" && o.Emit == "" && o.Seq == key.Seq)
		if !hit {
			out = append(out, o)
		}
	}
	return out
}

// openIndexDue 는 색인에 훑을 때가 된(접수 뒤 sweepAge 넘은) 기록이 있나다 - UPS 가 할 일 없는 프롬프트에도 자식을 띄울지 가른다.
func openIndexDue(state, server string, now time.Time) bool {
	root, err := turnRoot(state, server)
	if err != nil {
		return false
	}
	defer root.close()
	for _, o := range readOpenIndex(root) {
		if now.Sub(turnSeqTime(o.Seq)) >= sweepAge {
			return true
		}
	}
	return false
}

// rescanCursor 는 폴더 다시 찾기의 커서다.
type rescanCursor struct {
	V     int    `json:"v"`
	After string `json:"after"`
}

// rescanFolders 는 서버 폴더 root 아래 대화 폴더를 커서(rescan.json) 다음부터 rescanDirs 개 돌며(끝에 닿으면 앞으로 돈다) 색인 밖에 남은
// 일을 다시 찾는다: 접수 뒤 sweepAge 넘은 미정산 사람 출처 기록(색인 상한 openIndexMax 에서 밀려난 줄 · 색인 쓰기를 놓친 기록)과 출력 시도
// 기록(.emit - 옛 판이 색인에서 뺀 줄), 그리고 이 실행(지문 endpoint)이 이을 질문 도구 답 · 올릴 미확인 표지(strayWork). indexed 는 지금
// 색인의 줄이다(이미 있는 것은 빼고 낸다). 비용은 폴더 이름 읽기 한 번 + 대화 폴더 rescanDirs 개의 이름 읽기 + 후보 접수 읽기다. 커서를
// 마지막으로 본 폴더로 옮긴다.
func rescanFolders(root *privDir, indexed []openRef, endpoint string, now time.Time) []openRef {
	names, err := root.names()
	if err != nil {
		return nil
	}
	var convs []string
	for _, n := range names {
		if ccShape.MatchString(n) {
			convs = append(convs, n)
		}
	}
	if len(convs) == 0 {
		return nil
	}
	sort.Strings(convs)
	var cur rescanCursor
	_ = readTurnJSON(root, rescanFile, &cur)
	start := sort.SearchStrings(convs, cur.After)
	if start < len(convs) && convs[start] == cur.After {
		start++
	}
	var out []openRef
	last := cur.After
	for i := 0; i < min(rescanDirs, len(convs)); i++ {
		cc := convs[(start+i)%len(convs)]
		last = cc
		d, err := checkDirAt(root, cc)
		if err != nil {
			continue
		}
		for _, o := range strayWork(d, cc, endpoint, now) {
			if o.Askq != "" || o.Marks || !slices.ContainsFunc(indexed, func(x openRef) bool { return x.CC == o.CC && x.Emit == o.Emit && (o.Emit != "" || x.Seq == o.Seq) }) {
				out = append(out, o)
			}
		}
		d.close()
	}
	_ = writeTurnJSON(root, rescanFile, rescanCursor{V: turnRecordV, After: last})
	return out
}

// strayWork 는 대화 폴더 d(대화 cc)에 남은 정산 · 보고 일이다: 접수 뒤 sweepAge 넘은 미정산 사람 출처 기록과 출력 시도 기록(번호는 그
// 보드 답을 마지막으로 실은 접수 - 실은 접수가 없는 기록은 건너뛴다), 그리고 이 실행(지문 endpoint)의 몫인 것 둘 - 그 대화의 자식 창을 지난
// 못 적은 질문 도구 답(askqSweepRef)과 세션 행이 적힌 안 올린 미확인 표지(lateMarksPending).
func strayWork(d *privDir, cc, endpoint string, now time.Time) []openRef {
	names, err := d.names()
	if err != nil {
		return nil
	}
	have := map[string]bool{}
	for _, n := range names {
		have[n] = true
	}
	out := askqSweepRef(d, cc, endpoint, now)
	if lateMarksPending(d, endpoint) {
		out = append(out, openRef{CC: cc, Marks: true})
	}
	for _, n := range names {
		if id, ok := strings.CutSuffix(n, ".emit"); ok && deliveryIDShape(id) {
			var e emitRecord
			if readTurnJSON(d, n, &e) == nil && len(e.Seqs) > 0 && turnSeqShape(e.Seqs[len(e.Seqs)-1]) {
				out = append(out, openRef{CC: cc, Seq: e.Seqs[len(e.Seqs)-1], Emit: id})
			}
			continue
		}
		seq, ok := strings.CutSuffix(n, ".in.json")
		if !ok || !turnSeqShape(seq) || have[seq+".settled.json"] || now.Sub(turnSeqTime(seq)) < sweepAge {
			continue
		}
		var rec turnIntake
		if readTurnJSON(d, n, &rec) == nil && rec.Seq == seq && rec.Origin == judge.OriginHuman && !rec.NoText {
			out = append(out, openRef{CC: cc, Seq: seq})
		}
	}
	return out
}

// turnSeqTime 은 접수 번호의 시각이다.
func turnSeqTime(seq string) time.Time { return time.Unix(0, turnSeqNum(seq)) }

// ── 가지치기 ──

// recordSuffixes 는 접수 번호 하나에 딸린 파일 꼬리다. 지울 때는 접수(.in.json)를 맨 먼저 지운다 - 중간에 죽어도 「접수 있음 · 정산 없음」
// (다시 정산될 꼴)이 남지 않는다. 남은 꼬리는 다음 가지치기가 짝 없는 것으로 걷는다.
var recordSuffixes = []string{".in.json", ".asks.json", ".settled.json", ".try", ".s4"}

// pruneConv 는 대화 폴더 d 를 가지치기한다: 미정산이 turnKeepAge 를 넘으면 표지 뒤 지우고(expireRecord - 정산된 기록을 걷기 **전에**: 그
// 판정이 앞 보강 · 제시 기록을 근거로 읽는다), 정산된 기록은 최근 turnKeepSettled 개 · turnKeepAge 안만 남기고, 짝 잃은 꼬리 · 읽힐 일
// 없는 제시 기록 · 묵은 일 파일 · 표지 · 잠금 무덤 · 임시 파일을 걷는다. 미정산 기록이 판정에 읽을 근거(바로 앞 접수들 · 창마다 그 앞
// 마지막 제시 기록 - 미룬 판정이 기다리는 제시 기록이 이것이다)는 그 기록이 닫힐 때까지 남긴다. 한 번에 pruneRemoveMax 개.
// 남은 기록 파일 수를 돌려준다(0 이면 폴더를 걷어도 된다).
func pruneConv(d *privDir, now time.Time) int {
	names, err := d.names()
	if err != nil {
		return -1
	}
	budget := pruneRemoveMax
	rm := func(name string) {
		if budget > 0 && d.remove(name) == nil {
			budget--
		}
	}
	have := map[string]bool{}
	for _, n := range names {
		have[n] = true
	}
	var seqs, presented []string
	for _, n := range names {
		if seq, ok := strings.CutSuffix(n, ".in.json"); ok && turnSeqShape(seq) {
			seqs = append(seqs, seq)
		}
		if s, ok := strings.CutPrefix(n, "p-"); ok {
			if s, ok = strings.CutSuffix(s, ".json"); ok && turnSeqShape(s) {
				presented = append(presented, s)
			}
		}
	}
	sort.Strings(seqs)
	sort.Strings(presented)
	for _, seq := range seqs {
		if budget > 0 && !have[seq+".settled.json"] && now.Sub(turnSeqTime(seq)) >= turnKeepAge && expireRecord(d, seq, now) {
			budget -= len(recordSuffixes)
		}
	}
	// 지금 남은 기록: 정산된 것 · 미정산(근거를 지킬 것).
	var live, settled, open []string
	for _, seq := range seqs {
		if _, err := d.stat(seq + ".in.json"); err != nil {
			continue
		}
		live = append(live, seq)
		if _, err := d.stat(seq + ".settled.json"); err == nil {
			settled = append(settled, seq)
		} else {
			open = append(open, seq)
		}
	}
	keep := map[string]bool{}
	for i, seq := range settled {
		if i >= len(settled)-turnKeepSettled && now.Sub(turnSeqTime(seq)) < turnKeepAge {
			keep[seq] = true
		}
	}
	if len(open) > 0 { // 가장 오래된 미정산의 바로 앞 접수들(eachPriorEnrich · presentedFor 가 읽는 범위)
		i := sort.SearchStrings(live, open[0])
		for j := max(0, i-turnKeepSettled); j < i; j++ {
			keep[live[j]] = true
		}
	}
	for _, seq := range settled {
		if budget <= 0 || keep[seq] {
			continue
		}
		if fi, err := d.stat(seq + ".lock"); err == nil && now.Sub(fi.ModTime()) < turnLockStale {
			continue // 누가 쥐고 있다 - 다음에
		}
		for _, suf := range recordSuffixes {
			rm(seq + suf)
		}
	}
	liveSet := map[string]bool{}
	for _, seq := range live {
		if _, err := d.stat(seq + ".in.json"); err == nil {
			liveSet[seq] = true
		}
	}
	// 제시 기록은 창마다 마지막 하나가 다음 접수의 판정에 읽힌다(presentedFor). 미정산 기록마다 창마다 그 앞 마지막 하나도 남긴다 - 그 기록의
	// 판정(미룬 판정이 기다리는 제시 기록 · 보강 없는 기록의 근거)이 읽는다. 그 밖은 걷는다.
	winOf := map[string]string{}
	for _, seq := range presented {
		var p turnPresented
		if readTurnJSON(d, "p-"+seq+".json", &p) == nil {
			winOf[seq] = p.Window
		}
	}
	keepP := map[string]bool{}
	lastOf := map[string]string{}
	for _, seq := range presented {
		if w, ok := winOf[seq]; ok {
			lastOf[w] = seq // 번호 순이라 마지막이 이긴다
		}
	}
	for _, seq := range lastOf {
		if now.Sub(turnSeqTime(seq)) < turnKeepAge {
			keepP[seq] = true
		}
	}
	for _, u := range open {
		before := map[string]string{}
		for _, seq := range presented {
			if w, ok := winOf[seq]; ok && seq < u {
				before[w] = seq
			}
		}
		for _, seq := range before {
			keepP[seq] = true
		}
	}
	for _, seq := range presented {
		if !keepP[seq] {
			rm("p-" + seq + ".json")
		}
	}
	for _, n := range names {
		if budget <= 0 {
			break
		}
		if strings.HasPrefix(n, askqPrefix) { // 질문 도구 기록 · 상태 · 잠금(hook_askq.go) - 남은 일은 turnScrapAge(답이 있으면 turnKeepAge) 안에 잇는다
			if fi, err := d.stat(n); err == nil && fi.Mode().IsRegular() && now.Sub(fi.ModTime()) >= turnKeepAge && askqExpire(d, n, now) {
				rm(n)
			}
			continue
		}
		if seq, ok := recordSeqOf(n); ok {
			if !liveSet[seq] && turnSeqShape(seq) && !strings.HasSuffix(n, ".in.json") {
				rm(n) // 짝 잃은 꼬리(접수를 먼저 지운 뒤 죽은 자리)
			}
			continue
		}
		fi, err := d.stat(n)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		age := now.Sub(fi.ModTime())
		if strings.HasSuffix(n, ".emit") {
			age = emitAge(d, n, age, now)
		}
		switch {
		case strings.HasPrefix(n, "s-") || strings.Contains(n, ".lock.gone-") || strings.Contains(n, ".tmp-"):
			if age >= turnScrapAge {
				rm(n)
			}
		case strings.HasPrefix(n, "n-") || strings.HasPrefix(n, deferredConfirmPrefix) || strings.HasPrefix(n, unlinkedPrefix) || strings.HasSuffix(n, ".emit") ||
			strings.HasSuffix(n, ".off") || n == askMarkFile || n == marksSentFile || isConfirmName(n):
			if age >= turnKeepAge {
				rm(n)
			}
		}
	}
	rest, _ := d.names()
	left := 0
	for _, n := range rest {
		if n != ".lock" {
			left++
		}
	}
	return left
}

// emitAge 는 출력 시도 기록 name 의 나이다: 처음 실은 접수의 시각부터(emitBorn - 보고 · 커서가 다시 써 수정 시각은 나이가 아니다). 못 읽거나
// 실은 접수가 없는 기록은 수정 시각의 나이 byMtime 이다(그런 기록은 아무도 다시 쓰지 않는다).
func emitAge(d *privDir, name string, byMtime time.Duration, now time.Time) time.Duration {
	var e emitRecord
	if readTurnJSON(d, name, &e) != nil {
		return byMtime
	}
	if born, ok := emitBorn(e); ok {
		return now.Sub(born)
	}
	return byMtime
}

// recordSeqOf 는 접수 번호에 딸린 파일 이름(<seq><꼬리>)의 번호다.
func recordSeqOf(name string) (string, bool) {
	for _, suf := range append(recordSuffixes, ".lock") {
		if seq, ok := strings.CutSuffix(name, suf); ok {
			return seq, true
		}
	}
	return "", false
}

// expireRecord 는 turnKeepAge 를 넘은 미정산 기록을 닫는다: 잠금 아래 물음의 답 꼴인 사람 출처 원문이면(보강이 있으면 그 판정 · 미룬
// 판정, 없으면 보강 없는 기록과 같은 bareAnswerShaped) 「연결할 카드 미확인」 표지(writeUnlinked)를 쓰고 → 정산 표지(settled expired) → 기록
// 파일을 지운다. 표지를 못 쓰면 지우지 않는다(다음에 다시 - 표지는 덮어써 하나다). 지웠으면 참이다.
func expireRecord(d *privDir, seq string, now time.Time) bool {
	release, ok := lockTurn(d, seq, now)
	if !ok {
		return false
	}
	defer release()
	if _, err := d.stat(seq + ".settled.json"); errors.Is(err, os.ErrNotExist) {
		var rec turnIntake
		if readTurnJSON(d, seq+".in.json", &rec) == nil && rec.Seq == seq && expiredAnswerShaped(d, rec, now) &&
			writeUnlinked(d, rec, unlinkedExpired, now) != nil {
			return false
		}
		if writeSettled(d, seq, turnSettled{Result: settledExpired}, now) != nil {
			return false
		}
	}
	for _, suf := range recordSuffixes {
		_ = d.remove(seq + suf)
	}
	return true
}

// expiredAnswerShaped 는 닫는 미정산 기록 rec 가 물음의 답 꼴이었나다(표지를 세울지): 보강이 있으면 그 판정(미룬 판정이면 답 꼴로 본다),
// 없으면 bareAnswerShaped.
func expiredAnswerShaped(d *privDir, rec turnIntake, now time.Time) bool {
	if rec.NoText || rec.Origin != judge.OriginHuman {
		return false
	}
	var en turnEnrich
	if readTurnJSON(d, rec.Seq+".asks.json", &en) == nil && en.Seq == rec.Seq {
		return en.Wait != "" || (en.Match.Kind != judge.MatchNone && en.Match.Kind != judge.MatchDefer && en.Match.Kind != "")
	}
	return bareAnswerShaped(d, rec, now)
}

// pruneIdle 은 서버 폴더 root 아래 오래 잠잠한(폴더 시각이 turnKeepAge 넘은) 대화 폴더를 pruneIdleMax 개까지 가지치기하고, 다 비면 걷는다.
// 다시 열지 않는 대화의 기록이 남지 않게 하는 자리다(열린 대화는 접수마다 자기 폴더를 가지치기한다).
func pruneIdle(root *privDir, now time.Time) {
	names, err := root.names()
	if err != nil {
		return
	}
	done := 0
	for _, cc := range names {
		if done >= pruneIdleMax {
			return
		}
		if !ccShape.MatchString(cc) {
			continue
		}
		d, err := checkDirAt(root, cc)
		if err != nil {
			continue
		}
		fi, err := d.f.Stat()
		if err != nil || now.Sub(fi.ModTime()) < turnKeepAge {
			d.close()
			continue
		}
		done++
		left := pruneConv(d, now)
		_ = d.remove(".lock")
		d.close()
		if left == 0 {
			_ = removeDirAt(root, cc) // 비지 않았으면(그 사이 접수가 섰으면) 서지 않는다
		}
	}
}
