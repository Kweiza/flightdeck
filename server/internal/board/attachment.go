package board

import (
	"regexp"
	"strings"
)

// AttachmentRef 는 본문의 첨부 참조 줄 하나다(`그림|영상|파일: att:sha256:<64 hex>[ 원래 이름]`).
type AttachmentRef struct {
	Kind string // 그림 · 영상 · 파일
	SHA  string // 64 자 소문자 hex
	Name string // 원래 이름(많아야 AttachmentNameMax 룬, 없으면 빈 글)
}

// AttachmentRefsMax 는 본문 하나가 참조로 만드는 첨부 수의 상한이다. 넘는 sha 는 참조가 안 되고 결과(over)로 알린다.
const AttachmentRefsMax = 64

// AttachmentNameMax 는 참조 이름의 룬 상한이다(넘으면 자른다 - 이름은 표시용이다).
const AttachmentNameMax = 200

// attachmentRE 는 첨부 참조 줄이다. 규약 줄(directiveRE)과 달리 **한 줄**이다: 값은 같은 줄에 있어야 하고 다음 줄을 값으로 읽지 않는다 -
// 다음 줄로 넘는 규칙을 따르면 빈 `그림:` 줄 뒤 아무 줄의 att: 글자가 참조가 된다. 서버 참조 채우기 · 기기 쪽 바꾸기 · 보드 그리기가 이
// 한 꼴을 쓴다(그 밖 꼴의 att: 글자는 참조가 아니다).
var attachmentRE = regexp.MustCompile(`^` + spaceClass + `*(그림|영상|파일)` + spaceClass + `*:` + spaceClass +
	`*att:sha256:([0-9a-f]{64})(?:` + spaceClass + `+(.*?))?` + spaceClass + `*$`)

// AttachmentRefsOf 는 본문의 첨부 참조를 적힌 순서대로 sha 중복 없이 모은다. 순수 함수다. 앞 AttachmentRefsMax 개가 refs 이고, 그 뒤의
// 서로 다른 sha 는 over 다(참조가 안 된다 - 쓰기는 그대로 간다).
func AttachmentRefsOf(body string) (refs []AttachmentRef, over []string) {
	if !strings.Contains(body, "att:sha256:") {
		return nil, nil
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(body, "\n") {
		m := attachmentRE.FindStringSubmatch(strings.TrimSuffix(line, "\r"))
		if m == nil || seen[m[2]] {
			continue
		}
		seen[m[2]] = true
		if len(refs) >= AttachmentRefsMax {
			over = append(over, m[2])
			continue
		}
		name := m[3]
		if r := []rune(name); len(r) > AttachmentNameMax {
			name = string(r[:AttachmentNameMax])
		}
		refs = append(refs, AttachmentRef{Kind: m[1], SHA: m[2], Name: name})
	}
	return refs, over
}

// MediaDirective 는 본문 안 그림 · 영상 · 파일 규약 줄 하나의 자리다(바이트 위치). Key 는 머리 낱말의 시작, ValStart · ValEnd 는 값(앞뒤
// 공백류를 뺀 것)이다. 값이 다음 줄에 있는 꼴(머리 뒤 줄바꿈)이면 Key 와 ValStart 사이에 줄바꿈이 든다.
type MediaDirective struct {
	Kind                  string
	Key, ValStart, ValEnd int
}

// MediaDirectives 는 본문의 그림 · 영상 · 파일 규약 줄을 DirectivesOf 와 **같은 매치**(directiveRE)로 찾아 적힌 순서대로 낸다. 순수 함수다.
// 기기 쪽 첨부 바꾸기가 이것으로 후보를 찾는다 - 보드가 그림으로 그리는 줄과 바꾸는 줄이 한 정규식에서 나와야 바꾸지 않은 로컬 경로가
// 보드에 안 남는다.
func MediaDirectives(body string) []MediaDirective {
	var out []MediaDirective
	for _, m := range directiveRE.FindAllStringSubmatchIndex(body, -1) {
		switch k := body[m[2]:m[3]]; k {
		case "그림", "영상", "파일":
			out = append(out, MediaDirective{Kind: k, Key: m[2], ValStart: m[4], ValEnd: m[5]})
		}
	}
	return out
}

// attachmentValueRE 는 규약 줄 값 하나가 첨부 참조 꼴인가다(attachmentRE 의 값 몫).
var attachmentValueRE = regexp.MustCompile(`^att:sha256:([0-9a-f]{64})(?:` + spaceClass + `+(.*?))?$`)

// AttachmentValue 는 규약 줄 값 v 가 첨부 참조(`att:sha256:<64 hex>[ 이름]`)면 sha 와 이름을 낸다. 순수 함수다.
func AttachmentValue(v string) (sha, name string, ok bool) {
	m := attachmentValueRE.FindStringSubmatch(v)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}
