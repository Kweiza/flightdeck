package auth

// AccountPrincipal 은 p 가 계정이 정해진 주체(기기 토큰 · 화면 세션)인가다. 순수 함수다. 첨부는 활성 계정의 것이라 표면 앞 판정(올리기 ·
// 묻기 403 · 내려받기 401 · 참조 채우기의 account_required)이 이것을 본다 - 무엇을 볼 수 있는가(CanView)가 아니라 누구인지 아는가다. 계정이
// 없는 주체(전환 단계의 공용 토큰 · 무인증 · 부트스트랩 · 게이트를 안 지난 영값)는 거짓이다: 누구인지 모르는 주체가 남의 바이트를 열람하거나
// 다른 카드에 다시 붙이는 길을 열지 않는다(성공 기준 「로그인 없음 401 · 끈 계정 401」). 계정이 꺼졌는지 · 기기가 철회됐는지는 게이트(요청마다)와
// 쓰기 Tx 의 ActorNow 가 잰다 - 이 함수는 주체의 종류만 본다.
func AccountPrincipal(p Principal) bool {
	return p.AccountID != "" && (p.Kind == KindDevice || p.Kind == KindWeb)
}

// CanView 는 주체 p 가 프로젝트 project 의 내용을 볼 수 있는가다. 순수 함수다(스펙 4.6.2 「판정은 CanView(주체, 프로젝트) 한 함수」).
//
// 지금은 서버 하나 = 팀 하나라 인증된 주체면 모든 프로젝트를 본다(DESIGN 「서버 보드」의 열람 범위): 계정 주체(AccountPrincipal)와, 계정이
// 없는 단계의 전권 주체 - 전환 단계의 공용 토큰(KindShared)과 FD_TOKEN 이 빈 서버의 무인증 통과(KindAnonymous) - 다. 그 두 단계에는
// 계정이 없어 사람으로 가를 수 없고, 옛 동작 그대로 보드 · REST 를 읽는다. 부트스트랩(첫 관리자 만들기 한 자리)과 게이트를 안 지난 영값 ·
// 계정 없는 기기 · 화면 주체는 거짓이다. project 가 빈 글이면 프로젝트를 고르지 않은 읽기(프로젝트 없는 판단 · 여러 프로젝트를 걸친
// 목록의 입구)이고, 같은 규칙이다.
//
// 첨부는 이 판정 앞에 AccountPrincipal 을 따로 건다(judge.AttachmentAccess - 누구인지 모르는 주체는 남의 바이트를 못 본다).
//
// ★ 프로젝트별 열람이 생기면 이 한 함수가 바뀐다. 부르는 자리는 첨부 판정(judge.AttachmentAccess)과 REST · 보드 읽기의 관문
// (api 의 viewableAs · visibleOnly) 뿐이다 - judge 와 api 의 호출 그래프 감사가 그 자리와, 모든 읽기 경로가 관문을 지나는지를 잰다.
func CanView(p Principal, project string) bool {
	_ = project
	switch p.Kind {
	case KindShared, KindAnonymous:
		return true
	}
	return AccountPrincipal(p)
}
