package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/api"
	"github.com/kweiza/flightdeck/internal/service"
)

// fd admin - 계정 단계의 관리자 손잡이 둘.
//
//   - bootstrap: 관리자가 0명인 서버에 FD_TOKEN 으로 첫 관리자를 만든다(POST /admin/bootstrap). 서버를 거친다.
//   - recover: 관리자 계정을 못 쓰게 됐을 때 **서버 컨테이너 안에서** 원장을 직접 열어 새 로그인 코드를 낸다. HTTP 를 안 탄다 -
//     accounts 단계에서 FD_TOKEN 은 관리자가 생긴 뒤 HTTP 어디서도 안 통하므로(auth.Gate), 원장에 닿는 사람만 복구한다.
//
// ★ 로그인 코드는 stdout 에 **한 번** 찍는다. 로그(stderr)에는 싣지 않는다 - 서버도 원값을 안 남긴다(sha256 만).

const adminUsage = `fd admin bootstrap --login <이름> [--name <표시 이름>] [--email <메일>]
                                          관리자가 0명인 서버에 FD_TOKEN 으로 첫 관리자를 만들고 로그인 코드를 낸다
fd admin recover <login> [--db <원장>]   서버 컨테이너 안에서 원장을 직접 열어 그 관리자의 새 로그인 코드를 낸다
                                          (꺼진 관리자면 다시 켠다)
fd admin board-convention [--dry-run] [--restore] [--db <원장>]
                                          서버 컨테이너 안에서 열린 옛 카드(status:owner*)를 status:human* 으로 옮기고
                                          사람 차례의 빈 담당자를 소유자 계정으로 채운다(--restore 는 그 이관을 되돌린다)
`

func (a *App) runAdmin(ctx context.Context, args []string, out io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(out, adminUsage)
		return 2
	}
	switch args[0] {
	case "bootstrap":
		return a.runAdminBootstrap(ctx, args[1:], out)
	case "recover":
		return a.runAdminRecover(ctx, args[1:], out)
	case "board-convention":
		return a.runAdminBoardConvention(ctx, args[1:], out)
	default:
		fmt.Fprintf(out, "모르는 admin 명령: %s\n\n%s", clip(args[0], 40), adminUsage)
		return 2
	}
}

func (a *App) runAdminBootstrap(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("admin bootstrap")
	login := fs.String("login", "", "첫 관리자의 로그인 이름(소문자 · 숫자 · . _ -)")
	name := fs.String("name", "", "표시 이름(비면 로그인 이름)")
	email := fs.String("email", "", "메일(선택)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*login) == "" {
		fmt.Fprint(out, "--login 이 없다\n\n"+adminUsage)
		return 2
	}
	if a.cli.Token == "" {
		fmt.Fprintln(out, "FD_TOKEN 이 비어 있다 - 부트스트랩은 서버의 FD_TOKEN 으로만 부른다")
		return 2
	}
	body := map[string]string{"login": *login, "display_name": *name, "email": *email}
	// ★ 멱등 키를 안 싣는다. 서버가 이 경로를 멱등 표에 안 넣는다(api.JudgeSecretResponse) - 응답이 비밀이라서다.
	raw, _, err := a.cli.do(ctx, http.MethodPost, api.BootstrapPath, body, "")
	if err != nil {
		fmt.Fprintf(out, "부트스트랩 실패: %s\n", err)
		var ae *APIError
		if errors.As(err, &ae) && ae.Status == http.StatusConflict {
			fmt.Fprintln(out, "관리자가 이미 있다면 서버 컨테이너 안에서 fd admin recover <login> 으로 새 코드를 받는다")
		}
		return 1
	}
	var g api.BootstrapGrant
	if err := json.Unmarshal(raw, &g); err != nil {
		fmt.Fprintf(out, "응답을 못 읽었다: %s\n", err)
		return 1
	}
	printLoginCode(out, "첫 관리자를 만들었다", g.Login, g.AccountID, g.LoginCode, g.ExpiresAt)
	if u := BoardURL(a.cli.URL, g.Board); u != "" {
		fmt.Fprintf(out, "보드 %s - 이 주소의 로그인 화면에 코드를 붙여 넣는다(브라우저가 다른 주소 · 포트로 서버를 열면 포트 자리만 그 포트로 바꾼다).\n", u)
	}
	return 0
}

func (a *App) runAdminRecover(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("admin recover")
	dbPath := fs.String("db", "", "원장: Postgres 접속 URL(비면 서버와 같은 자리)")
	login, rest := splitLeadingArg(args)
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if login == "" && fs.NArg() > 0 {
		login = fs.Arg(0)
	}
	if strings.TrimSpace(login) == "" {
		fmt.Fprint(out, "복구할 관리자의 로그인 이름이 없다\n\n"+adminUsage)
		return 2
	}
	st, shown, err := openDB(a.env, a.log, *dbPath, false)
	if err != nil {
		fmt.Fprintf(out, "원장을 못 열었다: %s\n", err)
		return 1
	}
	defer st.Close()
	g, err := st.RecoverAdmin(ctx, login, time.Now())
	if err != nil {
		fmt.Fprintf(out, "복구 실패(%s): %s\n", shown, err)
		return 1
	}
	what := "관리자의 새 로그인 코드를 냈다"
	if g.Reenabled {
		what = "꺼져 있던 관리자를 다시 켜고 새 로그인 코드를 냈다"
	}
	printLoginCode(out, what, g.Login, g.AccountID, g.Code, g.ExpiresAt)
	// 원장을 직접 연 자리라 Host 를 모른다 - 탑재 꼬리만 보이고 포트 자리는 사람이 채운다(브라우저가 서버를 여는 포트).
	if m, err := st.BoardMount(ctx, time.Now); err == nil {
		fmt.Fprintf(out, "보드 <서버 주소>/fd-<브라우저가 여는 포트>-%s/ - 이 주소의 로그인 화면에 코드를 붙여 넣는다.\n", m.Key)
	} else {
		fmt.Fprintf(out, "보드 주소의 꼬리를 원장에서 못 읽었다: %s - 로그인한 기기의 fd whoami 가 보드 주소를 보인다.\n", err)
	}
	return 0
}

// runAdminBoardConvention 은 사람 차례 규약 이관(service.ApplyConvention)이다. recover 처럼 서버 컨테이너 안에서 원장을 직접 연다 -
// 한 Tx 라 중간에 서면 아무것도 안 바뀌고, 다시 돌려도 바뀌는 것이 0 이다. 쓰기 뒤 열린 카드에 옛 이름 · 담당자 없는 사람 차례가
// 남으면 1 로 끝난다.
//
// 거절(꺼진 소유자 · 소유자 기록 없음 등)이면 사유 · 안내(AssignRefusedError.Guidance - HTTP 를 안 타니 APIError 처럼 실려 오지 않는다)와
// 바꾸기 전 원장 수를 내고 1 로 끝난다. 미리 보기도 같다 - 이관 전 확인(README)이 보는 끝 줄은 거절에도 나온다.
func (a *App) runAdminBoardConvention(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("admin board-convention")
	dbPath := fs.String("db", "", "원장: Postgres 접속 URL(비면 서버와 같은 자리)")
	dry := fs.Bool("dry-run", false, "바꿀 것만 보이고 쓰지 않는다")
	restore := fs.Bool("restore", false, "이관 기록(item.convention)으로 되돌린다 - 이관 뒤 다른 쓰기로 바뀐 카드는 건너뛴다")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	st, shown, err := openDB(a.env, a.log, *dbPath, false)
	if err != nil {
		fmt.Fprintf(out, "원장을 못 열었다: %s\n", err)
		return 1
	}
	defer st.Close()
	res, err := service.New(st, a.log).ApplyConvention(ctx, *restore, *dry, "fd admin board-convention")
	if err != nil {
		fmt.Fprintf(out, "규약 이관 실패(%s): %s\n", shown, err)
		var refused *service.AssignRefusedError
		if errors.As(err, &refused) && refused.Guidance != "" {
			fmt.Fprintln(out, refused.Guidance)
		}
		printLedgerUnassigned(out, res)
		return 1
	}
	what := "옮겼다"
	if *restore {
		what = "되돌렸다"
	}
	if *dry {
		what += "(미리 보기 - 쓰지 않았다)"
	}
	fmt.Fprintf(out, "규약 이관 · 열린 카드 %d장을 %s\n", len(res.Changes), what)
	for _, c := range res.Changes {
		fmt.Fprintf(out, "  %s/%s  꼬리표 %v → %v  담당자 %q → %q\n", c.Project, c.ItemID, c.LabelsBefore, c.LabelsAfter,
			c.AssigneeBefore, c.AssigneeAfter)
	}
	for _, s := range res.Skipped {
		fmt.Fprintf(out, "  건너뜀 %s - 닫혔거나 이관 뒤 다른 쓰기가 바꿨다\n", s)
	}
	fmt.Fprintf(out, "남은 열린 카드: 옛 이름 %d · 담당자 없는 사람 차례 %d\n", res.Legacy, res.Unassigned)
	printLedgerUnassigned(out, res)
	if !*restore && (res.Legacy > 0 || res.Unassigned > 0) {
		return 1
	}
	return 0
}

// ledgerUnassignedHead 는 board-convention 이 내는 「바꾸기 전 원장 전체의 담당자 없는 사람 차례 행」 줄 머리다. README 가 이 글자를 인용한다.
const ledgerUnassignedHead = "바꾸기 전 원장의 담당자 없는 사람 차례 행(닫힌 카드 포함): "

// printLedgerUnassigned 는 board-convention 의 끝 줄이다 - 바꾸기 전 원장 전체의 수라 미리 보기에서도 가상 적용 뒤가 아니라 지금
// 원장이고, 이관이 거절돼도 쟀으면 낸다(README 의 Postgres 이관 전 확인이 이 줄을 본다). 못 쟀으면(원장 읽기 실패) 0 으로 꾸미지 않고
// 줄을 안 낸다.
func printLedgerUnassigned(out io.Writer, res service.ConventionResult) {
	if res.LedgerCounted {
		fmt.Fprintf(out, "%s%d\n", ledgerUnassignedHead, res.LedgerUnassigned)
	}
}

// splitLeadingArg 는 첫 인자가 플래그가 아니면 떼어 낸다 - `fd admin recover <login> --db …` 꼴을 받으려고(flag 는 첫
// 위치 인자에서 멈춘다).
func splitLeadingArg(args []string) (string, []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args[0], args[1:]
	}
	return "", args
}

// printLoginCode 는 로그인 코드를 한 번 보인다. 코드 줄은 따로 둔다 - 복사하기 쉽게.
func printLoginCode(out io.Writer, what, login, accountID, code string, expires time.Time) {
	fmt.Fprintf(out, "%s · %s (%s)\n\n  %s\n\n", what, login, accountID, code)
	fmt.Fprintf(out, "이 코드를 보드 로그인 화면에 붙여 넣어라 - 한 번만 쓰고 %s 에 만료되며, 다시 보이지 않는다.\n",
		expires.UTC().Format(time.RFC3339))
}
