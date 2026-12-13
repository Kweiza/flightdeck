package main

import (
	"errors"
	"os"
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
	openIndexMax    = 512                // 정산 색인의 줄 수(넘으면 오래된 것부터 뺀다 - 그 대화의 Stop 자식은 여전히 정산한다)
	openIndexFile   = "open.json"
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

// openRef 는 정산 색인 한 줄이다(사람 출처 미정산 기록 - 보강이 아직 없는 것 포함).
type openRef struct {
	CC  string `json:"cc"`
	Seq string `json:"seq"`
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
		if ccShape.MatchString(o.CC) && turnSeqShape(o.Seq) {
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
	return editOpenIndex(state, server, func(open []openRef) []openRef {
		for _, o := range open {
			if o.CC == cc && o.Seq == seq {
				return open
			}
		}
		return append(open, openRef{CC: cc, Seq: seq})
	})
}

// openIndexDrop 은 기록 하나를 색인에서 뺀다(정산했거나 기록이 없어졌다).
func openIndexDrop(state, server, cc, seq string) error {
	return editOpenIndex(state, server, func(open []openRef) []openRef {
		out := open[:0]
		for _, o := range open {
			if o.CC != cc || o.Seq != seq {
				out = append(out, o)
			}
		}
		return out
	})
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
		switch {
		case strings.HasPrefix(n, "s-") || strings.Contains(n, ".lock.gone-") || strings.Contains(n, ".tmp-"):
			if age >= turnScrapAge {
				rm(n)
			}
		case strings.HasPrefix(n, "n-") || strings.HasPrefix(n, deferredConfirmPrefix) || strings.HasPrefix(n, unlinkedPrefix) || strings.HasSuffix(n, ".emit") ||
			strings.HasSuffix(n, ".off") || n == askMarkFile || isConfirmName(n):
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
