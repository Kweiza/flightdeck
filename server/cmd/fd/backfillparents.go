package main

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// `fd migrate backfill-parents` - 부모 칸이 생기기 전 finish 의 followups 로 만든 항목에 그 마무리 항목을 부모로 소급한다(되돌리기
// --restore). import-sqlite · verify 와 같은 자리다: 원장을 직접 연다(서버를 안 탄다 - 전역 쓰기 잠금 한 트랜잭션이라 HTTP 의 요청 기한 ·
// 멱등 층에 쪼개지 않는다). 인증은 원장 접속 자격이다(migrate 서비스의 초사용자, 또는 서버 계정 - 쓰는 것은 item · event 의 행뿐이다).
//
// ★ 판정 · 짝짓기 · 쓰기는 전부 store.BackfillParents 가 진다(쓰기는 Tx.SetParent via backfill). 이 파일은 플래그를 읽고 보고를 사람
//   말로 낸다.
// ★ 본 실행은 마른 실행의 지문(--expect)을 받아야 한다 - 목록을 안 본 실행을 막고, 그 사이 원장이 바뀌었으면 되감는다.
//
// 종료 코드: 0 미리 보기 · 적용 · 1 거절(판 · 지문 · 원장) · 2 사용법.

const backfillUsage = "쓰는 법: fd migrate backfill-parents [--restore] (--dry-run | --expect <지문>) [--db <postgres URL>]\n"

func (a *App) runBackfillParents(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("migrate backfill-parents")
	dbPath := fs.String("db", "", "원장: Postgres 접속 URL(비면 "+dbEnv+")")
	dry := fs.Bool("dry-run", false, "같은 트랜잭션을 끝까지 돌고 되감는다 - 목록과 지문을 본다")
	expect := fs.String("expect", "", "본 실행: 같은 모드의 마른 실행이 낸 지문(소문자 hex 16자). 잠금 안에서 다시 잰 지문이 다르면 되감는다")
	restore := fs.Bool("restore", false, "소급을 되돌린다(마지막 부모 기록이 소급이고 지금 부모가 그것일 때만 뗀다)")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		fmt.Fprint(out, backfillUsage)
		return 2
	}
	switch {
	case *dry && *expect != "":
		fmt.Fprint(out, "--dry-run 과 --expect 를 함께 줬다 - 미리 보기인지 적용인지 알 수 없으므로 아무것도 하지 않는다\n")
		return 2
	case !*dry && *expect == "":
		fmt.Fprintf(out, "%s\n%s", store.ErrBackfillNoExpect, backfillUsage)
		return 2
	case *expect != "" && !store.ValidBackfillFingerprint(*expect):
		fmt.Fprintf(out, "--expect 의 꼴이 틀렸다(%q) - 마른 실행이 낸 소문자 hex 16자를 그대로 넘겨라\n", clip(*expect, 40))
		return 2
	}
	st, shown, err := openDB(a.env, a.log, *dbPath, false)
	if err != nil {
		fmt.Fprintf(out, "원장을 못 열었다(아무것도 안 바꿨다): %s\n", err)
		return 1
	}
	defer st.Close()

	head := "fd migrate backfill-parents"
	if *restore {
		head += " --restore"
	}
	if *dry {
		head += " --dry-run"
	}
	rep, err := st.BackfillParents(ctx, store.BackfillOptions{Restore: *restore, DryRun: *dry, Expect: *expect})
	fmt.Fprintf(out, "%s · %s\n", head, shown)
	if mismatch, ok := err.(*store.BackfillExpectError); ok { // store 가 감싸지 않고 낸다(감싸였으면 되감기도 실패 - 아래 실패 갈래)
		printBackfillReport(out, rep)
		fmt.Fprintf(out, "\n  %s\n  위 목록이 지금 원장이다. 다시 보고 그 지문으로 돌려라:\n    %s\n", mismatch, backfillCommand(*restore, mismatch.Got))
		return 1
	}
	if err != nil {
		a.log.Error("부모 소급 실패", "path", shown, "restore", *restore, "dry_run", *dry, "error", err.Error())
		fmt.Fprintf(out, "\n  실패(아무것도 안 바꿨다): %s\n", err)
		return 1
	}
	printBackfillReport(out, rep)
	switch {
	case *dry:
		fmt.Fprintf(out, "\n  미리 보기 - 같은 트랜잭션을 끝까지 돌고 되감았다(아무것도 안 바꿨다). 적용(같은 --db 로):\n    %s\n",
			backfillCommand(*restore, rep.Fingerprint))
	case *restore:
		fmt.Fprintf(out, "\n  되돌렸다: %d 항목의 부모를 뗐다(기록 item.parent via %s)\n", len(rep.Filled), store.ViaBackfillRestore)
	default:
		fmt.Fprintf(out, "\n  적용했다: %d 항목에 부모를 채웠다(기록 item.parent via %s - 되돌리기는 --restore)\n", len(rep.Filled), store.ViaBackfill)
	}
	return 0
}

// backfillCommand 는 지문을 실은 본 실행 명령이다(접속 URL 은 싣지 않는다 - 원문이 비밀번호를 품는다). 지문은 꼴을 잰 hex 라 인용이
// 필요 없다.
func backfillCommand(restore bool, fingerprint string) string {
	cmd := "fd migrate backfill-parents"
	if restore {
		cmd += " --restore"
	}
	return cmd + " --expect " + fingerprint
}

// printBackfillReport 는 셈 · 깊이 분포 · 비움(건너뜀) 전부의 목록 · 지문을 낸다. 채움 목록은 원장의 item.parent 기록이 정본이라 수만 낸다.
func printBackfillReport(out io.Writer, rep store.BackfillReport) {
	what, filled, kept, emptied := "후속 기록이 가리킨 항목", "채움", "그대로(이미 부모가 있다)", "비움"
	if rep.Restore {
		what, filled, kept, emptied = "소급 기록이 있는 항목", "뗌", "그대로(이미 되돌렸다)", "건너뜀"
	}
	fmt.Fprintf(out, "\n  %s %d = %s %d + %s %d + %s %d\n", what, rep.Total(), filled, len(rep.Filled), kept, len(rep.Kept),
		emptied, len(rep.Emptied))
	if !rep.Restore && len(rep.Filled) > 0 {
		depths := map[int]int{}
		flattened := 0
		for _, e := range rep.Filled {
			depths[e.Depth]++
			if e.FlattenedFrom != nil {
				flattened++
			}
		}
		keys := make([]int, 0, len(depths))
		for d := range depths {
			keys = append(keys, d)
		}
		sort.Ints(keys)
		parts := make([]string, len(keys))
		for i, d := range keys {
			parts[i] = fmt.Sprintf("%d: %d", d, depths[d])
		}
		fmt.Fprintf(out, "  채움의 사슬 깊이 %s · 뿌리로 편 것 %d\n", strings.Join(parts, " · "), flattened)
	}
	if len(rep.Emptied) > 0 {
		byCode := map[string][]store.BackfillEntry{}
		var codes []string
		for _, e := range rep.Emptied {
			if _, ok := byCode[e.Code]; !ok {
				codes = append(codes, e.Code)
			}
			byCode[e.Code] = append(byCode[e.Code], e)
		}
		sort.Strings(codes)
		fmt.Fprintf(out, "\n  %s(코드 · 수 · 자식 ← 후보 부모 · 사유):\n", emptied)
		for _, c := range codes {
			fmt.Fprintf(out, "    %s  %d건\n", c, len(byCode[c]))
			for _, e := range byCode[c] {
				fmt.Fprintf(out, "      %s ← %s  %s\n", refShown(&e.Child), refShown(e.Parent), clip(e.Reason, 200))
			}
		}
	}
	fmt.Fprintf(out, "\n  지문 %s\n", rep.Fingerprint)
}

// refShown 은 항목 좌표의 한 줄 표기다(없으면 -).
func refShown(r *model.ItemRef) string {
	if r == nil {
		return "-"
	}
	return r.Project + "/" + r.Item
}
