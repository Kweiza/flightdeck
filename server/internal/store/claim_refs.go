package store

import (
	"context"
	"database/sql"
	"strings"

	"github.com/kweiza/flightdeck/internal/model"
)

// claimRefsBatch 는 LiveClaimRefs 가 한 문장에 싣는 세션 id 수다. 넘으면 잘라 여러 번 묻는다(자리표시 수를 묶는다 - 넘침을 빈 결과로
// 접지 않는다).
const claimRefsBatch = 500

// LiveClaimRefs 는 세션들이 지금 쥔(반납 안 한) 선점의 항목 좌표 · 부모 좌표다(같은 일의 갈래 표지 재료). 요청한 세션마다 키가 있다 -
// 선점이 없으면 빈 조각이다(「읽었고 없다」와 「못 읽었다」를 가른다: 못 읽으면 오류다). 정렬은 항목 프로젝트 · id 순이다.
//
// 읽기 범위는 여기서 안 건다 - 좌표를 응답에 싣기 전에 부르는 쪽(service)이 요청 세션의 열람 범위로 거른다. 표지 재료일 뿐이라 겹침의
// 발자국(ListLive)과 같은 스냅숏일 필요가 없다: 둘 사이에 선점이 바뀌어도 어긋나는 것은 표지 한 줄이지 겹침이 아니다.
func (s *Store) LiveClaimRefs(ctx context.Context, sessionIDs []string) (map[string][]model.ClaimRef, error) {
	out := make(map[string][]model.ClaimRef, len(sessionIDs))
	var ids []string
	for _, id := range sessionIDs {
		if _, dup := out[id]; dup {
			continue
		}
		out[id] = []model.ClaimRef{}
		ids = append(ids, id)
	}
	for len(ids) > 0 {
		n := min(len(ids), claimRefsBatch)
		batch := ids[:n]
		ids = ids[n:]
		args := make([]any, 0, len(batch))
		for _, id := range batch {
			args = append(args, id)
		}
		q := `SELECT c.session_id, i.project, i.id, i.parent_project, i.parent_id
			FROM claim c JOIN item i ON i.project = c.project AND i.id = c.item_id
			WHERE c.released_at IS NULL AND c.session_id IN (` + strings.TrimSuffix(strings.Repeat("?, ", len(batch)), ", ") + `)
			ORDER BY c.session_id, i.project, i.id`
		if err := eachRow(ctx, s.db, q, args, "선점 좌표", func(r *rowSet) error {
			var sid, project, id string
			var pp, pid sql.NullString
			if err := r.Scan(&sid, &project, &id, &pp, &pid); err != nil {
				return err
			}
			out[sid] = append(out[sid], model.ClaimRef{Item: model.ItemRef{Project: project, Item: id}, Parent: decodeParent(project, pp, pid)})
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return out, nil
}
