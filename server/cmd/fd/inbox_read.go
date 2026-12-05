package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/mcpsrv"
	"github.com/kweiza/flightdeck/internal/service"
)

// fd inbox - 알림 원장의 수신함(GET /api/v1/inbox?project=P&view=notifications)과 손 확인(POST /api/v1/notifications/{id}/ack).
//
// ★ 캐시를 쓰지 않는다(JudgeOffline 의 inbox 는 거절): 미확인은 지금 원장의 사실이라 낡은 「미확인 0」은 받은 일을 놓치게 한다.
// ★ 옛 서버 판정은 **실제 옛 응답에만** 한다: version 이 없고 옛 InboxListing 의 inbox · legacy 배열이 있는 200(옛 서버는 view 를 모르고
// 버린다), 또는 라우트가 없는 404(no_route · 코드 없음) · 405. 그 밖의 401 · 403 · 400 · 5xx 는 상태 · 코드 그대로 낸다 - 판 차이로 숨기지
// 않는다. `{}` · 잘린 응답 · 칸이 빠진 판 2 는 응답 형식 오류다.

const inboxHelp = "fd inbox [--project P] [--json] · fd inbox ack <id>"

// oldServerInbox 는 옛 서버를 만났을 때의 줄이다(종료 2).
const oldServerInbox = "이 서버는 fd inbox 를 모른다(옛 판) - 보드 수신함(/api/inbox)을 읽어라"

func (a *App) runInbox(ctx context.Context, args []string, out io.Writer) int {
	if len(args) > 0 && args[0] == "ack" {
		return a.runInboxAck(ctx, args[1:], out)
	}
	fs := newFlagSet("inbox")
	project := fs.String("project", "", "워크스페이스 멤버 프로젝트를 읽는다(비면 이 세션의 것)")
	asJSON := fs.Bool("json", false, "서버 응답을 그대로 낸다")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if len(fs.Args()) > 0 {
		fmt.Fprintln(out, "모르는 인자다: "+inboxHelp)
		return 2
	}
	p := a.TargetProject(*project)
	if strings.TrimSpace(p) == "" {
		fmt.Fprintln(out, "프로젝트를 모른다 - git 저장소 안에서 부르거나 --project 를 줘라")
		return 2
	}
	raw, err := a.cli.ReadFresh(ctx, "/api/v1/inbox?project="+urlValue(p)+"&view=notifications")
	if err != nil {
		return inboxFailure(out, "수신함을 못 읽었다", err)
	}
	inbox, verdict := ParseInboxResponse(raw)
	switch verdict {
	case inboxOld:
		fmt.Fprintln(out, oldServerInbox)
		return 2
	case inboxMalformed:
		fmt.Fprintln(out, "수신함 응답 형식 오류다 - 서버 판(fd doctor)을 보고, 같으면 서버 로그를 봐라")
		return 1
	}
	if *asJSON {
		fmt.Fprintln(out, strings.TrimSpace(string(raw)))
		return 0
	}
	fmt.Fprint(out, RenderInbox(inbox, a.now()))
	return 0
}

func (a *App) runInboxAck(ctx context.Context, args []string, out io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(out, "확인할 알림 번호 하나를 줘라: "+inboxHelp)
		return 2
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(args[0]), "#"), 10, 64)
	if err != nil || id <= 0 {
		fmt.Fprintln(out, "알림 번호는 fd inbox 가 낸 #n 의 n 이다")
		return 2
	}
	res, err := a.cli.Write(ctx, CmdInbox, fmt.Sprintf("/api/v1/notifications/%d/ack", id), struct{}{})
	if err != nil {
		return inboxFailure(out, "알림을 확인으로 못 쳤다", err)
	}
	var got service.NotifyAckResult
	if uerr := json.Unmarshal(res.Body, &got); uerr != nil || got.Notification.ID != id {
		fmt.Fprintln(out, "확인 응답 형식 오류다 - fd inbox 로 다시 읽어라")
		return 1
	}
	fmt.Fprintln(out, AckLine(got, a.now()))
	return 0
}

// inboxFailure 는 수신함 요청 실패의 줄과 종료 값이다. 라우트가 없는 404 · 405 는 옛 서버(종료 2), 미도달은 캐시 없이 거절, 그 밖은
// 상태 · 코드 그대로다.
func inboxFailure(out io.Writer, head string, err error) int {
	var ae *APIError
	if errors.As(err, &ae) && OldServerStatus(ae) {
		fmt.Fprintln(out, oldServerInbox)
		return 2
	}
	if errors.As(err, &ae) {
		code := ae.Code
		if code == "" {
			code = "코드 없음"
		}
		fmt.Fprintf(out, "%s: %d %s\n", head, ae.Status, code)
		return 1
	}
	if Unreachable(err, 0) {
		fmt.Fprintf(out, "%s: 서버에 못 닿았다 - %s\n", head, JudgeOffline(CmdInbox).Reason)
		return 1
	}
	fmt.Fprintln(out, FailureLine(head, err, nil))
	return 1
}

// OldServerStatus 는 거절이 「이 서버에 그 라우트가 없다」인가다(옛 판). 순수 함수다.
func OldServerStatus(ae *APIError) bool {
	switch ae.Status {
	case http.StatusNotFound:
		return ae.Code == "no_route" || ae.Code == ""
	case http.StatusMethodNotAllowed:
		return true
	}
	return false
}

type inboxVerdict int

const (
	inboxNew inboxVerdict = iota
	inboxOld
	inboxMalformed
)

// ParseInboxResponse 는 수신함 응답 바이트를 가른다. 순수 함수다.
//   - 판 2 이고 알림 칸 · 돌아온 카드 · 사람 노트 칸이 다 있으면 새 응답이다.
//   - version 이 없고 옛 InboxListing 의 inbox · legacy 가 둘 다 배열이면 옛 서버다(view 를 버렸다).
//   - 그 밖(`{}` · 잘린 응답 · 칸이 빠진 판 2 · 모르는 판)은 형식 오류다.
func ParseInboxResponse(raw []byte) (service.InboxNotifications, inboxVerdict) {
	var probe map[string]json.RawMessage
	if json.Unmarshal(raw, &probe) != nil {
		return service.InboxNotifications{}, inboxMalformed
	}
	if _, has := probe["version"]; !has {
		if jsonArray(probe["inbox"]) && jsonArray(probe["legacy"]) {
			return service.InboxNotifications{}, inboxOld
		}
		return service.InboxNotifications{}, inboxMalformed
	}
	var v service.InboxNotifications
	if json.Unmarshal(raw, &v) != nil || v.Version != service.InboxNotifyVersion {
		return service.InboxNotifications{}, inboxMalformed
	}
	var parts struct {
		Notifications *struct {
			Items json.RawMessage `json:"items"`
		} `json:"notifications"`
		Returned   json.RawMessage `json:"returned"`
		HumanNotes json.RawMessage `json:"human_notes"`
	}
	if json.Unmarshal(raw, &parts) != nil || parts.Notifications == nil || !jsonArray(parts.Notifications.Items) ||
		!jsonArray(parts.Returned) || !jsonArray(parts.HumanNotes) {
		return service.InboxNotifications{}, inboxMalformed
	}
	return v, inboxNew
}

func jsonArray(m json.RawMessage) bool {
	t := strings.TrimSpace(string(m))
	return strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]")
}

// notifyKindNames 는 알림 종류의 화면 이름이다.
var notifyKindNames = map[string]string{
	"comment": "댓글", "choose": "고름", "done": "했어", "move": "옮김", "add": "새 카드", "ask": "맡긴 일", "assign": "담당자",
	"children_closed": "닫을 차례",
}

// ackViaNames 는 확인 · 처리됨 길의 화면 이름이다.
var ackViaNames = map[string]string{
	"judgment": "note", "revision": "amend", "claim": "pick", "release": "pick leave", "close": "finish", "manual": "손 확인",
}

func kindName(k string) string {
	if n, ok := notifyKindNames[k]; ok {
		return n
	}
	return k
}

// RenderInbox 는 새 수신함의 글이다. 순수 함수다. 끼운 제목 · 노트는 제어 문자를 걷고 자른다.
func RenderInbox(in service.InboxNotifications, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "수신함 · 프로젝트 %s · 계정 %s\n", safeLine(in.Project, 64), safeLine(in.Account, 64))
	if in.Notifications.Unacked == 0 {
		b.WriteString("미확인 알림 없음\n")
	} else {
		fmt.Fprintf(&b, "미확인 알림 %d건 - 처리 흔적(note · pick · amend · finish)을 남기면 저절로 확인된다, 손 확인은 fd inbox ack <id>\n",
			in.Notifications.Unacked)
		for _, n := range in.Notifications.Items {
			fmt.Fprintf(&b, "  #%d %s · %s 「%s」 · %s 전\n", n.ID, kindName(n.Kind), safeLine(n.Item, 64), safeLine(n.Title, 80),
				ageOf(now, n.CreatedAt))
		}
		if more := in.Notifications.Unacked - len(in.Notifications.Items); more > 0 {
			fmt.Fprintf(&b, "  … %d건 더 - fd inbox --json 이 아니라 GET /api/v1/notifications 로 끝까지 읽는다\n", more)
		}
	}
	if len(in.Returned) > 0 {
		fmt.Fprintf(&b, "사람 차례에서 돌아온 카드 %d장\n", len(in.Returned))
		for _, c := range in.Returned {
			line := fmt.Sprintf("  %s [%s] 「%s」", safeLine(c.Item, 64), humanStateName(c.HumanState), safeLine(c.Title, 80))
			if len(c.Notes) > 0 {
				line += " · 사람 노트: 「" + safeLine(c.Notes[0].Body, 120) + "」"
			}
			b.WriteString(line + "\n")
		}
	}
	if len(in.HumanNotes) > 0 {
		fmt.Fprintf(&b, "최근 사람 노트 %d건\n", len(in.HumanNotes))
		for _, h := range in.HumanNotes {
			fmt.Fprintf(&b, "  %s · %s 전 · %s\n", safeLine(h.Item, 64), ageOf(now, h.At), safeLine(h.Body, 120))
		}
	}
	return b.String()
}

// AckLine 은 손 확인의 한 줄이다. 순수 함수다.
func AckLine(r service.NotifyAckResult, now time.Time) string {
	n := r.Notification
	if !r.Unchanged {
		return fmt.Sprintf("알림 #%d 을 확인으로 쳤다", n.ID)
	}
	switch {
	case n.AckedAt != nil:
		return fmt.Sprintf("알림 #%d 은 이미 확인됐다(%s · %s 전)", n.ID, viaName(n.AckVia), ageOf(now, *n.AckedAt))
	case n.HandledAt != nil:
		return fmt.Sprintf("알림 #%d 은 이미 처리됐다(다른 계정의 %s · %s 전)", n.ID, viaName(n.HandledVia), ageOf(now, *n.HandledAt))
	}
	return fmt.Sprintf("알림 #%d 은 안 바뀌었다", n.ID)
}

func viaName(v string) string {
	if n, ok := ackViaNames[v]; ok {
		return n
	}
	return v
}

func humanStateName(s string) string {
	switch s {
	case "status:human-done":
		return "했어"
	case "status:human-ask":
		return "맡긴 일"
	}
	return s
}

func ageOf(now, at time.Time) string {
	return mcpsrv.FormatAge(now.Sub(at))
}

// safeLine 은 끼우는 글을 한 줄로 만든다: 제어 문자를 걷고 룬 n 개로 자른다.
func safeLine(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
