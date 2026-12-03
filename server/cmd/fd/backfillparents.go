package main

import (
	"context"
	"errors"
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
// ★ 판정 · 짝짓기 · 증거 대조 · 쓰기는 전부 store.BackfillParents 가 진다(쓰기는 Tx.SetParent via backfill). 이 파일은 플래그를 읽고
//   보고를 사람 말로 낸다.
// ★ 본 실행은 마른 실행의 지문(--expect)을 받아야 한다 - 목록을 안 본 실행을 막고, 그 사이 원장이 바뀌었거나 다른 원장이면 되감는다.
// ★ 칠 명령에 접속 URL 을 싣지 않는다. --db 를 명시했으면 자리표시 `--db <같은-대상>` 를 싣고, 파서는 그 꼴을 그대로 받지 않는다
//   (그대로 붙여 넣어도 원장 변화 0 - 셸은 `<` 를 넘겨주기로 읽어 서고, 따옴표로 넘겨도 여기서 2 로 선다).
// ★ 형식 오류 문구에 입력 원문을 싣지 않는다(그 자리에 접속 URL 을 붙여 넣으면 비밀번호가 나간다) - 길이만.
//
// 종료 코드: 0 미리 보기 · 적용 · 1 거절(판 · 지문 · 원장) · 실패 · 2 사용법 · 3 커밋 결과 미확인(다시 마른 실행으로 대조).

const backfillUsage = "쓰는 법: fd migrate backfill-parents [--restore] (--dry-run | --expect <지문>) [--db <postgres URL>]\n"

// backfillDBPlaceholder 는 칠 명령이 명시했던 --db 자리에 싣는 자리표시다(backfillCommand).
const backfillDBPlaceholder = "<같은-대상>"

// backfillListCap 은 마른 실행 · 결과가 채움 목록을 한 줄씩 내는 상한이다. 넘으면 그 뒤는 수만 낸다(목록 전부는 지문에 든다).
const backfillListCap = 200

// exitCommitUnknown 은 커밋을 보냈는데 답을 못 받은 종료 코드다 - 성공도 무변경도 아니다.
const exitCommitUnknown = 3

func (a *App) runBackfillParents(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("migrate backfill-parents")
	dbPath := fs.String("db", "", "원장: Postgres 접속 URL(비면 "+dbEnv+")")
	dry := fs.Bool("dry-run", false, "같은 트랜잭션을 끝까지 돌고 되감는다 - 목록과 지문을 본다")
	expect := fs.String("expect", "", "본 실행: 같은 모드 · 같은 원장의 마른 실행이 낸 지문(소문자 hex 16자). 잠금 안에서 다시 잰 지문이 다르면 되감는다")
	restore := fs.Bool("restore", false, "소급을 되돌린다(마지막 부모 기록이 소급 · 지금 부모가 그것 · 그 뒤 이동 입출 없음일 때만 뗀다)")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		fmt.Fprint(out, backfillUsage)
		return 2
	}
	switch {
	case strings.HasPrefix(*dbPath, "<") && strings.HasSuffix(*dbPath, ">"):
		fmt.Fprintf(out, "--db 가 자리표시 %s 그대로다 - 마른 실행 때 준 대상으로 바꿔 넣어라(아무것도 하지 않는다)\n", backfillDBPlaceholder)
		return 2
	case *dry && *expect != "":
		fmt.Fprint(out, "--dry-run 과 --expect 를 함께 줬다 - 미리 보기인지 적용인지 알 수 없으므로 아무것도 하지 않는다\n")
		return 2
	case !*dry && *expect == "":
		fmt.Fprintf(out, "%s\n%s", store.ErrBackfillNoExpect, backfillUsage)
		return 2
	case *expect != "" && !store.ValidBackfillFingerprint(*expect):
		fmt.Fprintf(out, "--expect 의 꼴이 틀렸다(받은 값 %d 바이트) - 마른 실행이 낸 소문자 hex 16자를 그대로 넘겨라\n", len(*expect))
		return 2
	}
	explicitDB := strings.TrimSpace(*dbPath) != ""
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
		fmt.Fprintf(out, "\n  %s\n  위 목록이 지금 원장이다. 다시 보고 그 지문으로 돌려라:\n    %s\n", mismatch,
			backfillCommand(*restore, mismatch.Got, explicitDB))
		return 1
	}
	if err != nil {
		a.log.Error("부모 소급 실패", "path", shown, "restore", *restore, "dry_run", *dry, "error", err.Error())
		return backfillFailureExit(out, err)
	}
	printBackfillReport(out, rep)
	switch {
	case *dry:
		fmt.Fprintf(out, "\n  미리 보기 - 같은 트랜잭션을 끝까지 돌고 되감았다(행 변경 없음 - 이벤트 번호에 틈이 남을 수 있다). 적용:\n    %s\n",
			backfillCommand(*restore, rep.Fingerprint, explicitDB))
	case *restore:
		fmt.Fprintf(out, "\n  되돌렸다: %d 항목의 부모를 뗐다(기록 item.parent via %s)\n", len(rep.Filled), store.ViaBackfillRestore)
	default:
		fmt.Fprintf(out, "\n  적용했다: %d 항목에 부모를 채웠다(기록 item.parent via %s - 되돌리기는 --restore)\n", len(rep.Filled), store.ViaBackfill)
	}
	return 0
}

// backfillFailureExit 은 보고 없이 끝난 실패를 사람 말로 내고 종료 코드를 고른다. 커밋을 보냈는데 답을 못 받았으면 3 이다 - 커밋됐다고도
// 안 됐다고도 하지 않고 다시 마른 실행으로 대조하라고 한다. 그 밖은 1 이다(커밋 전에 섰거나 서버가 커밋을 거절했다 - 행 변경 없음).
func backfillFailureExit(out io.Writer, err error) int {
	var unknown *store.BackfillCommitUnknownError
	if errors.As(err, &unknown) {
		fmt.Fprintf(out, "\n  %s\n  커밋됐다고도 안 됐다고도 하지 않는다. 다시 --dry-run 으로 원장을 대조하라(커밋됐으면 채운 항목이 "+
			"「그대로」로 옮겨 가 있다).\n", err)
		return exitCommitUnknown
	}
	fmt.Fprintf(out, "\n  실패(커밋하지 않았거나 서버가 커밋을 거절했다 - 행 변경 없음): %s\n", err)
	return 1
}

// backfillCommand 는 지문을 실은 본 실행 명령이다. 접속 URL 은 싣지 않는다(원문이 비밀번호를 품는다): --db 를 명시했으면 자리표시를 싣고
// (그대로 치면 서고, 사람이 같은 대상으로 바꿔 넣는다), 아니면 같은 환경(FD_DB)을 그대로 쓴다. 지문은 꼴을 잰 hex 라 인용이 필요 없다.
func backfillCommand(restore bool, fingerprint string, explicitDB bool) string {
	cmd := "fd migrate backfill-parents"
	if restore {
		cmd += " --restore"
	}
	cmd += " --expect " + fingerprint
	if explicitDB {
		cmd += " --db " + backfillDBPlaceholder
	}
	return cmd
}

// printBackfillReport 는 셈 · 깊이 분포 · 채움 목록(상한) · 그대로의 갈래 · 비움(건너뜀) 전부의 목록 · 잠금 안 시간 · 지문을 낸다.
func printBackfillReport(out io.Writer, rep store.BackfillReport) {
	what, filled, kept, emptied := "후속 기록이 가리킨 항목", "채움", "그대로(부모 기록이 이미 있다)", "비움"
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
	if !rep.Restore && len(rep.Kept) > 0 {
		withParent := 0
		for _, e := range rep.Kept {
			if e.Parent != nil {
				withParent++
			}
		}
		fmt.Fprintf(out, "  그대로: 지금 부모 있음 %d · 없음 %d(사람이 뗐거나 마무리가 건너뛴 것 - 되살리지 않는다)\n", withParent,
			len(rep.Kept)-withParent)
	}
	if len(rep.Filled) > 0 {
		cols := "자식 ← 최종 부모 · 펴기 전 부모"
		if rep.Restore {
			cols = "자식 ← 뗀 부모"
		}
		fmt.Fprintf(out, "\n  %s(%s):\n", filled, cols)
		for i, e := range rep.Filled {
			if i == backfillListCap {
				fmt.Fprintf(out, "    … 그 밖 %d 건(목록 전부는 지문에 든다)\n", len(rep.Filled)-backfillListCap)
				break
			}
			line := refShown(&e.Child) + " ← " + refShown(e.Parent)
			if e.FlattenedFrom != nil {
				line += " (펴기 전 " + refShown(e.FlattenedFrom) + ")"
			}
			fmt.Fprintf(out, "    %s\n", line)
		}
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
	fmt.Fprintf(out, "\n  잠금 안 시간 %d ms(서버 쓰기의 잠금 대기 상한은 수 초다 - 넘으면 서버를 멈추고 돌린다)\n", rep.Held.Milliseconds())
	fmt.Fprintf(out, "  지문 %s(원장 %s)\n", rep.Fingerprint, rep.Ledger)
}

// refShown 은 항목 좌표의 한 줄 표기다(없으면 -).
func refShown(r *model.ItemRef) string {
	if r == nil {
		return "-"
	}
	return r.Project + "/" + r.Item
}
