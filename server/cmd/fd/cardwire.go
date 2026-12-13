package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/kweiza/flightdeck/internal/board"
)

// 카드 칸(decision · lines)의 클라이언트 몫이다.
//
// ★ 구조화 쓰기는 **전용 경로**로만 보낸다(POST /api/v1/items/card · …/{id}/amend/card · …/{id}/finish/card). 이 경로를 모르는 옛 서버는
// 404(no_route) = 쓰기 0 이다 - 옛 경로에 칸을 얹으면 옛 서버가 모르는 칸을 조용히 버리고 결정 없는 카드를 쓴다. /healthz 의 card_fields 를
// 먼저 읽고 고르면 확인과 쓰기 사이에 서버가 바뀔 수 있어 확인과 쓰기를 한 요청으로 합쳤다(조건부 개정이 전용 경로를 쓴 것과 같은 까닭).
// 표지는 404 를 사람에게 설명하는 문구에만 쓰고, 캐시하지 않는다.
//
// ★ 경로를 고르는 자리는 Client.Write 하나다(cardRoute) - CLI · MCP 백엔드 · 작업자 닫기 훅이 모두 그것을 지난다. 부르는 쪽이 경로를 손으로
// 고르면 한 입구가 옛 경로로 칸을 실어 보내는 날이 온다. 카드 쓰기는 아웃박스에 쌓지 않는다(OutboxEligible 은 note 하나 - 그대로).

// cardSuffix 는 전용 경로의 꼬리다(옛 경로 + 이 꼬리).
const cardSuffix = "/card"

// cardBearer 는 카드 칸을 실을 수 있는 쓰기 요청이다.
type cardBearer interface {
	// hasCardFields 는 칸이 하나라도 실렸나다(후속 안 포함).
	hasCardFields() bool
}

func (r addReq) hasCardFields() bool   { return r.Decision != nil || r.Lines != nil }
func (r amendReq) hasCardFields() bool { return r.Decision != nil || r.Lines != nil }
func (r followupReq) hasCardFields() bool {
	return r.Decision != nil || r.Lines != nil
}
func (r finishReq) hasCardFields() bool {
	for _, f := range r.Followups {
		if f.hasCardFields() {
			return true
		}
	}
	return false
}

// cardRoute 는 이 쓰기의 경로다: 칸이 실렸으면 전용 경로(path + /card), 아니면 path 그대로. 순수 함수다.
func cardRoute(path string, body any) string {
	if cb, ok := body.(cardBearer); ok && cb.hasCardFields() {
		return path + cardSuffix
	}
	return path
}

// cardFieldsUnsupported 는 전용 경로가 없는 서버의 코드다(클라이언트가 짓는다 - 서버는 이 코드를 안 낸다).
const cardFieldsUnsupported = "card_fields_unsupported"

// cardRouteFailure 는 전용 경로 쓰기의 실패를 옮긴다. 라우트가 없다는 404(no_route · 코드 없는 평문 404)면 「서버가 카드 칸을 모른다 - 쓰기 0」
// 으로(card_fields_unsupported), 그 밖은 그대로다. 표지(/healthz card_fields)는 그 문구를 고르는 데만 읽는다 - 서버 오류 본문은 싣지 않는다.
func (c *Client) cardRouteFailure(ctx context.Context, err error) error {
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != http.StatusNotFound || (ae.Code != "no_route" && ae.Code != "") {
		return err
	}
	why := "서버가 카드 칸(decision · lines)의 전용 경로를 모르는 판이다"
	if h, herr := c.Healthz(ctx); herr == nil && h.CardFields {
		why = "서버의 /healthz 는 card_fields 를 내는데 전용 경로가 404 다(그 사이 옛 판으로 바뀌었거나 앞단이 경로를 막는다)"
	}
	return &APIError{
		Status: ae.Status, Path: ae.Path, Code: cardFieldsUnsupported, RequestID: ae.RequestID,
		Message:  why + " - 카드를 등록 · 개정 · 마무리하지 않았다(" + cardFieldsUnsupported + ")",
		Guidance: "서버를 올려라(/fd-update). 칸 없이 보내면 결정 · 규약 줄이 빠진 카드가 생기므로 이 클라이언트는 옛 경로로 바꿔 보내지 않는다.",
	}
}

// readArgValue 는 JSON 을 받는 플래그 값이다: `@<경로>` 면 그 파일, 아니면 값 그대로. 못 읽거나 빈 파일이면 오류다 - 빈 목록 · 없음으로 접으면
// 경로 오타 하나로 실으려던 것을 잃은 채 쓰기가 나간다. what 은 오류 문구의 이름이다.
func readArgValue(raw, what string) (string, error) {
	raw = strings.TrimSpace(raw)
	path, ok := strings.CutPrefix(raw, "@")
	if !ok {
		return raw, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("%s 파일을 못 읽었다: %w", what, err)
	}
	// 빈 파일은 「없음」이 아니다 — `@` 를 준 것은 무언가를 실으려던 것이다.
	if raw = strings.TrimSpace(string(b)); raw == "" {
		return "", fmt.Errorf("%s 파일이 비어 있다: %s", what, path)
	}
	return raw, nil
}

// decodeStrict 는 JSON 하나를 모르는 키 · 뒤에 붙은 값 없이 읽는다. 칸 이름 오타(`decison`)를 조용히 버리면 결정 없는 카드가 나간다.
func decodeStrict(raw string, v any) error {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("JSON 값 하나 뒤에 다른 것이 있다")
	}
	return nil
}

// cardFlagHelp 는 두 플래그의 도움말이다(add · amend 가 같은 글을 쓴다).
const (
	decisionFlagHelp = `사람에게 고르게 할 결정(JSON 객체 또는 @<파일>). 서버가 질문 · 배경 · 보기 · 추천 · 선택: 줄을 짓는다. ` +
		`예: {"question":"q","background":"b","options":[{"name":"A","body":"…"},{"name":"B","body":"…"}],"recommend":{"name":"A","why":"…"}}`
	linesFlagHelp = `규약 줄(JSON 객체 또는 @<파일>): {"preview":["https://…"],"link":[{"name":"n","url":"https://…"}],"commit":["sha"],"human":["할 일"]}. ` +
		`키 생략 = 그대로, [] = 그 줄 지움`
)

// parseCardFlags 는 --decision · --lines 값을 칸으로 읽는다. given 은 그 플래그를 실제로 줬나다(값 비교로 가르면 `--decision ""` 이 생략과 안
// 갈린다 - 준 플래그가 비었으면 거절한다). 둘 다 엄격 디코드다.
func parseCardFlags(given map[string]bool, decision, lines string) (*board.DecisionInput, *board.LinesInput, error) {
	var d *board.DecisionInput
	var l *board.LinesInput
	if given["decision"] {
		raw, err := readArgValue(decision, "--decision")
		if err != nil {
			return nil, nil, err
		}
		if raw == "" {
			return nil, nil, fmt.Errorf("--decision 이 비었다 - 결정이 없으면 플래그를 빼라")
		}
		d = &board.DecisionInput{}
		if err := decodeStrict(raw, d); err != nil {
			return nil, nil, fmt.Errorf("--decision 을 못 읽었다: %w", err)
		}
		if d.Origin != "" {
			return nil, nil, fmt.Errorf("--decision 의 origin 은 질문 도구 훅 몫이다 - 빼고 recommend 를 채워라")
		}
	}
	if given["lines"] {
		raw, err := readArgValue(lines, "--lines")
		if err != nil {
			return nil, nil, err
		}
		if raw == "" {
			return nil, nil, fmt.Errorf("--lines 가 비었다 - 고칠 줄이 없으면 플래그를 빼라")
		}
		l = &board.LinesInput{}
		if err := decodeStrict(raw, l); err != nil {
			return nil, nil, fmt.Errorf("--lines 를 못 읽었다: %w", err)
		}
	}
	return d, l, nil
}

// withCard 는 서비스 칸(MCP 백엔드가 받은 것)을 실은 요청 사본이다. nil 이면 칸 없음 그대로다. 세 요청이 같은 옮기기를 쓴다 - lines 의 키
// 포인터(nil = 그대로, [] = 지움)를 그대로 나른다.
func (r addReq) withCard(c *board.CardFields) addReq {
	if c != nil {
		r.Decision, r.Lines = c.Decision, c.Lines
	}
	return r
}
func (r amendReq) withCard(c *board.CardFields) amendReq {
	if c != nil {
		r.Decision, r.Lines = c.Decision, c.Lines
	}
	return r
}
func (r followupReq) withCard(c *board.CardFields) followupReq {
	if c != nil {
		r.Decision, r.Lines = c.Decision, c.Lines
	}
	return r
}

// writeRecord 는 Client 의 마지막 쓰기 결과다(Client.lastWrite).
type writeRecord struct {
	Cmd  string
	Body []byte
	Sent bool
	Err  error
	// Req 는 전송에 실은 요청 바이트다(첨부 바꾸기 뒤). 보내기 전에 멈췄으면 nil 이다.
	Req []byte
}

// definitelyRefused 는 그 쓰기가 서버의 확정 거절(4xx - 아무것도 안 바뀜)로 끝났나다. 미도달 · 결과 모름 · 5xx 는 거짓이다(서버가 이미
// 반영했을 수 있거나 모른다).
func (r *writeRecord) definitelyRefused() bool {
	if r == nil {
		return false
	}
	var ae *APIError
	return errors.As(r.Err, &ae) && ae.Status >= 400 && ae.Status < 500
}

// refusalTurn 은 거절 본문 current 의 차례(turn - 물은 차례 관문의 409 asker_only · handed_off 가 싣는 처음 진입 id)다. 없으면 0 이다.
func (r *writeRecord) refusalTurn() int64 { return r.refusalCurrent().Turn }

// refusalMark 는 거절 본문 current 의 세대(mark - 물은 세션을 정한 기록 id)다. 없으면(옛 서버) 0 이다.
func (r *writeRecord) refusalMark() int64 { return r.refusalCurrent().Mark }

// refusalCurrentTurn 은 물은 차례 관문 409 의 current 가운데 다시 태우기가 읽는 칸이다.
type refusalCurrentTurn struct {
	Turn int64 `json:"turn"`
	Mark int64 `json:"mark"`
}

// refusalCurrent 는 거절 본문 current 의 차례 · 세대다(못 읽으면 빈 값).
func (r *writeRecord) refusalCurrent() refusalCurrentTurn {
	var ae *APIError
	if r == nil || !errors.As(r.Err, &ae) {
		return refusalCurrentTurn{}
	}
	var body struct {
		Error struct {
			Current refusalCurrentTurn `json:"current"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(ae.Raw), &body) != nil {
		return refusalCurrentTurn{}
	}
	return body.Error.Current
}

// refusalCodes 는 거절의 코드와 하위 코드들이다(로그용 - 서버가 정한 식별자 꼴만, 글은 안 싣는다).
func (r *writeRecord) refusalCodes() (status int, code string, sub []string) {
	var ae *APIError
	if r == nil || !errors.As(r.Err, &ae) {
		return 0, "", nil
	}
	var body struct {
		Error struct {
			Problems []struct {
				Code string `json:"code"`
			} `json:"problems"`
		} `json:"error"`
	}
	if json.NewDecoder(bytes.NewReader([]byte(ae.Raw))).Decode(&body) == nil {
		for _, p := range body.Error.Problems {
			if codeShape(p.Code) {
				sub = append(sub, p.Code)
			}
		}
	}
	if !codeShape(ae.Code) {
		return ae.Status, "", sub
	}
	return ae.Status, ae.Code, sub
}

// codeShape 는 서버 코드 꼴(소문자 · 숫자 · 밑줄, 64자까지)이다 - 그 밖의 글은 로그에 옮기지 않는다.
func codeShape(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
			return false
		}
	}
	return true
}
