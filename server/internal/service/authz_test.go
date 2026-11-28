package service

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
)

// 인가 시험 - 세션 몫의 쓰기는 그 세션을 연 기기만 하고(CanActOnSession), 세션을 받는 서비스 쓰기 전부가 맨 앞에서 그 판정 하나를
// 지난다(감사). HTTP 표면의 403 · 원장 변화 0 은 api 의 ownership_test.go 가 잰다.

func TestCanActOnSession(t *testing.T) {
	sess := model.Session{ID: "s1", MachineID: "m-a"}
	cases := []struct {
		name string
		p    auth.Principal
		ok   bool
	}{
		{"세션을 연 기기의 토큰", auth.Principal{Kind: auth.KindDevice, AccountID: "a", MachineID: "m-a"}, true},
		{"같은 계정 다른 기기", auth.Principal{Kind: auth.KindDevice, AccountID: "a", MachineID: "m-b"}, false},
		{"다른 계정 다른 기기", auth.Principal{Kind: auth.KindDevice, AccountID: "b", MachineID: "m-b"}, false},
		{"기기 없는 기기 토큰(꼴이 깨진 주체)", auth.Principal{Kind: auth.KindDevice, AccountID: "a"}, false},
		{"공용 토큰(전환 단계)", auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin}, true},
		{"무인증(전환 단계)", auth.Principal{Kind: auth.KindAnonymous, Role: auth.RoleAdmin}, true},
		{"게이트를 안 지난 서버 안 호출", auth.Principal{}, true},
		{"화면 세션", auth.Principal{Kind: auth.KindWeb, AccountID: "a", WebSession: "h"}, false},
		{"부트스트랩", auth.Principal{Kind: auth.KindBootstrap}, false},
		{"모르는 갈래", auth.Principal{Kind: "oidc", AccountID: "a", MachineID: "m-a"}, false},
	}
	for _, c := range cases {
		v := CanActOnSession(c.p, sess)
		if v.OK != c.ok || v.Reason == "" {
			t.Errorf("%s: OK=%v 사유=%q - %v 여야 하고 사유가 있어야 한다", c.name, v.OK, v.Reason, c.ok)
		}
	}
	// 세션의 기기가 빈 행(손으로 만진 원장)은 기기 토큰의 빈 기기와 맞지 않는다.
	if v := CanActOnSession(auth.Principal{Kind: auth.KindDevice, AccountID: "a"}, model.Session{ID: "s0"}); v.OK {
		t.Fatalf("빈 기기끼리 맞았다: %+v", v)
	}
}

func TestJudgeOpenBeforeRegistration(t *testing.T) {
	cases := []struct {
		name  string
		p     auth.Principal
		owner string
		ok    bool
	}{
		{"소유자 계정의 기기", auth.Principal{Kind: auth.KindDevice, AccountID: "owner", MachineID: "m"}, "owner", true},
		{"다른 계정의 기기", auth.Principal{Kind: auth.KindDevice, AccountID: "kim", MachineID: "m"}, "owner", false},
		{"계정이 있는데 소유자를 모른다", auth.Principal{Kind: auth.KindDevice, AccountID: "kim", MachineID: "m"}, "", false},
		{"공용 토큰", auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin}, "owner", true},
		{"무인증", auth.Principal{Kind: auth.KindAnonymous, Role: auth.RoleAdmin}, "", true},
		{"서버 안 호출", auth.Principal{}, "owner", true},
	}
	for _, c := range cases {
		if v := JudgeOpenBeforeRegistration(c.p, c.owner); v.OK != c.ok || v.Reason == "" {
			t.Errorf("%s: %+v - %v 여야 한다", c.name, v, c.ok)
		}
	}
}

// TestActOnSessionRefusesBeforeAnyWrite 는 서비스 쓰기를 직접 불러도(표면 없이) 남의 기기 세션이면 거절되고 원장이 안 바뀌는지다.
func TestActOnSessionRefusesBeforeAnyWrite(t *testing.T) {
	svc, st := newSvc(t)
	ctx := context.Background()
	open, err := svc.OpenSession(ctx, OpenSessionInput{
		Project: "p", ProjectPath: t.TempDir(), MachineID: "m-a", Hostname: "h", Worktree: "/w/a", CCSessionID: "cc-a",
	})
	if err != nil {
		t.Fatal(err)
	}
	other := auth.WithPrincipal(ctx, auth.Principal{Kind: auth.KindDevice, AccountID: "x", MachineID: "m-b"})
	var before int
	if err := st.DB().QueryRow(`SELECT count(*) FROM event`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	err = svc.Beat(other, open.Session.ID, model.SignalPrompt, nil)
	var f *SessionForbiddenError
	if !errors.As(err, &f) {
		t.Fatalf("남의 기기 세션의 신호가 거절되지 않았다: %v", err)
	}
	var after int
	if err := st.DB().QueryRow(`SELECT count(*) FROM event`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("거절된 신호가 이벤트를 %d건 남겼다", after-before)
	}
	own := auth.WithPrincipal(ctx, auth.Principal{Kind: auth.KindDevice, AccountID: "x", MachineID: "m-a"})
	if err := svc.Beat(own, open.Session.ID, model.SignalPrompt, nil); err != nil {
		t.Fatalf("자기 기기 세션의 신호가 거절됐다: %v", err)
	}
	// 원장에 없는 세션은 판정하지 않는다 - 없음의 처방은 뒤의 쓰기가 낸다.
	if err := svc.actOnSession(other, "no-such-session", "beat"); err != nil {
		t.Fatalf("없는 세션에서 인가가 먼저 거절했다: %v", err)
	}
}

// guardedSessionWrites 는 세션을 받는 서비스 쓰기 전부다(메서드 이름). 늘거나 줄면 감사가 빨개진다 - 새 쓰기가 세션을 받으면 그
// 첫 문장이 actOnSession 이어야 하고, 이 목록과 api 의 ownership_test.go 표에 함께 오른다.
var guardedSessionWrites = []string{
	"AddItem", "AddWorkspace", "AmendItem", "Beat", "CutAfter", "DropInbox", "Finish", "Land", "LandLeave", "LandReport",
	"LeaveClaim", "MoveItem", "Note", "Pick", "Prescriptions", "PutInbox", "Rekey", "SetLabels", "SetState",
}

// sessionReadsExempt 는 세션을 받지만 쓰기가 아니라 감사에서 뺀 메서드다: 이름 → 왜.
var sessionReadsExempt = map[string]string{
	"ShowItem":          "읽기다 - 세션은 워크스페이스 관문의 「나」로만 쓴다",
	"GateTargetProject": "판정 도우미다 - 쓰기의 앞에서(actOnSession 뒤에) 불리고 ShowItem 같은 읽기도 쓴다. 아무것도 안 쓴다",
}

// TestSessionWritesAuthorizeFirst 는 원칙의 잠금이다: *Service 의 공개 메서드 중 세션 id 를 받는 것(인자 이름 sessionID, 또는
// SessionID 칸이 있는 입력 구조체 - service · model 패키지) 전부가 **첫 문장**에서 그 세션 id 로 actOnSession 을 부른다. 첫
// 문장이어야 거절이 어떤 쓰기(실패 이벤트 포함)보다도 앞선다.
func TestSessionWritesAuthorizeFirst(t *testing.T) {
	_, self, _, _ := runtime.Caller(0)
	svcDir := filepath.Dir(self)
	modelDir := filepath.Join(svcDir, "..", "model")
	fset := token.NewFileSet()
	hasSessionID := map[string]bool{} // 「패키지.타입」 → SessionID 칸이 있다
	var svcFiles []*ast.File
	for _, dir := range []struct{ path, pkg string }{{svcDir, ""}, {modelDir, "model."}} {
		files, err := filepath.Glob(filepath.Join(dir.path, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			src, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			af, err := parser.ParseFile(fset, f, src, 0)
			if err != nil {
				t.Fatal(err)
			}
			if dir.pkg == "" {
				svcFiles = append(svcFiles, af)
			}
			ast.Inspect(af, func(n ast.Node) bool {
				ts, ok := n.(*ast.TypeSpec)
				if !ok {
					return true
				}
				if st, ok := ts.Type.(*ast.StructType); ok {
					for _, fl := range st.Fields.List {
						for _, nm := range fl.Names {
							if nm.Name == "SessionID" {
								hasSessionID[dir.pkg+ts.Name.Name] = true
							}
						}
					}
				}
				return true
			})
		}
	}
	render := func(e ast.Expr) string {
		var b strings.Builder
		_ = printer.Fprint(&b, fset, e)
		return b.String()
	}
	var guarded, exempt []string
	usedExempt := map[string]bool{}
	for _, af := range svcFiles {
		for _, d := range af.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || !fn.Name.IsExported() || fn.Body == nil {
				continue
			}
			if star, ok := fn.Recv.List[0].Type.(*ast.StarExpr); !ok || render(star.X) != "Service" {
				continue
			}
			want := ""
			for _, fl := range fn.Type.Params.List {
				for _, nm := range fl.Names {
					switch {
					case nm.Name == "sessionID":
						want = nm.Name
					case hasSessionID[render(fl.Type)]:
						want = nm.Name + ".SessionID"
					}
				}
			}
			if want == "" {
				continue
			}
			if why, ok := sessionReadsExempt[fn.Name.Name]; ok {
				usedExempt[fn.Name.Name] = true
				exempt = append(exempt, fn.Name.Name+" ("+why+")")
				continue
			}
			guarded = append(guarded, fn.Name.Name)
			if !firstIsActOnSession(fn, want, render) {
				t.Errorf("%s: 세션(%s)을 받는 쓰기인데 첫 문장이 `if err := s.actOnSession(ctx, %s, …); err != nil` 이 아니다 - "+
					"남의 기기 세션의 몫을 쓰는 길이 열린다(authz.go)", fset.Position(fn.Pos()), want, want)
			}
		}
	}
	sort.Strings(guarded)
	t.Logf("세션을 받는 서비스 쓰기 %d개 · 읽기로 뺀 것 %d개:\n  쓰기 %s\n  뺀 것 %s",
		len(guarded), len(exempt), strings.Join(guarded, " · "), strings.Join(exempt, " · "))
	if got, want := strings.Join(guarded, ","), strings.Join(guardedSessionWrites, ","); got != want {
		t.Errorf("세션을 받는 서비스 쓰기 목록이 바뀌었다:\n  훑은 것 %s\n  잠근 것 %s\n"+
			"새 쓰기면 guardedSessionWrites 와 api 의 ownership_test.go 표에 함께 올려라", got, want)
	}
	for k := range sessionReadsExempt {
		if !usedExempt[k] {
			t.Errorf("예외 표의 %s 가 세션을 받는 메서드가 아니다 - 지워진 것이면 표에서도 지워라", k)
		}
	}
}

// firstIsActOnSession 은 fn 의 첫 문장이 `if err := s.actOnSession(ctx, <arg>, …); err != nil { return … }` 인가다.
func firstIsActOnSession(fn *ast.FuncDecl, arg string, render func(ast.Expr) string) bool {
	if len(fn.Body.List) == 0 {
		return false
	}
	is, ok := fn.Body.List[0].(*ast.IfStmt)
	if !ok || is.Init == nil {
		return false
	}
	as, ok := is.Init.(*ast.AssignStmt)
	if !ok || len(as.Rhs) != 1 {
		return false
	}
	call, ok := as.Rhs[0].(*ast.CallExpr)
	if !ok || render(call.Fun) != "s.actOnSession" || len(call.Args) != 3 {
		return false
	}
	return render(call.Args[1]) == arg && len(is.Body.List) == 1
}
