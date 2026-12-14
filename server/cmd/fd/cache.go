package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// 캐시 — 마지막 **성공** 응답. 서버가 죽었을 때 읽기가 낼 유일한 값이다.
//
// ★ 실패 응답은 절대 캐시하지 않는다. 넣는 순간 그 오류가 "마지막으로 알려진 사실"이 되어
// 영원히 재생된다.

// CacheEntry 는 캐시 한 칸이다. 언제 받은 것인지를 값과 **같은 파일에** 둔다 —
// 파일 mtime 에 기대면 백업·복사·rsync 가 시각을 바꿔 낡음 판정이 조용히 거짓이 된다.
type CacheEntry struct {
	At   time.Time       `json:"at"`
	Path string          `json:"path"` // 어느 요청의 응답인가
	Body json.RawMessage `json:"body"`
}

// CacheKey 는 요청 하나의 캐시 파일 이름이다. 순수 함수다.
//
// 경로와 질의를 통째로 해시한다 — 사람이 읽을 수 있게 접두를 남기되,
// 그 접두만으로 파일 이름을 만들면 project 가 다른 두 보드가 서로를 덮는다.
func CacheKey(path string) string {
	sum := sha256.Sum256([]byte(path))
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		default:
			return '-'
		}
	}, strings.TrimPrefix(path, "/"))
	safe = strings.Trim(safe, "-")
	if len(safe) > 40 {
		safe = safe[:40]
	}
	if safe == "" {
		safe = "req"
	}
	return safe + "-" + hex.EncodeToString(sum[:6]) + ".json"
}

// CacheScope 는 자격증명 하나(서버 주소 · 토큰)의 캐시 범위 이름이다: 정규화한 서버 기준 URL(serverBase - 창 증표 범위와 같은 규칙)과
// 인증 주체 지문(tokenPrincipal - 아웃박스 묶음과 같은 규칙)을 함께 해시한 16진 32자다. 순수 함수다. 토큰 원값은 안 남는다.
//
// ★ 왜 범위를 가르는가: 응답은 요청 주체가 볼 수 있는 것만 담는다(보드의 끝 관측 · 세션 응답 등 서버가 주체 범위로 거른 칸). 캐시를 경로만으로
// 열쇠 지으면, 같은 상태 폴더에서 계정 · 기기 토큰이나 서버 항목을 바꾼 뒤 서버에 못 닿을 때 앞 주체에게만 허용된 본문이 지금 주체에게 재생된다.
// 그래서 범위가 다르면 다른 폴더다 - 같은 범위만 서로를 읽는다.
func CacheScope(serverURL, token string) string {
	sum := sha256.Sum256([]byte(serverBase(serverURL) + "\x00" + tokenPrincipal(token)))
	return hex.EncodeToString(sum[:16])
}

// Cache 는 상태 디렉토리 아래의 캐시 하나다. 칸은 범위(CacheScope)마다 하위 폴더에 있고, 읽고 쓰기는 늘 범위 하나를 거친다(For).
//
// ★ 옛 판은 범위 없이 이 폴더 바로 아래에 `<키>.json` 을 썼다. 새 판은 그 자리를 **읽지 않고**(범위를 모르는 본문이다), 이 프로세스의 첫
// Put 에서 지운다(tidy). 옛 판 바이너리가 아직 떠 있으면 다시 쓸 수 있는데, 새 판은 그 파일을 끝내 안 읽고 다음 프로세스가 또 지운다.
// ★ 범위 폴더는 자격증명(서버 · 주체)마다 생겨 토큰 · 계정 · 서버 항목을 바꿀 때마다 늘고, 앞 주체에게만 허용된 본문을 담는다. 그래서 같은
// 첫 Put 이 지금 범위가 아닌 범위 폴더 가운데 cacheScopeIdle 넘게 안 쓰인 것(폴더 수정 시각 - 칸을 바꿀 때마다 rename 이 고친다)을 지운다.
// 「쓰임」은 쓰기만 센다: 읽기만 하는 범위(서버 항목이 둘인 기기에서 한 서버에 30일 넘게 못 닿아 오프라인 캐시만 읽는 중)도 30일이면 다른
// 범위의 프로세스가 지운다 - 30일 넘은 본문은 오프라인 근거로 쓰지 않는다(그 범위의 배너는 「마지막 접속」 날짜에서 「캐시 없음」으로 바뀐다).
// Get 이 폴더 시각을 고치게 하면 읽기마다 쓰기가 붙어 고르지 않았다.
type Cache struct {
	dir  string
	tidy sync.Once
	log  *slog.Logger
}

const (
	// cacheScopeIdle 은 지금 범위가 아닌 범위 폴더를 지우는 나이다(마지막 칸 교체부터).
	cacheScopeIdle = 30 * 24 * time.Hour
	// cacheTmpAge 는 쓰다 죽은 임시 파일(.tmp - 옛 판 자리 · 범위 폴더)을 지우는 나이다. 쓰는 중인 파일과 겹치지 않게 넉넉히 둔다.
	cacheTmpAge = 24 * time.Hour
)

// cacheScopeName 은 범위 폴더 이름의 꼴이다(CacheScope - 16진 32자). 이 꼴이 아닌 폴더는 정리하지 않는다.
var cacheScopeName = regexp.MustCompile(`^[0-9a-f]{32}$`)

func newCache(sd StateDir) *Cache { return &Cache{dir: sd.sub("cache")} }

// withLogger 는 정리 실패를 남길 로거를 단 이 캐시다(없으면 남기지 않는다).
func (c *Cache) withLogger(log *slog.Logger) *Cache {
	c.log = log
	return c
}

// For 는 자격증명 하나의 캐시 칸이다.
func (c *Cache) For(serverURL, token string) ScopedCache {
	return ScopedCache{c: c, scope: CacheScope(serverURL, token)}
}

// ScopedCache 는 범위 하나로 묶인 캐시다. 이 값이 캐시를 읽고 쓰는 유일한 길이다.
type ScopedCache struct {
	c     *Cache
	scope string
}

func (s ScopedCache) dir() string { return filepath.Join(s.c.dir, s.scope) }

// tidyOnce 는 캐시 폴더 정리를 프로세스(Cache)마다 한 번 한다(tidyAt - 지금 범위 keep). 실패는 Put 의 결과가 아니라 따로 로그(Warn)다 - 지우지
// 못한 옛 칸 · 다른 범위 폴더는 안 읽히므로 이번 보관의 실패가 아니다.
func (c *Cache) tidyOnce(keep string) {
	c.tidy.Do(func() {
		for _, err := range c.tidyAt(keep, time.Now()) {
			if c.log != nil {
				c.log.Warn("옛 캐시 정리 실패", "error", err.Error())
			}
		}
	})
}

// tidyAt 은 캐시 폴더를 시각 now 기준으로 정리하고 실패를 모두 낸다:
//   - 옛 판 칸(폴더 바로 아래의 .json - 범위를 모르는 본문)은 지운다.
//   - 쓰다 죽은 임시 파일(.tmp - 폴더 바로 아래와 범위 폴더 안)은 cacheTmpAge 넘은 것만 지운다(그보다 젊으면 지금 쓰는 중일 수 있다).
//   - 지금 범위 keep 이 아닌 범위 폴더는 cacheScopeIdle 넘게 안 쓰였으면 통째로 지운다. 범위 꼴이 아닌 폴더 · 심볼릭 링크는 안 건드린다.
func (c *Cache) tidyAt(keep string, now time.Time) (errs []error) {
	ents, err := os.ReadDir(c.dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
		return errs
	}
	remove := func(p string, all bool) {
		rm := os.Remove
		if all {
			rm = os.RemoveAll
		}
		if err := rm(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("%s: %w", filepath.Base(p), err))
		}
	}
	old := func(p string, age time.Duration) bool {
		fi, err := os.Lstat(p)
		return err == nil && now.Sub(fi.ModTime()) > age
	}
	staleTemps := func(dir string, ents []os.DirEntry) {
		for _, de := range ents {
			if p := filepath.Join(dir, de.Name()); de.Type().IsRegular() && strings.HasSuffix(de.Name(), ".tmp") && old(p, cacheTmpAge) {
				remove(p, false)
			}
		}
	}
	for _, de := range ents {
		p := filepath.Join(c.dir, de.Name())
		switch {
		case de.Type().IsRegular() && strings.HasSuffix(de.Name(), ".json"):
			remove(p, false)
		case de.IsDir() && cacheScopeName.MatchString(de.Name()) && de.Name() != keep && old(p, cacheScopeIdle):
			remove(p, true)
		case de.IsDir() && cacheScopeName.MatchString(de.Name()):
			if sub, err := os.ReadDir(p); err == nil {
				staleTemps(p, sub)
			}
		}
	}
	staleTemps(c.dir, ents)
	return errs
}

// Put 은 성공 응답을 보관한다. 실패해도 상위 동작을 죽이지 않고 사유를 돌려준다 —
// 캐시 쓰기 실패는 지금 이 요청의 실패가 아니다. 다만 **삼키지도 않는다.** 돌려주는 것은 이 칸의 보관 결과뿐이다 - 캐시 폴더 정리(tidyOnce)의
// 실패는 따로 로그에 남는다.
//
// ★ 임시 파일 이름은 **호출마다 다르다**(tmpPath). 고정 이름이던 시절에는 같은 path 로
// 둘이 동시에 들어오면 같은 tmp 파일을 O_TRUNC 로 열고 각자 offset 0 부터 써서,
// 교체는 원자인데 **교체되는 내용이 두 응답의 이어붙임**이 됐다. 길이가 1바이트만
// 달라도 JSON 이 깨진다. rename 이 막아 주는 것은 부분 기록이지 동시 기록이 아니다 —
// 원자여야 했던 것은 rename 한 단계가 아니라 "임시 파일에 쓰고 옮긴다"는 두 단계다.
func (s ScopedCache) Put(path string, body []byte, at time.Time) error {
	s.c.tidyOnce(s.scope)
	if err := os.MkdirAll(s.dir(), 0o755); err != nil {
		return fmt.Errorf("캐시 디렉토리 생성 실패: %w", err)
	}
	e := CacheEntry{At: at.UTC(), Path: path, Body: json.RawMessage(body)}
	buf, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("캐시 직렬화 실패: %w", err)
	}
	// 원자적으로 바꾼다. 부분 기록된 캐시는 다음 읽기에서 "깨진 JSON"이 되고,
	// 그러면 서버가 죽은 바로 그 순간에 마지막 스냅숏까지 잃는다.
	tmp := s.tmpPath(path)
	if err := os.WriteFile(tmp, buf, 0o600); err != nil {
		os.Remove(tmp) // 만들어 놓고 실패한 자리다 — 유일한 이름은 다음 Put 이 안 덮는다
		return fmt.Errorf("캐시 기록 실패: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(s.dir(), CacheKey(path))); err != nil {
		os.Remove(tmp) // 이름이 유일해졌으니 실패한 tmp 를 다음 Put 이 안 덮는다
		return fmt.Errorf("캐시 교체 실패: %w", err)
	}
	return nil
}

// tmpPath 는 이번 Put 만 쓰는 임시 파일 자리다. **호출마다 달라야 한다.**
//
// ★ pid 만으로는 부족하다 — 한 프로세스 안 두 고루틴도 같은 키를 다툰다(훅은
// PostToolUse·PreCompact 가 async 라 동기 훅과 겹쳐 돈다). pid-only 판은 프레임 루프를
// 병렬화하는 날 조용히 무력해진다.
func (s ScopedCache) tmpPath(path string) string {
	return filepath.Join(s.dir(), CacheKey(path)+"."+tmpNonce()+".tmp")
}

// Get 은 보관된 응답을 낸다. 없으면 오류다(빈 값을 내면 "없음"과 "빈 결과"가 뭉개진다).
func (s ScopedCache) Get(path string) (CacheEntry, error) {
	var e CacheEntry
	b, err := os.ReadFile(filepath.Join(s.dir(), CacheKey(path)))
	if err != nil {
		return e, fmt.Errorf("캐시 없음(%s): %w", clip(path, 120), err)
	}
	if err := json.Unmarshal(b, &e); err != nil {
		return e, fmt.Errorf("캐시가 깨졌다(%s): %w", clip(path, 120), err)
	}
	return e, nil
}

// LastContact 는 이 범위의 아무 캐시든 가장 최근 성공 시각이다. 배너의 "마지막 접속"이 이 값이다.
// 하나도 없으면 0값 — 호출부가 "캐시 없음"으로 표시한다. 다른 범위(다른 서버 · 주체)의 접속은 이 자격증명의 접속이 아니라 안 센다.
func (s ScopedCache) LastContact() time.Time {
	ents, err := os.ReadDir(s.dir())
	if err != nil {
		return time.Time{} // 디렉토리 자체가 없다 = 한 번도 성공한 적이 없다
	}
	var last time.Time
	for _, de := range ents {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(s.dir(), de.Name()))
		if err != nil {
			continue // 이 칸만 못 읽는다. 다른 칸으로 계속한다
		}
		var e CacheEntry
		if json.Unmarshal(b, &e) != nil {
			continue // 깨진 칸은 시각의 근거가 못 된다
		}
		if e.At.After(last) {
			last = e.At
		}
	}
	return last
}
