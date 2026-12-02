package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// 나무 사실(서브 프로젝트 낡음의 재료)의 service 쪽 입구다. git 은 GitReader 의 TreeFacts · RenamedPaths · BranchTip 이 읽고, 여기는
// 그 앞에서 기억(메모) · 같은 읽기 묶기 · 요청 몫 diff 예산을 진다.
//
//   - defaultTip: 기본 브랜치 끝. ack · set · rm 의 기준과 낡음 판정이 같은 이 하나로 읽는다.
//   - s.treeFacts: TreeFacts 를 메모를 지나 읽는다.
//   - s.renamedPaths: RenamedPaths 를 메모와 요청 몫 diff 예산(diffBudget)을 지나 읽는다.
//
// ★ 기억하는 것은 **완전한 불변 답**뿐이다(model.TreeFacts.Immutable · model.Renames.Immutable): 마운트 리더가 잘리지 않은 목록으로
// 답한 것. 커밋은 내용 주소이고 리더가 바꿈 개체를 끄므로 같은 키의 답이 안 바뀐다 - 무효화가 없다. 관측 답 · 출처 모름 · 실패는
// 기억하지 않는다(다음 읽기가 다시 잰다). 메모는 건수와 바이트 둘 다 묶는다 - 최상위 이름 1 MiB 짜리 답이 4096 건이면 4 GiB 다.

// 메모 · 예산의 상한이다.
const (
	treeMemoMaxEntries   = 4096
	treeMemoMaxBytes     = 32 << 20
	renameMemoMaxEntries = 1024
	renameMemoMaxBytes   = 16 << 20
	// renameDiffsPerRequest 는 요청 하나가 새로 띄울 수 있는 옮김 diff 수다. 정의마다 다른 옛 커밋에서 diff 를 띄우는 읽기(제안)가
	// renameLimit 만으로는 묶이지 않는다 - 정의 100 개면 diff 100 번이다. 메모가 맞거나 도는 읽기에 올라타면 세지 않는다.
	renameDiffsPerRequest = 8
)

// defaultTip 은 프로젝트 기본 브랜치 끝(refs/heads/<기본 브랜치>)의 전체 OID 다 - 정확히 그 ref 다(같은 이름의 태그를 안 읽는다).
func defaultTip(ctx context.Context, g GitReader, proj model.Project) (string, error) {
	return g.BranchTip(ctx, proj.DefaultBranch)
}

// treeFacts 는 저장소 repo 의 커밋 commit 나무 사실을 메모를 지나 읽는다. g 는 mode 의 git 자리를 잡는 리더(gitIn)다 - 메모가 맞으면
// 자리를 안 잡는다. 같은 키를 누가 읽는 중이면 그 읽기에 올라탄다(판정 자리 readNow 는 화면이 연 읽기에 안 올라탄다). 올라탄
// 기다림도 ctx 안이다 - 끝나면 ctx 오류(사유 코드 timeout)다. 돌려준 값은 부르는 쪽 몫의 사본이다.
func (s *Service) treeFacts(ctx context.Context, g GitReader, mode readMode, repo, commit string, paths []string) (model.TreeFacts, error) {
	q := slices.Clone(paths)
	slices.Sort(q)
	q = slices.Compact(q)
	return s.dc.trees.get(ctx, treeMemoKey(repo, commit, q), mode, s.now(), memoRead[model.TreeFacts]{
		read:  func(ctx context.Context) (model.TreeFacts, error) { return g.TreeFacts(ctx, commit, q) },
		keep:  func(f model.TreeFacts) (int64, bool) { return f.MemoBytes(), f.Immutable() && f.Commit == commit },
		clone: model.TreeFacts.Clone,
	})
}

// renamedPaths 는 저장소 repo 의 커밋 from → to 옮김 · 지움을 메모를 지나 읽는다. 새로 diff 를 띄울 때만 budget 을 하나 쓴다 - 다 썼으면
// git 을 안 부르고 diff_budget 이다(nil 예산은 다 쓴 것과 같다).
func (s *Service) renamedPaths(ctx context.Context, g GitReader, mode readMode, repo string, budget *diffBudget, from, to string) (model.Renames, error) {
	return s.dc.renames.get(ctx, memoKey(repo, from, to), mode, s.now(), memoRead[model.Renames]{
		admit: budget.take,
		read:  func(ctx context.Context) (model.Renames, error) { return g.RenamedPaths(ctx, from, to) },
		keep: func(r model.Renames) (int64, bool) {
			return r.MemoBytes(), r.Immutable() && r.From == from && r.To == to
		},
		clone: model.Renames.Clone,
	})
}

// diffBudget 은 요청 하나가 새로 띄울 수 있는 옮김 diff 의 남은 수다(동시에 써도 된다).
type diffBudget struct{ left atomic.Int64 }

// newDiffBudget 은 renameDiffsPerRequest 짜리 예산이다. 요청마다 하나 만든다.
func newDiffBudget() *diffBudget {
	b := &diffBudget{}
	b.left.Store(renameDiffsPerRequest)
	return b
}

// take 는 diff 하나를 띄울 몫을 쓴다. 다 썼으면 diff_budget 이다.
func (b *diffBudget) take() error {
	if b == nil || b.left.Add(-1) < 0 {
		return &model.TreeError{Code: model.TreeErrBudget, Err: fmt.Errorf("이 요청은 옮김 diff 를 %d 번까지 띄운다", renameDiffsPerRequest)}
	}
	return nil
}

// treeMemoKey 는 나무 사실의 메모 키다: 저장소 경로(Clean) · 커밋 · 정렬한 경로들의 지문. 경로는 길이를 앞에 붙여 이어 지문을 뜬다 -
// 구분자로 이으면 구분자가 든 경로 하나와 경로 둘이 같은 키가 된다.
func treeMemoKey(repo, commit string, sortedPaths []string) string {
	h := sha256.New()
	for _, p := range sortedPaths {
		h.Write([]byte(strconv.Itoa(len(p)) + ":" + p))
	}
	return memoKey(repo, commit, hex.EncodeToString(h.Sum(nil)))
}

// memoKey 는 저장소 경로(Clean)와 부분들을 길이를 붙여 이은 키다.
func memoKey(repo string, parts ...string) string {
	repo = filepath.Clean(repo)
	k := strconv.Itoa(len(repo)) + ":" + repo
	for _, p := range parts {
		k += "|" + strconv.Itoa(len(p)) + ":" + p
	}
	return k
}

// ─────────────────────────────────────────────────────────────────────────────
// immutableMemo - 불변 답의 기억(건수 · 바이트 상한, 같은 읽기 묶기)
// ─────────────────────────────────────────────────────────────────────────────

// immutableMemo 는 같은 키면 영원히 같은 답을 기억한다. 건수(maxEntries - 읽는 중인 칸까지 센다)와 바이트(maxBytes)를 둘 다 묶고,
// 넘으면 가장 오래 안 쓴 끝난 칸부터 버린다. 끝난 칸이 없어 자리를 못 만들면 그 읽기는 칸 없이 지나간다(기억 안 함). 한 칸이 혼자
// maxBytes 를 넘으면 기억하지 않는다. 같은 키를 누가 읽는 중이면 올라탄다.
type immutableMemo[V any] struct {
	maxEntries int
	maxBytes   int64

	mu      sync.Mutex
	entries map[string]*memoEntry[V]
	bytes   int64 // 기억한 칸의 바이트 합

	// waiting 은 시험 끼움 자리다: 도는 읽기를 기다리기 **시작할 때** 부른다(nil 이면 없음). 시간으로 맞추지 않는다.
	waiting func()
}

// memoEntry 는 키 하나의 칸이다. done 이 닫히기 전에는 읽는 중이다. 필드는 mu 아래에서 쓰고, done 이 닫힌 뒤에는 읽기만 한다.
type memoEntry[V any] struct {
	done  chan struct{}
	v     V
	err   error
	retry bool // 연 쪽의 요청이 끊겨 난 실패다 - 올라탄 쪽은 자기가 다시 읽는다
	kept  bool
	size  int64
	used  time.Time
	judge bool // 판정 자리(readNow)가 연 칸이다. 판정은 이런 칸에만 올라탄다
}

// memoRead 는 메모가 키 하나를 읽을 때 쓰는 함수들이다.
type memoRead[V any] struct {
	admit func() error                     // 새 읽기를 띄우기 직전에 부른다. 오류면 안 띄우고 그 오류다(nil 이면 늘 된다)
	read  func(context.Context) (V, error) // 지금 읽는다
	keep  func(V) (int64, bool)            // 성공한 답의 바이트와, 기억해도 되는 답인가
	clone func(V) V                        // 기억한 값을 부르는 쪽에 넘길 사본
}

func newImmutableMemo[V any](maxEntries int, maxBytes int64) *immutableMemo[V] {
	return &immutableMemo[V]{maxEntries: maxEntries, maxBytes: maxBytes, entries: map[string]*memoEntry[V]{}}
}

// get 은 키의 답을 낸다: 기억이 있으면 그것, 누가 읽는 중이면 그 읽기의 답, 아니면 자기가 읽는다.
//
//   - 판정 자리(readNow)는 화면 · 세션이 연 도는 읽기에 올라타지 않는다(그 읽기는 화면 자리가 비기를 기다리는 중일 수 있다). 자기
//     자리로 따로 읽고, 그 답은 기억하지 않는다(칸은 연 쪽이 쥐고 있다).
//   - 올라탄 쪽은 연 쪽의 답(실패 포함)을 함께 쓴다. 연 쪽의 요청이 끊겨 난 실패만은 자기가 다시 읽는다.
//   - 기다림은 ctx 안이다. ctx 가 먼저 끝나면 연 쪽은 그대로 두고 ctx 오류를 낸다.
func (m *immutableMemo[V]) get(ctx context.Context, key string, mode readMode, t time.Time, rd memoRead[V]) (V, error) {
	var zero V
	for {
		m.mu.Lock()
		e := m.entries[key]
		if e == nil {
			break // 아래에서 연다(mu 를 쥔 채)
		}
		e.used = t
		if settled(e.done) { // 끝난 칸은 기억한 칸뿐이다(기억 못 한 칸은 끝날 때 지운다)
			v := rd.clone(e.v)
			m.mu.Unlock()
			return v, nil
		}
		if mode == readNow && !e.judge {
			m.mu.Unlock()
			return m.readAlone(ctx, rd)
		}
		m.mu.Unlock()
		if m.waiting != nil {
			m.waiting()
		}
		select {
		case <-e.done:
		case <-ctx.Done():
			return zero, ctx.Err()
		}
		if e.retry {
			continue
		}
		return rd.clone(e.v), e.err
	}
	if rd.admit != nil {
		if err := rd.admit(); err != nil {
			m.mu.Unlock()
			return zero, err
		}
	}
	if !m.makeRoomLocked() {
		// 칸이 다 읽는 중이라 버릴 끝난 칸이 없다 - 칸을 안 열고 읽는다(기억하지 않고, 남이 올라타지도 않는다). 열면 건수 상한을 넘는다.
		m.mu.Unlock()
		return rd.read(ctx)
	}
	e := &memoEntry[V]{done: make(chan struct{}), used: t, judge: mode == readNow}
	m.entries[key] = e
	m.mu.Unlock()

	read := false
	defer func() {
		if read {
			return
		}
		// read 가 panic 으로 빠졌다 - 칸을 비우고 올라탄 쪽은 다시 읽게 한다(안 그러면 그 키를 묻는 요청이 모두 ctx 끝까지 선다).
		m.mu.Lock()
		e.retry = true
		if m.entries[key] == e {
			delete(m.entries, key)
		}
		close(e.done)
		m.mu.Unlock()
	}()
	v, err := rd.read(ctx)
	read = true

	m.mu.Lock()
	e.v, e.err = v, err
	e.retry = err != nil && ctx.Err() != nil
	if err == nil {
		if size, ok := rd.keep(v); ok && size <= m.maxBytes {
			e.kept, e.size = true, size
			m.bytes += size
			m.shrinkLocked(e)
		}
	}
	if !e.kept && m.entries[key] == e {
		delete(m.entries, key)
	}
	close(e.done)
	m.mu.Unlock()
	return rd.clone(v), err
}

// readAlone 은 칸 없이 지금 읽는다(기억하지 않는다).
func (m *immutableMemo[V]) readAlone(ctx context.Context, rd memoRead[V]) (V, error) {
	if rd.admit != nil {
		if err := rd.admit(); err != nil {
			var zero V
			return zero, err
		}
	}
	return rd.read(ctx)
}

// makeRoomLocked 는 새 칸 하나가 들어갈 자리를 건수 상한 안에 만든다(가장 오래 안 쓴 끝난 칸부터 버린다). 읽는 중인 칸도 건수에 든다 -
// 그 칸은 못 버리므로 끝난 칸을 다 버려도 자리가 없으면 false 다(부르는 쪽은 칸 없이 읽는다). mu 를 쥐고 부른다.
func (m *immutableMemo[V]) makeRoomLocked() bool {
	for _, k := range m.settledByAgeLocked(nil) {
		if len(m.entries) < m.maxEntries {
			break
		}
		m.dropLocked(k)
	}
	return len(m.entries) < m.maxEntries
}

// shrinkLocked 는 바이트 합이 상한 안으로 들 때까지 가장 오래 안 쓴 끝난 칸부터 버린다(방금 넣은 keep 은 남긴다 - 혼자서는 상한
// 안이다). mu 를 쥐고 부른다.
func (m *immutableMemo[V]) shrinkLocked(keep *memoEntry[V]) {
	if m.bytes <= m.maxBytes {
		return
	}
	for _, k := range m.settledByAgeLocked(keep) {
		if m.bytes <= m.maxBytes {
			return
		}
		m.dropLocked(k)
	}
}

// settledByAgeLocked 는 끝난 칸(except 는 빼고)의 키를 오래 안 쓴 것부터 낸다. 동률은 키 순이다(맵 순회에 기대지 않는다).
func (m *immutableMemo[V]) settledByAgeLocked(except *memoEntry[V]) []string {
	var keys []string
	for k, e := range m.entries {
		if e != except && settled(e.done) {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := m.entries[keys[i]].used, m.entries[keys[j]].used
		if !a.Equal(b) {
			return a.Before(b)
		}
		return keys[i] < keys[j]
	})
	return keys
}

// dropLocked 는 끝난 칸 하나를 버린다. mu 를 쥐고 부른다.
func (m *immutableMemo[V]) dropLocked(k string) {
	if e := m.entries[k]; e != nil {
		m.bytes -= e.size
		delete(m.entries, k)
	}
}

// evictIdle 은 memoIdle 넘게 아무도 안 쓴 끝난 칸을 버린다(도는 읽기는 안 건드린다).
func (m *immutableMemo[V]) evictIdle(t time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, e := range m.entries {
		if settled(e.done) && t.Sub(e.used) > memoIdle {
			m.dropLocked(k)
		}
	}
}
