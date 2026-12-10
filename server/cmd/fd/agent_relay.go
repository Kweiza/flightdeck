package main

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/observe"
)

// 훅 → fd agent 관측 넘기기의 파일 I/O(판정은 observe/relay.go). 자리는 <상태>/agent/relay/{beat,wake}/ 이고, 모든 열기 · 읽기 · 쓰기는
// agent 상태 폴더의 잰 핸들 helper(privDir - 심볼릭 · 남의 uid 거절, 넓으면 0700 으로 좁힘, 파일은 readOpened 로 정규 · 내 uid · 남에게
// 안 열림 · 상한)를 지난다. 훅의 읽기는 만들지 않는 열기(openPrivDirExisting)라 agent 가 없는 상태 폴더에 아무것도 만들지 않는다.

const (
	relayDirName = "relay"
	beatDirName  = "beat"
	wakeDirName  = "wake"
)

// agentRelay 는 서버 agent 가 띄울 때 연 넘기기 폴더 둘이다(맥박은 쓰고, 깨움은 읽는다). parent 는 agent 상태 폴더 핸들이다(runner 가
// 쥐고 닫는다 - 폴더가 갈렸을 때 다시 열 자리).
type agentRelay struct {
	parent     *privDir
	beat, wake *privDir
}

// openAgentRelay 는 agent 폴더 핸들 아래 relay/beat · relay/wake 를 재고(없으면 만들고) 연다.
func openAgentRelay(agentDir *privDir) (*agentRelay, error) {
	beat, err := agentDir.sub(relayDirName, beatDirName)
	if err != nil {
		return nil, err
	}
	wake, err := agentDir.sub(relayDirName, wakeDirName)
	if err != nil {
		beat.close()
		return nil, err
	}
	return &agentRelay{parent: agentDir, beat: beat, wake: wake}, nil
}

// reopenIfMoved 는 *d 가 연 폴더와 그 경로의 지금 폴더가 같은가를 재고(장치 · inode), 다르면 같은 잼으로 다시 연다. 다시 열었으면 참이다.
// 훅은 쓸 때마다 경로를 새로 열므로, 실행 중 폴더가 같은 사용자의 다른 0700 폴더로 바뀌면 agent 가 옛 핸들만 보며 깨움을 영영 못 읽는다.
func (r *agentRelay) reopenIfMoved(d **privDir, sub string) bool {
	held, err := (*d).f.Stat()
	if err != nil {
		return false
	}
	if cur, err := os.Lstat((*d).path); err == nil && os.SameFile(held, cur) {
		return false
	}
	next, err := r.parent.sub(relayDirName, sub)
	if err != nil {
		return false
	}
	(*d).close()
	*d = next
	return true
}

// refreshWake · refreshBeat 는 깨움 · 맥박 폴더를 재고 갈렸으면 다시 연다(각각 관측 루프 · 맥박 writer 하나만 부른다).
func (r *agentRelay) refreshWake() bool { return r.reopenIfMoved(&r.wake, wakeDirName) }
func (r *agentRelay) refreshBeat() bool { return r.reopenIfMoved(&r.beat, beatDirName) }

func (r *agentRelay) close() {
	if r != nil {
		r.beat.close()
		r.wake.close()
	}
}

// writeBeat 는 맥박 하나를 원자 교체로 쓴다.
func (r *agentRelay) writeBeat(b observe.AgentBeat) error {
	raw, err := json.Marshal(b)
	if err != nil {
		return err
	}
	return r.beat.writeAtomic(observe.BeatName(b.Dest, b.Server), raw)
}

// removeBeat 는 그 서버 agent 의 맥박을 지운다(없으면 그대로).
func (r *agentRelay) removeBeat(dest, server string) error {
	return r.beat.remove(observe.BeatName(dest, server))
}

// wakeStamp 는 깨움 폴더의 수정 시각이다(그 안의 파일이 바뀌면 rename 이 폴더 시각을 바꾼다 - 1초마다 이것만 본다).
func (r *agentRelay) wakeStamp() time.Time {
	fi, err := r.wake.f.Stat()
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}

// readWakes 는 목적지 dest 의 깨움 전부다(저장소 열쇠 → 시각). 못 읽은 파일(꼴 · 권한 · 심볼릭)은 건너뛴다. 폴더를 못 읽으면 오류다 - 부르는
// 쪽은 그 스캔을 처리한 것으로 치지 않는다.
func (r *agentRelay) readWakes(dest string) (map[string]time.Time, error) {
	names, err := r.wake.names()
	if err != nil {
		return nil, err
	}
	out := map[string]time.Time{}
	for _, n := range names {
		k, ok := observe.WakeKey(dest, n)
		if !ok {
			continue
		}
		if w, ok := readWakeIn(r.wake, n); ok {
			out[k] = w.At
		}
	}
	return out, nil
}

func readWakeIn(d *privDir, name string) (observe.Wake, bool) {
	raw, err := d.read(name, observe.WakeBytesMax)
	if err != nil {
		return observe.Wake{}, false
	}
	var w observe.Wake
	if json.Unmarshal(raw, &w) != nil || w.Schema != observe.BeatSchema {
		return observe.Wake{}, false
	}
	return w, true
}

// openRelayExisting 은 상태 폴더 root 의 relay/<sub> 를 만들지 않고 연다(훅 · 진단의 읽기 길).
func openRelayExisting(root, sub string) (*privDir, error) {
	return openPrivDirExisting(root, agentDirName, relayDirName, sub)
}

// readBeat 는 상태 폴더 root 에서 (목적지, 서버) 의 맥박을 읽는다. 폴더 · 파일이 없거나 잼(심볼릭 · 남의 uid · 남에게 열림 · 상한 ·
// 꼴)을 못 지나면 ok 가 거짓이다 - 「맥박 없음」(자식 갈래)이다.
func readBeat(root, dest, server string) (observe.AgentBeat, bool) {
	d, err := openRelayExisting(root, beatDirName)
	if err != nil {
		return observe.AgentBeat{}, false
	}
	defer d.close()
	return readBeatIn(d, observe.BeatName(dest, server))
}

func readBeatIn(d *privDir, name string) (observe.AgentBeat, bool) {
	raw, err := d.read(name, observe.BeatBytesMax)
	if err != nil {
		return observe.AgentBeat{}, false
	}
	var b observe.AgentBeat
	if json.Unmarshal(raw, &b) != nil {
		return observe.AgentBeat{}, false
	}
	return b, true
}

// readBeats 는 상태 폴더 root 의 맥박 전부다(진단 - doctor · observe --status). 못 읽은 것은 건너뛴다.
func readBeats(root string) []observe.AgentBeat {
	d, err := openRelayExisting(root, beatDirName)
	if err != nil {
		return nil
	}
	defer d.close()
	names, err := d.names()
	if err != nil {
		return nil
	}
	var out []observe.AgentBeat
	for _, n := range names {
		if !strings.HasSuffix(n, ".json") || strings.HasPrefix(n, ".") {
			continue
		}
		if b, ok := readBeatIn(d, n); ok {
			out = append(out, b)
		}
	}
	return out
}

// writeWake 는 상태 폴더 root 에 대상 t 의 깨움을 쓴다(그 저장소의 파일 하나를 원자 교체 - 잠금 없음). 깨움 폴더가 없으면(agent 가 만든
// 적 없음) 만들지 않고 오류다 - 부르는 쪽이 자식 갈래로 간다.
func writeWake(root string, t observe.Target, now time.Time) error {
	d, err := openRelayExisting(root, wakeDirName)
	if err != nil {
		return err
	}
	defer d.close()
	raw, err := json.Marshal(observe.Wake{Schema: observe.BeatSchema, At: now})
	if err != nil {
		return err
	}
	return d.writeAtomic(observe.WakeName(t.Dest, observe.RepoKey(t.CommonDir)), raw)
}

// beatRepos 는 맥박에 실을 저장소 열쇠다(정렬 · 상한).
func beatRepos(keys []string) []string {
	out := slices.Clone(keys)
	slices.Sort(out)
	if len(out) > observe.BeatReposMax {
		out = out[:observe.BeatReposMax]
	}
	if out == nil {
		out = []string{}
	}
	return out
}
