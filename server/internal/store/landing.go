package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 랜딩 레인의 순서 큐(landing_queue).
//
// ★ 배타는 이 표가 아니라 resource_hold 가 지킨다. landing_queue 에는 점유 여부도
// granted_at 도 없다 — "내가 레인을 쥐었나"는 HeldBy(project,"landing") 하나로만 파생한다.
// 사본을 두면 갈릴 자리가 생기고, 갈렸을 때 어느 쪽이 참인지 정하는 문장이 없다.
//
// ★ CloseLandingRow·CloseLandingRowBySession 은 자원을 안 건드린다. 레인 점유의
// 반납(ReleaseResource·ForceReleaseResource)과 줄 행 닫기를 같은 트랜잭션에 묶는 것은
// 상위 계층(service)의 몫이다. 여기서 함께 건드리면 "줄 행만 닫고 싶은" 대기 중 회수가
// 점유가 없다는 이유로 실패한다.
//
// ★ 만료도 자동 회수도 없다 — resource_hold·claim 과 같은 규율이다.

// ValidateLandingLeave 는 줄에서 빠지는 인자가 성립하는지 본다. 순수 함수다.
//
// 스키마의 CHECK 가 최종 방어이지 1차 방어가 아니다 — DB 제약 위반 문구는 무엇이
// 왜 빠졌는지 말하지 않는다. 여기서 먼저 거절해야 호출부가 그 자리에서 이유를 안다
// (ValidateFinish·ValidateSessionState 와 같은 규율).
func ValidateLandingLeave(kind model.LandingLeftKind, detail string) error {
	switch kind {
	case model.LandingLeftOK, model.LandingLeftFinish:
		// 정상 종료다 — "왜"가 종류 자체에 들어 있으므로 사유가 면제된다.
		return nil
	case model.LandingLeftFail, model.LandingLeftLeave, model.LandingLeftForce:
		// ★ TrimSpace 로 본다. `detail == ""` 만 보면 공백 한 칸이 이 가드와 DB CHECK
		// (`left_detail <> ''`)를 **둘 다** 통과해 사유 자리에 공백이 원장에 박힌다 —
		// 사유가 있는 회수와 없는 회수가 조회에서 구분되지 않는다.
		// 형제인 service.ReleaseLaneRow 가 이미 strings.TrimSpace 로 막는다.
		if strings.TrimSpace(detail) == "" {
			return fmt.Errorf("종류 %q 는 사유가 필수다 — 사유 없는 이탈은 나중에 되짚을 수 없다",
				kind)
		}
		return nil
	default:
		return fmt.Errorf("알 수 없는 랜딩 줄 이탈 종류 %q (ok|fail|leave|finish|force 중 하나여야 한다)",
			clip(string(kind), 32))
	}
}

// landingCols 는 세 질의(살아 있는 행 조회·맨 앞 조회·전체 나열)가 공유하는 컬럼 목록이다.
// 두 벌로 두면 컬럼을 늘린 날 한쪽만 고쳐지고, 그 비대칭은 스캔이 죽을 때까지 안 보인다.
const landingCols = `id, project, session_id, enqueued_at, left_at, left_kind, left_detail`

func scanLandingRow(sc interface{ Scan(...any) error }) (model.LandingRow, error) {
	var r model.LandingRow
	var enqueued string
	var left, kind, detail sql.NullString
	if err := sc.Scan(&r.ID, &r.Project, &r.SessionID, &enqueued, &left, &kind, &detail); err != nil {
		return r, err
	}
	var err error
	if r.EnqueuedAt, err = parseTime(enqueued); err != nil {
		return r, err
	}
	if r.LeftAt, err = parseNullTime(left); err != nil {
		return r, err
	}
	r.LeftKind = model.LandingLeftKind(str(kind))
	r.LeftDetail = str(detail)
	return r, nil
}

// attachResources 는 줄 행들에 자원 집합을 붙인다. 행 수와 무관하게 질의 하나다 —
// 줄 길이는 실무상 한 자릿수지만, N+1 을 여기 두면 ListLandingQueue 를 부르는
// 보드가 줄 길이에 비례해 느려지고 그 원인이 이 파일 밖에서는 안 보인다.
func attachResources(ctx context.Context, q dbtx, rows []model.LandingRow) error {
	if len(rows) == 0 {
		return nil
	}
	ids := make([]any, len(rows))
	marks := make([]string, len(rows))
	for i, r := range rows {
		ids[i], marks[i] = r.ID, "?"
	}
	rs, err := q.QueryContext(ctx, `
		SELECT row_id, resource FROM landing_queue_resource
		WHERE row_id IN (`+strings.Join(marks, ",")+`) ORDER BY resource`, ids...)
	if err != nil {
		return fmt.Errorf("줄 행 자원 조회 실패: %w", err)
	}
	defer rs.Close()
	byID := map[int64][]string{}
	for rs.Next() {
		var id int64
		var name string
		if err := rs.Scan(&id, &name); err != nil {
			return fmt.Errorf("줄 행 자원 해석 실패: %w", err)
		}
		byID[id] = append(byID[id], name)
	}
	if err := rs.Err(); err != nil {
		return fmt.Errorf("줄 행 자원 순회 실패: %w", err)
	}
	for i := range rows {
		rows[i].Resources = byID[rows[i].ID]
	}
	return nil
}

// laneResourceMax 는 자원 이름 길이 상한이다. 오류 문구의 clip(…, 64) 관례보다 넉넉하되
// 무한하지 않게 둔다 — path:<경로> 가 들어오는 자리라 64는 좁다.
const laneResourceMax = 200

// ValidateResourceName 은 자원 이름 하나가 성립하는지 본다. 순수 함수다.
// `:` 는 path:<경로> 규약, `/`·`.` 는 경로 자체 때문에 허용한다.
func ValidateResourceName(name string) error {
	if name == "" {
		return errors.New("자원 이름이 비었다")
	}
	if len(name) > laneResourceMax {
		return fmt.Errorf("자원 이름이 %d자다 — 상한은 %d자다: %s", len(name), laneResourceMax, clip(name, 64))
	}
	for _, c := range name {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '.', c == '_', c == '/', c == ':', c == '-':
		default:
			return fmt.Errorf("자원 이름에 허용되지 않는 문자 %q 가 있다([A-Za-z0-9._/:-] 만): %s",
				c, clip(name, 64))
		}
	}
	return nil
}

// landingOneLivePerSession 은 landing_queue 의 재진입 인덱스 landing_queue_one_live_per_session 의 정의 그대로다
// (migrations/003_landing_queue.sql · pg/001_baseline.sql). EnqueueLanding 의 ON CONFLICT 대상이다.
const landingOneLivePerSession = `(project, session_id) WHERE left_at IS NULL`

// landingEnqueue 는 줄 서기의 넣기 문장이다(insertUnlessTaken 이 landingOneLivePerSession 충돌 꼬리를 붙인다).
const landingEnqueue = `
		INSERT INTO landing_queue(project, session_id, enqueued_at, left_at, left_kind, left_detail)
		VALUES (?, ?, ?, NULL, NULL, NULL)`

// EnqueueLanding 은 랜딩 줄에 선다. **재진입 안전하다** — 이미 살아 있는 줄 행이 있으면
// 새로 넣지 않고 그것을 그대로 돌려준다.
//
// ★ 먼저 조회해 판정하지 않는다(AcquireResource 와 같은 이유). 그냥 넣고 **부분 유니크
// 인덱스에 막히면** 이미 있는 행을 조회한다. 재진입을 앱 판정으로 두면 조회와 삽입
// 사이에 같은 세션의 다른 호출이 끼어들 수 있고, 그때 한 세션이 줄을 두 자리 차지해
// 순번 자체가 거짓이 된다.
//
// ★ 막힘은 `ON CONFLICT DO NOTHING RETURNING` 으로 「행이 안 돌아왔다」로 받는다(AcquireResource 와 같은 선택과 까닭:
// 흡수할 것이 이 문장의 유니크 충돌 하나뿐이다). 앞 판은 삽입 오류를 받고 같은 트랜잭션에서 살아 있는 행을
// 읽어 **성공으로** 돌려줬다 - Postgres 에서는 그 읽기가 25P02 로 죽고, 살아남았더라도 버려진 트랜잭션이라
// 뒤의 자원 획득과 커밋이 다 실패했다. 순번(id)도 RETURNING 으로 받는다.
//
// Store 짝을 두지 않는다 — 이 호출은 항상 service 가 다른 쓰기와 묶어 부르는 것이
// 설계 의도다(레인이 비어 있으면 곧바로 AcquireResource 를 같은 트랜잭션에서 잇는다).
//
// ★ 대기 시각을 **받는다**(Beat·Touch 와 같은 문법 — 영값이면 지금이다. atStamp 참조).
// 스스로 실시계를
// 찍으면 서비스에 주입된 시계와 갈리고, 그 어긋남은 **화면의 대기 경과를 통째로 거짓으로**
// 만든다: 페이지는 주입된 시계로 now 를 잡는데 이 행만 실시계라 그 차가 경과로 찍힌다.
// 운영에서는 양쪽 다 실시계라 안 드러나고 시험에서만 갈려서, 이 축은 실제로 한 번도
// 검증된 적이 없었다(fd-lane-timestamps-ignore-injected-clock).
func (t *Tx) EnqueueLanding(project, sessionID string, resources []string, at time.Time) (model.LandingRow, error) {
	if project == "" || sessionID == "" {
		return model.LandingRow{}, fmt.Errorf("랜딩 줄 좌표가 비었다(project=%q session=%q)",
			clip(project, 64), clip(sessionID, 64))
	}
	if len(resources) == 0 {
		return model.LandingRow{}, errors.New("자원 집합이 비었다 — 무엇에 줄을 서는지 없이 줄 행을 만들 수 없다")
	}
	// 정렬해서 저장한다 — 집합 대조(service)가 순서에 흔들리면 안 되고, 재진입 때도
	// 같은 순서로 되읽혀야 대조가 안정된다.
	sorted := append([]string(nil), resources...)
	sort.Strings(sorted)
	for _, r := range sorted {
		if err := ValidateResourceName(r); err != nil {
			return model.LandingRow{}, err
		}
	}
	at = atStamp(at)
	id, inserted, err := t.insertUnlessTaken(landingEnqueue, landingOneLivePerSession,
		project, sessionID, fmtTime(at))
	if err == nil && !inserted {
		// 이미 서 있다. **자원 집합까지 채워** 그대로 낸다(liveLandingRow 가
		// attachResources 를 이미 거친다) — 요청 집합과 다른지의 판정(거절)은
		// service 몫이다. 여기서 거절하면 재진입 안전이 깨진다.
		row, qErr := liveLandingRow(t.ctx, t.tx, project, sessionID)
		if qErr != nil {
			// 같은 트랜잭션에서 막힌 것을 바로 읽으므로 살아 있는 행은 있어야 한다. 못 읽었으면 그 까닭을 그대로 올린다.
			return model.LandingRow{}, fmt.Errorf(
				"랜딩 줄 서기가 유니크 충돌로 막혔는데 살아 있는 줄 행을 못 읽었다(project=%q session=%q): %w",
				clip(project, 64), clip(sessionID, 64), qErr)
		}
		return row, nil
	}
	if err != nil {
		// 유니크 충돌이 아닌 오류(FK · CHECK 등).
		return model.LandingRow{}, writeErr(err, writeTarget{
			Target: TargetLandingQueue, Project: project, ID: sessionID,
			RefHint: fmt.Sprintf("프로젝트 %s · 세션 %s", clip(project, 64), clip(sessionID, 64)),
		}, "랜딩 줄 서기 실패(project=%q session=%q)", clip(project, 64), clip(sessionID, 64))
	}
	for _, r := range sorted {
		if _, err := t.tx.ExecContext(t.ctx,
			`INSERT INTO landing_queue_resource(row_id, resource) VALUES (?, ?)`, id, r); err != nil {
			return model.LandingRow{}, fmt.Errorf("줄 행 %d 의 자원 %s 기록 실패: %w", id, clip(r, 64), err)
		}
	}
	return model.LandingRow{ID: id, Project: project, SessionID: sessionID, EnqueuedAt: at, Resources: sorted}, nil
}

// liveLandingRow 는 세션의 살아 있는(left_at IS NULL) 줄 행을 읽는다. 없으면 ErrNotFound.
func liveLandingRow(ctx context.Context, q dbtx, project, sessionID string) (model.LandingRow, error) {
	row := q.QueryRowContext(ctx, `
		SELECT `+landingCols+` FROM landing_queue
		WHERE project = ? AND session_id = ? AND left_at IS NULL`, project, sessionID)
	r, err := scanLandingRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return r, notFound(NFLiveLandingRow, project, sessionID)
	}
	if err != nil {
		return r, fmt.Errorf("살아 있는 랜딩 줄 행 조회 실패(project=%q session=%q): %w",
			clip(project, 64), clip(sessionID, 64), err)
	}
	wrapped := []model.LandingRow{r}
	if err := attachResources(ctx, q, wrapped); err != nil {
		return model.LandingRow{}, err
	}
	return wrapped[0], nil
}

// LiveLandingRow 는 세션이 지금 줄에 서 있는지를 낸다. 없으면 ErrNotFound.
func (t *Tx) LiveLandingRow(project, sessionID string) (model.LandingRow, error) {
	return liveLandingRow(t.ctx, t.tx, project, sessionID)
}

// LiveLandingRow 는 트랜잭션 밖에서 읽는다.
func (s *Store) LiveLandingRow(ctx context.Context, project, sessionID string) (model.LandingRow, error) {
	return liveLandingRow(ctx, s.db, project, sessionID)
}

// lastLandingRow 는 세션의 **가장 최근** 줄 행을 읽는다(살아 있든 닫혔든). 없으면 ErrNotFound.
//
// 살아 있는 행은 세션당 하나뿐이고(부분 유니크 인덱스), 다시 서려면 먼저 닫혀야 하므로
// id 가 가장 큰 행은 "살아 있으면 그 행, 아니면 마지막으로 닫힌 행"이다.
//
// ★ LiveLandingRow 로 대신할 수 없는 자리가 있다: 회수된 세션에게 **왜** 레인을 잃었는지
// 답하려면 이미 닫힌 행의 left_detail 을 읽어야 한다. 그 사유는 landing_queue 에만 있다
// (resource_hold.force_reason 은 released_at 이 찍힌 행이라 heldBy 로 안 읽히고,
// 판단은 사람이 읽는 넓은 기록이지 응답이 파싱할 자리가 아니다).
func lastLandingRow(ctx context.Context, q dbtx, project, sessionID string) (model.LandingRow, error) {
	row := q.QueryRowContext(ctx, `
		SELECT `+landingCols+` FROM landing_queue
		WHERE project = ? AND session_id = ?
		ORDER BY id DESC LIMIT 1`, project, sessionID)
	r, err := scanLandingRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return r, notFoundNote(NFLiveLandingRow, fmt.Sprintf("프로젝트 %s · 세션 %s 의 줄 행(닫힌 것 포함)에 해당하는",
			clip(project, 64), clip(sessionID, 64)))
	}
	if err != nil {
		return r, fmt.Errorf("마지막 랜딩 줄 행 조회 실패(project=%q session=%q): %w",
			clip(project, 64), clip(sessionID, 64), err)
	}
	wrapped := []model.LandingRow{r}
	if err := attachResources(ctx, q, wrapped); err != nil {
		return model.LandingRow{}, err
	}
	return wrapped[0], nil
}

// LastLandingRow 는 트랜잭션 안에서 세션의 마지막 줄 행을 낸다.
//
// 트랜잭션 안에 두는 이유는 HeldBy 와 같다 — "내가 점유자인가"와 "내 행이 어떻게 닫혔나"를
// 밖에서 따로 읽으면 그 사이에 회수가 끼어들어 두 답이 서로 다른 순간을 가리킨다.
func (t *Tx) LastLandingRow(project, sessionID string) (model.LandingRow, error) {
	return lastLandingRow(t.ctx, t.tx, project, sessionID)
}

// frontLandingRowFor 는 자원 하나의 줄 맨 앞이다. 순서 집행(land 의 all-or-nothing 판정과
// 처방의 차례 판정)이 자원마다 이 함수를 본다. **Resources 를 안 채운다** — 쓰는 곳이
// ID·SessionID 비교뿐이고, 채우면 자원 수만큼 질의가 는다.
func frontLandingRowFor(ctx context.Context, q dbtx, project, resource string) (model.LandingRow, error) {
	row := q.QueryRowContext(ctx, `
		SELECT q.id, q.project, q.session_id, q.enqueued_at, q.left_at, q.left_kind, q.left_detail
		FROM landing_queue q
		JOIN landing_queue_resource r ON r.row_id = q.id
		WHERE q.project = ? AND r.resource = ? AND q.left_at IS NULL
		ORDER BY q.id LIMIT 1`, project, resource)
	r, err := scanLandingRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return r, notFoundNote(NFLiveLandingRow,
			fmt.Sprintf("프로젝트 %s · 자원 %s 줄의 맨 앞에 해당하는", clip(project, 64), clip(resource, 64)))
	}
	if err != nil {
		return r, fmt.Errorf("자원 줄 맨 앞 조회 실패(project=%q resource=%q): %w",
			clip(project, 64), clip(resource, 64), err)
	}
	return r, nil
}

// FrontLandingRowFor 는 트랜잭션 안에서 자원 하나의 줄 맨 앞을 낸다.
func (t *Tx) FrontLandingRowFor(project, resource string) (model.LandingRow, error) {
	return frontLandingRowFor(t.ctx, t.tx, project, resource)
}

// FrontLandingRowFor 는 트랜잭션 밖에서 읽는다.
func (s *Store) FrontLandingRowFor(ctx context.Context, project, resource string) (model.LandingRow, error) {
	return frontLandingRowFor(ctx, s.db, project, resource)
}

// CloseLandingRow 는 줄 행 하나를 id 로 닫는다. **자원을 안 건드린다** —
// 레인 점유의 반납은 상위 계층이 같은 트랜잭션에서 별도로 한다(파일 위쪽 주석 참조).
func (t *Tx) CloseLandingRow(project string, id int64, kind model.LandingLeftKind, detail string) error {
	if err := ValidateLandingLeave(kind, detail); err != nil {
		return err
	}
	res, err := t.tx.ExecContext(t.ctx, `
		UPDATE landing_queue SET left_at = ?, left_kind = ?, left_detail = ?
		WHERE project = ? AND id = ? AND left_at IS NULL`,
		fmtTime(time.Now()), string(kind), nullStr(detail), project, id)
	if err != nil {
		return fmt.Errorf("랜딩 줄 행 닫기 실패(project=%q id=%d kind=%q): %w",
			clip(project, 64), id, kind, err)
	}
	return affectedOne(res, NFLiveLandingRow, project, strconv.FormatInt(id, 10))
}

// CloseLandingRow 는 단발 트랜잭션으로 감싼 것이다.
func (s *Store) CloseLandingRow(ctx context.Context, project string, id int64, kind model.LandingLeftKind, detail string) error {
	return s.Tx(ctx, func(t *Tx) error { return t.CloseLandingRow(project, id, kind, detail) })
}

// CloseLandingRowBySession 은 세션의 살아 있는 줄 행을 닫는다.
//
// ★ **살아 있는 행이 없으면 무동작으로 통과한다.** affectedOne 을 안 쓰는 이유가 이것이다 —
// 줄을 한 번도 안 선 세션이 마무리(finish)하는 것은 정상이고, 여기서 ErrNotFound 를 올리면
// finish 트랜잭션이 통째로 롤백돼 핸드오프 판단(이 레포가 "원리적으로 파생 불가한 유일한
// 자산"이라 부르는 값)이 함께 사라진다. item.go 의 ReleaseClaim(이미 반납된 선점을 멱등하게
// 통과시키는 자리)이 같은 규율의 선례다.
func (t *Tx) CloseLandingRowBySession(project, sessionID string, kind model.LandingLeftKind, detail string) error {
	if err := ValidateLandingLeave(kind, detail); err != nil {
		return err
	}
	if _, err := t.tx.ExecContext(t.ctx, `
		UPDATE landing_queue SET left_at = ?, left_kind = ?, left_detail = ?
		WHERE project = ? AND session_id = ? AND left_at IS NULL`,
		fmtTime(time.Now()), string(kind), nullStr(detail), project, sessionID); err != nil {
		return fmt.Errorf("랜딩 줄 행 닫기 실패(project=%q session=%q kind=%q): %w",
			clip(project, 64), clip(sessionID, 64), kind, err)
	}
	return nil
}

// CloseLandingRowBySession 은 단발 트랜잭션으로 감싼 것이다.
func (s *Store) CloseLandingRowBySession(ctx context.Context, project, sessionID string, kind model.LandingLeftKind, detail string) error {
	return s.Tx(ctx, func(t *Tx) error { return t.CloseLandingRowBySession(project, sessionID, kind, detail) })
}

// listLandingQueue 는 지금 줄에 서 있는 행 전부를 순번(오래된 순)으로 읽는다.
//
// ★ 생존 창으로 거르지 않는다 — 맨 앞 세션이 창 밖(무갱신)일 때가 정확히 사람이 그
// 사실을 봐야 하는 순간이다. 거르면 "줄이 비었는데 아무도 못 잡는다"가 된다.
//
// Tx 안팎에서 같은 질의가 필요해서 자유 함수로 뒀다(listHeld·heldBy 와 같은 자리).
func listLandingQueue(ctx context.Context, q dbtx, project string) ([]model.LandingRow, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT `+landingCols+` FROM landing_queue
		WHERE project = ? AND left_at IS NULL
		ORDER BY id`, project)
	if err != nil {
		return nil, fmt.Errorf("랜딩 줄 조회 실패(project=%q): %w", clip(project, 64), err)
	}
	defer rows.Close()

	var out []model.LandingRow
	for rows.Next() {
		r, err := scanLandingRow(rows)
		if err != nil {
			return nil, fmt.Errorf("랜딩 줄 행 해석 실패: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("랜딩 줄 목록 순회 실패: %w", err)
	}
	if err := attachResources(ctx, q, out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListLandingQueue 는 트랜잭션 밖에서 줄을 읽는다(보드·화면).
// 순번(오래된 순)으로 낸다 — 줄에 선 차례 그대로다.
//
// ★ 여기서는 정렬이 표시 취향이 아니라 **의미다.** ListHeld 와 갈리는 점이 그것이다:
// service.LandingLane 이 이 슬라이스를 그대로 LaneView.Entries 에 담고, 화면은 담긴
// 차례를 사람이 읽는 대기 순서로 낸다. 뒤집으면 맨 앞 세션이 꼴찌로 보인다.
// (TestListLandingQueueKeepsOrderAndDoesNotFilterByWindow 가 이 짝으로 그 순서를 잠근다.)
//
// ★ 정직하게 적는다: 그 시험이 잠그는 것은 **정렬의 방향까지고, ORDER BY 의 존재는 아니다.**
// `ORDER BY id` 를 `DESC` 로 뒤집으면 그 자리에서 `순서가 순번(id)과 다르다: got=[2,1]` 으로
// 빨개진다. 그런데 **ORDER BY 를 통째로 지우면 초록이다** — 그 시험도, store·service 두
// 패키지 전건(-count=2)도 전부 초록이었다(변이 주입으로 확인). 그 시험의 단정이 바로
// "got[0]=ra · got[1]=rb" 라, 초록이라는 사실 자체가 "ORDER BY 없이도 SQLite 가 그 픽스처를
// id 순으로 내줬다"는 증거다. 즉 지우는 변경에는 빨간불이 없고, 그 순간 이 함수의 순서는
// 질의가 보장하는 것이 아니라 **SQLite 가 고른 질의 계획**이 보장하게 된다 — landing_queue 의
// 부분 인덱스는 둘이고(`landing_queue_waiting`(project,id) · `landing_queue_one_live_per_session`
// (project,session_id)) 어느 쪽을 타는지 단정하는 시험은 이 레포에 없다(EXPLAIN QUERY PLAN 은
// store_test.go 의 주석에 한 번 적혀 있을 뿐 실행되는 자리가 0건이다). 그래서 이 ORDER BY 는
// "있어도 그만"이 아니다.
func (s *Store) ListLandingQueue(ctx context.Context, project string) ([]model.LandingRow, error) {
	return listLandingQueue(ctx, s.db, project)
}

// ListLandingQueue 는 트랜잭션 안에서 줄을 읽는다.
// 정렬은 Store 짝과 같다(순번 = 오래된 순) — 질의를 자유 함수 하나로 공유한다.
//
// ★ 이 순서에 **분기하는** 호출자가 실제로 있다: service 의 resourcePosition(옛 lanePosition,
// Task 3 이 자원별 순번으로 대체했다)이 이 슬라이스를 훑으며 자원이 일치하는 행만 세는
// 러닝 카운터로 자기 자리를 센다(`pos++` 뒤 `r.ID == rowID` 면 그 값을 낸다 — 옛
// `pos = i + 1`처럼 인덱스를 그대로 쓰지 않는 이유는 같은 줄에 다른 자원의 행이 섞여
// 있어 인덱스와 "그 자원 안에서의 순번"이 갈리기 때문이다). 순서가 곧 대답이라 뒤집으면
// 순번이 거짓이 된다. 다만 **이 짝을 직접 통과하는 순서 시험은 없다**(형제
// TestTxListLandingQueueSeesTheRowInsertedInTheSameTransaction 은 가시성만 본다).
// 질의가 한 벌이라 Store 짝의 순서 시험이 같은 ORDER BY 를 덮을 뿐이다.
//
// ★ 순번을 이 트랜잭션에서 세려면 반드시 이쪽이어야 한다. 밖에서 읽으면 **방금 넣은
// 내 행이 아직 커밋 전이라 안 보이고**, 그러면 자기 자신이 빠진 줄에서 순번을 세게 된다.
func (t *Tx) ListLandingQueue(project string) ([]model.LandingRow, error) {
	return listLandingQueue(t.ctx, t.tx, project)
}

// RemoteLandingWindow 는 원격 랜딩 보고를 원격 확인 대상으로 보는 기한이다(ok 로 닫힌 때부터). 관측은 몇 분마다 오므로 하루 안에 못 보면
// 그 뒤로는 사람이 원격을 직접 본다 - 보드가 오래된 보고를 끝없이 들고 있지 않는다.
const RemoteLandingWindow = 24 * time.Hour

// RemoteLandingRows 는 한 번에 읽는 원격 랜딩 보고 행의 상한이다(늦은 것부터).
const RemoteLandingRows = 32

// RemoteLanding 은 ok 로 닫힌 원격 랜딩 줄 행 하나와 그 보고다.
type RemoteLanding struct {
	Row    model.LandingRow
	Report judge.LandPushReport
}

// remoteLandingsSQL 은 기간 안에 ok 로 닫힌 원격 랜딩 줄 행이다(늦은 것부터). 랜딩 이력의 정본(ok 로 닫힌 줄 행 - timelineLandingsSQL 과 같은
// 행)을 보고 머리(judge.LandPushDetailPrefix)로 좁힌다. 증분 050 의 부분 인덱스 landing_queue_ok_by_project 를 (project, left_at 하한)
// 범위로 탄다 - left_kind 는 그 인덱스의 술어와 같은 글자로 적는다(매개변수면 일반 계획이 부분 인덱스를 못 쓴다).
var remoteLandingsSQL = `SELECT ` + landingCols + ` FROM landing_queue
	WHERE project = ? AND left_kind = '` + string(model.LandingLeftOK) + `' AND left_at >= ? AND left_detail LIKE ?
	ORDER BY left_at DESC, id DESC LIMIT ?`

// RecentRemoteLandings 는 프로젝트 project 에서 now 앞 RemoteLandingWindow 안에 ok 로 닫힌 원격 랜딩 보고다(늦은 것부터, 많아야
// RemoteLandingRows). 머리만 맞고 꼴이 아닌 사유(손으로 친 ok 사유)는 뺀다(judge.ParseLandPushDetail).
func RecentRemoteLandings(ctx context.Context, q Reader, project string, now time.Time) ([]RemoteLanding, error) {
	var out []RemoteLanding
	args := []any{project, fmtTime(now.Add(-RemoteLandingWindow)), judge.LandPushDetailPrefix + "%", RemoteLandingRows}
	err := eachRow(ctx, q, remoteLandingsSQL, args, "원격 랜딩 보고", func(r *rowSet) error {
		row, err := scanLandingRow(r)
		if err != nil {
			return err
		}
		if rep, ok := judge.ParseLandPushDetail(row.LeftDetail); ok && row.LeftAt != nil {
			out = append(out, RemoteLanding{Row: row, Report: rep})
		}
		return nil
	})
	return out, err
}
