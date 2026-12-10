package observe

import (
	"context"
	"net/http"
)

// Sender 는 관측의 HTTP 길이다 - 구현은 cmd/fd(설정의 저장 토큰으로만 짓고, PUT 은 리다이렉트를 전부 거절하며, healthz 는 자격 없이).
type Sender interface {
	// Capability 는 서버의 /healthz 를 자격 없이 읽는다. 서버에 닿지 못했거나 정상 healthz 가 아니면 오류다.
	Capability(ctx context.Context) (Capability, error)
	// Put 은 body 를 그대로 PUT /api/v1/observations 로 보낸다(멱등 키 없음). 응답은 상태 · 머리 · 본문(상한 안)을 그대로 넘긴다.
	Put(ctx context.Context, body []byte) Reply
	// Bound 는 이 송신이 실제로 가는 곳의 origin 과 싣는 자격의 지문(CredFP)이다. Once 는 대상과 이 둘이 같을 때만 보낸다 - 잠금 · 순번 ·
	// 상태를 고르는 대상(t.Origin)과 실제 송신 목적지가 갈리면 저장소 자료가 다른 서버로 간다.
	Bound() (origin, credFP string)
}

// Capability 는 healthz 의 관측 능력과 빌드 좌표다.
type Capability struct {
	Observations bool
	Build        string // 빌드 좌표를 한 글로 접은 것 - 바뀌면 능력 기억을 버린다
}

// Reply 는 PUT 한 번의 결과다. Err 가 있으면 Status 는 0 이다: Unreached 면 요청이 서버에 닿지 않은 것(연결 실패 - 쓴 것이 없다), 아니면
// 결과 모름(보낸 뒤 끊김 · 읽기 실패)이다.
type Reply struct {
	Status    int
	Header    http.Header
	Body      []byte
	Err       error
	Unreached bool
}
