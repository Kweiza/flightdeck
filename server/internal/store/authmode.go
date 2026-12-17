package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// eventServerAuthMode 는 사람이 **명시한** 인증 단계(FD_AUTH)가 이 원장에 마지막으로 적힌 값과 달라진 기동이다. 페이로드는
// {"mode": "accounts" | "transition"} 이다.
//
// ★ 왜 원장인가. FD_AUTH 는 기동마다 셸 · 선택 파일 · compose 에서 다시 읽는 값이라, 한 번 accounts 로 좁힌 서버도 그 값이 빠진
// 기동 길(README 빠른 시작 · fd setup 의 기동 안내 · 새 셸의 손 compose up · fd serve)로 뜨면 말없이 기본값 transition(공용 토큰 ·
// 무인증 통과)으로 돌아간다. 「이 원장은 accounts 로 올린 적이 있다」는 사실을 기동 판정(auth.JudgeLedgerMode)이 읽는 자리가
// 원장뿐이다 - 셸 · 파일에 두면 그것이 빠진 기동 길이 또 생긴다.
//
// ★ 왜 event 인가(스키마를 안 올린다). event 는 추가 전용이고(트리거가 고치기 · 지우기를 막는다) 이관(SQLite → Postgres · 덤프
// 복원)이 그대로 옮긴다. 「마지막 표지」는 id 가 가장 큰 행이다 - 추가가 전역 쓰기 잠금 안에서 id 를 받으므로 id 순서가 커밋
// 순서다(NoteServerBuild 의 ★). 옛 판 서버는 이 kind 를 안 읽고 안 쓴다 - 옛 이미지로 내리면 이 판정도 없다(남은 틈).
const eventServerAuthMode = "server.auth_mode"

// LastAuthMode 는 이 원장에 마지막으로 적힌 인증 단계다. 적힌 적이 없으면 빈 글이다. 행은 있는데 mode 를 못 읽었으면 그 사실을
// 오류가 아니라 읽은 글(빈 글이 아닌 모르는 값 "?")로 낸다 - 판정이 그것을 「올렸다」 쪽으로 읽는다(모르는 것을 transition 으로
// 접으면 표지가 깨진 원장이 무인증으로 뜬다).
func (s *Store) LastAuthMode(ctx context.Context) (string, error) {
	return lastAuthMode(ctx, s.db)
}

// lastAuthMode 는 LastAuthMode 의 본체다 - q 가 보는 원장에서 읽는다. 늦은 잠금(LockActorColumns)이 같은 판정을 그 트랜잭션의
// 스냅숏으로 읽는다.
func lastAuthMode(ctx context.Context, q Reader) (string, error) {
	var payload string
	row := q.QueryRowContext(ctx,
		`SELECT payload FROM event WHERE kind=? ORDER BY id DESC LIMIT 1`, eventServerAuthMode)
	switch err := row.Scan(&payload); {
	case errors.Is(err, sql.ErrNoRows):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("마지막 인증 단계 표지 조회 실패: %w", err)
	}
	mode, ok, jerr := payloadTopString(payload, "mode")
	if jerr != nil || !ok || strings.TrimSpace(mode) == "" {
		return "?", nil
	}
	return strings.TrimSpace(mode), nil
}

// NoteAuthMode 는 명시한 인증 단계를 표지로 적는다. 적을지는 부르는 쪽(auth.JudgeLedgerMode 의 Record)이 정한다.
func (s *Store) NoteAuthMode(ctx context.Context, mode string) error {
	mode = strings.TrimSpace(mode)
	if mode == "" {
		return errors.New("인증 단계 표지가 비었다")
	}
	if err := s.TryLogEvent(ctx, eventServerAuthMode, "", "", map[string]any{"mode": mode}); err != nil {
		return fmt.Errorf("인증 단계 표지 기록 실패(mode=%q): %w", clip(mode, 40), err)
	}
	return nil
}
