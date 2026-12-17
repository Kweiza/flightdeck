// Package screen 은 api 가 그리는 계정 화면(로그인 · 가입 · 암호 정하기 · 기기 승인 · 결과)의 값 꼴과 렌더러 경계다.
//
// ★ 이 꾸러미가 있는 까닭. 자격증명 · 쿠키 · 시도 제한에 닿는 쓰기는 api 가 쥐고, 템플릿은 web 이 쥔다. api 는 web 을 import 하지
// 않는다(의존 방향이 거꾸로다). 그래서 두 꾸러미가 함께 아는 값 꼴을 여기 두고, web 이 Renderer 를 구현하고, 조립(fd serve)이 한 번
// 꽂는다. 화면마다 콜백을 하나씩 두면 조립의 잇기가 화면 수만큼 늘고 하나가 빠져도 조용하다.
//
// ★ 값에는 비밀을 담지 않는다 - 예외는 Result.Link 하나다(초대 · 재설정 링크를 한 번 보이는 자리). 시도한 암호 · 토큰 · 코드를 되비추는
// 칸이 없는 것이 그 규율의 자리다.
package screen

import (
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ProjectViewPath 는 대시보드의 핀 · 보관 쓰기 경로다(관리자만). api 의 멱등 재생이 이 글자로 그 쓰기를 알아본다(api.ReplayRule).
// web 은 라우트 감사가 리터럴만 읽으므로 같은 글자를 적어 걸고, web 의 시험이 이 상수로 그 라우트를 친다 - 한쪽만 바뀐 날 재생의
// 관리자 재검사가 조용히 빠지지 않고 그 시험이 404 로 빨개진다.
const ProjectViewPath = "/actions/project-view"

// DashboardPath 는 옛 대시보드의 자리다 - 새 서버 보드가 GET / 를 받는 동안 옮겨 둔 곳이다(진행 · 레인 · 회수가 보드로 옮겨 가면
// 걷힌다). api 의 화면 경로 판정(JudgeScreenPath - 쿠키 인정)과 web 의 되돌아가기 자리가 이 글자 하나를 본다. web 은 라우트 감사가
// 리터럴만 읽으므로 같은 글자를 적어 걸고, web 의 시험이 이 상수로 그 라우트를 친다.
const DashboardPath = "/dashboard"

// BoardBookmarkPath 는 걷은 로컬 보드의 책갈피 자리다(`/index.html?project=P&item=X` - 알림 글 · 옛 링크). web 이 그 경로를 서버 보드로
// 넘기고(303), 사람은 브라우저(쿠키)로 연다 - 그래서 api 의 화면 경로 판정(JudgeScreenPath - 쿠키 인정)이 이 글자 하나를 본다. web 은 라우트
// 감사가 리터럴만 읽으므로 같은 글자를 적어 걸고, web 의 시험이 이 상수로 그 라우트를 친다.
const BoardBookmarkPath = "/index.html"

// FontPath 는 화면 글꼴(Wanted Sans 가변 서브셋, SIL OFL 1.1)의 자리다. web 이 GET /ui/font/{name} 으로 내고 계정 화면 틀이 이 자리를 문서
// 깊이에 맞춘 상대경로로 부른다. api 의 인증 관문은 이 한 자리만 자격증명 앞에서 통과시킨다(JudgeScreenFont) - 로그인 · 가입 · 암호 정하기
// 화면은 세션이 생기기 전에 뜨므로 관문 뒤에 두면 그 화면의 글꼴 요청이 401 로 접힌다(unauthorized 지표도 화면을 열 때마다 는다).
// 글꼴은 공개 파일이라 무인증으로 내도 알리는 상태가 없다.
const FontPath = "/ui/font/WantedSansVariable.woff2"

// 갈래 관리 화면의 주소 꼴이다: `/projects/{key}/subprojects`(스펙 「서버 보드」 4.12.7). web 이 그 경로를 보드의 갈래 화면
// (`/?page=subprojects&project=key`)으로 넘기고, api 의 화면 경로 판정(JudgeScreenPath - 쿠키 인정)이 같은 술어(IsSubprojectsPath)를 본다.
// web 은 라우트 감사가 리터럴만 읽으므로 같은 꼴을 적어 걸고, web 의 시험이 SubprojectsPath 로 그 라우트를 친다.
const (
	projectsSegment    = "projects"
	subprojectsSegment = "subprojects"
)

// SubprojectsPath 는 프로젝트 id 의 갈래 관리 화면 주소(이 서버 안 절대 경로)다. id 는 한 마디로 이스케이프한다. 순수 함수다.
func SubprojectsPath(id string) string {
	return "/" + projectsSegment + "/" + url.PathEscape(id) + "/" + subprojectsSegment
}

// IsSubprojectsPath 는 **이스케이프된** 요청 경로 escaped(r.URL.EscapedPath())가 갈래 관리 화면 주소인가다: `/projects/<빈 글 아닌 한
// 마디>/subprojects`. 순수 함수다.
//
// ★ 마디는 라우터(net/http.ServeMux)와 같은 자리에서 가른다: 이스케이프된 경로를 `/` 로 자르고 마디마다 푼 값을 잰다. 그래서 키의
// `%2F` 는 한 마디 안에 남는다(SubprojectsPath 가 짓는 꼴 그대로). 푼 경로(r.URL.Path)로 재면 `a/b` 키가 두 마디로 보여, 라우터는 그
// 주소를 받는데 인증 관문은 화면이 아니라고 쿠키를 안 받는다(로그인 뒤에도 401).
func IsSubprojectsPath(escaped string) bool {
	rest, ok := strings.CutPrefix(escaped, "/")
	if !ok {
		return false
	}
	seg := strings.Split(rest, "/")
	if len(seg) != 3 {
		return false
	}
	for i, s := range seg {
		u, err := url.PathUnescape(s)
		if err != nil {
			return false
		}
		seg[i] = u
	}
	return seg[0] == projectsSegment && seg[1] != "" && seg[2] == subprojectsSegment
}

// View 는 그릴 화면 하나다. 이 꾸러미의 꼴만 만족한다.
type View interface{ screenView() }

// Renderer 는 화면 하나를 그 상태 코드로 쓴다. 상태 코드는 부르는 쪽(api)이 정한다 - 401 · 404 · 429 가 화면을 고르는 축이 아니다.
type Renderer interface {
	Render(w http.ResponseWriter, r *http.Request, status int, v View)
}

// RendererFunc 는 함수 하나를 Renderer 로 쓴다(http.HandlerFunc 와 같은 꼴).
type RendererFunc func(w http.ResponseWriter, r *http.Request, status int, v View)

// Render 는 f 를 부른다.
func (f RendererFunc) Render(w http.ResponseWriter, r *http.Request, status int, v View) {
	f(w, r, status, v)
}

// Login 은 로그인 폼이다.
type Login struct {
	// Error 는 직전 시도의 사유다. 비면 첫 방문이다.
	Error string
	// Next 는 로그인 뒤 돌아갈 자리다(부르는 쪽이 이미 JudgeNext 를 지난 값이다 - 렌더러가 다시 재지 않는다).
	Next string
	// Action 은 폼 action 의 상대경로다(부르는 쪽이 JudgeLoginAction 으로 계산했다).
	Action string
	// Password 가 참이면 로그인 이름 · 암호 칸을 먼저 보이고 로그인 코드 · 서버 토큰 칸은 접어 둔다(원장이 있는 서버).
	Password bool
}

// PendingDevice 는 가입 화면이 보이는 대기 기기 하나다 - 그 초대 흐름(fd login --invite)에서 묶인 기기 코드다.
type PendingDevice struct {
	UserCode    string
	Name        string
	IP          string
	RequestedAt time.Time
}

// Signup 은 초대 가입 폼이다.
type Signup struct {
	Error  string
	Action string
	// Token 은 그 초대 링크의 토큰이다. 폼이 숨은 칸으로 싣는다(탑재 안의 한 마디 경로 POST /invite 로 제출된다).
	Token string
	// Role · ExpiresAt 은 그 초대의 사실이다.
	Role      string
	ExpiresAt time.Time
	// Login · DisplayName 은 거절 뒤 다시 채우는 값이다(암호는 다시 채우지 않는다).
	Login       string
	DisplayName string
	// Devices 는 가입하며 함께 승인할 수 있는 기기들이다. 사람이 터미널에 뜬 코드와 같은 것을 골라야 그 한 건만 승인된다.
	Devices []PendingDevice
}

// Reset 은 암호 정하기 폼이다. LiveDevices 는 지금 살아 있는 그 계정의 기기 토큰 수다(정하면 끊긴다).
type Reset struct {
	Error       string
	Action      string
	Token       string // 그 재설정 링크의 토큰 - 숨은 칸(POST /reset)
	Login       string
	ExpiresAt   time.Time
	LiveDevices int
}

// ResetEnds 는 재설정 링크로 암호를 정하면 무엇이 끝나는가다 - 암호 정하기 화면(제출 전)과 관리 화면의 링크 결과가 같은 글을 싣는다.
const ResetEnds = "암호를 정하면 이 계정의 다른 화면 로그인, 기기 토큰, 승인해 두고 아직 토큰을 안 받은 기기 요청(fd login)이 모두 끝난다. " +
	"계속 쓸 기기마다 fd login 을 다시 한다."

// EndsNotice 는 ResetEnds 다(화면 틀이 부른다).
func (Reset) EndsNotice() string { return ResetEnds }

// DevicePreview 는 승인 전에 보이는 기기 요청이다.
type DevicePreview struct {
	UserCode    string
	Name        string
	IP          string
	RequestedAt time.Time
	ExpiresAt   time.Time
	// Target 은 승인하면 토큰이 달릴 기기를 사람 말로 적은 것이다(새 기기 · 기존 기기 X 대체).
	Target string
}

// Device 는 기기 승인 화면이다. Preview 가 nil 이면 코드 입력 단계다 - 승인 단추는 미리보기 단계에서만 나온다.
type Device struct {
	Error string
	// PreviewAction · ApproveAction 은 두 폼의 상대경로다.
	PreviewAction string
	ApproveAction string
	Preview       *DevicePreview
}

// Result 는 쓰기 결과 한 장이다.
type Result struct {
	Title   string
	Message string
	// Link 는 한 번만 보이는 링크(상대경로, 비밀 포함)다. 비면 없다. 화면이 브라우저 주소로 절대 주소를 채운다.
	Link     string
	LinkNote string
	// Back · BackLabel 은 돌아갈 자리(상대경로)와 그 이름이다.
	Back      string
	BackLabel string
}

// Admin 은 관리 화면 한 장이다(관리자 계정의 화면 세션만 본다).
type Admin struct {
	// Notice · Error 는 직전 쓰기의 결과 한 줄이다(비밀은 없다 - 초대 · 재설정 링크는 Result 로 한 번 보인다).
	Notice string
	Error  string
	// Base 는 이 문서에서 서버 뿌리로 가는 상대 접두다(`./` · `../` …). 폼 action 은 `{{.Base}}actions/admin/<동작>` 이다.
	Base string
	// Key 는 이 렌더의 멱등 키 접두다. 폼마다 `?key={{.Key}}-<동작>-<대상>` 으로 싣는다 - 같은 장의 더블클릭은 같은 키로 접히고,
	// 새 렌더는 새 키다(대시보드의 Page.WriteKey 와 같은 규율).
	Key string
	// SelfID 는 보고 있는 관리자 자신의 계정 id 다(자기 행의 단추를 가린다).
	SelfID   string
	Accounts []AdminAccount
	Invites  []AdminInvite
	Devices  []AdminDevice
	Projects []AdminProject
	Settings []AdminSetting
	// AttachLimits 는 첨부 상한 고치기 폼이다(설정 표 아래).
	AttachLimits AdminAttachLimits
}

// AdminAttachLimits 는 관리 화면의 첨부 상한 폼이다. 칸 값은 그대로 다시 보내도 읽히는 꼴(「20GiB」 · 「1234」)이다.
type AdminAttachLimits struct {
	Image, Video, File, Total string
	// Source 는 지금 값의 근원 한 줄이다(화면에서 정함 · 기동 환경). Error 는 화면이 정한 값을 못 읽은 까닭이다(그동안 새 올리기는 꺼진다).
	Source, Error string
	// Saved 면 「기동 환경값으로 되돌리기」 단추가 보인다. Editable 이 거짓이면(첨부 자리가 멈췄거나 없다) 폼 대신 까닭만 보인다.
	Saved, Editable bool
}

// AdminAccount 는 계정 목록 한 행이다.
type AdminAccount struct {
	ID, Login, DisplayName, Email, Role string
	Disabled, HasPassword               bool
	LiveDevices                         int
	CreatedAt                           time.Time
}

// AdminInvite 는 초대 목록 한 행이다. State 는 live · used · revoked · expired 중 하나다.
type AdminInvite struct {
	ID, Role, Email, CreatedBy, UsedBy, State string
	CreatedAt, ExpiresAt                      time.Time
}

// AdminDevice 는 기기 목록 한 행이다(토큰은 앞 8글자만).
type AdminDevice struct {
	ID, Account, Name, TokenPrefix string
	Live                           bool
	IssuedAt, LastSeen, RevokedAt  time.Time
}

// AdminProject 는 프로젝트 목록 한 행이다. 보관 · 되살리기는 대시보드의 표시 축 동작(/actions/project-view, back=admin)이고,
// 지우기는 두 단계(세기 → 확인)다.
type AdminProject struct {
	ID       string
	Pinned   bool
	Archived bool
	// Subprojects 는 그 프로젝트 갈래 관리 화면으로 가는 상대 주소다(SubprojectsPath - 화면 경로 접두 뒤에서도 맞게 api 가 상대로 짓는다).
	Subprojects string
}

// AdminSetting 은 서버 설정 한 줄이다(읽기 전용 - 고칠 수 있는 설정은 따로 폼이 있다: AdminAttachLimits).
type AdminSetting struct {
	Name, Value, Note string
}

// RemoveProject 는 프로젝트 지우기의 확인 단계다. Refusal 이 비면 지울 수 있고, 확인 폼(Action · Key)이 보인다.
type RemoveProject struct {
	Project string
	// Deleted · Kept · Blocking 은 셈을 지우기가 하는 일로 나눈 것이다(store.PlanProjectRemoval): 지울 행 · 남기는 기록 ·
	// 지우기를 막는 셈(표 이름 → 수, 0 은 없다).
	Deleted  map[string]int
	Kept     map[string]int
	Blocking map[string]int
	// Cleared 는 지우지 않고 칸만 비우는 남의 행이다(다른 프로젝트 자식의 낡은 부모 칸).
	Cleared map[string]int
	Refusal string
	Reason  string
	Action  string
	Key     string
	Back    string
}

// PurgeAttachment 는 관리자 첨부 지우기의 확인 단계다(세기 → 확인 두 단계). 확인 폼은 본 셈(Rows · Refs)을 되싣는다 - 지우기 Tx 가 같은
// 셈을 다시 재고 다르면 아무것도 안 지우고 이 화면을 Changed 와 함께 다시 보인다.
type PurgeAttachment struct {
	SHA    string
	Reason string
	// Rows 는 첨부 행(올린 계정마다 하나), Refs 는 참조 행, Items · Judgments 는 참조하는 서로 다른 카드 · 판단 수다.
	Rows, Refs, Items, Judgments int
	// ProjectCount 는 참조의 서로 다른 프로젝트 수, Projects 는 그 앞 몇 개의 이름이다(프로젝트 없는 판단 참조는 빈 글).
	ProjectCount int
	Projects     []string
	Size, Mime   string
	// Placed · Orphans · Held 는 바이트 자리다: 제자리(열람이 닿는다) · 격리본 수 · 비밀 꼴이라 뺀 보관본(held/).
	Placed  bool
	Orphans int
	Held    bool
	// Changed 는 확인한 셈이 그사이 바뀌어 지우지 않았다는 문장이다(빈 글이면 첫 확인).
	Changed string
	Action  string
	Key     string
	Back    string
}

// Landing 은 화면 탑재 밖에서 자격증명 없이 온 화면 요청에 내는 한 장이다 - 로그인 폼 대신이다.
//
// ★ 탑재 이름(보드 주소의 짐작할 수 없는 마디)을 싣지 않는다. 같은 호스트의 다른 서버도 이 응답을 받을 수 있다 - 이름을 알려 주면 그
// 서버가 브라우저를 그 경로로 불러 로그인 쿠키를 받는다. 이 브라우저가 앞서 보드를 열었으면 보드가 이 출처의 localStorage 에 적어 둔
// 이름으로 화면의 스크립트가 탑재 안의 같은 자리로 넘어간다(다른 포트의 페이지는 이 출처의 localStorage 를 못 읽는다).
type Landing struct {
	// Target 은 탑재 안의 같은 자리를 가리키는 상대 주소이고 탑재 이름 자리에 LandingSlot 이 있다. 비면 스크립트가 넘어가지 않는다.
	Target string
	// Post 면 Target 으로 빈 폼을 POST 한다(옛 탭의 로그아웃을 탑재 안의 로그아웃으로 잇는다). 아니면 Target 으로 옮긴다.
	Post bool
}

// LandingSlot 은 Landing.Target 에서 탑재 이름이 들어갈 자리다. 탑재 이름의 꼴(`fd-<포트>-<꼬리>`)이 아니라 엉뚱한 이름으로 새지 않는다.
const LandingSlot = "__fd_mount__"

func (Landing) screenView()         {}
func (Login) screenView()           {}
func (Signup) screenView()          {}
func (Reset) screenView()           {}
func (Device) screenView()          {}
func (Result) screenView()          {}
func (Admin) screenView()           {}
func (RemoveProject) screenView()   {}
func (PurgeAttachment) screenView() {}
