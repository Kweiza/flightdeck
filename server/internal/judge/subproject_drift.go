package judge

import (
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/shellq"
)

// 서브 프로젝트 낡음 - 정의(범위)가 저장소 모양과 어긋났는가를 **읽을 때** 계산한다(저장하지 않는다 - 별도 경고 행 · 이벤트를 안
// 만든다). 판정은 순수 함수 SubprojectDrift 하나이고, 칠 명령 글은 DriftFix.Command 하나다. 읽는 쪽(service 의 SubprojectHealth ·
// 브랜치 몫, CLI · 웹 렌더)은 이 둘만 거친다.
//
// 두 몫이다.
//   - 기본 브랜치 몫(Share=base): 기본 브랜치 끝(Tip)의 나무로 범위 경로가 비었나 · 기준(마지막 ack) 뒤 새 최상위가 생겼나를 잰다.
//     끝에 없는 경로는 살아 있는 선점 브랜치의 HEAD 에 있으면 「아직 없음」(pending)이다.
//   - 브랜치 몫(Share=branch): 이 브랜치가 갈라진 점(fork = merge-base(끝, HEAD))에서 HEAD 까지 범위를 비웠나 · 새 최상위를
//     더했나를 잰다. 기준이 ack 가 아니라 fork 라 기준 없이도 돈다.
//
// ★ 안 보임 ≠ 없음. 「없음」은 나무 사실의 키가 있고 값이 false 일 때뿐이다 - 키 없음 · 축 오류 · 못 읽은 선점 HEAD · 상한 밖 HEAD ·
//   잘린 최상위는 미확인이지 없음이 아니다. 미확인이 하나라도 끼면 「범위가 빈다」를 확정하지 않고 구체 명령을 내지 않는다.
// ★ 칠 명령에는 대상 프로젝트(--project)와 판정 당시 정의 개정(--rev, set · rm)을 싣는다 - 다른 프로젝트 화면에서 본 명령이 이
//   저장소의 같은 이름을 고치거나, 그 사이 남이 고친 범위를 덮지 않는다. 실제 CLI 파서가 그대로 받는 인자일 때만 구체 명령이다.

// 낡음의 몫이다.
const (
	DriftShareBase   = "base"   // 기본 브랜치 몫
	DriftShareBranch = "branch" // 브랜치 몫(land 차례 · 랜딩 전 finish)
)

// 낡음의 종류다(표시 · JSON 순서가 이 차례다 - driftKindOrder).
const (
	DriftScopeEmpty   = "scope_empty"   // 범위 경로가 모두 없다(warn)
	DriftShadowed     = "shadowed"      // 정의가 명부와 겹쳐 가려졌다(warn)
	DriftScopeMissing = "scope_missing" // 범위 경로 일부가 없다(warn)
	DriftNewTop       = "new_top"       // 기준 뒤 새 최상위 이름이 생겼고 어느 범위 · 멤버 자리도 안 덮는다(warn)
	DriftScopePending = "scope_pending" // 끝에는 없지만 살아 있는 선점 브랜치의 HEAD 에 있다(info)
	DriftTopUnknown   = "top_unknown"   // 새 최상위 축을 못 쟀다(unknown)
	DriftTreeUnknown  = "tree_unknown"  // 범위 축을 못 쟀다(unknown)
)

var driftKindOrder = []string{DriftScopeEmpty, DriftShadowed, DriftScopeMissing, DriftNewTop, DriftScopePending, DriftTopUnknown,
	DriftTreeUnknown}

// 낡음의 수준이다.
const (
	DriftWarn    = "warn"
	DriftInfo    = "info"
	DriftUnknown = "unknown"
)

// 미확인 사유 코드(Drift.Why) 가운데 judge 가 짓는 것이다. 나무 사실 축의 실패는 model.TreeErr* 코드를 그대로 싣는다.
const (
	DriftWhyNoBaseline  = "no_baseline"   // 기준(ack)이 한 번도 없다 - `fd project sub ack`
	DriftWhyBaseUnread  = "base_unread"   // 기준 행을 못 읽었다(원장 읽기 실패)
	DriftWhyHealthRead  = "health_unread" // 건강 재료(프로젝트 · 선점)를 원장에서 못 읽었다
	DriftWhyTopTrunc    = "top_truncated" // 최상위 목록이 잘렸다(관측 리더)
	DriftWhyTopLossy    = "top_lossy"     // 최상위 이름이 UTF-8 이 아니거나 치환 문자를 담아 기준과 맞댈 수 없다
	DriftWhyPathRefused = "path_refused"  // 리더가 그 경로를 묻지 않았다(키 없음)
	DriftWhyHeadsUnread = "heads_unread"  // 살아 있는 선점 브랜치의 HEAD 를 다 못 읽었다
	DriftWhyHeadsCapped = "heads_capped"  // 선점 HEAD 가 상한(DriftHeadsMax)을 넘어 일부를 안 봤다
	DriftWhyForkUnread  = "fork_unread"   // 브랜치의 갈림점 나무를 못 읽었다
	DriftWhyHeadUnread  = "head_unread"   // 브랜치 HEAD 나무를 못 읽었다
	DriftWhyNoRepo      = "no_repo"       // 서버에 그 프로젝트의 저장소 경로가 없다
	DriftWhyNoBaseSHA   = "no_base_sha"   // (옮김 재료) 그 정의를 지금 범위로 만든 set 이 기준 커밋을 못 남겼다
	DriftWhyNoDiff      = "no_diff"       // (옮김 재료) 이 자리는 옮김 diff 를 새로 띄우지 않는다(finish 꼬리) - 제안은 틀이다
)

// 낡음 결과의 상한이다.
const (
	DriftPathsMax = 8  // 건 하나가 싣는 경로 수(넘은 수는 More). 칠 명령(Fix)은 자르지 않은 전체 범위를 싣는다
	DriftHeadsMax = 16 // 끝에 없는 경로를 물어볼 선점 HEAD 수(워크트리 경로 순). 넘으면 heads_capped 미확인
)

// DriftAckReason 은 새 최상위를 기준으로 삼는 ack 의 사유다. ack 는 이름 하나가 아니라 **실행 당시 최상위 전체**를 기준으로 남기므로
// 이름을 사유에 적지 않는다.
const DriftAckReason = "현재 최상위 전체를 기준으로 채택"

// TreeObs 는 커밋 하나의 나무 사실 관측이다. Err 가 있으면(사유 코드) 그 커밋 축이 통째로 미확인이다.
type TreeObs struct {
	Facts model.TreeFacts
	Err   string
}

// HeadObs 는 살아 있는 선점 브랜치 하나의 HEAD 나무 관측이다(끝에 없는 범위 경로만 물은 것).
type HeadObs struct {
	Branch string
	Obs    TreeObs
}

// HeadsObs 는 선점 HEAD 관측 전부다. Seen 은 읽으려 한 HEAD(DriftHeadsMax 까지), Capped 는 상한 밖이라 안 본 선점 수, Unread 는
// 워크트리를 못 찾아(목록에 없음 · 저장소 HEAD 대체값은 증거가 아니다) 못 본 선점 수, Err 는 목록 자체를 못 읽은 사유다.
type HeadsObs struct {
	Seen   []HeadObs
	Capped int
	Unread int
	Err    string
}

// complete 는 모든 선점 HEAD 를 보았나다(경로별 키는 따로 잰다).
func (h HeadsObs) complete() bool { return h.Capped == 0 && h.Unread == 0 && h.Err == "" }

// unseenWhy 는 다 못 본 사유 코드다.
func (h HeadsObs) unseenWhy() string {
	if h.Capped > 0 {
		return DriftWhyHeadsCapped
	}
	return DriftWhyHeadsUnread
}

// DriftBase 는 새 최상위의 기준(마지막 ack)이다. Known 이 거짓이면 Why(no_baseline · base_unread)로 새 최상위 축이 미확인이다.
type DriftBase struct {
	Known bool
	Rev   int64
	Top   []string
	Why   string
}

// RenameObs 는 옮김 제안의 재료 관측이다. Err 가 있으면 제안은 틀(template)로 내린다 - 낡음 판정은 그대로다.
type RenameObs struct {
	Renames model.Renames
	Err     string
}

// BranchObs 는 브랜치 몫의 입력이다: 갈림점(fork) · HEAD 나무와 fork → HEAD 옮김.
type BranchObs struct {
	Name       string
	Fork, Head TreeObs
	Renames    RenameObs
}

// DriftInput 은 낡음 판정의 입력 전부다. 정의 · 명부 · 개정 · 기준은 한 원장 스냅숏(T0)의 값이다.
type DriftInput struct {
	Project string
	Roster  Roster
	Defs    []model.Subproject // 가려진 것까지 원래 정의 전부(제안 검증이 같은 T0 정의로 쓰기 판정을 다시 한다)
	Rev     int64              // 정의 개정 머리(칠 명령의 --rev)
	Base    DriftBase
	Tip     TreeObs
	Heads   HeadsObs
	// Moves 는 기본 브랜치 몫의 옮김 제안 재료다(정의 이름 → 그 정의를 지금 범위로 만든 set 의 기준 커밋에서 끝까지). nil 이면 제안을
	// 짓지 않는다(화면 폴링이 diff 를 띄우지 않는다) - 범위 경고의 명령은 틀이다.
	Moves map[string]RenameObs
	// Branch 가 있으면 브랜치 몫만 낸다(없으면 기본 브랜치 몫).
	Branch *BranchObs
}

// Drift 는 낡음 한 건이다(응답에 그대로 나간다).
type Drift struct {
	Share      string            `json:"share"`
	Kind       string            `json:"kind"`
	Level      string            `json:"level"`
	Subproject string            `json:"subproject,omitempty"`
	Paths      []string          `json:"paths,omitempty"` // 정렬, DriftPathsMax 까지
	More       int               `json:"more,omitempty"`  // 자른 경로 수
	Branch     string            `json:"branch,omitempty"`
	BranchMore int               `json:"branch_more,omitempty"` // 그 경로를 가진 다른 선점 브랜치 수
	Shadow     *SubprojectShadow `json:"shadow,omitempty"`
	Why        string            `json:"why,omitempty"`
	Fix        *DriftFix         `json:"fix,omitempty"`
	Alt        *DriftFix         `json:"alt,omitempty"`  // 다른 고치기(범위를 못 정한 정의를 지우기)
	Also       []string          `json:"also,omitempty"` // 이 Fix 로 함께 풀리는 새 최상위
}

// DriftFix 는 칠 명령 하나다. 글은 Command 하나가 짓는다.
type DriftFix struct {
	Op           string   `json:"op"` // set | rm | ack
	Project      string   `json:"project"`
	Name         string   `json:"name,omitempty"`
	Paths        []string `json:"paths,omitempty"` // set 의 새 범위 전체(자르지 않는다)
	Rev          int64    `json:"rev,omitempty"`   // set · rm 의 기대 개정
	Reason       string   `json:"reason,omitempty"`
	AfterLanding bool     `json:"after_landing,omitempty"` // 랜딩 뒤에 친다(브랜치 몫의 새 최상위 ack)
	Template     bool     `json:"template,omitempty"`      // 자리표시가 있어 그대로 못 친다
}

// 칠 명령의 자리표시다(Template). 자리표시 꼴(`<…>`)은 CLI 파서와 서버 검증이 둘 다 거절한다(DriftHole) - 틀을 그대로 붙여 넣어도
// 원장 변화가 0 이다.
const (
	driftPathsHole  = "<새 경로…>"
	driftReasonHole = "<사유>"
)

// SubprojectReasonMax 는 개정 사유의 글자 수(rune) 상한이다(서버 검증 - service.SubprojectReasonMax 가 이 값이다). 구체 명령의 사유도
// 이 안에서 짓는다.
const SubprojectReasonMax = 2000

// DriftHole 은 s 가 칠 명령 틀의 자리표시 꼴(앞뒤 공백을 걷고 `<` 로 시작해 `>` 로 끝난다)인가다. CLI 파서(사유 · 이름 · 경로 ·
// 프로젝트)와 서버 검증(사유 · 경로)이 이것으로 거절한다 - 틀을 채우지 않고 친 쓰기가 원장에 「<사유>」를 남기지 않게.
func DriftHole(s string) bool {
	s = strings.TrimSpace(s)
	return len(s) >= 2 && strings.HasPrefix(s, "<") && strings.HasSuffix(s, ">")
}

// Values 는 명령이 싣는 값이다(이름 · 경로 · 사유 - 셸 따옴표 전). Template 이면 경로(set) · 사유 자리에 자리표시가 온다 - 사유는
// 무엇이 들었든 자리표시다(틀은 그대로 치면 안 서야 한다). Command 와 틀 거절 시험이 이 하나를 쓴다.
func (f DriftFix) Values() (name string, paths []string, reason string) {
	if f.Op != model.SubprojectAck {
		name = f.Name
	}
	if f.Op == model.SubprojectSet {
		paths = f.Paths
		if f.Template {
			paths = []string{driftPathsHole}
		}
	}
	reason = f.Reason
	if f.Template || reason == "" {
		reason = driftReasonHole
	}
	return name, paths, reason
}

// Command 는 칠 명령 글이다: `fd project sub <op> [이름] [경로…] --project <프로젝트> [--rev N] --reason <사유>`. 값은 Values 그대로이고
// 인자마다 shellq.Word(사유는 shellq.Quote)로 감싼다 - 자리표시도 따옴표 안이라 셸이 리다이렉트로 읽지 않고 파서까지 가서 거절된다.
// 렌더(CLI · MCP · 웹)는 이 글만 쓴다.
func (f DriftFix) Command() string {
	name, paths, reason := f.Values()
	args := []string{"fd", "project", "sub", f.Op}
	if f.Op != model.SubprojectAck {
		args = append(args, shellq.Word(name))
	}
	for _, p := range paths {
		args = append(args, shellq.Word(p))
	}
	args = append(args, "--project", shellq.Word(f.Project))
	if f.Op != model.SubprojectAck {
		args = append(args, "--rev", strconv.FormatInt(f.Rev, 10))
	}
	return strings.Join(append(args, "--reason", shellq.Quote(reason)), " ")
}

// commandSafe 는 구체 명령의 인자가 CLI 파서에 그대로 서는가다: 위치 인자(이름 · 경로)가 `-` 로 시작하지 않고(옵션으로 읽힌다 -
// 따옴표로 못 막는다), 어느 인자에도 제어 문자가 없고(한 줄 명령이 여러 줄로 보인다), 자리표시 꼴(DriftHole - 파서 · 서버가
// 거절한다)이 아니다. 프로젝트도 `-` 로 시작하지 않는다.
func commandSafe(project, name string, paths []string, reason string) bool {
	bad := func(s string) bool { return strings.IndexFunc(s, unicode.IsControl) >= 0 || DriftHole(s) }
	if project == "" || strings.HasPrefix(project, "-") || bad(project) || bad(reason) || strings.HasPrefix(name, "-") || bad(name) {
		return false
	}
	for _, p := range paths {
		if p == "" || strings.HasPrefix(p, "-") || bad(p) {
			return false
		}
	}
	return true
}

// LivePaths 는 살아 있는 정의의 범위 경로를 정렬 · 중복 제거한 목록이다 - 나무 사실에 물을 경로(마운트 리더 · 관측 리더가 같은
// 것을 묻는다).
func (s SubprojectScope) LivePaths() []string {
	var out []string
	for _, d := range s.Live {
		out = append(out, d.Paths...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// coversTop 은 최상위 이름 n 을 살아 있는 범위나 멤버 자리가 덮는가다: 범위 · 자리가 n 자신이거나 n 아래다(성분 경계 - `webapp` 은
// `web` 아래가 아니다). 가려진 정의는 덮지 않는다(성분 나무에 없다).
func (s SubprojectScope) coversTop(n string) bool {
	k := s.tree.kids[n]
	return k != nil && (len(k.at) > 0 || len(k.below) > 0 || k.seat != "" || len(k.seatsBelow) > 0)
}

// SubprojectDrift 는 낡음 판정이다. 순수 함수다. 정의가 없으면 nil(평시 비용 0 - 부르는 쪽은 git 을 안 읽는다). Branch 가 있으면
// 브랜치 몫만, 없으면 기본 브랜치 몫(가려짐 포함)이다. 결과는 driftLess 순이고 경로는 DriftPathsMax 로 잘렸다(칠 명령은 자르기 전
// 전체 범위로 지었다).
func SubprojectDrift(in DriftInput) []Drift {
	if len(in.Defs) == 0 {
		return nil
	}
	j := driftJudge{in: in, scope: SubprojectScopeOf(in.Project, in.Roster, in.Defs)}
	if in.Branch != nil {
		j.branchShare()
	} else {
		j.baseShare()
	}
	slices.SortFunc(j.out, driftCompare)
	for i := range j.out {
		if d := &j.out[i]; len(d.Paths) > DriftPathsMax {
			d.More = len(d.Paths) - DriftPathsMax
			d.Paths = d.Paths[:DriftPathsMax]
		}
	}
	return j.out
}

// DriftCounts 는 경고 · 아직 없음 · 미확인 수다. 자르기 **전** 전체 목록으로 센다(자른 뒤에 세면 잘린 미확인이 0 으로 읽힌다).
func DriftCounts(items []Drift) (warn, pending, unknown int) {
	for _, d := range items {
		switch d.Level {
		case DriftWarn:
			warn++
		case DriftInfo:
			pending++
		default:
			unknown++
		}
	}
	return warn, pending, unknown
}

// driftCompare 는 낡음 목록의 순서다: 종류(driftKindOrder) → 몫 → 정의 이름 → 경로열 전체 → 브랜치 → 사유. 동률을 입력 순서 ·
// map 순회에 맡기지 않는다.
func driftCompare(a, b Drift) int {
	if c := slices.Index(driftKindOrder, a.Kind) - slices.Index(driftKindOrder, b.Kind); c != 0 {
		return c
	}
	if c := strings.Compare(a.Share, b.Share); c != 0 {
		return c
	}
	if c := strings.Compare(a.Subproject, b.Subproject); c != 0 {
		return c
	}
	if c := slices.Compare(a.Paths, b.Paths); c != 0 {
		return c
	}
	if c := strings.Compare(a.Branch, b.Branch); c != 0 {
		return c
	}
	return strings.Compare(a.Why, b.Why)
}

// driftJudge 는 판정 한 번의 작업대다.
type driftJudge struct {
	in    DriftInput
	scope SubprojectScope
	out   []Drift
	// covered 는 이 판정의 옮김 제안이 덮는 새 최상위 이름 → 그 건의 자리(out 의 첨자)다.
	covered map[string]int
}

func (j *driftJudge) add(d Drift) int {
	j.out = append(j.out, d)
	return len(j.out) - 1
}

func (j *driftJudge) unknown(share, kind, sub string, paths []string, why string) {
	j.add(Drift{Share: share, Kind: kind, Level: DriftUnknown, Subproject: sub, Paths: sortedCopy(paths), Why: why})
}

// baseShare 는 기본 브랜치 몫이다.
func (j *driftJudge) baseShare() {
	in := j.in
	j.shadowed()
	if in.Tip.Err != "" {
		j.unknown(DriftShareBase, DriftTreeUnknown, "", nil, in.Tip.Err)
		return
	}
	tip := in.Tip.Facts
	for _, d := range j.scope.Live {
		var missing, refused, unseen []string
		pending := map[string][]string{}
		for _, p := range d.Paths {
			v, ok := tip.Present[p]
			switch {
			case !ok:
				refused = append(refused, p)
				continue
			case v:
				continue
			}
			br, seenAll := headsHave(in.Heads, p)
			switch {
			case len(br) > 0:
				pending[p] = br
			case !seenAll:
				unseen = append(unseen, p)
			default:
				missing = append(missing, p)
			}
		}
		if len(missing) > 0 {
			// 같은 정의에 못 물은 · 못 본 경로가 끼면 명령은 틀이다(그 경로가 아직 없음인지 모른다).
			j.scopeWarn(DriftShareBase, d, missing, len(missing) == len(d.Paths), in.Moves, append(slices.Clone(refused), unseen...))
		}
		if len(pending) > 0 {
			j.pending(d.Name, pending)
		}
		if len(refused) > 0 {
			j.unknown(DriftShareBase, DriftTreeUnknown, d.Name, refused, DriftWhyPathRefused)
		}
		if len(unseen) > 0 {
			j.unknown(DriftShareBase, DriftTreeUnknown, d.Name, unseen, in.Heads.unseenWhy())
		}
	}
	if !in.Base.Known {
		why := in.Base.Why
		if why == "" {
			why = DriftWhyNoBaseline
		}
		j.unknown(DriftShareBase, DriftTopUnknown, "", nil, why)
		if why == DriftWhyNoBaseline {
			// 기준을 남기는 명령도 대상 프로젝트를 싣는다(다른 프로젝트 화면에서 본 명령이 이 저장소의 기준을 바꾸지 않게). 사유는 사람이
			// 채운다 - 틀이다.
			j.out[len(j.out)-1].Fix = &DriftFix{Op: model.SubprojectAck, Project: in.Project, Template: true}
		}
		return
	}
	if tip.TopTruncated {
		j.unknown(DriftShareBase, DriftTopUnknown, "", nil, DriftWhyTopTrunc)
	}
	j.newTops(DriftShareBase, tip, func(n string) bool { return slices.Contains(in.Base.Top, n) }, false)
}

// branchShare 는 브랜치 몫이다: fork 에 있던 범위 경로를 HEAD 가 비웠나(끝에서 이미 없음 확정인 경로는 기본 브랜치 몫이 낸다), HEAD 가
// fork · 끝 어디에도 없던 최상위를 더했나.
func (j *driftJudge) branchShare() {
	in, b := j.in, j.in.Branch
	switch {
	case in.Tip.Err != "":
		j.unknown(DriftShareBranch, DriftTreeUnknown, "", nil, in.Tip.Err)
		return
	case b.Fork.Err != "":
		j.unknown(DriftShareBranch, DriftTreeUnknown, "", nil, DriftWhyForkUnread)
		return
	case b.Head.Err != "":
		j.unknown(DriftShareBranch, DriftTreeUnknown, "", nil, DriftWhyHeadUnread)
		return
	}
	fork, head, tip := b.Fork.Facts, b.Head.Facts, in.Tip.Facts
	moves := map[string]RenameObs{}
	for _, d := range j.scope.Live {
		moves[d.Name] = b.Renames
		var emptied, refused []string
		headHas, headAll := 0, true
		for _, p := range d.Paths {
			hv, hok := head.Present[p]
			switch {
			case !hok:
				refused, headAll = append(refused, p), false
				continue
			case hv:
				headHas++
				continue
			}
			fv, fok := fork.Present[p]
			tv, tok := tip.Present[p]
			switch {
			case !fok || !tok:
				refused = append(refused, p) // fork · 끝에서 못 물은 경로: 비웠는지 · 기본 몫인지 모른다
			case fv && tv:
				emptied = append(emptied, p)
			}
		}
		if len(emptied) > 0 {
			j.scopeWarn(DriftShareBranch, d, emptied, headHas == 0 && headAll, moves, refused)
		}
		if len(refused) > 0 {
			j.unknown(DriftShareBranch, DriftTreeUnknown, d.Name, refused, DriftWhyPathRefused)
		}
	}
	if fork.TopTruncated || tip.TopTruncated {
		// 잘린 fork · 끝 목록에 이름이 없다는 것은 「새 이름」의 증거가 아니다.
		j.unknown(DriftShareBranch, DriftTopUnknown, "", nil, DriftWhyTopTrunc)
		return
	}
	if head.TopTruncated {
		j.unknown(DriftShareBranch, DriftTopUnknown, "", nil, DriftWhyTopTrunc)
	}
	had := func(n string) bool {
		return topHas(fork, n) || topHas(tip, n) || (in.Base.Known && slices.Contains(in.Base.Top, n))
	}
	j.newTops(DriftShareBranch, head, had, true)
}

// headsHave 는 끝에 없는 경로 p 를 가진 선점 브랜치(이름순)와, 모든 선점 HEAD 에서 p 를 확인했나다(목록 실패 · 상한 밖 · 못 찾은
// 워크트리 · HEAD 축 오류 · 키 없음이 하나라도 있으면 거짓).
func headsHave(h HeadsObs, p string) (branches []string, seenAll bool) {
	seenAll = h.complete()
	for _, o := range h.Seen {
		if o.Obs.Err != "" {
			seenAll = false
			continue
		}
		v, ok := o.Obs.Facts.Present[p]
		switch {
		case !ok:
			seenAll = false
		case v:
			branches = append(branches, o.Branch)
		}
	}
	slices.Sort(branches)
	return slices.Compact(branches), seenAll
}

// pending 은 정의 하나의 「아직 없음」 한 건이다. 브랜치는 그 경로들을 가진 브랜치 가운데 이름순 첫째, 나머지는 수로.
func (j *driftJudge) pending(name string, at map[string][]string) {
	var paths, branches []string
	for p, br := range at {
		paths = append(paths, p)
		branches = append(branches, br...)
	}
	slices.Sort(branches)
	branches = slices.Compact(branches)
	j.add(Drift{Share: DriftShareBase, Kind: DriftScopePending, Level: DriftInfo, Subproject: name, Paths: sortedCopy(paths),
		Branch: branches[0], BranchMore: len(branches) - 1})
}

// scopeWarn 은 범위 경고 한 건(empty 또는 missing)과 그 칠 명령이다. 옮김 제안이 서면 구체 set(그 새 범위가 덮는 새 최상위는 Also),
// 아니면 set 틀과 rm 대안이다. unsure 가 있으면(같은 정의의 못 물은 경로) 제안이 서도 틀이다.
func (j *driftJudge) scopeWarn(share string, d model.Subproject, gone []string, empty bool, moves map[string]RenameObs, unsure []string) {
	kind := DriftScopeMissing
	if empty {
		kind = DriftScopeEmpty
	}
	item := Drift{Share: share, Kind: kind, Level: DriftWarn, Subproject: d.Name, Paths: sortedCopy(gone)}
	in := j.in
	if mv, ok := moves[d.Name]; ok && len(unsure) == 0 {
		if scope, reason, dests, ok := proposeMove(d, gone, mv, in); ok {
			item.Fix = &DriftFix{Op: model.SubprojectSet, Project: in.Project, Name: d.Name, Paths: scope, Rev: in.Rev, Reason: reason}
			i := j.add(item)
			if j.covered == nil {
				j.covered = map[string]int{}
			}
			for _, dst := range dests {
				if c := components(dst); len(c) > 0 {
					j.covered[c[0]] = i
				}
			}
			return
		}
	}
	item.Fix = &DriftFix{Op: model.SubprojectSet, Project: in.Project, Name: d.Name, Rev: in.Rev, Template: true}
	item.Alt = &DriftFix{Op: model.SubprojectRm, Project: in.Project, Name: d.Name, Rev: in.Rev, Template: true}
	j.add(item)
}

// newTops 는 tree 의 최상위 가운데 had 가 아니고 어느 살아 있는 범위 · 멤버 자리도 덮지 않는 이름마다 한 건이다(gitlink 는 뺀다).
// 옮김 제안이 덮는 이름은 그 건의 Also 로 간다. 정체성 증거가 못 되는 이름(unsureName - UTF-8 이 아니거나 치환 문자를 담은 이름)은
// **정체성 비교 전에** 미확인 한 건으로 모은다 - 치환값은 표시용이라 기준 · 정의 · fork 의 실제 `\uFFFD` 이름과 같아 보여도 같은 이름의
// 증거가 아니고, 거꾸로 깨진 이름을 승인한 기준(ack 는 치환값을 그대로 남긴다)이 나중에 생긴 실제 `\uFFFD` 이름을 가리지도 못한다.
func (j *driftJudge) newTops(share string, tree model.TreeFacts, had func(string) bool, afterLanding bool) {
	var lossy []string
	for _, t := range tree.Top {
		if t.Gitlink {
			continue
		}
		if unsureName(t) {
			lossy = append(lossy, t.Name)
			continue
		}
		if had(t.Name) || j.scope.coversTop(t.Name) {
			continue
		}
		if i, ok := j.covered[t.Name]; ok {
			j.out[i].Also = append(j.out[i].Also, t.Name)
			slices.Sort(j.out[i].Also)
			continue
		}
		fix := &DriftFix{Op: model.SubprojectAck, Project: j.in.Project, Reason: DriftAckReason, AfterLanding: afterLanding}
		fix.Template = !commandSafe(fix.Project, "", nil, fix.Reason)
		j.add(Drift{Share: share, Kind: DriftNewTop, Level: DriftWarn, Paths: []string{t.Name}, Fix: fix})
	}
	if len(lossy) > 0 {
		j.unknown(share, DriftTopUnknown, "", lossy, DriftWhyTopLossy)
	}
}

// shadowed 는 가려진 정의마다 한 건이다. 칠 명령은 같은 T0 의 원래 정의 · 명부로 지은 쓰기가 실제로 서는 것만 구체다: 멤버 자리와
// 겹친 경로를 뺀 나머지가 있으면 set(나머지), 없거나 이름이 겹쳤으면 rm.
func (j *driftJudge) shadowed() {
	in := j.in
	for _, sh := range j.scope.Shadowed {
		item := Drift{Share: DriftShareBase, Kind: DriftShadowed, Level: DriftWarn, Subproject: sh.Name, Shadow: &sh}
		rm := &DriftFix{Op: model.SubprojectRm, Project: in.Project, Name: sh.Name, Rev: in.Rev}
		item.Fix = rm
		if sh.Code == SubprojectNameTaken {
			rm.Reason = "이름 " + sh.Name + " 이 프로젝트 · 멤버 이름과 같아 지움(다른 이름으로 다시 set)"
		} else {
			rm.Reason = "멤버 " + sh.Member + " 자리와 겹쳐 지움"
			if rest := j.outsideSeats(sh.Name); len(rest) > 0 {
				reason := "멤버 " + sh.Member + " 자리와 겹친 경로를 뺌"
				if canon, err := CanonicalScope(rest); err == nil && slices.Equal(canon, rest) &&
					CheckSubprojectWrite(model.SubprojectSet, sh.Name, canon, in.Project, in.Roster, in.Defs) == nil {
					item.Fix = &DriftFix{Op: model.SubprojectSet, Project: in.Project, Name: sh.Name, Paths: canon, Rev: in.Rev, Reason: reason}
					item.Alt = rm
				}
			}
		}
		for _, f := range []*DriftFix{item.Fix, item.Alt} {
			if f != nil && !commandSafe(f.Project, f.Name, f.Paths, f.Reason) {
				f.Template = true
			}
		}
		j.add(item)
	}
}

// outsideSeats 는 정의 name 의 원래 범위 가운데 어느 멤버 자리와도 안 겹치는 경로다(정렬).
func (j *driftJudge) outsideSeats(name string) []string {
	i := slices.IndexFunc(j.in.Defs, func(d model.Subproject) bool { return d.Name == name })
	if i < 0 {
		return nil
	}
	var seats []string
	for _, m := range j.in.Roster.memberSeats() {
		seats = append(seats, strings.Join(m.comps, "/"))
	}
	var rest []string
	for _, p := range j.in.Defs[i].Paths {
		if len(OverlapPairs([]string{p}, seats)) == 0 {
			rest = append(rest, p)
		}
	}
	return sortedCopy(rest)
}

// proposeMove 는 정의 d 의 비운 경로 gone 을 옮김 재료 mv 로 옮겨 적은 새 범위를 짓는다. 순수 함수다. 서는 조건(하나라도 어긋나면
// ok 거짓 - 부르는 쪽은 틀로 내린다):
//   - 재료를 읽었다(mv.Err 없음).
//   - 비운 경로 p 마다 그 아래(자신 포함)의 옮김 쌍이 하나 이상이고, 치환값 이름(Lossy) · 모호한 짝(Ambiguous - 같은 내용의 목적지가
//     둘 이상이라 git 이 고른 짝이 후보 하나일 뿐)이 끼지 않았고, 짝 없이 지워진 경로가 없다(부분 옮김은 폴더 이동의 증명이 아니다).
//   - 쌍마다 목적지 접두(src = p/rest → dst = d/rest 의 d, src = p → dst)가 정확히 하나다(동률을 고르지 않는다).
//   - 새 범위가 원문 그대로 CanonicalScope 를 지나고(정리해 달라지면 안 된다), 같은 T0 의 정의 전부 · 명부로 CheckSubprojectWrite
//     를 지나며, CLI 파서가 그대로 받는 인자다(commandSafe).
//
// 사유는 moveReason 이 서버 상한(SubprojectReasonMax) 안에서 짓는다. dests 는 새 목적지들이다(덮는 새 최상위를 Also 로 돌리는 데 쓴다).
func proposeMove(d model.Subproject, gone []string, mv RenameObs, in DriftInput) (scope []string, reason string, dests []string, ok bool) {
	if mv.Err != "" {
		return nil, "", nil, false
	}
	to := map[string]string{}
	var moves [][2]string
	for _, p := range sortedCopy(gone) {
		under := func(x string) bool { return x == p || strings.HasPrefix(x, p+"/") }
		for _, del := range mv.Renames.Deleted {
			if under(del) {
				return nil, "", nil, false
			}
		}
		dst := ""
		for _, r := range mv.Renames.Pairs {
			if !under(r.From) {
				continue
			}
			if r.Lossy || r.Ambiguous {
				return nil, "", nil, false
			}
			cand := r.To
			if r.From != p {
				rest := r.From[len(p):] // "/…"
				if !strings.HasSuffix(r.To, rest) || len(r.To) == len(rest) {
					return nil, "", nil, false
				}
				cand = r.To[:len(r.To)-len(rest)]
			}
			if dst != "" && cand != dst {
				return nil, "", nil, false
			}
			dst = cand
		}
		if dst == "" || dst == p {
			return nil, "", nil, false
		}
		to[p] = dst
		dests = append(dests, dst)
		moves = append(moves, [2]string{p, dst})
	}
	raw := make([]string, 0, len(d.Paths))
	for _, p := range d.Paths {
		if q, moved := to[p]; moved {
			p = q
		}
		raw = append(raw, p)
	}
	slices.Sort(raw)
	canon, err := CanonicalScope(raw)
	reason = moveReason(moves)
	if err != nil || !slices.Equal(canon, raw) ||
		CheckSubprojectWrite(model.SubprojectSet, d.Name, canon, in.Project, in.Roster, in.Defs) != nil ||
		!commandSafe(in.Project, d.Name, canon, reason) {
		return nil, "", nil, false
	}
	return canon, reason, dests, true
}

// moveReason 은 옮김 제안의 사유다: 「p 를 d 로 옮김」을 ` · ` 로 잇되 서버 상한(SubprojectReasonMax rune) 안에서 앞에서부터 들어가는
// 만큼만 싣고 나머지는 「외 n곳」으로 센다. 하나도 안 들어가면(경로 둘이 상한에 가깝다) 경로 없이 수만 적는다 - 경로 열 전체를 이으면
// 서버가 구체 명령을 거절한다.
func moveReason(moves [][2]string) string {
	more := func(n int) string {
		if n == 0 {
			return ""
		}
		return " 외 " + strconv.Itoa(n) + "곳"
	}
	fits := func(s string) bool { return utf8.RuneCountInString(s) <= SubprojectReasonMax }
	var parts []string
	for i, m := range moves {
		next := append(slices.Clone(parts), m[0]+" 를 "+m[1]+" 로 옮김")
		if !fits(strings.Join(next, " · ") + more(len(moves)-i-1)) {
			break
		}
		parts = next
	}
	if len(parts) == 0 {
		return "범위 경로 " + strconv.Itoa(len(moves)) + "개를 옮김"
	}
	return strings.Join(parts, " · ") + more(len(moves)-len(parts))
}

// topHas 는 나무 최상위에 이름 n 이 있나다(gitlink 포함). 정체성 증거가 못 되는 이름(unsureName)은 n 과 글이 같아도 안 센다.
func topHas(f model.TreeFacts, n string) bool {
	return slices.ContainsFunc(f.Top, func(t model.TreeName) bool { return !unsureName(t) && t.Name == n })
}

// unsureName 은 최상위 이름 t 가 정체성(기준 · 정의 · fork · 끝과 같은 이름인가)의 증거가 못 되는가다: UTF-8 이 아니어서 치환했거나
// (Lossy), 글에 치환 문자 U+FFFD 를 담았다. 후자는 실제 이름이어도 ack 기준 · 다른 쪽에 남은 치환값과 글로 구별되지 않는다.
func unsureName(t model.TreeName) bool {
	return t.Lossy || strings.ContainsRune(t.Name, utf8.RuneError)
}

func sortedCopy(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	out := slices.Clone(s)
	slices.Sort(out)
	return slices.Compact(out)
}
