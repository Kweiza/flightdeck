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

const obsTallyDaysDefault = 7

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
	days := fs.Int("days", obsTallyDaysDefault, "")
	asJSON := fs.Bool("json", false, "")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 || *days < 1 || *days > observe.LedgerKeepDays {
		fmt.Fprintf(out, "사용법: fd observe --tally [--days 1~%d] [--json]\n", observe.LedgerKeepDays)
		return 2
	}
	root := obsRoot(env, home)
	path, _ := ConfigPath(env, home)
	cfg, _, _ := LoadConfig(path)
	from := now.Add(-time.Duration(*days) * 24 * time.Hour)
	var outs []obsTallyOut
	for _, e := range cfg.Servers {
		dest, ok := AttachDest(serverURL(e))
		if !ok {
			continue
		}
		a := observe.NewLedgerAgg(from, now)
		o := obsTallyOut{Server: e.Name, Dest: dest}
		if err := observe.ReadLedger(root, observe.DestKey(dest), a); err != nil {
			o.Error = "ledger_read_failed"
		}
		o.Sum = a.Finish()
		outs = append(outs, o)
	}
	if *asJSON {
		for _, o := range outs {
			b, _ := json.Marshal(o)
			fmt.Fprintln(out, string(b))
		}
		return 0
	}
	if len(outs) == 0 {
		fmt.Fprintln(out, "기기 관측 장부: 설정에 서버 항목이 없다")
		return 0
	}
	for _, o := range outs {
		for _, l := range obsTallyLines(o) {
			fmt.Fprintln(out, l)
		}
	}
	return 0
}

var obsDeviceRowNames = map[string]string{
	judge.DevRowGit: "기기 분당 git p95", judge.DevRowWait: "활동 대상 대기 p95", judge.DevRowSync: "요청 전 관측 빠짐",
	judge.DevRowStale: "stale_seq · seq_reused", judge.DevRowCPU: "agent 평균 CPU",
}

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

// obsTallyLines 는 서버 하나의 장부 요약 줄들이다. 순수 함수다(골든 시험).
func obsTallyLines(o obsTallyOut) []string {
	s := o.Sum
	cov := "-"
	if s.WindowS > 0 {
		cov = pct(float64(s.CoverageS) / float64(s.WindowS))
	}
	out := []string{fmt.Sprintf("■ 기기 관측 장부  서버 %s · %s · %s ~ %s UTC · 덮음 %s / %s (%s)", o.Server, o.Dest, utcStamp(s.From), utcStamp(s.To),
		span(s.CoverageS), span(s.WindowS), cov)}
	if o.Error != "" {
		out = append(out, "  ! 장부를 다 못 읽었다("+o.Error+")")
	}
	out = append(out, fmt.Sprintf("  줄 %s · agent 시작 %s · 상한 줄 %s · 못 읽은 줄 %s · 모르는 판 줄 %s · 장부에 없는 상태 기록 %s", num(s.Lines),
		num(s.Boots), num(s.Caps), num(s.Bad), num(s.Foreign), num(s.Unledgered)))
	if s.Unledgered > 0 || s.Foreign > 0 {
		out = append(out, "  ! 옛 판(장부를 모르는 fd)이 관측했거나 장부 쓰기가 실패했다 - D1~D4 는 측정 불가")
	}
	out = append(out, "  시도(계기별): "+countsLine(s.Tries))
	out = append(out, "  건너뜀(사유별): "+countsLine(s.Skips))
	hot := "-"
	if s.GitMinutes > 0 {
		hot = pct(float64(s.GitHot) / float64(s.GitMinutes))
	}
	out = append(out, fmt.Sprintf("  git: 합 %s · git 이 돈 분 %s · 분당 p95 %s · 최대 %s · %d 넘는 분 %s", num(s.GitTotal), num(s.GitMinutes),
		num(s.GitP95), num(s.GitMax), judge.DeviceGitHot, hot))
	out = append(out, fmt.Sprintf("  agent 올림 %s · 활동 대상 %s", num(s.Sends), num(s.WaitN)))
	out = append(out, fmt.Sprintf("  요청 전 관측 %s: %s", num(s.SyncN), countsLine(s.Sync)))
	out = append(out, fmt.Sprintf("  서버 답 받은 시도 %s · stale_seq %s · obs_seq_reused %s", num(s.Reached), num(s.StaleSeq), num(s.SeqReused)))
	out = append(out, "  기준")
	for _, r := range s.Rows {
		val, bound := obsDeviceRowValue(r)
		v := word(obsVerdictWords, r.Verdict)
		if r.Why != "" && r.Why != judge.CritBelow {
			v += "(" + word(obsWhyWords, r.Why) + ")"
		}
		out = append(out, strings.TrimRight(fmt.Sprintf("  %-3s %-22s %-34s %-7s %s", strings.SplitN(r.ID, "/", 2)[0],
			word(obsDeviceRowNames, r.ID), val, bound, v), " "))
	}
	verdict := "판정: " + word(obsVerdictWords, s.Verdict)
	if s.Why != "" {
		verdict += "(" + s.Why + ")"
	}
	return append(out, "  "+verdict)
}
