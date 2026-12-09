package judge

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"time"
)

// 기기 관측 적재(증분 033)의 순수 규칙: 세대 · 번호 판정, 경로 · 내용 지문, 워크트리 갈음 계획, 답 묶음 · 발급 거르기. 쓰는 자리는 store 의
// ObsTx.Load 하나다 - 그 함수가 이것들을 다 부른 **뒤에** 첫 쓰기를 한다(거절은 늘 쓰기 0).

// ObsRefusal 은 관측 본문이 적재 규칙에 어긋나 아무것도 안 쓴 것이다(끝점은 400). Detail 은 사람이 읽는 까닭이고 경로 원문 · 자격 지문을
// 싣지 않는다(경로는 지문 앞자리만).
type ObsRefusal struct {
	Code   string
	Detail string
}

func (e *ObsRefusal) Error() string { return e.Code + ": " + e.Detail }

// 관측 거절 코드.
const (
	ObsPathDuplicate  = "obs_path_duplicate"  // 한 관측 안 같은 경로의 워크트리 둘
	ObsPathCollision  = "obs_path_collision"  // 같은 경로 지문에 다른 경로 원문(이미 적힌 행과)
	ObsAnswerConflict = "obs_answer_conflict" // 한 관측 안 같은 물음에 다른 답 둘
	ObsAnswerShape    = "obs_answer_shape"    // 답이 결과 · 내용 · 오류 가운데 정확히 하나가 아니거나 종류와 안 맞는다
)

// 물음 종류(증분 033 의 kind).
const (
	ObsKindAncestry = "ancestry" // (sha, tip_sha) 조상 관계
	ObsKindFile     = "file"     // (commit, path) 파일 내용
)

// 버린 답의 까닭(계측 라벨).
const (
	ObsDropNotIssued = "not_issued" // 발급한 적 없는 물음의 답
	ObsDropExpired   = "expired"    // 유효기간이 지난 물음의 답
)

// obsShortPathPrefix 는 거절 문구에 싣는 경로 지문 앞자리 수다.
const obsShortPathPrefix = 12

// ObsSeqPrev 는 (기기, 프로젝트)의 지금 관측 행의 세대 · 번호 · 본문 지문이다.
type ObsSeqPrev struct {
	Cred    string
	Seq     int64
	BodySHA string
}

// ObsSeqVerdict 는 관측 한 건의 판정이다. NewGen 은 세대가 바뀌었다는 것이다(행이 없거나 다른 자격) - 그때는 Kind 가 늘 SeqApply 이고 옛
// 세대의 자식(워크트리 · 물음 · 답)을 지운다.
type ObsSeqVerdict struct {
	Kind   SeqKind
	NewGen bool
}

// ObsSeq 는 지금 행 prev(없으면 nil)에 대해 자격 cred · 번호 seq · 본문 지문 sha 의 관측이 무엇인가다. 순수 함수다.
//
// ★ 세대는 서버가 발급한 기기 토큰이다(cred = 그 토큰의 지문). 번호는 같은 cred 안에서만 맞댄다(SeqOrder). 다른 cred 는 새 세대로 갈아
// 끼운다 - 옛 토큰의 늦은 요청은 이 판정에 오기 전에 주체 재기에서 거절되므로(그 토큰은 더는 지금 토큰이 아니다) 되살아나지 못한다.
// 수신 시각으로 세대의 선후를 정하지 않는다.
func ObsSeq(prev *ObsSeqPrev, cred string, seq int64, sha string) ObsSeqVerdict {
	if prev == nil || prev.Cred != cred {
		return ObsSeqVerdict{Kind: SeqApply, NewGen: true}
	}
	return ObsSeqVerdict{Kind: SeqOrder(prev.Seq, prev.BodySHA, seq, sha)}
}

// ObsObservedAt 은 서버 시각으로 본 채집 시각이다: 받은 시각 − 기기가 보고한 송신 전 대기. 신선도에만 쓴다. 순수 함수다.
func ObsObservedAt(received time.Time, ageMS int64) time.Time {
	return received.Add(-time.Duration(ageMS) * time.Millisecond)
}

// ObsPathSHA 는 경로 원문 바이트의 sha256(소문자 hex)이다 - 워크트리 행의 열쇠다. 증분 033 의 CHECK 가 같은 식을 맨다.
func ObsPathSHA(path string) string {
	h := sha256.Sum256([]byte(path))
	return hex.EncodeToString(h[:])
}

// ObsWorktree 는 관측 안의 워크트리 하나다. 포인터 칸의 nil 은 NULL 이다. Changed · Uncommitted · Tree 는 축 JSON(nil = 그 축 없음),
// Errors 는 오류 축 JSON 이다 - 꼴 검사는 끝점 몫이고 여기는 받은 글을 그대로 적는다.
type ObsWorktree struct {
	Path                               string
	IsMain, Detached, Locked, Prunable bool
	HeadSHA, Branch, ForkSHA           *string
	Ahead                              *int64
	Changed, Uncommitted, Tree         *string
	Errors                             string
}

// ObsWorktreeSHA 는 워크트리 내용의 지문이다(경로 포함, since 제외). 같은 내용이면 같은 지문이다 - 구조체 칸 순서의 JSON 이라 결정적이다.
func ObsWorktreeSHA(w ObsWorktree) string {
	raw, err := json.Marshal(w)
	if err != nil { // 글 · 수 · 참거짓만 담은 구조체라 실패하지 않는다
		panic(fmt.Sprintf("관측 워크트리 지문: %v", err))
	}
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}

// ObsWorktreeHave 는 이미 적힌 워크트리 행의 열쇠 · 원문 · 내용 지문이다.
type ObsWorktreeHave struct{ PathSHA, Path, ContentSHA string }

// ObsOp 는 워크트리 행 하나에 할 일이다.
type ObsOp int

const (
	ObsInsert ObsOp = iota + 1
	ObsUpdate
	ObsDelete
)

// ObsWorktreeStep 은 갈음 계획의 한 줄이다. Delete 면 W 는 영값이다.
type ObsWorktreeStep struct {
	Op         ObsOp
	PathSHA    string
	ContentSHA string
	W          ObsWorktree
}

// ObsWorktreePlan 은 지금 행 have 를 관측 want 로 갈음하는 계획이다. 순수 함수다. 계획은 경로 지문(열쇠) 순서다 - 쓰기 순서가 그것이다.
// 내용 지문이 같은 행은 계획에 없다(손대지 않는다), kept 가 그 수다.
//   - want 안 같은 경로 둘 → ObsPathDuplicate.
//   - 같은 경로 지문인데 원문이 다르면(지문 충돌) → ObsPathCollision.
func ObsWorktreePlan(have []ObsWorktreeHave, want []ObsWorktree) (steps []ObsWorktreeStep, kept int, err error) {
	byKey := make(map[string]ObsWorktreeHave, len(have))
	for _, h := range have {
		byKey[h.PathSHA] = h
	}
	seen := make(map[string]bool, len(want))
	for _, w := range want {
		k := ObsPathSHA(w.Path)
		if seen[k] {
			return nil, 0, &ObsRefusal{Code: ObsPathDuplicate, Detail: "같은 경로의 워크트리가 둘이다(경로 지문 " + k[:obsShortPathPrefix] + ")"}
		}
		seen[k] = true
		h, ok := byKey[k]
		if ok && h.Path != w.Path {
			return nil, 0, &ObsRefusal{Code: ObsPathCollision, Detail: "경로 지문 " + k[:obsShortPathPrefix] + " 이 다른 경로로 이미 적혀 있다"}
		}
		c := ObsWorktreeSHA(w)
		switch {
		case !ok:
			steps = append(steps, ObsWorktreeStep{Op: ObsInsert, PathSHA: k, ContentSHA: c, W: w})
		case h.ContentSHA != c:
			steps = append(steps, ObsWorktreeStep{Op: ObsUpdate, PathSHA: k, ContentSHA: c, W: w})
		default:
			kept++
		}
	}
	for _, h := range have {
		if !seen[h.PathSHA] {
			steps = append(steps, ObsWorktreeStep{Op: ObsDelete, PathSHA: h.PathSHA})
		}
	}
	slices.SortFunc(steps, func(a, b ObsWorktreeStep) int { return cmp.Compare(a.PathSHA, b.PathSHA) })
	return steps, kept, nil
}

// ObsKey 는 물음 하나의 열쇠다: ancestry 면 (sha, tip_sha), file 이면 (commit, path).
type ObsKey struct{ Kind, A, B string }

// CompareObsKey 는 물음 열쇠의 순서(종류 · a · b)다 - 쓰기 순서 · 정렬의 한 자리다.
func CompareObsKey(x, y ObsKey) int {
	return cmp.Or(cmp.Compare(x.Kind, y.Kind), cmp.Compare(x.A, y.A), cmp.Compare(x.B, y.B))
}

// ObsAnswer 는 물음 하나의 답이다. Result(ancestry) · ContentB64 · Error(file) 가운데 정확히 하나가 찬다.
type ObsAnswer struct {
	ObsKey
	Result, ContentB64, Error *string
}

func sameAnswer(x, y ObsAnswer) bool {
	eq := func(a, b *string) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
	return eq(x.Result, y.Result) && eq(x.ContentB64, y.ContentB64) && eq(x.Error, y.Error)
}

// ObsAnswerSet 은 관측의 답들을 열쇠 순서로 정렬하고 같은 열쇠의 같은 답을 하나로 합친다. 순수 함수다. 같은 열쇠에 다른 답이 있으면
// 순서로 승자를 고르지 않고 ObsAnswerConflict 다. 답의 꼴(셋 가운데 하나 · 종류와 짝)이 틀리면 ObsAnswerShape 다.
func ObsAnswerSet(in []ObsAnswer) ([]ObsAnswer, error) {
	out := slices.Clone(in)
	for _, a := range out {
		n := 0
		for _, p := range []*string{a.Result, a.ContentB64, a.Error} {
			if p != nil {
				n++
			}
		}
		okKind := (a.Kind == ObsKindAncestry && a.Result != nil) || (a.Kind == ObsKindFile && a.Result == nil)
		if n != 1 || !okKind {
			return nil, &ObsRefusal{Code: ObsAnswerShape, Detail: "답은 " + a.Kind + " 물음에 맞는 결과 · 내용 · 오류 가운데 정확히 하나여야 한다"}
		}
	}
	slices.SortStableFunc(out, func(x, y ObsAnswer) int { return CompareObsKey(x.ObsKey, y.ObsKey) })
	merged := out[:0]
	for _, a := range out {
		if n := len(merged); n > 0 && merged[n-1].ObsKey == a.ObsKey {
			if !sameAnswer(merged[n-1], a) {
				return nil, &ObsRefusal{Code: ObsAnswerConflict, Detail: "같은 " + a.Kind + " 물음에 다른 답이 둘이다"}
			}
			continue
		}
		merged = append(merged, a)
	}
	return merged, nil
}

// ObsWant 는 발급한 물음 하나와 그 유효기간 끝이다.
type ObsWant struct {
	ObsKey
	ExpiresAt time.Time
}

// ObsAnswersIssued 는 답들 가운데 지금 now 에 유효한 발급 물음에 있는 것만 남긴다(순서 그대로). 순수 함수다. 버린 답은 까닭(ObsDropNotIssued ·
// ObsDropExpired)마다 센다. 유효기간 끝은 그 시각을 포함하지 않는다(expires_at > now 만 유효).
func ObsAnswersIssued(answers []ObsAnswer, wants []ObsWant, now time.Time) (kept []ObsAnswer, dropped map[string]int) {
	exp := make(map[ObsKey]time.Time, len(wants))
	for _, w := range wants {
		exp[w.ObsKey] = w.ExpiresAt
	}
	dropped = map[string]int{}
	for _, a := range answers {
		e, ok := exp[a.ObsKey]
		switch {
		case !ok:
			dropped[ObsDropNotIssued]++
		case !e.After(now):
			dropped[ObsDropExpired]++
		default:
			kept = append(kept, a)
		}
	}
	return kept, dropped
}
