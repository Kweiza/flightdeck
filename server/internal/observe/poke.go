package observe

import (
	"os"
	"path/filepath"
	"time"

	"github.com/kweiza/flightdeck/internal/durable"
	"github.com/kweiza/flightdeck/internal/filelock"
)

// 훅 찌르기. 훅은 관측 상태(server-v1.json · state)를 **쓰지 않는다** - 잠금 없이 고쳐 쓰면 자식이 방금 적은 새 want · 물러섬을 옛 사본으로
// 되돌린다. 훅이 쓰는 것은 별도 예약 파일(poke-v1.json) 하나이고, 그것도 비대기 잠금(poke.lock) 안에서만 읽고-쓴다. 물러섬 · 예산은
// 읽기만 하고, 자식이 send.lock 을 잡은 뒤 다시 판정한다(Once).
//
//	<originKey>/poke.lock      훅의 비대기 잠금
//	<originKey>/poke-v1.json   저장소별 · origin 마지막 찌르기 시각

const (
	pokeLockName  = "poke.lock"
	pokeName      = "poke-v1.json"
	pokeSchema    = 1
	pokeBytesMax  = 64 << 10
	pokeRepoGap   = 2 * time.Second // 같은 저장소는 2초에 한 번
	pokeOriginGap = 4 * time.Second // 같은 서버는 4초에 한 번
	pokeKeep      = time.Minute     // 이보다 오래된 저장소 기록은 버린다(파일이 자라지 않게)
	hintRefresh   = time.Hour       // 같은 단서는 이보다 자주 다시 쓰지 않는다
)

// SkipRecentPoke 는 방금 찌른 저장소 · 서버라 자식을 또 띄우지 않는다는 뜻이다(훅만).
const SkipRecentPoke Skip = "recent_poke"

// PokeState 는 예약 파일의 꼴이다.
type PokeState struct {
	Schema   int                  `json:"schema"`
	Origin   string               `json:"origin"`
	OriginAt time.Time            `json:"origin_at"`
	Repos    map[string]time.Time `json:"repos"` // 열쇠 = 저장소 열쇠(공통 디렉토리 실경로의 해시)
}

func repoKey(commonDir string) string { return keyOf(commonDir, 32) }

// ShouldPoke 는 훅이 자식을 띄울지다. 순수 함수다. 통과면 빈 글이다. sv 는 읽기 전용으로 읽은 서버 상태다 - 여기서 막은 것은 자식이
// 잠금 안에서 다시 잰다(여기를 지나도 자식이 건너뛸 수 있다).
func ShouldPoke(ps PokeState, sv ServerState, t Target, now time.Time) Skip {
	if at, ok := ps.Repos[repoKey(t.CommonDir)]; ok && now.Sub(at) < pokeRepoGap && !now.Before(at) {
		return SkipRecentPoke
	}
	if now.Sub(ps.OriginAt) < pokeOriginGap && !now.Before(ps.OriginAt) {
		return SkipRecentPoke
	}
	if s := serverSkip(sv, t, now); s != "" {
		return s
	}
	if !sv.Budget.Allow(now, true) {
		return SkipBudget
	}
	return ""
}

// serverSkip 은 서버 상태가 이 대상의 관측을 막는가다(물러섬 · 자격 물러섬 · 음성 능력). 순수 함수다. 훅의 예약(ShouldPoke)과 Once 의
// 잠금 안 판정이 같은 이 함수를 지난다.
func serverSkip(sv ServerState, t Target, now time.Time) Skip {
	switch {
	case now.Before(sv.BackoffUntil):
		return SkipBackoff
	case sv.Cred.CredFP == t.CredFP && now.Before(sv.Cred.Until):
		return SkipCredBackoff
	case capFresh(sv, now) && !sv.Observations:
		return SkipNoCapability
	}
	return ""
}

// stamped 는 찌른 시각을 적은 예약 상태다. 순수 함수다.
func (ps PokeState) stamped(t Target, now time.Time) PokeState {
	out := PokeState{Schema: pokeSchema, Origin: t.Origin, OriginAt: now, Repos: map[string]time.Time{}}
	for k, at := range ps.Repos {
		if now.Sub(at) < pokeKeep && !now.Before(at) {
			out.Repos[k] = at
		}
	}
	out.Repos[repoKey(t.CommonDir)] = now
	return out
}

// Poke 는 훅의 예약이다: poke.lock 을 비대기로 잡고(못 잡으면 SkipBusy - 다른 훅이 지금 예약한다) 예약 파일과 서버 상태(읽기만)로
// ShouldPoke 를 재어, 통과면 찌른 시각을 적고 빈 글을 낸다. 관측 상태 파일은 읽기만 한다. 끄기는 부르는 쪽이 먼저 본다.
func Poke(root string, t Target, now time.Time) (Skip, error) {
	if !filelock.Supported {
		return SkipNoLock, nil
	}
	dir, err := privateDir(originDir(root, t.OriginKey))
	if err != nil {
		return "", err
	}
	f, err := os.OpenFile(filepath.Join(dir, pokeLockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	ok, err := filelock.TryLock(f)
	if err != nil {
		return "", err
	}
	if !ok {
		return SkipBusy, nil
	}
	defer filelock.Unlock(f)
	var ps PokeState
	if !readJSON(filepath.Join(dir, pokeName), pokeBytesMax, &ps) || ps.Schema != pokeSchema || ps.Origin != t.Origin {
		ps = PokeState{}
	}
	if s := ShouldPoke(ps, loadServer(root, t), t, now); s != "" {
		return s, nil
	}
	return "", durable.ReplaceFile(filepath.Join(dir, pokeName), marshal(ps.stamped(t, now)))
}

// RefreshHint 는 세션 단서를 지금 응답으로 맞춘다: 같은 내용의 단서가 hintRefresh 안에 쓰였으면 그대로 두고, 아니면 now 로 다시 쓴다
// (WriteHint). 세션 열기는 훅마다 일어나므로 매번 fsync 하지 않는다 - 단서의 시각은 같은 좌표 주장의 7일 창에만 쓰인다.
func RefreshHint(root string, h Hint, now time.Time) error {
	real, err := filepath.EvalSymlinks(h.CommonDir)
	if err != nil {
		return err
	}
	var old Hint
	if readJSON(hintPath(root, h.Origin, real), hintBytesMax, &old) && old.Schema == hintSchema && old.Origin == h.Origin &&
		old.CommonDir == real && old.Project == h.Project && old.DefaultBranch == h.DefaultBranch && old.MainPath == h.MainPath &&
		!now.Before(old.At) && now.Sub(old.At) < hintRefresh {
		return nil
	}
	h.At = now
	return WriteHint(root, h)
}
