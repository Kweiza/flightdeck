package main

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/kweiza/flightdeck/internal/auth"
)

// `fd login --invite -` - 초대 링크로 가입하며 이 기기를 함께 로그인한다(설계 「계정 · 기기」).
//
// ★ 흐름은 기기 코드 흐름 그대로다. 다른 것은 둘뿐이다: 서버 주소를 링크에서 읽고, 기기 코드 요청 본문에 초대 토큰(invite)을 실어
// 서버가 그 코드를 초대에 묶게 한다 - 가입 화면이 그 초대에 묶인 대기 기기를 보이고, 사람이 터미널의 코드와 같은 것을 골라 가입하면 그
// 한 건만 승인된다. 폴링 · 저장은 fd login 과 같다.
//
// ★ 초대 링크는 그 자체가 비밀이다(쓰기 전까지 누구든 그 링크로 가입한다). 그래서 기본 꼴은 `--invite -`(표준 입력 한 줄, 터미널이면
// 거절 - readStdinSecret)다. 인자 꼴(`--invite <링크>`)도 받지만 셸 기록과 남이 보는 프로세스 인자에 남으므로 안내하지 않는다. 링크 ·
// 토큰 원값은 화면 · 오류 · 로그에 다시 찍지 않는다 - 찍는 것은 서버 주소(origin)뿐이다.
//
// ★ 토큰은 요청 본문에만 실린다(URL · 헤더가 아니다). 다른 출처로 가는 리다이렉트는 따라가기 전에 거절된다(checkRedirect) - 307 · 308 은
// 본문을 그대로 다시 보내므로, 따라가면 그 토큰이 다른 서버로 간다.

// inviteFlagExample 은 `--invite -` 의 바른 예다. 링크를 화면(반향) · 셸 기록 · 프로세스 인자에 안 남기고 넣는다.
const inviteFlagExample = `read -rs L; printf '%s\n' "$L" | fd login --invite -; unset L`

// InviteLink 는 초대 링크(`<서버 주소>/invite/<초대 토큰>`)를 푼 것이다. Token 은 비밀이다 - 화면 · 오류 · 로그에 안 싣는다.
type InviteLink struct {
	// Server 는 fd login <주소> 의 그 주소다 - 경로 접두를 둔 배포면 그 접두까지, 끝 / 없음.
	Server string
	Token  string
}

// ParseInviteLink 는 초대 링크를 서버 주소와 초대 토큰으로 푼다. 순수 함수다. 마지막 `/invite/` 앞이 서버 주소, 뒤 한 마디가 토큰이다
// (끝 / 하나는 받는다). 쿼리 · 조각(#)은 버린다. 토큰이 초대 토큰의 모양(auth.InviteToken)이 아니면 거절한다 - 잘린 링크 · 다른 링크를
// 서버에 내밀지 않는다. 오류에는 링크 원문 대신 그 origin 만 싣는다.
func ParseInviteLink(raw string) (InviteLink, error) {
	const seg = "/invite/"
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return InviteLink{}, errors.New("초대 링크에서 체계 · 호스트를 못 읽었다 - 받은 링크 전체(https://<서버>/invite/<토큰>)를 넣는다")
	}
	origin, _ := OriginOf(u.Scheme + "://" + u.Host)
	if u.User != nil {
		return InviteLink{}, fmt.Errorf("초대 링크(%s)에 사용자 정보(…@)가 있다 - 서버가 낸 링크를 그대로 넣는다", origin)
	}
	p := u.EscapedPath()
	i := strings.LastIndex(p, seg)
	if i < 0 {
		return InviteLink{}, fmt.Errorf("초대 링크(%s)가 아니다 - 경로에 /invite/<토큰> 이 없다", origin)
	}
	tok := strings.TrimSuffix(p[i+len(seg):], "/")
	if kind, ok := auth.KindOf(tok); !ok || kind != auth.InviteToken {
		return InviteLink{}, fmt.Errorf("초대 링크(%s)의 토큰이 초대 토큰(%s…)의 모양이 아니다 - 잘렸거나 다른 링크다. 받은 링크 전체를 넣는다",
			origin, auth.InviteToken)
	}
	return InviteLink{Server: u.Scheme + "://" + u.Host + strings.TrimRight(p[:i], "/"), Token: tok}, nil
}

// deviceCodeFailure 는 기기 코드 요청 실패의 글이다. 초대를 실어 보냈으면 이 CLI 의 고정 문구만 싣는다(failureClass) - 서버 ·
// 프록시 · 전송 층이 돌려준 글(오류 본문 · 메시지 · 코드 · 리다이렉트 대상 · Go 가 인용하는 응답 조각)은 받은 링크를 어떤 꼴로든
// 되비출 수 있고(JSON 이스케이프 · HTML 엔티티 · 몸통 일부만 이스케이프 · 쪼개기), 글자 맞추기 가림은 그 꼴을 다 알아볼 수 없다.
// 초대가 없으면 오류 그대로다(client.do 의 가림은 늘 돈다).
func deviceCodeFailure(err error, invite *InviteLink) string {
	if invite == nil {
		return err.Error()
	}
	return failureClass(err) + " - 초대를 실은 요청이라 서버 · 전송 층이 돌려준 글은 보이지 않는다"
}

// failureClass 는 실패의 갈래를 이 CLI 의 문구로 낸다. 순수 함수다. 받은 값 가운데 싣는 것은 상태 수 하나다. 비밀(초대 토큰 · 폴링
// 비밀)을 실은 요청의 실패가 이것을 쓴다(deviceCodeFailure · deviceTokenFailure).
func failureClass(err error) string {
	var ae *APIError
	var up *UpstreamError
	var refused *TransportRefusal
	switch {
	case errors.As(err, &ae):
		return fmt.Sprintf("상태 %d", ae.Status)
	case errors.As(err, &up):
		return fmt.Sprintf("상태 %d(서버나 그 앞단이 답하지 못했다)", up.Status)
	case errors.As(err, &refused) && refused.AtDial:
		return "보내기를 거절했다(평문 동의한 주소의 연결 상대가 사설 범위 밖이다 - 이름이 어디로 풀리는지 확인하거나 서버를 https 로 연다)"
	case errors.As(err, &refused):
		return "보내기를 거절했다(서버가 다른 출처나 기준 경로 밖으로 리다이렉트했거나 지정한 인증서를 쓸 수 없다)"
	}
	return "서버에 닿지 못했다(주소 · 망 · TLS 를 확인한다)"
}

// resolveInviteLink 는 `--invite` 의 값에서 초대 링크를 고른다. 순수 함수다(stdin · 터미널 판정을 받는다). `-` 이면 표준 입력의 한
// 줄이다 - fd setup --token - 과 같은 함수(readStdinSecret)가 읽는다. 명시했지만 빈 값은 거절한다.
func resolveInviteLink(flag string, stdin io.Reader, isTerminal func(io.Reader) bool) (InviteLink, error) {
	if strings.TrimSpace(flag) == "" {
		return InviteLink{}, errors.New("--invite 에 빈 값을 줬다 - 초대 링크를 표준 입력으로 넣는다(예: " + inviteFlagExample + ")")
	}
	raw := flag
	if flag == "-" {
		v, err := readStdinSecret(stdin, isTerminal, "--invite -", inviteFlagExample)
		if err != nil {
			return InviteLink{}, err
		}
		raw = v
	}
	return ParseInviteLink(raw)
}
