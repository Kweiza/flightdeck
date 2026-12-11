package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/mcpsrv"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// fd inbox - 알림 원장의 수신함(GET /api/v1/inbox?project=P&view=notifications)과 손 확인(POST /api/v1/notifications/{id}/ack).
//
// ★ 캐시를 쓰지 않는다(JudgeOffline 의 inbox 는 거절): 미확인은 지금 원장의 사실이라 낡은 「미확인 0」은 받은 일을 놓치게 한다.
// ★ 옛 서버 판정은 **실제 옛 응답에만** 한다: version 이 없고 옛 받는 곳 목록의 inbox · legacy 배열이 있는 200(view 를 모르던 서버는
// 버린다), 또는 라우트가 없는 404(no_route · 코드 없음) · 405. 알림 표면 403(notification_forbidden)은 계정 없는 원장이라 서버 보드를
// 댄다. 그 밖의 401 · 403 · 400 · 5xx 는 상태 · 코드 그대로 낸다 - 판 차이로 숨기지 않는다. `{}` · 잘린 응답 · 칸이 빠진 판 2 는 응답
// 형식 오류다.

const inboxHelp = "fd inbox [--project P] [--json] · fd inbox ack <id>"

// oldServerInbox 는 옛 서버를 만났을 때의 줄이다(종료 2).
const oldServerInbox = "이 서버는 fd inbox 를 모른다(옛 판) - 서버를 올려라(/fd-update)"

// unsplitInbox 는 부른 대화(for_cc)를 실었는데 응답에 가른 범위(scope)가 없을 때의 한 줄이다 - 그 서버는 수신함을 대화별로 가르지 않는
// 옛 판이라 다른 대화의 몫도 보인다(쓰기는 서버 관문이 따로 막는다).
const unsplitInbox = "이 서버는 수신함을 대화별로 가르지 않는다(/fd-update) - 다른 대화가 물은 카드의 답도 보인다"

// accountlessInbox 는 계정 없는 원장(공용 토큰 · 무인증 - 알림 표면 403 notification_forbidden)의 줄이다(종료 2). 알림 원장은 계정의
// 것이라 그 원장의 세션이 읽을 자리는 서버 보드의 카드다 - 막다른 403 한 줄로 끝내지 않는다.
const accountlessInbox = "계정 없는 원장 - 알림 원장(fd inbox)은 계정 기기 토큰(fd login)으로만 읽는다. 사람 노트 · 돌아온 카드는 " +
	"서버 보드의 카드에서 읽어라"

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
	forCC, err := a.inboxConversation(ctx)
	if err != nil {
		fmt.Fprintf(out, "수신함을 읽지 않았다(부른 대화를 못 정했다): %v\n", err)
		return 1
	}
	if forCC == "" { // 단서가 없는 사람 셸 - 계정 전체를 읽는다는 것을 글 머리에 적는다(어느 대화의 몫인지 가르지 않았다)
		if *asJSON {
			if a.errOut != nil {
				fmt.Fprintln(a.errOut, wholeInbox) // stdout 의 JSON 바이트는 서버 응답 그대로다
			}
		} else {
			fmt.Fprintln(out, wholeInbox)
		}
	}
	path, head := "/api/v1/inbox?project="+urlValue(p)+"&view=notifications", "수신함을 못 읽었다"
	if forCC != "" {
		// 그 (기계, cc)의 세션 행이 원장에 없으면 서버가 404 not_found 다 - 머리에 그 대화를 적어 무엇이 없는지 보인다. 대기열 숨김 표지
		// (queue=hide)를 함께 싣는다 - 이 판은 「받을 세션 없음」 카드를 수 한 줄로 읽는다(옛 서버는 표지를 버리고 묶음을 낸다).
		path += "&for_cc=" + urlValue(forCC) + "&queue=hide"
		head += "(부른 대화 " + clip(forCC, 8) + ")"
	}
	raw, err := a.cli.ReadFresh(ctx, path)
	if err != nil {
		return inboxFailure(out, head, err)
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
	unsplit := forCC != "" && inbox.Scope == nil // 실었는데 가른 범위가 없다 = 옛 서버(모르는 질의 인자를 버린다)
	if *asJSON {
		fmt.Fprintln(out, strings.TrimSpace(string(raw)))
		if unsplit && a.errOut != nil {
			fmt.Fprintln(a.errOut, unsplitInbox) // stdout 의 JSON 바이트는 서버 응답 그대로다
		}
		return 0
	}
	if unsplit {
		fmt.Fprintln(out, unsplitInbox)
	}
	fmt.Fprint(out, RenderInbox(inbox, a.now()))
	return 0
}

// inboxConversation 은 fd inbox 가 실을 부른 대화(for_cc)다 - 읽기라 세션 행을 열지도, 이 워크트리 좌표로 찾지도 않는다(DESIGN §3 D 계층
// 「처리 자격 관문」의 수신함 가르기). 순서:
//
//   - 하네스의 cc 단서는 그대로 싣는다. 그 (기계, cc)의 세션 행이 원장에 없으면 서버가 404 로 말한다 - 이 워크트리에 행이 아직 없는 cd
//     직후에도 읽고, 계정 없는 원장이면 그 안내(403)가 먼저 온다.
//   - FD_SESSION 은 id 로 찾아 그 행의 지금 cc 를 쓴다(/clear 뒤의 새 대화). cc 단서도 있는데 그 행의 cc 와 다르면 다른 대화가 물려받은
//     FD_SESSION 이라 읽지 않는다(오류). 행에 cc 가 없으면(대화 없는 CLI 세션) 몫을 가를 대화가 없어 읽지 않는다(오류 - 목록을 내지 않는다).
//   - 단서가 하나도 없으면 가르지 않는다(사람 셸 - 계정 전체 열람이고 글 머리에 그렇게 적는다).
//
// ★ 단서가 있는데 못 정하면 읽지 않는다 - 가르지 않은 수신함을 그 대화의 몫인 양 내면 남의 답을 집으러 간다(깨운 세션의 길은 쓰기의
// writeSession 과 같은 규칙: 탐지 실패는 빈 대화가 아니라 읽지 않음).
func (a *App) inboxConversation(ctx context.Context) (string, error) {
	cc, conflict := a.sessionAxis("", "fd inbox")
	if conflict != "" {
		return "", errors.New(conflict)
	}
	fdSess := ""
	if v, ok := a.env("FD_SESSION"); ok {
		fdSess = strings.TrimSpace(v)
	}
	if fdSess == "" {
		return cc, nil
	}
	sess, err := a.freshSession(ctx, url.Values{"id": {fdSess}}, "FD_SESSION", nil)
	if err != nil {
		return "", err
	}
	own := strings.TrimSpace(sess.CCSessionID)
	switch {
	case cc != "" && own != cc:
		return "", fmt.Errorf("세션 환경 둘이 다른 대화를 가리킨다(FD_SESSION %s 의 대화 %s · %s %s) - 어느 대화의 수신함인지 모른다",
			clip(sess.ID, 40), clip(own, 40), a.sessionEnvName(), clip(cc, 40))
	case own == "":
		return "", fmt.Errorf("%s(FD_SESSION %s) - %s", inboxNoConversation, clip(sess.ID, 40), inboxNoConversationWayOut)
	}
	return own, nil
}

// inboxNoConversation 은 FD_SESSION 의 세션에 대화(cc)가 없어 몫을 가를 수 없을 때의 줄이다 - 목록을 내지 않는다. 사람 셸이 남은 FD_SESSION
// 때문에 막혔을 수 있어 빠져나갈 길(inboxNoConversationWayOut)을 함께 적는다.
const (
	inboxNoConversation       = "이 대화를 정하지 못해 몫을 가를 수 없다 - 목록을 내지 않는다(그 세션에 대화가 없다)"
	inboxNoConversationWayOut = "사람 셸이면 FD_SESSION 을 비우고 부르면 계정 전체를 가르지 않고 읽는다"
)

// wholeInbox 는 세션 단서가 없는 사람 셸의 글 머리다 - 계정 전체를 대화별로 가르지 않고 읽는다.
const wholeInbox = "계정 전체 열람(가르지 않음) - 세션 단서가 없어 다른 대화가 물은 카드의 답도 보인다"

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
	// ★ 세션 단서가 있으면 그 세션의 확인으로 싣는다(물은 차례의 답은 물은 대화의 확인이다 - 서버 관문이 잰다). 탐지 실패는 보내지 않는다
	//   (writeSession) - 빈 세션으로 보내면 그 대화의 확인이 사람의 세션 없는 확인으로 남는다. 단서가 없으면 세션 없는 손 확인이다.
	sess, err := a.writeSession(ctx, "", "fd inbox ack", true, nil)
	if err != nil {
		fmt.Fprintf(out, "알림을 확인으로 치지 않았다(쓰기 0): %v\n", err)
		return 1
	}
	if sess.ID != "" {
		a.cli.Session = sess.ID
	}
	res, err := a.cli.Write(ctx, CmdInbox, fmt.Sprintf("/api/v1/notifications/%d/ack", id), inboxAckReq{SessionID: sess.ID, SessionCC: sess.CC})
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

// inboxAckReq 는 손 확인의 본문이다. 세션이 없으면 빈 객체다(옛 서버는 본문을 안 읽는다 - 세션 없는 손 확인 그대로).
type inboxAckReq struct {
	SessionID string `json:"session_id,omitempty"`
	// SessionCC 는 이 요청을 만든 대화다(요청을 만들 때 서버에서 방금 읽은 그 세션 행의 cc). 비면 키째 빠진다 - 옛 서버 · 옛 멱등 지문과
	// 같은 본문이다. 물은 차례 관문이 이 값으로 /clear 전 대화의 늦은 요청을 가른다(internal/api 의 checkSessionCC).
	SessionCC string `json:"session_cc,omitempty"`
}

// inboxFailure 는 수신함 요청 실패의 줄과 종료 값이다. 라우트가 없는 404 · 405 는 옛 서버(종료 2), 알림 표면 403(notification_forbidden)은
// 계정 없는 원장(종료 2 - 서버 보드의 카드에서 읽으라고 댄다), 미도달은 캐시 없이 거절, 그 밖은 상태 · 코드 그대로다.
func inboxFailure(out io.Writer, head string, err error) int {
	var ae *APIError
	if errors.As(err, &ae) && OldServerStatus(ae) {
		fmt.Fprintln(out, oldServerInbox)
		return 2
	}
	if errors.As(err, &ae) && ae.Status == http.StatusForbidden && ae.Code == service.CodeNotificationForbidden {
		fmt.Fprintln(out, accountlessInbox)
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
//   - 판 2 이고 필수 칸(version · project · at · account · notifications.unacked · notifications.items · returned · human_notes)이 다
//     있고 타입이 맞고, 미확인 수가 실린 미확인 알림 수보다 작지 않으면 새 응답이다.
//   - version 이 없고 옛 받는 곳 목록의 inbox · legacy 가 둘 다 배열이면 옛 서버다(view 를 버렸다).
//   - 그 밖(`{}` · 잘린 응답 · 칸이 빠졌거나 null · 타입이 틀린 판 2 · 모르는 판 · unacked < 실린 수)은 형식 오류다 - 「미확인 알림 없음」으로
//     접으면 실린 알림을 숨긴다.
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
	var parts map[string]json.RawMessage
	if json.Unmarshal(probe["notifications"], &parts) != nil || parts == nil {
		return service.InboxNotifications{}, inboxMalformed
	}
	if !jsonNumber(probe["version"]) || !jsonString(probe["project"]) || !jsonString(probe["at"]) || !jsonString(probe["account"]) ||
		!jsonNumber(parts["unacked"]) || !jsonArray(parts["items"]) || !jsonArray(probe["returned"]) || !jsonArray(probe["human_notes"]) {
		return service.InboxNotifications{}, inboxMalformed
	}
	var v service.InboxNotifications
	if json.Unmarshal(raw, &v) != nil || v.Version != service.InboxNotifyVersion || v.Notifications.Unacked < len(v.Notifications.Items) {
		return service.InboxNotifications{}, inboxMalformed
	}
	return v, inboxNew
}

func jsonArray(m json.RawMessage) bool {
	t := strings.TrimSpace(string(m))
	return strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]")
}

func jsonString(m json.RawMessage) bool {
	var v string
	return len(m) > 0 && json.Unmarshal(m, &v) == nil && strings.HasPrefix(strings.TrimSpace(string(m)), `"`)
}

func jsonNumber(m json.RawMessage) bool {
	var v json.Number
	t := strings.TrimSpace(string(m))
	return t != "" && t != "null" && !strings.HasPrefix(t, `"`) && json.Unmarshal(m, &v) == nil
}

// notifyKindNames 는 알림 종류의 화면 이름이다.
var notifyKindNames = map[string]string{
	"comment": "댓글", "choose": "고름", "done": "했어", "move": "옮김", "add": "새 카드", "ask": "맡긴 일", "assign": "담당자",
	"children_closed": "닫을 차례",
}

// ackViaNames 는 확인 길의 화면 이름이다(내 계정의 세션 · 손이 친 것).
var ackViaNames = map[string]string{
	"judgment": "note", "revision": "amend", "claim": "pick", "release": "pick leave", "close": "finish", "manual": "손 확인",
}

// handledName 은 처리됨 길의 화면 이름이다. 선점은 늘 다른 계정에 묶인 세션의 것이고(계정에 안 묶인 선점은 처리됨을 안 친다), 닫기는
// 세션이 있으면 그 세션의 닫기, 없으면(화면 폐기 · 서버 닫기) 그냥 닫힘이다 - 누가 닫았는지를 단정하지 않는다.
func handledName(n model.Notification) string {
	switch {
	case n.HandledVia == "claim":
		return "다른 계정의 pick"
	case n.HandledVia == "close" && n.HandledSession != "":
		return "세션의 닫기"
	case n.HandledVia == "close":
		return "닫힘"
	}
	return n.HandledVia
}

func kindName(k string) string {
	if n, ok := notifyKindNames[k]; ok {
		return n
	}
	return k
}

// RenderInbox 는 새 수신함의 글이다. 순수 함수다. 끼운 제목 · 노트는 제어 문자를 걷고 자른다. 줄의 프로젝트가 수신함 프로젝트와 하나라도
// 다르면(루트에서 읽어 멤버 카드가 섞였다) 모든 카드를 project/item 꼴로 낸다 - 같은 id 가 두 프로젝트에 있으면 가르지 못한다.
func RenderInbox(in service.InboxNotifications, now time.Time) string {
	card := cardRefOf(in)
	var b strings.Builder
	fmt.Fprintf(&b, "수신함 · 프로젝트 %s · 계정 %s\n", safeLine(in.Project, 64), safeLine(in.Account, 64))
	// 가른 읽기(scope)의 미확인 수는 이 대화에 보이는 몫이다 - 알림 칸의 unacked 는 계정 전체(다른 대화 몫 포함)라 그것으로 「더 있다」를 세면
	// 숨긴 남의 답을 가르지 않는 길로 읽으러 보낸다.
	sc := in.Scope
	total, mine := in.Notifications.Unacked, in.Notifications.Unacked
	if sc != nil {
		mine = sc.Unacked
	}
	switch {
	case mine == 0 && total == 0:
		b.WriteString("미확인 알림 없음\n")
	case mine == 0:
		fmt.Fprintf(&b, "이 대화 몫의 미확인 알림 없음(계정 전체 %d건 - 숨긴 다른 대화의 몫 포함)\n", total)
	default:
		head := fmt.Sprintf("미확인 알림 %d건", mine)
		if sc != nil && total != mine {
			head += fmt.Sprintf("(이 대화 몫 - 계정 전체 %d건)", total)
		}
		b.WriteString(head + " - 처리 흔적(note · pick · amend · finish)을 남기면 저절로 확인된다(열린 물은 차례의 답은 pick · finish 만), " +
			"손 확인은 fd inbox ack <id>\n")
		for _, n := range in.Notifications.Items {
			fmt.Fprintf(&b, "  #%d %s · %s 「%s」 · %s 전\n", n.ID, kindName(n.Kind), card(n.Project, n.Item), safeLine(n.Title, 80),
				ageOf(now, n.CreatedAt))
		}
		switch more := mine - len(in.Notifications.Items); {
		case more <= 0:
		case sc != nil:
			fmt.Fprintf(&b, "  … %d건 더(이 대화 몫 - 표시 상한 밖)\n", more)
		default:
			fmt.Fprintf(&b, "  … %d건 더 - fd inbox --json 이 아니라 GET /api/v1/notifications 로 끝까지 읽는다\n", more)
		}
	}
	var back, orphan []service.InboxReturned
	for _, c := range in.Returned {
		if c.Share == judge.ShareNoReceiver {
			orphan = append(orphan, c)
		} else {
			back = append(back, c)
		}
	}
	returned := func(head string, cs []service.InboxReturned) {
		if len(cs) == 0 {
			return
		}
		fmt.Fprintf(&b, head+"\n", len(cs))
		for _, c := range cs {
			line := fmt.Sprintf("  %s [%s] 「%s」", card(c.Project, c.Item), humanStateName(c.HumanState), safeLine(c.Title, 80))
			if h := handedNote(c.Handed); h != "" {
				line += " · " + h
			}
			if len(c.Notes) > 0 {
				line += " · 사람 노트: 「" + safeLine(c.Notes[0].Body, 120) + "」"
			}
			b.WriteString(line + "\n")
		}
	}
	returned("사람 차례에서 돌아온 카드 %d장", back)
	returned("받을 세션 없음 - pick 하면 맡는다 %d장(물은 세션이 없거나 조용해졌다)", orphan)
	if len(in.HumanNotes) > 0 {
		fmt.Fprintf(&b, "최근 사람 노트 %d건\n", len(in.HumanNotes))
		for _, h := range in.HumanNotes {
			fmt.Fprintf(&b, "  %s · %s 전 · %s\n", card(h.Project, h.Item), ageOf(now, h.At), safeLine(h.Body, 120))
		}
	}
	if sc != nil {
		switch {
		case sc.HiddenNotifications > 0:
			fmt.Fprintf(&b, "이 대화의 몫만 보인다 - 살아 있는 다른 대화가 물은 카드 %d장(미확인 알림 %d건 포함)은 숨겼다(그 대화가 처리한다)\n",
				sc.Hidden, sc.HiddenNotifications)
		case sc.Hidden > 0:
			fmt.Fprintf(&b, "이 대화의 몫만 보인다 - 살아 있는 다른 대화가 물은 카드 %d장은 숨겼다(그 대화가 처리한다)\n", sc.Hidden)
		}
		switch {
		case sc.Queued > 0 && sc.QueuedNotifications > 0:
			fmt.Fprintf(&b, "대기열(받을 세션 없음) %d장 · 미확인 %d건 - 이 대화 몫이 아니다. 맡으려면 fd board 에서 보고 pick\n", sc.Queued,
				sc.QueuedNotifications)
		case sc.Queued > 0:
			fmt.Fprintf(&b, "대기열(받을 세션 없음) %d장 - 이 대화 몫이 아니다. 맡으려면 fd board 에서 보고 pick\n", sc.Queued)
		}
		if sc.Truncated {
			b.WriteString("몫을 가를 후보가 읽기 상한에 닿았다 - 더 오래된 카드 · 알림은 안 보였을 수 있다\n")
		}
	}
	return b.String()
}

// handedNote 는 넘겨받은 카드의 돌아온 줄 꼬리다(InboxReturned.Handed - 보드 넘기기 · pick 대기열). 넘겨받은 대화에는 그 차례의 앞 맥락이
// 없다. 모르는 갈래는 넘겨받음으로만 적는다(빈 글이면 진입 기록의 물은 세션이라 꼬리가 없다).
func handedNote(handed string) string {
	const read = " - 이 대화에는 앞 맥락이 없다, 카드 본문 · 판단부터 읽어라"
	switch handed {
	case "":
		return ""
	case judge.HandedBoard:
		return "넘겨받음(보드)" + read
	case judge.HandedPick:
		return "넘겨받음(대기열에서 맡음)" + read
	}
	return "넘겨받음" + read
}

// cardRefOf 는 수신함 글의 카드 좌표 꼴이다: 줄의 프로젝트가 모두 수신함 프로젝트면 item, 하나라도 다르면 project/item.
func cardRefOf(in service.InboxNotifications) func(project, item string) string {
	mixed := false
	for _, n := range in.Notifications.Items {
		mixed = mixed || n.Project != in.Project
	}
	for _, c := range in.Returned {
		mixed = mixed || c.Project != in.Project
	}
	for _, h := range in.HumanNotes {
		mixed = mixed || h.Project != in.Project
	}
	return func(project, item string) string {
		if mixed {
			return safeLine(project, 64) + "/" + safeLine(item, 64)
		}
		return safeLine(item, 64)
	}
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
		return fmt.Sprintf("알림 #%d 은 이미 처리됐다(%s · %s 전)", n.ID, handledName(n), ageOf(now, *n.HandledAt))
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
