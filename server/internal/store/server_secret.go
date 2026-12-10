package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"time"
)

// 서버 비밀(증분 034 의 server_secret) - 설치 하나에 하나씩 서는 값.

// boardMountSecret 은 server_secret 에서 화면 탑재 이름 꼬리의 행 이름이다.
const boardMountSecret = "board_mount"

// BoardMountKey 는 화면 탑재 이름(`fd-<포트>-<Key>`)의 짐작할 수 없는 꼬리와 그 값이 선 시각이다. Key 는 비밀이다 - 로그 · 오류 · 이벤트에
// 싣지 않는다.
type BoardMountKey struct {
	Key   string
	Since time.Time
}

// boardMountKeyShape 는 꼬리의 꼴이다(16 바이트 무작위의 소문자 16진). 원장의 CHECK 와 같다.
var boardMountKeyShape = regexp.MustCompile(`^[0-9a-f]{32}$`)

// BoardMount 는 이 원장의 화면 탑재 꼬리다. 없으면 새로 세우고(16 바이트 무작위), 있으면 그 값이다. 서버가 뜰 때 한 번 부른다.
//
// ★ 세우기는 쓰기 트랜잭션(전역 잠금) 안의 `INSERT … ON CONFLICT DO NOTHING` 뒤 다시 읽기다 - 한 원장에 서버 둘이 함께 떠도 먼저 넣은 하나만 서고 둘 다 그 값을 읽는다.
// 다시 뜨거나 백업에서 되살린 원장도 그 행을 그대로 읽는다. 값을 고치는 길은 없다(UPDATE 가 없다).
// ★ 읽은 값의 꼴을 다시 잰다 - 꼴이 아니면(손으로 고친 행) 거절한다. 그 값이 경로 마디와 쿠키 범위가 되므로 빈 값 · 다른 글자가 탑재를
// 짐작할 수 있는 이름으로 떨어뜨리지 않게 한다. 오류에 값을 싣지 않는다.
func (s *Store) BoardMount(ctx context.Context, now func() time.Time) (BoardMountKey, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return BoardMountKey{}, fmt.Errorf("화면 탑재 꼬리를 만들 무작위를 못 읽었다: %w", err)
	}
	var key, at string
	if err := s.Tx(ctx, func(t *Tx) error {
		if _, err := t.tx.ExecContext(ctx, `INSERT INTO server_secret(name, value, created_at) VALUES (?, ?, ?) ON CONFLICT (name) DO NOTHING`,
			boardMountSecret, hex.EncodeToString(raw[:]), fmtTime(now())); err != nil {
			return fmt.Errorf("화면 탑재 꼬리를 원장에 세우지 못했다: %w", err)
		}
		if err := t.tx.QueryRowContext(ctx, `SELECT value, created_at FROM server_secret WHERE name = ?`, boardMountSecret).Scan(&key, &at); err != nil {
			return fmt.Errorf("화면 탑재 꼬리를 원장에서 못 읽었다: %w", err)
		}
		return nil
	}); err != nil {
		return BoardMountKey{}, err
	}
	if !boardMountKeyShape.MatchString(key) {
		return BoardMountKey{}, fmt.Errorf("원장의 화면 탑재 꼬리(server_secret %s)가 32자 소문자 16진이 아니다 - 그 행을 지우고 서버를 다시 띄운다", boardMountSecret)
	}
	since, err := parseTime(at)
	if err != nil {
		return BoardMountKey{}, fmt.Errorf("원장의 화면 탑재 꼬리가 선 시각을 못 읽었다: %w", err)
	}
	return BoardMountKey{Key: key, Since: since}, nil
}
