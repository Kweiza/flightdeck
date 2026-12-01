package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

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

// PlanConvention 은 열린 카드 하나를 새 규약으로 옮긴 꼬리표 · 담당자다. 순수 함수다. 바꿀 것이 없으면 거짓이다.
// 옛 이름은 새 이름으로 바꾸고(순서 유지, 겹치면 하나), 사람 차례인데 담당자가 비면 owner 로 채운다.
func PlanConvention(labels []string, assignee, owner string) ([]string, string, bool) {
	out := make([]string, 0, len(labels))
	seen := make(map[string]bool, len(labels))
	for _, l := range labels {
		c := l
		if n, ok := judge.LegacyHumanStatus[judge.LabelKey(l)]; ok {
			c = n
		}
		if seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	a := assignee
	if judge.NeedsAssignee(out, a) {
		a = owner
	}
	return out, a, !slices.Equal(out, labels) || a != assignee
}

// ApplyConvention 은 열린 옛 카드를 이관한다(restore 면 되돌린다). dryRun 이면 계산만 하고 쓰지 않는다. 한 Tx 다 - 중간에 서면
// 아무것도 안 바뀐다. by 는 기록에 남길 실행 표면이다.
func (s *Service) ApplyConvention(ctx context.Context, restore, dryRun bool, by string) (ConventionResult, error) {
	var res ConventionResult
	err := s.st.Tx(ctx, func(t *store.Tx) error {
		res = ConventionResult{}
		var err error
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
		if dryRun {
			return errDryRun
		}
		return nil
	})
	if errors.Is(err, errDryRun) {
		err = nil
	}
	return res, err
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
	for _, it := range items {
		labels, assignee, changed := PlanConvention(it.Labels, it.Assignee, owner)
		if !changed {
			continue
		}
		if assignee == "" && judge.NeedsAssignee(labels, "") {
			return &AssignRefusedError{Code: "no_assignee_account",
				Reason:   "사람 차례 카드의 담당자로 정할 소유자 계정이 없다",
				Guidance: "`fd admin bootstrap` 으로 첫 관리자를 만든 뒤 다시 돌려라."}
		}
		if err := writeConvention(t, it, labels, assignee, ConventionReason, false, by, res); err != nil {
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
