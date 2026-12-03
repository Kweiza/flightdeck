package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 옛 후속을 부모로 소급한다(`fd migrate backfill-parents`) - 부모 칸(증분 027)이 생기기 전 finish 의 followups 로 만든 항목에, 그
// 마무리 항목을 부모로 채운다. 부모는 원장에 이미 있는 파생 사실이다: item.followup_created 는 늘 같은 세션의 바로 앞 item.finish 가
// 만든 것이고(예약 이벤트가 그 순서로 흘러간다 - service/finish.go), 그 finish 의 count 가 짝지은 수와 맞는지로 짝을 검산한다.
//
// ★ 새 쓰기 길이 아니다. 쓰기는 Tx.SetParent 하나(via backfill)이고 판정(있는 부모 · 같은 워크스페이스 · 펴기 · 한 단계 · 자식 선행)은
//   judge.PlanParent 그대로다 - 이 파일은 재료(짝)를 짓고, 차례를 정하고, 결과를 셈과 목록으로 묶는다.
// ★ 전역 쓰기 잠금 아래 한 트랜잭션이다. 이벤트 · 칸을 잠금 안에서 읽고, 마른 실행은 같은 함수 · 같은 트랜잭션을 끝까지 돌고 되감는다.
//   본 실행은 마른 실행이 낸 지문(BackfillReport.Fingerprint)을 받아 잠금 안에서 다시 잰 지문과 다르면 되감는다(그 사이 원장이 바뀌었다).
// ★ 덮지 않는다(KeepParent): 이미 부모가 있는 항목은 판정 없이 그대로 둔다 - 그래서 다시 돌리면 쓰기 0 이다.
// ★ 되돌리기(Restore)는 item.parent 기록의 마지막이 소급이고 지금 부모가 그 기록의 after 일 때만 뗀다(via backfill_restore).

// 소급이 남기는 item.parent 의 입구(via)다.
const (
	ViaBackfill        = "backfill"
	ViaBackfillRestore = "backfill_restore"
)

// 소급이 비운 항목의 짝짓기 · 좌표 코드다(부모 판정의 거절은 judge 의 코드 그대로 싣는다).
const (
	// BackfillPairMissing 은 후속 기록 앞에 같은 세션의 마무리 기록이 없다(세션이 비었거나 첫 마무리 전).
	BackfillPairMissing = "pair_missing"
	// BackfillPairMismatch 는 짝이 검산을 못 지났다: 마무리의 count 가 짝지은 후속 기록 수와 다르거나, 두 기록의 결말(tx)이 다르거나,
	// 기록을 못 읽었다.
	BackfillPairMismatch = "pair_mismatch"
	// BackfillParentAmbiguous 는 커밋된 후속 기록이 한 항목에 서로 다른 부모를 둘 이상 댄다.
	BackfillParentAmbiguous = "parent_ambiguous"
	// BackfillUncommitted 는 그 항목을 가리킨 후속 기록이 모두 롤백된 시도다(커밋된 생성 증거가 없다).
	BackfillUncommitted = "uncommitted"
	// BackfillCardChanged 는 좌표의 카드가 그 기록 뒤에 만들어졌다(옮기고 같은 좌표에 새 카드) - 남의 카드에 부모를 쓰지 않는다.
	BackfillCardChanged = "card_changed"
	// BackfillChangedSince 는 되돌리기에서 소급 뒤 다른 쓰기가 그 항목의 부모를 바꿨다 - 덮지 않는다.
	BackfillChangedSince = "changed_since"
)

const (
	eventItemFinish          = "item.finish"
	eventItemFollowupCreated = "item.followup_created"
)

// BackfillOptions 는 소급 한 번의 손잡이다.
type BackfillOptions struct {
	Restore bool // 소급을 되돌린다
	DryRun  bool // 같은 트랜잭션을 끝까지 돌고 되감는다
	// Expect 는 본 실행의 기대 지문(같은 모드의 마른 실행이 낸 BackfillReport.Fingerprint)이다. 본 실행에서 비면 거절한다(쓰기 0).
	Expect string
}

// BackfillEntry 는 항목 하나의 결과다.
type BackfillEntry struct {
	Child model.ItemRef
	// Parent 는 채움이면 쓴 최종 부모, 그대로면 지금 부모, 비움이면 짝이 댄 후보(없으면 nil)다. 되돌리기에서는 뗀 · 건너뛴 소급 부모다.
	Parent        *model.ItemRef
	FlattenedFrom *model.ItemRef // 채움이 펴졌으면 짝이 댄 부모
	Depth         int            // 짝 사슬의 깊이(1 = 뿌리의 직접 후속). 짝 부모가 없으면 0
	Code          string         // 비움 코드
	Reason        string
}

// BackfillReport 는 소급(또는 되돌리기) 한 번의 결과다. 셋은 서로 겹치지 않고 합이 대상 항목 수다(Total).
//
//   - 소급: Filled 채움 · Kept 이미 부모가 있어 그대로 · Emptied 비움(코드).
//   - 되돌리기: Filled 뗌 · Kept 이미 되돌림 · Emptied 건너뜀(코드).
type BackfillReport struct {
	Restore     bool
	Filled      []BackfillEntry
	Kept        []BackfillEntry
	Emptied     []BackfillEntry
	Fingerprint string
	Committed   bool // 본 실행이 커밋됐다(마른 실행 · 거절이면 거짓)
}

// Total 은 대상 항목 수다(소급은 후속 기록이 가리킨 항목, 되돌리기는 소급 기록이 있는 항목).
func (r BackfillReport) Total() int { return len(r.Filled) + len(r.Kept) + len(r.Emptied) }

// BackfillExpectError 는 본 실행이 잠금 안에서 다시 잰 지문이 기대와 달라 되감았다는 것이다. 함께 나가는 보고는 지금 원장의 목록이다.
type BackfillExpectError struct{ Expect, Got string }

func (e *BackfillExpectError) Error() string {
	return fmt.Sprintf("지문이 다르다(기대 %s · 지금 %s) - 마른 실행 뒤 원장이 바뀌었다. 되감았다(아무것도 안 바꿨다)", e.Expect, e.Got)
}

// ErrBackfillNoExpect 는 기대 지문 없는 본 실행이다 - 마른 실행으로 목록을 본 뒤에만 쓴다.
var ErrBackfillNoExpect = errors.New("기대 지문이 없다 - 먼저 --dry-run 으로 목록과 지문을 보고 그 지문을 --expect 로 넘겨라")

// errBackfillDryRun 은 마른 실행이 커밋 대신 되감으려고 내는 표지다. BackfillParents 밖으로 나가지 않는다.
var errBackfillDryRun = errors.New("소급 마른 실행 - 되감는다")

// fingerprintForm 은 지문의 꼴이다(소문자 hex 16자).
var fingerprintForm = regexp.MustCompile(`^[0-9a-f]{16}$`)

// ValidBackfillFingerprint 는 s 가 지문의 꼴인가다(원문 그대로 잰다 - 다듬지 않는다).
func ValidBackfillFingerprint(s string) bool { return fingerprintForm.MatchString(s) }

// BackfillParents 는 소급(opt.Restore 면 되돌리기)을 전역 쓰기 잠금 아래 한 트랜잭션에서 한다. 마른 실행이면 끝까지 돌고 되감아 보고만
// 낸다. 본 실행은 잠금 안에서 다시 잰 지문이 opt.Expect 와 같을 때만 커밋한다 - 다르면 *BackfillExpectError 와 지금 원장의 보고를 낸다.
// 되감기가 실패한 마른 실행 · 지문 거절은 성공으로 접지 않는다(그 오류 그대로).
func (s *Store) BackfillParents(ctx context.Context, opt BackfillOptions) (BackfillReport, error) {
	if !opt.DryRun && opt.Expect == "" {
		return BackfillReport{}, ErrBackfillNoExpect
	}
	var rep BackfillReport
	err := s.Tx(ctx, func(t *Tx) error {
		var err error
		if opt.Restore {
			rep, err = t.restoreBackfill()
		} else {
			rep, err = t.backfillParents()
		}
		if err != nil {
			return err
		}
		rep.Fingerprint = rep.fingerprint()
		if opt.DryRun {
			return errBackfillDryRun
		}
		if rep.Fingerprint != opt.Expect {
			return &BackfillExpectError{Expect: opt.Expect, Got: rep.Fingerprint}
		}
		return nil
	})
	// ★ 표지는 감싸이지 않은 그대로일 때만 받는다(errors.Is 가 아니다) - runTx 는 되감기가 실패하면 원래 오류를 감싸 내고, 그때는
	//   미리 보기 · 지문 거절이 「아무것도 안 바꿨다」를 말할 근거가 없다.
	if err == errBackfillDryRun {
		return rep, nil
	}
	if e, ok := err.(*BackfillExpectError); ok {
		return rep, e
	}
	if err != nil {
		return BackfillReport{}, err
	}
	rep.Committed = true
	return rep, nil
}

// fingerprint 는 보고의 지문이다: 모드와 항목마다 [갈래, 자식, 부모, 코드] JSON 한 줄을 차례대로 sha256 한 앞 8바이트(hex 16자).
// 펴짐 · 깊이 · 사유는 안 든다(쓰는 것은 최종 부모이고, 사유 글은 판정 문구가 바뀌어도 같은 결과다).
func (r BackfillReport) fingerprint() string {
	h := sha256.New()
	mode := ViaBackfill
	if r.Restore {
		mode = ViaBackfillRestore
	}
	line := func(cells ...string) {
		b, _ := json.Marshal(cells) // 문자열 배열은 실패하지 않는다
		h.Write(append(b, '\n'))
	}
	line(mode)
	for _, g := range []struct {
		kind string
		es   []BackfillEntry
	}{{"fill", r.Filled}, {"keep", r.Kept}, {"empty", r.Emptied}} {
		for _, e := range g.es {
			pp, pi := "", ""
			if e.Parent != nil {
				pp, pi = e.Parent.Project, e.Parent.Item
			}
			line(g.kind, e.Child.Project, e.Child.Item, pp, pi, e.Code)
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// backfillEvent 는 짝짓기 재료 한 줄(event 의 item.finish · item.followup_created)이다.
type backfillEvent struct {
	ID      int64
	At      time.Time
	Project string
	Session string
	Kind    string
	Payload string
}

// backfillCandidate 는 짝짓기가 항목 하나에 낸 결과다. Code 가 비면 Parent 가 늘 있고 소급할 후보다.
type backfillCandidate struct {
	Child    model.ItemRef
	Parent   *model.ItemRef
	ChildAt  time.Time // 후보를 낸 커밋된 후속 기록의 시각(그 카드는 이보다 먼저 만들어졌다)
	ParentAt time.Time // 짝 마무리 기록의 시각(그 부모 카드는 이보다 먼저 만들어졌다)
	Depth    int
	Code     string
	Reason   string
	order    int64 // 차례의 둘째 열쇠: 커밋 증거가 있으면 그 첫 id, 아니면 첫 후속 기록의 id
}

// pairFollowups 는 원장 이벤트(id 순)에서 후속 기록마다 같은 세션의 바로 앞 마무리 기록을 짝짓고 항목마다 하나의 결과를 낸다. 순수 함수다.
//
//  1. 세션마다 마지막 마무리 기록(결말 무관)을 들고 id 순으로 걷는다 - 후속 기록의 짝은 그것이다. 세션이 비거나 앞 마무리가 없으면
//     pair_missing.
//  2. 검산: 마무리의 count(정수)가 짝지은 후속 기록 수(결말 무관)와 다르거나, 두 기록의 결말(tx)이 다르거나, 어느 쪽이든 못 읽었으면
//     pair_mismatch.
//  3. 증거는 커밋된 후속 기록만이다(PayloadCommitted - 롤백된 시도는 쓰기 근거가 아니다). 항목마다 증거의 부모가 하나면 후보, 둘 이상이면
//     parent_ambiguous, 없으면 깨진 짝의 코드(첫 것) 또는 uncommitted.
//  4. 차례: 짝 사슬의 깊이(부모가 또 후보면 그 깊이 + 1) 오름차순, 같으면 첫 증거의 id. 부모를 자식보다 먼저 쓰므로 자식은 SetParent 의
//     펴기로 뿌리 밑에 간다(거꾸로면 부모 쪽이 「자식이 있는 항목」으로 거절된다).
func pairFollowups(events []backfillEvent) []backfillCandidate {
	evs := append([]backfillEvent(nil), events...)
	sort.SliceStable(evs, func(i, j int) bool { return evs[i].ID < evs[j].ID })
	last := map[string]*pairFinish{} // 세션 → 마지막 마무리 기록
	var fus []*pairFollowup
	for _, ev := range evs {
		switch ev.Kind {
		case eventItemFinish:
			if ev.Session != "" { // 세션 없는 마무리는 짝이 못 된다(누가 이어 쓴 후속인지 가를 열쇠가 없다)
				last[ev.Session] = readPairFinish(ev)
			}
		case eventItemFollowupCreated:
			u := readPairFollowup(ev)
			u.fin = last[ev.Session] // 세션 없는 후속은 늘 nil(위에서 세션 없는 마무리를 안 담는다) - pair_missing
			if u.fin != nil {
				u.fin.paired++
			}
			fus = append(fus, u)
		}
	}
	groups := map[string]*pairGroup{}
	var keys []string
	for _, u := range fus {
		g := groups[u.key]
		if g == nil {
			g = &pairGroup{cand: backfillCandidate{Child: u.child, order: u.ev.ID}}
			groups[u.key] = g
			keys = append(keys, u.key)
		}
		g.add(u)
	}
	out := make([]backfillCandidate, 0, len(keys))
	for _, k := range keys {
		out = append(out, groups[k].result())
	}
	setPairDepths(out)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Depth != out[j].Depth {
			return out[i].Depth < out[j].Depth
		}
		return out[i].order < out[j].order
	})
	return out
}

// pairFault 는 짝 하나가 검산을 못 지난 까닭이다.
type pairFault struct{ code, reason string }

// pairFinish 는 마무리 기록 하나의 짝짓기 재료다.
type pairFinish struct {
	ev      backfillEvent
	parent  model.ItemRef
	fault   *pairFault // 못 읽었다
	count   int
	outcome string
	paired  int // 짝지은 후속 기록 수(결말 무관)
}

func readPairFinish(ev backfillEvent) *pairFinish {
	f := &pairFinish{ev: ev, outcome: payloadTxOutcome(ev.Payload)}
	item, ok, err := payloadTopString(ev.Payload, "item")
	f.parent = model.ItemRef{Project: ev.Project, Item: item}
	if err != nil || !ok || item == "" || ev.Project == "" {
		f.fault = &pairFault{BackfillPairMismatch, fmt.Sprintf("마무리 기록 %d 의 항목 좌표를 못 읽었다", ev.ID)}
		return f
	}
	raw, ok, err := payloadTopRaw(ev.Payload, "count")
	n, cerr := strconv.Atoi(string(raw))
	if err != nil || !ok || cerr != nil {
		f.fault = &pairFault{BackfillPairMismatch, fmt.Sprintf("마무리 기록 %d 의 count 를 못 읽었다", ev.ID)}
	}
	f.count = n
	return f
}

// pairFollowup 은 후속 기록 하나의 짝짓기 재료다.
type pairFollowup struct {
	ev    backfillEvent
	key   string // 항목 열쇠(못 읽었으면 기록 id - 항목에 귀속하지 못해 기록 하나가 한 줄이다)
	child model.ItemRef
	fault *pairFault
	fin   *pairFinish
}

func readPairFollowup(ev backfillEvent) *pairFollowup {
	item, ok, err := payloadTopString(ev.Payload, "item")
	u := &pairFollowup{ev: ev, child: model.ItemRef{Project: ev.Project, Item: item}}
	u.key = refKey(u.child)
	if err != nil || !ok || item == "" || ev.Project == "" {
		u.fault = &pairFault{BackfillPairMismatch, fmt.Sprintf("후속 기록 %d 의 항목 좌표를 못 읽었다", ev.ID)}
		u.key = "#" + strconv.FormatInt(ev.ID, 10)
	}
	return u
}

// check 는 짝 하나의 검산이다(nil 이면 지났다).
func (u *pairFollowup) check() *pairFault {
	f := u.fin
	switch {
	case u.fault != nil:
		return u.fault
	case f == nil:
		return &pairFault{BackfillPairMissing, fmt.Sprintf("후속 기록 %d 앞에 같은 세션의 마무리 기록이 없다", u.ev.ID)}
	case f.fault != nil:
		return f.fault
	case f.count != f.paired:
		return &pairFault{BackfillPairMismatch, fmt.Sprintf("마무리 기록 %d 의 count %d ≠ 짝지은 후속 기록 %d", f.ev.ID, f.count, f.paired)}
	case payloadTxOutcome(u.ev.Payload) != f.outcome:
		return &pairFault{BackfillPairMismatch, fmt.Sprintf("후속 기록 %d 와 마무리 기록 %d 의 결말(tx)이 다르다", u.ev.ID, f.ev.ID)}
	}
	return nil
}

// pairGroup 은 한 항목을 가리킨 후속 기록들이다.
type pairGroup struct {
	cand      backfillCandidate
	parents   []model.ItemRef // 커밋된 증거의 부모(처음 나온 순)
	fault     *pairFault      // 첫 검산 실패
	committed bool
}

func (g *pairGroup) add(u *pairFollowup) {
	if f := u.check(); f != nil {
		if g.fault == nil {
			g.fault = f
		}
		return
	}
	if !PayloadCommitted(u.ev.Payload) {
		return // 롤백된 시도(또는 결말 표지 없음) - 증거가 아니다
	}
	if !g.committed {
		g.committed = true
		g.cand.ChildAt, g.cand.ParentAt, g.cand.order = u.ev.At, u.fin.ev.At, u.ev.ID
	}
	if !slices.Contains(g.parents, u.fin.parent) {
		g.parents = append(g.parents, u.fin.parent)
	}
}

func (g *pairGroup) result() backfillCandidate {
	c := g.cand
	if len(g.parents) > 0 {
		p := g.parents[0]
		c.Parent = &p
	}
	switch {
	case len(g.parents) > 1:
		names := make([]string, len(g.parents))
		for i, p := range g.parents {
			names[i] = p.Project + "/" + p.Item
		}
		c.Code = BackfillParentAmbiguous
		c.Reason = fmt.Sprintf("커밋된 후속 기록이 부모를 %d 개 댄다: %s", len(g.parents), strings.Join(names, " · "))
	case len(g.parents) == 0 && g.fault != nil:
		c.Code, c.Reason = g.fault.code, g.fault.reason
	case len(g.parents) == 0:
		c.Code, c.Reason = BackfillUncommitted, "이 항목을 가리킨 후속 기록이 모두 롤백된 시도다"
	}
	return c
}

// setPairDepths 는 결과마다 짝 사슬의 깊이를 채운다: 짝 부모가 또 결과에 있으면 그 깊이 + 1, 아니면 1(짝 부모가 없으면 0). 순환은 방문
// 표지로 끊는다 - 그 쓰기는 SetParent 판정이 거절한다.
func setPairDepths(out []backfillCandidate) {
	index := make(map[string]int, len(out))
	for i, c := range out {
		index[refKey(c.Child)] = i
	}
	memo := map[int]int{}
	var depthOf func(i int, seen map[int]bool) int
	depthOf = func(i int, seen map[int]bool) int {
		if d, ok := memo[i]; ok {
			return d
		}
		if out[i].Parent == nil || seen[i] {
			return 0
		}
		seen[i] = true
		d := 1
		if j, ok := index[refKey(*out[i].Parent)]; ok {
			d += depthOf(j, seen)
		}
		memo[i] = d
		return d
	}
	for i := range out {
		out[i].Depth = depthOf(i, map[int]bool{})
	}
}

// refKey 는 항목 좌표의 맵 열쇠다(프로젝트 · id 를 JSON 배열로 - 구분자가 id 에 들어도 안 섞인다).
func refKey(r model.ItemRef) string {
	b, _ := json.Marshal([2]string{r.Project, r.Item})
	return string(b)
}

// backfillEvents 는 짝짓기 재료를 이 트랜잭션에서 읽는다(색인 event_by_kind).
func (t *Tx) backfillEvents() ([]backfillEvent, error) {
	var out []backfillEvent
	err := eachRow(t.ctx, t.tx, `SELECT id, at, project, session_id, kind, payload FROM event WHERE kind IN (?, ?) ORDER BY id`,
		[]any{eventItemFinish, eventItemFollowupCreated}, "소급 재료 이벤트", func(r *rowSet) error {
			var e backfillEvent
			var at string
			var project, session sql.NullString
			if err := r.Scan(&e.ID, &at, &project, &session, &e.Kind, &e.Payload); err != nil {
				return err
			}
			var err error
			if e.At, err = parseTime(at); err != nil {
				return err
			}
			e.Project, e.Session = str(project), str(session)
			out = append(out, e)
			return nil
		})
	return out, err
}

// itemCreatedAt 은 항목마다 만든 시각이다(좌표 낡음 판정 - 이 트랜잭션에서 한 번에 읽는다).
func (t *Tx) itemCreatedAt() (map[model.ItemRef]time.Time, error) {
	out := map[model.ItemRef]time.Time{}
	err := eachRow(t.ctx, t.tx, `SELECT project, id, created_at FROM item`, nil, "항목 만든 시각", func(r *rowSet) error {
		var ref model.ItemRef
		var at string
		if err := r.Scan(&ref.Project, &ref.Item, &at); err != nil {
			return err
		}
		ts, err := parseTime(at)
		if err != nil {
			return err
		}
		out[ref] = ts
		return nil
	})
	return out, err
}

// backfillParents 는 소급 한 번이다(같은 트랜잭션 - 잠금을 쥔 뒤 재료를 읽는다).
func (t *Tx) backfillParents() (BackfillReport, error) {
	var rep BackfillReport
	events, err := t.backfillEvents()
	if err != nil {
		return rep, err
	}
	created, err := t.itemCreatedAt()
	if err != nil {
		return rep, err
	}
	for _, c := range pairFollowups(events) {
		e := BackfillEntry{Child: c.Child, Parent: c.Parent, Depth: c.Depth, Code: c.Code, Reason: c.Reason}
		if e.Code == "" {
			e.Code, e.Reason = cardChanged(created, c)
		}
		if e.Code != "" {
			rep.Emptied = append(rep.Emptied, e)
			continue
		}
		res, err := t.SetParent(ParentWrite{Child: c.Child, Parent: c.Parent, Via: ViaBackfill, KeepParent: true})
		var refusal *judge.ParentRefusal
		if errors.As(err, &refusal) {
			e.Code, e.Reason = refusal.Code, refusal.Reason
			rep.Emptied = append(rep.Emptied, e)
			continue
		}
		if err != nil {
			return rep, err
		}
		e.Parent = res.After
		if res.Unchanged { // KeepParent - 이미 부모가 있다(지금 부모를 적는다)
			rep.Kept = append(rep.Kept, e)
			continue
		}
		e.FlattenedFrom = res.FlattenedFrom
		rep.Filled = append(rep.Filled, e)
	}
	return rep, nil
}

// cardChanged 는 후보의 좌표에 지금 있는 카드가 그 기록 뒤에 만들어졌는가다(자식은 후속 기록 시각, 부모는 마무리 기록 시각과 맞댄다).
// 행이 없으면 여기서 판정하지 않는다 - SetParent 가 item_missing · parent_missing 으로 거절한다.
func cardChanged(created map[model.ItemRef]time.Time, c backfillCandidate) (string, string) {
	if at, ok := created[c.Child]; ok && at.After(c.ChildAt) {
		return BackfillCardChanged, fmt.Sprintf("자식 좌표의 카드가 후속 기록(%s) 뒤 %s 에 만들어졌다", fmtTime(c.ChildAt), fmtTime(at))
	}
	if at, ok := created[*c.Parent]; ok && at.After(c.ParentAt) {
		return BackfillCardChanged, fmt.Sprintf("부모 좌표의 카드가 마무리 기록(%s) 뒤 %s 에 만들어졌다", fmtTime(c.ParentAt), fmtTime(at))
	}
	return "", ""
}

// parentRecord 는 item.parent 기록 하나에서 되돌리기가 읽는 것이다.
type parentRecord struct {
	via   string
	after *model.ItemRef
	bad   bool // via · after 를 못 읽었다
}

// restoreBackfill 은 되돌리기 한 번이다: item.parent 기록을 id 순으로 읽어 항목마다 마지막 기록을 보고, 소급 기록이 한 번이라도 있던 항목만
// 다룬다. 마지막이 소급이고 지금 부모가 그 after 면 뗀다(via backfill_restore), 마지막이 되돌리기이고 지금 부모가 없으면 그대로, 그 밖은
// 건너뛴다(덮지 않는다). 항목 좌표를 못 읽는 기록이 있으면 아무것도 안 하고 선다 - 그 기록이 어느 항목의 마지막인지 모른다.
func (t *Tx) restoreBackfill() (BackfillReport, error) {
	rep := BackfillReport{Restore: true}
	last := map[model.ItemRef]parentRecord{}
	backfilled := map[model.ItemRef]*model.ItemRef{} // 소급 기록이 있던 항목 → 마지막 소급 기록의 after
	var order []model.ItemRef
	err := eachRow(t.ctx, t.tx, `SELECT id, project, payload FROM event WHERE kind = ? ORDER BY id`, []any{EventItemParent},
		"부모 기록", func(r *rowSet) error {
			var id int64
			var project sql.NullString
			var payload string
			if err := r.Scan(&id, &project, &payload); err != nil {
				return err
			}
			item, ok, err := payloadTopString(payload, "item")
			if err != nil || !ok || item == "" || !project.Valid {
				return fmt.Errorf("부모 기록 %d 의 항목 좌표를 못 읽었다 - 어느 항목의 마지막 기록인지 몰라 되돌리지 않는다", id)
			}
			ref := model.ItemRef{Project: project.String, Item: item}
			rec := parentRecord{}
			via, vok, verr := payloadTopString(payload, "via")
			raw, aok, aerr := payloadTopRaw(payload, "after")
			if verr != nil || aerr != nil || !vok || !aok || json.Unmarshal(raw, &rec.after) != nil {
				rec.bad = true
			}
			rec.via = via
			if _, seen := last[ref]; !seen {
				order = append(order, ref)
			}
			last[ref] = rec
			if !rec.bad && rec.via == ViaBackfill {
				backfilled[ref] = rec.after
			}
			return nil
		})
	if err != nil {
		return rep, err
	}
	for _, child := range order {
		filled, ok := backfilled[child]
		if !ok {
			continue
		}
		rec := last[child]
		e := BackfillEntry{Child: child, Parent: filled}
		cur, err := t.parentRowOf(child)
		if err != nil {
			return rep, err
		}
		switch {
		case !cur.Found:
			e.Code, e.Reason = judge.CodeItemMissing, "그 좌표에 항목이 없다(옮겨졌거나 지워졌다)"
			rep.Emptied = append(rep.Emptied, e)
		case !rec.bad && rec.via == ViaBackfillRestore && cur.Parent == nil:
			rep.Kept = append(rep.Kept, e)
		case !rec.bad && rec.via == ViaBackfill && filled != nil && model.SameRef(cur.Parent, filled):
			if _, err := t.SetParent(ParentWrite{Child: child, Via: ViaBackfillRestore}); err != nil {
				return rep, err // 떼기는 판정이 늘 받는다 - 거절이면 결함이다
			}
			rep.Filled = append(rep.Filled, e)
		default:
			e.Code, e.Reason = BackfillChangedSince, fmt.Sprintf("소급 뒤 부모를 바꾼 기록이 있다(마지막 via %q)", clip(rec.via, 40))
			if rec.bad {
				e.Reason = "마지막 부모 기록을 못 읽었다 - 덮지 않는다"
			}
			rep.Emptied = append(rep.Emptied, e)
		}
	}
	return rep, nil
}
