package main

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/attach"
	"github.com/kweiza/flightdeck/internal/blob"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/store"
)

func attachTestClient(t *testing.T, h http.Handler) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, _ := newServerClient(srv.URL, Credential{}, "", "", "", false, 0, quietLogger())
	return c
}

// TestAttachServerReadsCapabilityAfterStatus 는 서버 왕복의 판정 순서다(설계 「HEAD 오류 머리」): 401 · 403 · 429 · 5xx 를 능력 머리보다
// 먼저 읽고, 능력 머리 없는 응답(화면 대체 200 포함)은 「첨부를 모르는 서버」이지 「있음」이 아니며, 상한 조회가 없는 0.88.0(능력 머리 +
// 404)은 기본 상한이다.
func TestAttachServerReadsCapabilityAfterStatus(t *testing.T) {
	ctx := context.Background()
	old := attachTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK) // 옛 서버의 화면 대체
	}))
	if _, err := (&attachServer{c: old}).Limits(ctx); !errors.Is(err, attach.ErrOldServer) {
		t.Fatalf("옛 서버 상한: %v", err)
	}
	if ok, err := (&attachServer{c: old}).Head(ctx, strings.Repeat("a", 64)); ok || !errors.Is(err, attach.ErrOldServer) {
		t.Fatalf("머리 없는 200 이 「있음」으로 읽혔다: %v %v", ok, err)
	}
	v088 := attachTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Fd-Attachments", "1")
		w.WriteHeader(http.StatusNotFound)
	}))
	if l, err := (&attachServer{c: v088}).Limits(ctx); err != nil || l != blob.DefaultLimits {
		t.Fatalf("0.88.0 상한: %+v %v", l, err)
	}
	gate := attachTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "3")
		w.Header().Set("Fd-Attachment-Error", "attachment_busy")
		w.WriteHeader(http.StatusServiceUnavailable) // 능력 머리 없는 앞단 503 도 상태가 먼저다
	}))
	_, err := (&attachServer{c: gate}).Head(ctx, strings.Repeat("a", 64))
	var se *attach.ServerError
	if !errors.As(err, &se) || se.Status != 503 || se.Code != "attachment_busy" || se.RetryAfter.Seconds() != 3 {
		t.Fatalf("503: %v", err)
	}
}

func TestFollowupLinesKeepDirectiveBoundaries(t *testing.T) {
	_, deferred := SplitWorkerFollowups("w", `[{"title":"더 할 일","body":"그림: /tmp/x.png"}, "그림: /tmp/y.png"]`, true)
	body := deferredFollowupBody("w", deferred, true)
	d := board.DirectivesOf(body, board.Bases{})
	if len(d.Images) != 2 || d.Images[0] != "/tmp/x.png" || d.Images[1] != "/tmp/y.png" {
		t.Fatalf("후속의 첨부 줄이 규약 줄로 안 남았다(바꾸기가 못 본다):\n%s", body)
	}
	long := strings.Repeat("가", 190) + "\n그림: /tmp/" + strings.Repeat("z", 40) + ".png"
	if l := followupLine(long, "", true); strings.Contains(l, "/tmp/") {
		t.Fatalf("자르기가 첨부 줄 가운데를 잘라 경로 조각을 남겼다: %q", l)
	}
	if l := followupLine("문구 다듬기", "잔손질", true); l != "문구 다듬기: 잔손질" {
		t.Fatalf("한 줄 후속 꼴이 바뀌었다: %q", l)
	}
}

func TestAttachTailShowsPathsOnlyLocally(t *testing.T) {
	r := &AttachReport{Target: "it-1", Project: "pj", Sent: true, Refs: "added=1; refused=1; first=" + strings.Repeat("a", 64) + ":unavailable",
		Entries: []attach.Entry{
			{Kind: "그림", Name: "a.png", Local: "/secret/dir/a.png", SHA: strings.Repeat("a", 64), Outcome: attach.Uploaded},
			{Kind: "그림", Name: "b c.png", Local: "/secret/dir/b c.png", Outcome: attach.Failed, Reason: attach.ReasonUnreachable},
			{Kind: "파일", Name: "d.txt", Local: "/secret/dir/d.txt", Outcome: attach.Failed, Reason: attach.ReasonOutside},
		}}
	local, remote := r.Tail(true), r.Tail(false)
	// 일시 실패만 「다시:」 - 원래 대상 · 프로젝트 · 종류를 싣는다(P14 · minor). 허용 폴더 밖은 「고칠 길」과, 허가한 뒤 같은 경로로 올리는
	// 「고친 뒤:」 명령이다(「다시:」가 아니다).
	if !strings.Contains(local, "다시: fd attach '/secret/dir/b c.png' --kind 그림 --item it-1 --project pj") || !strings.Contains(local, "참조 거절 1") ||
		strings.Contains(local, "다시: fd attach /secret/dir/d.txt") || !strings.Contains(local, "고친 뒤: fd attach /secret/dir/d.txt --kind 파일") || !strings.Contains(local, "고칠 길("+attach.ReasonOutside+"): ") || !strings.Contains(local, "a.png: 새로 올림") {
		t.Fatalf("이 기기 꼬리:\n%s", local)
	}
	if strings.Contains(remote, "/secret") || !strings.Contains(remote, "b c.png: 못 올림 - "+attach.ReasonUnreachable) {
		t.Fatalf("MCP · 훅 꼬리에 원경로가 실렸다:\n%s", remote)
	}
	// 판단은 --item 없이 「새 note 로 참조 줄」
	r.Judgment = true
	if l := r.Tail(true); strings.Contains(l, "--item") || !strings.Contains(l, "새 note 로") {
		t.Fatalf("판단 꼬리:\n%s", l)
	}
	// 이번 응답 머리가 있으면 짝을 다시 썼어도 그 머리가 먼저다
	r.Reused, r.Refs = true, "added=0; refused=2"
	if l := r.Tail(false); !strings.Contains(l, "참조 거절 2") {
		t.Fatalf("응답 머리 우선:\n%s", l)
	}
}

func heldEntry(b string) OutboxEntry { return OutboxEntry{Key: "k", Body: []byte(b)} }

func TestReplayHoldsRawAttachmentLinesWhenOn(t *testing.T) {
	c := &Client{attach: &attachWiring{on: true}}
	if why := c.attachHoldsReplay(heldEntry(`{"body":"그림: /Users/x/a.png"}`)); why == "" {
		t.Fatal("켜짐에서 원경로 줄을 재생하려 했다")
	}
	if why := c.attachHoldsReplay(heldEntry(`{"body":"그림: att:sha256:` + strings.Repeat("b", 64) + ` a.png"}`)); why != "" {
		t.Fatal("바꾼 줄을 막았다")
	}
	if why := c.attachHoldsReplay(heldEntry(`{"body":"x","followups":[{"body":"파일: /a/b.txt"}]}`)); why == "" {
		t.Fatal("후속 본문의 원경로 줄을 놓쳤다")
	}
	c.attach.on = false
	if why := c.attachHoldsReplay(heldEntry(`{"body":"그림: /Users/x/a.png"}`)); why != "" {
		t.Fatal("꺼짐은 오늘처럼 보낸다")
	}
}

func TestAttachCCProvesTheSession(t *testing.T) {
	const cc = "0b3c1f9e-1111-4222-8333-444455556666"
	mk := func(env map[string]string) *App {
		return &App{env: envOf(env)}
	}
	a := mk(map[string]string{"CLAUDE_CODE_SESSION_ID": cc})
	if got, why := a.attachCC(); got != cc || why != "" {
		t.Fatalf("환경: %q %q", got, why)
	}
	a.hookCC = "99999999-1111-4222-8333-444455556666"
	if got, _ := a.attachCC(); got != "" {
		t.Fatal("훅 세션과 환경이 다른데 스크래치를 줬다")
	}
	a = mk(map[string]string{"FD_SESSION": "s1", "CLAUDE_CODE_SESSION_ID": cc})
	if got, _ := a.attachCC(); got != "" {
		t.Fatal("FD_SESSION 인데 cc 를 입증했다고 봤다")
	}
	a = mk(map[string]string{"CLAUDE_CODE_SESSION_ID": "not-a-uuid"})
	if got, _ := a.attachCC(); got != "" {
		t.Fatal("cc 꼴이 아닌 값을 받았다")
	}
	a = mk(map[string]string{})
	a.flagCC = cc
	if got, _ := a.attachCC(); got != cc {
		t.Fatal("--cc-session 만 있으면 그것이다")
	}
}

// TestBodyWireTypesAreAttachBodied 는 감사다: cmd/fd 비시험 소스의 이름 있는 구조체 중 글 본문 칸(`json:"body"` 이 string · *string)을 가진
// 것은 모두 첨부 바꾸기를 지나거나(mapBodies 를 가진다) 판정을 마친 본문이다(attachSettled 를 가진다 - backfill 의 조건부 개정). 새 본문
// 요청이 둘 밖으로 새면 빨강이다. 예외는 사유와 함께 적는다.
func TestBodyWireTypesAreAttachBodied(t *testing.T) {
	except := map[string]string{
		"followupReq":  "finishReq.mapBodies 가 Followups[i].Body 를 함께 바꾼다",
		"workerFinish": "쓰기 요청이 아니라 복구 파일(.replay.json)의 꼴이다 - 보낼 때는 runFinish 가 finishReq 로 지어 첨부 바꾸기를 지난다",
	}
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool { return !strings.HasSuffix(fi.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	withBody := map[string]bool{}
	mapped := map[string]bool{}
	settled := map[string]bool{}
	for _, p := range pkgs {
		for _, f := range p.Files {
			for _, d := range f.Decls {
				switch d := d.(type) {
				case *ast.FuncDecl:
					if d.Recv != nil && len(d.Recv.List) == 1 {
						if id, ok := d.Recv.List[0].Type.(*ast.Ident); ok {
							mapped[id.Name] = mapped[id.Name] || d.Name.Name == "mapBodies"
							settled[id.Name] = settled[id.Name] || d.Name.Name == "attachSettled"
						}
					}
				case *ast.GenDecl:
					for _, sp := range d.Specs {
						ts, ok := sp.(*ast.TypeSpec)
						if !ok {
							continue
						}
						st, ok := ts.Type.(*ast.StructType)
						if !ok {
							continue
						}
						for _, fl := range st.Fields.List {
							if fl.Tag == nil || !strings.Contains(fl.Tag.Value, `json:"body"`) {
								continue
							}
							switch ty := fl.Type.(type) {
							case *ast.Ident:
								withBody[ts.Name.Name] = withBody[ts.Name.Name] || ty.Name == "string"
							case *ast.StarExpr:
								if id, ok := ty.X.(*ast.Ident); ok && id.Name == "string" {
									withBody[ts.Name.Name] = true
								}
							}
						}
					}
				}
			}
		}
	}
	n := 0
	for name, ok := range withBody {
		if !ok {
			continue
		}
		n++
		if !mapped[name] && !settled[name] && except[name] == "" {
			t.Errorf("%s 는 글 본문 칸을 가졌는데 첨부 바꾸기(mapBodies)를 안 지나고 판정을 마친 본문(attachSettled)도 아니다", name)
		}
	}
	if n < 5 {
		t.Fatalf("본문 칸 구조체를 %d 개만 찾았다 - 재는 쪽이 자리를 잃었다", n)
	}
	fr := finishReq{Followups: []followupReq{{Body: "x"}}}
	if got := fr.mapBodies(func(string) string { return "y" }).(finishReq); got.Followups[0].Body != "y" {
		t.Fatal("finishReq.mapBodies 가 후속 본문을 안 바꾼다 - followupReq 예외가 거짓이다")
	}
}

// TestTailFollowsAttachNextTable 은 꼬리가 사유마다 attach.NextOf 한 표를 그대로 따르는지 표 전부(숫자 꼴 포함)를 돌며 잰다: 다시 할
// 사유는 「다시:」(이 기기) · 「다시 올리기」(MCP · 훅), 고친 뒤 같은 경로로 올리는 사유는 「고친 뒤:」 · 「고친 뒤 올리기」 명령을 내고,
// 고칠 길 · 다시 하기 전 글은 그 표의 글이다 - cmd/fd 에 따로 사유 집합이 없다.
func TestTailFollowsAttachNextTable(t *testing.T) {
	rs := append(attach.Reasons(), "서버 오류 503", "서버 오류 413", "서버 오류 400", "상한 초과(그림 20 MiB)")
	if len(attach.Reasons()) == 0 {
		t.Fatal("사유 표가 비었다")
	}
	for _, reason := range rs {
		n, ok := attach.NextOf(reason)
		if !ok {
			t.Fatalf("%q 가 표에 없다", reason)
		}
		r := &AttachReport{Target: "it-1", Project: "pj", Entries: []attach.Entry{
			{Kind: "파일", Name: "n.txt", Local: "/s/n.txt", Outcome: attach.Failed, Reason: reason}}}
		local, remote := r.Tail(true), r.Tail(false)
		then := n.ThenCmd && !n.Retry
		for _, c := range []struct {
			text string
			in   string
			want bool
		}{
			{"다시: fd attach /s/n.txt --kind 파일 --item it-1 --project pj", local, n.Retry},
			{"고친 뒤: fd attach /s/n.txt --kind 파일 --item it-1 --project pj", local, then},
			{"다시 올리기: fd attach <경로>", remote, n.Retry},
			{"고친 뒤 올리기: fd attach <경로>", remote, then},
			{"/s/n.txt", remote, false},
		} {
			if got := strings.Contains(c.in, c.text); got != c.want {
				t.Errorf("%q: 「%s」 %v, 바란 것 %v (표 %+v)\n%s", reason, c.text, got, c.want, n, c.in)
			}
		}
		label := "고칠 길("
		if n.Retry {
			label = "다시 하기 전("
		}
		want := label + reason + "): " + n.Fix
		for _, l := range []string{local, remote} {
			if got := strings.Contains(l, want); got != (n.Fix != "") {
				t.Errorf("%q: 「%s」 줄 %v, 표의 글 %q\n%s", reason, label, got, n.Fix, l)
			}
		}
	}
}

// TestSecretContentTailHasItsOwnLine 은 「비밀 꼴 내용」 거절이 「옮겨 올려라」(고칠 길) · 「다시:」 대신 그 사유 전용 한 줄을 내는지 잰다 -
// 옮겨도 같은 내용이다. 이름 거절은 고칠 길을 그대로 낸다(받침).
func TestSecretContentTailHasItsOwnLine(t *testing.T) {
	r := &AttachReport{Target: "it-1", Entries: []attach.Entry{
		{Kind: "파일", Name: "notes.txt", Local: "/s/notes.txt", Outcome: attach.Failed, Reason: attach.ReasonSecretContent}}}
	for _, local := range []bool{true, false} {
		l := r.Tail(local)
		if !strings.Contains(l, "어디로 옮겨도 못 올린다") || strings.Contains(l, "옮긴 뒤") || strings.Contains(l, "다시") {
			t.Fatalf("비밀 꼴 내용 꼬리(local=%v):\n%s", local, l)
		}
	}
	r.Entries[0].Reason = attach.ReasonSecret
	if l := r.Tail(true); !strings.Contains(l, "옮긴 뒤") || strings.Contains(l, "어디로 옮겨도") {
		t.Fatalf("비밀 꼴 이름 꼬리:\n%s", l)
	}
}

// TestAttachTailSaysDeniedNameIsNotRefillable 는 참조 거절 표본에 이름 거절(denied_name)이 있으면 꼬리가 「다시 채우기로 안 풀린다」를 따로
// 내는지 잰다 - 그것만 있으면 다시 채우기 길을 안 내고(헛걸음), 다른 거절이 섞이면 둘 다 낸다.
func TestAttachTailSaysDeniedNameIsNotRefillable(t *testing.T) {
	sha := strings.Repeat("a", 64)
	entries := []attach.Entry{{Kind: "그림", Name: "a.png", SHA: sha, Outcome: attach.Uploaded}}
	for _, c := range []struct {
		refs           string
		denied, refill bool
	}{
		{"added=0; refused=1; first=" + sha + ":" + store.RefDeniedName, true, false},
		{"added=0; refused=2; first=" + sha + ":" + store.RefDeniedName + "," + sha + ":unavailable", true, true},
		{"added=0; refused=1; first=" + sha + ":unavailable", false, true},
		{"added=0; refused=9", false, true}, // 표본 없음 - 모르는 채로 다시 채우기 길
	} {
		head := strings.SplitN((&AttachReport{Sent: true, Refs: c.refs, Entries: entries}).Tail(false), "\n", 2)[0]
		if strings.Contains(head, "다시 채우기로 안 풀린다") != c.denied || strings.Contains(head, "/api/v1/attachments/refs") != c.refill {
			t.Errorf("%s:\n%s", c.refs, head)
		}
	}
}
