package observe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 송신 인코더. model.ObservationPut 은 서버의 **받는** 꼴이다 - 그 model.Field 의 MarshalJSON 은 누락을 null 로 내고 부모 구조체에 생략이
// 없어, 그것으로 직렬화하면 「안 실음」이 `"tree":null` 이 되어 400 이다. 그래서 송신 꼴은 이 파일의 구조체다: 생략할 수 있는 칸은 포인터 +
// omitempty, 꼭 있어야 하는 배열(worktrees · top · 축 paths)은 nil 이어도 [] 로 낸다.

type wireBody struct {
	Project         string         `json:"project"`
	RepoFingerprint []string       `json:"repo_fingerprint"`
	ObservedAt      string         `json:"observed_at"`
	Trigger         string         `json:"trigger"`
	DefaultBranch   wireBranch     `json:"default_branch"`
	Worktrees       []wireWorktree `json:"worktrees"`
	Answers         *wireAnswers   `json:"answers,omitempty"`
}

type wireBranch struct {
	Name      string    `json:"name"`
	LocalSHA  *string   `json:"local_sha,omitempty"`
	Remote    *string   `json:"remote,omitempty"`
	RemoteSHA *string   `json:"remote_sha,omitempty"`
	FetchedAt *string   `json:"fetched_at,omitempty"`
	Tree      *wireTree `json:"tree,omitempty"`
}

type wireWorktree struct {
	Path        string            `json:"path"`
	IsMain      bool              `json:"is_main"`
	Detached    bool              `json:"detached"`
	Locked      bool              `json:"locked"`
	Prunable    bool              `json:"prunable"`
	HeadSHA     *string           `json:"head_sha,omitempty"`
	Branch      *string           `json:"branch,omitempty"`
	ForkSHA     *string           `json:"fork_sha,omitempty"`
	Ahead       *int64            `json:"ahead,omitempty"`
	Changed     *wireAxis         `json:"changed,omitempty"`
	Uncommitted *wireAxis         `json:"uncommitted,omitempty"`
	Tree        *wireTree         `json:"tree,omitempty"`
	Errors      map[string]string `json:"errors,omitempty"`
}

type wireAxis struct {
	Paths     []string                  `json:"paths"`
	Delta     map[string]model.ObsDelta `json:"delta,omitempty"`
	Truncated bool                      `json:"truncated,omitempty"`
}

type wireTree struct {
	Commit       string          `json:"commit"`
	Top          []string        `json:"top"`
	TopTruncated bool            `json:"top_truncated,omitempty"`
	Present      map[string]bool `json:"present,omitempty"`
}

type wireAnswers struct {
	Ancestry []model.ObsAncestryAnswer `json:"ancestry,omitempty"`
	Files    []wireFile                `json:"files,omitempty"`
}

type wireFile struct {
	Commit     string  `json:"commit"`
	Path       string  `json:"path"`
	ContentB64 *string `json:"content_b64,omitempty"`
	Error      *string `json:"error,omitempty"`
}

// SkipError 는 이 스냅숏을 보내지 않는 까닭이다(부분을 보내면 서버가 빠진 것을 지운다).
type SkipError struct{ Skip Skip }

func (e *SkipError) Error() string { return "관측 안 보냄: " + string(e.Skip) }

// BugError 는 인코더가 낸 최종 바이트가 서버의 해석 · 꼴 검사를 못 지난 것이다 - 보내지 않는다(인코더의 결함이다).
type BugError struct{ Err error }

func (e *BugError) Error() string { return "관측 인코딩 결함: " + e.Err.Error() }
func (e *BugError) Unwrap() error { return e.Err }

// Encoded 는 seq · age_ms 를 뺀 송신 본문이다. 최종 바이트는 Final 이 숫자 둘만 앞에 붙여 짓는다 - 검사한 바이트와 보내는 바이트의
// 차이는 그 두 숫자의 자릿수뿐이다.
type Encoded struct {
	tail      []byte // `"project":…}` - 미리 인코딩한 나머지
	Worktrees int
}

// 최종 꼴의 크기 · 검사는 가장 긴 숫자를 박아 잰다.
const (
	maxAgeDigits = model.ObsAgeMSMax
	maxSeq       = math.MaxInt64
)

// Final 은 보낼 최종 바이트다: `{"age_ms":<age>,"seq":<seq>,` + 꼬리.
func (e Encoded) Final(ageMS, seq int64) []byte {
	b := make([]byte, 0, len(e.tail)+48)
	b = append(b, `{"age_ms":`...)
	b = strconv.AppendInt(b, ageMS, 10)
	b = append(b, `,"seq":`...)
	b = strconv.AppendInt(b, seq, 10)
	b = append(b, ',')
	return append(b, e.tail...)
}

// Check 는 최종 꼴을 서버와 같은 엄격 해석 · 꼴 검사로 잰다. 순수 함수다.
func Check(body []byte) error {
	if len(body) > model.ObsBodyMax {
		return fmt.Errorf("본문 %d 바이트가 상한을 넘었다", len(body))
	}
	put, err := judge.DecodeObservation(body)
	if err != nil {
		return err
	}
	_, err = judge.CheckObservation(put)
	return err
}

// EncodeInput 은 인코딩의 재료다.
type EncodeInput struct {
	Target  Target
	Trigger string
	Facts   RepoFacts
}

// Encode 는 채집을 송신 꼴로 옮긴다. 순수 함수다. 축 규칙(경로 꼴 · 정렬 · 5,000 자르기 · delta ⊆ paths), 최상위 규칙(gitlink · Lossy ·
// 꼴 밖 이름 빼기, 200 자르기), 8 MiB 내림을 건 뒤 최종 꼴(가장 긴 숫자를 박은)을 서버와 같은 해석 · 꼴 검사로 잰다. 보내지 말아야 하면
// *SkipError, 검사가 실패하면 *BugError, ctx 가 끝나면 그 오류다(내림 되풀이마다 본문 전체를 다시 직렬화하므로 채집 기한 안에서만 돈다).
func Encode(ctx context.Context, in EncodeInput) (Encoded, error) {
	f := in.Facts
	if len(f.Worktrees) > model.ObsWorktreesMax {
		return Encoded{}, &SkipError{SkipTooManyWorktrees}
	}
	if len(f.Fingerprint) == 0 {
		return Encoded{}, &SkipError{SkipNoFingerprint}
	}
	body := wireBody{Project: in.Target.Project, RepoFingerprint: sortedFingerprint(f.Fingerprint),
		ObservedAt: f.At.Wall.UTC().Format(time.RFC3339Nano), Trigger: in.Trigger, Worktrees: []wireWorktree{}}
	body.DefaultBranch = encodeBranch(f)
	for _, w := range f.Worktrees {
		if !utf8.ValidString(w.Path) || !judge.ObsDevicePath(w.Path) {
			return Encoded{}, &SkipError{SkipWorktreePath}
		}
		body.Worktrees = append(body.Worktrees, encodeWorktree(w))
	}
	if len(f.Answers.Ancestry) > 0 || len(f.Answers.Files) > 0 {
		a := &wireAnswers{Ancestry: f.Answers.Ancestry}
		for _, x := range f.Answers.Files {
			a.Files = append(a.Files, wireFile(x))
		}
		body.Answers = a
	}
	for {
		if err := ctx.Err(); err != nil {
			return Encoded{}, err
		}
		tail := marshal(body)
		e := Encoded{tail: tail[1:], Worktrees: len(body.Worktrees)}
		final := e.Final(maxAgeDigits, maxSeq)
		if len(final) > model.ObsBodyMax {
			if !demoteLargestAxis(body.Worktrees) {
				return Encoded{}, &BugError{errors.New("축을 다 내려도 본문이 상한을 넘는다")}
			}
			continue
		}
		if err := Check(final); err != nil {
			return Encoded{}, &BugError{err}
		}
		return e, nil
	}
}

func sortedFingerprint(fp []string) []string {
	out := slices.Clone(fp)
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) > model.ObsFingerprintsMax {
		out = out[:model.ObsFingerprintsMax]
	}
	return out
}

func strp(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func encodeBranch(f RepoFacts) wireBranch {
	b := wireBranch{Name: f.Branch, LocalSHA: shaOrNil(f.LocalSHA)}
	if r := f.Remote; ProvenRemote(r) {
		at := r.FetchedAt.UTC().Format(time.RFC3339Nano)
		b.Remote, b.RemoteSHA, b.FetchedAt = &r.Remote, &r.SHA, &at
	}
	if f.DefaultTree != nil && f.DefaultTree.Err == "" {
		b.Tree = encodeTree(*f.DefaultTree)
	}
	return b
}

func shaOrNil(s string) *string {
	if !judge.ObsIsSHA(s) {
		return nil
	}
	return &s
}

func encodeWorktree(w WorktreeFacts) wireWorktree {
	out := wireWorktree{Path: w.Path, IsMain: w.IsMain, Detached: w.Detached, Locked: w.Locked, Prunable: w.Prunable,
		HeadSHA: shaOrNil(w.Head), ForkSHA: shaOrNil(w.Fork), Ahead: w.Ahead}
	if w.Branch != "" && utf8.ValidString(w.Branch) && judge.ObsRefName(w.Branch) {
		out.Branch = strp(w.Branch)
	}
	errs := map[string]string{}
	for k, v := range w.Errors {
		if slices.Contains(judge.ObsAxisNames, k) && v != "" {
			errs[k] = v
		}
	}
	for _, ax := range []struct {
		name string
		read *AxisRead
		dst  **wireAxis
	}{{"changed", w.Changed, &out.Changed}, {"uncommitted", w.Uncommitted, &out.Uncommitted}} {
		if _, failed := errs[ax.name]; failed {
			continue
		}
		switch {
		case ax.read == nil:
			errs[ax.name] = ErrGitFailed // 읽지 않은 축은 「빈 성공」이 아니다
		case ax.read.Err != "":
			errs[ax.name] = ax.read.Err
		default:
			a, ok := encodeAxis(*ax.read)
			if !ok {
				errs[ax.name] = ErrUnrepPath
				continue
			}
			*ax.dst = a
		}
	}
	if _, failed := errs["tree"]; !failed && w.Tree != nil {
		if w.Tree.Err != "" {
			errs["tree"] = w.Tree.Err
		} else {
			out.Tree = encodeTree(*w.Tree)
		}
	}
	if len(errs) > 0 {
		out.Errors = errs
	}
	return out
}

// encodeAxis 는 경로 축 하나를 옮긴다. 경로 하나라도 UTF-8 이 아니거나 서버의 꼴(judge.ObsRelPath)을 못 지나면 축 전체가 실패다(ok
// 거짓) - 치환 문자로 바꾸면 서로 다른 원바이트 이름이 같은 글이 되어 「완전한 다른 집합」이 서버에 남는다.
func encodeAxis(r AxisRead) (*wireAxis, bool) {
	paths := make([]string, 0, len(r.Paths))
	for _, p := range r.Paths {
		if !utf8.ValidString(p) || !judge.ObsRelPath(p) {
			return nil, false
		}
		paths = append(paths, p)
	}
	slices.Sort(paths)
	paths = slices.Compact(paths)
	a := &wireAxis{Paths: paths}
	if len(paths) > model.ObsAxisPathsMax {
		a.Paths, a.Truncated = paths[:model.ObsAxisPathsMax], true
	}
	for _, p := range a.Paths {
		if d, ok := r.Delta[p]; ok {
			if a.Delta == nil {
				a.Delta = map[string]model.ObsDelta{}
			}
			a.Delta[p] = model.ObsDelta{Add: int64(max(d.Added, 0)), Del: int64(max(d.Removed, 0))}
		}
	}
	return a, true
}

// encodeTree 는 나무 사실을 옮긴다. gitlink 는 빼고(새 최상위 판정 밖), Lossy 이거나 꼴을 못 지나는 이름은 빼고 top_truncated 를 단다
// (치환 이름을 정체로 쓰지 않는다), 앞 200 개를 넘으면 자른다. present 는 물은 범위 경로 가운데 답이 있는 것만(없으면 미확인).
func encodeTree(r TreeRead) *wireTree {
	if !judge.ObsIsSHA(r.Facts.Commit) {
		return nil
	}
	t := &wireTree{Commit: r.Facts.Commit, Top: []string{}, TopTruncated: r.Facts.TopTruncated}
	for _, n := range r.Facts.Top {
		switch {
		case n.Gitlink:
		case n.Lossy || !utf8.ValidString(n.Name) || !judge.ObsTopName(n.Name):
			t.TopTruncated = true
		case len(t.Top) >= model.ObsTopMax:
			t.TopTruncated = true
		default:
			t.Top = append(t.Top, n.Name)
		}
	}
	for _, p := range r.Asked {
		v, ok := r.Facts.Present[p]
		if !ok || !utf8.ValidString(p) || !judge.ObsRelPath(p) || len(t.Present) >= model.ObsPresentMax {
			continue
		}
		if t.Present == nil {
			t.Present = map[string]bool{}
		}
		t.Present[p] = v
	}
	return t
}

// demoteLargestAxis 는 경로 수가 가장 많은 축 하나를 errors.<축> = body_too_large 로 내린다(동률: 워크트리 경로, 축 이름 순). 내릴 축이
// 없으면 거짓이다.
func demoteLargestAxis(ws []wireWorktree) bool {
	bi, bname, bn := -1, "", -1
	for i := range ws {
		for _, ax := range []struct {
			name string
			a    *wireAxis
		}{{"changed", ws[i].Changed}, {"uncommitted", ws[i].Uncommitted}} {
			if ax.a == nil {
				continue
			}
			n := len(ax.a.Paths)
			better := n > bn || (n == bn && (ws[i].Path < ws[bi].Path || (ws[i].Path == ws[bi].Path && ax.name < bname)))
			if better {
				bi, bname, bn = i, ax.name, n
			}
		}
	}
	if bi < 0 {
		return false
	}
	w := &ws[bi]
	if bname == "changed" {
		w.Changed = nil
	} else {
		w.Uncommitted = nil
	}
	if w.Errors == nil {
		w.Errors = map[string]string{}
	}
	w.Errors[bname] = ErrBodyTooLarge
	return true
}

// decodeResult 는 200 본문을 푼다(모르는 칸은 버린다 - 새 서버가 칸을 더해도 옛 기기가 깨지지 않게).
func decodeResult(body []byte) (model.ObservationResult, bool) {
	var r model.ObservationResult
	return r, json.Unmarshal(body, &r) == nil
}
