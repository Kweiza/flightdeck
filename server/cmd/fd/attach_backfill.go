package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/kweiza/flightdeck/internal/attach"
	"github.com/kweiza/flightdeck/internal/blob"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// fd attach --backfill(스펙 4.6.2 「옛 본문」): 소유자 기기에서 한 번, 그 프로젝트의 열린 · 선점된 항목 본문에 남은 이관 전 로컬 경로 줄을
// 올리고 조건부 개정으로 att: 줄로 고친다. 닫힌 항목 · 판단은 그대로다(서버 목록이 열린 것만 낸다).
//
// ★ 허용 범위는 이 실행의 `--root` 폴더뿐이다(세션이 없는 명령이라 세션 스크래치는 없고, 서버 항목 attach_roots 도 안 쓴다 - 손이 그 자리에서
//   고른 폴더만). 대상 파일은 그 서버의 열린 항목 본문에 이미 적힌 경로이고 바이트는 그 같은 서버로만 간다. 판정(같은 핸들 · 거절 규칙 ·
//   상한 · 사본)은 자동 첨부와 같은 attach.Run 이다.
// ★ 고치기는 조건부다: 목록이 낸 본문 해시(expected_body_sha256)와 열림(expected_open)이 쓰기 잠금 아래 다시 잰 값과 같을 때만 - 그사이 남이
//   고친 본문 · 닫힌 항목을 덮지 않는다(409, 쓰기 0). 그 조건을 아는 서버만 목록 라우트를 낸다 - 목록이 404 면 쓰기 전에 멈춘다.

// legacyItemsPath 는 backfill 대상 목록 읽기다(같은 판에 조건부 개정이 들어왔다).
const legacyItemsPath = "/api/v1/attachments/legacy/items"

// backfillReason 은 backfill 개정의 사유다(개정 이력에 남는다).
const backfillReason = "첨부 backfill: 이관 전 로컬 경로 줄을 올려 att: 줄로"

type backfillOpts struct {
	project string
	roots   []string
	apply   bool
	session string
}

// runBackfill 은 `fd attach --backfill` 이다. 마른 실행(기본)은 서버 쓰기 · 첨부 HEAD · PUT 이 0 이다(목록 읽기와 상한 읽기뿐).
func (a *App) runBackfill(ctx context.Context, out io.Writer, o backfillOpts) int {
	if a.cli.attach == nil {
		a.wireAttach(a.cli)
	}
	w := a.cli.attach
	roots, code := backfillRoots(out, o.roots, w.home)
	if code != 0 {
		return code
	}
	project := a.TargetProject(o.project)
	raw, err := a.cli.ReadFresh(ctx, legacyItemsPath+"?project="+urlValue(project))
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) && ae.Status == http.StatusNotFound && (ae.Code == "no_route" || ae.Code == "") {
			fmt.Fprintln(out, "서버가 backfill 을 모른다(옛 판) - 조건부 개정을 모르는 서버는 남이 고친 본문을 덮으므로 고치지 않는다. 서버를 올린 뒤 다시 하라.")
			return 1
		}
		fmt.Fprintln(out, FailureLine("backfill 대상을 못 읽었다", err, nil))
		return 1
	}
	var list service.LegacyItems
	if err := json.Unmarshal(raw, &list); err != nil {
		fmt.Fprintf(out, "backfill 대상 응답 해석 실패: %v\n", err)
		return 1
	}
	mode := "마른 실행 - 서버에 아무것도 안 쓴다(고치려면 --apply)"
	if o.apply {
		mode = "고침"
	}
	fmt.Fprintf(out, "backfill(%s) 프로젝트 %s: 이관 전 경로 줄이 남은 열린 항목 %d개, 허용 폴더 %d개\n", mode, list.Project, len(list.Items), len(roots))
	if len(roots) == 0 {
		fmt.Fprintln(out, "  --root 가 없어 모든 줄이 「허용 폴더 밖」이다 - 올려도 되는 폴더를 --root 로 줘라(옛 세션 스크래치 폴더도 된다).")
	}
	sess := ""
	if o.apply {
		if o.session != "" {
			a.flagCC = strings.TrimSpace(o.session)
		}
		sess, _ = a.sessionID(ctx, o.session)
		a.cli.Session = sess
	}
	failed := 0
	for _, it := range list.Items {
		if store.BodyDigest(it.Body) != it.BodySHA256 {
			fmt.Fprintf(out, "%s: 본문 해시가 목록과 안 맞아 건너뛴다(응답이 깨졌다)\n", it.ID)
			failed++
			continue
		}
		env, _ := w.env(a.cli, w.budget)
		env.Scope = attach.Scope{Roots: roots}
		if !o.apply {
			env.Server = dryServer{real: env.Server}
		}
		run := attach.NewRun(env)
		body := run.Backfill(ctx, it.Body)
		entries := run.Entries()
		run.Close()
		fmt.Fprint(out, backfillItemLines(it, entries, o.apply))
		if !o.apply || body == it.Body {
			continue
		}
		req := amendReq{Project: list.Project, SessionID: sess, Body: &body, Reason: backfillReason,
			ExpectedBodySHA256: it.BodySHA256, ExpectedOpen: true}
		res, err := a.cli.Write(ctx, CmdAmend, amendPath(it.ID), req)
		if err != nil {
			failed++
			var ae *APIError
			if errors.As(err, &ae) && (ae.Code == store.AmendBodyChanged || ae.Code == store.AmendItemClosed) {
				fmt.Fprintf(out, "  덮지 않았다(%s): 목록을 읽은 뒤 본문이 바뀌었거나 닫혔다 - 다시 돌리면 지금 본문으로 다시 잰다\n", ae.Code)
				continue
			}
			fmt.Fprintln(out, "  "+FailureLine("못 고쳤다", err, nil))
			continue
		}
		var got service.AmendResult
		if json.Unmarshal(res.Body, &got) == nil {
			fmt.Fprintf(out, "  고쳤다(개정 %d)\n", got.Rev)
		}
	}
	if failed > 0 {
		return 1
	}
	return 0
}

// backfillRoots 는 --root 폴더들을 연다(attach.IdentifyRoot - 넓은 뿌리 · 디렉토리 아님은 거절). 하나라도 못 열면 쓰기 전에 멈춘다(2).
func backfillRoots(out io.Writer, given []string, home string) ([]attach.Root, int) {
	var roots []attach.Root
	for _, g := range given {
		dir := normRootPath(g, home)
		id, _, err := attach.IdentifyRoot(dir, home)
		if err != nil {
			fmt.Fprintln(out, "--root "+dir+" 를 못 쓴다: "+clip(err.Error(), 200))
			return nil, 2
		}
		roots = append(roots, attach.Root{Path: dir, ID: id})
	}
	return roots, 0
}

// backfillItemLines 는 항목 하나의 결과 줄이다(이 기기 화면이라 원경로를 싣는다). 순수 함수다.
func backfillItemLines(it service.LegacyItem, es []attach.Entry, apply bool) string {
	var b strings.Builder
	n := 0
	for _, e := range es {
		if e.Outcome != attach.Failed {
			n++
		}
	}
	fmt.Fprintf(&b, "%s (%s) %s: 바꿀 줄 %d · 그대로 %d\n", it.ID, it.State, clip(it.Title, 80), n, len(es)-n)
	for _, e := range es {
		switch {
		case e.Outcome == attach.Failed:
			fmt.Fprintf(&b, "  그대로: %s %s - %s\n", e.Kind, e.Local, e.Reason)
		case !apply:
			fmt.Fprintf(&b, "  올릴 것: %s %s (%s) ← %s\n", e.Kind, e.Name, e.SHA[:12], e.Local)
		default:
			fmt.Fprintf(&b, "  %s: %s %s (%s) ← %s\n", e.Outcome, e.Kind, e.Name, e.SHA[:12], e.Local)
		}
	}
	return b.String()
}

// dryServer 는 마른 실행의 첨부 서버다: 상한만 실제로 묻고(올릴 수 있나를 같은 판정으로 재려고), HEAD · PUT 은 보내지 않는다.
type dryServer struct{ real attach.Server }

func (d dryServer) Limits(ctx context.Context) (blob.Limits, error)   { return d.real.Limits(ctx) }
func (dryServer) Head(context.Context, string) (bool, error)          { return false, nil }
func (dryServer) Put(context.Context, string, io.Reader, int64) error { return nil }
