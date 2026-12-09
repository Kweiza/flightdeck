package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/kweiza/flightdeck/internal/attach"
	"github.com/kweiza/flightdeck/internal/blob"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// fd attach --backfill(스펙 4.6.2 「옛 본문」): 소유자 기기에서 한 번, 그 프로젝트의 열린 · 선점된 항목 본문에 남은 이관 전 로컬 경로 줄을
// 올리고 조건부 개정으로 att: 줄로 고친다. 닫힌 항목 · 판단은 그대로다(서버 목록이 열린 것만 낸다).
//
// ★ 기본 대상은 **이 계정(· 이 기기)이 쓴 본문뿐이다**(planBackfill). 남이 쓴 본문의 경로 줄로 이 기기 파일을 올리면 그 바이트가 서버의 모든
//   계정에 열린다 - 경로가 이미 보인다는 것은 바이트 공개 동의가 아니고, `~/` 는 돌리는 사람의 HOME 으로 펴진다. 남의 본문은 `--item` 으로
//   하나씩 보고(마른 실행), 그때 찍힌 본문 해시 앞자리를 `--body-sha` 로 함께 줄 때만 고친다(본 것을 올린다).
// ★ 허용 범위는 이 실행의 `--root` 폴더뿐이다(세션이 없는 명령이라 세션 스크래치는 없고, 서버 항목 attach_roots 도 안 쓴다 - 손이 그 자리에서
//   고른 폴더만). 판정(같은 핸들 · 거절 규칙 · 상한 · 사본)은 자동 첨부와 같은 attach.Run 이다.
// ★ 고치기는 조건부 전용 경로다(POST …/amend/conditional): 목록이 낸 본문 해시가 쓰기 잠금 아래 다시 잰 값과 같고 열려 있을 때만 - 그사이 남이
//   고친 본문 · 닫힌 항목을 덮지 않는다(409, 쓰기 0). 그 경로를 모르는 옛 서버는 404 라 덮는 길이 없다. 보내는 본문은 판정을 마친 값이라
//   자동 첨부를 다시 지나지 않는다(backfillAmendReq 는 attachSettled - --root 밖 파일이 평소 허용으로 나가지 않는다).

// legacyItemsPath 는 backfill 대상 목록 읽기다(쪽 단위 - next 로 이어 읽는다).
const legacyItemsPath = "/api/v1/attachments/legacy/items"

// backfillReason 은 backfill 개정의 사유다(개정 이력에 남는다).
const backfillReason = "첨부 backfill: 이관 전 로컬 경로 줄을 올려 att: 줄로"

// backfillSHAMin 은 --body-sha 앞자리의 최소 길이다(마른 실행이 찍는 길이와 같다).
const backfillSHAMin = 12

// backfillFlags 는 --backfill 과 함께 쓸 수 있는 플래그다. 그 밖(--server · --kind · --allow …)은 목록을 읽기 전에 거절한다(2) - 조용히 버리면
// 사람은 고른 줄 아는데 실제 범위는 지금 연결의 프로젝트 전체다.
var backfillFlags = map[string]bool{"backfill": true, "root": true, "apply": true, "project": true, "item": true, "body-sha": true, "cc-session": true}

type backfillOpts struct {
	project string
	roots   []string
	apply   bool
	session string
	item    string
	bodySHA string
}

// backfillArgsRefusal 은 --backfill 실행의 인자 거절 글이다(빈 글이면 받는다). set 은 준 플래그 이름, positional 은 경로 인자가 있었나다. 순수 함수다.
func backfillArgsRefusal(set []string, positional bool, o backfillOpts) string {
	var bad []string
	for _, f := range set {
		if !backfillFlags[f] {
			bad = append(bad, "--"+f)
		}
	}
	sort.Strings(bad)
	switch {
	case positional:
		return "--backfill 은 경로를 받지 않는다(대상은 열린 항목 본문의 줄이다) - 올려도 되는 폴더는 --root 로 줘라"
	case len(bad) > 0:
		return "--backfill 과 함께 못 쓴다: " + strings.Join(bad, " ") + " - 대상 서버는 지금 연결, 프로젝트는 --project, 항목 하나는 --item 이다"
	case o.bodySHA != "" && o.item == "":
		return "--body-sha 는 --item 과만 쓴다(그 항목의 본 본문 해시다)"
	case o.bodySHA != "" && !hexPrefix(o.bodySHA):
		return fmt.Sprintf("--body-sha 는 마른 실행이 찍은 본문 해시 앞자리(소문자 hex %d~64자)다", backfillSHAMin)
	}
	return ""
}

func hexPrefix(s string) bool {
	if len(s) < backfillSHAMin || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// backfillWho 는 이 실행의 주체다(GET /api/v1/whoami). Account 가 비면 계정이 아닌 자격증명이다(모든 본문이 남의 것으로 보인다).
type backfillWho struct{ Account, Machine string }

// backfillPick 은 목록 항목 하나의 계획이다: Skip 이 비면 다룬다(Foreign 이면 --item 으로 넣은 남의 본문). Skip 이 있으면 손대지 않고(HEAD ·
// PUT · 개정 0), Refused 면 사람이 고른 것을 못 한 것이라 실패로 센다.
type backfillPick struct {
	Item    service.LegacyItem
	Foreign string
	Skip    string
	Refused bool
}

// planBackfill 은 목록 → 대상 계획이다. 순수 함수다.
//   - --item 이 없으면: 본문을 쓴 모든 주체가 이 계정(· 기기를 알면 이 기기)인 항목만 다룬다. 나머지는 「건너뜀: 남이 쓴 본문(누구)」이다.
//   - --item 이 있으면: 그 항목 하나만. 남의 본문은 마른 실행으로 보이고, 고칠 때(--apply)는 --body-sha 가 그 본문 해시의 앞자리여야 한다.
//   - --body-sha 가 있으면 그 항목 본문 해시가 그것으로 시작해야 한다(본 뒤 바뀌었으면 거절 - 다시 마른 실행으로 본다).
func planBackfill(items []service.LegacyItem, me backfillWho, o backfillOpts) []backfillPick {
	var out []backfillPick
	for _, it := range items {
		if o.item != "" && it.ID != o.item {
			continue
		}
		p := backfillPick{Item: it, Foreign: foreignWriters(it.Writers, me)}
		switch {
		case o.item == "" && p.Foreign != "":
			p.Skip = "남이 쓴 본문(" + p.Foreign + ") - 보려면 --item " + clip(it.ID, 80) + " (마른 실행)"
		case o.bodySHA != "" && !strings.HasPrefix(it.BodySHA256, o.bodySHA):
			p.Skip, p.Refused = "본문 해시가 --body-sha 와 다르다(본 뒤 바뀌었다) - 다시 마른 실행으로 보고 새 앞자리를 줘라", true
		case o.apply && p.Foreign != "" && o.bodySHA == "":
			p.Skip, p.Refused = "남이 쓴 본문("+p.Foreign+")은 본 본문 해시를 줄 때만 고친다 - --body-sha "+shortSHA(it.BodySHA256), true
		}
		out = append(out, p)
	}
	return out
}

// foreignWriters 는 me 가 아닌 본문 주체들의 글이다(모두 me 면 빈 글). 계정이 다르거나 모르면 남, 계정이 같아도 기기를 알고 그 기기가 다르면
// 「다른 기기」다. 세션 없이 쓴 것(기기 모름)은 계정으로만 잰다. 쓴 주체가 하나도 없으면 「쓴 주체 모름」이다.
func foreignWriters(ws []service.BodyWriter, me backfillWho) string {
	if len(ws) == 0 {
		return "쓴 주체 모름"
	}
	var who []string
	seen := map[string]bool{}
	for _, w := range ws {
		name := clip(w.Login, 40)
		if name == "" {
			name = clip(w.Account, 40)
		}
		var s string
		switch {
		case w.Account == "":
			s = "계정 모름"
		case me.Account == "" || w.Account != me.Account:
			s = name
		case w.Machine != "" && w.Machine != me.Machine:
			s = name + " · 다른 기기"
		default:
			continue
		}
		if !seen[s] {
			seen[s] = true
			who = append(who, s)
		}
	}
	return strings.Join(who, ", ")
}

func shortSHA(sha string) string {
	if len(sha) > backfillSHAMin {
		return sha[:backfillSHAMin]
	}
	return sha
}

// runBackfill 은 `fd attach --backfill` 이다. 마른 실행(기본)은 서버 쓰기 · 첨부 HEAD · PUT 이 0 이다(목록 · whoami · 상한 읽기뿐). 끝 코드:
// 0 = 고칠 것을 다 고쳤거나 예상한 건너뜀(허용 밖 · 파일 없음 · 남의 본문)뿐, 1 = 전송 실패(인증 · 용량 · 네트워크 · 서버) · 덮지 않음(409) ·
// 사람이 고른 항목을 못 함, 2 = 인자.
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
	mode := "마른 실행 - 서버에 아무것도 안 쓴다(고치려면 --apply)"
	if o.apply {
		mode = "고침"
	}
	fmt.Fprintf(out, "backfill(%s) 서버 %s · 프로젝트 %s · 허용 폴더 %d개\n", mode, clip(a.cli.URL, 200), clip(project, 80), len(roots))
	items, code := a.backfillList(ctx, out, project)
	if code != 0 {
		return code
	}
	me, err := fetchWhoAmI(ctx, a.cli)
	if err != nil {
		fmt.Fprintln(out, FailureLine("이 자격증명이 누구인지(whoami) 못 읽어 대상을 못 고른다", err, nil))
		return 1
	}
	who := backfillWho{Account: me.AccountID, Machine: me.MachineID}
	fmt.Fprintf(out, "이관 전 경로 줄이 남은 열린 항목 %d개, 이 실행: %s\n", len(items), backfillWhoLine(me))
	if len(roots) == 0 {
		fmt.Fprintln(out, "  --root 가 없어 모든 줄이 「허용 폴더 밖」이다 - 올려도 되는 폴더를 --root 로 줘라(옛 세션 스크래치 폴더도 된다).")
	}
	picks := planBackfill(items, who, o)
	if o.item != "" && len(picks) == 0 {
		fmt.Fprintf(out, "항목 %s 는 대상이 아니다(없거나 · 닫혔거나 · 이관 전 경로 줄이 없다)\n", clip(o.item, 80))
		return 1
	}
	sess := ""
	if o.apply {
		if o.session != "" {
			a.flagCC = strings.TrimSpace(o.session)
		}
		sess, _ = a.sessionID(ctx, o.session)
		a.cli.Session = sess
	}
	var fixed, skipped, failed int
	for _, p := range picks {
		it := p.Item
		head := fmt.Sprintf("%s (%s) %s · 본문 %s", clip(it.ID, 80), clip(string(it.State), 20), clip(it.Title, 80), shortSHA(it.BodySHA256))
		if store.BodyDigest(it.Body) != it.BodySHA256 {
			fmt.Fprintln(out, head+": 본문 해시가 목록과 안 맞아 건너뛴다(응답이 깨졌다)")
			failed++
			continue
		}
		if p.Skip != "" {
			fmt.Fprintln(out, head+": 건너뜀 - "+p.Skip)
			if p.Refused {
				failed++
			} else {
				skipped++
			}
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
		if p.Foreign != "" {
			head += " · 남이 쓴 본문(" + p.Foreign + ")"
		}
		lines, retry := backfillItemLines(head, entries, o.apply)
		fmt.Fprint(out, lines)
		if retry > 0 {
			failed++
		}
		if !o.apply || body == it.Body {
			continue
		}
		if a.backfillWrite(ctx, out, project, sess, it, body) {
			fixed++
		} else if retry == 0 {
			failed++
		}
	}
	fmt.Fprintf(out, "끝: 고침 %d · 건너뜀 %d · 실패 %d\n", fixed, skipped, failed)
	if failed > 0 {
		return 1
	}
	return 0
}

// backfillWhoLine 은 이 실행의 주체 글이다.
func backfillWhoLine(me whoAmIReply) string {
	if me.AccountID == "" {
		return "계정이 아닌 자격증명이라 모든 본문이 남의 것으로 보인다(--item 으로 하나씩)"
	}
	name := me.Login
	if name == "" {
		name = me.AccountID
	}
	m := "기기 모름"
	if me.MachineName != "" {
		m = "기기 " + me.MachineName
	}
	return "계정 " + clip(name, 40) + " · " + clip(m, 60) + " - 이 계정(· 기기)이 쓴 본문만 기본 대상"
}

// backfillList 는 대상 목록을 끝 쪽까지 읽는다(next 커서). 목록 라우트가 없는 옛 서버 · 없는 프로젝트는 쓰기 전에 멈춘다(1).
func (a *App) backfillList(ctx context.Context, out io.Writer, project string) ([]service.LegacyItem, int) {
	var items []service.LegacyItem
	after := ""
	for {
		path := legacyItemsPath + "?project=" + urlValue(project)
		if after != "" {
			path += "&after=" + urlValue(after)
		}
		raw, err := a.cli.ReadFresh(ctx, path)
		if err != nil {
			var ae *APIError
			switch {
			case errors.As(err, &ae) && ae.Status == http.StatusNotFound && (ae.Code == "no_route" || ae.Code == ""):
				fmt.Fprintln(out, "서버가 backfill 을 모른다(옛 판) - 서버를 올린 뒤 다시 하라.")
			case errors.As(err, &ae) && ae.Status == http.StatusNotFound:
				fmt.Fprintf(out, "프로젝트 %s 가 서버에 없다 - --project 를 확인해라.\n", clip(project, 80))
			default:
				fmt.Fprintln(out, FailureLine("backfill 대상을 못 읽었다", err, nil))
			}
			return nil, 1
		}
		var page service.LegacyItems
		if err := json.Unmarshal(raw, &page); err != nil {
			fmt.Fprintf(out, "backfill 대상 응답 해석 실패: %v\n", err)
			return nil, 1
		}
		items = append(items, page.Items...)
		if page.Next == "" {
			return items, 0
		}
		if page.Next == after {
			fmt.Fprintln(out, "backfill 대상 목록의 다음 쪽 커서가 나아가지 않는다(서버 응답이 깨졌다) - 멈춘다.")
			return nil, 1
		}
		after = page.Next
	}
}

// backfillWrite 는 항목 하나의 조건부 개정이다. 고쳤으면 참이다. 409(코드까지 맞을 때만)는 덮지 않음, 전용 경로가 없는 서버(404)는 옛 판,
// 그 밖은 일반 실패로 알린다.
func (a *App) backfillWrite(ctx context.Context, out io.Writer, project, sess string, it service.LegacyItem, body string) bool {
	req := backfillAmendReq{Project: project, SessionID: sess, Body: body, Reason: backfillReason, ExpectedBodySHA256: it.BodySHA256}
	res, err := a.cli.Write(ctx, CmdAmend, conditionalAmendPath(it.ID), req)
	if err != nil {
		fmt.Fprintln(out, "  "+backfillWriteFailure(err))
		return false
	}
	var got service.AmendResult
	if json.Unmarshal(res.Body, &got) != nil {
		fmt.Fprintln(out, "  고쳤다(응답 해석 실패 - fd show 로 확인해라)")
		return true
	}
	fmt.Fprintf(out, "  고쳤다(개정 %d)\n", got.Rev)
	return true
}

// backfillWriteFailure 는 조건부 개정 실패의 글이다. 순수 함수다. 상태와 코드를 함께 본다 - 같은 코드라도 409 가 아니면 일반 서버 오류다.
func backfillWriteFailure(err error) string {
	var ae *APIError
	if errors.As(err, &ae) {
		switch {
		case ae.Status == http.StatusConflict && (ae.Code == store.AmendBodyChanged || ae.Code == store.AmendItemClosed):
			return "덮지 않았다(" + ae.Code + "): 목록을 읽은 뒤 본문이 바뀌었거나 닫혔다 - 다시 돌리면 지금 본문으로 다시 잰다"
		case ae.Status == http.StatusNotFound && (ae.Code == "no_route" || ae.Code == ""):
			return "서버가 조건부 개정을 모른다(옛 판) - 덮는 길로 가지 않고 고치지 않았다(올린 바이트는 참조가 없어 서버가 치운다)"
		}
	}
	return FailureLine("못 고쳤다", err, nil)
}

// backfillRoots 는 --root 폴더들을 연다(attach.IdentifyRoot - 넓은 뿌리 · HOME 밑 숨김 폴더 · 디렉토리 아님은 거절). 하나라도 못 열면 쓰기
// 전에 멈춘다(2).
func backfillRoots(out io.Writer, given []string, home string) ([]attach.Root, int) {
	var roots []attach.Root
	for _, g := range given {
		dir := normRootPath(g, home)
		id, _, err := attach.IdentifyRoot(dir, home)
		if err != nil {
			fmt.Fprintln(out, "--root "+clip(dir, 200)+" 를 못 쓴다: "+clip(err.Error(), 200))
			return nil, 2
		}
		roots = append(roots, attach.Root{Path: dir, ID: id})
	}
	return roots, 0
}

// backfillItemLines 는 항목 하나의 결과 줄과 다시 할 실패(attach.NextOf 의 Retry - 일시 · 이 기기 · 서버 쪽 사정) 수다. 못 올린 줄 뒤에는
// fd 의 첨부 꼬리와 같은 attach.FixLines 로 고칠 길 · 다시 하기 전 줄을 싣는다. 이 기기 화면이라 원경로를 싣되, 남이 쓴
// 본문일 수 있는 경로 · 이름 · 사유는 clip 으로 제어 문자(C0 · DEL · C1)를 걷는다 - 줄 지우기 순서로 앞 줄을 가리지 못하게. 순수 함수다.
func backfillItemLines(head string, es []attach.Entry, apply bool) (string, int) {
	var b strings.Builder
	n, retry := 0, 0
	var fixes attach.FixLines
	for _, e := range es {
		if e.Outcome != attach.Failed {
			n++
		}
	}
	fmt.Fprintf(&b, "%s: 바꿀 줄 %d · 그대로 %d\n", head, n, len(es)-n)
	for _, e := range es {
		kind, name, local, why := clip(e.Kind, 8), clip(e.Name, 120), clip(e.Local, 300), clip(e.Reason, 120)
		if e.Outcome == attach.Failed {
			if fixes.Add(e.Reason).Retry {
				retry++
				fmt.Fprintf(&b, "  못 올림(다시 할 것): %s %s - %s\n", kind, local, why)
			} else {
				fmt.Fprintf(&b, "  그대로: %s %s - %s\n", kind, local, why)
			}
			continue
		}
		switch {
		case !apply:
			fmt.Fprintf(&b, "  올릴 것: %s %s (%s) ← %s\n", kind, name, shortSHA(e.SHA), local)
		default:
			fmt.Fprintf(&b, "  %s: %s %s (%s) ← %s\n", e.Outcome, kind, name, shortSHA(e.SHA), local)
		}
	}
	for _, l := range fixes.Lines("  ") {
		b.WriteString(l + "\n")
	}
	return b.String(), retry
}

// dryServer 는 마른 실행의 첨부 서버다: 상한만 실제로 묻고(올릴 수 있나를 같은 판정으로 재려고), HEAD · PUT 은 보내지 않는다.
type dryServer struct{ real attach.Server }

func (d dryServer) Limits(ctx context.Context) (blob.Limits, error)   { return d.real.Limits(ctx) }
func (dryServer) Head(context.Context, string) (bool, error)          { return false, nil }
func (dryServer) Put(context.Context, string, io.Reader, int64) error { return nil }
