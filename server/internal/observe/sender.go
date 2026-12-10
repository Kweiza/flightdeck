package observe

import (
	"context"
	"net/http"
)

// Sender 는 관측의 HTTP 길이다 - 구현은 cmd/fd(설정의 저장 토큰으로만 짓고, PUT 은 리다이렉트를 전부 거절하며, healthz 는 자격 없이).
type Sender interface {
	// Capability 는 서버의 /healthz 를 자격 없이 읽는다. 서버에 닿지 못했거나 정상 healthz 가 아니면 오류다.
	Capability(ctx context.Context) (Capability, error)
	// Put 은 보내기 전의 **마지막 로컬 I/O**(평문 동의 재확인 같은 파일 읽기)를 끝낸 뒤 prepare 를 한 번 불러 보낼 바이트를 받고, 그대로
	// PUT /api/v1/observations 로 보낸다(멱등 키 없음). prepare 가 거짓이면 보내지 않고 NotSent 다 - 나이 판정이 prepare 안에 있어 판정과
	// 전송 사이에 디스크 대기가 끼지 않는다. 보내기 전 거절(평문 등)이면 prepare 를 안 부르고 Unreached 다. 응답은 상태 · 머리 ·
	// 본문(상한 안)을 그대로 넘긴다.
	Put(ctx context.Context, prepare func() ([]byte, bool)) Reply
	// Bound 는 이 송신이 실제로 가는 곳의 목적지(origin + 기준 경로)와 싣는 자격의 지문(CredFP)이다. Once 는 대상과 이 둘이 같을 때만
	// 보낸다 - 잠금 · 순번 · 상태를 고르는 대상(t.Dest)과 실제 송신 목적지가 갈리면 저장소 자료가 다른 서버(같은 호스트의 다른 서비스
	// 포함)로 간다.
	Bound() (dest, credFP string)
}

// Capability 는 healthz 의 관측 능력과 빌드 좌표다.
type Capability struct {
	Observations bool
	Build        string // 빌드 좌표를 한 글로 접은 것
}

// Reply 는 PUT 한 번의 결과다. Err 가 있으면 Status 는 0 이다: Unreached 면 요청이 서버에 닿지 않은 것(연결 실패 · 보내기 전 거절 -
// 쓴 것이 없다), 아니면 결과 모름(보낸 뒤 끊김 · 읽기 실패)이다. NotSent 면 prepare 가 보내지 말라 했다(망에 아무것도 안 나갔다).
// TooLarge 면 응답 본문이 읽기 상한을 넘었다(Body 는 상한까지).
type Reply struct {
	Status    int
	Header    http.Header
	Body      []byte
	Err       error
	Unreached bool
	NotSent   bool
	TooLarge  bool
}
