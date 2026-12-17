package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/store/pg"
)

// `fd migrate --to N`(N 이 지금 판보다 낮다)의 내림을 잠근다: 인덱스만 더한 증분, 이관 판 위의 새 표만 더한 증분, 이관 판 위의
// NULL 칸만 더한 증분, 명시 폐기 표 하나를 지운 증분만 내리고(DownSteps), 내리면 그 인덱스 · 빈 새 표 · 모두 NULL 인 칸과 판 행만
// 사라지거나 폐기 표가 빈 채로 돌아오고 행은 그대로이며, 다시 올리면 같은 것이 선다. 그 아래로는 거절하고 아무것도 안 바꾼다.

// 내릴 수 있는 증분은 더하기만 한 것(pg.AdditionOf)과 명시 폐기 표 하나를 지운 것(pg.RetiredOf - 038 의 session_inbox)뿐이다(pg.ShapeOf -
// 내림 판정 downShape 가 그대로 쓴다). 기준선(판 18) 위의 증분 가운데
// 지금은 019(event_by_project_kind) · 023(event_human_turn_by_item) · 024(서브 프로젝트 표 둘) · 025(항목 고정 칸과 그 부분 색인,
// 개정 행 고정 셈 칸 둘) · 026(세션의 띄운 자리 · 사람이 연 세션 칸) · 027(항목의 부모 칸 둘과 그 부분 색인) · 028(저장된 보기 · 탭 순서 표 둘) · 029(알림 · 알림 대상 표 둘) · 030(세션의 띄움 기록 칸
// 셋과 그 부분 색인) · 031(기기 점유 · 기기 세션 관측 · 알림 시도 표 셋) · 032(첨부 표 둘) · 033(기기 관측 표 넷) · 034(서버 비밀 표) ·
// 035(물은 대화의 묶음 칸 셋) · 036(대화 관측 보존 표) · 037(세션을 대화로 찾는 색인) · 038(받는 곳 표를 걷는다 - 내리면 빈 채로
// 되살린다)이다. 그 사이 020(계정 · 귀속)은 표 · 칸을 더하고 옛 행에 값을 쓰며, 021(암호 재설정 링크)은 표를 더하지만
// 이관 판 아래라 옮기는 표이고, 022(담당자 · 띄운 세션)는 칸을 더하지만 이관 판 아래라 옮기는 칸이므로 내리지 않는다 - 판 20
// 원장은 19 로, 판 21 원장은 20 으로, 판 22 원장은 21 로 못 내린다. 판 31 원장은 22 까지만 내린다(그 아래는 증분 022 에서 선다).
// 기준선은 증분이 아니라 내리지 않는다. 047(계정 단계 원장의 빈 행위자 칸 귀속 · NOT NULL 잠금)은 명시 잠금 규칙이라 NOT NULL 만 걷고
// 내린다(채운 값은 판 46 도 받는다).
func TestDownStepsLowerOnlyAdditiveSteps(t *testing.T) {
	var downable []int
	var index, tables, cols, retired, locked []string
	for _, m := range pgMigrations {
		add, ok := downShape(m)
		if !ok {
			continue
		}
		downable = append(downable, m.To)
		if add.Retired != "" {
			retired = append(retired, fmt.Sprintf("%d %s", m.To, add.Retired))
		}
		for _, c := range add.Locked {
			locked = append(locked, fmt.Sprintf("%d %s.%s", m.To, c.Table, c.Column))
		}
		index = append(index, add.Indexes...)
		tables = append(tables, add.Tables...)
		for _, c := range add.Columns {
			cols = append(cols, c.Table+"."+c.Col.Name)
		}
	}
	wantIdx := []string{"event_by_project_kind", "event_human_turn_by_item", "item_by_subproject_pin", "item_by_parent", "session_launched",
		"session_by_conversation", "event_asker_handoff_by_item", "event_answer_candidate_by_item", "event_answer_reaffirm_by_item", "event_session_mark_by_session",
		"event_answer_conflict_by_item", "event_unlinked_by_project", "claim_live_by_session", "landing_queue_ok_by_project"}
	wantCols := []string{"item.subproject_pin", "project_subproject_revision.pinned_open", "project_subproject_revision.pinned_closed",
		"session.launch_rel", "session.attended", "item.parent_project", "item.parent_id",
		"session.launched_at", "session.launched_rel", "session.launched_attended",
		"item.dispatched_cc", "notification.turn", "notification_attempt.cc_session_id", "item.created_cc", "item.inherited_by", "item.inherited_cc", "item.dispatched_mark"}
	wantTables := []string{"project_subproject", "project_subproject_revision", "board_view", "board_view_pref", "notification", "notification_target",
		"device_report", "device_session", "notification_attempt", "attachment", "attachment_ref",
		"observation_repo", "observation_worktree", "observation_want", "observation_answer", "server_secret",
		"conversation_seen", "conversation_launch", "answer_delivery",
		"conversation_clock", "conversation_window", "conversation_visit", "conversation_end", "project_repo", "worker_run"}
	wantLocked := []string{"47 machine.account_id", "47 session.account_id", "47 item.created_by", "47 judgment.author", "47 judgment.via",
		"47 item_revision.author"}
	if !slices.Equal(downable, []int{19, 23, 24, 25, 26, 27, 28, 29, 30, 31, 32, 33, 34, 35, 36, 37, 38, 39, 40, 41, 42, 43, 44, 45, 46, 47, 48, 49, 50}) || !slices.Equal(index, wantIdx) ||
		!slices.Equal(tables, wantTables) || !slices.Equal(cols, wantCols) || !slices.Equal(retired, []string{"38 session_inbox"}) ||
		!slices.Equal(locked, wantLocked) || SchemaVersion != 50 {
		t.Fatalf("내릴 수 있는 증분이 %v(인덱스 %v, 새 표 %v, 칸 %v, 폐기 %v, 판 %d) 다(기대 [19 23 24 25 26 27 28 29 30 31 32 33 34 35 36 37 38 39 40 41 42 43 44 45 46 47 48 49 50] · %v · "+
			"%v · [38 session_inbox], 잠금 %v / 기대 %v) - 내림 · 이관 판 범위가 바뀐다", downable, index, tables, cols, retired, SchemaVersion, wantIdx, wantCols,
			locked, wantLocked)
	}

	for _, v := range downable {
		got, err := DownSteps(v, v-1, pgMigrations)
		if err != nil || len(got) != 1 || got[0].To != v {
			t.Fatalf("%d→%d: %v, %v", v, v-1, got, err)
		}
	}
	type refusal struct {
		from, to int
		want     string
	}
	refusals := []refusal{
		{19, 17, "기준선은 내리지 않는다"},
		{19, 19, "더 낮은 판으로만"},
		{18, 19, "더 낮은 판으로만"},
		{23, 21, "증분 22"},
		{23, 18, "증분 22"},
		{24, 21, "증분 22"},
		{24, 18, "증분 22"},
		{25, 21, "증분 22"},
		{25, 18, "증분 22"},
	}
	for v := 20; v <= pg.ImportVersion; v++ {
		refusals = append(refusals, refusal{v, v - 1, fmt.Sprintf("증분 %d", v)}, refusal{v, 18, fmt.Sprintf("증분 %d", v)})
	}
	for _, c := range refusals {
		if _, err := DownSteps(c.from, c.to, pgMigrations); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%d→%d 를 받았거나 사유가 다르다(기대 %q): %v", c.from, c.to, c.want, err)
		}
	}
	if _, err := DownSteps(19, 18, nil); err == nil || !strings.Contains(err.Error(), "증분이 아니다") {
		t.Errorf("증분 목록에 없는 판을 내렸다: %v", err)
	}
}

// downFacts 는 원장의 판 · 판 step 행 수 · 인덱스 index 의 있음 · event 행 수다.
func downFacts(t *testing.T, s *Store, step int, index string) (version int, row int, has bool, events int) {
	t.Helper()
	ctx := context.Background()
	q := `SELECT max(version), (SELECT count(*) FROM schema_version WHERE version = ?), (SELECT count(*) FROM event) FROM schema_version`
	if err := s.db.QueryRowContext(ctx, q, step).Scan(&version, &row, &events); err != nil {
		t.Fatal(err)
	}
	cat := `SELECT count(*) FROM pg_class WHERE relkind = 'i' AND relname = ?`
	var n int
	if err := s.db.QueryRowContext(ctx, cat, index).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return version, row, n == 1, events
}

// 판 19 원장을 18 로 내리면 그 인덱스와 판 19 행만 사라지고 행은 그대로다. 더 내리기(17 - 기준선 아래)는 거절하고 아무것도 안
// 바꾼다. 다시 올리면 같은 인덱스가 선다. 19 위 이관 판까지 올린 원장은 한 판도 못 내린다(증분 020 · 021 · 022 는 인덱스만 더한
// 것이 아니다). 판 23 원장은 22 로 내리면 그 인덱스와 판 23 행만 사라지고, 22 아래로는 거절한다.
func TestMigrateDownIsLossless(t *testing.T) {
	ctx := context.Background()
	path, s := ledgerAtVersion(t, 19)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO event(at, project, kind, payload) VALUES (?, 'p', 'item.finish', '{}')`,
		fmtTime(time.Now())); err != nil {
		t.Fatal(err)
	}
	facts19 := func() (int, int, bool, int) { return downFacts(t, s, 19, "event_by_project_kind") }
	if v, r, idx, n := facts19(); v != 19 || r != 1 || !idx || n != 1 {
		t.Fatalf("전제가 깨졌다: 판 %d · 판 19 행 %d · 인덱스 %v · 이벤트 %d", v, r, idx, n)
	}

	if err := MigrateTo(ctx, path, 18, quietLog()); err != nil {
		t.Fatalf("19→18 내림: %v", err)
	}
	if v, r, idx, n := facts19(); v != 18 || r != 0 || idx || n != 1 {
		t.Fatalf("내린 뒤: 판 %d · 판 19 행 %d · 인덱스 %v · 이벤트 %d(기대 18 · 0 · false · 1)", v, r, idx, n)
	}
	why := "기준선은 내리지 않는다"
	if err := MigrateTo(ctx, path, 17, quietLog()); err == nil || !strings.Contains(err.Error(), why) {
		t.Fatalf("18→17 을 받았거나 사유가 다르다(기대 %q): %v", why, err)
	}
	if v, _, _, n := facts19(); v != 18 || n != 1 {
		t.Fatalf("거절했는데 원장이 바뀌었다: 판 %d · 이벤트 %d", v, n)
	}

	// 다시 올린다.
	up := func(target int) {
		t.Helper()
		if err := raiseLedger(t, path, target, nil); err != nil {
			t.Fatalf("판 %d 로 다시 올리기: %v", target, err)
		}
	}
	up(19)
	if v, r, idx, n := facts19(); v != 19 || r != 1 || !idx || n != 1 {
		t.Fatalf("다시 올린 뒤: 판 %d · 판 19 행 %d · 인덱스 %v · 이벤트 %d", v, r, idx, n)
	}

	// 19 위 이관 판까지는 내리지 않는다 - 판마다 한 판 내리기를 거절하고 아무것도 안 바꾼다(인덱스 · 판 19 행 · 행 그대로).
	for v := 20; v <= pg.ImportVersion; v++ {
		up(v)
		if err := MigrateTo(ctx, path, v-1, quietLog()); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("증분 %d", v)) {
			t.Fatalf("%d→%d 를 받았거나 사유가 다르다: %v", v, v-1, err)
		}
		if got, r, idx, n := facts19(); got != v || r != 1 || !idx || n != 1 {
			t.Fatalf("%d→%d 를 거절했는데 원장이 바뀌었다: 판 %d · 판 19 행 %d · 인덱스 %v · 이벤트 %d", v, v-1, got, r, idx, n)
		}
	}

	// 판 23(사람 차례 기록의 항목 인덱스)은 22 로 내린다: 그 인덱스와 판 23 행만 사라지고 사람 차례 기록은 그대로다. 22 아래로는
	// 여전히 거절한다. 다시 올리면 같은 인덱스가 선다.
	up(23)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO event(at, project, kind, payload) VALUES (?, 'p', 'item.human_turn', '{"item":"x"}')`,
		fmtTime(time.Now())); err != nil {
		t.Fatal(err)
	}
	facts23 := func() (int, int, bool, int) { return downFacts(t, s, 23, "event_human_turn_by_item") }
	if v, r, idx, n := facts23(); v != 23 || r != 1 || !idx || n != 2 {
		t.Fatalf("판 23 전제가 깨졌다: 판 %d · 판 23 행 %d · 인덱스 %v · 이벤트 %d", v, r, idx, n)
	}
	if err := MigrateTo(ctx, path, 22, quietLog()); err != nil {
		t.Fatalf("23→22 내림: %v", err)
	}
	if v, r, idx, n := facts23(); v != 22 || r != 0 || idx || n != 2 {
		t.Fatalf("23→22 내린 뒤: 판 %d · 판 23 행 %d · 인덱스 %v · 이벤트 %d(기대 22 · 0 · false · 2)", v, r, idx, n)
	}
	if err := MigrateTo(ctx, path, 21, quietLog()); err == nil || !strings.Contains(err.Error(), "증분 22") {
		t.Fatalf("22→21 을 받았거나 사유가 다르다: %v", err)
	}
	up(23)
	if v, r, idx, n := facts23(); v != 23 || r != 1 || !idx || n != 2 {
		t.Fatalf("23 으로 다시 올린 뒤: 판 %d · 판 23 행 %d · 인덱스 %v · 이벤트 %d", v, r, idx, n)
	}
}
