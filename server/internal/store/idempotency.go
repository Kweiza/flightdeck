package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// 멱등 기록 — 재기동을 넘겨야 하는 쓰기의 응답을 보관한다.
//
// ★ 왜 DB 인가: 메모리에만 두면 서버를 재기동하는 순간 기억이 통째로 사라진다.
// 그런데 그 조합이 나는 상황이 정확히 설계 §7 이 겨냥한 시나리오다 —
// 서버가 죽어 클라이언트 아웃박스가 쌓이고, 살아나서 재생이 돈다. 그때 서버는
// 방금 재기동해 기억이 비어 있고, **판단은 추가 전용이라 중복이 안 지워진다.**
//
// ★ 무엇을 남기나: 중복이 영구히 남는 쓰기만이다. 그 판정은 표면 계층의 순수 함수가
// 하고(api.JudgePersistIdempotency) 이 계층은 시키는 대로 저장한다 —
// "어느 라우트인가"는 HTTP 의 개념이라 저장 계층이 알면 두 벌이 된다.
//
// ★ 5xx 는 저장하지 않는다. 그 규율은 스키마의 CHECK 로도 걸려 있고 여기서도 먼저 막는다 —
// CHECK 위반 문구는 "무엇이 왜 거절됐나"를 말하지 않는다(1차 방어와 최후 방어).

// IdemRecord 는 처리 끝난 쓰기 하나의 응답이다.
type IdemRecord struct {
	Key         string
	Fingerprint string
	Status      int
	ContentType string
	Body        []byte
	At          time.Time
}

// ValidateIdemRecord 는 저장 가능한 기록인지 본다. 순수 함수다.
//
// 사유를 문장으로 낸다 — 호출부가 사용자에게 옮길 말이 있어야 하고,
// 무엇보다 "5xx 를 저장하려 했다"는 사실 자체가 규율 위반의 신호라 사유가 필요하다.
func ValidateIdemRecord(r IdemRecord) error {
	switch {
	case r.Key == "":
		return errors.New("멱등 키가 비었다")
	case r.Fingerprint == "":
		return errors.New("멱등 지문이 비었다 — 지문이 없으면 키 재사용을 탐지할 축이 사라진다")
	case r.Status < 100 || r.Status >= 600:
		return fmt.Errorf("상태코드가 HTTP 범위 밖이다(%d)", r.Status)
	case r.Status >= http.StatusInternalServerError:
		return fmt.Errorf("5xx(%d)는 저장하지 않는다 — 일시 장애를 영구 응답으로 굳히면 "+
			"하류가 복구된 뒤에도 같은 실패만 돌려주게 된다", r.Status)
	default:
		return nil
	}
}

// PutIdemRecord 는 기록 하나를 저장하고, 같은 트랜잭션에서 낡은 것을 청소한다.
//
// 청소를 같은 자리에 둔 이유: 별도 주기 작업으로 빼면 그 작업이 안 도는 배포에서
// 이 표만 무한히 큰다. 저장이 곧 청소이면 안 도는 경로가 없다.
//
//   - ttl 이하는 남긴다. 0 이하면 청소하지 않는다.
//   - max 를 넘으면 오래된 것부터 걷어낸다. 0 이하면 개수 제한이 없다.
//
// ★ 같은 키의 기록이 이미 있으면 **지문이 같을 때만** 새 응답으로 갈아 끼운다(같은 요청의 되풀이를 흡수한다). 지문이 다른 기존 행은
// 덮지 않고 ErrIdemKeyTaken 을 감싼 오류로 낸다 - 다른 요청(다른 라우트가 업무 트랜잭션에서 남긴 첫 응답 포함)이 이미 그 키를 썼다는
// 뜻이고, 덮으면 그 요청의 재전송이 재생 대신 충돌을 받는다. 말없이 성공하지 않는다(부른 쪽이 로그에 남긴다).
func (s *Store) PutIdemRecord(ctx context.Context, r IdemRecord, ttl time.Duration, max int) error {
	return s.Tx(ctx, func(t *Tx) error { return t.PutIdemRecord(r, ttl, max) })
}

// PutIdemRecord 는 Store.PutIdemRecord 와 같은 저장(같은 지문이면 갈아 끼우고, 다른 지문이면 덮지 않고 ErrIdemKeyTaken)을 이 트랜잭션
// 안에서 한다. 미들웨어가 커밋 뒤에 응답을 남기는 쓰기가 업무 Tx 에서 같은 키의 기록을 먼저 남길 때 쓴다(service 의 sealCommitted) -
// 그 행을 커밋 뒤 미들웨어의 저장이 같은 지문으로 갈아 끼운다.
func (t *Tx) PutIdemRecord(r IdemRecord, ttl time.Duration, max int) error {
	if err := ValidateIdemRecord(r); err != nil {
		return fmt.Errorf("멱등 기록 저장 거절(key=%q): %w", clip(r.Key, 64), err)
	}
	if r.At.IsZero() {
		r.At = nowStamp()
	}
	res, err := t.tx.ExecContext(t.ctx, `
		INSERT INTO idempotency(key, fingerprint, status, ctype, body, at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET
		  status = excluded.status, ctype = excluded.ctype, body = excluded.body, at = excluded.at
		WHERE idempotency.fingerprint = excluded.fingerprint`,
		r.Key, r.Fingerprint, r.Status, r.ContentType, idemBody(r.Body), fmtTime(r.At))
	if err != nil {
		return writeErr(err, writeTarget{Target: TargetIdempotency, ID: r.Key},
			"멱등 기록 저장 실패(key=%q status=%d)", clip(r.Key, 64), r.Status)
	}
	if err := idemStored(res, r.Key, "지문이 다른 기존 기록을 덮지 않는다"); err != nil {
		return err
	}
	return t.sweepIdemRecords(r.At, ttl, max)
}

// idemStored 는 멱등 기록 INSERT 가 한 행에 닿았는가다. 0 행이면 같은 키의 기록이 이미 있어 그 문장이 아무것도 안 바꿨다는 뜻이다
// (ErrIdemKeyTaken). 두 저장 길(PutIdemRecord · PutIdemRecordOnce)이 이 하나를 쓴다.
func idemStored(res sql.Result, key, why string) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("멱등 기록 저장 결과를 못 읽었다(key=%q): %w", clip(key, 64), err)
	}
	if n != 1 {
		return fmt.Errorf("%w(key=%q) - %s", ErrIdemKeyTaken, clip(key, 64), why)
	}
	return nil
}

// ErrIdemKeyTaken 은 멱등 기록 저장이 같은 키의 기록을 이미 만났다는 표식이다 - 업무 트랜잭션 안의 저장(Tx.PutIdemRecordOnce)은
// 어느 기록이든, 미들웨어의 저장(PutIdemRecord)은 지문이 다른 기록이면 덮지 않는다. 업무 트랜잭션의 쪽은 그 트랜잭션을 되감고 승자
// 기록을 다시 읽어 재생 · 충돌로 가른다(같은 키의 앞 요청이 먼저 커밋했다는 뜻이다).
var ErrIdemKeyTaken = errors.New("멱등 키의 기록이 이미 있다")

// IdemRecord 는 업무 트랜잭션 안에서 키 하나의 기록을 읽는다. 없으면 (빈 값, false, nil) 이다. 조회 오류는 「없음」이 아니다 - 부른
// 쪽은 쓰기 0 으로 닫는다.
//
// ★ 왜 트랜잭션 안에서 읽나: 멱등 기록을 업무 쓰기와 같은 Tx 에 남기는 길(PutIdemRecordOnce)은 같은 키의 기록을 같은 전역 쓰기
// 잠금 아래에서 다시 읽어야 재생과 첫 실행을 가른다 - 잠금 밖에서 읽은 「없음」은 그 사이 커밋한 같은 키의 쓰기를 못 본다.
func (t *Tx) IdemRecord(key string) (IdemRecord, bool, error) {
	var r IdemRecord
	var at string
	err := t.tx.QueryRowContext(t.ctx, `
		SELECT key, fingerprint, status, ctype, body, at FROM idempotency WHERE key = ?`, key).
		Scan(&r.Key, &r.Fingerprint, &r.Status, &r.ContentType, &r.Body, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return IdemRecord{}, false, nil
	}
	if err != nil {
		return IdemRecord{}, false, fmt.Errorf("멱등 기록 조회 실패(key=%q): %w", clip(key, 64), err)
	}
	if r.At, err = parseTime(at); err != nil {
		return IdemRecord{}, false, err
	}
	return r, true, nil
}

// PutIdemRecordOnce 는 업무 트랜잭션 안에서 기록 하나를 **처음으로만** 남기고, 같은 트랜잭션에서 낡은 것을 청소한다(PutIdemRecord 와
// 같은 ttl · max 규칙). 같은 키의 기록이 이미 있으면 아무것도 안 바꾸고 ErrIdemKeyTaken 을 감싼 오류다.
//
// ★ 왜 덮지 않나: 이 길의 기록은 업무 쓰기(고정 바꾸기 · 이벤트)와 한 트랜잭션에 묶인 **최초 응답**이다. 같은 키의 재전송은 그 바이트를
// 그대로 재생해야 하고(그 사이 남이 값을 바꿨어도 되돌리지 않는다), 덮으면 두 번째 실행의 응답이 첫 응답을 지운다. 미들웨어 길의
// PutIdemRecord 는 업무 커밋 뒤에 따로 남기므로 같은 지문의 되풀이를 갈아 끼워 흡수하지만, 이 길에서는 키가 이미 있다는 것
// 자체가 「잠금 아래 다시 읽기(IdemRecord)를 건너뛰었다」는 결함이다 - 접지 않고 되감는다.
// ★ 5xx · 빈 키 · 빈 지문은 PutIdemRecord 와 같이 거절한다(ValidateIdemRecord).
func (t *Tx) PutIdemRecordOnce(r IdemRecord, ttl time.Duration, max int) error {
	if err := ValidateIdemRecord(r); err != nil {
		return fmt.Errorf("멱등 기록 저장 거절(key=%q): %w", clip(r.Key, 64), err)
	}
	if r.At.IsZero() {
		r.At = nowStamp()
	}
	res, err := t.tx.ExecContext(t.ctx, `
		INSERT INTO idempotency(key, fingerprint, status, ctype, body, at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(key) DO NOTHING`,
		r.Key, r.Fingerprint, r.Status, r.ContentType, idemBody(r.Body), fmtTime(r.At))
	if err != nil {
		return writeErr(err, writeTarget{Target: TargetIdempotency, ID: r.Key},
			"멱등 기록 저장 실패(key=%q status=%d)", clip(r.Key, 64), r.Status)
	}
	if err := idemStored(res, r.Key, "덮지 않는다"); err != nil {
		return err
	}
	return t.sweepIdemRecords(r.At, ttl, max)
}

// idemBody 는 저장할 본문이다. 본문 없는 응답(nil)은 빈 바이트로 남긴다 - body 칸은 NOT NULL 이고, nil 을 그대로 넘기면 드라이버가
// NULL 로 보내 저장이 23502 로 실패한다(재생은 둘 다 빈 본문이다). 두 저장 길(PutIdemRecord · PutIdemRecordOnce)이 이 하나를 쓴다.
func idemBody(b []byte) []byte {
	if b == nil {
		return []byte{}
	}
	return b
}

// sweepIdemRecords 는 기록을 남긴 트랜잭션에서 낡은 것을 청소한다: at 보다 ttl 넘게 오래된 것(ttl 이 0 이하면 안 한다)과 최신 max 개
// 밖(max 가 0 이하면 안 한다). 두 저장 길(PutIdemRecord · PutIdemRecordOnce)이 이 하나를 쓴다.
func (t *Tx) sweepIdemRecords(at time.Time, ttl time.Duration, max int) error {
	if ttl > 0 {
		if _, err := t.tx.ExecContext(t.ctx,
			`DELETE FROM idempotency WHERE at < ?`, fmtTime(at.Add(-ttl))); err != nil {
			return fmt.Errorf("멱등 기록 만료 청소 실패(ttl=%s): %w", ttl, err)
		}
	}
	if max > 0 {
		// 최신 max 개(시각 내림차순, 같으면 키 내림차순) 밖을 지운다. ★ 「앞 max 개를 건너뛴 나머지」로 적지 않는다:
		// SQLite 는 OFFSET 을 LIMIT 없이 못 쓰고(그래서 `LIMIT -1` 이 「상한 없음」이었다) Postgres 는 음수 LIMIT 을
		// 거절한다. 남길 쪽을 LIMIT 으로 집으면 한 문장이 두 엔진에서 같은 뜻이다.
		//
		// ★ NULL 키. Postgres 의 기본키는 NOT NULL 이지만 SQLite 의 `key TEXT PRIMARY KEY` 는 옛 호환 때문에 NULL 을
		// 받는다(손으로 만진 DB 에서만 생긴다 - 이 함수는 빈 키를 거절한다). 남길 목록에 NULL 이 하나라도 들면
		// `NOT IN` 이 모든 행에서 NULL 이 되어 청소가 조용히 0건이 된다. 그래서 남길 목록은 NULL 아닌 키에서만 고르고,
		// NULL 키 행은 같이 지운다 - `key = ?` 로는 어느 요청도 그 행을 못 읽으니(멱등 재생에 못 쓴다) 둘 까닭이 없다.
		if _, err := t.tx.ExecContext(t.ctx, `
			DELETE FROM idempotency WHERE key IS NULL OR key NOT IN (
			  SELECT key FROM idempotency WHERE key IS NOT NULL ORDER BY at DESC, key DESC LIMIT ?)`,
			max); err != nil {
			return fmt.Errorf("멱등 기록 초과분 청소 실패(max=%d): %w", max, err)
		}
	}
	return nil
}

// GetIdemRecord 는 키 하나의 기록을 읽는다. 없으면 ErrNotFound 를 감싼 오류다.
func (s *Store) GetIdemRecord(ctx context.Context, key string) (IdemRecord, error) {
	var r IdemRecord
	var at string
	err := s.db.QueryRowContext(ctx, `
		SELECT key, fingerprint, status, ctype, body, at FROM idempotency WHERE key = ?`, key).
		Scan(&r.Key, &r.Fingerprint, &r.Status, &r.ContentType, &r.Body, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return r, notFound(NFIdempotency, "", key)
	}
	if err != nil {
		return r, fmt.Errorf("멱등 기록 조회 실패(key=%q): %w", clip(key, 64), err)
	}
	if r.At, err = parseTime(at); err != nil {
		return r, err
	}
	return r, nil
}

// CountIdemRecords 는 지금 남아 있는 기록 수다. 진단·시험용이다.
func (s *Store) CountIdemRecords(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM idempotency`).Scan(&n); err != nil {
		return 0, fmt.Errorf("멱등 기록 수 조회 실패: %w", err)
	}
	return n, nil
}
