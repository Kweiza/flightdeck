package observe

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

func baseFacts() RepoFacts {
	return RepoFacts{
		At: Stamp{Wall: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)}, Branch: "main", LocalSHA: sha(1), Fingerprint: []string{sha(100)},
		Worktrees: []WorktreeFacts{
			{Path: "/w/main", IsMain: true, Head: sha(1), Fork: sha(1), Changed: &AxisRead{Paths: []string{}},
				Uncommitted: &AxisRead{Paths: []string{"a.go"}}},
			{Path: "/w/x", Head: sha(2), Branch: "x", Errors: map[string]string{"changed": ErrGitFailed}, Uncommitted: &AxisRead{}},
		},
	}
}

func mustEncode(t *testing.T, f RepoFacts) Encoded {
	t.Helper()
	e, err := Encode(context.Background(), EncodeInput{Target: testTarget(), Trigger: "cmd:observe", Facts: f})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	return e
}

// 실제 전송 바이트(숫자를 박은 최종 꼴)가 서버의 해석 · 꼴 검사를 지나고, 생략한 칸이 null 로 나가지 않는다: 첫 관측(나무 모름) · 빈
// 나무 · 실패한 축 · 답 없음.
func TestSentBytesPassTheServerDecodeAndCheck(t *testing.T) {
	empty := baseFacts()
	empty.DefaultTree = &TreeRead{Facts: model.TreeFacts{Commit: sha(1), Top: nil}}
	empty.Worktrees[0].Tree = &TreeRead{Facts: model.TreeFacts{Commit: sha(1)}}
	prunable := baseFacts()
	prunable.Worktrees = append(prunable.Worktrees, WorktreeFacts{Path: "/w/gone", Prunable: true,
		Errors: map[string]string{"changed": ErrPrunable, "uncommitted": ErrPrunable, "tree": ErrPrunable}})
	for name, f := range map[string]RepoFacts{"첫 관측": baseFacts(), "빈 나무": empty, "prunable": prunable} {
		e := mustEncode(t, f)
		for _, nums := range [][2]int64{{0, 1}, {412, 1733043600000}, {5000, 1<<63 - 1}} {
			body := e.Final(nums[0], nums[1])
			if err := Check(body); err != nil {
				t.Fatalf("%s %v: %v", name, nums, err)
			}
			if bytes.Contains(body, []byte("null")) {
				t.Fatalf("%s: 생략이 null 로 나갔다 %s", name, body)
			}
		}
	}
	body := string(mustEncode(t, empty).Final(1, 1))
	if !strings.Contains(body, `"top":[]`) {
		t.Fatalf("빈 나무의 top 이 [] 가 아니다 %s", body)
	}
	body = string(mustEncode(t, baseFacts()).Final(1, 1))
	for _, absent := range []string{`"tree"`, `"answers"`, `"remote_sha"`} {
		if strings.Contains(body, absent) {
			t.Errorf("안 실을 칸 %s 이 있다", absent)
		}
	}
	if !strings.Contains(body, `"errors":{"changed":"git_failed"}`) || !strings.Contains(body, `"uncommitted":{"paths":[]}`) {
		t.Errorf("축 · errors 꼴 %s", body)
	}
}

// 퍼즈: 무작위 채집이 Encode 를 지나면 최종 바이트는 서버 검사를 늘 지나고, 못 지나면 사유가 정해진 목록 안이다(결함 0).
func TestEncodeFuzzNeverEmitsWhatTheServerRefuses(t *testing.T) {
	rnd := rand.New(rand.NewPCG(1, 2))
	pick := func(xs ...string) string { return xs[rnd.IntN(len(xs))] }
	name := func() string {
		switch rnd.IntN(8) {
		case 0:
			return "a\xff"
		case 1:
			return "x\x01y"
		case 2:
			return strings.Repeat("d", 4097)
		case 3:
			return "../up"
		case 4:
			return "dir/" + pick("a", "b", "한글")
		}
		return fmt.Sprintf("f%d", rnd.IntN(50))
	}
	allowed := []Skip{SkipWorktreePath, SkipTooManyWorktrees, SkipNoFingerprint}
	for i := range 400 {
		f := baseFacts()
		f.Worktrees = nil
		for j := range rnd.IntN(4) {
			w := WorktreeFacts{Path: pick("/w/", "/w/한/", "/w/\xfe", "rel/") + fmt.Sprint(j), Head: pick(sha(j), "", "zz"), Branch: pick("", "x", "a\xff")}
			n := []int{0, 3, 5001}[rnd.IntN(3)]
			ax := &AxisRead{}
			for k := range n {
				if rnd.IntN(200) == 0 {
					ax.Paths = append(ax.Paths, name())
				} else {
					ax.Paths = append(ax.Paths, fmt.Sprintf("p/%d", k))
				}
			}
			w.Uncommitted = ax
			if rnd.IntN(2) == 0 {
				w.Changed = &AxisRead{Paths: []string{name(), name()}}
			}
			top := []model.TreeName{}
			for k := range []int{0, 2, 201}[rnd.IntN(3)] {
				top = append(top, model.TreeName{Name: fmt.Sprint("t", k), Lossy: rnd.IntN(20) == 0, Gitlink: rnd.IntN(20) == 0})
			}
			w.Tree = &TreeRead{Facts: model.TreeFacts{Commit: sha(5), Top: top, Present: map[string]bool{"web": true, name(): false}},
				Asked: []string{"web", name()}}
			f.Worktrees = append(f.Worktrees, w)
		}
		e, err := Encode(context.Background(), EncodeInput{Target: testTarget(), Trigger: "hook:post-tool", Facts: f})
		var se *SkipError
		switch {
		case err == nil:
			if cerr := Check(e.Final(int64(rnd.IntN(5001)), rnd.Int64N(1<<62)+1)); cerr != nil {
				t.Fatalf("#%d: 지난 인코딩이 서버 검사에 걸린다 %v", i, cerr)
			}
		case errors.As(err, &se) && slices.Contains(allowed, se.Skip):
		default:
			t.Fatalf("#%d: 정해진 목록 밖의 실패 %v", i, err)
		}
	}
}

// 8 MiB 경계: 최종 꼴(age 4자리 · seq 19자리)이 상한 −1 · 상한이면 그대로, +1 이면 가장 큰 축을 body_too_large 로 내린다.
func TestEightMiBBoundaryIsMeasuredOnTheFinalShape(t *testing.T) {
	const n = 3000
	build := func(pad int) RepoFacts {
		f := baseFacts()
		paths := make([]string, n)
		for i := range paths {
			paths[i] = fmt.Sprintf("p%05d/%s", i, strings.Repeat("x", 2785))
			if i < pad { // 덧댐을 경로마다 한 바이트씩 - 정렬 · 경로 상한이 안 바뀐다
				paths[i] += "y"
			}
		}
		f.Worktrees[0].Uncommitted = &AxisRead{Paths: paths}
		return f
	}
	size := func(f RepoFacts) int {
		e := mustEncode(t, f)
		return len(e.Final(maxAgeDigits, maxSeq))
	}
	base := size(build(0))
	if base >= model.ObsBodyMax || base < model.ObsBodyMax-n+2 {
		t.Fatalf("고정물 크기 %d 가 경계 가까이가 아니다", base)
	}
	for _, d := range []int{-1, 0, 1} {
		pad := model.ObsBodyMax + d - base
		f := build(pad)
		e := mustEncode(t, f)
		final := e.Final(maxAgeDigits, maxSeq)
		demoted := bytes.Contains(final, []byte(`"uncommitted":"body_too_large"`))
		if want := d > 0; demoted != want {
			t.Fatalf("상한%+d: 내림 %v", d, demoted)
		}
		if !demoted && len(final) != model.ObsBodyMax+d {
			t.Fatalf("상한%+d: 최종 꼴 %d 바이트", d, len(final))
		}
		if err := Check(final); err != nil {
			t.Fatalf("상한%+d: %v", d, err)
		}
	}
}

// UTF-8: 원바이트가 다른 두 경로는 치환되면 같은 글이다 - 그 축을 errors 로 내리고 집합을 싣지 않는다. 비 UTF-8 워크트리 경로는
// 스냅숏 전체를 안 보낸다. Lossy 최상위 이름은 빼고 top_truncated.
func TestNonUTF8NamesAreNeverSentAsIdentity(t *testing.T) {
	f := baseFacts()
	f.Worktrees[0].Uncommitted = &AxisRead{Paths: []string{"a\xff", "a\xfe"}}
	f.Worktrees[0].Tree = &TreeRead{Facts: model.TreeFacts{Commit: sha(1), Top: []model.TreeName{{Name: "ok"}, {Name: "�", Lossy: true}, {Name: "sub", Gitlink: true}}}}
	put, err := judge.DecodeObservation(mustEncode(t, f).Final(1, 1))
	if err != nil {
		t.Fatal(err)
	}
	w := put.Worktrees.V[0]
	if w.Uncommitted.Set || w.Errors["uncommitted"] != ErrUnrepPath {
		t.Fatalf("비 UTF-8 축 %+v %v", w.Uncommitted, w.Errors)
	}
	if fmt.Sprint(w.Tree.V.Top.V) != "[ok]" || !w.Tree.V.TopTruncated {
		t.Fatalf("최상위 %v %v", w.Tree.V.Top.V, w.Tree.V.TopTruncated)
	}
	bad := baseFacts()
	bad.Worktrees[1].Path = "/w/\xff"
	var se *SkipError
	if _, err := Encode(context.Background(), EncodeInput{Target: testTarget(), Trigger: "cmd:observe", Facts: bad}); !errors.As(err, &se) || se.Skip != SkipWorktreePath {
		t.Fatalf("비 UTF-8 워크트리 경로 %v", err)
	}
}

// 원격 끝은 셋(원격 · 끝 · 시각)이 다 있을 때만 싣는다.
func TestRemoteTripleTravelsTogether(t *testing.T) {
	f := baseFacts()
	f.Remote = &gitreader.RemoteTip{Remote: "origin", SHA: sha(9), FetchedAt: time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)}
	body := string(mustEncode(t, f).Final(1, 1))
	if !strings.Contains(body, `"remote":"origin","remote_sha":"`+sha(9)+`","fetched_at":"2026-12-01T08:00:00Z"`) {
		t.Fatalf("원격 셋 %s", body)
	}
	f.Remote.FetchedAt = time.Time{}
	if body := string(mustEncode(t, f).Final(1, 1)); strings.Contains(body, "remote") {
		t.Fatalf("시각 없는 원격이 실렸다 %s", body)
	}
}
