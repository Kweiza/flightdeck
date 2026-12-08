// Package board 는 칸반 카드의 판정이다 - 카드 본문 규약 줄, 결정 카드 꼴, 고른 보기, 열, 사람 차례 묶음, 카드 요약. 순수 함수만
// 둔다(원장 · 네트워크 · 시계 없음). 규약의 정본은 board/README.ko.md 「카드 본문 규약」 이다.
//
// ★ 이 패키지는 board/board.py 의 같은 이름 함수(directives_of · decision_of · chosen_of · column_of · owner_state_of ·
// summary_of · card_of)와 **같은 답**을 낸다. 두 판을 잇는 것은 표 하나(testdata/cards.json)다: Go 시험(board_test.go)과
// Python 시험(board/test_card_table.py)이 같은 파일을 읽어 같은 기대값과 맞댄다. 판정을 고치면 그 표를 고치고 두 판을 함께
// 고친다.
//
// ★ 지금 이 패키지를 쓰는 곳은 MCP show(사람 차례 줄 - Column · HumanState)와 store 의 판단 출처 판정(NoteMark)뿐이다. 보드
// 화면은 아직 board.py 가 같은 판정의 Python 판으로 읽는다 - board.py 를 이 패키지로 갈아 끼우면 표의 Python 쪽만 빠진다.
//
// ★ 꼬리표 이름(사람 셋 · status:running, 옛 철자)은 judge 의 표(CanonStatus · HumanStatuses · StatusRunning)만 쓴다. 여기서
// 이름을 다시 적지 않는다.
//
// ★ JSON 칸 이름은 board.py 가 화면(index.html)에 내는 이름 그대로다(owner · owner_state · 열 owner 등 옛 낱말 포함) - 화면이
// 그 이름을 읽는다. 바꾸려면 화면과 함께 바꾼다.
package board

import (
	"net/url"
	"regexp"
	"strings"
)

// Bases 는 규약 줄을 링크로 만들 때 쓰는 그 프로젝트의 주소다.
type Bases struct {
	// Repo 는 그 프로젝트 등록의 원격 주소 원문(project.remote_url - git remote 꼴 그대로, 저장소 웹 주소도 그 한 꼴이다)이다. 커밋 링크는
	// CommitURL 이 이것으로 짓고, 모르는 꼴 · 모르는 호스트 · 빈 값이면 링크가 빈다(sha 글자만). 원문은 화면에 안 나간다 - userinfo ·
	// 토큰이 들 수 있다(CommitURL 은 부분으로 주소를 다시 짓는다).
	Repo string `json:"repo"`
	// Preview 는 그 프로젝트의 미리보기 주소다. 상대 미리보기 줄(? / # 로 시작)을 여기에 붙인다.
	Preview string `json:"preview"`
}

// Link 는 `링크: 이름 | https://…` 한 줄이다.
type Link struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// Commit 은 `커밋:` 줄의 sha 하나다. URL 은 CommitURL(Bases.Repo, sha) 이다 - 못 지으면 빈다.
type Commit struct {
	SHA string `json:"sha"`
	URL string `json:"url"`
}

// Directives 는 본문의 규약 줄을 종류별로 모은 것이다. 한 종류를 여러 줄 써도 된다. 칸은 언제나 빈 목록이지 null 이 아니다.
type Directives struct {
	Previews       []string `json:"previews"`        // 미리보기: 전체 URL
	PreviewMissing []string `json:"preview_missing"` // 미리보기: 전체 URL 을 못 만든 원문(상대 주소인데 기본 주소가 없다 등)
	Images         []string `json:"images"`          // 그림:
	Videos         []string `json:"videos"`          // 영상:
	Files          []string `json:"files"`           // 파일:
	Links          []Link   `json:"links"`           // 링크:
	Commits        []Commit `json:"commits"`         // 커밋:
	Owner          []string `json:"owner"`           // 사람: (옛 줄 머리 소유자: 도 같게) - 담당자가 할 일
	Choices        []string `json:"choices"`         // 선택: 의 보기(| 로 가른다)
}

// directiveRE 는 줄 하나가 규약 줄인가의 옛 꼴이다 - 요약(Summary)이 줄마다 잰다. 본문의 규약 줄 해석은 scanLines(줄 경계 · 코드 덩이 ·
// 값이 다음 줄인 꼴을 한 번에 가른다) 하나다.
var directiveRE = regexp.MustCompile(`(?m)^` + spaceClass + `*(미리보기|그림|영상|파일|링크|커밋|사람|소유자|선택)` + spaceClass +
	`*:` + spaceClass + `*(.+?)` + spaceClass + `*$`)

// isDirectiveLine 은 줄 하나가 규약 줄인가다(요약에서 뺀다).
func isDirectiveLine(line string) bool { return directiveRE.MatchString(line) }

// DirectivesOf 는 본문의 규약 줄을 모은다. 모르는 줄 머리는 본문 그대로다. 순수 함수다. 코드 덩이 안의 규약 꼴 줄은 예시 글이라 안 모은다.
func DirectivesOf(body string, b Bases) Directives {
	d, _ := directivesOf(scanLines(body), b)
	return d
}

// directiveHit 는 규약 줄 하나가 차지한 줄 [first, last](키 줄부터 값 줄까지 - 앞 빈 줄은 안 든다)와 그 줄이 보드의 제 자리에 **다 그려지는가**다.
// 선택: 줄은 그 값(choices)이 결정 묶음의 보기와 짝지어질 때만 그려지므로 본문 해석(parse)이 결정과 맞대 정한다(drawn 은 결정 없는 판의 답이다).
type directiveHit struct {
	key         string
	first, last int
	drawn       bool
	choices     []string
}

// directivesOf 는 DirectivesOf 에 더해 규약 줄마다 차지한 줄과 그려지는가를 낸다(적힌 순서). 모은 값과 뺄 자리가 한 해석에서 나온다: 그려지지
// 않는 값(안전한 http(s) 주소가 아닌 링크, sha 아닌 커밋 · sha 뒤 덧말)의 줄은 본문 나머지에 남는다.
func directivesOf(bl *bodyLines, b Bases) (Directives, []directiveHit) {
	d := Directives{Previews: []string{}, PreviewMissing: []string{}, Images: []string{}, Videos: []string{}, Files: []string{},
		Links: []Link{}, Commits: []Commit{}, Owner: []string{}, Choices: []string{}}
	hits := make([]directiveHit, 0, len(bl.dirs))
	for _, dl := range bl.dirs {
		key, val := dl.key, dl.val(bl.body)
		h := directiveHit{key: key, first: dl.first, last: dl.last, drawn: true}
		switch key {
		case "미리보기": // 전체 주소를 못 지은 값도 미리보기 자리에 까닭과 함께 그려진다
			if u := PreviewURL(val, b.Preview); u != "" {
				d.Previews = append(d.Previews, u)
			} else {
				d.PreviewMissing = append(d.PreviewMissing, val)
			}
		case "그림":
			d.Images = append(d.Images, val)
		case "영상":
			d.Videos = append(d.Videos, val)
		case "파일":
			d.Files = append(d.Files, val)
		case "링크":
			name, u := "", val
			if i := strings.LastIndex(val, "|"); i >= 0 {
				name, u = val[:i], val[i+1:]
			}
			h.drawn = false
			if u = strip(u); SafeLink(u) {
				if name = strip(name); name == "" {
					name = u
				}
				d.Links = append(d.Links, Link{Name: name, URL: u})
				h.drawn = true
			}
		case "커밋":
			shas := shasOf(val)
			for _, sha := range shas {
				d.Commits = append(d.Commits, commitOf(sha, b.Repo))
			}
			h.drawn = onlyShas(val, len(shas))
		case "사람", "소유자":
			d.Owner = append(d.Owner, val)
		case "선택":
			for _, c := range strings.Split(val, "|") {
				if c = strip(c); c != "" {
					d.Choices = append(d.Choices, c)
					h.choices = append(h.choices, c)
				}
			}
			h.drawn = len(h.choices) > 0
		}
		hits = append(hits, h)
	}
	return d, hits
}

// SafeLink 는 링크: 줄 주소가 보드가 걸 수 있는 주소인가다(화면 hrefOf 와 같은 규칙): 절대 http · https 이고 호스트가 있으며 사용자 정보
// (아이디 · 암호 - `@`)가 없다. 순수 함수다. 이 판정을 지난 주소만 Links 에 싣는다 - 화면이 버려 이름까지 사라지는 링크가 없고, 거절된 줄은
// 본문 나머지에 남는다.
func SafeLink(u string) bool {
	if !isHTTP(u) || strings.ContainsFunc(u, isSpace) {
		return false
	}
	pu, err := url.Parse(u)
	return err == nil && pu.Hostname() != "" && pu.User == nil
}

// onlyShas 는 커밋 줄 값이 sha(n 개)와 그 사이 공백 · 쉼표뿐인가다 - 덧말(「(리버트됨)」 · 「아직 없음」)이 있으면 그 줄은 다 그려지지 않는다.
func onlyShas(val string, n int) bool {
	toks := strings.FieldsFunc(val, func(r rune) bool { return isSpace(r) || r == ',' })
	if n == 0 || len(toks) != n {
		return false
	}
	for _, t := range toks {
		if s := shasOf(t); len(s) != 1 || s[0] != t {
			return false
		}
	}
	return true
}

func commitOf(sha, remote string) Commit {
	return Commit{SHA: sha, URL: CommitURL(remote, sha)}
}

func isHTTP(s string) bool {
	return strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://")
}

// shasOf 는 Python `\b[0-9a-f]{7,40}\b`(유니코드 \b)의 찾기다: 낱말 글자(isWord)가 이어진 덩이 중 통째로 소문자 16진이고
// 7~40 자인 것. 한글이 붙은 `abc1234가` 는 덩이가 16진이 아니라 커밋이 아니다(Go regexp 의 \b 는 ASCII 라 따로 센다).
func shasOf(s string) []string {
	var out []string
	runes := []rune(s)
	for i := 0; i < len(runes); {
		if !isWord(runes[i]) {
			i++
			continue
		}
		j := i
		hex := true
		for j < len(runes) && isWord(runes[j]) {
			hex = hex && (runes[j] >= '0' && runes[j] <= '9' || runes[j] >= 'a' && runes[j] <= 'f')
			j++
		}
		if hex && j-i >= 7 && j-i <= 40 {
			out = append(out, string(runes[i:j]))
		}
		i = j
	}
	return out
}

// PreviewURL 은 미리보기 줄 값을 전체 URL 로 만든다. 못 만들면 빈 글이다. 순수 함수다.
// 주소 뒤 쿼리 · 경로 · 조각(? / # 로 시작)만 적었으면 base(그 프로젝트 미리보기 주소)에 붙인다.
//
// 붙이기는 net/url(RFC 3986)이다. 표의 꼴(쿼리 · 절대 경로 · 조각)에서는 Python urljoin 과 같고, 표 밖의 꼴에서는 갈릴 수
// 있다: 경로 · 조각 안의 공백과 역슬래시(Go 는 %20 · %5C 로 바꾸고 Python 은 그대로 둔다), 빈 `?`, 비 ASCII 경로, 잘못된 `%`,
// 제어 문자. 남는 판은 이쪽이다.
func PreviewURL(val, base string) string {
	if isHTTP(val) {
		return val
	}
	if !strings.HasPrefix(val, "?") && !strings.HasPrefix(val, "/") && !strings.HasPrefix(val, "#") || !isHTTP(base) {
		return ""
	}
	bu, err := url.Parse(base)
	if err != nil {
		return ""
	}
	ref, err := url.Parse(val)
	if err != nil {
		return ""
	}
	return bu.ResolveReference(ref).String()
}
