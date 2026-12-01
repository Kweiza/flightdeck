package main

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/api"
	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/lang"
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

// accountsHeads 는 「계정 단계로 옮기기」 절의 두 판(정본 · 번역본) 머리와, 6 의 판 재기 줄이 내는 「간다」 · 「멈춘다」 글이다.
var accountsHeads = []struct{ readme, head, goOn, stop string }{
	{"README.ko.md", "\n## 계정 단계로 옮기기\n", "6 으로 간다", "멈춘다 - "},
	{"README.md", "\n## Moving to the accounts stage\n", "go on to step 6", "stop - "},
}

// accountsBlock 은 「계정 단계로 옮기기」 절에서 marker 를 담은 bash 블록 하나다(하나가 아니면 시험이 선다).
func accountsBlock(t *testing.T, readme, head, marker string) string {
	t.Helper()
	_, blocks := pasteSection(t, readme, head, 11)
	var hit []string
	for _, b := range blocks {
		if strings.Contains(b, marker) {
			hit = append(hit, b)
		}
	}
	if len(hit) != 1 {
		t.Fatalf("%s 의 %q 절에서 %q 를 담은 블록이 %d 개다 - 하나여야 한다", readme, strings.TrimSpace(head), marker, len(hit))
	}
	return hit[0]
}

// TestAccountsStep6GoesOnOnlyWithTheCounts 는 「계정 단계로 옮기기」 6 의 판 재기 줄을 README(정본 · 번역본)에서 글자 그대로 떼어,
// fd doctor 가 실제로 내는 주체별 요청 수 줄(RenderPrincipalRequests, 영어 출력이면 그 번역)에 돌린다. 수를 낸 줄에서만 6 으로
// 가고, 옛 판 · 못 읽음에서는 멈춘다 - 원장의 인증 단계 표지는 그 수와 같은 판에 실렸다.
//
// ★ 한때 6 은 판을 재지 않고 좁혔다 - 표지를 모르는 0.62 서버는 좁힌 원장을 그 뒤 빈 FD_AUTH 로도 전환 단계로 띄운다.
func TestAccountsStep6GoesOnOnlyWithTheCounts(t *testing.T) {
	counts := RenderPrincipalRequests(api.RenderMetrics(api.MetricsSnapshot{Principals: map[auth.Kind]uint64{auth.KindDevice: 3}}), nil)
	old := RenderPrincipalRequests("flightdeck_requests_total 1\n", nil)
	failed := RenderPrincipalRequests("", errors.New("dial tcp 127.0.0.1:7420: connect: connection refused"))
	if lang.English.Text(counts) == counts || lang.English.Text(old) == old || lang.English.Text(failed) == failed {
		t.Fatal("주체별 요청 수 줄이 영어로 안 바뀐다 - 영어 출력 갈래를 못 잰다")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "fd"), []byte("#!/bin/sh\n[ \"$1\" = doctor ] || exit 2\nprintf '  아웃박스 대기 0건\\n%s\\n' \"$FDT_DOCTOR\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range accountsHeads {
		line := strings.TrimSpace(accountsBlock(t, c.readme, c.head, "fd doctor | grep"))
		for _, d := range []struct {
			name, out string
			goOn      bool
		}{
			{"수", counts, true}, {"수(영어)", lang.English.Text(counts), true},
			{"옛 판", old, false}, {"옛 판(영어)", lang.English.Text(old), false},
			{"못 읽음", failed, false}, {"못 읽음(영어)", lang.English.Text(failed), false},
		} {
			cmd := exec.Command("bash", "-c", line)
			cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "LANG=C.UTF-8", "FDT_DOCTOR=" + d.out}
			raw, _ := cmd.CombinedOutput()
			out := string(raw)
			if strings.Contains(out, c.goOn) != d.goOn || (!d.goOn && !strings.Contains(out, c.stop)) {
				t.Errorf("%s 의 6 판 재기 줄이 doctor 의 %s 줄(%q)에 %q 를 냈다(갈 것 %v)", c.readme, d.name, d.out, strings.TrimSpace(out), d.goOn)
			}
		}
	}
}

// fakeOpenSSL 은 진짜 openssl 을 감싼 대역이다 - FDT_RAND_FAIL 이 있으면 rand 가 실패하고(새 토큰을 못 만든다), FDT_RAND_OUT 이
// 있으면 rand 가 그 값을 낸다(성공한 척 빈 값 · 옛값을 낸다).
const fakeOpenSSL = "#!/bin/sh\nif [ \"$1\" = rand ] && [ -n \"${FDT_RAND_FAIL-}\" ]; then echo 'openssl: rand 가 섰다' >&2; exit 1; fi\n" +
	"if [ \"$1\" = rand ] && [ -n \"${FDT_RAND_OUT+x}\" ]; then printf '%%s\\n' \"$FDT_RAND_OUT\"; exit 0; fi\nexec %s \"$@\"\n"

// fakeTokenCurl 은 8 의 보호 API 대역이다: 표준 입력 설정(-K -)에 실린 Bearer 값이 FDT_OLD · FDT_NEW 면 그 코드(FDT_OLD_CODE ·
// FDT_NEW_CODE, 기본 401), 없으면 FDT_NONE_CODE(기본 401)를 낸다. 명령줄 인자는 FDT_LOG.curl 에 적는다.
const fakeTokenCurl = `#!/bin/sh
printf '%s\n' "$*" >> "$FDT_LOG.curl"
cfg=$(cat)
case "$cfg" in
*"Bearer $FDT_OLD\""*) printf '%s' "${FDT_OLD_CODE:-401}" ;;
*"Bearer $FDT_NEW\""*) printf '%s' "${FDT_NEW_CODE:-401}" ;;
*) printf '%s' "${FDT_NONE_CODE:-401}" ;;
esac
`

// fakeWhoami 는 8 의 fd whoami 대역이다: FD_URL 이 FDT_URL 이면 FDT_KIND(기본 device) 주체 · FDT_LOGIN(기본 owner) 계정(fd whoami 의
// 꼴 그대로 표시 이름 · 역할이 뒤에 붙는다), 아니면 shared 다(다른 서버).
const fakeWhoami = "#!/bin/sh\n[ \"$1\" = whoami ] || exit 2\nif [ \"${FD_URL-}\" = \"$FDT_URL\" ]; then echo \"주체 ${FDT_KIND:-device} · 계정 ${FDT_LOGIN:-owner} (Owner) · 역할 admin\"; else echo '주체 shared · 공용 토큰'; fi\n"

// TestAccountsTokenSwapBlocks 는 「계정 단계로 옮기기」 7(공용 토큰 바꾸기) · 8(교체 후 확인)의 덩이를 README(정본 · 번역본)에서
// 글자 그대로 떼어 대역 docker · openssl · curl · fd 로, 사람이 붙여 넣는 셸에서 돌린다.
//
//   - 7 은 새 값을 만든 뒤에만 띄우고, 띄운 서버의 FD_TOKEN 이 새 토큰 파일의 값인지 지문으로 맞댄다. token.old 가 있으면 앞 교체를
//     잇는다(새 값을 또 만들지 않는다). 새 값을 못 만들면 띄우지 않는다.
//   - 8 은 같은 서버에서 옛 공용 · 새 공용 · 무토큰이 모두 401 이고 같은 주소로 이 기기가 device 일 때만 token.old 를 지운다.
//
// ★ 한때 7 은 바꾸기 줄과 띄우기 줄이 따로라 새 값을 못 만들어도 옛 값으로 띄웠고(바뀐 줄 알았다), 다시 붙여 넣으면 token.old 를
// 덮어 옛 값을 잃었다. 8 은 네 줄의 결과와 상관없이 token.old 를 지웠다.
func TestAccountsTokenSwapBlocks(t *testing.T) {
	realSSL, err := exec.LookPath("openssl")
	if err != nil {
		t.Fatalf("openssl 이 없다 - 7 의 덩이가 쓰는 명령이다: %v", err)
	}
	const url = "https://srv.example.internal:7420"
	for _, c := range accountsHeads {
		procs := loadReadmeProcs(t, c.readme)
		swap := accountsBlock(t, c.readme, c.head, `openssl rand -hex 32 > "$d/token.new"`)
		check := accountsBlock(t, c.readme, c.head, `rm "$d/token.old"`)
		for _, shell := range pasteShells(t) {
			t.Run(c.readme+"/"+shell.name, func(t *testing.T) {
				t.Parallel()
				rig := func(t *testing.T) *procRig {
					r := newProcRig(t, shell, procs)
					r.write(r.data("token"), "T1")
					r.serverUp("p1", r.work)
					r.env["FDT_FD_AUTH"], r.env["FDT_TRACK_TOKEN"] = "accounts", "1"
					for name, body := range map[string]string{"openssl": fmt.Sprintf(fakeOpenSSL, realSSL), "curl": fakeTokenCurl, "fd": fakeWhoami} {
						if err := os.WriteFile(filepath.Join(r.bin, name), []byte(body), 0o755); err != nil {
							t.Fatal(err)
						}
					}
					return r
				}
				hex64 := regexp.MustCompile(`^[0-9a-f]{64}$`)
				t.Run("7: 바꾸고 띄운 서버의 지문을 맞댄다", func(t *testing.T) {
					r := rig(t)
					rc, calls, out := r.run(r.work, "", swap)
					tok := r.read(r.data("token"))
					if rc != "0" || r.read(r.data("token.old")) != "T1" || !hex64.MatchString(tok) {
						t.Fatalf("7 이 옛 값을 token.old 에 두고 새 값으로 바꾸지 않았다(rc=%s · 새 값 %q):\n%s", rc, tok, out)
					}
					if a := r.authOf("-p p1 up -d --build"); !ran(called(calls, "-p p1 up -d --build"), r.work, "") || a != "TOKEN="+tok+" AUTH=accounts" {
						t.Fatalf("7 이 도는 서버의 자리에서 새 토큰으로 안 띄웠다: %q\n%s", a, strings.Join(calls, "\n"))
					}
					if strings.Contains(out, tok) {
						t.Fatalf("7 이 새 토큰을 화면에 냈다:\n%s", out)
					}
				})
				t.Run("7: 앞 교체를 이으면 새 값을 또 만들지 않는다", func(t *testing.T) {
					r := rig(t)
					r.write(r.data("token.old"), "T1")
					r.write(r.data("token"), "T2")
					rc, _, out := r.run(r.work, "", swap)
					if rc != "0" || r.read(r.data("token")) != "T2" || r.authOf("-p p1 up -d --build") != "TOKEN=T2 AUTH=accounts" {
						t.Fatalf("앞 교체를 이은 7 이 값을 또 바꿨거나 그 값으로 안 띄웠다(rc=%s · %q):\n%s", rc, r.authOf("-p p1 up -d --build"), out)
					}
				})
				t.Run("7: 새 값을 못 만들면 띄우지 않고, 다시 붙여 넣으면 바꾼다", func(t *testing.T) {
					r := rig(t)
					r.env["FDT_RAND_FAIL"] = "1"
					rc, calls, out := r.run(r.work, "", swap)
					if rc == "0" || called(calls, "-p p1 up -d --build") != "" || r.read(r.data("token")) != "T1" {
						t.Fatalf("새 값을 못 만들었는데 7 이 띄웠거나 토큰을 바꿨다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
					}
					delete(r.env, "FDT_RAND_FAIL")
					rc, _, out = r.run(r.work, "", swap)
					if tok := r.read(r.data("token")); rc != "0" || !hex64.MatchString(tok) || r.read(r.data("token.old")) != "T1" {
						t.Fatalf("token.old 만 남은 자리에서 다시 붙여 넣은 7 이 바꾸지 않았다(rc=%s · %q):\n%s", rc, tok, out)
					}
				})
				// ★ 난수가 성공한 척 빈 값(공백뿐) · 옛값을 내면 7 이 띄우기 전에 선다 - 옛값으로 띄우고 바뀐 줄 알지 않는다.
				for _, out := range []string{" ", "T1"} {
					t.Run(fmt.Sprintf("7: 새 값이 %q 면 띄우지 않는다", out), func(t *testing.T) {
						r := rig(t)
						r.env["FDT_RAND_OUT"] = out
						rc, calls, log := r.run(r.work, "", swap)
						if rc == "0" || called(calls, "-p p1 up -d --build") != "" || r.read(r.data("token.old")) != "T1" {
							t.Fatalf("새 값이 %q 인데 7 이 띄웠거나 token.old 를 잃었다(rc=%s):\n%s\n%s", out, rc, strings.Join(calls, "\n"), log)
						}
					})
				}
				t.Run("7: 도는 서버가 새 값으로 안 떴으면 8 로 가지 않는다", func(t *testing.T) {
					r := rig(t)
					delete(r.env, "FDT_TRACK_TOKEN")
					rc, _, out := r.run(r.work, "", swap)
					if rc == "0" || !(strings.Contains(out, "8 로 가지 않는다") || strings.Contains(out, "do not go on to step 8")) {
						t.Fatalf("도는 서버의 토큰이 새 값이 아닌데 7 이 끝났다(rc=%s):\n%s", rc, out)
					}
				})
				check8 := func(t *testing.T, prelude string, env map[string]string) (*procRig, string, string) {
					r := newProcRig(t, shell, procs)
					r.write(r.data("token.old"), "OLDSHARED")
					r.write(r.data("token"), "NEWSHARED")
					for name, body := range map[string]string{"curl": fakeTokenCurl, "fd": fakeWhoami} {
						if err := os.WriteFile(filepath.Join(r.bin, name), []byte(body), 0o755); err != nil {
							t.Fatal(err)
						}
					}
					r.env["FDT_OLD"], r.env["FDT_NEW"], r.env["FDT_URL"] = "OLDSHARED", "NEWSHARED", url
					r.serverUp("p1", r.work)
					r.env["FDT_FD_TOKEN"] = "NEWSHARED" // 도는 서버가 받는 값
					maps.Copy(r.env, env)
					if tok, ok := env["FDT_SAME"]; ok { // 7 이 새 값을 못 만든 채 8 로 왔다 - 옛값 = 새 값
						r.write(r.data("token.old"), tok)
						r.write(r.data("token"), tok)
						r.env["FDT_OLD"], r.env["FDT_NEW"], r.env["FDT_FD_TOKEN"] = tok, tok, tok
					}
					rc, _, out := r.run(r.work, prelude, check)
					return r, rc, out
				}
				t.Run("8: 셋이 401 이고 같은 주소에서 device 면 token.old 를 지운다", func(t *testing.T) {
					r, rc, out := check8(t, "u="+url+" o=owner", nil)
					if rc != "0" || r.exists(r.data("token.old")) || !strings.Contains(out, "old-shared 401 · new-shared 401 · no-token 401") {
						t.Fatalf("8 이 끝나지 않았거나 token.old 를 안 지웠다(rc=%s):\n%s", rc, out)
					}
					argv, _ := os.ReadFile(r.log + ".curl")
					if n := strings.Count(string(argv), "\n"); n != 3 || strings.Contains(string(argv), "SHARED") || !strings.Contains(string(argv), url+"/api/v1/whoami") {
						t.Fatalf("8 의 curl 이 셋이 아니거나 토큰을 명령줄에 실었거나 같은 주소로 안 갔다:\n%s", argv)
					}
				})
				for _, tc := range []struct {
					name, prelude string
					env           map[string]string
				}{
					{"옛 공용이 통한다", "u=" + url + " o=owner", map[string]string{"FDT_OLD_CODE": "200"}},
					{"새 공용이 통한다", "u=" + url + " o=owner", map[string]string{"FDT_NEW_CODE": "200"}},
					{"무토큰이 통한다", "u=" + url + " o=owner", map[string]string{"FDT_NONE_CODE": "200"}},
					{"서버가 안 받는다", "u=" + url + " o=owner", map[string]string{"FDT_OLD_CODE": "000", "FDT_NEW_CODE": "000", "FDT_NONE_CODE": "000"}},
					{"이 기기가 device 가 아니다", "u=" + url + " o=owner", map[string]string{"FDT_KIND": "shared"}},
					{"whoami 가 다른 주소로 간다", "u=" + url + " o=owner", map[string]string{"FDT_URL": "https://other.example.internal:7420"}},
					{"u 가 없다", "o=owner", nil},
					{"o 가 없다", "u=" + url, nil},
					{"다른 계정의 기기다", "u=" + url + " o=owner", map[string]string{"FDT_LOGIN": "owner2"}},
					{"옛값과 새 값이 같다(같은 토큰으로 8)", "u=" + url + " o=owner", map[string]string{"FDT_SAME": "SAMESHARED"}},
					{"도는 서버가 새 값을 안 받는다", "u=" + url + " o=owner", map[string]string{"FDT_FD_TOKEN": "OLDSHARED"}},
					{"도는 서버를 못 잰다", "u=" + url + " o=owner", map[string]string{"FDT_FAIL": "^inspect flightdeck"}},
				} {
					t.Run("8: 지우지 않는다: "+tc.name, func(t *testing.T) {
						r, rc, out := check8(t, tc.prelude, tc.env)
						if rc == "0" || !r.exists(r.data("token.old")) {
							t.Fatalf("%s 인데 8 이 0 으로 끝났거나 token.old 를 지웠다(rc=%s):\n%s", tc.name, rc, out)
						}
					})
				}
			})
		}
	}
}

// TestAccountsStepsKeepTheSharedTokenOutOfTheShell 은 「계정 단계로 옮기기」 가 공용 토큰을 클라이언트 셸에 남기지 않는지 잰다: 3 은
// 환경의 FD_TOKEN 을 지우라는 말이 첫 `fd whoami` 보다 앞이고, 절의 `fdwhere` 는 모두 부분 셸 `( … )` 안에서 돈다(블록 · 산문의
// 명령 둘 다).
//
// ★ fdwhere 는 도는 서버의 공용 토큰을 그 셸에 export 한다. 부분 셸 밖에서 돌리면 그 셸의 다음 fd whoami · 세션이 기기 토큰이
// 아니라 공용 토큰으로 가고(환경 값이 저장한 기기 토큰보다 먼저다), 좁힌 뒤에는 401 이다. 한때 3 은 device 를 먼저 확인하고 환경
// 정리를 뒤에 말했다.
func TestAccountsStepsKeepTheSharedTokenOutOfTheShell(t *testing.T) {
	for _, c := range []struct{ readme, head, step3, clear string }{
		{"README.ko.md", "\n## 계정 단계로 옮기기\n", "**3. ", "먼저 클라이언트 환경의 `FD_TOKEN` 을 지운다"},
		{"README.md", "\n## Moving to the accounts stage\n", "**3. ", "First remove `FD_TOKEN` from the client environment"},
	} {
		sec, _ := pasteSection(t, c.readme, c.head, 11)
		_, step3, ok := strings.Cut(sec, "\n"+c.step3)
		step3, _, _ = strings.Cut(step3, "\n**4. ")
		clear, who := strings.Index(step3, c.clear), strings.Index(step3, "\nfd whoami\n")
		if !ok || clear < 0 || who < 0 || clear > who {
			t.Errorf("%s 의 3 이 환경 FD_TOKEN 지우기(%d)를 첫 fd whoami(%d) 앞에 두지 않는다", c.readme, clear, who)
		}
		n := 0
		for _, cmd := range commandsIn(sec) {
			cmd = strings.TrimSpace(cmd)
			if !regexp.MustCompile(`(^|[^a-z_])fdwhere( |$|&|;|\|)`).MatchString(cmd) || strings.HasPrefix(cmd, "fdwhere()") {
				continue
			}
			if cmd == "fdwhere" { // 산문이 함수 이름을 가리킬 뿐이다
				continue
			}
			n++
			if !strings.HasPrefix(cmd, "(") && !strings.HasPrefix(cmd, "fdwhere || exit 1") {
				t.Errorf("%s 의 계정 절이 fdwhere 를 부분 셸 밖에서 돌린다: %q", c.readme, cmd)
			}
		}
		if n < 4 {
			t.Fatalf("%s 의 계정 절에서 fdwhere 를 부르는 명령을 %d 개만 찾았다 - 재는 쪽이 자리를 잃었다", c.readme, n)
		}
	}
}

// accountsStep1 은 「계정 단계로 옮기기」 1 의 직행 재기 줄 · 게시 재기 줄이 내는 「닫혔다」 · 「루프백뿐」 글과, 직행 재기의
// 갈래 이름(연결 거절 · 403 · 시간 초과의 판정 안내)이다.
var accountsStep1 = []struct{ readme, head, closed, loopOnly, refused, gate403, timeout string }{
	{"README.ko.md", "\n## 계정 단계로 옮기기\n", "직행 길이 닫혔다(", "1: 게시가 루프백뿐이다",
		"닫혔다(연결 거절)", "닫혔다(403 - 서버에 닿았지만 전송 관문이", "게시 재기 줄(docker port) 결과로 판정한다"},
	{"README.md", "\n## Moving to the accounts stage\n", "the direct path is closed (", "1: the publish is loopback only",
		"closed (connection refused)", "closed (403 - it reached the server, but the transport gate", "judge by the publish check (docker port)"},
}

// fakeDirectCurl 은 직행 재기의 curl 대역이다: 인자를 FDT_LOG.curl 에 적고, 상태 숫자 FDT_CODE 를 낸 뒤 FDT_EXIT(기본 0)로 끝난다
// (진짜 curl 은 연결 못 한 때도 -w 의 %{http_code} 를 000 으로 낸다).
const fakeDirectCurl = "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$FDT_LOG.curl\"\nprintf '%s' \"$FDT_CODE\"\nexit \"${FDT_EXIT:-0}\"\n"

// TestAccountsStep1DirectPathCheck 는 「계정 단계로 옮기기」 1 의 직행 재기 줄을 README(정본 · 번역본)에서 글자 그대로 떼어 대역
// curl 로, 사람이 붙여 넣는 셸에서 돌린다. 「닫혔다」는 연결 거절(curl 7) · 닿은 403 뿐이고 둘은 갈래마다 이름이 다르다 - 401 은 직행
// 평문이 전송 관문을 지난 것이고, 시간이 다 됐다(28)는 게시 재기(docker port)로 판정하라며 서고, 이름을 못 찾았다(6) · 다른 상태는
// 못 잰 것이다. 줄은 위조 머리를 실은 평문 요청이고 토큰은 싣지 않으며, 환경의 프록시 · ~/.curlrc 를 타지 않는다(`-q` 가 첫 인자,
// `--noproxy *`) - 탔다면 프록시가 낸 403 · 연결 실패를 「닫혔다」로 읽는다.
//
// ★ FD_TLS=proxy 는 직행 길이 열려 있으면 X-Forwarded-Proto: https 한 줄로 평문 관문을 지난다(판정자 둘). 이 줄이 그 길이 닫혔는지
// 재는 유일한 자리다.
func TestAccountsStep1DirectPathCheck(t *testing.T) {
	for _, c := range accountsStep1 {
		procs := loadReadmeProcs(t, c.readme)
		block := accountsBlock(t, c.readme, c.head, "X-Forwarded-Proto: https")
		for _, shell := range pasteShells(t) {
			t.Run(c.readme+"/"+shell.name, func(t *testing.T) {
				t.Parallel()
				for _, tc := range []struct {
					name, code, exit string
					closed           bool
					says             string
				}{
					{"연결 거절", "000", "7", true, c.refused},
					{"403", "403", "0", true, c.gate403},
					{"401 - 관문을 지났다", "401", "0", false, ""},
					{"200", "200", "0", false, ""},
					{"이름을 못 찾았다", "000", "6", false, ""},
					{"시간이 다 됐다", "000", "28", false, c.timeout},
				} {
					t.Run(tc.name, func(t *testing.T) {
						r := newProcRig(t, shell, procs)
						if err := os.WriteFile(filepath.Join(r.bin, "curl"), []byte(fakeDirectCurl), 0o755); err != nil {
							t.Fatal(err)
						}
						r.env["FDT_CODE"], r.env["FDT_EXIT"] = tc.code, tc.exit
						rc, _, out := r.run(r.work, "h=fd-host.example.internal", block)
						if (rc == "0") != tc.closed || strings.Contains(out, c.closed) != tc.closed {
							t.Fatalf("curl %s · HTTP %s 에 직행 재기가 rc=%s 로 끝났다(닫혔다고 볼 것 %v):\n%s", tc.exit, tc.code, rc, tc.closed, out)
						}
						if tc.says != "" && !strings.Contains(out, tc.says) {
							t.Fatalf("curl %s · HTTP %s 에 직행 재기가 그 갈래의 이름 %q 를 안 냈다:\n%s", tc.exit, tc.code, tc.says, out)
						}
						argv, err := os.ReadFile(r.log + ".curl")
						if err != nil {
							t.Fatal(err)
						}
						a := string(argv)
						if !strings.HasPrefix(a, "-q ") || !strings.Contains(a, " --noproxy * ") {
							t.Fatalf("직행 재기의 curl 이 환경의 프록시 · ~/.curlrc 를 탈 수 있다(-q 가 첫 인자, --noproxy * 여야 한다):\n%s", a)
						}
						if !strings.Contains(a, "X-Forwarded-Proto: https") || !strings.Contains(a, "http://fd-host.example.internal:7420/api/v1/whoami") ||
							strings.Contains(a, "Authorization") || strings.Contains(a, "-K") {
							t.Fatalf("직행 재기의 curl 이 위조 머리를 실은 평문 요청이 아니거나 자격증명을 싣는다:\n%s", a)
						}
					})
				}
				t.Run("h 가 없으면 재지 않는다", func(t *testing.T) {
					r := newProcRig(t, shell, procs)
					if err := os.WriteFile(filepath.Join(r.bin, "curl"), []byte(fakeDirectCurl), 0o755); err != nil {
						t.Fatal(err)
					}
					r.env["FDT_CODE"], r.env["FDT_EXIT"] = "000", "7"
					rc, _, out := r.run(r.work, "", block)
					if rc == "0" || r.exists(r.log+".curl") {
						t.Fatalf("h 가 없는데 직행 재기가 돌았다(rc=%s):\n%s", rc, out)
					}
				})
			})
		}
	}
}

// fakePortDocker 는 게시 재기의 docker 대역이다: `docker port flightdeck 7420/tcp` 에 FDT_PORT(줄바꿈은 \n)를 내고 FDT_PORT_RC(기본
// 0)로 끝난다.
const fakePortDocker = "#!/bin/sh\n[ \"$1 $2 $3\" = 'port flightdeck 7420/tcp' ] || exit 9\nprintf '%b' \"$FDT_PORT\"\nexit \"${FDT_PORT_RC:-0}\"\n"

// TestAccountsStep1PublishCheck 는 「계정 단계로 옮기기」 1 의 게시 재기 줄을 README(정본 · 번역본)에서 떼어 대역 docker 로 돌린다.
// 게시가 루프백(127.0.0.1 · [::1])뿐일 때만 지나고, 모든 인터페이스 · 루프백과 섞인 다른 주소 · 빈 게시(빈 줄도 루프백이 아니다) · 못 읽음은 선다.
//
// ★ 선택 파일 관문(composeEnvGuard)은 fdc · fd setup · fd-update 의 길만 덮는다. 손 compose 나 옛 판 사슬로 띄운 게시까지 실제 값으로
// 재는 자리가 이 줄이다.
func TestAccountsStep1PublishCheck(t *testing.T) {
	for _, c := range accountsStep1 {
		procs := loadReadmeProcs(t, c.readme)
		block := accountsBlock(t, c.readme, c.head, "docker port flightdeck 7420/tcp")
		for _, shell := range pasteShells(t) {
			t.Run(c.readme+"/"+shell.name, func(t *testing.T) {
				t.Parallel()
				for _, tc := range []struct {
					name, port, rc string
					ok             bool
				}{
					{"IPv4 루프백", `127.0.0.1:7420\n`, "0", true},
					{"IPv6 루프백", `[::1]:7420\n`, "0", true},
					{"모든 인터페이스", `0.0.0.0:7420\n[::]:7420\n`, "0", false},
					{"루프백과 다른 주소가 섞였다", `127.0.0.1:7420\n0.0.0.0:7420\n`, "0", false},
					{"게시가 없다", ``, "0", false},
					{"docker 가 섰다", ``, "1", false},
				} {
					t.Run(tc.name, func(t *testing.T) {
						r := newProcRig(t, shell, procs)
						if err := os.WriteFile(filepath.Join(r.bin, "docker"), []byte(fakePortDocker), 0o755); err != nil {
							t.Fatal(err)
						}
						r.env["FDT_PORT"], r.env["FDT_PORT_RC"] = tc.port, tc.rc
						rc, _, out := r.run(r.work, "", block)
						if (rc == "0") != tc.ok || strings.Contains(out, c.loopOnly) != tc.ok {
							t.Fatalf("게시 %q(docker %s)에 게시 재기가 rc=%s 로 끝났다(지날 것 %v):\n%s", tc.port, tc.rc, rc, tc.ok, out)
						}
					})
				}
			})
		}
	}
}

// TestAccountsStep1NamesTheProxyConditions 는 「계정 단계로 옮기기」 1 에서 3 앞까지가 proxy 배치의 조건을 적고, 명령이 그 순서대로
// 놓였는지 잰다: 프록시의 대상을 루프백에 맞추고 들어온 X-Forwarded-For 를 덮어쓰는지 확인(모르면 멈춤) → 이미 루프백 게시면 대조를
// 건너뛰고 포트를 다시 열지 않음 → 바꾸기 전 대조 401 → 게시를 루프백에 묶는 선택 파일 줄 → 2(소유자 계정) → 범위가 아닌 잰 한
// 주소(IPv4 /32 · IPv6 /128)의 두 재는 법(컨테이너 망의 게이트웨이 · 켜기 전 승인 화면) → proxy 를 켜는 줄 → 바꾼 뒤 401 이면 멈춤.
//
// ★ 신뢰 주소의 둘째 재는 법이 화면 로그인을 써서 proxy 켜기는 2 뒤다. 한때 글은 그렇게 말하면서 켜고 띄우는 명령을 1 에 두었다 -
// 순서는 글이 아니라 명령의 자리로 잰다.
func TestAccountsStep1NamesTheProxyConditions(t *testing.T) {
	for _, c := range []struct {
		readme, head string
		order        []string
		wants        []string
	}{
		{"README.ko.md", "\n## 계정 단계로 옮기기\n",
			[]string{"\n**1. ", "`127.0.0.1:7420` 로 바꾼다", "**덮어쓰는지 모르면 멈춘다**", "대조하려고 포트를 다시 열지 않는다",
				"**바꾸기 전에 한 번 돌린다**", "`FD_PUBLISH_ADDR=127.0.0.1:7420`", "\n**2. ", "\n**2 를 마친 뒤 - `proxy` 켜기",
				"{{println .Gateway}}", "**승인하지 않고**", "`FD_TLS=proxy`, `FD_TRUSTED_PROXY=<잰 주소>/32`(IPv6 면 `/128`)", "**401 이면 멈춘다**"},
			[]string{"`X-Forwarded-For` 를 버리고 실제 접속 주소로", "(IPv4 면 `/32`, IPv6 면 `/128`)", "/device"}},
		{"README.md", "\n## Moving to the accounts stage\n",
			[]string{"\n**1. ", "to `127.0.0.1:7420`", "**If you do not know that it overwrites,\nstop**", "Do not\nreopen the port to run it",
				"**Run it once before the change**", "`FD_PUBLISH_ADDR=127.0.0.1:7420`", "\n**2. ", "\n**After step 2 - turning `proxy` on",
				"{{println .Gateway}}", "**Do not approve**", "`FD_TLS=proxy` and `FD_TRUSTED_PROXY=<measured address>/32`\n(`/128` for IPv6)", "**On 401, stop**"},
			[]string{"`X-Forwarded-For` coming in from devices and overwrites it with the real connecting address", "(`/32` for IPv4, `/128` for IPv6)", "/device"}},
	} {
		sec, _ := pasteSection(t, c.readme, c.head, 11)
		i := strings.Index(sec, "\n**1. ")
		j := strings.Index(sec, "\n**3. ")
		if i < 0 || j < i {
			t.Fatalf("%s 의 계정 절에서 1 · 3 을 못 찾았다", c.readme)
		}
		span := sec[i:j]
		at := 0
		for _, w := range c.order {
			k := strings.Index(span[at:], w)
			if k < 0 {
				t.Errorf("%s 의 계정 절 1-2 에서 %q 가 없거나 앞의 것보다 앞에 있다(순서가 무너졌다)", c.readme, w)
				continue
			}
			at += k + len(w)
		}
		for _, w := range c.wants {
			if !strings.Contains(span, w) {
				t.Errorf("%s 의 계정 절 1-2 에 %q 가 없다", c.readme, w)
			}
		}
		// proxy 를 켜는 줄은 2 뒤에만 있다(1 에 남으면 승인 화면을 재기 전에 켠다).
		if k := strings.Index(span, "FD_TLS=proxy`,"); k >= 0 && k < strings.Index(span, "\n**2. ") {
			t.Errorf("%s 의 계정 절 1 에 proxy 를 켜는 선택 파일 줄이 있다 - 2 뒤로 간다", c.readme)
		}
	}
}

// fakeRenderDocker 는 띄우기 줄의 docker 대역이다: `compose … config`(--hash 밖)면 서버 서비스의 env(공용 토큰을 싣는다)와 게시
// 줄(FDT_RENDER, 줄바꿈은 \n)을 낸 렌더를 내고, 그 밖은 기본 대역(docker-base)에 넘긴다. 실패 · 기록은 기본 대역이 한다.
const fakeRenderDocker = "#!/bin/sh\nb=\"$(dirname \"$0\")/docker-base\"\ncase \" $* \" in *\" config \"*) case \" $* \" in *\" --hash \"*) ;; *)\n" +
	"  \"$b\" \"$@\" >/dev/null || exit 1\n  printf 'services:\\n  flightdeck:\\n    environment:\\n      FD_TOKEN: %s\\n    ports:\\n' \"$FD_TOKEN\"\n" +
	"  printf '%b' \"$FDT_RENDER\"\n  exit 0 ;; esac ;; esac\nexec \"$b\" \"$@\"\n"

// TestAccountsStep1StartChecksTheRender 는 「계정 단계로 옮기기」 1 의 띄우기 줄을 README(정본 · 번역본)에서 떼어 돌린다: 렌더한
// 게시 주소(host_ip)가 루프백(127.0.0.1 · ::1) 하나일 때만 up 을 부르고, 없음(모든 인터페이스) · 다른 주소 · 루프백과 섞인 둘 ·
// 렌더 실패면 up 없이 선다. 렌더에 실린 공용 토큰은 화면에 안 나온다(host_ip 줄만 거른다).
func TestAccountsStep1StartChecksTheRender(t *testing.T) {
	const tok = "token-of-the-running-server"
	port := func(ip string) string {
		s := `      - mode: ingress\n`
		if ip != "" {
			s += `        host_ip: ` + ip + `\n`
		}
		return s + `        target: 7420\n        published: "7420"\n        protocol: tcp\n`
	}
	for _, c := range accountsStep1 {
		procs := loadReadmeProcs(t, c.readme)
		block := accountsBlock(t, c.readme, c.head, "host_ip")
		for _, shell := range pasteShells(t) {
			t.Run(c.readme+"/"+shell.name, func(t *testing.T) {
				t.Parallel()
				for _, tc := range []struct {
					name, render, fail string
					up                 bool
				}{
					{"IPv4 루프백", port("127.0.0.1"), "", true},
					{"IPv6 루프백", port("::1"), "", true},
					{"모든 인터페이스(host_ip 없음)", port(""), "", false},
					{"다른 주소", port("192.0.2.10"), "", false},
					{"루프백과 다른 주소가 섞였다", port("127.0.0.1") + port("192.0.2.10"), "", false},
					{"렌더가 섰다", port("127.0.0.1"), "config$", false},
				} {
					t.Run(tc.name, func(t *testing.T) {
						r := newProcRig(t, shell, procs)
						if err := os.Rename(filepath.Join(r.bin, "docker"), filepath.Join(r.bin, "docker-base")); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(filepath.Join(r.bin, "docker"), []byte(fakeRenderDocker), 0o755); err != nil {
							t.Fatal(err)
						}
						r.serverUp("p1", r.work)
						r.env["FDT_RENDER"], r.env["FDT_FAIL"] = tc.render, tc.fail
						rc, calls, out := r.run(r.work, "", block)
						up := false
						for _, cl := range composeCalls(calls) {
							if strings.HasSuffix(cl, " up -d --build") {
								up = true
							}
						}
						if up != tc.up || (rc == "0") != tc.up {
							t.Fatalf("렌더 %q 에 띄우기 줄이 rc=%s · up=%v 로 끝났다(띄울 것 %v):\n%s\n%s", tc.render, rc, up, tc.up, out, strings.Join(calls, "\n"))
						}
						if strings.Contains(out, tok) {
							t.Fatalf("띄우기 줄이 렌더의 공용 토큰을 화면에 냈다:\n%s", out)
						}
					})
				}
			})
		}
	}
}

// TestPublishAddrGateIsDescribed 는 선택 파일 관문의 설명(README 의 fdc 글머리 · fd-update 스킬의 ①)이 셸의 FD_PUBLISH_ADDR 갈래를
// 적는지 잰다 - 관문의 글자에는 셋째 갈래가 있는데 설명이 둘만 말하면, 선 사람이 왜 섰는지 글에서 못 찾는다.
func TestPublishAddrGateIsDescribed(t *testing.T) {
	for _, c := range []struct {
		file, from, to string
		wants          []string // 갈래를 늘어놓는 자리 · 그 까닭
	}{
		{"README.ko.md", "\n- `fdc` 의 첫 줄은", "\n- ", []string{"또는 셸이 `FD_PUBLISH_ADDR` 를 준다(빈 값도)", "`FD_PUBLISH_ADDR` 는 셸의 빈 값이"}},
		{"README.md", "\n- The first line of `fdc`", "\n- ", []string{"or the shell gives\n  `FD_PUBLISH_ADDR` (even empty)", "An empty shell `FD_PUBLISH_ADDR` falls back"}},
		{"skills/fd-update/SKILL.ko.md", "① ", "② ", []string{"셸이 `FD_PUBLISH_ADDR` 를 준다(둘 다 빈 값도)", "루프백 묶기를 말없이 푼다"}},
		{"skills/fd-update/SKILL.md", "(1) A file is left", "(2) ", []string{"the shell gives `FD_PUBLISH_ADDR` (either even empty)", "silently undoes the selection file's loopback bind"}},
	} {
		body := readmeBody(t, c.file)
		_, part, ok := strings.Cut(body, c.from)
		if !ok {
			t.Fatalf("%s 에서 %q 를 못 찾았다", c.file, c.from)
		}
		part, _, _ = strings.Cut(part, c.to)
		for _, w := range c.wants {
			if !strings.Contains(part, w) {
				t.Errorf("%s 의 관문 설명(%q)이 셸의 FD_PUBLISH_ADDR 갈래를 안 적는다(%q 가 없다):\n%s", c.file, c.from, w, part)
			}
		}
	}
}
