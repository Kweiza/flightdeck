package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 사람 차례 규약 이관 - 열린 옛 카드(status:owner*)를 새 이름(status:human*)으로 옮기고 사람 차례의 빈 담당자를 소유자 계정으로
// 채우는 전용 적용 · 복원 경로(`fd admin board-convention`).
//
// ★ 왜 일반 `fd label` 로 안 하나. label 은 실행자를 기본 담당자로 쓰고(소유자가 아니다), 역실행해도 옛 철자가 다시 새 이름으로
//   바뀌어 원래대로 못 돌린다. 이관은 소유자 계정으로 채우고, 한 건마다 꼬리표 · 담당자의 전후값과 사유를 쓰기와 같은 Tx 의
//   item.convention 에 남긴다 - 되돌리기는 그 기록만 읽는다(DB 사본 복원은 이관 뒤의 모든 쓰기를 잃는 별도 절차다).
// ★ 열린 카드만 바꾼다 - 닫힌 카드는 이관도 되돌리기도 안 건드린다. 다시 돌려도 바뀌는 것이 0 이다(이미 새 이름 · 담당자가 있다).

// ConventionReason 은 이관 기록의 사유다. 되돌리기 기록은 ConventionRestoreReason 이다.
const (
	ConventionReason        = "규약 이관"
	ConventionRestoreReason = "규약 이관 되돌리기"
)

// ConventionChange 는 이관 · 되돌리기 한 건이다.
type ConventionChange struct {
	Project, ItemID               string
	LabelsBefore, LabelsAfter     []string
	AssigneeBefore, AssigneeAfter string
}

// ConventionResult 는 한 번 돌린 결과다. Skipped 는 되돌리기가 이관 뒤 다른 쓰기로 바뀐 카드라 건너뛴 것이다. 남은 수(Legacy ·
// Unassigned)는 쓰기 뒤의 열린 카드를 다시 센 것이다 - 이관 뒤 둘 다 0 이어야 한다.
type ConventionResult struct {
	Changes    []ConventionChange
	Skipped    []string
	Legacy     int // 옛 이름(status:owner*)이 남은 열린 카드
	Unassigned int // 사람 차례인데 담당자가 빈 열린 카드(V3 위반)
	// LedgerUnassigned 는 이 명령이 **바꾸기 전** 원장 전체(닫힌 카드 포함)의 담당자 없는 사람 차례 행 수다(store.UnassignedHumanRows).
	// 미리 보기의 Unassigned 는 가상 적용 뒤 열린 카드라 이 수와 다르다 - Postgres 이관 전 확인은 이 수로 한다(README).
	LedgerUnassigned int
	// LedgerCounted 는 LedgerUnassigned 를 쟀다는 것이다. 이관이 거절돼도(꺼진 소유자 등) 잰 수는 남는다 - 미리 보기가 서도 이관 전
	// 확인 수치를 낸다. 거짓이면 LedgerUnassigned 의 0 은 「0 행」이 아니라 「못 쟀다」다.
	LedgerCounted bool
}

// conventionPayload 는 item.convention 의 payload 다.
type conventionPayload struct {
	Item           string   `json:"item"`
	Reason         string   `json:"reason"`
	Restore        bool     `json:"restore"`
	Before         []string `json:"before"`
	After          []string `json:"after"`
	AssigneeBefore string   `json:"assignee_before"`
	AssigneeAfter  string   `json:"assignee_after"`
	By             string   `json:"by"`
}

func (p conventionPayload) asMap() map[string]any {
	return map[string]any{"item": p.Item, "reason": p.Reason, "restore": p.Restore, "before": p.Before, "after": p.After,
		"assignee_before": p.AssigneeBefore, "assignee_after": p.AssigneeAfter, "by": p.By}
}

// errDryRun 은 미리 보기를 되감는 표지다.
var errDryRun = errors.New("미리 보기 - 쓰지 않는다")

// ConventionRefusedError 는 이관이 설 수 없다는 것이다 - 한 Tx 라 아무것도 안 바뀐다. Cards 는 막은 카드의 좌표(프로젝트/항목)다.
type ConventionRefusedError struct {
	Reason string
	Cards  []string
}

func (e *ConventionRefusedError) Error() string {
	if len(e.Cards) == 0 {
		return "규약 이관 거절: " + e.Reason
	}
	return fmt.Sprintf("규약 이관 거절: %s - %s", e.Reason, strings.Join(e.Cards, ", "))
}

// PlanConvention 은 열린 카드 하나를 새 규약으로 옮긴 꼬리표 · 담당자다. 순수 함수다. 바꿀 것이 없으면 거짓이다.
// 옛 이름은 새 이름으로 바꾸고(순서 유지), 사람 상태는 두 철자가 겹치면 하나로 접고, 사람 차례인데 담당자가 비면 owner 로 채운다.
//
//   - 사람 상태는 한 카드에 하나다(쓰기의 PlanHumanLabels 와 같은 배타). 옛 카드에 서로 다른 사람 상태가 둘 이상이면(예: owner 와
//     owner-done) 어느 것을 남길지 이관이 정할 수 없다 - judge.HumanConflictError 로 거절하고 부른 쪽이 그 카드의 좌표를 낸다.
//   - 사람 상태가 아닌 꼬리표는 받은 그대로다(중복도 그대로) - 이관은 사람 차례 규약만 옮긴다.
func PlanConvention(labels []string, assignee, owner string) ([]string, string, bool, error) {
	out := make([]string, 0, len(labels))
	var human []string // 이 카드의 사람 상태(새 이름, 처음 나온 순서)
	for _, l := range labels {
		c := l
		if n, ok := judge.LegacyHumanStatus[judge.LabelKey(l)]; ok {
			c = n
		}
		if k := judge.LabelKey(c); slices.Contains(judge.HumanStatuses, k) {
			if slices.Contains(human, k) {
				continue // 같은 사람 상태의 두 철자 - 하나로 접는다
			}
			human = append(human, k)
		}
		out = append(out, c)
	}
	if len(human) > 1 {
		return nil, "", false, &judge.HumanConflictError{States: human}
	}
	a := assignee
	if judge.NeedsAssignee(out, a) {
		a = owner
	}
	return out, a, !slices.Equal(out, labels) || a != assignee, nil
}

// ApplyConvention 은 열린 옛 카드를 이관한다(restore 면 되돌린다). dryRun 이면 계산만 하고 쓰지 않는다. 한 Tx 다 - 중간에 서면
// 아무것도 안 바뀐다. by 는 기록에 남길 실행 표면이다.
//
// 오류(거절 포함)면 결과에는 바꾸기 전 원장 수(LedgerUnassigned · LedgerCounted)만 남는다 - 계획한 변경 · 남은 수는 되감긴 쓰기의
// 것이라 버린다. 그 수는 쓰기 전에 같은 Tx 에서 잰 것이라 거절과 상관없이 맞다(README 의 이관 전 확인이 미리 보기의 거절에도 선다).
func (s *Service) ApplyConvention(ctx context.Context, restore, dryRun bool, by string) (ConventionResult, error) {
	var res ConventionResult
	err := s.st.Tx(ctx, func(t *store.Tx) error {
		res = ConventionResult{}
		n, err := t.UnassignedHumanRows()
		if err != nil {
			return err
		}
		res.LedgerUnassigned, res.LedgerCounted = n, true
		if restore {
			err = restoreConvention(t, by, &res)
		} else {
			err = applyConvention(t, by, &res)
		}
		if err != nil {
			return err
		}
		if err := countConvention(t, &res); err != nil {
			return err
		}
		// ★ 잔여 위반은 이 Tx 안에서 오류로 되감는다 - 소유자 계정이 없는 원장의 담당자 없는 새 이름 카드는 PlanConvention 이 「바꿀 것
		//   없음」으로 건너뛰어, 다른 카드만 옮긴 채 커밋하고 실패를 보고하게 된다. 미리 보기는 남은 수를 그대로 보인다(되감는다).
		if !restore && !dryRun && (res.Legacy > 0 || res.Unassigned > 0) {
			admins, err := t.AdminCount()
			if err != nil {
				return err
			}
			return &ConventionRefusedError{Reason: fmt.Sprintf("옮긴 뒤에도 열린 카드에 옛 이름 %d · 담당자 없는 사람 차례 %d 가 남는다 "+
				"(%s) - 아무것도 안 바꿨다", res.Legacy, res.Unassigned, noAssigneeGuidance(admins))}
		}
		if dryRun {
			return errDryRun
		}
		return nil
	})
	if err != nil && !errors.Is(err, errDryRun) {
		return ConventionResult{LedgerUnassigned: res.LedgerUnassigned, LedgerCounted: res.LedgerCounted}, err
	}
	return res, nil
}

func applyConvention(t *store.Tx, by string, res *ConventionResult) error {
	items, err := t.OpenItemsAll()
	if err != nil {
		return err
	}
	owner, err := t.OwnerAccount()
	if err != nil {
		return err
	}
	// 계획을 다 세운 **뒤에** 쓴다 - 사람 상태가 둘인 카드가 하나라도 있으면 그 좌표를 다 모아 아무것도 쓰기 전에 거절한다.
	type plan struct {
		it       model.Item
		labels   []string
		assignee string
	}
	var plans []plan
	var conflicts []string
	for _, it := range items {
		labels, assignee, changed, err := PlanConvention(it.Labels, it.Assignee, owner)
		var hc *judge.HumanConflictError
		if errors.As(err, &hc) {
			conflicts = append(conflicts, fmt.Sprintf("%s/%s %v", it.Project, it.ID, hc.States))
			continue
		}
		if err != nil {
			return err
		}
		if changed {
			plans = append(plans, plan{it, labels, assignee})
		}
	}
	if len(conflicts) > 0 {
		return &ConventionRefusedError{Cards: conflicts,
			Reason: "사람 상태가 둘 이상인 열린 카드가 있다 - 어느 것을 남길지 `fd label <항목> --rm <꼬리표>` 로 하나만 남긴 뒤 다시 돌려라"}
	}
	for _, p := range plans {
		// 빈 담당자를 채우는 카드는 꼬리표 쓰기의 기본값과 같은 길(defaultAssignee)로 채운다. 이관은 실행자와 상관없이 소유자 계정으로
		// 채우므로 서버 안 호출 주체로 부른다 - 소유자가 없으면 no_assignee_account, 꺼져 있으면 assignee_disabled 로 통째로 선다.
		if judge.NeedsAssignee(p.labels, p.it.Assignee) {
			a, err := defaultAssignee(t, auth.Principal{})
			if err != nil {
				return err
			}
			p.assignee = a
		}
		if err := writeConvention(t, p.it, p.labels, p.assignee, ConventionReason, false, by, res); err != nil {
			return err
		}
	}
	return nil
}

func restoreConvention(t *store.Tx, by string, res *ConventionResult) error {
	recs, err := t.ConventionRecords()
	if err != nil {
		return err
	}
	latest := map[[2]string]conventionPayload{} // (프로젝트, 항목) → 마지막 기록
	var order [][2]string
	for _, r := range recs {
		var p conventionPayload
		if err := json.Unmarshal([]byte(r.Payload), &p); err != nil {
			return fmt.Errorf("규약 이관 기록 %d 을 못 읽었다: %w", r.ID, err)
		}
		k := [2]string{r.Project, p.Item}
		if _, ok := latest[k]; !ok {
			order = append(order, k)
		}
		latest[k] = p
	}
	for _, k := range order {
		p := latest[k]
		if p.Restore {
			continue // 이미 되돌렸다
		}
		it, err := t.GetItem(k[0], k[1])
		if errors.Is(err, store.ErrNotFound) {
			res.Skipped = append(res.Skipped, k[0]+"/"+k[1])
			continue
		}
		if err != nil {
			return err
		}
		if it.State != model.ItemOpen || !slices.Equal(it.Labels, p.After) || it.Assignee != p.AssigneeAfter {
			res.Skipped = append(res.Skipped, k[0]+"/"+k[1]) // 닫혔거나 이관 뒤 다른 쓰기가 바꿨다 - 덮지 않는다
			continue
		}
		assignee := p.AssigneeBefore
		if judge.NeedsAssignee(p.Before, assignee) {
			assignee = it.Assignee // 원래 V3 위반이던 카드 - 담당자까지 비우면 트리거에 선다. 꼬리표만 되돌린다
		}
		if err := writeConvention(t, it, p.Before, assignee, ConventionRestoreReason, true, by, res); err != nil {
			return err
		}
	}
	return nil
}

func writeConvention(t *store.Tx, it model.Item, labels []string, assignee, reason string, restore bool, by string, res *ConventionResult) error {
	p := conventionPayload{Item: it.ID, Reason: reason, Restore: restore, Before: it.Labels, After: labels,
		AssigneeBefore: it.Assignee, AssigneeAfter: assignee, By: by}
	if err := t.WriteConvention(it.Project, it.ID, labels, assignee, p.asMap()); err != nil {
		return err
	}
	res.Changes = append(res.Changes, ConventionChange{Project: it.Project, ItemID: it.ID,
		LabelsBefore: it.Labels, LabelsAfter: labels, AssigneeBefore: it.Assignee, AssigneeAfter: assignee})
	return nil
}

// countConvention 은 쓰기 뒤 열린 카드에서 옛 이름 · 담당자 없는 사람 차례를 센다.
func countConvention(t *store.Tx, res *ConventionResult) error {
	items, err := t.OpenItemsAll()
	if err != nil {
		return err
	}
	for _, it := range items {
		for _, l := range it.Labels {
			if _, ok := judge.LegacyHumanStatus[judge.LabelKey(l)]; ok {
				res.Legacy++
				break
			}
		}
		if judge.NeedsAssignee(it.Labels, it.Assignee) {
			res.Unassigned++
		}
	}
	return nil
}
