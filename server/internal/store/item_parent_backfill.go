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
// 마무리 항목을 부모로 채운다. 「이 카드가 이 마무리의 후속이다」는 **독립 증거 둘이 같은 카드를 가리킬 때만** 쓴다 - 하나라도 어긋나거나
// 카드의 동일성을 입증하지 못하면 비우고 사유와 함께 목록에 남긴다(틀린 부모보다 빈 부모).
//
//   - 증거 하나(업무 트랜잭션 행): finish 가 같은 트랜잭션에 쓴 마무리 판단(handoff)과 그 링크다. 후속 카드는 그 판단과 같은 시각(finish 의
//     now 하나)에 만들어졌고 판단이 그 카드를 링크한다. 그 판단의 링크 가운데 같은 시각에 만든 것이 아닌 것 하나가 마무리 카드다.
//   - 증거 둘(예약 이벤트): item.followup_created 는 같은 세션의 바로 앞 item.finish 가 만든 것이고(예약 이벤트가 그 순서로 흘러간다 -
//     service/finish.go), 그 finish 의 count 가 짝지은 수와 맞는지로 검산한다. 예약 이벤트는 커밋 뒤 행마다 따로 쓰여 하나씩 잃을 수
//     있다 - 그래서 이것만으로는 쓰지 않고 증거 하나와 맞댄다.
//
// ★ 새 쓰기 길이 아니다. 쓰기는 Tx.SetParent 하나(via backfill)이고 판정(있는 부모 · 같은 워크스페이스 · 펴기 · 한 단계 · 자식 선행)은
//   judge.PlanParent 그대로다 - 이 파일은 재료(짝 · 증거)를 짓고, 차례를 정하고, 결과를 셈과 목록으로 묶는다. 대상 · 동일성 판정은 순수
//   함수 둘(classifyBackfill · classifyRestore)이고 재료는 잠금 안 한 트랜잭션에서 한 번에 읽는다(backfillFacts).
// ★ 전역 쓰기 잠금 아래 한 트랜잭션이다. 마른 실행은 같은 함수 · 같은 트랜잭션을 끝까지 돌고 되감는다. 본 실행은 마른 실행이 낸
//   지문(BackfillReport.Fingerprint - 원장 정체 · 쓰는 칸 전부 · 비움 목록)을 받아 잠금 안에서 다시 잰 지문과 다르면 되감는다.
// ★ 대상은 부모를 정한 기록이 하나도 없는 후속뿐이다(has_parent_history): item.parent(via 무엇이든 - 사람 · finish 기본 부모 · 소급) ·
//   item.followup_parent_skipped 가 하나라도 있으면 그대로 둔다. 판 27 뒤 finish 의 후속은 둘 중 하나가 늘 같은 트랜잭션에 있고, 사람이
//   뗀 부모(--none)를 되살리지 않으며, 다시 돌리면 쓰기 0 이다.
// ★ 카드 동일성: 그 기록 뒤 자식 · 부모 좌표에 item.move 가 들어오거나 나갔으면 비운다(moved_identity) - 이동은 created_at 을 지니고
//   가므로 만든 시각으로는 옮겨 온 카드를 못 가른다.
// ★ 되돌리기(Restore)는 마지막 item.parent 가 소급이고 · 지금 부모가 그 after 이며 · 그 뒤 그 좌표에 이동 입출이 없을 때만 뗀다(via
//   backfill_restore).

// 소급이 남기는 item.parent 의 입구(via)다.
const (
	ViaBackfill        = "backfill"
	ViaBackfillRestore = "backfill_restore"
)

// 소급이 비우거나(그대로 두거나) 되돌리기가 건너뛴 항목의 코드다(부모 판정의 거절은 judge 의 코드 그대로 싣는다).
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
	// BackfillEvidenceMissing 은 예약 이벤트의 짝은 섰는데 그 카드를 만든 마무리 판단(업무 트랜잭션 행)이 없다 - 증거가 한쪽뿐이다.
	BackfillEvidenceMissing = "evidence_missing"
	// BackfillEvidenceMismatch 는 두 증거가 다른 마무리를 대거나(세션 · 마무리 카드), 판단 쪽 증거가 하나로 서지 않는다(판단 둘 ·
	// 마무리 카드 후보 0 또는 둘 이상).
	BackfillEvidenceMismatch = "evidence_mismatch"
	// BackfillMovedIdentity 는 그 기록 뒤 자식 좌표나 부모 좌표에 item.move 가 들어오거나 나갔다 - 지금 그 좌표의 카드가 그 기록의 카드라고
	// 입증하지 못한다.
	BackfillMovedIdentity = "moved_identity"
	// BackfillCardChanged 는 부모 좌표의 카드가 그 마무리 뒤에 만들어졌다(지우고 같은 좌표에 새 카드 - 이동 기록이 없는 교체).
	BackfillCardChanged = "card_changed"
	// BackfillHasParentHistory 는 자식에게 부모를 정한 기록(item.parent · item.followup_parent_skipped)이 이미 있다 - 대상 밖이라 그대로 둔다.
	BackfillHasParentHistory = "has_parent_history"
	// BackfillRestoreSkipped 는 되돌리기가 그 카드를 건너뛴 것이다(소급 뒤 다른 부모 기록 · 지금 부모가 소급 부모가 아님 · 그 좌표에 이동
	// 입출 · 기록을 못 읽음 - 사유가 가른다).
	BackfillRestoreSkipped = "restore_skipped"
)

const (
	eventItemFinish          = "item.finish"
	eventItemFollowupCreated = "item.followup_created"
	eventItemMove            = "item.move"
)

// BackfillOptions 는 소급 한 번의 손잡이다.
type BackfillOptions struct {
	Restore bool // 소급을 되돌린다
	DryRun  bool // 같은 트랜잭션을 끝까지 돌고 되감는다
	// Expect 는 본 실행의 기대 지문(같은 모드 · 같은 원장의 마른 실행이 낸 BackfillReport.Fingerprint)이다. 본 실행에서 비면 거절한다(쓰기 0).
	Expect string
}

// BackfillEntry 는 항목 하나의 결과다.
type BackfillEntry struct {
	Child model.ItemRef
	// Parent 는 채움이면 쓴 최종 부모, 그대로면 지금 부모, 비움이면 짝이 댄 후보(없으면 nil)다. 되돌리기에서는 뗀 · 건너뛴 소급 부모다.
	Parent        *model.ItemRef
	FlattenedFrom *model.ItemRef // 채움이 펴졌으면 짝이 댄 부모
	Depth         int            // 짝 사슬의 깊이(1 = 뿌리의 직접 후속). 짝 부모가 없으면 0
	Code          string         // 비움 · 건너뜀 코드(그대로는 has_parent_history)
	Reason        string
}

// BackfillReport 는 소급(또는 되돌리기) 한 번의 결과다. 셋은 서로 겹치지 않고 합이 대상 항목 수다(Total).
//
//   - 소급: Filled 채움 · Kept 부모 기록이 이미 있어 그대로 · Emptied 비움(코드).
//   - 되돌리기: Filled 뗌 · Kept 이미 되돌림 · Emptied 건너뜀(코드).
type BackfillReport struct {
	Restore bool
	Filled  []BackfillEntry
	Kept    []BackfillEntry
	Emptied []BackfillEntry
	// Ledger 는 원장 정체다(DB 시스템 식별자 · 데이터베이스 oid · 이름의 sha256 앞 8바이트 - 비밀이 아니다). 지문의 머리라 사본에서 받은
	// 지문을 다른 원장에 대면 거절된다.
	Ledger      string
	Fingerprint string
	Held        time.Duration // 잠금을 쥔 트랜잭션 안에서 재료를 읽고 판정 · 쓰기를 마칠 때까지(커밋 전)
	Committed   bool          // 본 실행이 커밋됐다(마른 실행 · 거절이면 거짓)
}

// Total 은 대상 항목 수다(소급은 후속 기록이 가리킨 항목, 되돌리기는 소급 기록이 있는 항목).
func (r BackfillReport) Total() int { return len(r.Filled) + len(r.Kept) + len(r.Emptied) }

// BackfillExpectError 는 본 실행이 잠금 안에서 다시 잰 지문이 기대와 달라 되감았다는 것이다. 함께 나가는 보고는 지금 원장의 목록이다.
type BackfillExpectError struct{ Expect, Got string }

func (e *BackfillExpectError) Error() string {
	return fmt.Sprintf("지문이 다르다(기대 %s · 지금 %s) - 마른 실행 뒤 원장이 바뀌었거나 다른 원장의 지문이다. 되감았다(행 변경 없음 - "+
		"이벤트 번호에 틈이 남을 수 있다)", e.Expect, e.Got)
}

// BackfillCommitUnknownError 는 본 실행이 커밋을 보냈는데 서버의 답(SQLSTATE)을 못 받았다는 것이다 - 커밋됐는지 모른다. 성공으로도
// 무변경으로도 접지 않는다: 다시 마른 실행으로 원장을 대조해야 한다(커밋됐으면 채운 항목이 「그대로」로 옮겨 가 있다).
type BackfillCommitUnknownError struct{ Err error }

func (e *BackfillCommitUnknownError) Error() string {
	return "커밋 결과 미확인 - 커밋 응답을 못 받았다(커밋됐는지 모른다): " + e.Err.Error()
}

func (e *BackfillCommitUnknownError) Unwrap() error { return e.Err }

// classifyBackfillCommit 은 본체를 다 지난 본 실행(지문까지 맞았다)에서 커밋이 낸 오류를 가른다. 서버가 SQLSTATE 로 답했으면(버려진
// 트랜잭션의 COMMIT → ROLLBACK 포함) 확정 거절이라 그 오류 그대로다 - 되감겼다. 그 밖(연결 끊김 · 문맥 끝 · 드라이버 오류)은 결과 모름이다.
func classifyBackfillCommit(err error) error {
	if driverCodeOf(err).state != "" {
		return err
	}
	return &BackfillCommitUnknownError{Err: err}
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
// 되감기가 실패한 마른 실행 · 지문 거절은 성공으로 접지 않는다(그 오류 그대로). 지문이 맞은 뒤 커밋이 답 없이 실패하면
// *BackfillCommitUnknownError 다(classifyBackfillCommit).
func (s *Store) BackfillParents(ctx context.Context, opt BackfillOptions) (BackfillReport, error) {
	if !opt.DryRun && opt.Expect == "" {
		return BackfillReport{}, ErrBackfillNoExpect
	}
	var rep BackfillReport
	bodyDone := false // 본체(쓰기 · 지문 대조)가 끝났다 - 이 뒤의 오류는 커밋이 낸 것이다
	err := s.Tx(ctx, func(t *Tx) error {
		start := time.Now()
		ledger, err := t.ledgerIdentity()
		if err != nil {
			return err
		}
		if opt.Restore {
			rep, err = t.restoreBackfill()
		} else {
			rep, err = t.backfillParents()
		}
		if err != nil {
			return err
		}
		rep.Ledger = ledger
		rep.Fingerprint = rep.fingerprint()
		rep.Held = time.Since(start)
		if opt.DryRun {
			return errBackfillDryRun
		}
		if rep.Fingerprint != opt.Expect {
			return &BackfillExpectError{Expect: opt.Expect, Got: rep.Fingerprint}
		}
		bodyDone = true
		return nil
	})
	// ★ 표지는 감싸이지 않은 그대로일 때만 받는다(errors.Is 가 아니다) - runTx 는 되감기가 실패하면 원래 오류를 감싸 내고, 그때는
	//   미리 보기 · 지문 거절이 「행 변경 없음」을 말할 근거가 없다.
	if err == errBackfillDryRun {
		return rep, nil
	}
	if e, ok := err.(*BackfillExpectError); ok {
		return rep, e
	}
	if err != nil {
		if bodyDone {
			return BackfillReport{}, classifyBackfillCommit(err)
		}
		return BackfillReport{}, err
	}
	rep.Committed = true
	return rep, nil
}

// ledgerIdentity 는 원장 정체다: DB 시스템 식별자(initdb 마다 다르다 - 같은 이름 · 같은 oid 의 사본 DB 도 가른다)와 데이터베이스 oid ·
// 이름의 sha256 앞 8바이트(hex 16자). 셋 다 일반 역할이 읽는다.
func (t *Tx) ledgerIdentity() (string, error) {
	var sysid, name string
	var oid int64
	if err := t.tx.QueryRowContext(t.ctx, `SELECT (SELECT system_identifier::text FROM pg_control_system()), d.oid::bigint, d.datname
		FROM pg_database d WHERE d.datname = current_database()`).Scan(&sysid, &oid, &name); err != nil {
		return "", fmt.Errorf("원장 정체 조회 실패: %w", err)
	}
	sum := sha256.Sum256([]byte(sysid + "\x00" + strconv.FormatInt(oid, 10) + "\x00" + name))
	return hex.EncodeToString(sum[:8]), nil
}

// fingerprint 는 보고의 지문이다: 원장 정체 · 쓰는 기록의 via(모드 - 채움 줄 전부가 이 via 로 쓴다)와, 항목마다 [갈래, 자식, 최종 부모,
// 펴진 부모, 코드] JSON 한 줄을 차례대로 sha256 한 앞 8바이트(hex 16자). 갈래 · 차례 · 비움 목록이 모두 든다. 깊이 · 사유는 안 든다(쓰는
// 칸이 아니고, 사유 글은 판정 문구가 바뀌어도 같은 결과다).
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
	ref := func(p *model.ItemRef) (string, string) {
		if p == nil {
			return "", ""
		}
		return p.Project, p.Item
	}
	line("ledger", r.Ledger)
	line("via", mode)
	for _, g := range []struct {
		kind string
		es   []BackfillEntry
	}{{"fill", r.Filled}, {"keep", r.Kept}, {"empty", r.Emptied}} {
		for _, e := range g.es {
			pp, pi := ref(e.Parent)
			fp, fi := ref(e.FlattenedFrom)
			line(g.kind, e.Child.Project, e.Child.Item, pp, pi, fp, fi, e.Code)
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// backfillEvent 는 짝짓기 재료 한 줄(event 의 item.finish · item.followup_created)이다.
type backfillEvent struct {
	ID      int64
	Project string
	Session string
	Kind    string
	Payload string
}

// backfillCandidate 는 짝짓기(예약 이벤트 쪽 증거)가 항목 하나에 낸 결과다. Code 가 비면 Parent 가 늘 있고 판단 쪽 증거와 맞댈 후보다.
type backfillCandidate struct {
	Child    model.ItemRef
	Parent   *model.ItemRef
	Session  string // 후보를 낸 첫 커밋 후속 기록의 세션(판단 쪽 증거의 세션과 맞댄다)
	ChildEv  int64  // 그 후속 기록의 id(자식 좌표 이동 판정의 「그 기록 뒤」)
	ParentEv int64  // 짝 마무리 기록의 id(부모 좌표 이동 판정의 「그 기록 뒤」)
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
		g.cand.Session, g.cand.ChildEv, g.cand.ParentEv, g.cand.order = u.ev.Session, u.ev.ID, u.fin.ev.ID, u.ev.ID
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
	err := eachRow(t.ctx, t.tx, `SELECT id, project, session_id, kind, payload FROM event WHERE kind IN (?, ?) ORDER BY id`,
		[]any{eventItemFinish, eventItemFollowupCreated}, "소급 재료 이벤트", func(r *rowSet) error {
			var e backfillEvent
			var project, session sql.NullString
			if err := r.Scan(&e.ID, &project, &session, &e.Kind, &e.Payload); err != nil {
				return err
			}
			e.Project, e.Session = str(project), str(session)
			out = append(out, e)
			return nil
		})
	return out, err
}

// itemFact 는 항목 한 줄에서 소급이 읽는 것이다.
type itemFact struct {
	CreatedAt time.Time
	Parent    *model.ItemRef // 지금 부모(전체 좌표)
}

// finishJudgment 는 handoff 판단 하나와 그 item 링크다. 링크 좌표는 이동을 따라간 지금 좌표다(MoveItem 이 판단 링크의 target_project
// 를 새 자리로 다시 쓴다 - RewriteJudgmentLinkProject).
type finishJudgment struct {
	ID      string
	Session string
	At      time.Time
	Links   []model.ItemRef
}

// moveRecord 는 item.move 기록 하나다(롤백 표지가 있는 시도는 옮기지 않았으므로 안 읽는다).
type moveRecord struct {
	ID             int64
	At             time.Time
	Item, From, To string
}

// parentRecord 는 자식 좌표에 남은 부모 결정 기록(item.parent · item.followup_parent_skipped) 하나다.
type parentRecord struct {
	ID    int64
	At    time.Time
	Kind  string
	Via   string         // item.parent 의 입구
	After *model.ItemRef // item.parent 의 after
	Bad   bool           // item.parent 인데 via · after 를 못 읽었다
}

// label 은 기록 하나의 사람 말 표기다(사유 글).
func (r parentRecord) label() string {
	if r.Kind != EventItemParent {
		return r.Kind
	}
	if r.Bad {
		return EventItemParent + " (못 읽음)"
	}
	return EventItemParent + " via " + clip(r.Via, 40)
}

// backfillFacts 는 잠금을 쥔 트랜잭션에서 한 번에 읽은 판정 재료다 - 순수 판정(classifyBackfill · classifyRestore)의 입력이다.
type backfillFacts struct {
	Items     map[model.ItemRef]itemFact
	Judgments map[model.ItemRef][]*finishJudgment // 링크 좌표 → 그 좌표를 링크한 handoff 판단(id 순). 되돌리기는 안 읽는다
	Records   map[model.ItemRef][]parentRecord    // 자식 좌표 → 부모 결정 기록(id 순)
	Recorded  []model.ItemRef                     // 기록이 있는 좌표(첫 기록 순)
	Moves     []moveRecord                        // id 순
}

// backfillFacts 는 재료를 이 트랜잭션에서 읽는다. 항목 좌표를 못 읽는 부모 기록 · 이동 기록이 하나라도 있으면 아무것도 안 하고 선다 - 그
// 기록이 어느 카드의 것인지 몰라 「기록 없음」 · 「이동 없음」을 말할 수 없다(안 보임 ≠ 없음).
func (t *Tx) backfillFacts(withJudgments bool) (*backfillFacts, error) {
	f := &backfillFacts{Items: map[model.ItemRef]itemFact{}, Judgments: map[model.ItemRef][]*finishJudgment{},
		Records: map[model.ItemRef][]parentRecord{}}
	if err := eachRow(t.ctx, t.tx, `SELECT project, id, created_at, parent_project, parent_id FROM item`, nil, "소급 재료 항목",
		func(r *rowSet) error {
			var ref model.ItemRef
			var at string
			var pp, pid sql.NullString
			if err := r.Scan(&ref.Project, &ref.Item, &at, &pp, &pid); err != nil {
				return err
			}
			ts, err := parseTime(at)
			if err != nil {
				return err
			}
			f.Items[ref] = itemFact{CreatedAt: ts, Parent: decodeParent(ref.Project, pp, pid)}
			return nil
		}); err != nil {
		return nil, err
	}
	if withJudgments {
		if err := t.readFinishJudgments(f); err != nil {
			return nil, err
		}
	}
	if err := eachRow(t.ctx, t.tx, `SELECT id, at, project, kind, payload FROM event WHERE kind IN (?, ?) ORDER BY id`,
		[]any{EventItemParent, EventItemFollowupParentSkipped}, "부모 결정 기록", func(r *rowSet) error {
			var rec parentRecord
			var at, payload string
			var project sql.NullString
			if err := r.Scan(&rec.ID, &at, &project, &rec.Kind, &payload); err != nil {
				return err
			}
			var err error
			if rec.At, err = parseTime(at); err != nil {
				return err
			}
			item, ok, err := payloadTopString(payload, "item")
			if err != nil || !ok || item == "" || !project.Valid || project.String == "" {
				return fmt.Errorf("부모 결정 기록 %d 의 항목 좌표를 못 읽었다 - 어느 카드의 기록인지 몰라 소급 · 되돌리기를 하지 않는다", rec.ID)
			}
			if rec.Kind == EventItemParent {
				via, vok, verr := payloadTopString(payload, "via")
				raw, aok, aerr := payloadTopRaw(payload, "after")
				rec.Via = via
				if verr != nil || aerr != nil || !vok || !aok || json.Unmarshal(raw, &rec.After) != nil {
					rec.Bad = true
				}
			}
			ref := model.ItemRef{Project: project.String, Item: item}
			if _, seen := f.Records[ref]; !seen {
				f.Recorded = append(f.Recorded, ref)
			}
			f.Records[ref] = append(f.Records[ref], rec)
			return nil
		}); err != nil {
		return nil, err
	}
	if err := eachRow(t.ctx, t.tx, `SELECT id, at, payload FROM event WHERE kind = ? ORDER BY id`, []any{eventItemMove}, "이동 기록",
		func(r *rowSet) error {
			var m moveRecord
			var at, payload string
			if err := r.Scan(&m.ID, &at, &payload); err != nil {
				return err
			}
			var err error
			if m.At, err = parseTime(at); err != nil {
				return err
			}
			if payloadTxOutcome(payload) == TxRolledBack {
				return nil // 옮기지 않은 시도
			}
			var ok [3]bool
			var errs [3]error
			m.Item, ok[0], errs[0] = payloadTopString(payload, "item")
			m.From, ok[1], errs[1] = payloadTopString(payload, "from")
			m.To, ok[2], errs[2] = payloadTopString(payload, "to")
			if errors.Join(errs[:]...) != nil || !ok[0] || !ok[1] || !ok[2] || m.Item == "" || m.From == "" || m.To == "" {
				return fmt.Errorf("이동 기록 %d 의 item · from · to 를 못 읽었다 - 어느 좌표를 옮겼는지 몰라 소급 · 되돌리기를 하지 않는다", m.ID)
			}
			f.Moves = append(f.Moves, m)
			return nil
		}); err != nil {
		return nil, err
	}
	return f, nil
}

// readFinishJudgments 는 handoff 판단의 item 링크를 읽어 링크 좌표마다 색인한다. 링크 좌표는 COALESCE(target_project, 판단의 프로젝트) 다
// (읽는 쪽 모두와 같은 해석). 프로젝트 없는 판단의 같은 프로젝트 링크는 좌표가 없어 버린다.
func (t *Tx) readFinishJudgments(f *backfillFacts) error {
	var cur *finishJudgment
	return eachRow(t.ctx, t.tx, `SELECT j.id, j.session_id, j.at, l.target_id, COALESCE(l.target_project, j.project)
		FROM judgment j JOIN judgment_link l ON l.judgment_id = j.id
		WHERE j.kind = ? AND l.target_kind = ? ORDER BY j.id, l.target_id`, []any{string(model.JudgmentHandoff), "item"}, "마무리 판단 링크",
		func(r *rowSet) error {
			var id, at, target string
			var session, project sql.NullString
			if err := r.Scan(&id, &session, &at, &target, &project); err != nil {
				return err
			}
			if cur == nil || cur.ID != id {
				ts, err := parseTime(at)
				if err != nil {
					return err
				}
				cur = &finishJudgment{ID: id, Session: str(session), At: ts}
			}
			if !project.Valid || project.String == "" {
				return nil
			}
			ref := model.ItemRef{Project: project.String, Item: target}
			cur.Links = append(cur.Links, ref)
			f.Judgments[ref] = append(f.Judgments[ref], cur)
			return nil
		})
}

// movedAfter 는 좌표 at 에 그 기록 뒤 들어오거나 나간 이동 기록의 첫 것이다(없으면 nil). 「뒤」는 이동 기록의 id 가 afterID 보다 크거나,
// since 가 있으면 그 시각보다 늦은 것 - 둘 중 하나라도다. 예약 기록은 커밋 뒤 따로 흘러가 흘린 순서(id)가 업무 순서와 갈릴 수 있어, 업무
// 시각(마무리 판단의 시각)을 알면 그것으로도 잰다.
func movedAfter(moves []moveRecord, at model.ItemRef, afterID int64, since *time.Time) *moveRecord {
	for i := range moves {
		m := &moves[i]
		if m.Item != at.Item || (m.From != at.Project && m.To != at.Project) {
			continue
		}
		if m.ID > afterID || (since != nil && m.At.After(*since)) {
			return m
		}
	}
	return nil
}

// moveReason 은 이동 판정의 사유 글이다.
func moveReason(side string, at model.ItemRef, m *moveRecord) string {
	return fmt.Sprintf("%s 좌표 %s/%s 에 그 기록 뒤 이동 기록 %d(%s → %s)이 있다 - 지금 그 좌표의 카드가 그 기록의 카드라고 입증하지 못한다",
		side, clip(at.Project, 64), clip(at.Item, 100), m.ID, clip(m.From, 64), clip(m.To, 64))
}

// finishEvidence 는 판단 쪽 증거다: 자식 좌표를 링크하고 시각이 카드의 created_at 과 같은 handoff 판단이 **정확히 하나**이고, 그 판단의
// 링크 가운데 같은 시각에 만든 카드가 아닌 것(= 마무리 카드)이 **정확히 하나**일 때 그 판단과 마무리 카드를 낸다. 아니면 코드와 사유다.
func finishEvidence(child model.ItemRef, createdAt time.Time, f *backfillFacts) (*finishJudgment, model.ItemRef, string, string) {
	var js []*finishJudgment
	for _, j := range f.Judgments[child] {
		if j.At.Equal(createdAt) {
			js = append(js, j)
		}
	}
	switch {
	case len(js) == 0:
		return nil, model.ItemRef{}, BackfillEvidenceMissing,
			"그 카드를 만든 마무리 판단(카드와 같은 시각에 쓰고 그 카드를 링크한 handoff)이 없다 - 예약 이벤트 쪽 증거뿐이다"
	case len(js) > 1:
		return nil, model.ItemRef{}, BackfillEvidenceMismatch, fmt.Sprintf("그 카드를 만든 시각의 마무리 판단이 %d 개다", len(js))
	}
	j := js[0]
	var finished []model.ItemRef
	for _, l := range j.Links {
		if it, ok := f.Items[l]; ok && it.CreatedAt.Equal(j.At) {
			continue // 같은 마무리가 만든 후속
		}
		finished = append(finished, l)
	}
	if len(finished) != 1 {
		return nil, model.ItemRef{}, BackfillEvidenceMismatch,
			fmt.Sprintf("마무리 판단 %s 가 마무리 카드 후보(같은 시각에 만들지 않은 링크)를 %d 개 댄다", clip(j.ID, 40), len(finished))
	}
	return j, finished[0], "", ""
}

// backfillVerdict 는 후보 하나의 판정이다. write 면 SetParent 로 쓴다(그 판정의 거절은 거기서 난다).
type backfillVerdict struct {
	keep, empty  bool
	code, reason string
	parent       *model.ItemRef // 그대로면 지금 부모
}

func emptied(code, reason string) backfillVerdict {
	return backfillVerdict{empty: true, code: code, reason: reason}
}

// classifyBackfill 은 짝짓기 후보 c 를 재료 f 로 가른다(순수 함수). 차례:
//
//  1. 자식에게 부모 결정 기록이 있으면 그대로(has_parent_history) - 대상 밖이다. 짝 결과와 무관하다.
//  2. 짝(예약 이벤트 쪽 증거)의 코드가 있으면 그 코드.
//  3. 자식 좌표(후속 기록 뒤) · 부모 좌표(마무리 기록 뒤)에 이동 입출이 있으면 moved_identity.
//  4. 자식 행이 없으면 item_missing.
//  5. 판단 쪽 증거(finishEvidence)가 없거나 서지 않으면 그 코드. 두 증거의 세션 · 마무리 카드가 다르면 evidence_mismatch.
//  6. 업무 시각(마무리 판단의 시각) 뒤의 이동 입출(흘림 순서가 갈린 기록)도 moved_identity.
//  7. 부모 좌표의 카드가 마무리 뒤에 만들어졌으면 card_changed(지우고 새로 만든 교체 - 이동 기록이 없다).
//
// 다 지나면 쓴다(SetParent 의 판정 표가 마지막 관문이다).
func classifyBackfill(c backfillCandidate, f *backfillFacts) backfillVerdict {
	if recs := f.Records[c.Child]; len(recs) > 0 {
		return backfillVerdict{keep: true, code: BackfillHasParentHistory, parent: f.Items[c.Child].Parent,
			reason: fmt.Sprintf("부모를 정한 기록이 %d 건 있다(마지막 %s) - 판 27 뒤 마무리가 정했거나 누가 이미 손댔다", len(recs),
				recs[len(recs)-1].label())}
	}
	if c.Code != "" {
		return emptied(c.Code, c.Reason)
	}
	if m := movedAfter(f.Moves, c.Child, c.ChildEv, nil); m != nil {
		return emptied(BackfillMovedIdentity, moveReason("자식", c.Child, m))
	}
	if m := movedAfter(f.Moves, *c.Parent, c.ParentEv, nil); m != nil {
		return emptied(BackfillMovedIdentity, moveReason("부모", *c.Parent, m))
	}
	child, ok := f.Items[c.Child]
	if !ok {
		return emptied(judge.CodeItemMissing, "그 좌표에 항목이 없다(옮겨졌거나 지워졌다)")
	}
	j, fin, code, reason := finishEvidence(c.Child, child.CreatedAt, f)
	switch {
	case code != "":
		return emptied(code, reason)
	case j.Session != c.Session:
		return emptied(BackfillEvidenceMismatch, fmt.Sprintf("마무리 판단 %s 의 세션과 후속 기록의 세션이 다르다", clip(j.ID, 40)))
	case fin != *c.Parent:
		return emptied(BackfillEvidenceMismatch, fmt.Sprintf("마무리 판단 %s 의 마무리 카드는 %s/%s 다 - 짝 마무리 기록과 다르다",
			clip(j.ID, 40), clip(fin.Project, 64), clip(fin.Item, 100)))
	}
	if m := movedAfter(f.Moves, c.Child, c.ChildEv, &j.At); m != nil {
		return emptied(BackfillMovedIdentity, moveReason("자식", c.Child, m))
	}
	if m := movedAfter(f.Moves, *c.Parent, c.ParentEv, &j.At); m != nil {
		return emptied(BackfillMovedIdentity, moveReason("부모", *c.Parent, m))
	}
	if p, ok := f.Items[*c.Parent]; ok && p.CreatedAt.After(j.At) {
		return emptied(BackfillCardChanged, fmt.Sprintf("부모 좌표의 카드가 마무리(%s) 뒤 %s 에 만들어졌다", fmtTime(j.At), fmtTime(p.CreatedAt)))
	}
	return backfillVerdict{}
}

// backfillParents 는 소급 한 번이다(같은 트랜잭션 - 잠금을 쥔 뒤 재료를 읽는다).
func (t *Tx) backfillParents() (BackfillReport, error) {
	var rep BackfillReport
	events, err := t.backfillEvents()
	if err != nil {
		return rep, err
	}
	f, err := t.backfillFacts(true)
	if err != nil {
		return rep, err
	}
	for _, c := range pairFollowups(events) {
		e := BackfillEntry{Child: c.Child, Parent: c.Parent, Depth: c.Depth}
		v := classifyBackfill(c, f)
		switch {
		case v.keep:
			e.Parent, e.Code, e.Reason = v.parent, v.code, v.reason
			rep.Kept = append(rep.Kept, e)
			continue
		case v.empty:
			e.Code, e.Reason = v.code, v.reason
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
		if res.Unchanged { // KeepParent - 기록 없이 부모가 있다(1 과 3 이 거른 뒤라 원장에 없어야 할 꼴이다 - 덮지 않는다)
			e.Code, e.Reason = BackfillHasParentHistory, "부모 기록 없이 부모 칸이 차 있다 - 덮지 않는다"
			rep.Kept = append(rep.Kept, e)
			continue
		}
		e.FlattenedFrom = res.FlattenedFrom
		rep.Filled = append(rep.Filled, e)
	}
	return rep, nil
}

// restoreVerdict 는 되돌리기 판정이다.
type restoreVerdict struct {
	target, detach, keep bool
	code, reason         string
	parent               *model.ItemRef // 마지막 소급 기록의 after
}

// classifyRestore 는 자식 좌표 child 의 되돌리기를 가른다(순수 함수). 소급 기록(item.parent via backfill)이 한 번이라도 있던 좌표만
// 대상이다. 마지막이 되돌리기이고 지금 부모가 없으면 그대로. 뗄 조건은 셋 다다: 마지막 item.parent 가 그 소급 기록 · 지금 부모가 그
// 기록의 after · 그 기록 뒤(id 또는 시각) 그 좌표에 이동 입출 없음. 아니면 건너뛴다(restore_skipped - 덮지 않는다).
func classifyRestore(child model.ItemRef, f *backfillFacts) restoreVerdict {
	var recs []parentRecord
	var bf *parentRecord // 마지막 소급 기록
	for _, r := range f.Records[child] {
		if r.Kind != EventItemParent {
			continue
		}
		recs = append(recs, r)
		if !r.Bad && r.Via == ViaBackfill {
			r := r
			bf = &r
		}
	}
	if bf == nil {
		return restoreVerdict{}
	}
	v := restoreVerdict{target: true, parent: bf.After}
	last := recs[len(recs)-1]
	it, exists := f.Items[child]
	m := movedAfter(f.Moves, child, bf.ID, &bf.At)
	switch {
	case exists && !last.Bad && last.Via == ViaBackfillRestore && it.Parent == nil:
		v.keep = true
	case m != nil:
		v.code, v.reason = BackfillRestoreSkipped, moveReason("자식", child, m)
	case !exists:
		v.code, v.reason = judge.CodeItemMissing, "그 좌표에 항목이 없다(옮겨졌거나 지워졌다)"
	case last.ID != bf.ID: // 못 읽은 기록도 여기다(소급 기록 bf 는 읽은 것만이다)
		v.code, v.reason = BackfillRestoreSkipped, fmt.Sprintf("소급 뒤 부모를 바꾼 기록이 있다(마지막 %s) - 덮지 않는다", last.label())
	case bf.After == nil || !model.SameRef(it.Parent, bf.After):
		v.code, v.reason = BackfillRestoreSkipped, "지금 부모가 소급한 부모가 아니다(기록 없이 칸이 바뀌었다) - 덮지 않는다"
	default:
		v.detach = true
	}
	return v
}

// restoreBackfill 은 되돌리기 한 번이다: 부모 기록을 id 순으로 읽어 소급 기록이 있던 좌표마다 classifyRestore 로 가르고, 뗄 것만
// SetParent(via backfill_restore)로 뗀다. 기록 · 이동을 못 읽으면 아무것도 안 하고 선다(backfillFacts).
func (t *Tx) restoreBackfill() (BackfillReport, error) {
	rep := BackfillReport{Restore: true}
	f, err := t.backfillFacts(false)
	if err != nil {
		return rep, err
	}
	for _, child := range f.Recorded {
		v := classifyRestore(child, f)
		if !v.target {
			continue
		}
		e := BackfillEntry{Child: child, Parent: v.parent, Code: v.code, Reason: v.reason}
		switch {
		case v.keep:
			rep.Kept = append(rep.Kept, e)
		case v.detach:
			if _, err := t.SetParent(ParentWrite{Child: child, Via: ViaBackfillRestore}); err != nil {
				return rep, err // 떼기는 판정이 늘 받는다 - 거절이면 결함이다
			}
			rep.Filled = append(rep.Filled, e)
		default:
			rep.Emptied = append(rep.Emptied, e)
		}
	}
	return rep, nil
}
