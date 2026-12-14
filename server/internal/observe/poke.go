package observe

import (
	"os"
	"path/filepath"
	"time"

	"github.com/kweiza/flightdeck/internal/filelock"
)

// 훅 찌르기. 훅은 관측 상태(server-v1.json · state)를 **쓰지 않는다** - 잠금 없이 고쳐 쓰면 자식이 방금 적은 새 want · 물러섬을 옛 사본으로
// 되돌린다. 훅이 쓰는 것은 별도 예약 파일(poke-v1.json) 하나이고, 그것도 비대기 잠금(poke.lock) 안에서만 읽고-쓴다(fsync 없는 교체 -
// 잃어도 자식 하나가 더 뜰 뿐이다). 상태는 읽기만 하고 Gate 로 재며, 자식이 send.lock 을 잡은 뒤 같은 Gate 로 다시 잰다(Once).
//
//	<destKey>/poke.lock      훅의 비대기 잠금
//	<destKey>/poke-v1.json   저장소별 · 목적지 마지막 예약 시각

const (
	pokeLockName  = "poke.lock"
	pokeName      = "poke-v1.json"
	pokeSchema    = 1
	pokeBytesMax  = 64 << 10
	pokeRepoGap   = hookAttemptGap  // 같은 저장소는 60초에 한 번만 재어 본다(막혔어도 - 상태 파일을 훅마다 읽지 않게)
	pokeOriginGap = 4 * time.Second // 같은 목적지는 4초에 자식 하나(자식 폭증 막이)
	pokeKeep      = 2 * pokeRepoGap // 이보다 오래된 저장소 기록은 버린다(파일이 자라지 않게)
	hintRefresh   = time.Hour       // 같은 단서는 이보다 자주 다시 쓰지 않는다
)

// SkipRecentPoke 는 방금 재어 본 저장소 · 목적지라 자식을 또 띄우지 않는다는 뜻이다(훅만).
const SkipRecentPoke Skip = "recent_poke"

// PokeState 는 예약 파일의 꼴이다.
type PokeState struct {
	Schema int                  `json:"schema"`
	Dest   string               `json:"dest"`
	DestAt time.Time            `json:"dest_at"`
	Repos  map[string]time.Time `json:"repos"` // 열쇠 = 저장소 열쇠(공통 디렉토리 실경로의 해시)
}

// RepoKey 는 저장소 열쇠다(공통 디렉토리 실경로의 해시) - 훅 예약 · agent 의 대상 목록 · 깨움 · 맥박이 같은 열쇠를 쓴다.
func RepoKey(commonDir string) string { return keyOf(commonDir, 32) }

// reserved 는 예약 간격 안이라 재지도 않는가다. 순수 함수다.
//
// ★ 간격은 앞뒤 양쪽으로 잰다(nearStamp). 부르는 쪽(훅)은 잠금을 잡기 **전에** 시각을 잡으므로, 두 훅이 겹치면 늦게 잠금을 얻은 쪽의
// now 가 먼저 적은 쪽의 시각보다 이를 수 있다 - 그것을 「간격 밖」으로 읽으면 자식이 둘 뜬다. 먼 미래 기록(시계가 튄 기록)은 간격
// 밖이라 예약을 영영 막지 않는다.
func (ps PokeState) reserved(t Target, now time.Time) bool {
	return nearStamp(ps.Repos[RepoKey(t.CommonDir)], now, pokeRepoGap) || nearStamp(ps.DestAt, now, pokeOriginGap)
}

// nearStamp 는 기록 시각 at 이 now 의 앞뒤 d 안인가다(at 이 없으면 거짓). 순수 함수다. Duration 빼기가 넘치지 않게 시각끼리 맞댄다.
func nearStamp(at, now time.Time, d time.Duration) bool {
	return !at.IsZero() && at.After(now.Add(-d)) && at.Before(now.Add(d))
}

// stamped 는 재어 본 시각을 적은 예약 상태다. 순수 함수다. 저장소 시각은 늘, 목적지 시각은 자식을 띄울 때만 적는다.
func (ps PokeState) stamped(t Target, now time.Time, spawn bool) PokeState {
	out := PokeState{Schema: pokeSchema, Dest: t.Dest, DestAt: ps.DestAt, Repos: map[string]time.Time{}}
	for k, at := range ps.Repos {
		if nearStamp(at, now, pokeKeep) {
			out.Repos[k] = at
		}
	}
	out.Repos[RepoKey(t.CommonDir)] = now
	if spawn {
		out.DestAt = now
	}
	return out
}

// Poke 는 훅의 예약이다: poke.lock 을 비대기로 잡고(못 잡으면 SkipBusy - 다른 훅이 지금 예약한다) 예약 간격 안이면 아무것도 안
// 읽고 SkipRecentPoke, 아니면 상태(읽기만)와 git 장부로 Gate(KindHook)를 재어 저장소 시각을 적는다. 통과면 빈 글 - 부르는 쪽이 자식을
// 띄운다. 켜기 스위치는 부르는 쪽이 먼저 본다.
func Poke(root string, t Target, now time.Time) (Skip, error) {
	if !filelock.Supported {
		return SkipNoLock, nil
	}
	dir, err := privateDir(destDir(root, t.DestKey))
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
	if !readJSON(filepath.Join(dir, pokeName), pokeBytesMax, &ps) || ps.Schema != pokeSchema || ps.Dest != t.Dest {
		ps = PokeState{}
	}
	if ps.reserved(t, now) {
		return SkipRecentPoke, nil
	}
	s := Peek(root, t, KindHook, now)
	if err := writeQuick(filepath.Join(dir, pokeName), marshal(ps.stamped(t, now, s == ""))); err != nil {
		return "", err
	}
	return s, nil
}

// Peek 는 잠금 없이 읽은 상태로 Gate 를 잰다(읽기만). 훅 예약과 요청 전 동기 관측이 잠금 · 자식 · git 전에 이미 아는 건너뜀을 거른다 -
// 지나도 Once 가 잠금 안에서 같은 Gate 로 다시 잰다.
func Peek(root string, t Target, k Kind, now time.Time) Skip {
	return Gate(LoadGate(root, t, k, false, now))
}

// LoadGate 는 Gate 의 재료를 잠금 없이 읽는다(읽기만 - Peek 와 agent 의 미리 보기가 쓴다). recheck 는 GateInput.RecheckCap 이다.
func LoadGate(root string, t Target, k Kind, recheck bool, now time.Time) GateInput {
	return GateInput{Server: loadServer(root, t), Repo: LoadRepoState(root, t), GitLast: LoadGitLedger(root).LastMinute(now), Kind: k,
		Now: now, RecheckCap: recheck}
}

// RefreshHint 는 세션 단서를 지금 응답으로 맞춘다: 같은 내용의 단서가 hintRefresh 안에 쓰였으면 그대로 두고, 아니면 now 로 다시 쓴다
// (WriteHint). 세션 열기는 훅마다 일어나므로 매번 fsync 하지 않는다 - 단서의 시각은 7일 창에만 쓰인다.
func RefreshHint(root string, h Hint, now time.Time) error {
	real, err := filepath.EvalSymlinks(h.CommonDir)
	if err != nil {
		return err
	}
	var old Hint
	if readJSON(filepath.Join(destDir(root, DestKey(h.Dest)), hintName(h.Project, real)), hintBytesMax, &old) &&
		old.Schema == hintSchema && old.Dest == h.Dest && old.CommonDir == real && old.DirID == h.DirID && old.Project == h.Project &&
		old.DefaultBranch == h.DefaultBranch && old.MainPath == h.MainPath && !now.Before(old.At) && now.Sub(old.At) < hintRefresh {
		return nil
	}
	h.At = now
	return WriteHint(root, h)
}
