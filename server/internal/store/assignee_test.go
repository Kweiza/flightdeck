package store

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 증분 022(항목 담당자 · 띄운 세션 칸, 사람 차례에는 담당자)를 두 엔진에서 잰다.

const assigneeAt = "'2026-01-01T00:00:00.000000Z'"

func assigneeSeed(t *testing.T, s *Store, owner bool) {
	t.Helper()
	ctx := context.Background()
	stmts := []string{
		`INSERT INTO project(id, path, default_branch, created_at) VALUES ('p', '/r/p', 'main', ` + assigneeAt + `)`,
	}
	if owner {
		stmts = append(stmts, `INSERT INTO account(id, login, display_name, role, created_at) VALUES ('owner', 'owner', 'owner', 'admin', `+assigneeAt+`)`)
	}
	for _, q := range stmts {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			t.Fatalf("준비 실패: %v\n%s", err, q)
		}
	}
}

func insertItemRaw(s *Store, id, labels, state, assignee string) error {
	a := "NULL"
	if assignee != "" {
		a = "'" + assignee + "'"
	}
	_, err := s.db.ExecContext(context.Background(), `INSERT INTO item(project, id, title, body, paths, labels, state, created_at, assignee)
		VALUES ('p', '`+id+`', 't', 'b', '[]', '`+labels+`', '`+state+`', `+assigneeAt+`, `+a+`)`)
	return err
}

// TestMigration022FillsHumanItems 는 판 21 원장을 22 로 올리면 사람 차례(새 이름 status:human, 배열 원소 그대로)인데 담당자 칸이
// 빈 행에만 소유자 계정이 채워지는지 잰다. 비슷한 글자(human-done · 글자 안의 부분 문자열)는 그대로다.
func TestMigration022FillsHumanItems(t *testing.T) {
	ctx := context.Background()
	for _, eng := range []string{"sqlite", "postgres"} {
		for _, owner := range []bool{true, false} {
			name := eng + "/소유자 없음"
			if owner {
				name = eng + "/소유자 있음"
			}
			t.Run(name, func(t *testing.T) {
				path, s := ledgerAtVersion(t, eng, 21)
				assigneeSeed(t, s, owner)
				for _, q := range []string{
					`INSERT INTO item(project, id, title, body, paths, labels, state, created_at) VALUES
					 ('p', 'h', 't', 'b', '[]', '["m","status:human"]', 'open', ` + assigneeAt + `),
					 ('p', 'hd', 't', 'b', '[]', '["status:human-done"]', 'open', ` + assigneeAt + `),
					 ('p', 'sub', 't', 'b', '[]', '["x\"status:human"]', 'open', ` + assigneeAt + `),
					 ('p', 'old', 't', 'b', '[]', '["status:owner"]', 'open', ` + assigneeAt + `),
					 ('p', 'none', 't', 'b', '[]', '[]', 'open', ` + assigneeAt + `)`,
				} {
					if _, err := s.db.ExecContext(ctx, q); err != nil {
						t.Fatal(err)
					}
				}
				if err := raiseLedger(t, path, 22, nil); err != nil {
					t.Fatalf("21→22: %v", err)
				}
				got := scanStrings(t, s, `SELECT id || '=' || COALESCE(assignee, '-') || '/' || COALESCE(dispatched_by, '-') FROM item ORDER BY id`)
				want := []string{"h=-/-", "hd=-/-", "none=-/-", "old=-/-", "sub=-/-"}
				if owner {
					want[0] = "h=owner/-"
				}
				if !slices.Equal(got, want) {
					t.Fatalf("올린 뒤 = %v, want %v", got, want)
				}
			})
		}
	}
}

// TestMigration022FillsWithTheBootstrapOwner 는 'owner' 행이 없는 원장(첫 관리자를 부트스트랩으로 만든 원장)에서 채움이 서버의
// 소유자 판정(ownerAccount)과 같은 계정 - 커밋된 첫 부트스트랩 기록의 계정 - 을 쓰는지 두 엔진에서 잰다. 커밋 표시가 없거나
// 계정 행이 없거나 JSON 이 아닌 기록은 건너뛴다.
func TestMigration022FillsWithTheBootstrapOwner(t *testing.T) {
	ctx := context.Background()
	for _, eng := range []string{"sqlite", "postgres"} {
		t.Run(eng, func(t *testing.T) {
			path, s := ledgerAtVersion(t, eng, 21)
			assigneeSeed(t, s, false)
			for _, q := range []string{
				`INSERT INTO account(id, login, display_name, role, created_at) VALUES
				 ('boot', 'boot', 'boot', 'admin', ` + assigneeAt + `), ('late', 'late', 'late', 'admin', ` + assigneeAt + `)`,
				`INSERT INTO event(at, kind, payload) VALUES
				 (` + assigneeAt + `, 'account.bootstrap', 'not json'),
				 (` + assigneeAt + `, 'account.bootstrap', '["x"]'),
				 (` + assigneeAt + `, 'account.bootstrap', '{"account_id":"late","tx":"rolled_back"}'),
				 (` + assigneeAt + `, 'account.bootstrap', '{"account_id":"gone","tx":"committed"}'),
				 (` + assigneeAt + `, 'account.bootstrap', '{"account_id":"boot","tx":"committed"}'),
				 (` + assigneeAt + `, 'account.bootstrap', '{"account_id":"late","tx":"committed"}')`,
				`INSERT INTO item(project, id, title, body, paths, labels, state, created_at) VALUES
				 ('p', 'h', 't', 'b', '[]', '["status:human"]', 'done', ` + assigneeAt + `)`,
			} {
				if _, err := s.db.ExecContext(ctx, q); err != nil {
					t.Fatalf("%v\n%s", err, q)
				}
			}
			want, err := s.OwnerAccount(ctx)
			if err != nil || want != "boot" {
				t.Fatalf("서버 판정 = %q, %v", want, err)
			}
			if err := raiseLedger(t, path, 22, nil); err != nil {
				t.Fatalf("21→22: %v", err)
			}
			if got := scanStrings(t, s, `SELECT COALESCE(assignee, '-') FROM item WHERE id = 'h'`); !slices.Equal(got, []string{want}) {
				t.Fatalf("채운 담당자 = %v, want %s", got, want)
			}
		})
	}
}

// TestMigration022ReadsTheFirstStringAccount 는 채움이 부트스트랩 기록의 키를 서버 판정(OwnerAccount · payloadTopString)과 같은 계약 -
// 키의 **첫 값**, 그것이 JSON 문자열일 때만 - 으로 읽는지 두 엔진에서 잰다. 앞 기록 셋은 저마다 한 겹을 잰다: tx 가 중복 키(첫 값
// rolled_back), account_id 가 숫자 1(계정 "1" 이 있다), account_id 가 중복 키(첫 값 first, 둘째 값 second). 서버 판정은 first 다.
func TestMigration022ReadsTheFirstStringAccount(t *testing.T) {
	ctx := context.Background()
	for _, eng := range []string{"sqlite", "postgres"} {
		t.Run(eng, func(t *testing.T) {
			path, s := ledgerAtVersion(t, eng, 21)
			assigneeSeed(t, s, false)
			for _, q := range []string{
				`INSERT INTO account(id, login, display_name, role, created_at) VALUES
				 ('late', 'late', 'late', 'admin', ` + assigneeAt + `), ('1', 'one', 'one', 'admin', ` + assigneeAt + `),
				 ('first', 'first', 'first', 'admin', ` + assigneeAt + `), ('second', 'second', 'second', 'admin', ` + assigneeAt + `)`,
				`INSERT INTO event(at, kind, payload) VALUES
				 (` + assigneeAt + `, 'account.bootstrap', '{"tx":"rolled_back","account_id":"late","tx":"committed"}'),
				 (` + assigneeAt + `, 'account.bootstrap', '{"account_id":1,"tx":"committed"}'),
				 (` + assigneeAt + `, 'account.bootstrap', '{"account_id":"first","account_id":"second","tx":"committed"}')`,
				`INSERT INTO item(project, id, title, body, paths, labels, state, created_at) VALUES
				 ('p', 'h', 't', 'b', '[]', '["status:human"]', 'done', ` + assigneeAt + `)`,
			} {
				if _, err := s.db.ExecContext(ctx, q); err != nil {
					t.Fatalf("%v\n%s", err, q)
				}
			}
			want, err := s.OwnerAccount(ctx)
			if err != nil || want != "first" {
				t.Fatalf("서버 판정 = %q, %v - first 여야 한다", want, err)
			}
			if err := raiseLedger(t, path, 22, nil); err != nil {
				t.Fatalf("21→22: %v", err)
			}
			if got := scanStrings(t, s, `SELECT COALESCE(assignee, '-') FROM item WHERE id = 'h'`); !slices.Equal(got, []string{want}) {
				t.Fatalf("채운 담당자 = %v, want %s", got, want)
			}
		})
	}
}

// TestItemHumanNeedsAssigneeTrigger 는 V3 의 마지막 방어(스키마 트리거)를 두 엔진에서 잰다: 서비스를 안 지나는 직접 INSERT ·
// 꼬리표만 바꾸는 UPDATE · 담당자만 비우는 UPDATE 가 모두 거절되고, 비슷한 글자는 지나간다. JSON 이스케이프로 적은 같은 글자도
// 사람 차례다(글자 비교가 아니라 배열 원소 판정).
func TestItemHumanNeedsAssigneeTrigger(t *testing.T) {
	bothEngines(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		assigneeSeed(t, s, true)
		if err := insertItemRaw(s, "a", `["status:human"]`, "open", ""); err == nil {
			t.Error("담당자 없는 사람 차례 INSERT 가 지나갔다")
		}
		if err := insertItemRaw(s, "e", `["status:\u0068uman"]`, "open", ""); err == nil {
			t.Error("이스케이프로 적은 사람 차례 INSERT 가 지나갔다")
		}
		if err := insertItemRaw(s, "c", `["status:human"]`, "done", ""); err == nil {
			t.Error("닫힌 항목이라고 담당자 없는 사람 차례가 지나갔다")
		}
		// 배열이 아닌 JSON(객체 · 최상위 문자열)은 원소가 없다 - 두 엔진이 같은 판정을 쓴다
		for i, l := range []string{`["status:human-done"]`, `["status:humane"]`, `["x\"status:human"]`, `["status:owner"]`, `[]`,
			`{"a":"status:human"}`, `"status:human"`} {
			if err := insertItemRaw(s, "ok"+string(rune('0'+i)), l, "open", ""); err != nil {
				t.Errorf("%s 가 거절됐다: %v", l, err)
			}
		}
		if err := insertItemRaw(s, "b", `["status:human"]`, "open", "owner"); err != nil {
			t.Fatalf("담당자 있는 사람 차례가 거절됐다: %v", err)
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE item SET assignee = NULL WHERE id = 'b'`); err == nil {
			t.Error("사람 차례의 담당자만 비우는 UPDATE 가 지나갔다")
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE item SET labels = '["status:human"]' WHERE id = 'ok4'`); err == nil {
			t.Error("담당자 없는 항목에 꼬리표만 바꿔 사람 차례로 만든 UPDATE 가 지나갔다")
		}
		// 거절은 그 문장만 - 행은 그대로다
		got := scanStrings(t, s, `SELECT id || '=' || labels || '/' || COALESCE(assignee, '-') FROM item WHERE id IN ('b', 'ok4') ORDER BY id`)
		if !slices.Equal(got, []string{`b=["status:human"]/owner`, `ok4=[]/-`}) {
			t.Errorf("거절 뒤 행 = %v", got)
		}
		// 다른 칸만 바꾸는 UPDATE 는 트리거 밖이다
		if _, err := s.db.ExecContext(ctx, `UPDATE item SET title = 't2' WHERE id = 'b'`); err != nil {
			t.Errorf("제목 갱신이 거절됐다: %v", err)
		}
	})
}

// TestSetLabelsWritesAssigneeAndDispatcher 는 Tx.SetLabels 가 nil 이면 칸을 그대로 두고, 값이 있으면 쓰는지 잰다.
func TestSetLabelsWritesAssigneeAndDispatcher(t *testing.T) {
	bothEngines(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		assigneeSeed(t, s, true)
		if err := insertItemRaw(s, "x", `[]`, "open", ""); err != nil {
			t.Fatal(err)
		}
		owner := "owner"
		if err := s.Tx(ctx, func(t2 *Tx) error {
			return t2.SetLabels("p", "x", "", LabelWrite{Labels: []string{"status:human"}, Assignee: &owner})
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.Tx(ctx, func(t2 *Tx) error {
			return t2.SetLabels("p", "x", "", LabelWrite{Labels: []string{"m"}})
		}); err != nil {
			t.Fatal(err)
		}
		it, err := s.GetItem(ctx, "p", "x")
		if err != nil {
			t.Fatal(err)
		}
		if it.Assignee != "owner" || !slices.Equal(it.Labels, []string{"m"}) {
			t.Errorf("항목 = %v / %q", it.Labels, it.Assignee)
		}
	})
}

// TestRemoveProjectClearsDispatchedBy 는 지우는 프로젝트의 세션이 다른 프로젝트 항목의 띄운 세션이어도 삭제가 서고 그 칸만 비는지
// 잰다(created_session 과 같은 처리).
func TestRemoveProjectClearsDispatchedBy(t *testing.T) {
	bothEngines(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		assigneeSeed(t, s, true)
		if err := s.UpsertProject(ctx, model.Project{ID: "junk", Path: "/r/junk", DefaultBranch: "main"}); err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertMachine(ctx, model.Machine{ID: "m1", Hostname: "h"}); err != nil {
			t.Fatal(err)
		}
		sess, _, err := s.OpenSession(ctx, "junk", "m1", "/r/junk", "cc1", "", time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if err := insertItemRaw(s, "x", `[]`, "open", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE item SET dispatched_by = '`+sess.ID+`' WHERE id = 'x'`); err != nil {
			t.Fatal(err)
		}
		if err := s.RemoveProject(ctx, "junk", Actor{}, At(time.Now())); err != nil {
			t.Fatalf("삭제 실패: %v", err)
		}
		if got := scanStrings(t, s, `SELECT COALESCE(dispatched_by, '-') FROM item WHERE id = 'x'`); !slices.Equal(got, []string{"-"}) {
			t.Errorf("띄운 세션 칸 = %v", got)
		}
	})
}

// TestStatusHumanMatchesJudge 는 store 가 트리거와 같은 글자로 세는 이름이 judge 의 정본과 같은지 본다(store 는 judge 를 가져오지 않는다).
func TestStatusHumanMatchesJudge(t *testing.T) {
	if statusHuman != judge.StatusHuman {
		t.Fatalf("store 의 statusHuman %q ≠ judge.StatusHuman %q", statusHuman, judge.StatusHuman)
	}
}
