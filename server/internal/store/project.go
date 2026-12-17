package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// project · machine — 설정 계층.
//
// 둘 다 다른 표의 FK 대상이라 **먼저 있어야 한다**. 없으면 세션 등록이 FK 위반으로 죽고,
// 그 오류가 곧 "프로젝트를 먼저 등록하라"는 안내가 된다(앱에서 미리 조회해 판정하지 않는다).

// ─────────────────────────────────────────────────────────────────────────────
// project
// ─────────────────────────────────────────────────────────────────────────────

// projectCols 는 프로젝트 조회의 컬럼 목록이다.
// judgmentCols·sessionCols 와 같은 이유로 한 자리에 둔다 — 목록을 손으로 다시 적으면
// 순서가 어긋나는 순간 Scan 이 조용히 엉뚱한 값을 채운다(전부 문자열이라 타입 오류도 안 난다).
const projectCols = `id, path, remote_url, default_branch, config, config_from_sha, created_at, pinned_at, archived_at`

// machineCols 는 머신 조회의 컬럼 목록이다.
const machineCols = `id, hostname, first_seen, last_seen`

// UpsertProject 는 프로젝트를 등록하거나 갱신한다.
//
// created_at 은 첫 등록 시각을 보존한다 — 재등록이 나이를 0으로 되돌리면
// "언제부터 있던 프로젝트인가"가 사라진다.
//
// ★ pinned_at·archived_at 도 같은 이유로 **갱신 목록 밖**이다. 이 함수는 세션이 열릴 때마다
// 돌고(service/session.go 의 자동 등록), 목록에 넣으면 훅이 세션을 열 때마다 사람이 고른
// 표시 축이 날아간다. 그 손실은 어느 화면에도 안 뜬다 — 다음에 볼 때 그냥 안 켜져 있을 뿐이다.
// 그 축을 쓰는 문은 SetProjectView 하나뿐이다.
func (t *Tx) UpsertProject(p model.Project) error {
	if p.ID == "" {
		return errors.New("프로젝트 id 가 비었다")
	}
	// 등록한 id 가 뒤의 이벤트 project 가 된다 - 이벤트 키 상한을 넘는 id 는 들이지 않는다(eventKeyRefusal).
	if err := eventKeyRefusal(p.ID, ""); err != nil {
		return err
	}
	if p.DefaultBranch == "" {
		p.DefaultBranch = "main"
	}
	if p.CreatedAt.IsZero() {
		p.CreatedAt = nowStamp()
	}
	_, err := t.tx.ExecContext(t.ctx, `
		INSERT INTO project(id, path, remote_url, default_branch, config, config_from_sha, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
		  path            = excluded.path,
		  remote_url      = excluded.remote_url,
		  default_branch  = excluded.default_branch,
		  config          = excluded.config,
		  config_from_sha = excluded.config_from_sha`,
		p.ID, p.Path, nullStr(p.RemoteURL), p.DefaultBranch,
		nullStr(p.Config), nullStr(p.ConfigFromSHA), fmtTime(p.CreatedAt))
	if err != nil {
		return fmt.Errorf("프로젝트 upsert 실패(id=%q): %w", clip(p.ID, 64), err)
	}
	return nil
}

// UpsertProject 는 단발 트랜잭션으로 감싼 것이다.
func (s *Store) UpsertProject(ctx context.Context, p model.Project) error {
	return s.Tx(ctx, func(t *Tx) error { return t.UpsertProject(p) })
}

// scanProject 는 projectCols 순서의 한 행을 읽는다.
//
// ★ ListProjects 와 getProject 가 이것을 공유한다. Scan 목록이 두 벌이면 컬럼을 더할 때
// 한쪽만 고쳐지고, 전부 문자열이라 타입 오류도 안 난다 — projectCols 주석이 경고하는 실패다.
func scanProject(sc interface{ Scan(...any) error }) (model.Project, error) {
	var p model.Project
	var remote, config, fromSHA, pinned, archived sql.NullString
	var created string
	if err := sc.Scan(&p.ID, &p.Path, &remote, &p.DefaultBranch, &config, &fromSHA,
		&created, &pinned, &archived); err != nil {
		return model.Project{}, err
	}
	p.RemoteURL, p.Config, p.ConfigFromSHA = str(remote), str(config), str(fromSHA)
	var err error
	if p.CreatedAt, err = parseTime(created); err != nil {
		return model.Project{}, err
	}
	// ★ store.go 의 parseNullTime 은 *time.Time 을 낸다(landing.go·item.go 의 포인터
	//   필드가 그것을 그대로 받는다). PinnedAt·ArchivedAt 은 포인터가 아니라 값 필드라
	//   nil 을 제로값으로 편다 — 그 자체가 이미 "NULL == 아님"이다.
	pinnedAt, err := parseNullTime(pinned)
	if err != nil {
		return model.Project{}, err
	}
	if pinnedAt != nil {
		p.PinnedAt = *pinnedAt
	}
	archivedAt, err := parseNullTime(archived)
	if err != nil {
		return model.Project{}, err
	}
	if archivedAt != nil {
		p.ArchivedAt = *archivedAt
	}
	return p, nil
}

func getProject(ctx context.Context, q dbtx, id string) (model.Project, error) {
	row := q.QueryRowContext(ctx, `
		SELECT `+projectCols+`
		FROM project WHERE id = ?`, id)
	p, err := scanProject(row)
	if errors.Is(err, sql.ErrNoRows) {
		// ★ p 대신 model.Project{} 를 낸다 — scanProject 가 이미 그 관례다(오류면 항상
		// 제로값을 낸다). NoRows 갈래에서는 p 도 어차피 scanProject 의 제로값이라 지금은
		// 결과가 같지만, 호출자가 "오류면 p 를 안 본다"는 계약을 오류 반환값만 보고
		// 믿을 수 있어야 한다(최종 리뷰 Minor-9) — p 를 그대로 돌려주면 다음 사람이
		// "여기 오류인데 뭔가 값이 실려 있나" 하고 다시 확인해야 한다.
		return model.Project{}, notFound(NFProject, "", id)
	}
	if err != nil {
		return model.Project{}, fmt.Errorf("프로젝트 조회 실패(id=%q): %w", clip(id, 64), err)
	}
	return p, nil
}

// GetProject 는 프로젝트 하나를 읽는다. 없으면 ErrNotFound 를 감싼 오류다.
func (s *Store) GetProject(ctx context.Context, id string) (model.Project, error) {
	return getProject(ctx, s.db, id)
}

// GetProject 는 트랜잭션 안에서 읽는다.
func (t *Tx) GetProject(id string) (model.Project, error) {
	return getProject(t.ctx, t.tx, id)
}

// ListProjects 는 전부를 id 순으로 낸다. 프로젝트 수는 사람이 등록한 만큼이라 페이징이 없다.
func (s *Store) ListProjects(ctx context.Context) ([]model.Project, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+projectCols+`
		FROM project ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("프로젝트 목록 조회 실패: %w", err)
	}
	defer rows.Close()

	var out []model.Project
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, fmt.Errorf("프로젝트 행 해석 실패: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("프로젝트 목록 순회 실패: %w", err)
	}
	return out, nil
}

// ProjectViewNext 는 같은 Tx 에서 읽은 지금 행과 잠금 안의 시각으로 새 표시 축(핀 · 보관 - 제로값은 NULL)을 정한다(SetProjectView).
type ProjectViewNext func(cur model.Project, now time.Time) (pinned, archived time.Time)

// ProjectViewTo 는 지금 값과 상관없이 두 축을 그 값으로 덮는 ProjectViewNext 다(서버 안 명령 · 시험).
func ProjectViewTo(pinned, archived time.Time) ProjectViewNext {
	return func(model.Project, time.Time) (time.Time, time.Time) { return pinned, archived }
}

// SetProjectView 는 프로젝트 id 의 표시 축(핀 · 보관)을 정하고 바꾼 뒤의 행을 낸다. 그 축을 쓰는 길은 이것 하나다(setProjectView 는
// 꾸러미 밖에 안 열린다).
//
// ★ by 는 바꾸는 주체다 - Tx 의 첫 일로 그 세션 · 역할을 다시 읽어 판정한다(RequireActor, RemoveProject 와 같다). 요청을 받은 뒤
// 강등 · 로그아웃이 먼저 커밋됐으면 아무것도 안 바꾼다. 시각(clock)은 쓰기 잠금을 얻은 뒤에 읽는다 - 잠금을 기다리는 사이 끝난 화면
// 세션이 잠금 전 시각으로 판정을 지나면 안 된다(핀 · 보관 시각도 같은 값이다).
//
// ★ 지금 행을 같은 Tx 안에서 읽어 next 에 넘긴다 - 이 UPDATE 는 두 축을 함께 덮으므로, 따로 읽으면 그 사이 다른 클릭이 정한 축이
// 이 쓰기에 덮여 사라진다.
//
// ★ 이 축은 표시 계층이라 사유를 안 받는다. 이 화면에서 사유가 필수인 셋(선점 회수 · 항목 폐기 · 줄 회수)은 전부 남의 일을 뺏거나
// 되돌릴 수 없는 것인데, 핀과 보관은 둘 다 아니다 — 클릭 하나로 돌아온다. 되짚을 거리는 시각과 event 가 남긴다.
func (s *Store) SetProjectView(ctx context.Context, id string, by Actor, clock Clock, next ProjectViewNext) (model.Project, error) {
	var out model.Project
	err := s.Tx(ctx, func(t *Tx) error {
		at := atStamp(clock())
		if _, err := t.RequireActor(by, at); err != nil {
			return err
		}
		cur, err := t.GetProject(id)
		if err != nil {
			return err
		}
		pinned, archived := next(cur, at)
		if err := t.setProjectView(cur.ID, pinned, archived); err != nil {
			return err
		}
		cur.PinnedAt, cur.ArchivedAt = pinned, archived
		out = cur
		return nil
	})
	return out, err
}

// setProjectView 는 두 축을 쓴다. 제로값은 NULL 이다. 판정 · 지금 행 읽기는 부르는 쪽(SetProjectView)의 같은 Tx 다.
//
// ★ 이 UPDATE 는 두 축을 **통째로** 덮어쓴다 — "핀만 바꾼다"는 계약이 아니다. archived 자리에 제로값을 넘기면 기존 보관이 있어도
// 조용히 풀린다(TestSetProjectViewOverwritesBothAxesTogether 가 그 동작을 의도로 못박아 둔다). 한 축만 바꾸려면 next 가 지금 행의 다른
// 축을 그대로 싣는다 — 그러지 않으면 UpsertProject 에 대해 이미 막은 것과 같은 모양의 손실이 난다.
func (t *Tx) setProjectView(id string, pinned, archived time.Time) error {
	res, err := t.tx.ExecContext(t.ctx, `
		UPDATE project SET pinned_at = ?, archived_at = ? WHERE id = ?`,
		nullTime(pinned), nullTime(archived), id)
	if err != nil {
		return fmt.Errorf("프로젝트 표시 축 갱신 실패(id=%q): %w", clip(id, 64), err)
	}
	// ★ UPDATE 는 0행이어도 성공한다. 확인하지 않으면 프로젝트 id 오타가 조용히 성공하고,
	//   화면은 "눌렀는데 아무 일도 안 일어난다"가 된다 — 그 증상에서 원인이 안 보인다.
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("프로젝트 표시 축 갱신 결과 확인 실패(id=%q): %w", clip(id, 64), err)
	}
	// ★ ErrNotFound 를 fmt.Errorf 로 직접 감싸지 않는다. getProject(project.go 위쪽)가
	//   쓰는 notFound(NFProject, ...) 와 같은 길로 보내야 internal/api 의 errors.As(*NotFoundError)
	//   가 좌표·처방을 붙일 수 있다 — sentinel 로 새면 일반 404 문구로 접혀 "무엇이
	//   없었는지"가 응답에서 사라진다(notfound.go 의 그 타입 주석이 이 실패를 이미 적어 뒀다).
	if n == 0 {
		return notFound(NFProject, "", id)
	}
	return nil
}

// projectRefTables 는 project(id) 를 참조하거나 project 컬럼으로 프로젝트에 묶이는 표 중
// **삭제할 때 사람이 직접 다뤄야 하는 것**이다. **삭제 순서이기도 하다 — 자식부터 부모
// 순이다**, 그리고 이 말은 문자 그대로다: 목록의 i 번째 표를 지우는 시점에 그 뒤(i+1 이후)
// 어느 표에도 아직 이 프로젝트의 session 을 가리키는 행이 남아 있으면 안 된다 — session
// 삭제(6번째)가 그 행 때문에 FK 위반으로 막힌다.
//
// ★ landing_queue · claim · resource_hold · job 넷은 그래서 **session 보다 앞**에 있다.
// 넷 다 session_id 로 session(id) 를 CASCADE 없이 참조한다(schema.sql: landing_queue —
// 증분 003, claim·resource_hold·job — 기본 스키마). 처음엔 landing_queue 만 옮기고 나머지
// 셋은 session 뒤에 그대로 뒀었다 — 이 파일이 스스로 못박은 "자식부터 부모 순"을 스스로
// 어긴 상태였다. claim 이 특히 잘 걸린다: 항목을 한 번이라도 선점한 프로젝트면 claim 행이
// 항상 있어서 landing_queue 보다 훨씬 흔한 경로다.
//
// ★ claim 은 예전엔 이 목록에 아예 없었다("item CASCADE 로 함께 사라지니 뺐다"는 근거였다).
// **그 근거는 절반만 참이었다.** claim 의 (project, item_id) → item(project, id) FK 는
// 정말 ON DELETE CASCADE 라 item 을 지우면(9번째) 자동으로 함께 사라지지만, claim 이
// 따로 갖는 session_id → session(id) FK 는 별개이고 CASCADE 가 아니다. item 삭제보다
// session 삭제가 이 목록에서 훨씬 앞이므로, 그 시점엔 item 도 claim 도 아직 그대로다 —
// item CASCADE 하나로는 session 삭제를 못 지킨다. 그래서 claim 을 목록에 새로 넣었다
// (부수 효과: ProjectRefCounts 가 이제 선점 이력 행 수도 사람에게 보여준다 — 전에는
// 그 축이 안 보였다).
//
// item_after 는 여전히 이 목록에 없다. (project, item_id) 로 item(project, id) 만 보고
// session 을 안 본다 — item 삭제 CASCADE 하나로 충분하고, claim 과 달리 session 삭제
// 순서에 안 걸린다.
//
// ★ 뒤의 것(pick_eval)은 FK 가 아니라 컬럼으로만 묶인다. FK 가 안 우니
// 안 지워도 삭제는 성공하고, 그래서 더 위험하다 — 조용히 고아 행이 남는다.
//
// ★ project_subproject_revision(증분 024)은 셈에만 든다 - 추가 전용이라 지울 수 없어 막는 셈(removalBlockers)이고, 삭제 루프는
// 막는 셈의 표를 건너뛴다. 정의 표(project_subproject)는 개정 없이 생기지 않으므로 이 목록 밖이다(knownProjectRefTables 의 사유).
// ★ board_view(증분 028 - 서버 보드의 저장된 보기)는 설정이라 지우는 행이다. 그 보기의 사람마다 탭 순서(board_view_pref)는 project 칸이
// 없고 보기 FK 의 ON DELETE CASCADE 로 함께 지워진다.
// ★ notification · notification_target(증분 029 - 알림 원장)은 항목 FK 의 ON DELETE CASCADE 로도 지워지지만 목록에 둔다 - 지우기 전
// 셈(ProjectRefCounts)이 사람에게 함께 갈 알림 수를 보여 준다. 대상이 알림을 가리키므로 대상이 먼저다(자식부터 부모 순).
// ★ answer_delivery(증분 043 - 보드 답의 전달 상태)도 항목 FK 의 ON DELETE CASCADE 로 지워지지만 알림과 같은 까닭으로 셈에 보이게 둔다.
// ★ 기기 관측 네 표(증분 033)도 프로젝트 FK 의 ON DELETE CASCADE 로 지워지지만 셈에 보이게 둔다 - 막지는 않는다(기기마다의 그림자라 다음
// 관측이 다시 채운다). 답 · 물음 · 워크트리가 관측 행을 가리키므로 그 셋이 먼저다.
var projectRefTables = []string{
	"session_workspace",
	"landing_queue",
	"claim",
	"resource_hold",
	"job",
	"session",
	"ref_state",
	"change_set",
	"notification_target",
	"notification",
	"answer_delivery",
	"attachment_ref",
	"observation_answer",
	"observation_want",
	"observation_worktree",
	"observation_repo",
	"item",
	"judgment",
	"project_subproject_revision",
	"board_view",
	"snapshot",
	"counter",
	"pick_eval",
}

// projectRefListSkip 은 전 프로젝트 셈(ProjectRefCountsAll - 목록)이 안 세는 표다. 기기 관측의 자식 표(워크트리 · 물음 · 답)는 기기 ·
// 워크트리 · 물음 수에 비례해 크고 목록은 그 수를 쓰지 않는다 - 관측이 있는지는 관측 행(observation_repo) 수로 보인다. 한 프로젝트 셈(지우기
// 전 셈 · 지우기의 재-셈)은 다 센다. 그래서 RefCountsOf 의 결과에는 이 열쇠가 없다(0 과 「안 셌다」를 섞지 않는다).
var projectRefListSkip = map[string]bool{"observation_answer": true, "observation_want": true, "observation_worktree": true}

// ProjectRefCounts 는 이 프로젝트에 묶인 행 수를 표별로 센다.
// 지우기 전에 무엇이 함께 갈지 보여주는 자리다.
//
// ★ "event" 와 "judgment_foreign" 은 projectRefTables 에 없는 **합성 키**다 — 표 이름이
// 아니라서 RemoveProject 의 삭제 루프(projectRefTables 를 그대로 도는)는 이 둘을 안 본다.
// event 는 지우지 않아서(위 주석), judgment_foreign 은 아예 이 프로젝트가 소유하지 않는
// 남의 판단이라 지울 권한이 없어서(아래 주석) 그렇다.
//
// ★ **두 판(Store·Tx)이 같은 질의를 공유한다**(getProject·UpsertProject 가 쓰는 dbtx
// 패턴). Tx 판이 필요한 이유는 RemoveProject 가 자기 트랜잭션 **안에서** 다시 세기
// 때문이다(그 함수의 주석 참고 — 리뷰 #1). 질의를 두 벌로 베끼면 한쪽만 고쳐지는 날
// Store 판과 Tx 판이 다른 것을 세게 된다.
func (s *Store) ProjectRefCounts(ctx context.Context, id string) (map[string]int, error) {
	return projectRefCounts(ctx, s.db, id)
}

// ProjectRefCounts 는 진행 중인 트랜잭션 안에서 센다. RemoveProject 의 재-판정이 쓴다.
func (t *Tx) ProjectRefCounts(id string) (map[string]int, error) {
	return projectRefCounts(t.ctx, t.tx, id)
}

func projectRefCounts(ctx context.Context, q dbtx, id string) (map[string]int, error) {
	all, err := projectRefCountsBy(ctx, q, id)
	if err != nil {
		return nil, err
	}
	return refCountsOf(all, id), nil
}

// ProjectRefCountsAll 은 **모든 프로젝트**의 행 수를 표별로 한 번에 센다(프로젝트 → 표 → 수).
// 등록된 프로젝트인데 행이 하나도 없으면 맵에 없다, RefCountsOf 로 꺼내면 0 으로 채워진다.
//
// ★ 프로젝트마다 ProjectRefCounts 를 부르면 표마다 프로젝트 수만큼 훑는다. event 는
// project 색인이 없어서(46만 행, 2026-11-23) 그 곱이 GET /api/v1/projects 를 5초로 만들었다.
// 여기서는 표마다 한 번 GROUP BY 로 센다, 프로젝트 수와 무관하다.
func (s *Store) ProjectRefCountsAll(ctx context.Context) (map[string]map[string]int, error) {
	return projectRefCountsBy(ctx, s.db, "")
}

// RefCountsOf 는 ProjectRefCountsAll 의 결과에서 프로젝트 하나의 수를 꺼낸다. 없는 표는 0 이고, 목록이 안 세는 표(projectRefListSkip)는
// 열쇠가 없다.
func RefCountsOf(all map[string]map[string]int, id string) map[string]int {
	out := refCountsOf(all, id)
	for tbl := range projectRefListSkip {
		delete(out, tbl)
	}
	return out
}

func refCountsOf(all map[string]map[string]int, id string) map[string]int {
	out := make(map[string]int, len(projectRefTables)+3)
	for _, tbl := range projectRefTables {
		out[tbl] = 0
	}
	out["event"], out["judgment_foreign"], out["subproject_revision_foreign"] = 0, 0, 0
	out[parentForeignKey] = 0
	for k, n := range all[id] {
		out[k] = n
	}
	return out
}

// projectRefCountsBy 는 표마다 프로젝트별 행 수를 센다. only 가 비면 모든 프로젝트, 아니면 그 하나다.
// ProjectRefCounts(한 프로젝트) 와 ProjectRefCountsAll(전부) 이 **같은 질의**를 쓴다, 두 벌이면
// 한쪽만 고친 날 목록의 수와 삭제 판정의 수가 갈린다.
//
// "event" 는 지우지 않으므로 세기만 한다(projectRefTables 에 없다).
//
// ★ judgment.session_id 는 session(id) 를 CASCADE 없이 참조하고 judgment.project 와는
// **독립 컬럼**이다(schema.sql:230-231), 그래서 다른 프로젝트의 판단이 이 프로젝트의
// 세션을 가리킬 수 있다. 실물 경로: service.NoteInput 은 Project 와 SessionID 를 각자
// 받고(finish.go) 서로 같은 프로젝트인지 검증하지 않는다, 세션은 맞게 골랐는데
// --project 를 오타 내거나 다른 값으로 주면 이 모양의 행이 생긴다.
//
// 위 루프의 "judgment" 카운트(project = id)는 이 판단들을 못 잡는다, project 컬럼이
// 다르기 때문이다. 그런데 이 판단은 삭제 금지 트리거(judgment_no_delete)가 걸려 있어
// RemoveProject 도 못 지운다, 그 판단이 하나라도 남아 있으면 session 삭제(여섯 번째
// 단계)가 FK 위반으로 죽는다. 그래서 별도 질의로 센다: 이 축을 안 세면
// JudgeProjectRemoval 이 이 경로를 못 보고 통과시키고, 사람은 드라이버 원문 그대로의
// FK 오류("FOREIGN KEY constraint failed")만 받는다, 무엇이 막았는지 아무도 모른다.
//
// ★ session(id) 를 CASCADE 없이 참조하는 표는 judgment 말고 **넷 더** 있다 -
// claim(schema.sql:196) · resource_hold(:318) · job(:337) · landing_queue
// (migrations/003:18). 넷 다 구조적으로 judgment 와 같은 취약점이 있다: ClaimItem·
// EnqueueLanding 등은 session_id 가 넘겨준 project 소속인지 검증하지 않는다(예:
// EnqueueLanding(project, sessionID, at) 은 project 와 sessionID 를 각자 받는다) -
// TestRemoveProjectTranslatesForeignLandingQueueFKViolation 이 그 경로로 실제 FK
// 위반을 재현한다. 그런데도 이 넷은 **미리 세지 않는다**. 이유가 judgment 와 다르다:
//  1. judgment 는 judgment_no_delete 트리거 때문에 **영원히** 못 지운다, 세지 않으면
//     이 프로젝트는 그 판단이 남는 한 영구히 못 지워지는데, 그 사실 자체를 아무도
//     모른 채 "확인 없음" 문구만 반복해서 본다. claim·resource_hold·job·landing_queue
//     는 DELETE 대상이다(judgment_no_delete 같은 트리거가 없다), 걸리면 RemoveProject
//     의 트랜잭션이 롤백될 뿐이고(아래 2차 방어가 사유를 낸다), 데이터 손실이 아니라
//     **삭제 실패**로 끝난다. 사람은 사유를 읽고 다시 시도하면 된다.
//  2. 넷의 project 값은 대개 **서비스 내부 로직**이 채운다(랜딩 큐 진입·선점·자원
//     점유는 세션이 이미 열려 있는 프로젝트 컨텍스트에서 서버가 조립한다), judgment
//     처럼 사람이 명령줄마다 `--project` 를 손으로 치는 경로가 아니다. 실물로
//     어긋나려면 그 내부 로직 자체가 버그를 내야 하므로 발생 확률이 judgment(사람의
//     오타 하나) 보다 훨씬 낮다고 판단했다.
//
// 넷 다 셀 수도 있었지만(질의를 넷 더 늘리면 된다), 위 이유로 지금은 안 세는 쪽을
// 골랐다, 세는 축을 늘릴수록 JudgeProjectRemoval 의 판정문이 늘어 사람이 읽는 표가
// 커지는데, 그 대가에 걸맞은 것은 "영원히 못 지운다"는 judgment 하나뿐이라고 봤다.
func projectRefCountsBy(ctx context.Context, q dbtx, only string) (map[string]map[string]int, error) {
	out := map[string]map[string]int{}
	where, args := "", []any(nil)
	if only != "" {
		where, args = " WHERE project = ?", []any{only}
	}
	add := func(key, query string, args []any) error {
		rows, err := q.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p sql.NullString
			var n int
			if err := rows.Scan(&p, &n); err != nil {
				return err
			}
			if !p.Valid {
				continue // project 가 빈 행은 어느 프로젝트에도 안 묶인다
			}
			if out[p.String] == nil {
				out[p.String] = map[string]int{}
			}
			out[p.String][key] = n
		}
		return rows.Err()
	}
	// ★ 표 이름은 projectRefTables 상수와 "event" 에서만 온다(외부 입력이 아니다), 그래서
	// 문자열 결합으로 SQL 을 짓는 것이 안전하다.
	for _, tbl := range append(append([]string{}, projectRefTables...), "event") {
		if only == "" && projectRefListSkip[tbl] {
			continue
		}
		if err := add(tbl, `SELECT project, count(*) FROM `+tbl+where+` GROUP BY project`, args); err != nil {
			return nil, fmt.Errorf("행 수 조회 실패(table=%s, project=%q): %w", tbl, clip(only, 64), err)
		}
	}
	foreign := `
		SELECT s.project, count(*) FROM judgment j JOIN session s ON s.id = j.session_id
		WHERE (j.project IS NULL OR j.project <> s.project)`
	if only != "" {
		foreign += ` AND s.project = ?`
	}
	if err := add("judgment_foreign", foreign+` GROUP BY s.project`, args); err != nil {
		return nil, fmt.Errorf("교차 프로젝트 판단 수 조회 실패(project=%q): %w", clip(only, 64), err)
	}
	// 서브 프로젝트 개정도 같은 모양이다(증분 024): session_id 는 session(id) 를 참조하고 project 와 독립이며 - 세션은 자기
	// 워크스페이스 명부의 다른 프로젝트 정의를 고친다 - 추가 전용 트리거가 있어 이쪽에서 못 지운다. session_id 색인
	// (project_subproject_revision_by_session)을 탄다.
	subForeign := `
		SELECT s.project, count(*) FROM project_subproject_revision r JOIN session s ON s.id = r.session_id
		WHERE r.project <> s.project`
	if only != "" {
		subForeign += ` AND s.project = ?`
	}
	if err := add("subproject_revision_foreign", subForeign+` GROUP BY s.project`, args); err != nil {
		return nil, fmt.Errorf("교차 프로젝트 서브 프로젝트 개정 수 조회 실패(project=%q): %w", clip(only, 64), err)
	}
	// 이 프로젝트를 부모 프로젝트로 명시한 다른 프로젝트의 자식 행이다(증분 027 - 부모 id 가 NULL 인 반쪽 행 포함). 지우기를 막지
	// 않는다 - 이 프로젝트에 항목이 없을 때만 지우므로 그 행들은 이미 고아이고, 지우기가 같은 Tx 에서 그 두 칸을 뗀다
	// (clearOrphanParents - 같은 거름 orphanParentWhere).
	parentWhere, parentArgs := ` WHERE parent_project IS NOT NULL`, []any(nil)
	if only != "" {
		parentWhere, parentArgs = ` WHERE `+orphanParentWhere, args
	}
	if err := add(parentForeignKey, `SELECT parent_project, count(*) FROM item`+parentWhere+` GROUP BY parent_project`, parentArgs); err != nil {
		return nil, fmt.Errorf("지울 프로젝트를 가리키는 부모 칸 수 조회 실패(project=%q): %w", clip(only, 64), err)
	}
	return out, nil
}

// parentForeignKey 는 다른 프로젝트의 항목이 이 프로젝트를 부모 프로젝트로 명시한 행 수의 셈 키다(지우기가 비운다 - removalClears).
const parentForeignKey = "item_parent_foreign"

// JudgeProjectRemoval 은 프로젝트를 지워도 되는지 판정한다. 순수 함수다.
//
// ★ 막는 축이 셋이고 성격이 둘로 갈린다.
//
//	⒜ 항목 — **정책**이다. 639항목짜리 프로젝트를 한 명령으로 날리는 길을 안 만든다.
//	   강제 플래그도 안 만든다: 한 번 만들면 다음 사람이 그것을 쓴다.
//	⒝ 이 프로젝트 자신의 판단 · ⒞ 다른 프로젝트가 이 프로젝트의 세션을 가리키는 판단 —
//	   **둘 다 원장이 정한 제약**이다. judgment_no_delete 트리거가 판단 삭제를 원리적으로
//	   막고, ⒝ 는 judgment.project 가, ⒞ 는 judgment.session_id → session(id) 가 각각
//	   FK 로 행을 붙잡는다(ProjectRefCounts 의 그 주석). 우회는 기각이다 —
//	   PRAGMA foreign_keys=OFF 도 트리거 드롭도 잔해 몇 건과 바꿀 값이 아니다.
//	   줄에서만 빼면 되는 경우라 화면의 보관이 그 자리를 받는다.
//
// ★ ⒞ 를 왜 FK 검사 미루기(move.go 의 선례)로 안 미루는가: defer 는 **트랜잭션
// 끝까지 미룬 뒤에도 그 사이 부모·자식이 결국 같은 그림으로 맞춰지는** 경우에만 의미가
// 있다(move.go 는 item 을 옮기는 동안 FK 검사를 커밋 시점으로 미뤄서 "부모 먼저" 대
// "자식 먼저" 문제를 해소한다 — 끝나면 둘 다 새 프로젝트를 가리켜 앞뒤 상관없이 맞는다).
// 여기는 다르다: 남의 판단은 트리거 때문에 이 함수가 절대 못 건드리므로, 미뤄 봤자
// 커밋 시점에도 여전히 죽은 세션을 가리키는 채로 남는다 — 미루는 것은 실패를 뒤로
// 늦출 뿐 없애지 못한다. 그래서 여기서는 **미리 세어 거절**한다(RemoveProject 를 아예
// 안 부른다). 왜 "시도하고 잡아서 번역"(옵션 B) 을 1차 방어로 안 쓰는가: 그러면 매번
// DELETE 를 실제로 던져 봐야 알 수 있고, 사람은 --yes 를 준 뒤에야 거절을 본다 —
// 이 명령의 절반("무엇이 함께 지워질지 먼저 보여준다")이 --yes 없이도 성립해야 하는데
// 시도-후-번역은 그 절반을 지키지 못한다.
//
// ★ 이 함수는 **두 자리**에서 불린다 — service.RemoveProject(호출 밖, ProjectRefCounts 로
// 세고 confirm 여부를 가른다) 와 RemoveProject(호출 안, 실제 삭제 직전에 다시 센다).
// 그 둘은 판정 로직이 두 벌이 되는 것이 아니다. **같은 순수 함수를 두 번 평가**하는
// 것뿐이다 — 표류하는 것은 로직 자체가 갈릴 때이지, 같은 함수를 두 자리에서 부르는
// 것으로는 안 생긴다(리뷰 #1이 이 함수의 옛 주석 — "여기서 다시 세면 판정이 두 벌이
// 된다" — 이 그 근거를 착각했다고 짚었다: 호출 밖의 판정과 실제 삭제 사이에는 물리적
// 시간 간격이 있고, 그 사이 다른 세션이 fd add 로 항목을 넣으면 호출 밖 판정은 그것을
// 못 본 채 지나간 뒤다. 판단이 새로 생기는 방향은 FK 가 막지만 — 삭제 루프가 judgment
// 를 건너뛰므로 0건일 때만 무해하고, 그렇지 않으면 트리거가 죽는다 — **항목이 새로
// 생기는 방향은 아무것도 안 막는다**. 그래서 RemoveProject 안에서 다시 세는 것이
// 필요하다).
func JudgeProjectRemoval(counts map[string]int) (bool, string) {
	if n := counts["item"]; n > 0 {
		// ★ "큐 항목"이 아니라 "항목"이고 **종료된 것을 포함한다**. 이 셈은
		//   `SELECT count(*) FROM item WHERE project = ?` 이라 done·dropped 도 들어온다
		//   (항목은 종료돼도 행이 남는다). 정책으로는 그것이 옳다 — 닫힌 항목도 원장의
		//   사실이고 지우면 이력이 사라진다. 틀린 것은 문구였다: 닫힌 항목 20건짜리
		//   죽은 프로젝트에서 "큐 항목이 20건 있다"는 **살아 있는 큐를 시사한다.**
		return false, fmt.Sprintf("항목이 %d건 있다(종료된 것 포함) — 항목이 있는 프로젝트는 지우지 않는다. "+
			"줄에서만 빼려면 서버 보드 머리의 「보관」(관리자)으로 보관하라", n)
	}
	if n := counts["judgment"]; n > 0 {
		return false, fmt.Sprintf("판단이 %d건 있다 — 판단은 원장이라 삭제 금지 트리거가 있고, "+
			"그것이 이 프로젝트 행을 붙잡는다(FK). 줄에서만 빼려면 서버 보드 머리의 「보관」(관리자)으로 보관하라", n)
	}
	if n := counts["judgment_foreign"]; n > 0 {
		return false, fmt.Sprintf("다른 프로젝트의 판단이 %d건, 이 프로젝트의 세션을 가리키고 "+
			"있다 — judgment.session_id 는 session(id) 를 FK 로 참조하고 judgment.project 와는 "+
			"독립이라 이 프로젝트의 판단 수만으로는 안 잡힌다. 그 판단도 삭제 금지 트리거가 "+
			"걸려 있어 이쪽에서 지울 수 없고, 그대로 두면 이 프로젝트의 세션을 못 지운다(FK). "+
			"줄에서만 빼려면 서버 보드 머리의 「보관」(관리자)으로 보관하라", n)
	}
	if n := counts["project_subproject_revision"]; n > 0 {
		return false, fmt.Sprintf("서브 프로젝트 개정이 %d건 있다 - 추가 전용 기록이라 지우지 않는다. "+
			"줄에서만 빼려면 서버 보드 머리의 「보관」(관리자)으로 보관하라", n)
	}
	if n := counts["subproject_revision_foreign"]; n > 0 {
		return false, fmt.Sprintf("다른 프로젝트의 서브 프로젝트 개정이 %d건, 이 프로젝트의 세션을 가리키고 있다 - "+
			"추가 전용이라 이쪽에서 지울 수 없고, 그대로 두면 이 프로젝트의 세션을 못 지운다(FK). "+
			"줄에서만 빼려면 서버 보드 머리의 「보관」(관리자)으로 보관하라", n)
	}
	return true, "지울 수 있다 — 항목도 판단도 서브 프로젝트 개정도 없다"
}

// RemovalPlan 은 ProjectRefCounts 의 셈을 지우기가 그 행에 하는 일로 나눈 것이다(0 인 셈은 안 싣는다). 셈 전체를 「함께 지워질
// 행」이라고 보이면 남기는 event 와 남의 판단(judgment_foreign)까지 지워진다고 읽힌다.
type RemovalPlan struct {
	// Deleted 는 지우기가 지우는 행이다(삭제 루프가 도는 projectRefTables).
	Deleted map[string]int
	// Kept 는 지우지 않고 남기는 기록이다(event - 지웠다는 사실 자체가 거기 남는다).
	Kept map[string]int
	// Blocking 은 하나라도 있으면 지우기를 막는 셈이다(JudgeProjectRemoval 이 거절한다).
	Blocking map[string]int
	// Cleared 는 지우지 않고 칸만 비우는 남의 행이다(item_parent_foreign - 다른 프로젝트 자식의 낡은 부모 칸).
	Cleared map[string]int
}

// removalClears 는 지우기가 남의 행에서 칸만 비우는 셈이다(RemoveProject 가 같은 Tx 에서 비우고, 비운 수가 그 Tx 의 재셈과 같아야 한다).
var removalClears = map[string]bool{parentForeignKey: true}

// removalBlockers 는 JudgeProjectRemoval 이 거절하는 셈이다. 둘이 어긋나지 않는지는 시험이 잰다
// (TestRemovalPlanAgreesWithTheJudgeAndTheDeleteLoop).
var removalBlockers = map[string]bool{
	"item": true, "judgment": true, "judgment_foreign": true,
	"project_subproject_revision": true, "subproject_revision_foreign": true,
}

// PlanProjectRemoval 은 셈을 RemovalPlan 으로 나눈다. 순수 함수다. 막는 셈이 먼저고, 그다음 삭제 루프의 표(projectRefTables)면
// 지우는 행, 그 밖(합성 키 event 등 루프가 안 보는 셈)은 남기는 기록이다 - 「지운다」는 루프의 목록에서만 나온다.
func PlanProjectRemoval(counts map[string]int) RemovalPlan {
	p := RemovalPlan{Deleted: map[string]int{}, Kept: map[string]int{}, Blocking: map[string]int{}, Cleared: map[string]int{}}
	for k, n := range counts {
		switch {
		case n <= 0:
		case removalBlockers[k]:
			p.Blocking[k] = n
		case removalClears[k]:
			p.Cleared[k] = n
		case slices.Contains(projectRefTables, k):
			p.Deleted[k] = n
		default:
			p.Kept[k] = n
		}
	}
	return p
}

// RemovalRefusedError 는 RemoveProject 트랜잭션 **안에서** 다시 평가한 JudgeProjectRemoval
// 이 거절했다는 뜻이다 — 호출 밖(service.RemoveProject)의 첫 판정과 이 트랜잭션 사이에
// 원장이 바뀌었다(리뷰 #1: 대개 다른 세션이 fd add 로 항목을 새로 넣었다). 트랜잭션은
// 롤백되어 **아무것도 안 지워졌다**. Counts 는 재-판정 시점의 새 값이다 — 호출 밖의 낡은
// Counts 를 그대로 사람에게 보여주면 "0건이라며 왜 거절이냐"는 모순이 생긴다.
type RemovalRefusedError struct {
	Project string
	Counts  map[string]int
	Reason  string
}

func (e *RemovalRefusedError) Error() string {
	return fmt.Sprintf("프로젝트 %q 삭제: 판정 이후 원장이 바뀌어 다시 거절됐다 — %s",
		clip(e.Project, 64), e.Reason)
}

// RemovalBlockedError 는 RemoveProject 의 DELETE 하나가 참조 무결성 위반으로 막혔다는
// 뜻이다 — **2차 방어**다(아래 RemoveProject 주석 참고). Reason 은 이미 사람이 읽을
// 한국어 문장이고, Err 는 드라이버 원문을 로그용으로만 물고 있다(ConflictError 의 규율과
// 같다 — constraint.go:90-93 "원인 전문은 Err 에 그대로 물려 둔다").
//
// ★ store.ConflictError(conflictOf/writeErr 의 정본 경로)를 그대로 안 썼다. 그 기구는
// **INSERT 방향**("쓰려는 것이 가리키는 좌표가 없다")만을 위해 지어졌다 — 이 파일 밖
// writeErr 호출부 전부(idempotency.go·judgment.go·session.go·item.go·resource.go·
// landing.go — writeErr 자신의 정의(constraint.go)는 호출부가 아니라 뺀다)가 INSERT
// 와 UPDATE 뿐이고(예: session.go 의 Rekey 는 UPDATE session SET cc_session_id = ...)
// DELETE 호출부는 하나도 없다. ConflictAdvice 의 ConflictMissingRef 분기는 고정 문구
// "%s 등록 실패 — 가리키는 좌표(%s) 중 등록되지 않은 것이 있다"(internal/api/errors.go)를
// 낸다 — DELETE 가 막힌 이 경우에 그대로 쓰면 "세션 등록 실패"처럼 **실제로 한 일(삭제)과
// 반대로 말하는 문장**이 나간다. 그래서 별도 타입을 두고 ClassifyError 에 전용 분기를
// 달았다 — ClaimHeldError·ResourceHeldError·ItemClosedError 가 이미 같은 이유로
// conflictWordTable 밖에서 자기 문구를 쓰는 것과 같은 자리다.
type RemovalBlockedError struct {
	Project string
	Table   string
	Reason  string
	Err     error
}

func (e *RemovalBlockedError) Error() string {
	return fmt.Sprintf("프로젝트 %q 삭제가 표 %s 에서 막혔다: %s", clip(e.Project, 64), e.Table, e.Reason)
}

func (e *RemovalBlockedError) Unwrap() error { return e.Err }

// RemoveProject 는 프로젝트와 거기 묶인 행 전부를 지운다.
//
// ★ 판정은 부르는 쪽이 한다(JudgeProjectRemoval) — 여기서 **다시** 판정하는 것은 판정
// 로직을 두 벌로 만드는 것이 아니라 같은 순수 함수를 트랜잭션 경계 안에서 한 번 더
// 평가하는 것이다(위 JudgeProjectRemoval 주석, 리뷰 #1). 왜 필요한가: 이 함수는
// service.RemoveProject 가 이미 한 번 세고 판정한 **뒤에** 별도 호출로 불린다 — 그
// 사이엔 물리적 시간 간격이 있고, 그 사이 다른 세션이 fd add 로 항목을 넣으면 그 항목은
// 세어지지도 거절되지도 않은 채 DELETE FROM item WHERE project = ? 로 조용히 사라진다.
//
// ★ 이 재-셈이 실제로 경합을 닫는 이유: s.Tx 는 **첫 문장 전에 전역 쓰기 잠금을 쥔다**(Tx 타입 주석 ·
// engine.go 의 begin). SQLite 는 BEGIN IMMEDIATE 이고, Postgres 는 READ COMMITTED 로 열어 첫 문장으로 전역 advisory
// 잠금을 잡는다 - 잠금 뒤의 문장마다 새 스냅숏이라 앞 쓰기의 커밋이 보인다. 그래서 이 함수가 시작된 순간부터
// 커밋·롤백까지 다른 모든 쓰기 트랜잭션(다른 세션의 fd add 포함)은 그 잠금 뒤에 줄을 선다 - 이 안의
// 재-셈(SELECT)과 아래 DELETE 사이에 새 행이 끼어드는 것이 두 엔진 모두에서 원리적으로 불가능하다.
// 재-셈을 트랜잭션 **밖**(예: service 층)에서 한 번 더 해도 같은 시간 간격 문제가
// 그대로 남는다 — 반드시 이 트랜잭션 **안**이어야 한다.
//
// ★ event 는 안 지운다 — projectRefTables 의 그 주석대로다.
//
// by 는 지우는 주체다 - 쓰기 Tx 안에서 그 세션 · 역할을 다시 읽어 판정한다(RequireActor). 요청을 받은 뒤 강등 · 로그아웃이 먼저
// 커밋됐으면 아무것도 안 지운다.
//
// ★ 지운 셈을 낸다: 이 Tx 안에서 다시 센 수이고 item_parent_foreign 은 실제로 뗀 수다. 성공 응답 · project.removed 기록은 이 값을
// 쓴다 - 부르는 쪽이 Tx 앞에서 센 수는 그 사이 다른 쓰기(부모 떼기 등)가 끼면 이번 지우기가 한 일과 다르다.
//
// ★ 지울 프로젝트가 워크스페이스 루트(명부를 준다)면, 지운 뒤 같은 Tx 에서 그 멤버들의 살아 있는 프로젝트 간 부모 관계를 지운 뒤의
// 명부로 다시 재고 지우기 전에는 범위 안이던 관계가 하나라도 밖이 되면 *judge.ParentRefusal(project_remove_parent_scope 409)로 아무것도
// 안 지운다(removalParentScope). 지우기 전부터 밖이던 관계는 막지 않는다(그대로 남는다).
func (s *Store) RemoveProject(ctx context.Context, id string, by Actor, clock Clock) (map[string]int, error) {
	var removed map[string]int
	err := s.Tx(ctx, func(t *Tx) error {
		now, err := t.RequireActor(by, atStamp(clock()))
		if err != nil {
			return err
		}
		// ★ 프로젝트 행을 셈보다 먼저 배타로 잡는다. 관측 적재(Store.ObsTx)는 전역 키를 안 잡고 이 행을 FOR KEY SHARE 로 잡은 뒤 그
		//   자식을 쓴다 - 그 행을 쥔 관측 적재가 커밋하기를 여기서 기다려야 아래 셈 · 지우기가 그 자식을 본다(READ COMMITTED 라 다음
		//   문장부터 새 스냅숏). 이 FOR UPDATE 를 **받은 뒤에** 온 관측 적재는 이 행에서 기다렸다가 행이 없어 쓰기 0 으로 끝난다. 받기
		//   전(앞선 관측의 FOR KEY SHARE 를 기다리는 동안)에 온 관측 적재는 그 공유 잠금과 어울려 줄을 건너뛰고 먼저 쓴다 - 그 커밋도
		//   여기서 기다리므로 셈이 본다. 행이 없으면 아래 DELETE 가 없음을 낸다(지우려 한 사실은 예약 이벤트로 남는다).
		if _, err := s.lockProjectRow(t.ctx, t.tx, id, projectRowRemove); err != nil {
			return err
		}
		// 지운다는 사실을 **먼저** 예약한다. 예약 이벤트는 롤백 뒤에도 흘러서
		// 아래가 통째로 죽어도(재-판정 거절 포함) "무엇을 지우려 했나"가 원장에 남는다.
		t.LogEvent("project.remove", id, "", map[string]any{"project": clip(id, 64)})

		counts, err := t.ProjectRefCounts(id)
		if err != nil {
			return err
		}
		if ok, why := JudgeProjectRemoval(counts); !ok {
			return &RemovalRefusedError{Project: id, Counts: counts, Reason: why}
		}

		// ★ 지울 세션을 가리키는 item.created_session 을 먼저 비운다(ON DELETE SET NULL 과 같은 뜻). 그 칸은 「어느 세션이 만들었나」의
		//   출처일 뿐이고(같은 사실이 event 의 item.add · item.followup_created 에 남는다), 이 프로젝트에 항목이 없어도(판정이 0건을
		//   봤다) 그 세션이 만든 항목이 다른 프로젝트로 옮겨 가 있으면 그 칸이 session 삭제를 외래 키로 막는다 - 미리 세어 거절하면
		//   옮겨 간 항목 하나가 빈 프로젝트를 영구히 못 지우게 하는데, 판단(judgment_foreign)과 달리 그것은 원장이 정한 제약이 아니다.
		//   스키마의 ON DELETE SET NULL 로 안 하는 까닭: 증분 020 은 이미 나간 판이고, SQLite 는 외래 키의 동작을 바꾸려면 item 표를
		//   통째로 다시 지어야 한다(그 표에 매달린 외래 키 · 트리거까지) - 세션을 지우는 자리는 이 함수 하나라 여기서 한다.
		if _, err := t.tx.ExecContext(t.ctx, `
			UPDATE item SET created_session = NULL
			WHERE created_session IN (SELECT id FROM session WHERE project = ?)`, id); err != nil {
			return fmt.Errorf("지울 세션을 가리키는 항목 출처 비우기 실패(project=%q): %w", clip(id, 64), err)
		}
		// ★ 이 프로젝트를 부모로 명시한 다른 프로젝트 자식의 부모 칸을 뗀다(이미 고아다 - 이 프로젝트에 항목이 0건). 행마다 item.parent
		//   하나, 뗀 수는 이 Tx 의 재셈과 같아야 한다 - 다르면 셈과 비우기의 거름이 갈린 것이라 아무것도 안 지운다.
		cleared, err := t.clearOrphanParents(id, now)
		if err != nil {
			return err
		}
		if cleared != counts[parentForeignKey] {
			return fmt.Errorf("부모 칸 비우기 수 %d 가 셈 %d 와 다르다(project=%q)", cleared, counts[parentForeignKey], clip(id, 64))
		}
		// 명부 · 관계 · 멤버마다의 명부는 지우기 전에 읽는다 - project 행을 지우면 FK CASCADE 로 그 명부 행이 사라진다(removalParentScope
		// 가 지운 뒤 명부로 다시 재고, 지우기 전에 범위 안이던 관계만 잃었는지 본다).
		members, err := workspaceMembers(t.ctx, t.tx, id)
		if err != nil {
			return err
		}
		links, rostersBefore, err := t.removalParentFacts(members)
		if err != nil {
			return err
		}
		// item.dispatched_by(증분 022)도 같은 까닭 · 같은 뜻이다 - 띄운 세션이 다른 프로젝트로 옮겨 간 항목을 가리켜도 세션 삭제를 막지 않게.
		if _, err := t.tx.ExecContext(t.ctx, `
			UPDATE item SET dispatched_by = NULL, dispatched_cc = NULL
			WHERE dispatched_by IN (SELECT id FROM session WHERE project = ?)`, id); err != nil {
			return fmt.Errorf("지울 세션을 가리키는 항목의 띄운 세션 비우기 실패(project=%q): %w", clip(id, 64), err)
		}

		for _, tbl := range projectRefTables {
			if removalBlockers[tbl] {
				// 막는 셈의 표(항목 · 판단 · 서브 프로젝트 개정)다. 여기 오면 위 재-판정이 그 셈을 0건으로 봤다 - 지울 행이 없다.
				// 판단 · 개정은 추가 전용 트리거가 있어 DELETE 를 던지지 않는다(0건이어도 문장 하나가 헛돈다).
				continue
			}
			if tbl == "landing_queue" {
				// landing_queue_resource(row_id → landing_queue(id), 증분 008)는
				// project 컬럼이 없다. projectRefTables 의 project 컬럼 전제 밖이라
				// 이 목록에 못 넣는다(TestProjectRefTablesCoverEveryProjectColumn 도
				// project 컬럼만 훑으므로 이 표를 안 잡는다). EnqueueLanding 이 이제
				// 실제로 그 표에 자원 행을 쓰므로(자원 축 이전에는 이 표가 늘 비어
				// 있어 안 걸렸다), landing_queue 를 지우기 직전에 먼저 지워야 한다.
				// 안 그러면 FK 가 아래 DELETE 를 막는다
				// (TestRemoveProjectDeletesChildrenAndKeepsEvents 가 실측했다).
				if _, err := t.tx.ExecContext(t.ctx, `
					DELETE FROM landing_queue_resource
					WHERE row_id IN (SELECT id FROM landing_queue WHERE project = ?)`, id); err != nil {
					return fmt.Errorf("줄 행 자원 삭제 실패(project=%q): %w", clip(id, 64), err)
				}
			}
			if _, err := t.tx.ExecContext(t.ctx,
				`DELETE FROM `+tbl+` WHERE project = ?`, id); err != nil {
				if ferr := removalFKMessage(id, tbl, err); ferr != nil {
					return ferr
				}
				return fmt.Errorf("행 삭제 실패(table=%s, project=%q): %w", tbl, clip(id, 64), err)
			}
		}
		res, err := t.tx.ExecContext(t.ctx, `DELETE FROM project WHERE id = ?`, id)
		if err != nil {
			if ferr := removalFKMessage(id, "project", err); ferr != nil {
				return ferr
			}
			return fmt.Errorf("프로젝트 삭제 실패(id=%q): %w", clip(id, 64), err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("프로젝트 삭제 결과 확인 실패(id=%q): %w", clip(id, 64), err)
		}
		if n == 0 {
			// ★ fmt.Errorf(...ErrNotFound...) 로 직접 감싸지 않는다 — setProjectView 의 그
			// 주석과 같은 이유다. notFound 로 보내야 internal/api 의 errors.As(*NotFoundError)
			// 가 좌표·처방을 붙일 수 있다.
			return notFound(NFProject, "", id)
		}
		if err := t.removalParentScope(id, links, rostersBefore); err != nil {
			return err
		}
		removed = counts
		if cleared > 0 {
			removed[parentForeignKey] = cleared
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return removed, nil
}

// removalFKMessage 는 RemoveProject 의 **2차 방어**다. 삭제 도중 FK 위반이 나면 드라이버
// 원문 대신 사람이 읽을 사유를 담은 *RemovalBlockedError 를 낸다. FK 위반이 아니면 nil
// 이다(호출부가 원래 오류를 그대로 fmt.Errorf 로 감싼다).
//
// ★ 1차 방어는 JudgeProjectRemoval 의 재-판정이다(바로 위 RemoveProject 주석) — item·
// judgment·judgment_foreign 세 축이 걸리는 레이스는 이제 여기 절대 안 온다(전역 쓰기 잠금이
// 재-셈과 DELETE 사이의 끼어듦 자체를 막는다). 이 함수가 실제로 잡는 것은 **그 세
// 축이 안 보는 나머지 넷**이다 — claim·resource_hold·job·landing_queue 도 session(id)
// 를 CASCADE 없이 참조하는데(ProjectRefCounts 의 그 주석) 미리 세지 않기로 했으므로,
// 다른 프로젝트의 그 표 행이 이 프로젝트의 세션을 가리키면 session 삭제 시점에 여기로
// 온다(TestRemoveProjectTranslatesForeignLandingQueueFKViolation 이 landing_queue 로
// 그 경로를 실제로 재현한다). 그때도 "FOREIGN KEY constraint failed" 원문만 올리면
// 무엇이 막았는지 아무도 모른다 — 그래서 번역한다.
func removalFKMessage(project, tbl string, err error) *RemovalBlockedError {
	if JudgeError(err).Kind != ConflictMissingRef {
		return nil
	}
	return &RemovalBlockedError{
		Project: project,
		Table:   tbl,
		Reason: fmt.Sprintf(
			"표 %s 를 지우는 중 참조 무결성 위반이 났다 — 아마 다른 프로젝트의 claim·"+
				"resource_hold·job·landing_queue 중 하나가 이 프로젝트의 세션을 아직 "+
				"가리키고 있다(미리 세지 않는 축이다 — ProjectRefCounts 의 그 주석). "+
				"관리 화면(/admin)의 「프로젝트 지우기」로 다시 세어 확인하라", tbl),
		Err: err,
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// project_repo - 저장소 지문(증분 048)
// ─────────────────────────────────────────────────────────────────────────────

// 지문 갈래(project_repo.kind)다.
const (
	RepoKindRoot   = "root"
	RepoKindRemote = "remote"
)

// projectFingerprintSQL 은 프로젝트 하나의 지문 전부다(갈래 · 값 순 - 정렬된 집합으로 읽는다).
const projectFingerprintSQL = `SELECT kind, value FROM project_repo WHERE project = ? ORDER BY kind, value`

// ProjectFingerprint 는 프로젝트 id 의 지문이다. 행이 없으면 빈 지문이다(프로젝트가 있는지는 재지 않는다 - GetProject 가 잰다).
func (s *Store) ProjectFingerprint(ctx context.Context, id string) (model.RepoFingerprint, error) {
	return projectFingerprint(ctx, s.db, id)
}

// ProjectFingerprint 는 트랜잭션 안에서 읽는다 - 등록의 대조가 쓰기와 같은 잠금 아래에서 다시 읽는다(RegisterProject).
func (t *Tx) ProjectFingerprint(id string) (model.RepoFingerprint, error) {
	return projectFingerprint(t.ctx, t.tx, id)
}

func projectFingerprint(ctx context.Context, q Reader, id string) (model.RepoFingerprint, error) {
	var f model.RepoFingerprint
	err := eachRow(ctx, q, projectFingerprintSQL, []any{id}, "프로젝트 지문", func(r *rowSet) error {
		var kind, value string
		if err := r.Scan(&kind, &value); err != nil {
			return err
		}
		switch kind {
		case RepoKindRoot:
			f.Roots = append(f.Roots, value)
		case RepoKindRemote:
			f.Remotes = append(f.Remotes, value)
		default:
			return fmt.Errorf("모르는 지문 갈래 %q", clip(kind, 16))
		}
		return nil
	})
	return f, err
}

// AddProjectFingerprint 는 지문 f 의 값을 프로젝트 id 에 더한다(이미 있는 값은 그대로 둔다 - 집합이다). 값의 꼴은 부르는 쪽이
// judge.CanonicalFingerprint 로 이미 잰 것이다(표의 CHECK 가 마지막 방벽이다).
func (t *Tx) AddProjectFingerprint(id string, f model.RepoFingerprint, at time.Time) error {
	add := func(kind string, values []string) error {
		for _, v := range values {
			if _, err := t.tx.ExecContext(t.ctx,
				`INSERT INTO project_repo(project, kind, value, created_at) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`,
				id, kind, v, fmtTime(at)); err != nil {
				return fmt.Errorf("프로젝트 지문 쓰기 실패(id=%q): %w", clip(id, 64), err)
			}
		}
		return nil
	}
	if err := add(RepoKindRoot, f.Roots); err != nil {
		return err
	}
	return add(RepoKindRemote, f.Remotes)
}

// AdoptProjectPath 는 경로가 빈 프로젝트(등록으로 만든 것 - 서버 마운트 경로가 없다)에 마운트 경로를 단다. 경로가 이미 있으면 안
// 바꾼다(거짓). 전환 기간의 세션 열기만 부른다 - 소유자 길의 열기가 실어 온 경로로 마운트 리더가 그 프로젝트를 읽게(OpenSession).
func (t *Tx) AdoptProjectPath(id, path string) (bool, error) {
	res, err := t.tx.ExecContext(t.ctx, `UPDATE project SET path = ? WHERE id = ? AND path = ''`, path, id)
	if err != nil {
		return false, fmt.Errorf("프로젝트 경로 달기 실패(id=%q): %w", clip(id, 64), err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("프로젝트 경로 달기 결과 읽기 실패(id=%q): %w", clip(id, 64), err)
	}
	return n > 0, nil
}

// nullTime 은 제로값을 NULL 로 낸다.
func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return fmtTime(t)
}

// ─────────────────────────────────────────────────────────────────────────────
// machine
// ─────────────────────────────────────────────────────────────────────────────

// UpsertMachine 은 머신을 등록하고 last_seen 을 갱신한다.
//
// first_seen 은 보존한다 — 그 값이 "이 머신을 언제부터 봤나"이고,
// 갱신해 버리면 last_seen 과 같은 값이 되어 컬럼 하나가 통째로 의미를 잃는다.
func (t *Tx) UpsertMachine(m model.Machine) error {
	if m.ID == "" {
		return errors.New("머신 id 가 비었다")
	}
	now := m.LastSeen
	if now.IsZero() {
		now = nowStamp()
	}
	first := m.FirstSeen
	if first.IsZero() {
		first = now
	}
	// 새 행의 계정은 다른 행위자 칸처럼 이 Tx 의 주체에서 읽는다(Tx.author 와 같은 출처 - 계정이 없는 주체면 NULL, 지금까지와 같다). 계정이 있으면
	// 이름은 hostname 이다(증분 020 · 047 이 귀속한 기기와 같은 규칙). 이미 있는 행의 계정 · 이름은 안 건드린다 - 남의 기기를 이 쓰기가
	// 가져가지 않는다.
	var acc, name any
	if id := t.principal().AccountID; id != "" {
		acc, name = id, m.Hostname
	}
	_, err := t.tx.ExecContext(t.ctx, `
		INSERT INTO machine(id, hostname, first_seen, last_seen, account_id, name)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
		  hostname  = excluded.hostname,
		  last_seen = excluded.last_seen`,
		m.ID, m.Hostname, fmtTime(first), fmtTime(now), acc, name)
	if err != nil {
		return fmt.Errorf("머신 upsert 실패(id=%q): %w", clip(m.ID, 64), err)
	}
	return nil
}

// TouchMachine 은 있는 기기 행의 마지막 본 시각만 고친다. 이름(hostname)은 안 건드린다 - 기기 토큰으로 온 요청의 기기는
// 행이 이미 있고, 그 이름은 요청이 아니라 기기 행이 정본이다. 행이 없으면 거절한다(토큰이 풀린 기기가 그새 사라진 것이다).
func (t *Tx) TouchMachine(id string, at time.Time) error {
	if at.IsZero() {
		at = nowStamp()
	}
	res, err := t.tx.ExecContext(t.ctx, `UPDATE machine SET last_seen = ? WHERE id = ?`, fmtTime(at), id)
	if err != nil {
		return fmt.Errorf("머신 last_seen 갱신 실패(id=%q): %w", clip(id, 64), err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("머신 last_seen 갱신 행 수 못 읽음(id=%q): %w", clip(id, 64), err)
	} else if n != 1 {
		return fmt.Errorf("머신 %q 행이 없다 - 토큰이 가리키던 기기가 원장에서 사라졌다", clip(id, 64))
	}
	return nil
}

// UpsertMachine 은 단발 트랜잭션으로 감싼 것이다.
func (s *Store) UpsertMachine(ctx context.Context, m model.Machine) error {
	return s.Tx(ctx, func(t *Tx) error { return t.UpsertMachine(m) })
}

// GetMachine 은 머신 하나를 읽는다.
func (s *Store) GetMachine(ctx context.Context, id string) (model.Machine, error) {
	var m model.Machine
	var first, last string
	err := s.db.QueryRowContext(ctx,
		`SELECT `+machineCols+` FROM machine WHERE id = ?`, id).
		Scan(&m.ID, &m.Hostname, &first, &last)
	if errors.Is(err, sql.ErrNoRows) {
		return m, notFound(NFMachine, "", id)
	}
	if err != nil {
		return m, fmt.Errorf("머신 조회 실패(id=%q): %w", clip(id, 64), err)
	}
	if m.FirstSeen, err = parseTime(first); err != nil {
		return m, err
	}
	if m.LastSeen, err = parseTime(last); err != nil {
		return m, err
	}
	return m, nil
}

// projectRowLock 은 프로젝트 행 잠금의 세기다. 지우기와 관측 적재가 그 행 하나에서 한 줄로 선다 - 두 쪽은 잡는 advisory 키가 다르다
// (전역 키 · 스키마 공유 키).
type projectRowLock string

const (
	// projectRowRemove 는 지우기가 잡는다. FOR KEY SHARE 와 부딪힌다.
	projectRowRemove projectRowLock = "FOR UPDATE"
	// projectRowRefer 는 그 프로젝트를 참조하는 행을 쓰는 관측 적재가 잡는다. 서로는 안 막고(FOR KEY SHARE 끼리), 이름 바꾸기 같은
	// 키 아닌 칸 갱신(FOR NO KEY UPDATE)도 안 막는다.
	projectRowRefer projectRowLock = "FOR KEY SHARE"
)

// lockProjectRow 는 프로젝트 행 id 를 mode 로 잠그고 그 행이 있었는가를 낸다. 잠금을 기다린 뒤 행이 지워졌으면 없음이다. 기다린 시간은
// 잠금 대기 계측(LockProjectRow)에 든다.
func (s *Store) lockProjectRow(ctx context.Context, tx *txConn, id string, mode projectRowLock) (bool, error) {
	var got string
	start := time.Now()
	err := tx.QueryRowContext(ctx, `SELECT id FROM project WHERE id = ? `+string(mode), id).Scan(&got)
	waited := err
	if errors.Is(err, sql.ErrNoRows) {
		waited = nil // 잠금을 받은 뒤 행이 없었다 - 대기는 끝났다
	}
	s.locks.observe(LockProjectRow, time.Since(start), waited)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("프로젝트 행 잠금(%s) 실패(project=%q): %w", mode, clip(id, 64), err)
	}
	return true, nil
}
