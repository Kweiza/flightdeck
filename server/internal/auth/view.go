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
// 지금은 서버 하나 = 팀 하나라 계정 주체면 모든 프로젝트를 본다(DESIGN 「서버 보드」의 열람 범위). project 가 빈 글(프로젝트 없는 판단)이어도
// 같은 규칙이다.
//
// ★ 프로젝트별 열람이 생기면 이 한 함수가 바뀐다. 지금 부르는 자리는 첨부 판정(judge.AttachmentAccess) 하나다(judge 의 호출 그래프 감사가
// 잰다) - 보드 · REST 읽기를 이 함수로 엮는 일은 후속이다.
func CanView(p Principal, project string) bool {
	_ = project
	return AccountPrincipal(p)
}
