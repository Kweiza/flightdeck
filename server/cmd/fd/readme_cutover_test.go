package main

import (
	"regexp"
	"strings"
	"testing"
)

// tokenOnArgv 는 토큰 원값을 명령줄 인자로 넘기는 꼴이다: `--token <값>`(표준 입력 `-` · 파일 `--token-file` 밖), `--token=…`,
// curl 의 `-H`/`--header` 로 싣는 Authorization, 값을 글자로 적은 `FD_TOKEN=<…>`. argv 는 `ps` · 셸 이력이 읽는다.
var tokenOnArgv = regexp.MustCompile(`--token [^-\s]|--token=|(-H|--header) ['"]?Authorization|FD_TOKEN=<`)

// TestCutoverDocsKeepTokensOffTheCommandLine 은 사람이 붙여 넣는 README 절(빠른 시작 · 계정 단계로 옮기기 · Postgres 원장)과
// docs/server 의 블록 · 인라인 코드가 토큰을 명령줄 인자에 싣지 않는지 잰다. 토큰은 표준 입력(`--token -` · curl `-K -`)이나
// 파일(`--token-file`), 환경(`FD_TOKEN="$(cat …)"`)으로만 넘긴다.
func TestCutoverDocsKeepTokensOffTheCommandLine(t *testing.T) {
	texts := map[string]string{}
	for _, tc := range pasteSections {
		sec, _ := pasteSection(t, tc.readme, tc.head, tc.min)
		texts[tc.readme+" "+strings.TrimSpace(tc.head)] = sec
	}
	for _, f := range []string{"docs/server.ko.md", "docs/server.md"} {
		texts[f] = readmeBody(t, f)
	}
	seen := 0
	for where, text := range texts {
		for _, cmd := range commandsIn(text) {
			if strings.Contains(cmd, "--token") || strings.Contains(cmd, "Authorization") {
				seen++
			}
			if m := tokenOnArgv.FindString(cmd); m != "" {
				t.Errorf("%s 가 토큰을 명령줄 인자로 넘긴다(%q):\n  %s", where, m, strings.TrimSpace(cmd))
			}
		}
	}
	if seen < 6 {
		t.Fatalf("토큰을 넘기는 줄을 %d 개만 찾았다 - 재는 쪽이 자리를 잃었다", seen)
	}
}

// inlineCode 는 산문의 인라인 코드 한 덩이다.
var inlineCode = regexp.MustCompile("`([^`\n]+)`")

// commandsIn 은 글의 명령 자리다: 코드 울타리 안 줄 전부와 그 밖 산문의 인라인 코드. 줄임표(…)가 든 인라인 코드는 돌릴 명령이 아니라
// 꼴을 가리키는 예라 뺀다(「`--token "$(cat …)"` 도 argv 다」 같은 경고).
func commandsIn(text string) []string {
	out := fencedLines(text)
	in := false
	for _, ln := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(ln), "```") {
			in = !in
			continue
		}
		if in {
			continue
		}
		for _, m := range inlineCode.FindAllStringSubmatch(ln, -1) {
			if !strings.Contains(m[1], "…") {
				out = append(out, m[1])
			}
		}
	}
	return out
}

// TestCutoverDocsSayWhatTheCountDoesNotProve 는 「계정 단계로 옮기기」 가 주체별 요청 수의 한계와 되돌리기 규율을 함께 적는지 잰다.
// 그 수는 보조다 - 쉬는 옛 MCP 는 세지 않는다. 그리고 한 번 좁힌 원장의 되돌리기는 명시적 transition 뿐이다(서버의 기동 판정).
func TestCutoverDocsSayWhatTheCountDoesNotProve(t *testing.T) {
	for _, c := range []struct {
		readme, head string
		wants        []string
	}{
		{"README.ko.md", "\n## 계정 단계로 옮기기\n", []string{"계수 0은 쉬는 옛 MCP 까지 증명하지 않는다", "FD_AUTH=transition", "FD_BOARD_REQUIRE_DEVICE=1", "local="}},
		{"README.md", "\n## Moving to the accounts stage\n", []string{"A count of 0 does not prove that no idle old MCP is left", "FD_AUTH=transition", "FD_BOARD_REQUIRE_DEVICE=1", "local="}},
	} {
		sec, _ := pasteSection(t, c.readme, c.head, 1)
		for _, w := range c.wants {
			if !strings.Contains(sec, w) {
				t.Errorf("%s 의 %s 절에 %q 가 없다", c.readme, strings.TrimSpace(c.head), w)
			}
		}
		if strings.Contains(sec, "localhost:7431") {
			t.Errorf("%s 의 %s 절이 보드 주소를 localhost:7431 로 적는다 - BOARD_READY 의 local= 을 쓴다", c.readme, strings.TrimSpace(c.head))
		}
	}
}
