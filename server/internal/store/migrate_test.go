package store

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/store/pg"
)

// 증분 마이그레이션과 멱등 기록 표.
//
// ★ 이 파일이 지키는 것은 하나다: **기존 원장을 올리는 사다리가 안 깨진다.**
// 새 표를 넣는 변경에서 가장 쉽게 깨지는 자리이고, 깨지면 그 사실이
// "이미 쓰던 사람의 서버가 안 뜬다"로만 드러난다. 실제 원장을 올리는 시험은 pg_migrate_test.go 다.

// ─────────────────────────────────────────────────────────────────────────────
// UpgradeSteps — 순수 함수
// ─────────────────────────────────────────────────────────────────────────────

func TestUpgradeSteps(t *testing.T) {
	avail := []Migration{{To: 2, Name: "둘"}, {To: 3, Name: "셋"}}

	got, err := UpgradeSteps(1, 3, avail)
	if err != nil {
		t.Fatalf("1→3 경로가 있는데 거절했다: %v", err)
	}
	if len(got) != 2 || got[0].To != 2 || got[1].To != 3 {
		t.Fatalf("순서가 다르다: %+v", got)
	}
	if steps, err := UpgradeSteps(3, 3, avail); err != nil || len(steps) != 0 {
		t.Fatalf("올릴 것이 없는데 %d단을 냈다(err=%v)", len(steps), err)
	}

	// ★ 한 단이 빠지면 거절하고, **어느 단이 빠졌는지**를 말해야 한다.
	//   "경로가 없다"만 알면 2가 없는지 3이 없는지 운영자가 못 가린다.
	_, err = UpgradeSteps(1, 3, []Migration{{To: 3, Name: "셋"}})
	if err == nil {
		t.Fatal("2단이 빠졌는데 통과시켰다 — 모르는 스키마 위에서 돌게 된다")
	}
	if !strings.Contains(err.Error(), "2 로 올리는 증분이 없다") {
		t.Fatalf("사유가 어느 단인지 말하지 않는다: %v", err)
	}
	if _, err := UpgradeSteps(3, 1, avail); err == nil {
		t.Fatal("내려가는 마이그레이션을 받아들였다")
	}
}

// 이 바이너리가 실제로 가진 증분으로 기준선에서 SchemaVersion 까지 갈 수 있고, 증분마다 SQL 이 실려 있어야 한다.
// 버전 상수만 올리고 증분 파일을 안 넣거나 //go:embed 가 빠진 실수를 여기서 잡는다.
func TestBundledMigrationsReachSchemaVersion(t *testing.T) {
	steps, err := UpgradeSteps(pg.BaselineVersion, SchemaVersion, pgMigrations)
	if err != nil {
		t.Fatalf("기준선 %d → 현재 %d 경로가 없다: %v", pg.BaselineVersion, SchemaVersion, err)
	}
	if len(steps) == 0 {
		t.Fatal("전제가 깨졌다 — 기준선 위 증분이 0건이다")
	}
	for _, m := range steps {
		if strings.TrimSpace(m.SQL) == "" {
			t.Fatalf("증분 %d(%s) 의 SQL 이 비었다 — //go:embed 가 안 걸렸을 수 있다", m.To, m.Name)
		}
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// 멱등 기록
// ─────────────────────────────────────────────────────────────────────────────

func TestValidateIdemRecord(t *testing.T) {
	base := IdemRecord{Key: "k", Fingerprint: "f", Status: http.StatusCreated}
	if err := ValidateIdemRecord(base); err != nil {
		t.Fatalf("정상 기록을 거절했다: %v", err)
	}
	cases := []struct {
		name         string
		mut          func(*IdemRecord)
		wantInReason string
	}{
		{"키 없음", func(r *IdemRecord) { r.Key = "" }, "키가 비었다"},
		{"지문 없음", func(r *IdemRecord) { r.Fingerprint = "" }, "지문이 비었다"},
		{"5xx", func(r *IdemRecord) { r.Status = 500 }, "저장하지 않는다"},
		{"503 도 5xx", func(r *IdemRecord) { r.Status = 503 }, "저장하지 않는다"},
		{"범위 밖", func(r *IdemRecord) { r.Status = 42 }, "범위 밖"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := base
			c.mut(&r)
			err := ValidateIdemRecord(r)
			if err == nil {
				t.Fatalf("%+v 를 받아들였다", r)
			}
			if !strings.Contains(err.Error(), c.wantInReason) {
				t.Fatalf("사유에 %q 가 없다: %v", c.wantInReason, err)
			}
		})
	}
}

func TestIdemRecordRoundTripAndPrune(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	now := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)

	rec := IdemRecord{
		Key: "cc-1:7", Fingerprint: "fp1", Status: http.StatusCreated,
		ContentType: "application/json; charset=utf-8", Body: []byte(`{"item":"x"}`), At: now,
	}
	if err := s.PutIdemRecord(ctx, rec, 24*time.Hour, 0); err != nil {
		t.Fatalf("저장 실패: %v", err)
	}
	got, err := s.GetIdemRecord(ctx, "cc-1:7")
	if err != nil {
		t.Fatalf("조회 실패: %v", err)
	}
	if got.Fingerprint != "fp1" || got.Status != http.StatusCreated ||
		string(got.Body) != `{"item":"x"}` || got.ContentType != rec.ContentType {
		t.Fatalf("왕복이 값을 바꿨다: %+v", got)
	}
	if _, err := s.GetIdemRecord(ctx, "없는키"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("없는 키가 ErrNotFound 가 아니다: %v", err)
	}

	// 5xx 는 저장 자체가 거절된다(1차 방어). 규율이 산문이 아니라 코드다.
	bad := rec
	bad.Key, bad.Status = "cc-1:8", http.StatusBadGateway
	if err := s.PutIdemRecord(ctx, bad, 24*time.Hour, 0); err == nil {
		t.Fatal("5xx 가 저장됐다 — 일시 장애가 영구 응답으로 굳는다")
	}

	// TTL: 새 기록을 하루 뒤 시각으로 넣으면 옛 것이 걷힌다.
	later := rec
	later.Key, later.At = "cc-1:9", now.Add(25*time.Hour)
	if err := s.PutIdemRecord(ctx, later, 24*time.Hour, 0); err != nil {
		t.Fatalf("두 번째 저장 실패: %v", err)
	}
	if _, err := s.GetIdemRecord(ctx, "cc-1:7"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("TTL 을 넘긴 기록이 안 걷혔다: %v", err)
	}
	n, err := s.CountIdemRecords(ctx)
	if err != nil {
		t.Fatalf("개수 조회 실패: %v", err)
	}
	if n != 1 {
		t.Fatalf("TTL 청소 뒤 %d건이다 — 1건을 기대했다", n)
	}

	// 개수 상한: max=2 로 셋을 넣으면 가장 오래된 것이 걷힌다.
	for i, k := range []string{"a", "b", "c"} {
		r := rec
		r.Key, r.At = k, now.Add(48*time.Hour+time.Duration(i)*time.Minute)
		if err := s.PutIdemRecord(ctx, r, 0, 2); err != nil {
			t.Fatalf("상한 시험 저장 실패(%s): %v", k, err)
		}
	}
	if n, err = s.CountIdemRecords(ctx); err != nil || n != 2 {
		t.Fatalf("상한 2 인데 %d건이 남았다(err=%v)", n, err)
	}
	if _, err := s.GetIdemRecord(ctx, "c"); err != nil {
		t.Fatalf("가장 최근 기록이 걷혔다: %v", err)
	}
}
