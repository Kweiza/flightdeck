package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/kweiza/flightdeck/internal/attachname"
	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 첨부 원장(증분 032 - attachment · attachment_ref). 바이트는 디스크(internal/blob)에 있고, 이 파일은 「누가 올렸나」 · 「어느 카드 · 판단이
// 참조하나」 · 지우기 표시를 다룬다.
//
// ★ 참조 행을 만드는 자리는 Tx.fillAttachmentRefs 하나이고, 본문을 쓰는 세 작성자(AddItem · AmendItem · AddJudgment)가 끝에서 부른다 -
// MCP · REST · CLI · 훅 · 화면이 따로 할 일이 없다(파라미터가 아니다). attachment_source_audit_test.go 가 소스로 잠근다.
// ★ 「참조가 있으면 첨부 행이 있다」는 FK 가 아니라 잠금 규율이다: 참조 INSERT(fillAttachmentRefs)와 첨부 DELETE(DeleteUnreferenced)가 둘 다
// 전역 쓰기 잠금 안에서 서로를 다시 읽는다.

// 참조 거절 코드(쓰기 응답 머리 Fd-Attachment-Refs · 복구 길 응답의 code).
const (
	// RefUnavailable 은 그 sha 의 첨부가 없거나 이 주체가 올리지도 볼 수도 없다 - 둘을 한 답으로 낸다(남의 미참조 바이트 존재를 안 알린다).
	RefUnavailable = "unavailable"
	// RefAccountRequired 는 계정 없는 주체(공용 토큰 · 무인증)의 쓰기다 - 본문은 그대로 가고 참조는 안 만든다.
	RefAccountRequired = "account_required"
	// RefOverLimit 은 본문 하나의 참조 상한(board.AttachmentRefsMax)을 넘은 sha 다.
	RefOverLimit = "over_limit"
	// RefDeniedName 은 이름 칸이 숨김 · 비밀 꼴(attachname.DeniedName)인 줄이다 - 올리기는 이름을 안 받으므로 그 판정을 거치지 않은 옛 기기의
	// 줄을 여기서 막는다. 본문은 그대로 가고 그 줄만 참조가 안 된다(참조 없는 바이트는 지우기 대상이 된다).
	RefDeniedName = "denied_name"
	// RefStoreUnavailable 은 첨부 자리가 멈춘 서버의 쓰기다(Store.SetAttachmentGate) - 본문은 그대로 가고 참조는 안 만든다. 자리가 돌아온
	// 뒤 POST /api/v1/attachments/refs 로 다시 채운다.
	RefStoreUnavailable = "store_unavailable"
)

// AttachmentRefusal 은 참조가 안 된 첨부 줄 하나다.
type AttachmentRefusal struct {
	SHA  string `json:"sha256"`
	Code string `json:"code"`
}

// AttachmentRefReport 는 커밋된 쓰기들이 본문의 att: 줄을 처리한 결과다. Seen 은 att: 줄을 처리한 쓰기가 있었는가다(없으면 알릴 것이 없다).
type AttachmentRefReport struct {
	mu      sync.Mutex
	Seen    bool
	Added   int
	Refused []AttachmentRefusal
}

func (r *AttachmentRefReport) merge(o *AttachmentRefReport) {
	if r == nil || o == nil || !o.Seen {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Seen = true
	r.Added += o.Added
	r.Refused = append(r.Refused, o.Refused...)
}

// Snapshot 은 지금까지 모은 결과의 사본이다.
func (r *AttachmentRefReport) Snapshot() (seen bool, added int, refused []AttachmentRefusal) {
	if r == nil {
		return false, 0, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Seen, r.Added, append([]AttachmentRefusal(nil), r.Refused...)
}

type attachReportKey struct{}

// WithAttachmentReport 는 이 요청의 쓰기들이 커밋한 참조 결과를 모을 자리를 ctx 에 싣는다(api 가 응답 머리로 옮긴다). 롤백된 쓰기의 결과는
// 안 모인다 - Tx 가 커밋된 뒤에만 옮긴다(Tx.finish).
func WithAttachmentReport(ctx context.Context) (context.Context, *AttachmentRefReport) {
	r := &AttachmentRefReport{}
	return context.WithValue(ctx, attachReportKey{}, r), r
}

func attachReportOf(ctx context.Context) *AttachmentRefReport {
	r, _ := ctx.Value(attachReportKey{}).(*AttachmentRefReport)
	return r
}

// attachTarget 은 참조의 대상이다: 항목(Project · ItemID) 또는 판단(JudgmentID · 판단 행의 Project 사본).
type attachTarget struct {
	Project, ItemID, JudgmentID string
}

// fillAttachmentRefs 는 본문의 첨부 줄을 참조 행으로 만든다. 본문을 쓴 그 Tx(전역 쓰기 잠금) 안에서 부른다.
//
//   - 본문에 att: 줄이 없으면 질의 0 이다.
//   - 계정 주체면 **지금** 자격을 다시 읽는다(ActorNow) - 요청을 받은 뒤 기기 철회 · 계정 끄기 · 로그아웃이 먼저 커밋됐으면 그 쓰기 전체를
//     거절한다(auth.ErrActorGone → 401, 롤백). 살아 있는 주체의 sha 별 부족은 본문을 지키고 그 줄만 참조가 안 된다(결과로 알린다).
//   - 이름 칸 원문의 밑이름이 숨김 · 비밀 꼴(attachname.DeniedName)이면 그 줄만 참조가 안 된다(RefDeniedName, sha 마다 한 번 알린다).
//     줄마다 재고 통과한 줄만 sha 로 합친다 - 같은 sha 를 거절명 · 정상명 두 줄이 적으면 정상 줄이 참조가 되고 거절도 알린다.
//   - 판정은 judge.AttachmentAccess(UseRef) 하나다. 참조를 만들면 그 sha 의 지우기 표시를 같은 잠금 아래 지운다(되살아남).
//   - 고친 본문에서 줄이 빠져도 옛 참조는 남긴다 - 개정 이력이 옛 본문을 보이므로 그 첨부도 보여야 한다.
func (t *Tx) fillAttachmentRefs(tg attachTarget, body string) error {
	refs, over := board.AttachmentRefsOf(body)
	if len(refs) == 0 && len(over) == 0 {
		return nil
	}
	rep := t.attachReport()
	rep.Seen = true
	p, err := t.attachActor()
	if err != nil {
		return err
	}
	for _, sha := range over {
		rep.Refused = append(rep.Refused, AttachmentRefusal{SHA: sha, Code: RefOverLimit})
	}
	stop := t.s.attachmentStop()
	denied, done := map[string]bool{}, map[string]bool{}
	for _, r := range refs {
		// 이름은 줄의 성질이다 - 줄마다, 자리 · 계정 종류 · 첨부 조회보다 먼저 원문 이름을 잰다(다시 채우기로 풀리지 않고, 걸린 줄의 답이
		// 첨부 존재 · 소유를 안 알린다). sha 로 합치기는 통과한 줄만 한다 - 같은 sha 의 다른 줄은 제 이름으로 따로 판정된다.
		if attachname.DeniedName(r.Raw) != "" {
			if !denied[r.SHA] {
				denied[r.SHA] = true
				rep.Refused = append(rep.Refused, AttachmentRefusal{SHA: r.SHA, Code: RefDeniedName})
			}
			continue
		}
		if done[r.SHA] {
			continue
		}
		done[r.SHA] = true
		if stop != "" {
			rep.Refused = append(rep.Refused, AttachmentRefusal{SHA: r.SHA, Code: RefStoreUnavailable})
			continue
		}
		if !auth.AccountPrincipal(p) {
			rep.Refused = append(rep.Refused, AttachmentRefusal{SHA: r.SHA, Code: RefAccountRequired})
			continue
		}
		f, err := attachmentFacts(t.ctx, t.tx, r.SHA, p.AccountID)
		if err != nil {
			return err
		}
		if !judge.AttachmentAccess(judge.UseRef, p, f) {
			rep.Refused = append(rep.Refused, AttachmentRefusal{SHA: r.SHA, Code: RefUnavailable})
			continue
		}
		if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO attachment_ref(sha256, project, item_id, judgment_id, name, created_at)
			VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
			r.SHA, nullStr(tg.Project), nullStr(tg.ItemID), nullStr(tg.JudgmentID), r.Name, fmtTime(nowStamp())); err != nil {
			return fmt.Errorf("첨부 참조 쓰기 실패(sha=%s…): %w", r.SHA[:12], err)
		}
		if _, err := t.tx.ExecContext(t.ctx, `UPDATE attachment SET unref_at = NULL WHERE sha256 = ? AND unref_at IS NOT NULL`, r.SHA); err != nil {
			return fmt.Errorf("첨부 지우기 표시 풀기 실패(sha=%s…): %w", r.SHA[:12], err)
		}
		rep.Added++
	}
	return nil
}

// attachActor 는 att: 줄을 처리하는 쓰기의 지금 주체다: 계정 주체면 **지금** 자격을 다시 읽는다(ActorNow) - 요청을 받은 뒤 기기 철회 · 계정
// 끄기 · 로그아웃이 먼저 커밋됐으면 auth.ErrActorGone(그 쓰기 전체를 거절, 롤백). Tx 마다 한 번 읽는다(전역 쓰기 잠금 안이라 값이 안 바뀐다).
func (t *Tx) attachActor() (auth.Principal, error) {
	if t.attActor != nil {
		return *t.attActor, nil
	}
	p := t.principal()
	if p.AccountID != "" {
		now, err := t.ActorNow(p, time.Now().UTC())
		if err != nil {
			return auth.Principal{}, err
		}
		p = now
	}
	t.attActor = &p
	return p, nil
}

// recheckAttachmentActor 는 본문에 att: 줄이 있으면 지금 자격을 다시 읽는다(attachActor). 참조를 다시 채우지 않는 쓰기(본문이 그대로인
// 개정)도 끊긴 자격이면 거절한다 - 「끊긴 자격의 att: 쓰기는 전체 거절」이 본문 바뀜과 무관하게 선다.
func (t *Tx) recheckAttachmentActor(body string) error {
	if refs, over := board.AttachmentRefsOf(body); len(refs) == 0 && len(over) == 0 {
		return nil
	}
	_, err := t.attachActor()
	return err
}

// attachReport 는 이 Tx 의 참조 결과다(커밋되면 ctx 의 모음으로 옮긴다).
func (t *Tx) attachReport() *AttachmentRefReport {
	if t.attRefs == nil {
		t.attRefs = &AttachmentRefReport{}
	}
	return t.attRefs
}

// attachmentFacts 는 판정 재료를 한 질의로 읽는다(사실을 단계마다 끊어 읽으면 응답 시간이 남의 바이트 유무를 가른다). 모두 키 색인이다.
// 참조의 프로젝트는 자르지 않고 모두 읽는다 - 프로젝트 수만큼이다.
func attachmentFacts(ctx context.Context, q Reader, sha, account string) (judge.AttachmentFacts, error) {
	var f judge.AttachmentFacts
	var projects string
	err := q.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM attachment WHERE sha256 = ?),
		EXISTS (SELECT 1 FROM attachment WHERE sha256 = ? AND uploaded_by = ?),
		COALESCE((SELECT string_agg(DISTINCT COALESCE(project, ''), chr(31)) FROM attachment_ref WHERE sha256 = ?), chr(30))`,
		sha, sha, account, sha).Scan(&f.Stored, &f.Mine, &projects)
	if err != nil {
		return f, fmt.Errorf("첨부 사실 읽기 실패: %w", err)
	}
	if projects != "\x1e" {
		f.Projects = strings.Split(projects, "\x1f")
	}
	return f, nil
}

// AttachmentFacts 는 HEAD · GET 의 판정 재료다(읽기 - 아무것도 안 쓴다). Present 는 부른 쪽이 볼륨에서 잰다.
func (s *Store) AttachmentFacts(ctx context.Context, sha, account string) (judge.AttachmentFacts, error) {
	return attachmentFacts(ctx, s.db, sha, account)
}

// ActorNow 는 주체의 지금 사실을 읽어 지금 주체로 갈음한다(읽기 - Tx.ActorNow 의 단발 판). 쓰지 않는 길(본문을 안 읽는 첨부 200)이 지금
// 자격을 다시 잰다.
func (s *Store) ActorNow(ctx context.Context, p auth.Principal, now time.Time) (auth.Principal, error) {
	f, err := readActorFact(ctx, s.db, p)
	if err != nil {
		return auth.Principal{}, err
	}
	return auth.JudgeActorNow(p, f, now)
}

// AttachmentRow 는 올린 바이트 하나의 행 재료다.
type AttachmentRow struct {
	SHA     string
	Size    int64
	Mime    string
	Machine string
}

// ErrAttachmentQuota 는 이 바이트를 더하면 서버 전체 첨부 용량을 넘는다는 것이다(507).
var ErrAttachmentQuota = errors.New("서버 전체 첨부 용량을 넘는다")

// ErrAttachmentNoAccount 는 계정 없는 주체가 첨부 행을 쓰려 했다는 것이다.
var ErrAttachmentNoAccount = errors.New("첨부는 계정의 것이다 - 계정 기기 토큰으로 올려라")

// PutAttachment 는 (sha, 주체 계정) 행을 넣는다. 쓰기 Tx 안에서:
//
//  1. 지금 자격을 다시 읽는다(올리는 사이 기기 철회 · 계정 끄기면 auth.ErrActorGone - 행 0).
//  2. 그 sha 의 첫 행이 있으면 size · mime 을 그 행에서 복사한다(같은 바이트의 행끼리 갈리지 않는다).
//  3. 첫 행이면 used + size 가 quota 를 넘는지 잰다(넘으면 ErrAttachmentQuota). used 는 부른 쪽이 용량 잠금 아래 읽은 쓴 양이다 - 합을 전역
//     잠금 안에서 세지 않는다(그 질의는 첨부 수에 비례한다). 그 잠금이 이 프로세스의 첨부 행 넣기를 모두 줄 세우고(볼륨 잠금이 프로세스를
//     하나로 묶는다) 지우기는 줄이기만 하므로 정확하거나 보수적이다.
//
// first 는 이 sha 의 첫 행이었는가다(쓴 양이 size 만큼 늘었다).
func (t *Tx) PutAttachment(a AttachmentRow, used, quota int64) (first bool, err error) {
	p := t.principal()
	if p.AccountID == "" {
		return false, ErrAttachmentNoAccount
	}
	if _, err := t.ActorNow(p, time.Now().UTC()); err != nil {
		return false, err
	}
	size, mime, found, err := firstAttachment(t.ctx, t.tx, a.SHA)
	if err != nil {
		return false, err
	}
	if !found {
		first, size, mime = true, a.Size, a.Mime
		if used+size > quota {
			return false, ErrAttachmentQuota
		}
	}
	if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO attachment(sha256, uploaded_by, uploaded_machine, size, mime, created_at)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
		a.SHA, p.AccountID, nullStr(p.MachineID), size, mime, fmtTime(nowStamp())); err != nil {
		return false, fmt.Errorf("첨부 행 쓰기 실패: %w", err)
	}
	return first, nil
}

// AttachmentUsed 는 쓴 양(서로 다른 바이트의 size 합)이다. 읽기다.
func (s *Store) AttachmentUsed(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(sum(s), 0) FROM (SELECT max(size) AS s FROM attachment GROUP BY sha256) u`).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("첨부 쓴 양 읽기 실패: %w", err)
	}
	return n, nil
}

// HasAttachments 는 원장에 첨부 행이 하나라도 있는가다(볼륨 열기의 「빈 자리」 판정).
func (s *Store) HasAttachments(ctx context.Context) (bool, error) {
	var ok bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM attachment)`).Scan(&ok); err != nil {
		return false, fmt.Errorf("첨부 행 읽기 실패: %w", err)
	}
	return ok, nil
}

// AttachmentStored 는 그 sha 의 첨부 행이 하나라도 있는가다(고아 쓸기).
func (s *Store) AttachmentStored(ctx context.Context, sha string) (bool, error) {
	var ok bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM attachment WHERE sha256 = ?)`, sha).Scan(&ok); err != nil {
		return false, fmt.Errorf("첨부 행 읽기 실패: %w", err)
	}
	return ok, nil
}

// MarkUnreferenced 는 참조가 없는 첨부 행에 지우기 표시(unref_at = at)를 단다. 후보는 읽기로 고르고(많아야 limit 개), 표시는 전역 쓰기
// 잠금 안에서 sha 마다 「표시 안 됨 ∧ 참조 없음」을 다시 재며 단다. 단 sha 수를 낸다.
func (s *Store) MarkUnreferenced(ctx context.Context, at time.Time, limit int) (int, error) {
	shas, err := s.shaList(ctx, `SELECT DISTINCT a.sha256 FROM attachment a WHERE a.unref_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM attachment_ref r WHERE r.sha256 = a.sha256) ORDER BY a.sha256 LIMIT ?`, limit)
	if err != nil || len(shas) == 0 {
		return 0, err
	}
	n := 0
	err = s.Tx(ctx, func(t *Tx) error {
		n = 0
		for _, sha := range shas {
			res, err := t.tx.ExecContext(t.ctx, `UPDATE attachment SET unref_at = ? WHERE sha256 = ? AND unref_at IS NULL
				AND NOT EXISTS (SELECT 1 FROM attachment_ref WHERE sha256 = ?)`, fmtTime(at), sha, sha)
			if err != nil {
				return fmt.Errorf("첨부 지우기 표시 실패: %w", err)
			}
			if k, _ := res.RowsAffected(); k > 0 {
				n++
			}
		}
		return nil
	})
	return n, err
}

// ExpiredAttachments 는 참조가 없고 모든 행이 cutoff 이전에 표시된 sha 후보다(읽기 - 지우기는 DeleteUnreferenced 가 다시 잰다). 표시가
// 만료됐는데 참조가 있는 깨진 행(손 고침 · 덤프)은 후보에서 뺀다 - 그런 행이 묶음을 다 차지해 진짜로 지울 것이 영영 밀리지 않게.
func (s *Store) ExpiredAttachments(ctx context.Context, cutoff time.Time, limit int) ([]string, error) {
	return s.shaList(ctx, `SELECT a.sha256 FROM attachment a WHERE NOT EXISTS (SELECT 1 FROM attachment_ref r WHERE r.sha256 = a.sha256)
		GROUP BY a.sha256 HAVING bool_and(a.unref_at IS NOT NULL AND a.unref_at <= ?) ORDER BY a.sha256 LIMIT ?`, fmtTime(cutoff), limit)
}

func (s *Store) shaList(ctx context.Context, q string, args ...any) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("첨부 후보 읽기 실패: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var sha string
		if err := rows.Scan(&sha); err != nil {
			return nil, err
		}
		out = append(out, sha)
	}
	return out, rows.Err()
}

// DeleteUnreferenced 는 그 sha 의 첨부 행을 **한 문장으로** 지운다 - 참조가 없고 살아 있는 행(표시 없음 · cutoff 뒤 표시)이 하나도 없을 때만.
// 지운 행 수와 커밋 결과가 불명인가를 낸다. 부른 쪽은 지운 행 > 0 이고 결과가 확정일 때만 바이트를 지운다.
func (s *Store) DeleteUnreferenced(ctx context.Context, sha string, cutoff time.Time) (deleted int64, uncertain bool, err error) {
	uncertain, err = s.TxSettled(ctx, func(t *Tx) error {
		res, err := t.tx.ExecContext(t.ctx, `DELETE FROM attachment WHERE sha256 = ?
			AND NOT EXISTS (SELECT 1 FROM attachment_ref WHERE sha256 = ?)
			AND NOT EXISTS (SELECT 1 FROM attachment b WHERE b.sha256 = ? AND (b.unref_at IS NULL OR b.unref_at > ?))`,
			sha, sha, sha, fmtTime(cutoff))
		if err != nil {
			return fmt.Errorf("첨부 행 지우기 실패: %w", err)
		}
		deleted, _ = res.RowsAffected()
		return nil
	})
	return deleted, uncertain, err
}

// TxSettled 는 Tx 이고, 실패가 「커밋을 보냈는데 답을 못 받았다」(결과 불명 - DB 는 커밋했을 수 있다)인가를 함께 낸다. 쓰기 뒤에 디스크를
// 만지는 길(첨부 행 ↔ 바이트)이 결과 불명이면 바이트를 그대로 둔다.
func (s *Store) TxSettled(ctx context.Context, fn func(*Tx) error) (uncertain bool, err error) {
	t, err := s.txRun(ctx, fn)
	return t.uncertain, err
}

// RefillAttachmentRefs 는 저장된 본문으로 참조 채우기를 다시 돌린다(본문 재전송 없는 복구 - 지운 첨부를 다시 올린 뒤). 대상은 항목(project ·
// itemID) 또는 판단(judgmentID) 하나다. 없으면 NotFound 다.
func (t *Tx) RefillAttachmentRefs(project, itemID, judgmentID string) error {
	if judgmentID != "" {
		var proj sql.NullString
		var body string
		err := t.tx.QueryRowContext(t.ctx, `SELECT project, body FROM judgment WHERE id = ?`, judgmentID).Scan(&proj, &body)
		if errors.Is(err, sql.ErrNoRows) {
			return notFound(NFJudgment, "", judgmentID)
		}
		if err != nil {
			return fmt.Errorf("판단 본문 읽기 실패: %w", err)
		}
		return t.fillAttachmentRefs(attachTarget{Project: proj.String, JudgmentID: judgmentID}, body)
	}
	it, err := t.GetItem(project, itemID)
	if err != nil {
		return err
	}
	return t.fillAttachmentRefs(attachTarget{Project: project, ItemID: itemID}, it.Body)
}

// LedgerID 는 이 원장의 식별이다(ledgerIDSQL - 판올림 전 덤프 이름의 <원장>과 같은 값). 첨부 볼륨의 LEDGER 표지가 이것과 맞아야 한다.
// 같은 클러스터 · 같은 이름으로 되살린 원장은 같은 값이다(그 바이트를 그대로 쓴다).
func (s *Store) LedgerID(ctx context.Context) (string, error) {
	led, err := readLedgerFacts(ctx, s.db)
	if err != nil {
		return "", err
	}
	return led.ID, nil
}

// AttachmentInfo 는 그 sha 의 첫 행의 크기 · 형식이다(없으면 ok 거짓). 읽기다.
func (s *Store) AttachmentInfo(ctx context.Context, sha string) (size int64, mime string, ok bool, err error) {
	return firstAttachment(ctx, s.db, sha)
}

// firstAttachment 는 그 sha 의 첫 행(만든 순서)의 크기 · 형식이다 - 같은 바이트의 행끼리 이 값을 나눠 쓴다(PutAttachment 가 복사한다).
func firstAttachment(ctx context.Context, q Reader, sha string) (size int64, mime string, ok bool, err error) {
	err = q.QueryRowContext(ctx, `SELECT size, mime FROM attachment WHERE sha256 = ? ORDER BY created_at, uploaded_by LIMIT 1`, sha).
		Scan(&size, &mime)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", false, nil
	}
	if err != nil {
		return 0, "", false, fmt.Errorf("첨부 행 읽기 실패: %w", err)
	}
	return size, mime, true, nil
}

// AttachmentRefRow 는 대상(항목 · 판단) 하나가 참조하는 첨부 하나다. Stored 가 거짓이면 참조 행만 있고 첨부 행이 없다(깨진 참조 - GET 404).
type AttachmentRefRow struct {
	ItemID     string // 항목 참조면 항목 id(그 프로젝트), 아니면 빈 글
	JudgmentID string // 판단 참조면 판단 id, 아니면 빈 글
	SHA        string
	Name       string
	Stored     bool
	Size       int64
	Mime       string
}

// AttachmentsOf 는 그 프로젝트 항목들(itemIDs)과 판단들(judgmentIDs)이 참조하는 첨부다(보드의 첨부 보기 - 참조 대조 재료). 읽기다. 색인
// (project, item_id, sha256) · (judgment_id, sha256) 를 타고, 크기 · 형식은 그 sha 의 첫 첨부 행(firstAttachment 와 같은 순서)이다.
func (s *Store) AttachmentsOf(ctx context.Context, project string, itemIDs, judgmentIDs []string) ([]AttachmentRefRow, error) {
	if len(itemIDs) == 0 && len(judgmentIDs) == 0 {
		return nil, nil
	}
	if itemIDs == nil {
		itemIDs = []string{}
	}
	if judgmentIDs == nil {
		judgmentIDs = []string{}
	}
	var out []AttachmentRefRow
	err := eachRow(ctx, s.db, `SELECT r.item_id, r.judgment_id, r.sha256, r.name, a.size, a.mime FROM attachment_ref r
		LEFT JOIN LATERAL (SELECT size, mime FROM attachment WHERE sha256 = r.sha256 ORDER BY created_at, uploaded_by LIMIT 1) a ON true
		WHERE (r.project = ? AND r.item_id = ANY(?::text[])) OR r.judgment_id = ANY(?::text[])
		ORDER BY r.item_id, r.judgment_id, r.sha256`, []any{project, itemIDs, judgmentIDs}, "첨부 참조",
		func(r *rowSet) error {
			var item, judgment, mime sql.NullString
			var size sql.NullInt64
			var row AttachmentRefRow
			if err := r.Scan(&item, &judgment, &row.SHA, &row.Name, &size, &mime); err != nil {
				return err
			}
			row.ItemID, row.JudgmentID = item.String, judgment.String
			row.Stored, row.Size, row.Mime = size.Valid, size.Int64, mime.String
			out = append(out, row)
			return nil
		})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ActiveItemsAfter 는 그 프로젝트의 열린 · 선점된 항목 가운데 id 가 after 보다 뒤인 것을 id 순으로 limit 개까지 낸다(fd attach --backfill 의
// 대상 목록 - 안정 커서). 커서가 id 라 그사이 항목이 더해지거나 닫혀도 이미 낸 항목을 다시 내거나 건너뛰지 않는다. 읽기다.
func (s *Store) ActiveItemsAfter(ctx context.Context, project, after string, limit int) ([]model.Item, error) {
	var out []model.Item
	err := eachRow(ctx, s.db, `SELECT `+itemCols+` FROM item WHERE project = ? AND state IN ('open','claimed') AND id > ? ORDER BY id LIMIT ?`,
		[]any{project, after, limit}, "열린 · 선점된 항목", func(r *rowSet) error {
			it, err := scanItem(r)
			if err != nil {
				return err
			}
			out = append(out, it)
			return nil
		})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// BodyWriter 는 항목 본문을 쓴 주체 하나다: 만든 계정(item.created_by)과 본문을 바꾼 개정의 계정(item_revision.author), 그 쓰기를 한 세션의
// 기기(세션이 없었으면 빈 글 - 기기를 모른다). 계정이 비면 계정을 모르는 쓰기다(계정 단계 전의 공용 토큰 · 무인증).
type BodyWriter struct {
	ItemID  string
	Account string
	Login   string
	Machine string
}

// BodyWriters 는 그 프로젝트 항목들의 본문을 쓴 주체들이다(항목마다 만든 쓰기 먼저, 그다음 개정 순). 개정 행은 고치기 **직전** 값을 담으므로
// 개정 r 이 본문을 바꿨는가는 r 의 본문과 그다음 개정의 본문(마지막이면 지금 본문)이 다른가다 - 제목 · 경로만 고친 개정은 본문을 쓴 주체가
// 아니다. 읽기다(fd attach --backfill 이 남이 쓴 본문의 경로로 이 기기 파일을 올리지 않게 고르는 재료).
func (s *Store) BodyWriters(ctx context.Context, project string, itemIDs []string) ([]BodyWriter, error) {
	if len(itemIDs) == 0 {
		return nil, nil
	}
	var out []BodyWriter
	err := eachRow(ctx, s.db, `SELECT w.item_id, COALESCE(w.account, ''), COALESCE(a.login, ''), COALESCE(se.machine_id, '')
		FROM (
			SELECT i.id AS item_id, i.created_by AS account, i.created_session AS sess, 0 AS rev
			  FROM item i WHERE i.project = ? AND i.id = ANY(?::text[])
			UNION ALL
			SELECT r.item_id, r.author, r.session_id, r.rev
			  FROM (SELECT item_id, rev, author, session_id, body, LEAD(body) OVER (PARTITION BY item_id ORDER BY rev) AS next_body
			          FROM item_revision WHERE project = ? AND item_id = ANY(?::text[])) r
			  JOIN item i ON i.project = ? AND i.id = r.item_id
			 WHERE r.body IS DISTINCT FROM COALESCE(r.next_body, i.body)
		) w
		LEFT JOIN account a ON a.id = w.account
		LEFT JOIN session se ON se.id = w.sess
		ORDER BY w.item_id, w.rev`, []any{project, itemIDs, project, itemIDs, project}, "본문을 쓴 주체", func(r *rowSet) error {
		var w BodyWriter
		if err := r.Scan(&w.ItemID, &w.Account, &w.Login, &w.Machine); err != nil {
			return err
		}
		out = append(out, w)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// 관리자 첨부 지우기 - 참조된 첨부(실수로 올린 비밀 · held/ 로 뺀 보관본 포함)를 행 · 참조 · 바이트까지 한 판정으로 지운다
// ─────────────────────────────────────────────────────────────────────────────

// EventAttachmentPurged 는 관리자 첨부 지우기의 감사 기록이다(지우기 Tx 안에서 넣는다 - 커밋될 때만 있고 빠지지 않는다).
const EventAttachmentPurged = "attachment.purged"

// attachmentPurgeProjectsMax 는 감사 기록 · 확인 화면에 싣는 참조 프로젝트 이름의 최대 수다(나머지는 수로만 - ProjectCount).
const attachmentPurgeProjectsMax = 32

// AttachmentPurgeCounts 는 sha 하나를 지우면 함께 사라질 원장 행의 셈이다. 확인 화면이 보이고, 확인 요청이 되싣고(Rows · Refs), 지우기
// Tx 가 같은 함수로 다시 센다.
type AttachmentPurgeCounts struct {
	Rows         int      // attachment 행 - 그 바이트를 올린 계정마다 하나
	Refs         int      // attachment_ref 행
	Items        int      // 그 sha 를 참조하는 서로 다른 카드
	Judgments    int      // 그 sha 를 참조하는 서로 다른 판단
	ProjectCount int      // 참조의 서로 다른 프로젝트 수(프로젝트 없는 판단 참조는 빈 글 하나로 센다)
	Projects     []string // 그 앞 attachmentPurgeProjectsMax 개(이름 차례)
	Size         int64    // 첫 행의 크기(행이 없으면 0)
	Mime         string
}

// SameRows 는 사람이 본 셈과 지금 셈이 지울 행에서 같은가다(행 · 참조 수). 다르면 그사이 올리기 · 참조 채우기가 끼었다 - 본 적 없는 행을
// 지우지 않는다.
func (c AttachmentPurgeCounts) SameRows(o AttachmentPurgeCounts) bool {
	return c.Rows == o.Rows && c.Refs == o.Refs
}

// Empty 는 지울 원장 행이 없는가다.
func (c AttachmentPurgeCounts) Empty() bool { return c.Rows == 0 && c.Refs == 0 }

// AttachmentPurgeChangedError 는 확인한 셈과 지우기 Tx 안의 셈이 다르다는 것이다 - 아무것도 안 지웠다. Counts 는 Tx 안의 새 셈이다.
type AttachmentPurgeChangedError struct{ Counts AttachmentPurgeCounts }

func (e *AttachmentPurgeChangedError) Error() string {
	return "확인한 뒤 그 첨부의 행 · 참조 수가 바뀌었다 - 다시 세어 확인해라"
}

// attachmentPurgeCounts 는 지울 행을 센다. 모두 sha 색인이다(참조 색인 (sha256) 포함). 읽기 · 지우기 Tx 가 같은 함수를 쓴다.
func attachmentPurgeCounts(ctx context.Context, q Reader, sha string) (AttachmentPurgeCounts, error) {
	var c AttachmentPurgeCounts
	var projects string
	err := q.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM attachment WHERE sha256 = ?),
		(SELECT count(*) FROM attachment_ref WHERE sha256 = ?),
		(SELECT count(DISTINCT project || chr(31) || item_id) FROM attachment_ref WHERE sha256 = ? AND item_id IS NOT NULL),
		(SELECT count(DISTINCT judgment_id) FROM attachment_ref WHERE sha256 = ? AND judgment_id IS NOT NULL),
		(SELECT count(DISTINCT COALESCE(project, '')) FROM attachment_ref WHERE sha256 = ?),
		COALESCE((SELECT string_agg(p, chr(31) ORDER BY p) FROM (SELECT DISTINCT COALESCE(project, '') AS p FROM attachment_ref
			WHERE sha256 = ? ORDER BY 1 LIMIT ?) x), chr(30))`,
		sha, sha, sha, sha, sha, sha, attachmentPurgeProjectsMax).
		Scan(&c.Rows, &c.Refs, &c.Items, &c.Judgments, &c.ProjectCount, &projects)
	if err != nil {
		return c, fmt.Errorf("첨부 지우기 셈 실패: %w", err)
	}
	if projects != "\x1e" {
		c.Projects = strings.Split(projects, "\x1f")
	}
	if c.Size, c.Mime, _, err = firstAttachment(ctx, q, sha); err != nil {
		return c, err
	}
	return c, nil
}

// AttachmentPurgeCounts 는 지우기 확인 화면의 셈이다(읽기 - 아무것도 안 쓴다).
func (s *Store) AttachmentPurgeCounts(ctx context.Context, sha string) (AttachmentPurgeCounts, error) {
	return attachmentPurgeCounts(ctx, s.db, sha)
}

// AttachmentPurge 는 지우기 Tx 의 재료다. Seen 은 사람이 확인 화면에서 본 셈(행 · 참조 수만 맞댄다), Reason 은 적은 사유, Bytes 는 부른 쪽이
// sha 잠금 아래 잰 바이트 자리(감사 기록에 싣는다 - 원장은 볼륨을 모른다).
type AttachmentPurge struct {
	SHA    string
	Seen   AttachmentPurgeCounts
	Reason string
	Bytes  map[string]any
}

// PurgeAttachment 는 sha 의 참조 행과 첨부 행을 한 Tx 에서 지우고 감사 기록을 같은 Tx 에 넣는다. Tx 의 첫 일로 주체를 지금 사실로 다시 잰다
// (by.Permit - 관리자의 브라우저 로그인). 같은 Tx 에서 다시 센 수가 본 셈과 다르면 *AttachmentPurgeChangedError 로 아무것도 안 지운다.
// 지울 행이 0 이어도(바이트만 남은 재시도) 감사 기록은 남긴다. 지운 셈과 커밋 결과 불명 여부를 낸다 - 부른 쪽은 오류가 없을 때만 바이트를
// 지운다(결과 불명은 늘 오류와 함께 온다).
//
// ★ 참조 INSERT(fillAttachmentRefs)도 전역 쓰기 잠금 안에서 첨부 행을 다시 읽으므로, 이 Tx 뒤에 같은 sha 의 참조가 다시 서는 길은 그 바이트를
// 누군가 다시 올리는 것뿐이다(UseRef 는 첨부 행을 요구한다).
//
// mark 는 주체 재판정과 셈 대조를 지난 뒤, 행을 지우기 직전에 같은 잠금 아래에서 부른다(PURGED 표지 쓰기). 거절된 지우기는 표지를 남기지
// 않는다. mark 가 실패하면 아무것도 지우지 않고 되감는다. nil 이면 건너뛴다.
func (s *Store) PurgeAttachment(ctx context.Context, req AttachmentPurge, by Actor, mark func() error) (purged AttachmentPurgeCounts, uncertain bool, err error) {
	done, err := s.txRun(ctx, func(t *Tx) error {
		now, err := t.RequireActor(by, time.Now().UTC())
		if err != nil {
			return err
		}
		c, err := attachmentPurgeCounts(t.ctx, t.tx, req.SHA)
		if err != nil {
			return err
		}
		if !c.SameRows(req.Seen) {
			return &AttachmentPurgeChangedError{Counts: c}
		}
		if mark != nil {
			if err := mark(); err != nil {
				return err
			}
		}
		if _, err := t.tx.ExecContext(t.ctx, `DELETE FROM attachment_ref WHERE sha256 = ?`, req.SHA); err != nil {
			return fmt.Errorf("첨부 참조 지우기 실패: %w", err)
		}
		if _, err := t.tx.ExecContext(t.ctx, `DELETE FROM attachment WHERE sha256 = ?`, req.SHA); err != nil {
			return fmt.Errorf("첨부 행 지우기 실패: %w", err)
		}
		purged = c
		return t.insertCommittedEvent(EventAttachmentPurged, ActorPayload(now, "", map[string]any{
			"sha256": req.SHA, "reason": clip(req.Reason, 400), "rows": c.Rows, "refs": c.Refs, "items": c.Items,
			"judgments": c.Judgments, "project_count": c.ProjectCount, "projects": c.Projects, "size": c.Size, "bytes": req.Bytes,
		}))
	})
	return purged, done.uncertain, err
}

// EventAttachmentLimits 는 관리 화면의 첨부 상한 저장 · 되돌리기의 감사 기록이다(상한 파일을 바꾼 Tx 안에서 넣는다).
const EventAttachmentLimits = "attachment.limits"

// SetAttachmentLimits 는 관리 화면의 첨부 상한 저장 · 되돌리기를 쓰기 주체의 재판정 아래에 둔다: 전역 쓰기 잠금을 쥔 Tx 안에서 주체를 다시
// 재고(RequireActor - 강등 · 끄기 · 로그아웃이 먼저 커밋됐으면 거절), 그 잠금을 쥔 채 write(상한 파일 바꾸기)를 부르고 감사 기록을 넣는다.
// 철회도 같은 잠금 아래에서 커밋하므로, 철회가 먼저면 파일이 안 바뀌고 나중이면 이 저장이 철회보다 앞선 일이다. payload 는 기록에 싣는
// 값이다(상한 · 되돌리기 여부). write 가 실패하면 기록 없이 되감는다.
func (s *Store) SetAttachmentLimits(ctx context.Context, by Actor, payload map[string]any, write func() error) (uncertain bool, err error) {
	done, err := s.txRun(ctx, func(t *Tx) error {
		now, err := t.RequireActor(by, time.Now().UTC())
		if err != nil {
			return err
		}
		if err := write(); err != nil {
			return err
		}
		return t.insertCommittedEvent(EventAttachmentLimits, ActorPayload(now, "", payload))
	})
	return done.uncertain, err
}
