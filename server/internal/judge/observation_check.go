package judge

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kweiza/flightdeck/internal/model"
)

// 관측 본문(model.ObservationPut)의 꼴 검사. 끝점이 잠금 · 쓰기 전에 한 번 부른다(store 의 ObsTx.Load 는 열쇠 · 답 묶음을 다시 잰다).
// 거절은 늘 *ObsRefusal 이고 Detail 은 칸 이름과 사유만 싣는다(경로 원문 · 내용을 안 되비춘다).

// 꼴 거절 코드. 「누락」 · 「null」 · 「꼴 틀림」을 코드로 가른다 - 수집기가 어느 것을 고칠지 안다.
const (
	ObsFieldMissing = "obs_field_missing" // 있어야 할 칸이 없다(worktrees · default_branch · age_ms · axis.paths)
	ObsFieldNull    = "obs_field_null"    // null 을 받지 않는 칸이 null 이다(worktrees · 축 · answers · tree)
	ObsAxisUnknown  = "obs_axis_unknown"  // 축이 객체도 아니고 errors 에 사유도 없다 - 「빈 성공」으로 읽지 않는다
	ObsBadField     = "obs_bad_field"     // 값의 꼴 · 상한이 틀렸다
)

// ObsAxisNames 는 errors 에 실을 수 있는 축 이름(닫힌 목록)이다.
var ObsAxisNames = []string{"head", "fork", "ahead", "changed", "uncommitted", "tree"}

var (
	obsTriggerRE = regexp.MustCompile(`^[a-z]{1,16}:[a-z-]{1,24}$`)
	obsSHARE     = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
	obsDriveRE   = regexp.MustCompile(`^[A-Za-z]:\\`)
)

// ObsIsSHA 는 전체 커밋 이름(소문자 hex 40 · 64)인가다.
func ObsIsSHA(s string) bool { return obsSHARE.MatchString(s) }

// ObsChecked 는 꼴 검사를 지난 관측이다 - 적재가 쓰는 정리된 값들이다. 축 JSON 은 정규형(경로 정렬)이다.
type ObsChecked struct {
	Project     string
	Seq         int64
	AgeMS       int64
	DeviceAt    time.Time
	Trigger     string
	Fingerprint string // repo_fingerprint 정렬 JSON
	BodySHA     string // 지문 계약(ObsBodySHA)

	DefaultName                                                 string
	DefaultLocalSHA, DefaultRemote, DefaultRemoteSHA, FetchedAt *string
	DefaultTree                                                 *string

	Worktrees []ObsWorktree
	Answers   []ObsAnswer // 저장할 답(결과 · 내용 · 오류) - 열쇠 순
	Unasked   *string     // 저장하지 않는 답(bad-ref · orphan)의 요약 JSON, 없으면 nil
	Unstored  map[ObsKey]bool
}

func obsBad(code, field, why string) error {
	return &ObsRefusal{Code: code, Detail: field + ": " + why}
}

// CheckObservation 은 관측 본문의 꼴을 잰다. 순수 함수다.
func CheckObservation(in model.ObservationPut) (ObsChecked, error) {
	var out ObsChecked
	if in.Project == "" || len(in.Project) > 255 {
		return out, obsBad(ObsBadField, "project", "1~255 바이트여야 한다")
	}
	out.Project = in.Project
	fp, err := obsFingerprint(in.RepoFingerprint)
	if err != nil {
		return out, err
	}
	out.Fingerprint = fp
	if in.Seq < 1 {
		return out, obsBad(ObsBadField, "seq", "1 이상이어야 한다")
	}
	out.Seq = in.Seq
	if out.DeviceAt, err = obsStamp("observed_at", in.ObservedAt); err != nil {
		return out, err
	}
	switch {
	case !in.AgeMS.Set:
		return out, obsBad(ObsFieldMissing, "age_ms", "칸이 없다")
	case in.AgeMS.Null:
		return out, obsBad(ObsFieldNull, "age_ms", "null 을 받지 않는다")
	case in.AgeMS.V < 0 || in.AgeMS.V > model.ObsAgeMSMax:
		return out, obsBad(ObsBadField, "age_ms", fmt.Sprintf("0~%d 이어야 한다(넘으면 버리고 다시 채집한다)", model.ObsAgeMSMax))
	}
	out.AgeMS = in.AgeMS.V
	if !obsTriggerRE.MatchString(in.Trigger) {
		return out, obsBad(ObsBadField, "trigger", "<갈래>:<계기> 꼴(소문자)이어야 한다")
	}
	out.Trigger = in.Trigger
	if err := out.checkBranch(in.DefaultBranch); err != nil {
		return out, err
	}
	switch {
	case !in.Worktrees.Set:
		return out, obsBad(ObsFieldMissing, "worktrees", "칸이 없다(워크트리가 없으면 빈 배열을 싣는다)")
	case in.Worktrees.Null:
		return out, obsBad(ObsFieldNull, "worktrees", "null 을 받지 않는다(워크트리가 없으면 빈 배열을 싣는다)")
	case len(in.Worktrees.V) > model.ObsWorktreesMax:
		return out, obsBad(ObsBadField, "worktrees", fmt.Sprintf("%d 개까지다", model.ObsWorktreesMax))
	}
	seen, mains := map[string]bool{}, 0
	for i, w := range in.Worktrees.V {
		cw, err := checkObsWorktree(fmt.Sprintf("worktrees[%d]", i), w)
		if err != nil {
			return out, err
		}
		if seen[w.Path] {
			return out, obsBad(ObsPathDuplicate, fmt.Sprintf("worktrees[%d].path", i), "같은 경로가 둘이다")
		}
		seen[w.Path] = true
		if w.IsMain {
			mains++
		}
		out.Worktrees = append(out.Worktrees, cw)
	}
	if mains > 1 {
		return out, obsBad(ObsBadField, "worktrees", "is_main 은 하나까지다")
	}
	slices.SortFunc(out.Worktrees, func(a, b ObsWorktree) int { return strings.Compare(a.Path, b.Path) })
	if err := out.checkAnswers(in.Answers); err != nil {
		return out, err
	}
	out.BodySHA = out.bodySHA()
	return out, nil
}

// obsStamp 는 기기가 보낸 시각 하나를 읽는다: RFC 3339 이고, UTC 로 옮겨 원장 표기(model.StampLayout - 마이크로초 · 네 자리 해)로 적은 글을
// 다시 읽어 같은 순간일 때만 받는다. 현지 시각의 해는 네 자리여도 UTC 로 옮기면 0000 앞 · 9999 뒤로 넘을 수 있다 - 그 글은 적을 수는
// 있어도 다시 읽지 못해, 그 프로젝트 관측을 읽는 모든 자리(다른 기기의 want 포함)를 깨뜨린다. 그래서 쓰기 전에 거절한다. 마이크로초 아래는
// 버린다(기록만 하는 시각이다).
func obsStamp(field, raw string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return t, obsBad(ObsBadField, field, "RFC 3339 시각이어야 한다")
	}
	u := t.UTC().Truncate(time.Microsecond)
	back, err := time.Parse(time.RFC3339, u.Format(model.StampLayout))
	if err != nil || !back.Equal(u) {
		return t, obsBad(ObsBadField, field, "UTC 로 옮긴 시각이 원장 표기(0000~9999년)를 벗어난다")
	}
	return t, nil
}

func obsFingerprint(fps []string) (string, error) {
	if len(fps) < 1 || len(fps) > model.ObsFingerprintsMax {
		return "", obsBad(ObsBadField, "repo_fingerprint", fmt.Sprintf("1~%d 개여야 한다", model.ObsFingerprintsMax))
	}
	set := slices.Clone(fps)
	slices.Sort(set)
	for i, f := range set {
		if !ObsIsSHA(f) {
			return "", obsBad(ObsBadField, "repo_fingerprint", "소문자 hex 40 · 64 자여야 한다")
		}
		if i > 0 && set[i-1] == f {
			return "", obsBad(ObsBadField, "repo_fingerprint", "같은 값이 둘이다")
		}
	}
	return obsJSON(set), nil
}

func (o *ObsChecked) checkBranch(f model.Field[model.ObsBranch]) error {
	switch {
	case !f.Set:
		return obsBad(ObsFieldMissing, "default_branch", "칸이 없다")
	case f.Null:
		return obsBad(ObsFieldNull, "default_branch", "null 을 받지 않는다")
	}
	b := f.V
	if err := obsRef("default_branch.name", &b.Name); err != nil {
		return err
	}
	for _, s := range []struct {
		name string
		v    *string
	}{{"default_branch.local_sha", b.LocalSHA}, {"default_branch.remote_sha", b.RemoteSHA}} {
		if s.v != nil && !ObsIsSHA(*s.v) {
			return obsBad(ObsBadField, s.name, "소문자 hex 40 · 64 자여야 한다")
		}
	}
	if b.Remote != nil {
		if err := obsRef("default_branch.remote", b.Remote); err != nil {
			return err
		}
	}
	if b.RemoteSHA != nil && (b.Remote == nil || b.FetchedAt == nil) {
		return obsBad(ObsBadField, "default_branch.remote_sha", "remote · fetched_at 과 함께 싣는다")
	}
	if b.FetchedAt != nil {
		if _, err := obsStamp("default_branch.fetched_at", *b.FetchedAt); err != nil {
			return err
		}
	}
	tree, err := checkObsTree("default_branch.tree", b.Tree)
	if err != nil {
		return err
	}
	o.DefaultName, o.DefaultLocalSHA, o.DefaultRemote, o.DefaultRemoteSHA, o.FetchedAt, o.DefaultTree =
		b.Name, b.LocalSHA, b.Remote, b.RemoteSHA, b.FetchedAt, tree
	return nil
}

func obsRef(field string, v *string) error {
	if *v == "" || len(*v) > model.ObsRefMax || hasControl(*v) {
		return obsBad(ObsBadField, field, fmt.Sprintf("1~%d 바이트, 제어 문자 없이", model.ObsRefMax))
	}
	return nil
}

func hasControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

// obsDevicePath 는 기기의 절대 경로 꼴이다: `/` 로 시작하거나(유닉스), `X:\` · `\\` 로 시작한다(윈도). 서버 OS 로 재지 않는다.
func obsDevicePath(p string) bool {
	return strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\\`) || obsDriveRE.MatchString(p)
}

// obsRelPath 는 저장소 상대 경로 꼴이다: 비지 않고, `/` 로 시작하지 않으며, 빈 마디 · `.` · `..` 마디와 제어 문자가 없다.
func obsRelPath(p string, max int) bool {
	if p == "" || len(p) > max || hasControl(p) || strings.HasPrefix(p, "/") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func checkObsWorktree(at string, w model.ObsWorktreePut) (ObsWorktree, error) {
	out := ObsWorktree{Path: w.Path, IsMain: w.IsMain, Detached: w.Detached, Locked: w.Locked, Prunable: w.Prunable,
		HeadSHA: w.HeadSHA, ForkSHA: w.ForkSHA, Ahead: w.Ahead, Branch: w.Branch}
	if w.Path == "" || len(w.Path) > model.ObsPathBytesMax || hasControl(w.Path) || !obsDevicePath(w.Path) {
		return out, obsBad(ObsBadField, at+".path", fmt.Sprintf("기기의 절대 경로(1~%d 바이트, 제어 문자 없이)여야 한다", model.ObsPathBytesMax))
	}
	for _, s := range []struct {
		name string
		v    *string
	}{{".head_sha", w.HeadSHA}, {".fork_sha", w.ForkSHA}} {
		if s.v != nil && !ObsIsSHA(*s.v) {
			return out, obsBad(ObsBadField, at+s.name, "소문자 hex 40 · 64 자여야 한다")
		}
	}
	if w.Branch != nil {
		if err := obsRef(at+".branch", w.Branch); err != nil {
			return out, err
		}
	}
	if w.Ahead != nil && *w.Ahead < 0 {
		return out, obsBad(ObsBadField, at+".ahead", "0 이상이어야 한다")
	}
	errs := map[string]string{}
	for k, v := range w.Errors {
		if !slices.Contains(ObsAxisNames, k) {
			return out, obsBad(ObsBadField, at+".errors", "모르는 축이다(닫힌 목록: "+strings.Join(ObsAxisNames, " · ")+")")
		}
		if v == "" || utf8.RuneCountInString(v) > model.ObsErrorRunesMax || hasControl(v) {
			return out, obsBad(ObsBadField, at+".errors."+k, fmt.Sprintf("1~%d 자, 제어 문자 없이", model.ObsErrorRunesMax))
		}
		errs[k] = v
	}
	out.Errors = obsJSON(errs)
	var err error
	if out.Changed, err = checkObsAxis(at+".changed", "changed", w.Changed, errs); err != nil {
		return out, err
	}
	if out.Uncommitted, err = checkObsAxis(at+".uncommitted", "uncommitted", w.Uncommitted, errs); err != nil {
		return out, err
	}
	if out.Tree, err = checkObsTree(at+".tree", w.Tree); err != nil {
		return out, err
	}
	return out, nil
}

// checkObsAxis 는 경로 축 하나를 잰다. 객체면 paths 가 있어야 하고, 객체가 없으면 errors 에 그 축의 사유가 있어야 한다(둘 다 없으면
// 「빈 성공」으로 읽지 않고 거절, 둘 다 있으면 어느 쪽인지 모른다 - 거절).
func checkObsAxis(at, name string, f model.Field[model.ObsAxis], errs map[string]string) (*string, error) {
	_, failed := errs[name]
	switch {
	case f.Null:
		return nil, obsBad(ObsFieldNull, at, "null 을 받지 않는다(실패한 축은 빼고 errors 에 사유를 싣는다)")
	case !f.Set && !failed:
		return nil, obsBad(ObsAxisUnknown, at, "축도 errors 의 사유도 없다")
	case !f.Set:
		return nil, nil
	case failed:
		return nil, obsBad(ObsBadField, at, "축과 errors 의 사유가 함께 있다")
	}
	a := f.V
	switch {
	case !a.Paths.Set:
		return nil, obsBad(ObsFieldMissing, at+".paths", "칸이 없다")
	case a.Paths.Null:
		return nil, obsBad(ObsFieldNull, at+".paths", "null 을 받지 않는다")
	case len(a.Paths.V) > model.ObsAxisPathsMax:
		return nil, obsBad(ObsBadField, at+".paths", fmt.Sprintf("%d 개까지다(넘으면 잘라 truncated 를 단다)", model.ObsAxisPathsMax))
	}
	paths := slices.Clone(a.Paths.V)
	slices.Sort(paths)
	for i, p := range paths {
		if !obsRelPath(p, model.ObsPathBytesMax) {
			return nil, obsBad(ObsBadField, at+".paths", "저장소 상대 경로(빈 · . · .. 마디 없이)여야 한다")
		}
		if i > 0 && paths[i-1] == p {
			return nil, obsBad(ObsBadField, at+".paths", "같은 경로가 둘이다")
		}
	}
	for k, d := range a.Delta {
		if _, ok := slices.BinarySearch(paths, k); !ok {
			return nil, obsBad(ObsBadField, at+".delta", "paths 에 없는 경로의 delta 다")
		}
		if d.Add < 0 || d.Del < 0 {
			return nil, obsBad(ObsBadField, at+".delta", "add · del 은 0 이상이어야 한다")
		}
	}
	if a.Delta == nil {
		a.Delta = map[string]model.ObsDelta{}
	}
	s := obsJSON(struct {
		Paths     []string                  `json:"paths"`
		Delta     map[string]model.ObsDelta `json:"delta"`
		Truncated bool                      `json:"truncated"`
	}{paths, a.Delta, a.Truncated})
	return &s, nil
}

// checkObsTree 는 나무 축을 잰다. 누락은 「안 실음」(nil), null 은 거절이다. top 은 필수(누락 · null 거절, 받은 순서 그대로), present 의 값은
// 명시적 참거짓만이다(model.ObsTree). 적는 꼴은 obsTreeStored 하나다.
func checkObsTree(at string, f model.Field[model.ObsTree]) (*string, error) {
	switch {
	case !f.Set:
		return nil, nil
	case f.Null:
		return nil, obsBad(ObsFieldNull, at, "null 을 받지 않는다(안 실으면 칸을 뺀다)")
	}
	t := f.V
	if !ObsIsSHA(t.Commit) {
		return nil, obsBad(ObsBadField, at+".commit", "소문자 hex 40 · 64 자여야 한다")
	}
	switch {
	case !t.Top.Set:
		return nil, obsBad(ObsFieldMissing, at+".top", "칸이 없다(최상위가 비었으면 빈 배열을 싣는다)")
	case t.Top.Null:
		return nil, obsBad(ObsFieldNull, at+".top", "null 을 받지 않는다(최상위가 비었으면 빈 배열을 싣는다)")
	case len(t.Top.V) > model.ObsTopMax:
		return nil, obsBad(ObsBadField, at+".top", fmt.Sprintf("%d 개까지다(넘으면 잘라 top_truncated 를 단다)", model.ObsTopMax))
	}
	for _, n := range t.Top.V {
		if !obsRelPath(n, model.ObsPathBytesMax) || strings.Contains(n, "/") {
			return nil, obsBad(ObsBadField, at+".top", "최상위 항목 이름(마디 하나)이어야 한다")
		}
	}
	if len(t.Present) > model.ObsPresentMax {
		return nil, obsBad(ObsBadField, at+".present", fmt.Sprintf("%d 개까지다", model.ObsPresentMax))
	}
	out := obsTreeStored{Commit: t.Commit, Top: slices.Clone(t.Top.V), TopTruncated: t.TopTruncated, Present: map[string]bool{}}
	if out.Top == nil {
		out.Top = []string{}
	}
	for k, v := range t.Present {
		if !obsRelPath(k, model.ObsPathBytesMax) {
			return nil, obsBad(ObsBadField, at+".present", "저장소 상대 경로여야 한다")
		}
		if v == nil {
			return nil, obsBad(ObsFieldNull, at+".present", "값은 true · false 만이다(모르면 그 경로를 뺀다)")
		}
		out.Present[k] = *v
	}
	s := obsJSON(out)
	return &s, nil
}

// obsTreeStored 는 원장에 적는 나무 축의 꼴이다(observation_worktree.tree · observation_repo.default_tree).
type obsTreeStored struct {
	Commit       string          `json:"commit"`
	Top          []string        `json:"top"`
	TopTruncated bool            `json:"top_truncated"`
	Present      map[string]bool `json:"present"`
}

// obsUnasked 는 저장하지 않는 답(bad-ref · orphan)의 요약이다(observation_repo.unasked).
type obsUnasked struct {
	Kind, A, B, Why string
}

// checkAnswers 는 답 묶음을 잰다. 저장할 답은 Answers(열쇠 순), bad-ref · orphan 은 Unasked 요약 · Unstored 로 간다. 한 요청 안 같은 물음에
// 다른 답(저장 여부를 가리지 않고)은 거절이다.
func (o *ObsChecked) checkAnswers(f model.Field[model.ObsAnswersPut]) error {
	if f.Null {
		return obsBad(ObsFieldNull, "answers", "null 을 받지 않는다(답이 없으면 칸을 뺀다)")
	}
	a := f.V
	if len(a.Ancestry) > model.ObsAncestryMax || len(a.Files) > model.ObsFilesMax {
		return obsBad(ObsBadField, "answers", fmt.Sprintf("ancestry %d · files %d 개까지다", model.ObsAncestryMax, model.ObsFilesMax))
	}
	seen := map[ObsKey]string{}
	var unasked []obsUnasked
	add := func(k ObsKey, sig string, stored *ObsAnswer, why string) error {
		if prev, ok := seen[k]; ok {
			if prev != sig {
				return &ObsRefusal{Code: ObsAnswerConflict, Detail: "answers: 같은 " + k.Kind + " 물음에 다른 답이 둘이다"}
			}
			return nil
		}
		seen[k] = sig
		if stored != nil {
			o.Answers = append(o.Answers, *stored)
		} else {
			unasked = append(unasked, obsUnasked{k.Kind, k.A, k.B, why})
		}
		return nil
	}
	for i, x := range a.Ancestry {
		at := fmt.Sprintf("answers.ancestry[%d]", i)
		if !ObsIsSHA(x.SHA) || !ObsIsSHA(x.TipSHA) {
			return obsBad(ObsBadField, at, "sha · tip_sha 는 소문자 hex 40 · 64 자여야 한다")
		}
		k := ObsKey{Kind: ObsKindAncestry, A: x.SHA, B: x.TipSHA}
		r := x.Result
		var err error
		switch r {
		case model.ObsAncestor, model.ObsNotAncestor:
			err = add(k, r, &ObsAnswer{ObsKey: k, Result: &r}, "")
		case model.ObsBadRef, model.ObsOrphan:
			err = add(k, r, nil, r)
		default:
			return obsBad(ObsBadField, at+".result", "ancestor · not-ancestor · bad-ref · orphan 가운데 하나여야 한다")
		}
		if err != nil {
			return err
		}
	}
	for i, x := range a.Files {
		at := fmt.Sprintf("answers.files[%d]", i)
		if !ObsIsSHA(x.Commit) || !obsRelPath(x.Path, model.ObsFilePathMax) {
			return obsBad(ObsBadField, at, "commit 은 전체 sha, path 는 저장소 상대 경로여야 한다")
		}
		if (x.ContentB64 == nil) == (x.Error == nil) {
			return obsBad(ObsBadField, at, "content_b64 · error 가운데 정확히 하나를 싣는다")
		}
		k := ObsKey{Kind: ObsKindFile, A: x.Commit, B: x.Path}
		var err error
		switch {
		case x.ContentB64 != nil:
			raw, derr := base64.StdEncoding.DecodeString(*x.ContentB64)
			if derr != nil || len(raw) > model.ObsFileBytesMax {
				return obsBad(ObsBadField, at+".content_b64", fmt.Sprintf("표준 base64, 풀어 %d 바이트까지다", model.ObsFileBytesMax))
			}
			c := *x.ContentB64
			err = add(k, "c:"+c, &ObsAnswer{ObsKey: k, ContentB64: &c}, "")
		case *x.Error == model.ObsNotInRef || *x.Error == model.ObsTooLarge:
			e := *x.Error
			err = add(k, "e:"+e, &ObsAnswer{ObsKey: k, Error: &e}, "")
		case *x.Error == model.ObsBadRef:
			err = add(k, "e:"+model.ObsBadRef, nil, model.ObsBadRef)
		default:
			return obsBad(ObsBadField, at+".error", "not_in_ref · too_large · bad-ref 가운데 하나여야 한다")
		}
		if err != nil {
			return err
		}
	}
	slices.SortFunc(o.Answers, func(x, y ObsAnswer) int { return CompareObsKey(x.ObsKey, y.ObsKey) })
	if len(unasked) > 0 {
		slices.SortFunc(unasked, func(x, y obsUnasked) int {
			return CompareObsKey(ObsKey{x.Kind, x.A, x.B}, ObsKey{y.Kind, y.A, y.B})
		})
		o.Unstored = map[ObsKey]bool{}
		for _, u := range unasked {
			o.Unstored[ObsKey{u.Kind, u.A, u.B}] = true
		}
		s := obsJSON(unasked)
		o.Unasked = &s
	}
	return nil
}

// bodySHA 는 관측의 지문이다(같은 cred · 같은 seq 의 재전송 판정). 계약(수집기와 같이 지킨다 - DESIGN 「관측 지문」):
//   - 넣는다: 프로젝트 · 정렬한 지문 · seq · trigger · 기본 브랜치 전부 · 경로 순 워크트리(축 paths 는 정렬 집합, top 은 받은 순서) · 열쇠
//     순 답(저장하지 않는 답 포함).
//   - 뺀다: age_ms 와 기기 채집 시각 observed_at(재전송마다 다를 수 있다 - 같은 seq 를 다시 보내며 시각을 새로 찍는 수집기가 409 를 받지
//     않게), 그리고 서버 시각 전부. 그래서 같은 seq 에서 시각만 달라진 재전송은 unchanged(쓰기 0, 처음 적힌 device_at 그대로)다. 채집을
//     새로 했으면 seq 를 올린다.
func (o *ObsChecked) bodySHA() string {
	h := sha256.Sum256([]byte(obsJSON(struct {
		Project, Fingerprint, Trigger                                string
		Seq                                                          int64
		Name                                                         string
		LocalSHA, Remote, RemoteSHA, FetchedAt, DefaultTree, Unasked *string
		Worktrees                                                    []ObsWorktree
		Answers                                                      []ObsAnswer
	}{o.Project, o.Fingerprint, o.Trigger, o.Seq, o.DefaultName,
		o.DefaultLocalSHA, o.DefaultRemote, o.DefaultRemoteSHA, o.FetchedAt, o.DefaultTree, o.Unasked, o.Worktrees, o.Answers})))
	return hex.EncodeToString(h[:])
}

// obsJSON 은 글 · 수 · 참거짓 · 맵만 담은 값을 JSON 으로 옮긴다(맵 키는 정렬돼 결정적이다).
func obsJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil { // 글 · 수 · 참거짓 · 맵만 담은 값이라 실패하지 않는다
		panic(fmt.Sprintf("관측 JSON: %v", err))
	}
	return string(raw)
}
