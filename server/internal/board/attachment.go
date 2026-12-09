package board

import (
	"net/url"
	"regexp"
	"strings"
)

// AttachmentRef 는 본문의 첨부 참조 줄 하나다(`그림|영상|파일: att:sha256:<64 hex>[ 원래 이름]`).
type AttachmentRef struct {
	Kind string // 그림 · 영상 · 파일
	SHA  string // 64 자 소문자 hex
	Name string // 저장할 표시명(이름 칸을 많아야 AttachmentNameMax 룬으로 자른 것, 없으면 빈 글)
	Raw  string // 이름 칸 원문(자르지 않는다 - 이름 판정은 이것의 밑이름(DisplayName)을 잰다)
}

// AttachmentRefsMax 는 본문 하나가 참조로 만드는 첨부 수의 상한이다. 넘는 sha 는 참조가 안 되고 결과(over)로 알린다.
const AttachmentRefsMax = 64

// AttachmentNameMax 는 참조 이름의 룬 상한이다(넘으면 자른다 - 이름은 표시용이다).
const AttachmentNameMax = 200

// attachmentRE 는 첨부 참조 줄이다. 규약 줄(scanLines 의 directiveLineRE)과 달리 **한 줄**이다: 값은 같은 줄에 있어야 하고 다음 줄을 값으로 읽지 않는다 -
// 다음 줄로 넘는 규칙을 따르면 빈 `그림:` 줄 뒤 아무 줄의 att: 글자가 참조가 된다. 서버 참조 채우기 · 기기 쪽 바꾸기 · 보드 그리기가 이
// 한 꼴을 쓴다(그 밖 꼴의 att: 글자는 참조가 아니다).
var attachmentRE = regexp.MustCompile(`^` + spaceClass + `*(그림|영상|파일)` + spaceClass + `*:` + spaceClass +
	`*att:sha256:([0-9a-f]{64})(?:` + spaceClass + `+(.*?))?` + spaceClass + `*$`)

// AttachmentRefsOf 는 본문의 첨부 참조 줄을 적힌 순서대로 **줄마다** 모은다(같은 sha 의 줄도 각각 - 이름은 줄마다 다르고 줄마다 판정한다).
// 순수 함수다. 서로 다른 sha 가 앞에서 AttachmentRefsMax 개 안인 줄이 refs 이고, 그 뒤의 서로 다른 sha 는 over 다(참조가 안 된다 - 쓰기는
// 그대로 간다). sha 로 합치는 것은 부르는 쪽이 줄 판정 뒤에 한다.
func AttachmentRefsOf(body string) (refs []AttachmentRef, over []string) {
	if !strings.Contains(body, "att:sha256:") {
		return nil, nil
	}
	in, out := map[string]bool{}, map[string]bool{}
	for _, line := range strings.Split(body, "\n") {
		m := attachmentRE.FindStringSubmatch(strings.TrimSuffix(line, "\r"))
		if m == nil || out[m[2]] {
			continue
		}
		if !in[m[2]] {
			if len(in) >= AttachmentRefsMax {
				out[m[2]] = true
				over = append(over, m[2])
				continue
			}
			in[m[2]] = true
		}
		name := m[3]
		if r := []rune(name); len(r) > AttachmentNameMax {
			name = string(r[:AttachmentNameMax])
		}
		refs = append(refs, AttachmentRef{Kind: m[1], SHA: m[2], Name: name, Raw: m[3]})
	}
	return refs, over
}

// MediaDirective 는 본문 안 그림 · 영상 · 파일 규약 줄 하나의 자리다(바이트 위치). Key 는 머리 낱말의 시작, ValStart · ValEnd 는 값(앞뒤
// 공백류를 뺀 것)이다. 값이 다음 줄에 있는 꼴(머리 뒤 줄바꿈)이면 Key 와 ValStart 사이에 줄바꿈이 든다.
type MediaDirective struct {
	Kind                  string
	Key, ValStart, ValEnd int
}

// MediaDirectives 는 본문의 그림 · 영상 · 파일 규약 줄을 DirectivesOf 와 **같은 해석**(scanLines - 같은 줄 경계 · 코드 덩이 문맥)으로 찾아
// 적힌 순서대로 낸다. 순수 함수다. 기기 쪽 첨부 바꾸기가 이것으로 후보를 찾는다 - 보드가 그림으로 그리는 줄과 바꾸는 줄이 한 해석에서 나와야
// 바꾸지 않은 로컬 경로가 보드에 안 남는다.
func MediaDirectives(body string) []MediaDirective {
	var out []MediaDirective
	for _, d := range scanLines(body).dirs {
		if isMediaKey(d.key) {
			out = append(out, MediaDirective{Kind: d.key, Key: d.keyAt, ValStart: d.valStart, ValEnd: d.valEnd})
		}
	}
	return out
}

// isMediaKey 는 규약 줄 머리가 첨부 줄(그림 · 영상 · 파일)인가다.
func isMediaKey(k string) bool { return k == "그림" || k == "영상" || k == "파일" }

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

// 보드가 그리는 첨부 줄의 갈래(MediaOf). 화면 · fd attach --backfill 의 대상 고르기가 이 한 판정을 쓴다.
const (
	MediaAtt    = "att"    // 첨부 참조(sha · 이름) - 서버가 대상의 참조 행을 대조해 unreferenced 로 바꿀 수 있다
	MediaFailed = "failed" // 기기 쪽이 못 올린 줄 `(못 올림: 이름, 사유)` - 표시 글만
	MediaURL    = "url"    // 값 전체가 http(s) 주소
	MediaLegacy = "legacy" // 어느 기기의 로컬 경로 꼴(isLocalPath - 표시 문법) - 바이트가 서버에 없다. backfill 대상은 그 가운데 isMigratable 뿐이다
	MediaText   = "text"   // 그 밖의 글
)

// FailedPrefix 는 기기 쪽이 못 올린 줄 값의 머리다(internal/attach 의 FailPrefix 와 같은 글 - attach 가 이 꾸러미를 쓰므로 여기가 정본이다).
const FailedPrefix = "(못 올림:"

// Media 는 본문의 그림 · 영상 · 파일 규약 줄 하나를 보드가 그릴 꼴로 가른 것이다. Text 는 갈래마다 보일 글이다(failed · legacy 는 소유자 말
// 한 줄 - FailedText · LegacyText, url 은 주소, text 는 값 그대로). Name 은 밑이름뿐이다(DisplayName - 카드 상세의 첨부 표시에
// 홈 경로 같은 기기 경로를 안 낸다. 화면 정리이지 보안 경계가 아니다 - 원문 칸 · 개정 이력은 원문을 보인다).
type Media struct {
	Kind  string `json:"kind"`
	State string `json:"state"`
	SHA   string `json:"sha,omitempty"`
	Name  string `json:"name,omitempty"`
	Text  string `json:"text,omitempty"`
}

// MediaOf 는 본문의 그림 · 영상 · 파일 규약 줄을 적힌 순서대로 가른다. 순수 함수다. 줄은 MediaDirectives(보드 규약 파서 · 기기 쪽 바꾸기와
// 같은 매치)로 찾는다 - 보드가 그리는 줄과 backfill 이 고치는 줄이 한 정규식에서 나온다.
func MediaOf(body string) []Media {
	ds := MediaDirectives(body)
	out := make([]Media, 0, len(ds))
	for _, d := range ds {
		out = append(out, MediaValue(d.Kind, body[d.ValStart:d.ValEnd]))
	}
	return out
}

// MediaValue 는 규약 줄 값 하나의 갈래다. 순수 함수다.
func MediaValue(kind, v string) Media {
	m := Media{Kind: kind, State: MediaText, Text: v}
	if sha, name, ok := AttachmentValue(v); ok {
		return Media{Kind: kind, State: MediaAtt, SHA: sha, Name: DisplayName(name)}
	}
	if inner, ok := strings.CutPrefix(v, FailedPrefix); ok {
		name := DisplayName(failedName(inner))
		return Media{Kind: kind, State: MediaFailed, Name: name, Text: FailedText(kind, name)}
	}
	if isHTTP(v) && !strings.ContainsFunc(v, isSpace) {
		m.State = MediaURL
		return m
	}
	if p := Unquote(strip(v)); isLocalPath(p) {
		name := DisplayName(p)
		m.State, m.Name, m.Text = MediaLegacy, name, LegacyText(kind, name)
	}
	return m
}

// 첨부 실패 · 이관 전 줄의 소유자 말이다. 종류(그림 · 영상 · 파일)는 모두 받침으로 끝나 조사가 「을」 · 「이」 하나다.
const (
	failedSay = "을 못 가져왔다"
	legacySay = "이 서버에 없다"
	saySep    = " · "
)

// FailedText 는 기기 쪽이 못 올린 첨부 줄의 보일 글이다: 「그림을 못 가져왔다 · a.png」(이름이 없으면 앞 마디만). 순수 함수다.
func FailedText(kind, name string) string { return sayWith(kind+failedSay, name) }

// LegacyText 는 이관 전 로컬 경로 줄(바이트가 서버에 없다)의 보일 글이다: 「그림이 서버에 없다 · shot.png」. 순수 함수다.
func LegacyText(kind, name string) string { return sayWith(kind+legacySay, name) }

func sayWith(say, name string) string {
	if name == "" {
		return say
	}
	return say + saySep + name
}

// failedName 은 못 올림 줄 안(`(못 올림:` 뒤)의 이름 칸이다. 기기 쪽이 짓는 꼴은 「이름, 사유)」다(attach.FailLine). 사유(`등록 전 저장소` 같은
// 기기 쪽 판정 글)는 소유자가 못 알아듣는 말이라 화면에 안 싣는다 - 본문 원문에는 그대로 있다. 이름 경계가 불확실하면(「, 」 없이 쉼표만 -
// `a.png,사유`) 이름을 비운다: 사유 조각을 이름으로 보이지 않는다.
func failedName(inner string) string {
	inner = strings.TrimSuffix(strip(inner), ")")
	if i := strings.LastIndex(inner, ", "); i >= 0 {
		return inner[:i]
	}
	if strings.Contains(inner, ",") {
		return ""
	}
	return inner
}

// DisplayName 은 화면에 낼 이름이다: 값이 `file:` 주소면 그 URI 의 경로(쿼리 · 조각은 이름이 아니다 - `?token=값` 이 새지 않는다)의, 아니면
// 값의 밑이름(baseName). 순수 함수다. 주소를 못 읽으면 이름을 비운다. ★ 원문 밑이름을 뽑는 규칙은 이 하나다: 보드 표시, 기기가 줄에
// 싣는 이름(attach.BaseName), 서버의 이름 판정(attachname.DeniedName)이 모두 이것을 지난다 - 판정한 이름과 보이는 이름이 갈리지 않게.
func DisplayName(v string) string {
	v = Unquote(strip(v))
	if hasFileScheme(v) {
		u, err := url.Parse(v)
		if err != nil {
			return ""
		}
		v = u.Path
	}
	return baseName(v)
}

func hasFileScheme(p string) bool { return len(p) >= 5 && strings.EqualFold(p[:5], "file:") }

// baseName 은 경로의 마지막 마디다(`/` · `\` 어느 쪽으로 갈라도 - 앞뒤 공백 · 짝 따옴표 · 끝 구분자는 걷는다). 순수 함수다. 보드는 이름만
// 그린다 - 손으로 적은 줄의 홈 경로 · 계정 이름이 카드 상세의 첨부 표시에 새지 않는다.
func baseName(p string) string {
	p = strings.TrimRight(Unquote(strip(p)), `/\`)
	if i := strings.LastIndexAny(p, `/\`); i >= 0 {
		p = p[i+1:]
	}
	return strip(p)
}

// tildePathRE 는 `~/…` · `~이름/…`(이름은 계정 이름 글자 - ASCII 낱말 · `.` · `-`) 꼴이다. `~` 뒤 아무 `/` 가 아니다 - `~약 3초 / 장` 은 글이다.
var tildePathRE = regexp.MustCompile(`^~[A-Za-z0-9._-]*[/\\]`)

// isLocalPath 는 값(첨부 줄 값 전체)이 어느 기기의 로컬 경로 꼴인가다 - **표시 문법**이다: `/` · `\`(UNC) · `~/` · `~이름/` · 드라이브
// (`C:\` · `C:/`) · `file:` 주소. 이 꼴은 text 갈래로 통째 그리지 않고 밑이름만 낸다. 이관 가능 판정(isMigratable)과 따로다.
func isLocalPath(p string) bool {
	switch {
	case strings.HasPrefix(p, "/"), strings.HasPrefix(p, `\`), tildePathRE.MatchString(p):
		return true
	case len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') && (p[0]|0x20 >= 'a' && p[0]|0x20 <= 'z'):
		return true
	}
	return hasFileScheme(p)
}

// isMigratable 은 값이 fd attach --backfill 이 고칠 수 있는 이관 전 경로인가다: 이 꼴(`/` · `~/` 머리)만 기기 쪽 바꾸기가 파일로 읽는다.
// Windows · `file:` · `~이름/` 은 보드에서 밑이름으로 보이지만(isLocalPath) backfill 대상이 아니다 - 그 카드가 backfill 목록에 매번 잡히지 않는다.
func isMigratable(p string) bool { return strings.HasPrefix(p, "/") || strings.HasPrefix(p, "~/") }

// HasLegacyMedia 는 본문에 backfill 이 고칠 이관 전 경로 줄(isMigratable)이 하나라도 있는가다(fd attach --backfill 의 대상). 순수 함수다.
func HasLegacyMedia(body string) bool {
	for _, d := range MediaDirectives(body) {
		if v := body[d.ValStart:d.ValEnd]; MediaValue(d.Kind, v).State == MediaLegacy && isMigratable(Unquote(strip(v))) {
			return true
		}
	}
	return false
}

// Unquote 는 앞뒤가 짝 맞는 따옴표(" ' `) 하나를 벗긴다. 순수 함수다. 기기 쪽 바꾸기(internal/attach)와 보드의 갈래가 이 하나를 쓴다.
func Unquote(v string) string {
	if len(v) >= 2 {
		switch q := v[0]; q {
		case '"', '\'', '`':
			if v[len(v)-1] == q {
				return v[1 : len(v)-1]
			}
		}
	}
	return v
}
