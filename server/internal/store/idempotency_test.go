package store

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

// 업무 트랜잭션 안의 멱등 기록(Tx.IdemRecord · Tx.PutIdemRecordOnce)을 잠근다: 기록은 업무 쓰기와 함께 커밋되거나 함께 되감기고,
// 같은 키의 기록이 이미 있으면 **덮지 않고** ErrIdemKeyTaken 으로 그 트랜잭션을 되감게 한다. 읽기는 같은 트랜잭션에서 본다.
func TestTxIdemRecordIsWrittenOnceWithTheBusinessWrite(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	seed(t, s, "p")
	now := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
	first := IdemRecord{Key: "web:a1:k1", Fingerprint: "fp1", Status: http.StatusOK,
		ContentType: "application/json; charset=utf-8", Body: []byte(`{"pin":"board"}`), At: now}

	// 업무 쓰기가 실패하면 기록도 남지 않는다(같은 트랜잭션).
	boom := errors.New("업무 실패")
	err := s.Tx(ctx, func(x *Tx) error {
		if _, ok, err := x.IdemRecord(first.Key); err != nil || ok {
			t.Fatalf("빈 표에서 기록을 찾았다: %v %v", ok, err)
		}
		if err := x.PutIdemRecordOnce(first, 24*time.Hour, 0); err != nil {
			return err
		}
		if got, ok, err := x.IdemRecord(first.Key); err != nil || !ok || got.Fingerprint != "fp1" || !got.At.Equal(now) {
			t.Fatalf("같은 트랜잭션에서 쓴 기록을 못 읽었다: %+v %v %v", got, ok, err)
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("업무 실패가 그대로 안 왔다: %v", err)
	}
	if _, err := s.GetIdemRecord(ctx, first.Key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("되감긴 트랜잭션의 기록이 남았다: %v", err)
	}

	// 커밋하면 남고, 같은 키의 두 번째 저장은 덮지 않고 거절한다 - 첫 응답 바이트가 그대로다.
	if err := s.Tx(ctx, func(x *Tx) error { return x.PutIdemRecordOnce(first, 24*time.Hour, 0) }); err != nil {
		t.Fatalf("첫 저장: %v", err)
	}
	second := first
	second.Fingerprint, second.Body, second.At = "fp2", []byte(`{"pin":"other"}`), now.Add(time.Minute)
	err = s.Tx(ctx, func(x *Tx) error { return x.PutIdemRecordOnce(second, 24*time.Hour, 0) })
	if !errors.Is(err, ErrIdemKeyTaken) || !strings.Contains(err.Error(), "덮지 않는다") {
		t.Fatalf("같은 키의 두 번째 저장이 %v 다(ErrIdemKeyTaken 이어야 한다)", err)
	}
	got, err := s.GetIdemRecord(ctx, first.Key)
	if err != nil || got.Fingerprint != "fp1" || string(got.Body) != `{"pin":"board"}` || !got.At.Equal(now) {
		t.Fatalf("두 번째 저장이 첫 기록을 바꿨다: %+v %v", got, err)
	}

	// 5xx · 빈 키 · 빈 지문은 미들웨어 길과 같이 거절한다(쓰기 0).
	for _, bad := range []IdemRecord{
		{Key: "web:a1:k2", Fingerprint: "f", Status: http.StatusServiceUnavailable},
		{Key: "", Fingerprint: "f", Status: http.StatusOK},
		{Key: "web:a1:k3", Fingerprint: "", Status: http.StatusOK},
	} {
		if err := s.Tx(ctx, func(x *Tx) error { return x.PutIdemRecordOnce(bad, 0, 0) }); err == nil ||
			!strings.Contains(err.Error(), "멱등 기록 저장 거절") {
			t.Errorf("%+v 를 받았거나 사유가 다르다: %v", bad, err)
		}
	}
	if n, err := s.CountIdemRecords(ctx); err != nil || n != 1 {
		t.Fatalf("거절 뒤 기록이 %d 건이다(1 이어야 한다): %v", n, err)
	}

	// 청소 규칙은 미들웨어 길과 같다: 하루 넘은 것은 새 기록과 함께 걷힌다. 본문 없는 응답(nil)도 남는다(빈 본문 - body 는 NOT NULL).
	later := IdemRecord{Key: "web:a1:k4", Fingerprint: "fp4", Status: http.StatusNoContent, At: now.Add(25 * time.Hour)}
	if err := s.Tx(ctx, func(x *Tx) error { return x.PutIdemRecordOnce(later, 24*time.Hour, 0) }); err != nil {
		t.Fatalf("하루 뒤 저장: %v", err)
	}
	if _, err := s.GetIdemRecord(ctx, first.Key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("TTL 을 넘긴 기록이 안 걷혔다: %v", err)
	}
	if got, err := s.GetIdemRecord(ctx, later.Key); err != nil || got.Body == nil || len(got.Body) != 0 {
		t.Fatalf("본문 없는 기록이 빈 본문으로 안 남았다: %+v %v", got, err)
	}
	// 미들웨어 길(PutIdemRecord)도 같은 본문 규칙이다.
	mw := IdemRecord{Key: "cc-1:204", Fingerprint: "fp5", Status: http.StatusNoContent, At: now.Add(25 * time.Hour)}
	if err := s.PutIdemRecord(ctx, mw, 24*time.Hour, 0); err != nil {
		t.Fatalf("미들웨어 길의 본문 없는 기록: %v", err)
	}
}
