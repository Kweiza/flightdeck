package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/observe"
)

// `fd observe --tally [--days N] [--json]` - 이 기기 관측 장부(observe.AppendLedger)의 요약과 D1~D5 판정(설계 「관측 그림자」 7.3).
// 설정의 서버 항목마다(목적지마다) 그 장부를 읽는다. 읽기만 한다 - 디렉토리 · 파일 · 잠금을 만들지 않고 git · 네트워크 0 이다.
//
// 창은 서버 그림자와 같은 규칙이다(judge.ShadowReadWindow - 기본 7일 · 1~14일, 덮음 문턱 절대 6일 judge.Covered). 맥이 자서 7일 창의
// 덮음이 6일에 못 미치면 창을 넓혀(최대 14일) 6일을 채운다. 대상별 줄(D2 · D3 · D4)은 운영(ops)과 실험실(lab)을 따로 판정하고, 기본값
// 근거는 기기 줄(D1 · D5)과 ops 줄뿐이다(judge.DeviceOverall).
//
// 종료: 0 = 기본값 근거 줄이 모두 통과, 1 = 미달, 2 = 사용법, 3 = 판정 불가(장부 · 상태 파일을 다 못 읽음 · 서버 항목 없음 포함),
// 4 = 설정을 못 읽음. 서버 항목이 여럿이면 1 > 3 > 0.
const (
	obsTallyPass      = 0
	obsTallyFail      = 1
	obsTallyUsage     = 2
	obsTallyUndecided = 3
	obsTallyConfig    = 4
)

// obsTallyOut 은 --json 의 서버 하나다.
type obsTallyOut struct {
	Server string            `json:"server"`
	Dest   string            `json:"dest"`
	Error  string            `json:"error,omitempty"`
	Sum    observe.LedgerSum `json:"summary"`
}

func runObserveTally(args []string, env func(string) (string, bool), home string, now time.Time, out io.Writer) int {
	fs := flag.NewFlagSet("observe --tally", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Bool("tally", true, "")
	days := fs.Int("days", judge.ShadowReadDaysDefault, "")
	asJSON := fs.Bool("json", false, "")
	perr := fs.Parse(args)
	from, to, werr := judge.ShadowReadWindow(*days, time.Time{}, now)
	if perr != nil || fs.NArg() > 0 || werr != nil {
		fmt.Fprintf(out, "사용법: fd observe --tally [--days 1~%d] [--json]\n", judge.ShadowReadDaysMax)
		return obsTallyUsage
	}
	root := obsRoot(env, home)
	path, _ := ConfigPath(env, home)
	cfg, _, warn, broken := readConfig(path)
	if broken {
		fmt.Fprintf(out, "fd observe --tally: 설정을 못 읽었다 - %s\n", warn)
		return obsTallyConfig
	}
	var outs []obsTallyOut
	for _, e := range cfg.Servers {
		dest, ok := AttachDest(serverURL(e))
		if !ok {
			continue
		}
		a := observe.NewLedgerAgg(from, to)
		o := obsTallyOut{Server: e.Name, Dest: dest}
		if err := observe.ReadLedger(root, observe.DestKey(dest), a); err != nil {
			o.Error = "ledger_read_failed"
		}
		o.Sum = a.Finish()
		outs = append(outs, o)
	}
	code := obsTallyUndecided
	for i, o := range outs {
		c := obsTallyCode(o.Sum.Verdict)
		if i == 0 || c == obsTallyFail || c == obsTallyUndecided && code == obsTallyPass {
			code = c
		}
	}
	if *asJSON {
		for _, o := range outs {
			b, _ := json.Marshal(o)
			fmt.Fprintln(out, string(b))
		}
		return code
	}
	if len(outs) == 0 {
		fmt.Fprintln(out, "기기 관측 장부: 설정에 서버 항목이 없다")
		return code
	}
	for _, o := range outs {
		for _, l := range obsTallyLines(o) {
			fmt.Fprintln(out, l)
		}
	}
	return code
}

// obsTallyCode 는 전체 판정의 종료 코드다. 순수 함수다.
func obsTallyCode(verdict string) int {
	switch verdict {
	case judge.VerdictPass:
		return obsTallyPass
	case judge.VerdictFail:
		return obsTallyFail
	}
	return obsTallyUndecided
}

var obsDeviceRowNames = map[string]string{
	judge.DevRowGit: "기기 분당 git p95", judge.DevRowWait: "활동 대상 대기 p95", judge.DevRowSync: "요청 전 관측 빠짐",
	judge.DevRowStale: "stale_seq · seq_reused", judge.DevRowCPU: "agent 평균 CPU",
}

// obsDeviceScopeNames 는 줄 범위의 낱말이다(실험실은 기본값 근거가 아니다 - 판정 줄에 그렇게 찍는다).
var obsDeviceScopeNames = map[string]string{judge.DeviceScopeDevice: "기기", judge.DeviceScopeOps: "ops", judge.DeviceScopeLab: "lab"}

// obsDeviceRowValue 는 기기 줄 하나의 값 · 기준 글이다(분모를 늘 함께). 순수 함수다.
func obsDeviceRowValue(r judge.ShadowRow) (val, bound string) {
	den := " (분모 " + num(r.Den) + ")"
	switch r.Kind {
	case "count_p95":
		bound = "≤" + strconv.FormatFloat(r.Bound, 'f', -1, 64) + "회"
		if r.Den == 0 {
			return "-" + den, bound
		}
		return strconv.FormatFloat(r.Value, 'f', -1, 64) + "회 (분모 " + num(r.Den) + "분)", bound
	case "p95":
		bound = "≤" + secs(r.Bound)
		if r.Den == 0 {
			return "-" + den, bound
		}
		return secs(r.Value) + den, bound
	case "rate_max":
		bound = "≤" + strconv.FormatFloat(r.Bound*100, 'f', -1, 64) + "%"
		if r.Den == 0 {
			return "-" + den, bound
		}
		return pct(r.Value) + " · " + num(r.Num) + "건" + den, bound
	case "cpu_max":
		bound = "<" + strconv.FormatFloat(r.Bound*100, 'f', -1, 64) + "%"
		if r.Den == 0 {
			return "- (cpu 줄 0)", bound
		}
		return pct(r.Value) + " (cpu 줄 " + num(r.Den) + ")", bound
	}
	return num(r.Num) + "건" + den, "=0"
}

func countsLine(m map[string]int64) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var parts []string
	for _, k := range keys {
		name := k
		if name == "" {
			name = "-"
		}
		parts = append(parts, name+" "+num(m[k]))
	}
	if len(parts) == 0 {
		return "없음"
	}
	return strings.Join(parts, " · ")
}

// rateOf 는 num/den 의 백분율 글이다(분모 0 이면 -). 순수 함수다.
func rateOf(n, den int64) string {
	if den <= 0 {
		return "-"
	}
	return pct(float64(n) / float64(den))
}

// obsTallyLines 는 서버 하나의 장부 요약 줄들이다. 순수 함수다(골든 시험).
func obsTallyLines(o obsTallyOut) []string {
	s := o.Sum
	out := []string{fmt.Sprintf("■ 기기 관측 장부  서버 %s · %s · %s ~ %s UTC · 창 %s · 덮음 %s / 필요 %s", o.Server, o.Dest, utcStamp(s.From),
		utcStamp(s.To), span(s.WindowS), span(s.CoverageS), span(judge.CoverageMinS))}
	if o.Error != "" {
		out = append(out, "  ! 장부 · 상태 파일을 다 못 읽었다("+o.Error+", 못 읽은 파일 "+num(s.ReadFailed)+") - 모든 줄 판정 불가")
	}
	out = append(out, fmt.Sprintf("  줄 %s · agent 시작 %s · 상한 걸린 날 %s · 잃은 줄 %s · 못 읽은 줄 %s · 모르는 판 줄 %s · 장부에 없는 상태 기록 %s · "+
		"옛 판 기록 %s", num(s.Lines), num(s.Boots), num(s.Caps), num(s.Lost), num(s.Bad), num(s.Foreign), num(s.Unledgered), num(s.Mixed)))
	if s.Unledgered > 0 || s.Foreign > 0 || s.Mixed > 0 {
		out = append(out, "  ! 옛 판(장부를 모르는 fd)이 관측했거나 장부 쓰기가 실패했다 - D1 · D2~D4 는 측정 불가")
	}
	out = append(out, "  시도(계기별): "+countsLine(s.Tries))
	out = append(out, "  건너뜀(사유별): "+countsLine(s.Skips))
	out = append(out, fmt.Sprintf("  git: 합 %s · git 이 돈 분 %s · 분당 p95 %s · 최대 %s · %d 넘는 분 %s", num(s.GitTotal), num(s.GitMinutes),
		num(s.GitP95), num(s.GitMax), judge.DeviceGitHot, rateOf(s.GitHot, s.GitMinutes)))
	out = append(out, fmt.Sprintf("  agent cpu 표본 %s · 긴 구간(잠듦 · 멈춤)이라 덮음 · CPU 에서 뺀 표본 %s", num(s.CPULines), num(s.CPUGaps)))
	for _, name := range judge.DeviceScopes {
		sc := s.Scopes[name]
		if sc == nil {
			continue
		}
		out = append(out, fmt.Sprintf("  [%s] agent 올림 %s · 활동 대상 %s", name, num(sc.Sends), num(sc.WaitN)))
		out = append(out, fmt.Sprintf("  [%s] 요청 전 관측 %s: %s · 신선함 뺀 빠짐 %s (분모 %s, 보고만)", name, num(sc.SyncN), countsLine(sc.Sync),
			rateOf(sc.SyncMissed, sc.SyncN-sc.SyncFresh), num(sc.SyncN-sc.SyncFresh)))
		out = append(out, fmt.Sprintf("  [%s] 순번을 잰 답 %s · stale_seq %s · obs_seq_reused %s · 순번 판정 없는 답 %s · 결과 모름 %s", name,
			num(sc.SeqChecked), num(sc.StaleSeq), num(sc.SeqReused), num(sc.SeqOther), num(sc.SeqUnknown)))
	}
	out = append(out, "  기준 - 기본값 근거는 기기 · ops 줄(lab 줄은 보고만)")
	for _, r := range s.Rows {
		val, bound := obsDeviceRowValue(r)
		v := word(obsVerdictWords, r.Verdict)
		if r.Why != "" && r.Why != judge.CritBelow {
			v += "(" + word(obsWhyWords, r.Why) + ")"
		}
		out = append(out, strings.TrimRight(fmt.Sprintf("  %-3s %-4s %-22s %-34s %-7s %s", strings.SplitN(r.ID, "/", 2)[0],
			word(obsDeviceScopeNames, r.Scope), word(obsDeviceRowNames, r.ID), val, bound, v), " "))
	}
	verdict := "판정(기기 · ops): " + word(obsVerdictWords, s.Verdict)
	if s.Why != "" {
		verdict += "(" + s.Why + ")"
	}
	return append(out, "  "+verdict)
}
