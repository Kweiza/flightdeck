package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/url"
	"os/exec"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
)

// fd doctor --observations [--project P] [--days N] [--resolve] - 관측 그림자 절만 낸다(설계 「관측 그림자」 - 읽는 도구).
//
// 합산 · 기준 판정은 서버(judge 한 자리)가 하고 여기서는 그 결과를 표로만 그린다(obsShadowLines - 순수 함수). 비율 · 분위수마다 분모를 함께
// 찍고, 판정 불가는 그 까닭을 찍는다(통과로 접지 않는다). 서버 오류는 상태 숫자 · 알려진 코드만(diagOf).
//
// --resolve 는 최근 불일치의 지문을 **이 기기의 저장소**에서 같은 식(judge.ShadowFP)으로 맞춰 원문을 이 화면에만 찍는다. 서버에 보내는 것은
// 같은 GET 하나다 - 원문 · 지문 어느 것도 요청에 싣지 않는다.

// obsShadowPath 는 GET 경로다(질의는 project · days 만 - 원문이 없다).
func obsShadowPath(project string, days int) string {
	q := url.Values{"project": {project}}
	if days > 0 {
		q.Set("days", strconv.Itoa(days))
	}
	return "/api/v1/observations/shadow?" + q.Encode()
}

func (a *App) runDoctorObservations(ctx context.Context, project string, days int, resolve bool, out io.Writer) int {
	if project == "" {
		project = a.proj.ID
	}
	fmt.Fprintln(out, "■ 관측 그림자")
	if project == "" {
		fmt.Fprintln(out, "  ! 프로젝트를 모른다 - --project 로 준다")
		return 2
	}
	raw, err := a.cli.ReadFresh(ctx, obsShadowPath(project, days))
	if err != nil {
		fmt.Fprintf(out, "  ! 관측 그림자를 못 읽었다 - %s\n", diagOf(err))
		return 1
	}
	var sum judge.ShadowSummary
	if err := json.Unmarshal(raw, &sum); err != nil || sum.V != judge.ShadowReadVersion {
		fmt.Fprintln(out, "  ! 관측 그림자 응답을 못 읽었다(서버 판이 다르다 - fd doctor 로 판을 본다)")
		return 1
	}
	for _, l := range obsShadowLines(sum) {
		fmt.Fprintln(out, l)
	}
	if resolve {
		dir := a.proj.Worktree
		if dir == "" {
			dir = a.proj.Path
		}
		for _, l := range obsResolveLines(sum, localShadowRaws(ctx, dir)) {
			fmt.Fprintln(out, l)
		}
	}
	return 0
}

// 낱말 표 - 줄 id · 판정 · 까닭 코드마다(서버가 닫힌 목록으로 낸다, 모르는 것은 코드 그대로).
var (
	obsRowNames = map[string]string{
		"S1/worktrees": "워크트리 집합", "S1/head": "head", "S1/branch": "브랜치", "S1/default_tip": "기본 로컬 끝",
		"S2/uncommitted": "미커밋 ≤30초", "S2/precise": "미커밋 파일 단위", "S3/pure": "fork·changed·ahead 다름", "S3/tree": "나무 다름",
		"S3/changed_delta": "changed_delta", "S4a/wrong": "pick 놓침 wrong", "S4b/aged": "pick 놓침 aged",
		"S5/other_unknown": "other 기기 몫 미확인", "S6/other_active_age": "other active 관측 나이 p95",
		"S7/age_at_load_mount": "수신 나이 p95 mount", "S7/age_at_load_other": "수신 나이 p95 other",
		"S8/global_lock_p95": "전역 잠금 대기 p95", "S8/not_acquired": "잠금 못 얻음",
	}
	obsVerdictWords = map[string]string{judge.VerdictPass: "통과", judge.VerdictFail: "미달", judge.VerdictUndecided: "판정 불가",
		judge.VerdictNA: "n/a"}
	obsWhyWords = map[string]string{
		judge.CritScope: "범위 밖", judge.CritNoTree: "서브 프로젝트 정의 0", judge.CritTruncated: "줄 상한 넘침",
		judge.CritBadLine: "못 읽은 줄", judge.CritCoverage: "덮음 모자람", judge.CritZero: "분모 0", judge.CritMin: "최솟값 미달",
		judge.CritBalance: "예정 ≠ 합", judge.CritExcluded: "제외 > 5%", judge.CritPickExcluded: "superseded > 1%",
		judge.CritOverBuckets: "마지막 칸 밖", judge.CritMixed: "옛 판 섞임", judge.CritLedgerCap: "장부 하루 상한",
		judge.CritLedgerRead: "장부 못 읽음", judge.CritLedgerLost: "장부 쓰기가 잃은 줄",
	}
)

func word(m map[string]string, k string) string {
	if w, ok := m[k]; ok {
		return w
	}
	return k
}

// num 은 천 단위 쉼표를 찍은 정수다.
func num(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

func pct(v float64) string {
	return strconv.FormatFloat(math.Floor(v*10000)/100, 'f', 2, 64) + "%"
}

func secs(v float64) string {
	if v < 1 {
		return strconv.FormatFloat(v*1000, 'f', -1, 64) + "ms"
	}
	return strconv.FormatFloat(v, 'f', -1, 64) + "초"
}

func span(s int64) string {
	d, h := s/86400, (s%86400)/3600
	switch {
	case d > 0:
		return fmt.Sprintf("%d일 %d시간", d, h)
	case h > 0:
		return fmt.Sprintf("%d시간 %d분", h, (s%3600)/60)
	}
	return fmt.Sprintf("%d분", s/60)
}

// utcStamp 는 RFC3339 시각을 「월-일 시:분」(UTC)으로 줄인다(못 읽으면 그대로).
func utcStamp(v string) string {
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t.UTC().Format("01-02 15:04")
	}
	return v
}

// obsRowValue 는 줄 하나의 값 · 기준 글이다(분모를 늘 함께).
func obsRowValue(r judge.ShadowRow) (val, bound string) {
	den := " (분모 " + num(r.Den) + ")"
	switch r.Kind {
	case "rate_min", "rate_max":
		op := map[string]string{"rate_min": "≥", "rate_max": "≤"}[r.Kind]
		bound = op + strings.TrimSuffix(strings.TrimSuffix(strconv.FormatFloat(r.Bound*100, 'f', 2, 64), "0"), ".0") + "%"
		if r.Den == 0 {
			return "-" + den, bound
		}
		return pct(r.Value) + " · " + num(r.Num) + "건" + den, bound
	case "p95":
		bound = "≤" + secs(r.Bound)
		switch {
		case r.Den == 0:
			return "-" + den, bound
		case r.Over:
			return "마지막 칸 밖" + den, bound
		}
		return "≤ " + secs(r.Value) + den, bound
	}
	return num(r.Num) + "건" + den, "=0"
}

// obsShadowLines 는 관측 그림자 절의 줄들이다. 순수 함수다(골든 시험).
func obsShadowLines(s judge.ShadowSummary) []string {
	var out []string
	head := fmt.Sprintf("  %s(%s) · %s ~ %s UTC · 덮음 %s / 필요 %s(창 %s)", s.Project, s.Scope, utcStamp(s.From), utcStamp(s.Until),
		span(s.CoverageS), span(judge.CoverageMinS), span(s.WindowS))
	if len(s.Servers) > 0 {
		head += " · 판 " + strings.Join(s.Servers, ", ")
	}
	out = append(out, head)
	if !s.Enabled {
		out = append(out, "  ! 지금 서버의 그림자가 꺼져 있다(FD_OBS_SHADOW) - 아래는 원장에 남은 배치다")
	}
	if s.Truncated {
		out = append(out, fmt.Sprintf("  ! 줄이 상한(%s)을 넘었다 - 모든 줄이 판정 불가다(--days 를 줄인다)", num(judge.ShadowReadLinesMax)))
	}
	if s.BadLines > 0 {
		out = append(out, fmt.Sprintf("  ! 못 읽은 줄 %s - 모든 줄이 판정 불가다", num(s.BadLines)))
	}
	if len(s.MountFPs) > 1 {
		out = append(out, fmt.Sprintf("  ! 창 안에 마운트 기기가 %d 개다(FD_OBS_SHADOW 가 바뀌었다)", len(s.MountFPs)))
	}
	var other []string
	for v, n := range s.OtherV {
		other = append(other, "shadow_v "+v+" "+num(n)+"줄")
	}
	slices.Sort(other)
	if len(other) > 0 {
		out = append(out, "  다른 판 줄(합산 밖): "+strings.Join(other, " · "))
	}
	out = append(out, fmt.Sprintf("  배치 %s · 읽은 줄 %s · 다시 쓰인 줄 %s(한 번만 셈)", num(s.Batches), num(s.Lines), num(s.Duplicates)))
	t := s.Tally
	if t == nil {
		t = judge.NewShadowTally()
	}
	out = append(out, fmt.Sprintf("  %-18s %8s %8s %12s %6s %7s %5s  %s", "축", "예정", "일치", "다름(moved)", "실패", "미실행", "유실", "일치율(분모)"))
	row := func(name string, c judge.ShadowAxisCount) {
		lost, ok := c.Balance()
		lostS := num(lost)
		if !ok {
			lostS = "맞지 않음"
		}
		var nr int64
		for _, v := range c.NotRun {
			nr += v
		}
		rate := "-"
		if d := c.Equal + c.Differ; d > 0 {
			rate = pct(float64(c.Equal)/float64(d)) + " (" + num(d) + ")"
		}
		out = append(out, fmt.Sprintf("  %-18s %8s %8s %12s %6s %7s %5s  %s", name, num(c.Planned), num(c.Equal),
			num(c.Differ)+"("+num(c.Moved)+")", num(c.FailObs+c.FailMount), num(nr), lostS, rate))
	}
	for _, a := range judge.ShadowAxes {
		c := judge.ShadowAxisCount{}
		if p := t.Pairs[a]; p != nil {
			c = *p
		}
		row(a, c)
	}
	row("precise", t.Precise)
	keys := make([]string, 0, len(t.Pick))
	for k := range t.Pick {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		c := t.Pick[k]
		var unk int64
		for _, v := range c.Unknown {
			unk += v
		}
		line := fmt.Sprintf("  pick 기기 몫 %s: %s · 신선 %s · 조용함 %s · 미확인 %s(unseen %s) · 덮인 버전 %s", k, num(c.Devices), num(c.Fresh),
			num(c.Quiet), num(unk), num(c.Unknown[judge.WhyUnseen]), num(c.Superseded))
		if up, over, ok := judge.ShadowHistUpper(judge.ShadowAgeBuckets, c.Age.Buckets, c.Age.Count, judge.ShadowQuantile); ok {
			if over {
				line += " · 나이 p95 마지막 칸 밖"
			} else {
				line += " · 나이 p95 ≤ " + secs(up)
			}
			line += " (분모 " + num(c.Age.Count) + ")"
		}
		out = append(out, line)
	}
	out = append(out, fmt.Sprintf("  pick 마운트 양성 비교 가능(git 몫) %s · 발자국만 %s(분모 밖) · 놓침 wrong %s · aged %s · 해상도 %s",
		num(t.MountPositiveComparable), num(t.FootprintPositive), num(t.Missed[judge.MissWrong]), num(t.Missed[judge.MissAged]),
		num(t.Missed[judge.MissResolution])))
	if s.Server.PoolWaits > 0 {
		out = append(out, fmt.Sprintf("  풀 대기 %s번 · 평균 %s(보고 전용)", num(s.Server.PoolWaits), secs(s.Server.PoolWaitS/float64(s.Server.PoolWaits))))
	} else {
		out = append(out, "  풀 대기 0번(보고 전용)")
	}
	out = append(out, "  기준")
	for _, r := range s.Rows {
		val, bound := obsRowValue(r)
		v := word(obsVerdictWords, r.Verdict)
		if r.Why != "" && r.Why != judge.CritBelow {
			v += "(" + word(obsWhyWords, r.Why) + ")"
		}
		if r.Scope == "lab" && r.Verdict != judge.VerdictNA {
			v += " · 실험실 근거"
		}
		if r.Verdict == judge.VerdictNA {
			out = append(out, fmt.Sprintf("  %-4s %s · %s", strings.SplitN(r.ID, "/", 2)[0], word(obsRowNames, r.ID), v))
			continue
		}
		out = append(out, strings.TrimRight(fmt.Sprintf("  %-4s %-26s %-34s %-8s %s", strings.SplitN(r.ID, "/", 2)[0], word(obsRowNames, r.ID), val,
			bound, v), " "))
	}
	verdict := "판정: " + word(obsVerdictWords, s.Verdict)
	if s.Why != "" {
		verdict += "(" + s.Why + ")"
	}
	out = append(out, "  "+verdict)
	if len(s.Recent) > 0 {
		out = append(out, fmt.Sprintf("  최근 불일치 %d건 - 원문은 그 기기의 저장소에서 --resolve 로 이 화면에만", len(s.Recent)))
	}
	return out
}

// obsResolveLines 는 최근 불일치의 지문을 로컬 원문 raws 로 맞춘 줄들이다. 순수 함수다. 못 맞춘 지문은 지문 그대로 둔다(다른 기기 · 지금 없는 경로).
func obsResolveLines(s judge.ShadowSummary, raws []string) []string {
	byFP := map[string]string{}
	for _, r := range raws {
		byFP[judge.ShadowFP(s.Project, r)] = r
	}
	name := func(fp string) string {
		if r, ok := byFP[fp]; ok {
			return strconv.Quote(r)
		}
		return fp
	}
	names := func(fps []string) string {
		out := make([]string, len(fps))
		for i, fp := range fps {
			out[i] = name(fp)
		}
		return strings.Join(out, ", ")
	}
	out := []string{fmt.Sprintf("  되짚기(이 기기 저장소의 원문 %s개로 맞춤 - 서버에 안 보낸다)", num(int64(len(raws))))}
	matched := 0
	for _, d := range s.Recent {
		line := fmt.Sprintf("    %s %s/%s %s", d.At, d.Axis, d.Class, d.Role)
		if d.WorktreeFP != "" {
			line += " 워크트리 " + name(d.WorktreeFP)
			if _, ok := byFP[d.WorktreeFP]; ok {
				matched++
			}
		}
		line += fmt.Sprintf(" · 관측 %d · 마운트 %d · 관측에만 %d · 마운트에만 %d", d.NObs, d.NMount, d.NOnlyObs, d.NOnlyMount)
		if len(d.OnlyObsFP) > 0 {
			line += " · 관측에만 [" + names(d.OnlyObsFP) + "]"
		}
		if len(d.OnlyMountFP) > 0 {
			line += " · 마운트에만 [" + names(d.OnlyMountFP) + "]"
		}
		if d.Reason != "" {
			line += " · " + d.Reason
		}
		out = append(out, line)
	}
	if len(s.Recent) == 0 {
		out = append(out, "    최근 불일치 없음")
	} else {
		out = append(out, fmt.Sprintf("    워크트리 맞춤 %d/%d", matched, len(s.Recent)))
	}
	return out
}

// localShadowRaws 는 dir 저장소에서 지문을 맞춰 볼 원문 후보다: 워크트리 경로 · 브랜치 이름 · 각 워크트리의 추적 · 미추적 파일과 그 디렉토리
// (`d/` 꼴 - 미커밋이 디렉토리로 접혀 올 때). 못 읽은 것은 건너뛴다(되짚기는 보조라 실패가 진단을 막지 않는다). 이 기기 안에서만 쓴다.
func localShadowRaws(ctx context.Context, dir string) []string {
	if dir == "" {
		return nil
	}
	git := func(d string, args ...string) []string {
		cmd := exec.CommandContext(ctx, gitBinName, append([]string{"-C", d}, args...)...)
		var o bytes.Buffer
		cmd.Stdout = &o
		if cmd.Run() != nil {
			return nil
		}
		return strings.FieldsFunc(o.String(), func(r rune) bool { return r == 0 || r == '\n' })
	}
	set := map[string]bool{}
	var wts []string
	for _, l := range git(dir, "worktree", "list", "--porcelain") {
		if p, ok := strings.CutPrefix(l, "worktree "); ok {
			wts = append(wts, p)
			set[p] = true
		}
	}
	for _, b := range git(dir, "for-each-ref", "--format=%(refname:short)", "refs/heads") {
		set[b] = true
	}
	for _, wt := range wts {
		for _, f := range git(wt, "ls-files", "-z", "-co", "--exclude-standard") {
			set[f] = true
			for d := path.Dir(f); d != "." && d != "/"; d = path.Dir(d) {
				set[d+"/"] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
